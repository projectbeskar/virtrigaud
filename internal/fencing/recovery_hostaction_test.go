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
	// taken are the re-key request values the enrolment state took.
	taken map[string]bool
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
	f := &hostActionFixture{recFixture: newRecFixture(t), mono: time.Now(), now: time.Now(), taken: map[string]bool{}}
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
		Now: func() time.Time { return f.now }, Monotonic: func() time.Time { return f.mono },
		RekeyTaken: func(_ context.Context, _, _, value string) (bool, error) { return f.taken[value], nil }}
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

// A fence records its counter floor in a Provider-level record before it
// forces a new acquisition (guard fencing-fence-floor-before-acquire); the
// term's epoch rises to at least the floor (guard
// fencing-force-acquire-forgets); each host's record names the floor, and a
// host is applied only once it activated an epoch at or above it (guard
// fencing-host-action-fence-epoch). A fence carries no administrative
// grant.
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
	floor := fenceFloorOf(t, f, req)
	assert.Greater(t, floor, before.Counter)
	assert.GreaterOrEqual(t, after.Counter, floor)

	_, ok = f.x.Take(ctx, uid, "h1", haView(haEnrolment, haStore))
	assert.False(t, ok, "a fence sends no administrative grant")
	f.x.Observe(ctx, uid, "h1", HostActionView{EnrolmentID: haEnrolment, StoreID: haStore, Activated: before})
	recs, err := f.auth.HostActionRecords(ctx, uid, string(req.UID))
	require.NoError(t, err)
	require.Contains(t, recs, "h1")
	assert.Equal(t, floor, recs["h1"].HostAction.Counter)
	assert.Empty(t, recs["h1"].HostAction.StoreID, "a fence names no store")
	req = f.reconcile(req)
	require.Equal(t, infrav1alpha1.PhaseExecuting, req.Status.Phase, "the host still runs the old epoch")

	f.x.Observe(ctx, uid, "h1", HostActionView{EnrolmentID: haEnrolment, StoreID: haStore, Activated: after})
	req = f.reconcile(req)
	require.Equal(t, infrav1alpha1.PhaseCompleted, req.Status.Phase, execCond(t, req).Message)
}

// fenceFloorOf reads req's fence floor from the Provider's log (its record,
// or the newest checkpoint).
func fenceFloorOf(t *testing.T, f *hostActionFixture, req *infrav1alpha1.FencingRecoveryRequest) uint64 {
	t.Helper()
	recs, err := f.log.log.Records(context.Background(), string(f.provider.UID))
	require.NoError(t, err)
	floor, ok := fenceFloorIn(recs, string(req.UID))
	require.True(t, ok, "the fence's floor is in the log")
	return floor
}

// checkpointNow makes the next evaluation of the fixture's Provider write a
// checkpoint, so every record so far lies behind it.
func checkpointNow(t *testing.T, f *hostActionFixture) {
	t.Helper()
	uid := string(f.provider.UID)
	f.auth.cfg.CheckpointEvery = 1
	requireEpoch(t, f.auth, uid)
	f.auth.cfg.CheckpointEvery = DefaultCheckpointEvery
	recs, err := f.log.log.Records(context.Background(), uid)
	require.NoError(t, err)
	require.Equal(t, LogRecordCheckpoint, recs[0].Kind, "the log reads from a new checkpoint")
	require.Len(t, recs, 1, "every record lies behind the checkpoint")
}

