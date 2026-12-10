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
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	infrav1alpha1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1alpha1"
	"github.com/projectbeskar/virtrigaud/internal/operation"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// crdClient is an admin client that also knows CustomResourceDefinitions.
func crdClient(t *testing.T) client.Client {
	t.Helper()
	s := recoveryScheme(t)
	require.NoError(t, apiextensionsv1.AddToScheme(s))
	cl, err := client.New(recoveryEnv(t), client.Options{Scheme: s})
	require.NoError(t, err)
	return cl
}

// The seal policy refuses any change of a spec on UPDATE even when the CRD's
// own immutability rule is removed (guard fencing-recovery-seal-update), and
// still lets the manager write a request's status and anyone with update
// change its metadata.
func TestRecoverySeal_UpdateWithoutCRDRule(t *testing.T) {
	ctx := context.Background()
	cfg := recoveryEnv(t)
	admin, ns := testClient(t)
	grantRecovery(t, admin, ns, "alice")
	aliceCl, aliceCS := as(t, cfg, alice)
	id := identityOf(t, aliceCS)
	req := newRequest(ns, "mutable", id, "p", "u")
	require.Eventually(t, func() bool { return aliceCl.Create(ctx, req) == nil }, 30*time.Second, 200*time.Millisecond)

	// Remove the CRD's spec rules (an administrator's edit), and put them
	// back afterwards.
	cc := crdClient(t)
	crd := &apiextensionsv1.CustomResourceDefinition{}
	require.NoError(t, cc.Get(ctx, client.ObjectKey{Name: RecoveryRequestCRDName}, crd))
	saved := crd.Spec.DeepCopy()
	spec := crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"]
	spec.XValidations = nil
	crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"] = spec
	require.NoError(t, cc.Update(ctx, crd))
	t.Cleanup(func() {
		cur := &apiextensionsv1.CustomResourceDefinition{}
		require.NoError(t, cc.Get(ctx, client.ObjectKey{Name: RecoveryRequestCRDName}, cur))
		cur.Spec = *saved
		require.NoError(t, cc.Update(ctx, cur))
	})

	// The schema change reaches the API server's handlers asynchronously:
	// a reason-only change is refused by the policy, not the CRD rule.
	require.Eventually(t, func() bool {
		got := &infrav1alpha1.FencingRecoveryRequest{}
		if err := aliceCl.Get(ctx, client.ObjectKeyFromObject(req), got); err != nil {
			return false
		}
		got.Spec.Reason = "changed"
		err := aliceCl.Update(ctx, got)
		return err != nil && !strings.Contains(err.Error(), "spec is immutable") &&
			strings.Contains(err.Error(), "the spec of a fencing recovery request or approval is immutable")
	}, 30*time.Second, 300*time.Millisecond)

	got := &infrav1alpha1.FencingRecoveryRequest{}
	require.NoError(t, aliceCl.Get(ctx, client.ObjectKeyFromObject(req), got))
	got.Spec.Requester.Username = "bob"
	requireDenied(t, aliceCl.Update(ctx, got), "is immutable")

	// Metadata changes and the status subresource still work.
	require.NoError(t, aliceCl.Get(ctx, client.ObjectKeyFromObject(req), got))
	got.Labels = map[string]string{"ticket": "chg-1"}
	require.NoError(t, aliceCl.Update(ctx, got))
	adminCl, err := client.New(cfg, client.Options{Scheme: recoveryScheme(t)})
	require.NoError(t, err)
	require.NoError(t, adminCl.Get(ctx, client.ObjectKeyFromObject(req), got))
	got.Status.Phase = infrav1alpha1.PhasePending
	require.NoError(t, adminCl.Status().Update(ctx, got))
}

// A seal policy that matches CREATE only fails the content check, and the
// manager then acts on no request.
func TestCheckRecoverySealPolicy_NeedsUpdate(t *testing.T) {
	policy, binding := RecoverySealPolicy()
	createOnly := policy.DeepCopy()
	createOnly.Spec.MatchConstraints.ResourceRules[0].Operations = []admissionregistrationv1.OperationType{admissionregistrationv1.Create}
	_, err := CheckRecoverySealPolicy(context.Background(), fakeReader(t, createOnly, binding))
	require.ErrorContains(t, err, "match constraints")
	noImmutability := policy.DeepCopy()
	noImmutability.Spec.Validations = noImmutability.Spec.Validations[:len(noImmutability.Spec.Validations)-1]
	_, err = CheckRecoverySealPolicy(context.Background(), fakeReader(t, noImmutability, binding))
	require.ErrorContains(t, err, "validations")

	f := newRecFixture(t)
	req := f.file(alice, "restore", nil)
	r := cloneReconciler(f.r)
	r.APIReader = overlayReader{Reader: f.cl, objs: []client.Object{createOnly}}
	st := r.Evaluate(context.Background(), f.get(req)).Status
	requirePhase(t, st, infrav1alpha1.PhasePending, ReasonRecoveryPolicyMissing)
}

