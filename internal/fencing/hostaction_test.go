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
	"encoding/hex"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	infrav1alpha1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1alpha1"
	infrav1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// hostActionFixture is a recovery fixture with the Host CRD, a Host of the
// fixture's Provider, and a reconciler with the host action executor.
type hostActionFixture struct {
	*recFixture
	x    *HostActionExecutor
	mono time.Time
	now  time.Time
}

// The enrolments and stores of the host action tests.
var (
	haEnrolment  = []byte("enrolment-0001ab")
	haEnrolment2 = []byte("enrolment-0002cd")
	haStore      = []byte("store-id-000001a")
	haStore2     = []byte("store-id-000002b")
)

// newHostActionFixture builds the fixture with Hosts h1 and h2 of the
// fixture's Provider and h-other of another Provider.
func newHostActionFixture(t *testing.T) *hostActionFixture {
	t.Helper()
	cfg := recoveryEnv(t)
	var hostErr error
	hostCRDOnce.Do(func() {
		_, hostErr = envtest.InstallCRDs(cfg, envtest.CRDInstallOptions{
			Paths:              []string{filepath.Join("..", "..", "config", "crd", "bases", "infra.virtrigaud.io_hosts.yaml")},
			ErrorIfPathMissing: true,
		})
	})
	require.NoError(t, hostErr)
	f := &hostActionFixture{recFixture: newRecFixture(t), mono: time.Now(), now: time.Now()}
	for name, provider := range map[string]string{"h1": f.provider.Name, "h2": f.provider.Name, "h-other": "elsewhere"} {
		require.NoError(t, f.cl.Create(context.Background(), &infrav1beta1.Host{ObjectMeta: metav1.ObjectMeta{Namespace: f.ns, Name: name},
			Spec: infrav1beta1.HostSpec{ProviderRef: infrav1beta1.LocalObjectReference{Name: provider},
				PoolRef: infrav1beta1.LocalObjectReference{Name: "pool"}, Endpoint: "grpc://" + name + ".invalid:9443"}}))
	}
	f.restart()
	return f
}

// restart replaces the executor (a manager restart keeps nothing in memory).
func (f *hostActionFixture) restart() {
	f.x = &HostActionExecutor{Authority: f.auth, Records: f.log.log, Client: f.cl,
		Now: func() time.Time { return f.now }, Monotonic: func() time.Time { return f.mono }}
	f.r.HostActions = f.x
}

// reconcile reconciles req once.
func (f *hostActionFixture) reconcile(req *infrav1alpha1.FencingRecoveryRequest) *infrav1alpha1.FencingRecoveryRequest {
	f.t.Helper()
	_, _ = f.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: req.Namespace, Name: req.Name}})
	return f.get(req)
}

// fileApproved files a request of action for hosts by alice, approved by
// bob (edit adjusts it), and reconciles it past the APIService settle
// interval: it is consumed and Executing.
func (f *hostActionFixture) fileApproved(name string, action infrav1alpha1.FencingRecoveryAction, hosts []string,
	edit func(*infrav1alpha1.FencingRecoveryRequest)) *infrav1alpha1.FencingRecoveryRequest {
	f.t.Helper()
	req := f.file(alice, name, func(r *infrav1alpha1.FencingRecoveryRequest) {
		r.Spec.Action, r.Spec.Hosts = action, hosts
		if edit != nil {
			edit(r)
		}
	})
	f.approve(bob, req, infrav1alpha1.DecisionApprove, nil)
	return req
}

// settle moves the settle clock past the settle interval.
func (f *hostActionFixture) settle() { f.mono = f.mono.Add(APIServiceSettleInterval + time.Second) }

// consumed reports whether the Provider's log records req as consumed.
func (f *hostActionFixture) consumed(req *infrav1alpha1.FencingRecoveryRequest) bool {
	f.t.Helper()
	h, err := f.auth.RecoveryHistory(context.Background(), string(f.provider.UID))
	require.NoError(f.t, err)
	return h.Consumed[string(req.UID)]
}

