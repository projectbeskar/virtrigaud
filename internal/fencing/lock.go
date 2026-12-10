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

package fencing

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	coordinationv1client "k8s.io/client-go/kubernetes/typed/coordination/v1"
	"k8s.io/client-go/tools/leaderelection/resourcelock"
)

// termMargin is taken off the lease duration by the term-local guard: a
// term is treated as over this long before another candidate may take the
// Lease, so a write already on the wire when the term ends was sent inside
// it. It narrows the window; it is not the fence (the agents are).
const termMargin = 2 * time.Second

// LeaseLockConfig configures a LeaseLock.
type LeaseLockConfig struct {
	// Client reads and patches the Lease; every read goes to the API server
	// (a typed clientset has no cache).
	Client coordinationv1client.LeasesGetter
	// Namespace and Name locate the Lease (Name defaults to
	// LeaderElectionID).
	Namespace, Name string
	// Identity is this process's holder identity, unique per process.
	Identity string
	// Generation is the install's authority generation, written into a
	// Lease the lock creates.
	Generation uint64
	// OmitGeneration creates the Lease without the generation annotation.
	// A manager that holds every fencing Provider because it could not tell
	// the install's generation sets it, so that the next start cannot tell
	// either and holds again, instead of taking the generation it ran at
	// from the Lease.
	OmitGeneration bool
	// LeaseDuration is the election's lease duration (the term-local guard
	// counts it from the last successful renew).
	LeaseDuration time.Duration
	// EventRecorder records leader-election events; optional.
	EventRecorder resourcelock.EventRecorder
}

// LeaseLock is the leader-election lock of a fencing manager: a
// resourcelock.Interface over the manager's Lease whose Update is a JSON
// Patch with server-side tests on the holder, the term nonce, the lease
// transitions and the renew time it read, never a whole-object Update. On a
// holder change (acquisition, or the empty holder client-go writes on
// release) it rotates the term nonce. It never writes an epoch or the
// generation annotation (the acquisition does that), and it never deletes
// the Lease.
type LeaseLock struct {
	cfg LeaseLockConfig
	// gen is the generation a Lease the lock creates carries (cfg's, until
	// a restore ceremony moves it).
	gen atomic.Uint64

	mu sync.Mutex
	// lease is the Lease as last read or written.
	lease *coordinationv1.Lease
	// termNonce is the nonce this process wrote when it last became the
	// holder; empty while it does not hold the Lease.
	termNonce string
	// lastRenew is the boot-clock reading taken before the last successful
	// write that left this process the holder.
	lastRenew time.Duration
	// renewed reports whether lastRenew is set.
	renewed bool
	// now reads the boot clock (bootNow; a test may replace it).
	now func() (time.Duration, bool)
}

var _ resourcelock.Interface = (*LeaseLock)(nil)

// NewLeaseLock returns a LeaseLock for cfg.
func NewLeaseLock(cfg LeaseLockConfig) (*LeaseLock, error) {
	if cfg.Client == nil {
		return nil, errors.New("fencing lease lock: no client")
	}
	if cfg.Namespace == "" {
		return nil, errors.New("fencing lease lock: no namespace")
	}
	if cfg.Identity == "" {
		return nil, errors.New("fencing lease lock: no identity")
	}
	if cfg.Generation == 0 {
		return nil, errors.New("fencing lease lock: the authority generation must be at least 1")
	}
	if cfg.LeaseDuration <= termMargin {
		return nil, fmt.Errorf("fencing lease lock: the lease duration %s must exceed %s", cfg.LeaseDuration, termMargin)
	}
	if cfg.Name == "" {
		cfg.Name = LeaderElectionID
	}
	l := &LeaseLock{cfg: cfg, now: bootNow}
	l.gen.Store(cfg.Generation)
	return l, nil
}

// NewTermNonce returns a fresh 128-bit term nonce, hex encoded.
func NewTermNonce() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("read random term nonce: %w", err)
	}
	return hex.EncodeToString(b[:]), nil
}

// Get reads the Lease from the API server and returns its election record.
func (l *LeaseLock) Get(ctx context.Context) (*resourcelock.LeaderElectionRecord, []byte, error) {
	lease, err := l.cfg.Client.Leases(l.cfg.Namespace).Get(ctx, l.cfg.Name, metav1.GetOptions{})
	if err != nil {
		return nil, nil, err
	}
	l.mu.Lock()
	l.store(lease)
	l.mu.Unlock()
	record := resourcelock.LeaseSpecToLeaderElectionRecord(&lease.Spec)
	raw, err := json.Marshal(*record)
	if err != nil {
		return nil, nil, fmt.Errorf("encode leader election record: %w", err)
	}
	return record, raw, nil
}