// A fence is acquired at most once across a restart after checkpoints:
// each checkpoint carries the fence's floor (guard
// fencing-fence-floor-carried) and the term's epoch already reaches it
// (guard fencing-fence-once), so a restarted run acquires nothing more.
func TestHostAction_FenceRestartAcrossCheckpoint(t *testing.T) {
	ctx := context.Background()
	f := newHostActionFixture(t)
	uid := string(f.provider.UID)
	req := f.fileApproved("fence-cp", infrav1alpha1.ActionFence, []string{"h1"}, nil)
	f.reconcile(req)
	f.settle()
	req = f.reconcile(req)
	require.Equal(t, infrav1alpha1.PhaseExecuting, req.Status.Phase, execCond(t, req).Message)
	floor := fenceFloorOf(t, f, req)
	fenced, _, ok := f.auth.TermEpoch(uid)
	require.True(t, ok)

	checkpointNow(t, f)
	assert.Equal(t, floor, fenceFloorOf(t, f, req), "the checkpoint carries the floor")
	// A second checkpoint carries it from the first.
	other := hex.EncodeToString(make([]byte, 32))
	_, err := f.auth.ConsumeRequest(ctx, uid, ConsumedRequest{RequestUID: "req-other", SpecDigest: other,
		Approvals: []LogApproval{{ApprovalUID: "req-other", ApprovalDigest: other, IdentityDigest: IdentityDigest(testInstallID, "x", "")},
			{ApprovalUID: "a", ApprovalDigest: other, IdentityDigest: IdentityDigest(testInstallID, "y", "")}}})
	require.NoError(t, err)
	checkpointNow(t, f)
	assert.Equal(t, floor, fenceFloorOf(t, f, req), "the second checkpoint carries the floor")
	f.restart()
	req = f.reconcile(req)
	require.Equal(t, infrav1alpha1.PhaseExecuting, req.Status.Phase, execCond(t, req).Message)
	now, _, ok := f.auth.TermEpoch(uid)
	require.True(t, ok)
	assert.Equal(t, fenced, now, "no second acquisition")
	f.x.Observe(ctx, uid, "h1", HostActionView{EnrolmentID: haEnrolment, StoreID: haStore, Activated: now})
	req = f.reconcile(req)
	require.Equal(t, infrav1alpha1.PhaseCompleted, req.Status.Phase, execCond(t, req).Message)
}

// A manager that stopped after recording the fence's floor and before (or
// right after) the forced acquisition, before any host's record: the
// restarted run acquires only when the term's epoch is below the floor, so
// it never acquires twice and never leaves the fence unacquired.
func TestHostAction_FenceCrashBetweenFloorAndAcquire(t *testing.T) {
	ctx := context.Background()
	f := newHostActionFixture(t)
	uid := string(f.provider.UID)
	req := f.fileApproved("fence-crash", infrav1alpha1.ActionFence, []string{"h1"}, nil)
	// The consumption alone (a manager that stopped right after it).
	c, err := ConsumedRecord(testInstallID, req, f.r.Evaluate(ctx, req))
	require.NoError(t, err)
	_, err = f.auth.ConsumeRequest(ctx, uid, c)
	require.NoError(t, err)
	digest, err := SpecDigest(req.Spec)
	require.NoError(t, err)
	before, _, ok := f.auth.TermEpoch(uid)
	require.True(t, ok)

	// The floor is recorded, then the manager stops before acquiring.
	floor := max(before.Counter, f.floorIssued(t)) + 1
	_, err = f.auth.appendLogRecord(ctx, uid, true, func(view, RecoveryHistory) (*LogRecord, *LogRecord, error) {
		return &LogRecord{Kind: LogRecordHostAction, HostAction: &HostActionRecord{Action: HostActionFence,
			RequestUID: string(req.UID), SpecDigest: digest, Counter: floor}}, nil, nil
	})
	require.NoError(t, err)
	f.restart()
	req = f.reconcile(req)
	require.Equal(t, infrav1alpha1.PhaseExecuting, req.Status.Phase, execCond(t, req).Message)
	acquired, _, ok := f.auth.TermEpoch(uid)
	require.True(t, ok)
	require.GreaterOrEqual(t, acquired.Counter, floor, "the fence was acquired after the restart")
	assert.Equal(t, floor, fenceFloorOf(t, f, req), "the recorded floor is kept")

	// Stopped again right after the acquisition: nothing more is acquired.
	f.restart()
	f.reconcile(req)
	again, _, ok := f.auth.TermEpoch(uid)
	require.True(t, ok)
	assert.Equal(t, acquired, again)
}