// execCond is the request's Execution condition.
func execCond(t *testing.T, req *infrav1alpha1.FencingRecoveryRequest) metav1.Condition {
	t.Helper()
	c := meta.FindStatusCondition(req.Status.Conditions, RecoveryConditionExecution)
	require.NotNil(t, c, "phase %s", req.Status.Phase)
	return *c
}

// hostStep is host's step in req's status.
func hostStep(req *infrav1alpha1.FencingRecoveryRequest, host string) infrav1alpha1.RecoveryHostStep {
	for _, h := range req.Status.Hosts {
		if h.Name == host {
			return h.Step
		}
	}
	return ""
}

// haView is a host answer's view under enrolment and store.
func haView(enrolment, store []byte) HostActionView {
	return HostActionView{EnrolmentID: enrolment, StoreID: store}
}

// A quarantine: consumed only after the APIService settled (guard
// fencing-host-action-apiservice), the host's record written from its
// signed answer before the grant (the record names the answer's enrolment
// and store; a later answer under another store does not replace it: guard
// fencing-host-action-once), the grant names what the record names, and the
// request completes when the host answers QUARANTINED. A restarted executor
// re-reads the consumption and the record from the log and delivers again.
func TestHostAction_QuarantineEndToEnd(t *testing.T) {
	ctx := context.Background()
	f := newHostActionFixture(t)
	req := f.fileApproved("quarantine", infrav1alpha1.ActionQuarantine, []string{"h1"}, nil)
	req = f.reconcile(req)
	require.Equal(t, infrav1alpha1.PhaseApproved, req.Status.Phase)
	assert.Equal(t, ReasonAPIServiceSettling, execCond(t, req).Reason)
	assert.False(t, f.consumed(req), "nothing is consumed before the APIService settled")

	f.settle()
	req = f.reconcile(req)
	require.Equal(t, infrav1alpha1.PhaseExecuting, req.Status.Phase, execCond(t, req).Message)
	require.True(t, f.consumed(req))
	assert.Equal(t, infrav1alpha1.HostStepPending, hostStep(req, "h1"))
	uid := string(f.provider.UID)
	require.True(t, f.x.Pending(uid, "h1"))
	assert.False(t, f.x.Pending(uid, "h2"), "only the hosts the request names")

	a, ok := f.x.Take(ctx, uid, "h1", haView(haEnrolment, haStore))
	require.True(t, ok)
	assert.Equal(t, HostActionQuarantine, a.Action)
	assert.Equal(t, haStore, a.StoreID)
	assert.Equal(t, haEnrolment, a.EnrolmentID)
	assert.Nil(t, a.Record, "a quarantine carries no record")
	assert.Equal(t, string(req.UID), a.RequestUID)
	digest, err := SpecDigest(req.Spec)
	require.NoError(t, err)
	assert.Equal(t, digest, hex.EncodeToString(a.SpecDigest))
	te, _, ok := f.auth.TermEpoch(uid)
	require.True(t, ok)
	assert.Equal(t, te.Counter, a.Epoch.Counter)
	recs, err := f.auth.HostActionRecords(ctx, uid, string(req.UID))
	require.NoError(t, err)
	require.Contains(t, recs, "h1")
	assert.Equal(t, hex.EncodeToString(haStore), recs["h1"].HostAction.StoreID)
	assert.LessOrEqual(t, recs["h1"].Position.Seq, a.EALSeq, "the grant is issued at or after the record")
	f.x.Delivered(uid, "h1", false, false, "no signed answer")

	// A restart: the run is read again from the log; the record stays the
	// one written first, whatever a later answer shows.
	f.restart()
	req = f.reconcile(req)
	require.Equal(t, infrav1alpha1.PhaseExecuting, req.Status.Phase)
	a, ok = f.x.Take(ctx, uid, "h1", haView(haEnrolment2, haStore2))
	require.True(t, ok)
	assert.Equal(t, haStore, a.StoreID, "the grant names the record's store")
	assert.Equal(t, haEnrolment, a.EnrolmentID)
	recs, err = f.auth.HostActionRecords(ctx, uid, string(req.UID))
	require.NoError(t, err)
	assert.Len(t, recs, 1)
	f.x.Delivered(uid, "h1", true, false, "the host quarantined its store")
	req = f.reconcile(req)
	require.Equal(t, infrav1alpha1.PhaseCompleted, req.Status.Phase, execCond(t, req).Message)
	assert.Equal(t, infrav1alpha1.HostStepApplied, hostStep(req, "h1"))
	assert.False(t, f.x.Pending(uid, "h1"))
}