// Create creates the Lease with ler, a fresh term nonce and the install's
// authority generation. It sets no epoch.
func (l *LeaseLock) Create(ctx context.Context, ler resourcelock.LeaderElectionRecord) error {
	nonce, err := NewTermNonce()
	if err != nil {
		return err
	}
	before, clockOK := l.now()
	lease, err := l.cfg.Client.Leases(l.cfg.Namespace).Create(ctx, &coordinationv1.Lease{
		ObjectMeta: metav1.ObjectMeta{
			Name:        l.cfg.Name,
			Namespace:   l.cfg.Namespace,
			Annotations: l.createAnnotations(nonce),
		},
		Spec: resourcelock.LeaderElectionRecordToLeaseSpec(&ler),
	}, metav1.CreateOptions{})
	if err != nil {
		return err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.store(lease)
	l.recordWrite(ler.HolderIdentity, nonce, before, clockOK)
	return nil
}

// createAnnotations are the annotations of a Lease the lock creates: the
// term nonce, and the generation unless the config omits it.
func (l *LeaseLock) createAnnotations(nonce string) map[string]string {
	a := map[string]string{TermNonceAnnotation: nonce}
	if !l.cfg.OmitGeneration {
		a[GenerationAnnotation] = strconv.FormatUint(l.gen.Load(), 10)
	}
	return a
}

// Update writes ler as a JSON Patch: tests on the holder, the term nonce,
// the lease transitions and the renew time as last read (or, for any of
// them the Lease does not carry, on its resourceVersion), then the spec
// fields of ler, and a fresh term nonce when the holder changes.
func (l *LeaseLock) Update(ctx context.Context, ler resourcelock.LeaderElectionRecord) error {
	l.mu.Lock()
	cached := l.lease
	l.mu.Unlock()
	if cached == nil {
		return errors.New("fencing lease lock: lease not initialised, call Get or Create first")
	}
	l.mu.Lock()
	known := l.termNonce
	l.mu.Unlock()
	patch, nonce, err := l.updatePatch(cached, ler, known)
	if err != nil {
		return err
	}
	body, err := patch.bytes()
	if err != nil {
		return err
	}
	before, clockOK := l.now()
	lease, err := l.cfg.Client.Leases(l.cfg.Namespace).Patch(ctx, l.cfg.Name, types.JSONPatchType, body, metav1.PatchOptions{})
	if err != nil {
		return err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.store(lease)
	if nonce == "" {
		nonce = lease.Annotations[TermNonceAnnotation]
		if ler.HolderIdentity != l.cfg.Identity || nonce != l.termNonce {
			// A renew that found another nonce cannot happen while the
			// tests hold; never treat it as this term.
			l.termNonce, l.renewed = "", false
			return nil
		}
	}
	l.recordWrite(ler.HolderIdentity, nonce, before, clockOK)
	return nil
}

// updatePatch builds Update's patch. known is the term nonce this process
// recorded for its term (empty when it does not know one). nonce is the
// fresh term nonce the patch writes, or empty when it keeps the Lease's.
func (l *LeaseLock) updatePatch(cached *coordinationv1.Lease, ler resourcelock.LeaderElectionRecord,
	known string) (*jsonPatch, string, error) {
	p := &jsonPatch{}
	needRV := false
	cachedHolder := ""
	if !mutationOff(guardLeaseRenewTests) {
		if h := cached.Spec.HolderIdentity; h != nil {
			cachedHolder = *h
			p.testStr("/spec/holderIdentity", *h)
		} else {
			needRV = true
		}
		if t := cached.Spec.LeaseTransitions; t != nil {
			p.num(opTest, "/spec/leaseTransitions", int64(*t))
		} else {
			needRV = true
		}
		if r := cached.Spec.RenewTime; r != nil {
			p.testStr("/spec/renewTime", r.UTC().Format(metav1.RFC3339Micro))
		} else {
			needRV = true
		}
		if n, ok := cached.Annotations[TermNonceAnnotation]; ok {
			p.testStr(annotationPath(TermNonceAnnotation), n)
		} else {
			needRV = true
		}
		if needRV {
			p.testStr("/metadata/resourceVersion", cached.ResourceVersion)
		}
	} else if h := cached.Spec.HolderIdentity; h != nil {
		cachedHolder = *h
	}

	spec := resourcelock.LeaderElectionRecordToLeaseSpec(&ler)
	p.str(opAdd, "/spec/holderIdentity", *spec.HolderIdentity)
	p.num(opAdd, "/spec/leaseDurationSeconds", int64(*spec.LeaseDurationSeconds))
	p.str(opAdd, "/spec/acquireTime", spec.AcquireTime.UTC().Format(metav1.RFC3339Micro))
	p.str(opAdd, "/spec/renewTime", spec.RenewTime.UTC().Format(metav1.RFC3339Micro))
	p.num(opAdd, "/spec/leaseTransitions", int64(*spec.LeaseTransitions))
	if spec.PreferredHolder != nil {
		p.str(opAdd, "/spec/preferredHolder", *spec.PreferredHolder)
	}
	if spec.Strategy != nil {
		p.str(opAdd, "/spec/strategy", string(*spec.Strategy))
	}

	cachedNonce, hasNonce := cached.Annotations[TermNonceAnnotation]
	// Keep the nonce only on a renew of the term this process knows. A
	// write by this identity under a nonce it never recorded (its taking
	// write applied but the response was lost) starts a new term instead
	// of renewing one it cannot name.
	keep := cachedHolder == ler.HolderIdentity && hasNonce
	if keep && ler.HolderIdentity == l.cfg.Identity && !mutationOff(guardRotateUnknownTerm) {
		keep = known != "" && cachedNonce == known
	}
	if keep {
		return p, "", p.err
	}
	nonce, err := NewTermNonce()
	if err != nil {
		return nil, "", err
	}
	switch {
	case cached.Annotations == nil:
		// Guarded by the resourceVersion test above: the Lease has no
		// annotation at all, so this adds the map with the nonce only.
		p.strMap(opAdd, "/metadata/annotations", map[string]string{TermNonceAnnotation: nonce})
	case hasNonce:
		p.str(opReplace, annotationPath(TermNonceAnnotation), nonce)
	default:
		p.str(opAdd, annotationPath(TermNonceAnnotation), nonce)
	}
	return p, nonce, p.err
}

// store caches lease and drops the term when this process no longer holds
// it. Called with mu held.
func (l *LeaseLock) store(lease *coordinationv1.Lease) {
	l.lease = lease.DeepCopy()
	holder := ""
	if lease.Spec.HolderIdentity != nil {
		holder = *lease.Spec.HolderIdentity
	}
	if holder != l.cfg.Identity || lease.Annotations[TermNonceAnnotation] != l.termNonce {
		l.termNonce, l.renewed = "", false
	}
}

// recordWrite records a successful write of holder with term nonce nonce,
// sent at boot-clock reading before. Called with mu held.
func (l *LeaseLock) recordWrite(holder, nonce string, before time.Duration, clockOK bool) {
	if holder != l.cfg.Identity || nonce == "" {
		l.termNonce, l.renewed = "", false
		return
	}
	l.termNonce = nonce
	l.lastRenew, l.renewed = before, clockOK
}

// Term returns the term nonce this process holds the Lease under, and
// whether its term is still current by the term-local guard: it holds the
// Lease as last written or read and, on the boot clock, less than the lease
// duration minus a margin has passed since its last successful renew
// started. It narrows the window in which a deposed leader writes; it is not
// a fence.
func (l *LeaseLock) Term() (string, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.termNonce == "" {
		return "", false
	}
	if mutationOff(guardTermLocal) {
		return l.termNonce, true
	}
	now, ok := l.now()
	if !ok || !l.renewed || now >= l.lastRenew+l.cfg.LeaseDuration-termMargin {
		return l.termNonce, false
	}
	return l.termNonce, true
}

// Identity returns the holder identity.
func (l *LeaseLock) Identity() string { return l.cfg.Identity }

// Describe names the Lease.
func (l *LeaseLock) Describe() string { return l.cfg.Namespace + "/" + l.cfg.Name }

// Namespace is the Lease's namespace.
func (l *LeaseLock) Namespace() string { return l.cfg.Namespace }

// Name is the Lease's name.
func (l *LeaseLock) Name() string { return l.cfg.Name }

// Generation is the install's authority generation: the one the lock was
// built with, or the one a restore ceremony moved it to.
func (l *LeaseLock) Generation() uint64 { return l.gen.Load() }

// setGeneration moves the generation a Lease the lock creates carries to g
// (never lower).
func (l *LeaseLock) setGeneration(g uint64) {
	for {
		cur := l.gen.Load()
		if g <= cur || l.gen.CompareAndSwap(cur, g) {
			return
		}
	}
}

// endTerm forgets this process's term at once: the restore ceremony rotated
// the term nonce on the Lease, so nothing may be written under the old one.
// The next renew finds the Lease held by this identity under a nonce it does
// not know and starts a new term (rotating the nonce again), as after a
// lost response.
func (l *LeaseLock) endTerm() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.termNonce, l.renewed = "", false
}

// RecordEvent records a leader-election event on the Lease.
func (l *LeaseLock) RecordEvent(s string) {
	if l.cfg.EventRecorder == nil {
		return
	}
	l.mu.Lock()
	meta := metav1.ObjectMeta{Name: l.cfg.Name, Namespace: l.cfg.Namespace}
	if l.lease != nil {
		meta = *l.lease.ObjectMeta.DeepCopy()
	}
	l.mu.Unlock()
	subject := &coordinationv1.Lease{ObjectMeta: meta}
	subject.Kind = "Lease"
	subject.APIVersion = coordinationv1.SchemeGroupVersion.String()
	l.cfg.EventRecorder.Eventf(subject, corev1.EventTypeNormal, "LeaderElection", "%v %v", l.cfg.Identity, s)
}