// overlayReader answers Gets of objs (by kind and name) and reads everything
// else through Reader.
type overlayReader struct {
	client.Reader
	objs []client.Object
}

// Get returns an overlay object when one matches.
func (o overlayReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	for _, x := range o.objs {
		if x.GetName() != key.Name {
			continue
		}
		switch dst := obj.(type) {
		case *admissionregistrationv1.ValidatingAdmissionPolicy:
			if src, ok := x.(*admissionregistrationv1.ValidatingAdmissionPolicy); ok {
				src.DeepCopyInto(dst)
				return nil
			}
		case *unstructured.Unstructured:
			if src, ok := x.(*unstructured.Unstructured); ok && src.GetKind() == dst.GetKind() {
				src.DeepCopyInto(dst)
				return nil
			}
		}
	}
	return o.Reader.Get(ctx, key, obj, opts...)
}

// The v1alpha1 APIService is part of the recovery policy; one that
// delegates to an aggregated server stops evaluation (guard
// fencing-recovery-local-api-service), and a write to it invalidates what
// was filed before.
func TestRecovery_APIService(t *testing.T) {
	ctx := context.Background()
	f := newRecFixture(t)
	req := f.file(alice, "restore", nil)
	requirePhase(t, f.eval(req), infrav1alpha1.PhasePending, ReasonAwaitingApprovals)

	real := &unstructured.Unstructured{}
	real.SetGroupVersionKind(apiServiceGVK)
	require.NoError(t, f.cl.Get(ctx, client.ObjectKey{Name: RecoveryAPIServiceName}, real))
	delegated := real.DeepCopy()
	require.NoError(t, unstructured.SetNestedMap(delegated.Object, map[string]any{"namespace": "x", "name": "y"}, "spec", "service"))
	r := cloneReconciler(f.r)
	r.APIReader = overlayReader{Reader: f.cl, objs: []client.Object{delegated}}
	st := r.Evaluate(ctx, f.get(req)).Status
	requirePhase(t, st, infrav1alpha1.PhasePending, ReasonRecoveryPolicyMissing)
	_, err := ObserveRecoveryPolicy(ctx, r.APIReader)
	require.ErrorContains(t, err, "aggregated server")

	// Any write to the APIService (here a label) takes force over what was
	// filed before it.
	time.Sleep(1100 * time.Millisecond)
	real.SetLabels(map[string]string{"touched": "yes"})
	require.NoError(t, f.cl.Update(ctx, real))
	requirePhase(t, f.eval(req), infrav1alpha1.PhaseRejected, ReasonCreatedBeforePolicy)
}

// flipReader returns the seal policy at a higher generation from the second
// read on: the content check and the observation then see different
// objects.
type flipReader struct {
	client.Reader
	mu    sync.Mutex
	reads int
}