// A host the host refuses for good (another store) fails the request
// (guard fencing-host-action-refusal-final); a host that never answers by
// notAfter fails it too (guard fencing-host-action-deadline).
func TestHostAction_RefusalAndDeadline(t *testing.T) {
	ctx := context.Background()
	f := newHostActionFixture(t)
	uid := string(f.provider.UID)
	req := f.fileApproved("quarantine-two", infrav1alpha1.ActionQuarantine, []string{"h1", "h2"}, nil)
	f.reconcile(req)
	f.settle()
	req = f.reconcile(req)
	require.Equal(t, infrav1alpha1.PhaseExecuting, req.Status.Phase, execCond(t, req).Message)
	_, ok := f.x.Take(ctx, uid, "h1", haView(haEnrolment, haStore))
	require.True(t, ok)
	f.x.Delivered(uid, "h1", false, true, "the host refused (PRECONDITION_FAILED)")
	_, ok = f.x.Take(ctx, uid, "h1", haView(haEnrolment, haStore))
	assert.False(t, ok, "a host that failed for good gets nothing more")
	req = f.reconcile(req)
	require.Equal(t, infrav1alpha1.PhaseExecuting, req.Status.Phase, "h2 is still pending")
	assert.Equal(t, infrav1alpha1.HostStepFailed, hostStep(req, "h1"))

	f.now = req.Spec.NotAfter.Add(time.Second)
	req = f.reconcile(req)
	require.Equal(t, infrav1alpha1.PhaseFailed, req.Status.Phase)
	assert.Equal(t, ReasonHostActionFailed, execCond(t, req).Reason)
	assert.Equal(t, infrav1alpha1.HostStepFailed, hostStep(req, "h2"))
}

// A failed delivery that is not final is retried after the host's back-off,
// not at once.
func TestHostAction_RetryBackoff(t *testing.T) {
	ctx := context.Background()
	f := newHostActionFixture(t)
	uid := string(f.provider.UID)
	req := f.fileApproved("quarantine-retry", infrav1alpha1.ActionQuarantine, []string{"h1"}, nil)
	f.reconcile(req)
	f.settle()
	f.reconcile(req)
	_, ok := f.x.Take(ctx, uid, "h1", haView(haEnrolment, haStore))
	require.True(t, ok)
	_, ok = f.x.Take(ctx, uid, "h1", haView(haEnrolment, haStore))
	require.False(t, ok, "one attempt at a time")
	f.x.Delivered(uid, "h1", false, false, "no signed answer")
	_, ok = f.x.Take(ctx, uid, "h1", haView(haEnrolment, haStore))
	require.False(t, ok, "within the back-off")
	f.mono = f.mono.Add(hostActionRetryMin + time.Second)
	_, ok = f.x.Take(ctx, uid, "h1", haView(haEnrolment, haStore))
	require.True(t, ok)
}

// A request naming a Host of another Provider is rejected before anything
// is consumed (guard fencing-host-action-host-of-provider); so is one naming
// a Host that does not exist.
func TestHostAction_HostsOfTheProvider(t *testing.T) {
	f := newHostActionFixture(t)
	for name, host := range map[string]string{"other": "h-other", "missing": "h-missing"} {
		req := f.fileApproved("q-"+name, infrav1alpha1.ActionQuarantine, []string{host}, nil)
		req = f.reconcile(req)
		require.Equal(t, infrav1alpha1.PhaseRejected, req.Status.Phase, name)
		assert.Equal(t, ReasonPreconditionFailed, execCond(t, req).Reason)
		assert.False(t, f.consumed(req), name)
	}
}

