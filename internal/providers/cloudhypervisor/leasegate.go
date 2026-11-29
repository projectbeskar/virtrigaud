//go:build virtrigaud_dev

/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package cloudhypervisor

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"time"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	coordinationv1 "k8s.io/api/coordination/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/watch"
	coordinationv1client "k8s.io/client-go/kubernetes/typed/coordination/v1"

	"github.com/projectbeskar/virtrigaud/internal/fencing"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// The Provider's lease gate (host-scoped fencing, development builds).
//
// The manager commits one epoch counter per fencing Provider on its
// leader-election Lease. A Provider given read and watch on exactly that
// Lease arms itself with its own counter (and the term nonce) from a quorum
// read, then follows the Lease by watch; while armed it relays to agents only
// grants whose epoch counter is at least the armed one, so a deposed manager
// term's late grants stop at the Provider instead of reaching hosts that have
// not yet activated the newer term. It reads the grant's epoch from the raw
// body without verifying anything: it is a filter, never a check (the agent
// verifies every grant and is the fence). While it cannot follow the Lease
// for longer than LeaseGateUnarmAfter, or the Lease names no epoch for it, it
// is unarmed and relays every grant.

// LeaseGateUnarmAfter is how long the gate stays armed without a successful
// read or watch event of the Lease.
const LeaseGateUnarmAfter = 30 * time.Second

// leaseGateRetryMin is the first wait after a failed read or watch; each
// further failure doubles it, up to leaseGateRetryMax.
const (
	leaseGateRetryMin = 250 * time.Millisecond
	leaseGateRetryMax = 10 * time.Second
	// leaseGateWatchTimeout bounds one watch cycle.
	leaseGateWatchTimeout = 5 * time.Minute
)

// StaleEpochReason is the ErrorInfo reason of a grant the lease gate stops:
// its epoch is below the one the manager's Lease commits for the Provider.
const StaleEpochReason = "STALE_EPOCH"

// LeaseGateConfig configures the lease gate.
type LeaseGateConfig struct {
	// Leases reads and watches leases in the manager namespace.
	Leases coordinationv1client.LeaseInterface
	// Name is the manager's leader-election Lease.
	Name string
	// ProviderUID is the Provider's metadata.uid: the gate follows the
	// epoch annotation of this uid.
	ProviderUID string
	// Now is the clock (nil: time.Now).
	Now func() time.Time
}

// LeaseGate follows the manager's leader-election Lease and stops grants
// below the epoch it commits for the Provider.
type LeaseGate struct {
	cfg LeaseGateConfig

	mu sync.Mutex
	// epoch and nonce are the armed epoch counter and term nonce; armed is
	// false while the Lease names no epoch for the Provider.
	epoch uint64
	nonce string
	armed bool
	// lastOK is when the Lease was last read or seen by watch.
	lastOK time.Time
}

// NewLeaseGate returns an unarmed gate for cfg.
func NewLeaseGate(cfg LeaseGateConfig) (*LeaseGate, error) {
	if cfg.Leases == nil || cfg.Name == "" || cfg.ProviderUID == "" {
		return nil, errors.New("lease gate: the lease client, the Lease name and the Provider uid are required")
	}
	return &LeaseGate{cfg: cfg}, nil
}

// now returns the clock.
func (g *LeaseGate) now() time.Time {
	if g.cfg.Now != nil {
		return g.cfg.Now()
	}
	return time.Now()
}

// Armed returns the armed epoch counter and term nonce, and whether the gate
// is armed now (it saw the Lease within LeaseGateUnarmAfter and the Lease
// names an epoch for the Provider).
func (g *LeaseGate) Armed() (uint64, string, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.armed || g.now().Sub(g.lastOK) > LeaseGateUnarmAfter {
		return 0, "", false
	}
	return g.epoch, g.nonce, true
}

// observe arms the gate from lease (nil: the Lease is gone, which unarms).
func (g *LeaseGate) observe(lease *coordinationv1.Lease) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.lastOK = g.now()
	g.armed = false
	if lease == nil {
		return
	}
	raw, ok := lease.Annotations[fencing.EpochAnnotation(g.cfg.ProviderUID)]
	if !ok {
		return
	}
	n, err := strconv.ParseUint(raw, 10, 64)
	if err != nil || n == 0 {
		return
	}
	g.epoch, g.nonce, g.armed = n, lease.Annotations[fencing.TermNonceAnnotation], true
}