// Get bumps the seal policy's generation after its first read.
func (f *flipReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if err := f.Reader.Get(ctx, key, obj, opts...); err != nil {
		return err
	}
	if key.Name != RecoverySealPolicyName {
		return nil
	}
	if _, isBinding := obj.(*admissionregistrationv1.ValidatingAdmissionPolicyBinding); isBinding {
		return nil
	}
	if m, ok := obj.(*metav1.PartialObjectMetadata); ok && m.Kind == "ValidatingAdmissionPolicyBinding" {
		return nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads++
	if f.reads > 1 {
		obj.SetGeneration(obj.GetGeneration() + 1)
	}
	return nil
}

// The seal policy recorded must be the one whose content was checked (guard
// fencing-recovery-seal-same-objects).
func TestRecovery_SealCheckedIsSealRecorded(t *testing.T) {
	f := newRecFixture(t)
	req := f.file(alice, "restore", nil)
	r := cloneReconciler(f.r)
	r.APIReader = &flipReader{Reader: f.cl}
	st := r.Evaluate(context.Background(), f.get(req)).Status
	requirePhase(t, st, infrav1alpha1.PhasePending, ReasonRecoveryPolicyMissing)
}

// countingLog counts the authority log calls of an evaluation.
type countingLog struct {
	RecoveryLog
	mu    sync.Mutex
	calls int
}

// RecoveryHistory counts and delegates.
func (c *countingLog) RecoveryHistory(ctx context.Context, uid string) (RecoveryHistory, error) {
	c.mu.Lock()
	c.calls++
	c.mu.Unlock()
	return c.RecoveryLog.RecoveryHistory(ctx, uid)
}

// RecordRecoveryPolicy counts and delegates.
func (c *countingLog) RecordRecoveryPolicy(ctx context.Context, uid string, p RecoveryPolicy, now time.Time) (RecoveryPolicy, error) {
	c.mu.Lock()
	c.calls++
	c.mu.Unlock()
	return c.RecoveryLog.RecordRecoveryPolicy(ctx, uid, p, now)
}

// failingSAR fails every review.
type failingSAR struct{}

// Create fails.
func (failingSAR) Create(context.Context, *authorizationv1.SubjectAccessReview, metav1.CreateOptions) (*authorizationv1.SubjectAccessReview, error) {
	return nil, errors.New("authorizer unavailable")
}

// A requester the authorizer denies is rejected for good without any
// authority log access (guard fencing-recovery-requester-denied-final); one
// whose authorisation cannot be checked waits, retried with back-off; and
// past the per-namespace cap a request waits without log access (guard
// fencing-recovery-pending-cap).
func TestRecovery_RequesterFirstAndCap(t *testing.T) {
	ctx := context.Background()
	f := newRecFixture(t)
	_, err := f.admin.RbacV1().RoleBindings(f.ns).Create(ctx, roleBindingFor("files-only", "recovery-files-only", "dave"), metav1.CreateOptions{})
	require.NoError(t, err)
	_, err = f.admin.RbacV1().Roles(f.ns).Create(ctx, filesOnlyRole(), metav1.CreateOptions{})
	require.NoError(t, err)

	counter := &countingLog{RecoveryLog: f.auth}
	r := cloneReconciler(f.r)
	r.Log = counter
	dave := f.file(testUser{name: "dave"}, "dave", nil)
	ev := r.Evaluate(ctx, f.get(dave))
	requirePhase(t, ev.Status, infrav1alpha1.PhaseRejected, ReasonRequesterNotAuthorized)
	assert.Zero(t, counter.calls, "no authority log access for a denied requester")
	daveNow := f.get(dave)
	daveNow.Status = ev.Status
	require.NoError(t, f.cl.Status().Update(ctx, daveNow), "a final request no longer counts towards the cap")

	failing := cloneReconciler(f.r)
	failing.Log, failing.SAR = counter, failingSAR{}
	req := f.file(alice, "restore", nil)
	ev = failing.Evaluate(ctx, f.get(req))
	requirePhase(t, ev.Status, infrav1alpha1.PhasePending, ReasonRequesterNotAuthorized)
	require.Error(t, ev.Transient, "retried with back-off")
	assert.Zero(t, counter.calls)

	// The cap: one non-final request evaluated per namespace; the newer
	// one waits.
	capped := cloneReconciler(f.r)
	capped.Log, capped.MaxPendingPerNamespace = counter, 1
	time.Sleep(1100 * time.Millisecond) // creation times have whole seconds
	newer := f.file(alice, "newer", nil)
	ev = capped.Evaluate(ctx, f.get(newer))
	requirePhase(t, ev.Status, infrav1alpha1.PhasePending, ReasonTooManyRequests)
	assert.Zero(t, counter.calls)
	ev = capped.Evaluate(ctx, f.get(req))
	requirePhase(t, ev.Status, infrav1alpha1.PhasePending, ReasonAwaitingApprovals)
	assert.NotZero(t, counter.calls)
}

// filesOnlyRole may create and read requests but holds no action verb.
func filesOnlyRole() *rbacv1.Role {
	return &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: "recovery-files-only"},
		Rules: []rbacv1.PolicyRule{{APIGroups: []string{infrav1alpha1.GroupVersion.Group},
			Resources: []string{RecoveryRequestResource}, Verbs: []string{"create", "get"}}}}
}

// An approval being deleted does not count (guard
// fencing-recovery-approval-not-deleting).
func TestRecovery_ApprovalBeingDeleted(t *testing.T) {
	f := newRecFixture(t)
	req := f.file(alice, "restore", nil)
	digest, err := SpecDigest(req.Spec)
	require.NoError(t, err)
	_, bobCS := as(t, f.cfg, bob)
	a := newApproval(f.ns, "leaving", identityOf(t, bobCS), req, digest, infrav1alpha1.DecisionApprove)
	a.CreationTimestamp, a.UID = metav1.NewTime(time.Now().Add(time.Second)), "leaving-uid"
	now := metav1.Now()
	a.DeletionTimestamp, a.Finalizers = &now, []string{"example.invalid/hold"}
	r := cloneReconciler(f.r)
	r.Client = fakeReader(t, a)
	st := r.Evaluate(context.Background(), req).Status
	requirePhase(t, st, infrav1alpha1.PhasePending, ReasonAwaitingApprovals)
	require.Len(t, st.Approvals, 1)
	assert.Contains(t, st.Approvals[0].Reason, "being deleted")
}