// A fence forces a new acquisition after the consumption (guard
// fencing-force-acquire-forgets: the term's epoch counter rises), writes
// each host's record naming the new counter, and a host is applied only once
// it activated that epoch or a later one (guard
// fencing-host-action-fence-epoch). A fence carries no administrative grant.
func TestHostAction_Fence(t *testing.T) {
	ctx := context.Background()
	f := newHostActionFixture(t)
	uid := string(f.provider.UID)
	before, _, ok := f.auth.TermEpoch(uid)
	require.True(t, ok)
	req := f.fileApproved("fence", infrav1alpha1.ActionFence, []string{"h1"}, nil)
	f.reconcile(req)
	f.settle()
	req = f.reconcile(req)
	require.Equal(t, infrav1alpha1.PhaseExecuting, req.Status.Phase, execCond(t, req).Message)
	after, _, ok := f.auth.TermEpoch(uid)
	require.True(t, ok)
	require.Greater(t, after.Counter, before.Counter, "a new epoch was acquired")
	assert.NotEqual(t, before.Holder, after.Holder)

	_, ok = f.x.Take(ctx, uid, "h1", haView(haEnrolment, haStore))
	assert.False(t, ok, "a fence sends no administrative grant")
	f.x.Observe(ctx, uid, "h1", HostActionView{EnrolmentID: haEnrolment, StoreID: haStore, Activated: before})
	recs, err := f.auth.HostActionRecords(ctx, uid, string(req.UID))
	require.NoError(t, err)
	require.Contains(t, recs, "h1")
	assert.Equal(t, after.Counter, recs["h1"].HostAction.Counter)
	assert.Empty(t, recs["h1"].HostAction.StoreID, "a fence names no store")
	req = f.reconcile(req)
	require.Equal(t, infrav1alpha1.PhaseExecuting, req.Status.Phase, "the host still runs the old epoch")

	f.x.Observe(ctx, uid, "h1", HostActionView{EnrolmentID: haEnrolment, StoreID: haStore, Activated: after})
	req = f.reconcile(req)
	require.Equal(t, infrav1alpha1.PhaseCompleted, req.Status.Phase, execCond(t, req).Message)

	// A restart after the records: no second acquisition is needed for the
	// run (the counter comes from the records).
	f.restart()
	run, err := f.x.runOf(ctx, req, req.Status.SpecDigest)
	require.NoError(t, err)
	assert.Equal(t, after.Counter, run.fence)
}

