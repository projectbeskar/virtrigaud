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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	coordinationv1 "k8s.io/api/coordination/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"

	"github.com/projectbeskar/virtrigaud/internal/fencing"
	obsmetrics "github.com/projectbeskar/virtrigaud/internal/obs/metrics"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// grantAt is an unsigned version 3 grant whose body names epoch counter c.
func grantAt(t *testing.T, c uint64) *providerv1.OperationGrant {
	t.Helper()
	return grantAtVersion(t, 3, c)
}

// grantAtVersion is an unsigned grant of version v naming epoch counter c.
func grantAtVersion(t *testing.T, v uint32, c uint64) *providerv1.OperationGrant {
	t.Helper()
	b, err := proto.Marshal(&providerv1.GrantBody{GrantVersion: v, Epoch: &providerv1.Epoch{Counter: c, Holder: make([]byte, 16)}})
	require.NoError(t, err)
	return &providerv1.OperationGrant{Body: b, Signature: []byte("sig"), SignerCertChain: [][]byte{[]byte("leaf")}}
}

// leaseWith is the manager's Lease committing epoch for uid.
func leaseWith(uid, epoch string) *coordinationv1.Lease {
	return &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Name: fencing.LeaderElectionID, Namespace: "mgr",
		Annotations: map[string]string{fencing.EpochAnnotation(uid): epoch, fencing.TermNonceAnnotation: "n1"}}}
}

// TestLeaseGate_ArmsAndFilters: the gate arms from a quorum read of the
// manager's Lease with the Provider's own epoch, follows it by watch, stops
// grants below the armed epoch (STALE_EPOCH, nothing relayed), and unarms
// without a read for LeaseGateUnarmAfter or when the Lease names no epoch.
func TestLeaseGate_ArmsAndFilters(t *testing.T) {
	cs := k8sfake.NewClientset(leaseWith("p-uid", "7"))
	now := time.Now()
	g, err := NewLeaseGate(LeaseGateConfig{Leases: cs.CoordinationV1().Leases("mgr"), Name: fencing.LeaderElectionID, ProviderUID: "p-uid",
		Now: func() time.Time { return now }})
	require.NoError(t, err)
	_, _, armed := g.Armed()
	require.False(t, armed, "unarmed before the first read")
	require.NoError(t, g.Allow(grantAt(t, 1)), "an unarmed gate relays everything")

	_, err = g.read(context.Background())
	require.NoError(t, err)
	e, nonce, armed := g.Armed()
	require.True(t, armed)
	assert.Equal(t, uint64(7), e)
	assert.Equal(t, "n1", nonce)
	require.NoError(t, g.Allow(grantAt(t, 7)))
	require.NoError(t, g.Allow(grantAt(t, 9)))
	err = g.Allow(grantAt(t, 6))
	require.Error(t, err)
	assert.Equal(t, codes.FailedPrecondition, status.Code(err))
	assert.True(t, contracts.HasErrorInfoReason(err, StaleEpochReason))
	require.NoError(t, g.Allow(&providerv1.OperationGrant{Body: []byte{0xff}}), "an undecodable body is the agent's to refuse")

	now = now.Add(LeaseGateUnarmAfter + time.Second)
	require.NoError(t, g.Allow(grantAt(t, 6)), "no read for too long: unarmed")

	g.observe(leaseWith("other-uid", "9"))
	_, _, armed = g.Armed()
	assert.False(t, armed, "no epoch for this Provider")
	g.observe(nil)
	_, _, armed = g.Armed()
	assert.False(t, armed, "the Lease is gone")
}