// A history append after a failed floor raise absorbs the record one ahead
// first, so the Provider is never pushed two records ahead (guard
// fencing-history-absorb-first).
func TestAuthority_HistoryAppendAbsorbsFirst(t *testing.T) {
	ctx := context.Background()
	cs, ns := testClient(t)
	f := newLogFixture(t)
	_, a := logTerm(t, cs, ns, f.log, nil, nil)
	uid := newUID()
	requireEpoch(t, a, uid)
	fail := true
	a.hook = func(p hookPoint) error {
		if p == hookHistoryFloorPatch && fail {
			fail = false
			return errHookAbort
		}
		return nil
	}
	first, err := a.ConsumeRequest(ctx, uid, testConsumed("req-1"))
	require.NoError(t, err)
	assert.Equal(t, first.Position.Seq-1, floorOf(t, cs, ns, uid).applied.Seq, "the floor raise failed")
	second, err := a.ConsumeRequest(ctx, uid, testConsumed("req-2"))
	require.NoError(t, err)
	assert.Equal(t, second.Position, floorOf(t, cs, ns, uid).applied)
	requireEpoch(t, a, uid)

	// An effectful record one ahead (a reservation) is left to the
	// evaluation.
	recs, err := f.log.Records(ctx, uid)
	require.NoError(t, err)
	head := recs[len(recs)-1]
	_, err = f.log.Append(ctx, LogRecord{Kind: LogRecordReserve, InstallID: testInstallHex, ProviderUID: uid,
		Position: head.Position.Next(), Generation: 1, Counter: 99, TermNonce: testNonce})
	require.NoError(t, err)
	_, err = a.ConsumeRequest(ctx, uid, testConsumed("req-3"))
	require.ErrorIs(t, err, ErrRecoveryHistoryUnavailable)
}

// A request uid, spec digest or approval list on a record of another kind is
// refused on read (guard fencing-record-request-fields-only-consumed).
func TestObjectLog_RequestFieldsOnlyOnConsumed(t *testing.T) {
	ctx := context.Background()
	f := newLogFixture(t)
	uid := newUID()
	g := f.appendRec(t, uid, LogRecordGenesis, pos(1), 0)
	m := &providerv1.EALRecord{RecordVersion: operation.AuthorityRecordVersion, InstallId: testInstallID, ProviderUid: uid,
		Incarnation: 1, Seq: 2, PrevDigest: digestOf(t, g), Kind: providerv1.EALRecordKind_EAL_RECORD_KIND_RESERVE,
		AuthorityGeneration: 1, Counter: 5, RequestUid: "smuggled", WrittenAt: timestamppb.New(f.srv.Now())}
	body, err := proto.MarshalOptions{Deterministic: true}.Marshal(m)
	require.NoError(t, err)
	f.forgeBody(t, f.signer, f.key(uid, pos(2)), body)
	_, err = f.newLog(t, f.signer).Records(ctx, uid)
	require.ErrorIs(t, err, ErrLogJammed)
}

// The cap flag needs the fencing authority and a bounded value; the
// reconciler refuses a cap out of range.
func TestCheckRecoveryMaxPending(t *testing.T) {
	require.NoError(t, CheckRecoveryMaxPending(false, 0))
	require.NoError(t, CheckRecoveryMaxPending(true, 8))
	require.Error(t, CheckRecoveryMaxPending(false, 8), "without the fencing authority")
	require.Error(t, CheckRecoveryMaxPending(true, -1))
	require.Error(t, CheckRecoveryMaxPending(true, MaxMaxPendingRecoveryRequests+1))
	require.Error(t, (&RecoveryReconciler{MaxPendingPerNamespace: MaxMaxPendingRecoveryRequests + 1}).SetupWithManager(nil))
	assert.Equal(t, DefaultMaxPendingRecoveryRequests, (&RecoveryReconciler{}).maxPending())
}

// Identity digests length-prefix the user name and uid, so a NUL moved
// between them makes another digest.
func TestIdentityDigestLengthPrefixed(t *testing.T) {
	assert.NotEqual(t, IdentityDigest(testInstallID, "a\x00", "b"), IdentityDigest(testInstallID, "a", "\x00b"))
	assert.NotEqual(t, IdentityDigest(testInstallID, "ab", ""), IdentityDigest(testInstallID, "a", "b"))
	assert.Len(t, IdentityDigest(testInstallID, "alice", "uid"), 64)
}