// A jump approval is consumed only while the term's epoch counter is the
// target counter (guard fencing-host-action-jump-target): below it the
// request waits, above it it is rejected. Its grant carries the host's
// record (a host action record naming the target counter and the store) and
// is issued under the term's epoch; once the term moved, the host fails for
// good.
func TestHostAction_JumpApproval(t *testing.T) {
	ctx := context.Background()
	f := newHostActionFixture(t)
	uid := string(f.provider.UID)
	te, _, ok := f.auth.TermEpoch(uid)
	require.True(t, ok)
	jump := func(name string, target uint64) *infrav1alpha1.FencingRecoveryRequest {
		return f.fileApproved(name, infrav1alpha1.ActionJumpApproval, nil, func(r *infrav1alpha1.FencingRecoveryRequest) {
			r.Spec.Parameters = &infrav1alpha1.RecoveryParameters{JumpApproval: &infrav1alpha1.JumpApprovalParameters{Host: "h1",
				TargetCounter: int64(target)}} // #nosec G115 -- test counters are small
		})
	}
	ahead := f.reconcile(jump("jump-ahead", te.Counter+5))
	require.Equal(t, infrav1alpha1.PhaseApproved, ahead.Status.Phase)
	assert.Equal(t, ReasonPreconditionFailed, execCond(t, ahead).Reason)
	behind := f.reconcile(jump("jump-behind", te.Counter-1))
	require.Equal(t, infrav1alpha1.PhaseRejected, behind.Status.Phase)

	req := jump("jump", te.Counter)
	f.reconcile(req)
	f.settle()
	req = f.reconcile(req)
	require.Equal(t, infrav1alpha1.PhaseExecuting, req.Status.Phase, execCond(t, req).Message)
	a, ok := f.x.Take(ctx, uid, "h1", haView(haEnrolment, haStore))
	require.True(t, ok)
	assert.Equal(t, HostActionJumpApproval, a.Action)
	assert.Equal(t, te.Counter, a.Epoch.Counter)
	require.NotNil(t, a.Record)
	blob := &providerv1.SignedBlob{}
	require.NoError(t, proto.Unmarshal(a.Record, blob))
	m := &providerv1.EALRecord{}
	require.NoError(t, proto.Unmarshal(blob.GetBody(), m))
	assert.Equal(t, providerv1.EALRecordKind_EAL_RECORD_KIND_HOST_ACTION, m.GetKind())
	assert.Equal(t, "h1", m.GetHostId())
	assert.Equal(t, haEnrolment, m.GetEnrolmentId())
	assert.Equal(t, string(req.UID), m.GetRequestUid())
	assert.Equal(t, te.Counter, m.GetHostAction().GetTargetCounter())
	assert.Equal(t, haStore, m.GetHostAction().GetStoreId())
	assert.Equal(t, a.SpecDigest, m.GetSpecDigest())
	f.x.Delivered(uid, "h1", false, false, "no signed answer")

	// The term moves past the target counter: the approval can never be
	// used, the host fails for good.
	_, err := f.auth.ForceAcquire(ctx, uid)
	require.NoError(t, err)
	f.mono = f.mono.Add(hostActionRetryMax)
	_, ok = f.x.Take(ctx, uid, "h1", haView(haEnrolment, haStore))
	require.False(t, ok)
	req = f.reconcile(req)
	require.Equal(t, infrav1alpha1.PhaseFailed, req.Status.Phase, execCond(t, req).Message)
}

// A re-enrolment writes the host's record and then opens its re-key window
// (the Host's re-key request annotation); the host is applied once it
// answers under another enrolment than its record's (guard
// fencing-host-action-reenrol-changed).
func TestHostAction_Reenrol(t *testing.T) {
	ctx := context.Background()
	f := newHostActionFixture(t)
	uid := string(f.provider.UID)
	req := f.fileApproved("reenrol", infrav1alpha1.ActionReenrol, []string{"h1"}, nil)
	f.reconcile(req)
	f.settle()
	req = f.reconcile(req)
	require.Equal(t, infrav1alpha1.PhaseExecuting, req.Status.Phase, execCond(t, req).Message)
	host := &infrav1beta1.Host{}
	require.NoError(t, f.cl.Get(ctx, client.ObjectKey{Namespace: f.ns, Name: "h1"}, host))
	assert.Empty(t, host.Annotations[infrav1beta1.HostRekeyRequestAnnotation], "no window before the host's record")

	f.x.Observe(ctx, uid, "h1", haView(haEnrolment, haStore))
	req = f.reconcile(req)
	require.NoError(t, f.cl.Get(ctx, client.ObjectKey{Namespace: f.ns, Name: "h1"}, host))
	assert.Equal(t, f.now.UTC().Truncate(time.Second).Format(time.RFC3339), host.Annotations[infrav1beta1.HostRekeyRequestAnnotation])
	require.Equal(t, infrav1alpha1.PhaseExecuting, req.Status.Phase)

	f.x.Observe(ctx, uid, "h1", haView(haEnrolment, haStore))
	req = f.reconcile(req)
	require.Equal(t, infrav1alpha1.PhaseExecuting, req.Status.Phase, "the same enrolment")
	f.x.Observe(ctx, uid, "h1", haView(haEnrolment2, haStore))
	req = f.reconcile(req)
	require.Equal(t, infrav1alpha1.PhaseCompleted, req.Status.Phase, execCond(t, req).Message)
}