// alive records a watch bookmark: the Lease is followed, unchanged.
func (g *LeaseGate) alive() {
	g.mu.Lock()
	g.lastOK = g.now()
	g.mu.Unlock()
}

// Allow reports whether grant may be relayed: always while unarmed; while
// armed, only when its body decodes and names an epoch counter at least the
// armed one. Nothing about the grant is verified.
func (g *LeaseGate) Allow(grant *providerv1.OperationGrant) error {
	if g == nil || grant == nil {
		return nil
	}
	armed, _, ok := g.Armed()
	if !ok {
		return nil
	}
	var b providerv1.GrantBody
	if err := (proto.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(grant.GetBody(), &b); err != nil {
		// Not this gate's to judge: the agent refuses it.
		return nil
	}
	if b.GetEpoch().GetCounter() >= armed {
		return nil
	}
	return staleEpoch(b.GetEpoch().GetCounter(), armed)
}

// staleEpoch is the refusal of a grant the gate stopped: FailedPrecondition
// with the STALE_EPOCH reason; nothing reached an agent.
func staleEpoch(got, armed uint64) error {
	st := status.New(codes.FailedPrecondition, "the grant's epoch "+strconv.FormatUint(got, 10)+
		" is below the epoch the manager's lease commits for this Provider ("+strconv.FormatUint(armed, 10)+"); it is not relayed")
	withInfo, err := st.WithDetails(&errdetails.ErrorInfo{Reason: StaleEpochReason, Domain: contracts.ErrorInfoDomain})
	if err != nil {
		return st.Err()
	}
	return withInfo.Err()
}

// Run follows the Lease until ctx ends: a quorum read, then a watch from its
// resourceVersion, again after every failure (with backoff). It returns when
// ctx is done.
func (g *LeaseGate) Run(ctx context.Context) {
	wait := leaseGateRetryMin
	for ctx.Err() == nil {
		rv, err := g.read(ctx)
		if err == nil {
			if g.watch(ctx, rv) {
				wait = leaseGateRetryMin
				continue
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		wait = min(2*wait, leaseGateRetryMax)
	}
}

// read is the quorum read that arms the gate; it returns the Lease's
// resourceVersion ("" when it is gone).
func (g *LeaseGate) read(ctx context.Context) (string, error) {
	rctx, cancel := context.WithTimeout(ctx, leaseGateRetryMax)
	defer cancel()
	lease, err := g.cfg.Leases.Get(rctx, g.cfg.Name, metav1.GetOptions{})
	switch {
	case err == nil:
		g.observe(lease)
		return lease.ResourceVersion, nil
	case apierrors.IsNotFound(err):
		g.observe(nil)
		return "", nil
	default:
		return "", err
	}
}

// watch runs one watch cycle from rv and reports whether it ended normally
// (the server or the cycle's timeout) rather than by a failure.
func (g *LeaseGate) watch(ctx context.Context, rv string) bool {
	timeout := int64(leaseGateWatchTimeout / time.Second)
	wctx, cancel := context.WithTimeout(ctx, leaseGateWatchTimeout+time.Second)
	defer cancel()
	w, err := g.cfg.Leases.Watch(wctx, metav1.ListOptions{
		FieldSelector:       fields.OneTermEqualSelector("metadata.name", g.cfg.Name).String(),
		ResourceVersion:     rv,
		TimeoutSeconds:      &timeout,
		AllowWatchBookmarks: true,
	})
	if err != nil {
		return false
	}
	defer w.Stop()
	for {
		select {
		case <-wctx.Done():
			return true
		case ev, open := <-w.ResultChan():
			if !open {
				return true
			}
			switch ev.Type {
			case watch.Added, watch.Modified:
				if l, ok := ev.Object.(*coordinationv1.Lease); ok && l.Name == g.cfg.Name {
					g.observe(l)
				}
			case watch.Deleted:
				g.observe(nil)
			case watch.Bookmark:
				g.alive()
			case watch.Error:
				return false
			}
		}
	}
}