// floorIssued is the floor record's issued counter of the fixture's
// Provider.
func (f *hostActionFixture) floorIssued(t *testing.T) uint64 {
	t.Helper()
	st := f.auth.Evaluate(context.Background(), string(f.provider.UID))
	require.False(t, st.Held, "%s: %s", st.Reason, st.Message)
	return st.IssuedFloor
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

// annotation is the Host's re-key request annotation.
func (f *hostActionFixture) annotation(t *testing.T, name string) string {
	t.Helper()
	h := &infrav1beta1.Host{}
	require.NoError(t, f.cl.Get(context.Background(), client.ObjectKey{Namespace: f.ns, Name: name}, h))
	return h.Annotations[infrav1beta1.HostRekeyRequestAnnotation]
}

// setAnnotation sets the Host's re-key request annotation (as an operator
// could).
func (f *hostActionFixture) setAnnotation(t *testing.T, name, value string) {
	t.Helper()
	h := &infrav1beta1.Host{}
	require.NoError(t, f.cl.Get(context.Background(), client.ObjectKey{Namespace: f.ns, Name: name}, h))
	h.Annotations = map[string]string{infrav1beta1.HostRekeyRequestAnnotation: value}
	require.NoError(t, f.cl.Update(context.Background(), h))
}

// A re-enrolment's record names the exact re-key request value, written
// before the Host is touched; the window is requested by setting the Host's
// annotation to that value, and the host is applied (window requested, not
// re-enrolled) only once the enrolment state took that exact value (guard
// fencing-host-action-reenrol-exact-value): until then it stays pending.
// Another annotation value proves nothing: a forged far-future value and a
// stale value already used are overwritten. A restart behind a checkpoint
// reuses the carried record's value: no other window is requested.
func TestHostAction_Reenrol(t *testing.T) {
	ctx := context.Background()
	f := newHostActionFixture(t)
	uid := string(f.provider.UID)
	value := f.now.UTC().Truncate(time.Second).Format(time.RFC3339)
	f.setAnnotation(t, "h1", f.now.Add(240*time.Hour).UTC().Format(time.RFC3339))
	stale := f.now.Add(-3 * time.Hour).UTC().Format(time.RFC3339)
	f.taken[stale] = true
	f.setAnnotation(t, "h2", stale)
	req := f.fileApproved("reenrol", infrav1alpha1.ActionReenrol, []string{"h1", "h2"}, nil)
	f.reconcile(req)
	f.settle()
	req = f.reconcile(req)
	require.Equal(t, infrav1alpha1.PhaseExecuting, req.Status.Phase, execCond(t, req).Message)
	assert.NotEqual(t, value, f.annotation(t, "h1"), "no window before the host's record")

	f.x.Observe(ctx, uid, "h1", haView(haEnrolment, haStore))
	recs, err := f.auth.HostActionRecords(ctx, uid, string(req.UID))
	require.NoError(t, err)
	assert.Equal(t, value, recs["h1"].HostAction.RekeyRequest, "the record names the exact value")
	req = f.reconcile(req)
	assert.Equal(t, value, f.annotation(t, "h1"), "a forged far-future value is overwritten")
	assert.Equal(t, infrav1alpha1.HostStepPending, hostStep(req, "h1"), "requested, not taken yet")
	f.setAnnotation(t, "h1", f.now.Add(240*time.Hour).UTC().Format(time.RFC3339))
	req = f.reconcile(req)
	assert.Equal(t, value, f.annotation(t, "h1"), "a value forged after the request is overwritten again")
	assert.Equal(t, infrav1alpha1.HostStepPending, hostStep(req, "h1"))
	f.taken[value] = true
	req = f.reconcile(req)
	assert.Equal(t, infrav1alpha1.HostStepApplied, hostStep(req, "h1"), "the enrolment state took the exact value")
	require.Equal(t, infrav1alpha1.PhaseExecuting, req.Status.Phase, "h2 has no record yet")
	delete(f.taken, value)

	// h2's record is written, then a checkpoint, then a restart: the
	// carried record's value is the one requested.
	f.x.Observe(ctx, uid, "h2", haView(haEnrolment2, haStore2))
	checkpointNow(t, f)
	f.restart()
	f.now = f.now.Add(10 * time.Minute)
	f.x.Observe(ctx, uid, "h2", haView(haEnrolment, haStore))
	req = f.reconcile(req)
	assert.Equal(t, value, f.annotation(t, "h2"), "a stale used value is overwritten by the record's")
	require.Equal(t, infrav1alpha1.PhaseExecuting, req.Status.Phase, "not taken yet")
	f.taken[value] = true
	req = f.reconcile(req)
	require.Equal(t, infrav1alpha1.PhaseCompleted, req.Status.Phase, execCond(t, req).Message)
}

// A record value the enrolment state took applies the host without touching
// the Host; a record value that is no longer fresh and was never taken can
// open no window: the host fails and a new request is needed.
func TestHostAction_ReenrolTakenAndStale(t *testing.T) {
	ctx := context.Background()
	f := newHostActionFixture(t)
	uid := string(f.provider.UID)
	value := f.now.UTC().Truncate(time.Second).Format(time.RFC3339)
	req := f.fileApproved("reenrol-ts", infrav1alpha1.ActionReenrol, []string{"h1", "h2"}, nil)
	f.reconcile(req)
	f.settle()
	f.reconcile(req)
	f.x.Observe(ctx, uid, "h1", haView(haEnrolment, haStore))
	f.x.Observe(ctx, uid, "h2", haView(haEnrolment2, haStore2))
	f.taken[value] = true
	req = f.reconcile(req)
	assert.Equal(t, infrav1alpha1.HostStepApplied, hostStep(req, "h1"))
	assert.Empty(t, f.annotation(t, "h1"), "a taken value needs no annotation")

	g := newHostActionFixture(t)
	req = g.fileApproved("reenrol-stale", infrav1alpha1.ActionReenrol, []string{"h1"}, nil)
	g.reconcile(req)
	g.settle()
	g.reconcile(req)
	g.x.Observe(ctx, string(g.provider.UID), "h1", haView(haEnrolment, haStore))
	g.restart()
	g.now = g.now.Add(2 * time.Hour)
	g.x.Observe(ctx, string(g.provider.UID), "h1", haView(haEnrolment, haStore))
	req = g.reconcile(req)
	require.Equal(t, infrav1alpha1.PhaseFailed, req.Status.Phase, execCond(t, req).Message)
	assert.Empty(t, g.annotation(t, "h1"), "a stale value opens no window")
}

// A quarantined host re-enrolled with a new store while the request still
// runs, then a checkpoint, then a restart: the checkpoint carries the host's
// first record (guard fencing-host-actions-carried), so the grant still
// names the store the request was approved for, which the new store
// refuses; the new store is never named.
func TestHostAction_QuarantineAfterReenrolAcrossCheckpoint(t *testing.T) {
	ctx := context.Background()
	f := newHostActionFixture(t)
	uid := string(f.provider.UID)
	req := f.fileApproved("quarantine-reenrol", infrav1alpha1.ActionQuarantine, []string{"h1"}, nil)
	f.reconcile(req)
	f.settle()
	f.reconcile(req)
	_, ok := f.x.Take(ctx, uid, "h1", haView(haEnrolment, haStore))
	require.True(t, ok)
	f.x.Delivered(uid, "h1", false, false, "no signed answer")
	checkpointNow(t, f)
	// A second checkpoint carries the record from the first.
	other := hex.EncodeToString(make([]byte, 32))
	_, err := f.auth.ConsumeRequest(ctx, uid, ConsumedRequest{RequestUID: "req-other", SpecDigest: other,
		Approvals: []LogApproval{{ApprovalUID: "req-other", ApprovalDigest: other, IdentityDigest: IdentityDigest(testInstallID, "x", "")},
			{ApprovalUID: "a", ApprovalDigest: other, IdentityDigest: IdentityDigest(testInstallID, "y", "")}}})
	require.NoError(t, err)
	checkpointNow(t, f)
	f.restart()
	f.mono = f.mono.Add(hostActionRetryMax)
	req = f.reconcile(req)
	require.Equal(t, infrav1alpha1.PhaseExecuting, req.Status.Phase, execCond(t, req).Message)
	a, ok := f.x.Take(ctx, uid, "h1", haView(haEnrolment2, haStore2))
	require.True(t, ok)
	assert.Equal(t, haStore, a.StoreID, "the approved store, never the new one")
	assert.Equal(t, haEnrolment, a.EnrolmentID)
}

// A finished request: its end is recorded in the log before its status
// (guard fencing-host-action-finished-recorded); the next checkpoint drops
// its per-host records and keeps only that it finished (guard
// fencing-host-actions-pruned); a run that finds it finished in the log,
// whatever the status says, ends it from the log and acts on no host.
func TestHostAction_FinishedRecordedAndPruned(t *testing.T) {
	ctx := context.Background()
	f := newHostActionFixture(t)
	uid := string(f.provider.UID)
	req := f.fileApproved("quarantine-done", infrav1alpha1.ActionQuarantine, []string{"h1"}, nil)
	f.reconcile(req)
	f.settle()
	f.reconcile(req)
	_, ok := f.x.Take(ctx, uid, "h1", haView(haEnrolment, haStore))
	require.True(t, ok)
	f.x.Delivered(uid, "h1", true, false, "quarantined")
	req = f.reconcile(req)
	require.Equal(t, infrav1alpha1.PhaseCompleted, req.Status.Phase)
	completed, finished, err := f.auth.HostActionFinished(ctx, uid, string(req.UID))
	require.NoError(t, err)
	require.True(t, finished)
	assert.True(t, completed)

	checkpointNow(t, f)
	recs, err := f.log.log.Records(ctx, uid)
	require.NoError(t, err)
	cp := recs[0].Checkpoint
	for _, s := range cp.HostActions {
		assert.NotEqual(t, string(req.UID), s.HostAction.RequestUID, "a finished request's records are dropped")
	}
	assert.Contains(t, cp.FinishedHostActions, FinishedHostAction{RequestUID: string(req.UID), Completed: true})

	// A status that says otherwise (a write that never landed) is not
	// believed: the run ends the request from the log.
	req = f.get(req)
	req.Status.Phase = infrav1alpha1.PhaseExecuting
	require.NoError(t, f.cl.Status().Update(ctx, req))
	f.restart()
	req = f.reconcile(req)
	require.Equal(t, infrav1alpha1.PhaseCompleted, req.Status.Phase, execCond(t, req).Message)
	assert.False(t, f.x.Pending(uid, "h1"))
	_, err = f.auth.AppendHostAction(ctx, uid, LogRecord{HostID: "h2", EnrolmentID: hex.EncodeToString(haEnrolment),
		HostAction: &HostActionRecord{Action: HostActionQuarantine, RequestUID: string(req.UID), SpecDigest: req.Status.SpecDigest,
			StoreID: hex.EncodeToString(haStore)}})
	require.ErrorIs(t, err, ErrHostActionFinished)
}

// A jump approval re-sent after a restart (the host used it, the first
// answer was lost) ends Completed once the answer counts.
func TestHostAction_JumpResentAfterRestart(t *testing.T) {
	ctx := context.Background()
	f := newHostActionFixture(t)
	uid := string(f.provider.UID)
	te, _, ok := f.auth.TermEpoch(uid)
	require.True(t, ok)
	req := f.fileApproved("jump-resent", infrav1alpha1.ActionJumpApproval, nil, func(r *infrav1alpha1.FencingRecoveryRequest) {
		r.Spec.Parameters = &infrav1alpha1.RecoveryParameters{JumpApproval: &infrav1alpha1.JumpApprovalParameters{Host: "h1",
			TargetCounter: int64(te.Counter)}} // #nosec G115 -- test counters are small
	})
	f.reconcile(req)
	f.settle()
	f.reconcile(req)
	first, ok := f.x.Take(ctx, uid, "h1", haView(haEnrolment, haStore))
	require.True(t, ok)
	f.x.Delivered(uid, "h1", false, false, "no signed answer")
	f.restart()
	f.mono = f.mono.Add(hostActionRetryMax)
	f.reconcile(req)
	again, ok := f.x.Take(ctx, uid, "h1", haView(haEnrolment, haStore))
	require.True(t, ok)
	assert.Equal(t, first.Record, again.Record, "the same record is sent again")
	f.x.Delivered(uid, "h1", true, false, "the host used the jump approval")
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
		"reenrol":    {Action: HostActionReenrol, RekeyRequest: "2026-12-14T09:00:00Z"},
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
		"counter on a reenrol":     base(HostActionRecord{Action: HostActionReenrol, Counter: 3, RekeyRequest: "2026-12-14T09:00:00Z"}),
		"reenrol without a value":  base(HostActionRecord{Action: HostActionReenrol}),
		"reenrol, not a time":      base(HostActionRecord{Action: HostActionReenrol, RekeyRequest: "soon"}),
		"value on a quarantine":    base(HostActionRecord{Action: HostActionQuarantine, StoreID: store, RekeyRequest: "2026-12-14T09:00:00Z"}),
		"a finished per-host":      base(HostActionRecord{Action: HostActionQuarantine, StoreID: store, Finished: true}),
	}
	noHost := base(HostActionRecord{Action: HostActionReenrol, RekeyRequest: "2026-12-14T09:00:00Z"})
	noHost.HostID = ""
	bad["no host"] = noHost
	noEnrol := base(HostActionRecord{Action: HostActionReenrol, RekeyRequest: "2026-12-14T09:00:00Z"})
	noEnrol.EnrolmentID = ""
	bad["no enrolment"] = noEnrol
	providerReenrol := base(HostActionRecord{Action: HostActionReenrol, RekeyRequest: "2026-12-14T09:00:00Z"})
	providerReenrol.HostID, providerReenrol.EnrolmentID = "", ""
	bad["a Provider-level record that is not a fence"] = providerReenrol
	halfFence := base(HostActionRecord{Action: HostActionFence, Counter: 7})
	halfFence.EnrolmentID = ""
	bad["a fence naming a host but no enrolment"] = halfFence
	noReq := base(HostActionRecord{Action: HostActionReenrol, RekeyRequest: "2026-12-14T09:00:00Z"})
	noReq.HostAction.RequestUID = ""
	bad["no request"] = noReq
	for name, rec := range bad {
		_, err := encodeRecord(rec, testInstallID, prev, time.Unix(1_800_000_000, 0))
		require.Error(t, err, name)
	}

	// A Provider-level fence record (no host, no enrolment) round-trips.
	pf := base(HostActionRecord{Action: HostActionFence, Counter: 7})
	pf.HostID, pf.EnrolmentID = "", ""
	body, err := encodeRecord(pf, testInstallID, prev, time.Unix(1_800_000_000, 0))
	require.NoError(t, err)
	pm := &providerv1.EALRecord{}
	require.NoError(t, proto.Unmarshal(body, pm))
	got, err := logRecordOf(pm, testInstallHex)
	require.NoError(t, err)
	assert.Equal(t, pf.HostAction, got.HostAction)
	assert.Empty(t, got.HostID)

	// A checkpoint carries fence floors, in request order, each with a
	// counter.
	cpRec := LogRecord{Kind: LogRecordCheckpoint, InstallID: testInstallHex, ProviderUID: "p-uid", Position: LogPosition{Incarnation: 1,
		Seq: 6}, Generation: 1, TermNonce: testNonce, Checkpoint: &LogCheckpoint{Head: LogPosition{Incarnation: 1, Seq: 5},
		HeadDigest: hex.EncodeToString(prev), HighestGeneration: 1,
		FenceFloors: []FenceFloor{{RequestUID: "a", Counter: 3}, {RequestUID: "b", Counter: 9}}}}
	body, err = encodeRecord(cpRec, testInstallID, prev, time.Unix(1_800_000_000, 0))
	require.NoError(t, err)
	cm := &providerv1.EALRecord{}
	require.NoError(t, proto.Unmarshal(body, cm))
	gotCP, err := logRecordOf(cm, testInstallHex)
	require.NoError(t, err)
	assert.Equal(t, cpRec.Checkpoint.FenceFloors, gotCP.Checkpoint.FenceFloors)
	for name, floors := range map[string][]FenceFloor{
		"out of order": {{RequestUID: "b", Counter: 3}, {RequestUID: "a", Counter: 9}},
		"no counter":   {{RequestUID: "a"}},
		"no request":   {{Counter: 3}},
	} {
		bad := cpRec
		c := *cpRec.Checkpoint
		c.FenceFloors = floors
		bad.Checkpoint = &c
		_, err := encodeRecord(bad, testInstallID, prev, time.Unix(1_800_000_000, 0))
		require.Error(t, err, name)
	}

	// A decoded host action record with an approval list, or a payload on
	// another kind, is refused.
	body, err = encodeRecord(base(good["reenrol"]), testInstallID, prev, time.Unix(1_800_000_000, 0))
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