// A request the log consumed with another spec digest is never executed
// (guard fencing-host-action-consumed-spec).
func TestHostAction_ConsumedWithAnotherSpec(t *testing.T) {
	ctx := context.Background()
	f := newHostActionFixture(t)
	req := f.fileApproved("quarantine-spec", infrav1alpha1.ActionQuarantine, []string{"h1"}, nil)
	other := hex.EncodeToString(make([]byte, 32))
	id := IdentityDigest(testInstallID, "x", "")
	_, err := f.auth.ConsumeRequest(ctx, string(f.provider.UID), ConsumedRequest{RequestUID: string(req.UID), SpecDigest: other,
		Approvals: []LogApproval{{ApprovalUID: string(req.UID), ApprovalDigest: other, IdentityDigest: id},
			{ApprovalUID: "a", ApprovalDigest: other, IdentityDigest: IdentityDigest(testInstallID, "y", "")}}})
	require.NoError(t, err)
	req = f.reconcile(req)
	require.Equal(t, infrav1alpha1.PhaseFailed, req.Status.Phase)
	assert.False(t, f.x.Pending(string(f.provider.UID), "h1"))
}

// The authority's host action records: none before the request is consumed
// (guard fencing-host-action-after-consumed), the first of a host is kept
// (guard fencing-host-action-once), and a record one ahead of the floor
// record is absorbed.
func TestHostAction_AppendRules(t *testing.T) {
	ctx := context.Background()
	f := newRecFixture(t)
	uid := string(f.provider.UID)
	digest := hex.EncodeToString(make([]byte, 32))
	rec := func(store []byte) LogRecord {
		return LogRecord{HostID: "h1", EnrolmentID: hex.EncodeToString(haEnrolment), HostAction: &HostActionRecord{
			Action: HostActionQuarantine, RequestUID: "req-1", SpecDigest: digest, StoreID: hex.EncodeToString(store)}}
	}
	_, err := f.auth.AppendHostAction(ctx, uid, rec(haStore))
	require.ErrorIs(t, err, ErrRequestNotConsumed)
	id := IdentityDigest(testInstallID, "x", "")
	_, err = f.auth.ConsumeRequest(ctx, uid, ConsumedRequest{RequestUID: "req-1", SpecDigest: digest,
		Approvals: []LogApproval{{ApprovalUID: "req-1", ApprovalDigest: digest, IdentityDigest: id},
			{ApprovalUID: "a", ApprovalDigest: digest, IdentityDigest: IdentityDigest(testInstallID, "y", "")}}})
	require.NoError(t, err)
	first, err := f.auth.AppendHostAction(ctx, uid, rec(haStore))
	require.NoError(t, err)
	again, err := f.auth.AppendHostAction(ctx, uid, rec(haStore2))
	require.NoError(t, err)
	assert.Equal(t, first.Position, again.Position)
	assert.Equal(t, hex.EncodeToString(haStore), again.HostAction.StoreID)
	requireEpoch(t, f.auth, uid)
}

// ForceAcquire reserves a new counter and commits it with a fresh holder;
// the Provider stays un-held.
func TestHostAction_ForceAcquire(t *testing.T) {
	ctx := context.Background()
	f := newRecFixture(t)
	uid := string(f.provider.UID)
	before, _, ok := f.auth.TermEpoch(uid)
	require.True(t, ok)
	e, err := f.auth.ForceAcquire(ctx, uid)
	require.NoError(t, err)
	assert.Greater(t, e.Counter, before.Counter)
	now, _, ok := f.auth.TermEpoch(uid)
	require.True(t, ok)
	assert.Equal(t, e, now)
	assert.Equal(t, e.Counter, requireEpochValue(t, f.auth, uid))
}

// requireEpochValue evaluates uid (not held) and returns its epoch counter.
func requireEpochValue(t *testing.T, a *Authority, uid string) uint64 {
	t.Helper()
	st := a.Evaluate(context.Background(), uid)
	require.False(t, st.Held, "%s: %s", st.Reason, st.Message)
	return st.Epoch.Counter
}