// TestLeaseGate_FollowsByWatch: Run arms the gate and follows a newer epoch
// committed on the Lease.
func TestLeaseGate_FollowsByWatch(t *testing.T) {
	cs := k8sfake.NewClientset(leaseWith("p-uid", "3"))
	// The fake's watch ignores the resourceVersion the gate watches from,
	// so an update made before the watch is registered would be lost (a
	// real API server replays it). Register the tracker's watch here and
	// signal only once it is in place.
	watching := make(chan struct{}, 1)
	cs.PrependWatchReactor("leases", func(a clienttesting.Action) (bool, watch.Interface, error) {
		w, err := cs.Tracker().Watch(a.GetResource(), a.GetNamespace())
		if err == nil {
			select {
			case watching <- struct{}{}:
			default:
			}
		}
		return true, w, err
	})
	g, err := NewLeaseGate(LeaseGateConfig{Leases: cs.CoordinationV1().Leases("mgr"), Name: fencing.LeaderElectionID, ProviderUID: "p-uid"})
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { g.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()
	require.Eventually(t, func() bool { e, _, ok := g.Armed(); return ok && e == 3 }, 5*time.Second, 10*time.Millisecond)
	select {
	case <-watching:
	case <-time.After(5 * time.Second):
		t.Fatal("the gate never started watching the Lease")
	}
	_, err = cs.CoordinationV1().Leases("mgr").Update(context.Background(), leaseWith("p-uid", "5"), metav1.UpdateOptions{})
	require.NoError(t, err)
	require.Eventually(t, func() bool { e, _, ok := g.Armed(); return ok && e == 5 }, 5*time.Second, 10*time.Millisecond)
}

// TestLeaseGate_ProviderStopsStaleGrants: an armed Provider answers a host
// authority call whose grant is below its armed epoch itself, and the agent
// receives nothing; a grant at the epoch is relayed.
func TestLeaseGate_ProviderStopsStaleGrants(t *testing.T) {
	p := newPKI(t)
	a := newAuthorityAgent(t, p, "host-a")
	cs := k8sfake.NewClientset(leaseWith("p-uid", "7"))
	g, err := NewLeaseGate(LeaseGateConfig{Leases: cs.CoordinationV1().Leases("mgr"), Name: fencing.LeaderElectionID, ProviderUID: "p-uid"})
	require.NoError(t, err)
	_, err = g.read(context.Background())
	require.NoError(t, err)
	cc := served(t, newProvider(t, p, Options{LeaseGate: g}, a))
	ha := providerv1.NewHostAuthorityClient(cc)
	nonce := make([]byte, nonceLen)
	_, err = ha.LedgerMark(ctx(t), &providerv1.LedgerMarkRequest{TargetHostId: "host-a", AnswerNonce: nonce, Grant: grantAt(t, 6)})
	require.Error(t, err)
	assert.True(t, contracts.HasErrorInfoReason(err, StaleEpochReason))
	assert.Empty(t, a.received(), "nothing below the armed epoch reaches the agent")
	_, err = ha.LedgerMark(ctx(t), &providerv1.LedgerMarkRequest{TargetHostId: "host-a", AnswerNonce: nonce, Grant: grantAt(t, 7)})
	require.NoError(t, err)
	assert.Len(t, a.received(), 1)
}

// TestFencingRoutes_ActivateRouted: the Provider (a development build)
// routes Activate to the addressed agent byte for byte.
func TestFencingRoutes_ActivateRouted(t *testing.T) {
	_, routed := authorityRoutes[providerv1.HostAuthority_Activate_FullMethodName]
	assert.True(t, routed)
	p := newPKI(t)
	a := newAuthorityAgent(t, p, "host-a")
	cc := served(t, newProvider(t, p, Options{}, a))
	req := &providerv1.ActivateRequest{TargetHostId: "host-a", AnswerNonce: make([]byte, nonceLen), Grant: grantAt(t, 4),
		AfterOpId: make([]byte, 16)}
	raw := mustMarshal(t, req)
	_, err := invokeRaw(t, cc, providerv1.HostAuthority_Activate_FullMethodName, raw)
	require.NoError(t, err)
	got := a.received()
	require.Len(t, got, 1)
	assert.Equal(t, raw, got[0].raw)
}

// TestLeaseGate_IdentityGrantsRelayed: an armed gate relays a grant of another
// version than 3 (a host in identity mode) whatever its epoch counter (guard
// lease-gate-fencing-grants-only).
func TestLeaseGate_IdentityGrantsRelayed(t *testing.T) {
	cs := k8sfake.NewClientset(leaseWith("p-uid", "7"))
	g, err := NewLeaseGate(LeaseGateConfig{Leases: cs.CoordinationV1().Leases("mgr"), Name: fencing.LeaderElectionID, ProviderUID: "p-uid"})
	require.NoError(t, err)
	_, err = g.read(context.Background())
	require.NoError(t, err)
	_, _, armed := g.Armed()
	require.True(t, armed)
	require.NoError(t, g.Allow(grantAtVersion(t, 2, 1)), "a version 2 grant below the armed epoch")
	require.NoError(t, g.Allow(grantAtVersion(t, 1, 1)), "a version 1 grant below the armed epoch")
	require.Error(t, g.Allow(grantAtVersion(t, 3, 1)))
}

// TestLeaseGate_StateReasons: the gate reports why it is unarmed: forbidden
// (no grant on the Lease), no epoch for the Provider, the Lease missing, or
// not read recently.
func TestLeaseGate_StateReasons(t *testing.T) {
	now := time.Now()
	g, err := NewLeaseGate(LeaseGateConfig{Leases: k8sfake.NewClientset().CoordinationV1().Leases("mgr"), Name: fencing.LeaderElectionID,
		ProviderUID: "p-uid", Now: func() time.Time { return now }})
	require.NoError(t, err)
	state := func() string { g.mu.Lock(); defer g.mu.Unlock(); return g.stateLocked() }
	assert.Equal(t, obsmetrics.LeaseGateUnread, state())
	g.failed("read", apierrors.NewForbidden(schema.GroupResource{Group: "coordination.k8s.io", Resource: "leases"}, "x", errors.New("no")))
	assert.Equal(t, obsmetrics.LeaseGateForbidden, state())
	g.observe(leaseWith("p-uid", "4"))
	assert.Equal(t, obsmetrics.LeaseGateArmed, state())
	now = now.Add(LeaseGateUnarmAfter + time.Second)
	assert.Equal(t, obsmetrics.LeaseGateUnread, state(), "armed state expires")
	g.observe(leaseWith("other", "4"))
	assert.Equal(t, obsmetrics.LeaseGateNoEpoch, state())
	g.observe(nil)
	assert.Equal(t, obsmetrics.LeaseGateLeaseMissing, state())
	g.failed("watch", errors.New("connection refused"))
	assert.Equal(t, obsmetrics.LeaseGateUnread, state())
}