// The host action record: round trip of each action, and the fields each
// action must and must not carry.
func TestHostActionRecord_Shape(t *testing.T) {
	digest := hex.EncodeToString(make([]byte, 32))
	base := func(h HostActionRecord) LogRecord {
		h.RequestUID, h.SpecDigest = "req-1", digest
		return LogRecord{Kind: LogRecordHostAction, InstallID: testInstallHex, ProviderUID: "p-uid", Position: LogPosition{Incarnation: 1,
			Seq: 5}, Generation: 1, TermNonce: testNonce, HostID: "h1", EnrolmentID: hex.EncodeToString(haEnrolment), HostAction: &h}
	}
	store := hex.EncodeToString(haStore)
	good := map[string]HostActionRecord{
		"quarantine": {Action: HostActionQuarantine, StoreID: store},
		"jump":       {Action: HostActionJumpApproval, StoreID: store, TargetCounter: 9},
		"fence":      {Action: HostActionFence, Counter: 7},
		"reenrol":    {Action: HostActionReenrol},
	}
	prev := make([]byte, 32)
	for name, h := range good {
		rec := base(h)
		body, err := encodeRecord(rec, testInstallID, prev, time.Unix(1_800_000_000, 0))
		require.NoError(t, err, name)
		m := &providerv1.EALRecord{}
		require.NoError(t, proto.Unmarshal(body, m))
		got, err := logRecordOf(m, testInstallHex)
		require.NoError(t, err, name)
		assert.Equal(t, rec.HostAction, got.HostAction, name)
		assert.Equal(t, rec.HostID, got.HostID)
		assert.Equal(t, rec.EnrolmentID, got.EnrolmentID)
	}
	bad := map[string]LogRecord{
		"unknown action":           base(HostActionRecord{Action: "reboot"}),
		"quarantine without store": base(HostActionRecord{Action: HostActionQuarantine}),
		"fence with a store":       base(HostActionRecord{Action: HostActionFence, Counter: 7, StoreID: store}),
		"fence without counter":    base(HostActionRecord{Action: HostActionFence}),
		"jump without target":      base(HostActionRecord{Action: HostActionJumpApproval, StoreID: store}),
		"target on a quarantine":   base(HostActionRecord{Action: HostActionQuarantine, StoreID: store, TargetCounter: 3}),
		"counter on a reenrol":     base(HostActionRecord{Action: HostActionReenrol, Counter: 3}),
	}
	noHost := base(HostActionRecord{Action: HostActionReenrol})
	noHost.HostID = ""
	bad["no host"] = noHost
	noEnrol := base(HostActionRecord{Action: HostActionReenrol})
	noEnrol.EnrolmentID = ""
	bad["no enrolment"] = noEnrol
	noReq := base(HostActionRecord{Action: HostActionReenrol})
	noReq.HostAction.RequestUID = ""
	bad["no request"] = noReq
	for name, rec := range bad {
		_, err := encodeRecord(rec, testInstallID, prev, time.Unix(1_800_000_000, 0))
		require.Error(t, err, name)
	}

	// A decoded host action record with an approval list, or a payload on
	// another kind, is refused.
	body, err := encodeRecord(base(good["reenrol"]), testInstallID, prev, time.Unix(1_800_000_000, 0))
	require.NoError(t, err)
	m := &providerv1.EALRecord{}
	require.NoError(t, proto.Unmarshal(body, m))
	withApprovals := proto.CloneOf(m)
	withApprovals.Approvals = []*providerv1.EALApproval{{ApprovalUid: "a"}}
	_, err = logRecordOf(withApprovals, testInstallHex)
	require.Error(t, err)
	otherKind := proto.CloneOf(m)
	otherKind.Kind = providerv1.EALRecordKind_EAL_RECORD_KIND_RECOVERY_POLICY
	_, err = logRecordOf(otherKind, testInstallHex)
	require.Error(t, err)
}
