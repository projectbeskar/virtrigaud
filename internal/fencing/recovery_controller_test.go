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
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	infrav1alpha1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1alpha1"
	infrav1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
)

// recFixture is a namespace with a fencing Provider whose authority log is
// initialised, an authority on a fake object store, and a recovery
// reconciler that reads the API server uncached.
type recFixture struct {
	t        *testing.T
	cfg      *rest.Config
	admin    kubernetes.Interface
	cl       client.Client
	ns       string
	provider *infrav1beta1.Provider
	log      *logFixture
	auth     *Authority
	r        *RecoveryReconciler
}

// The users of the recovery tests.
var (
	alice = testUser{name: "alice", uid: "uid-alice", groups: []string{"team-a"}}
	bob   = testUser{name: "bob", uid: "uid-bob", groups: []string{"team-b"}}
	carol = testUser{name: "carol", uid: "uid-carol"}
)

// newRecFixture returns a fixture; alice, bob and carol may file and
// approve in its namespace.
func newRecFixture(t *testing.T) *recFixture {
	t.Helper()
	cfg := recoveryEnv(t)
	admin, ns := testClient(t)
	cl, err := client.New(cfg, client.Options{Scheme: recoveryScheme(t)})
	require.NoError(t, err)
	f := &recFixture{t: t, cfg: cfg, admin: admin, cl: cl, ns: ns, log: newLogFixture(t)}
	_, f.auth = logTerm(t, admin, ns, f.log.log, nil, nil)
	f.provider = f.newProvider(ns, "ch")
	grantRecovery(t, admin, ns, alice.name, bob.name, carol.name)
	f.r = &RecoveryReconciler{Client: cl, APIReader: cl, SAR: admin.AuthorizationV1().SubjectAccessReviews(),
		Log: f.auth, InstallID: testInstallID, Profile: RecoveryProfileStandard}
	// Creation times have whole-second precision: start in a second after
	// every policy object's last change.
	time.Sleep(1100 * time.Millisecond)
	return f
}

// newProvider creates a fencing Provider and initialises its log.
func (f *recFixture) newProvider(ns, name string) *infrav1beta1.Provider {
	f.t.Helper()
	p := &infrav1beta1.Provider{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
		Spec: infrav1beta1.ProviderSpec{Type: infrav1beta1.ProviderTypeCloudHypervisor, Endpoint: "https://ch.invalid",
			CredentialSecretRef: infrav1beta1.ObjectRef{Name: "creds"},
			Runtime:             &infrav1beta1.ProviderRuntimeSpec{Image: "registry.invalid/ch:dev"}},
	}
	require.NoError(f.t, f.cl.Create(context.Background(), p))
	requireEpoch(f.t, f.auth, string(p.UID))
	return p
}

// file creates a request by u for the fixture's Provider (edit adjusts it).
func (f *recFixture) file(u testUser, name string, edit func(*infrav1alpha1.FencingRecoveryRequest)) *infrav1alpha1.FencingRecoveryRequest {
	f.t.Helper()
	cl, cs := as(f.t, f.cfg, u)
	r := newRequest(f.ns, name, identityOf(f.t, cs), f.provider.Name, string(f.provider.UID))
	if edit != nil {
		edit(r)
	}
	require.NoError(f.t, cl.Create(context.Background(), r))
	return f.get(r)
}

// get re-reads req.
func (f *recFixture) get(req *infrav1alpha1.FencingRecoveryRequest) *infrav1alpha1.FencingRecoveryRequest {
	f.t.Helper()
	out := &infrav1alpha1.FencingRecoveryRequest{}
	require.NoError(f.t, f.cl.Get(context.Background(), client.ObjectKeyFromObject(req), out))
	return out
}

// approve creates u's decision on req, naming its current spec digest.
func (f *recFixture) approve(u testUser, req *infrav1alpha1.FencingRecoveryRequest, d infrav1alpha1.FencingRecoveryDecision,
	edit func(*infrav1alpha1.FencingRecoveryApproval)) *infrav1alpha1.FencingRecoveryApproval {
	f.t.Helper()
	digest, err := SpecDigest(req.Spec)
	require.NoError(f.t, err)
	cl, cs := as(f.t, f.cfg, u)
	a := newApproval(f.ns, u.name+"-"+req.Name+"-"+newUID()[:4], identityOf(f.t, cs), req, digest, d)
	if edit != nil {
		edit(a)
	}
	require.NoError(f.t, cl.Create(context.Background(), a))
	return a
}

// eval evaluates req (re-read) and returns its status.
func (f *recFixture) eval(req *infrav1alpha1.FencingRecoveryRequest) infrav1alpha1.FencingRecoveryRequestStatus {
	f.t.Helper()
	st := f.r.Evaluate(context.Background(), f.get(req)).Status
	return st
}

// requirePhase requires st to be phase with the Approved condition's reason.
func requirePhase(t *testing.T, st infrav1alpha1.FencingRecoveryRequestStatus, phase infrav1alpha1.FencingRecoveryPhase, reason string) {
	t.Helper()
	c := meta.FindStatusCondition(st.Conditions, RecoveryConditionApproved)
	require.NotNil(t, c)
	require.Equal(t, phase, st.Phase, "%s: %s", c.Reason, c.Message)
	require.Equal(t, reason, c.Reason, c.Message)
}

// A request by an authorised requester waits for an approval, is approved
// by one distinct authorised approver (guard fencing-recovery-approval-count:
// never without one), its consumed record names both people by digest, and
// once consumed in the authority log it is rejected (guard
// fencing-recovery-consumed-check). Reconcile writes the status.
func TestRecovery_ApproveAndConsume(t *testing.T) {
	ctx := context.Background()
	f := newRecFixture(t)
	req := f.file(alice, "restore", nil)

	st := f.eval(req)
	requirePhase(t, st, infrav1alpha1.PhasePending, ReasonAwaitingApprovals)
	digest, err := SpecDigest(req.Spec)
	require.NoError(t, err)
	assert.Equal(t, digest, st.SpecDigest)
	assert.Equal(t, []string{string(f.provider.UID)}, st.ObservedProviderUIDs)
	require.NotNil(t, st.Policy, "the recovery policy in force")
	assert.Len(t, st.Policy.Objects, 7)
	assert.Equal(t, PolicyRoleAPIService, st.Policy.Objects[0].Role)

	// Status claims nothing: a forged Approved status gives no consumed
	// record without a fresh evaluation that approves.
	forged := f.get(req)
	forged.Status = infrav1alpha1.FencingRecoveryRequestStatus{Phase: infrav1alpha1.PhaseApproved, SpecDigest: digest,
		Approvals: []infrav1alpha1.RecoveryApprovalStatus{{Approval: "x", Counted: true, Decision: infrav1alpha1.DecisionApprove}}}
	_, err = ConsumedRecord(testInstallID, forged, f.r.Evaluate(ctx, forged))
	require.Error(t, err, "pending in a fresh evaluation")

	f.approve(bob, req, infrav1alpha1.DecisionApprove, nil)
	_, err = f.r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: f.ns, Name: req.Name}})
	require.NoError(t, err)
	req = f.get(req)
	requirePhase(t, req.Status, infrav1alpha1.PhaseApproved, ReasonApproved)
	require.Len(t, req.Status.Approvals, 1)
	assert.True(t, req.Status.Approvals[0].Counted)
	assert.Equal(t, "bob", req.Status.Approvals[0].Username)

	ev := f.r.Evaluate(ctx, req)
	require.Equal(t, infrav1alpha1.PhaseApproved, ev.Status.Phase)
	// An evaluation of one spec does not consume another (guard
	// fencing-consumed-record-fresh): the status digest is forged to match.
	other := req.DeepCopy()
	other.Spec.Reason = "something else"
	other.Status.SpecDigest, err = SpecDigest(other.Spec)
	require.NoError(t, err)
	_, err = ConsumedRecord(testInstallID, other, ev)
	require.Error(t, err, "the evaluation is of another spec")

	c, err := ConsumedRecord(testInstallID, req, ev)
	require.NoError(t, err)
	require.Len(t, c.Approvals, 2, "the requester and the approver")
	assert.Equal(t, IdentityDigest(testInstallID, "alice", "uid-alice"), c.Approvals[0].IdentityDigest)
	assert.Equal(t, IdentityDigest(testInstallID, "bob", "uid-bob"), c.Approvals[1].IdentityDigest)
	for _, ap := range c.Approvals {
		assert.NotContains(t, ap.IdentityDigest, "bob")
	}
	_, err = f.auth.ConsumeRequest(ctx, string(f.provider.UID), c)
	require.NoError(t, err)
	requirePhase(t, f.eval(req), infrav1alpha1.PhaseRejected, ReasonRequestConsumed)

	// Terminal phases stay.
	_, err = f.r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: f.ns, Name: req.Name}})
	require.NoError(t, err)
	assert.Equal(t, infrav1alpha1.PhaseRejected, f.get(req).Status.Phase)
	_, err = f.r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: f.ns, Name: req.Name}})
	require.NoError(t, err)
	assert.Equal(t, infrav1alpha1.PhaseRejected, f.get(req).Status.Phase)
}

// Approvals count only when they name the request's uid and spec digest
// (guard fencing-recovery-approval-binding), come from someone other than
// the requester or an approver already counted (guard
// fencing-recovery-approver-distinct), and that person may approve (guard
// fencing-recovery-sar-verb: a read grant is not enough).
func TestRecovery_ApprovalsThatDoNotCount(t *testing.T) {
	ctx := context.Background()
	f := newRecFixture(t)
	req := f.file(alice, "restore", nil)

	f.approve(bob, req, infrav1alpha1.DecisionApprove, func(a *infrav1alpha1.FencingRecoveryApproval) {
		a.Spec.SpecDigest = strings.Repeat("0", 64)
	})
	f.approve(bob, req, infrav1alpha1.DecisionApprove, func(a *infrav1alpha1.FencingRecoveryApproval) {
		a.Spec.RequestRef.UID = "another-uid"
	})
	f.approve(alice, req, infrav1alpha1.DecisionApprove, nil)
	st := f.eval(req)
	requirePhase(t, st, infrav1alpha1.PhasePending, ReasonAwaitingApprovals)
	require.Len(t, st.Approvals, 3)
	for _, a := range st.Approvals {
		assert.False(t, a.Counted, a.Reason)
	}

	// dave may read providers/fencing but not approve.
	_, err := f.admin.RbacV1().Roles(f.ns).Create(ctx, &rbacv1.Role{
		ObjectMeta: metav1.ObjectMeta{Name: "reader"},
		Rules: []rbacv1.PolicyRule{
			{APIGroups: []string{infrav1alpha1.GroupVersion.Group}, Resources: []string{RecoveryApprovalResource}, Verbs: []string{"create"}},
			{APIGroups: []string{infrav1alpha1.GroupVersion.Group}, Resources: []string{"providers/fencing"}, Verbs: []string{"get"}},
		},
	}, metav1.CreateOptions{})
	require.NoError(t, err)
	_, err = f.admin.RbacV1().RoleBindings(f.ns).Create(ctx, roleBindingFor("reader", "reader", "dave"), metav1.CreateOptions{})
	require.NoError(t, err)
	f.approve(testUser{name: "dave"}, req, infrav1alpha1.DecisionApprove, nil)
	st = f.eval(req)
	requirePhase(t, st, infrav1alpha1.PhasePending, ReasonAwaitingApprovals)
	assert.Contains(t, st.Approvals[len(st.Approvals)-1].Reason, "may not approve")

	// bob's valid approval counts; a second one by bob adds nothing.
	f.approve(bob, req, infrav1alpha1.DecisionApprove, nil)
	f.approve(bob, req, infrav1alpha1.DecisionApprove, nil)
	st = f.eval(req)
	requirePhase(t, st, infrav1alpha1.PhaseApproved, ReasonApproved)
	n := 0
	for _, a := range st.Approvals {
		if a.Counted {
			n++
		}
	}
	assert.Equal(t, 1, n, "one person, one approval")
}

// An authorised rejection rejects the request for good (guard
// fencing-recovery-reject-final); an unauthorised one does not count.
func TestRecovery_Rejection(t *testing.T) {
	f := newRecFixture(t)
	req := f.file(alice, "restore", nil)
	// mallory may create approvals but not approve.
	_, err := f.admin.RbacV1().Roles(f.ns).Create(context.Background(), &rbacv1.Role{
		ObjectMeta: metav1.ObjectMeta{Name: "approvals-only"},
		Rules: []rbacv1.PolicyRule{{APIGroups: []string{infrav1alpha1.GroupVersion.Group},
			Resources: []string{RecoveryApprovalResource}, Verbs: []string{"create"}}},
	}, metav1.CreateOptions{})
	require.NoError(t, err)
	_, err = f.admin.RbacV1().RoleBindings(f.ns).Create(context.Background(),
		roleBindingFor("approvals-only", "approvals-only", "mallory"), metav1.CreateOptions{})
	require.NoError(t, err)
	f.approve(testUser{name: "mallory"}, req, infrav1alpha1.DecisionReject, nil)
	requirePhase(t, f.eval(req), infrav1alpha1.PhasePending, ReasonAwaitingApprovals)
	f.approve(carol, req, infrav1alpha1.DecisionReject, nil)
	f.approve(bob, req, infrav1alpha1.DecisionApprove, nil)
	requirePhase(t, f.eval(req), infrav1alpha1.PhaseRejected, ReasonApprovalRejected)
}

// The requester must be authorised for the action on every covered
// Provider, by name in the Provider's namespace (guard
// fencing-recovery-sar-every-provider), and so must each approver; every
// covered Provider must carry the uid the request names (guard
// fencing-recovery-provider-uid).
func TestRecovery_EveryCoveredProvider(t *testing.T) {
	ctx := context.Background()
	f := newRecFixture(t)
	_, ns2 := testClient(t)
	p2 := f.newProvider(ns2, "ch2")
	time.Sleep(1100 * time.Millisecond)
	wide := func(r *infrav1alpha1.FencingRecoveryRequest) {
		r.Spec.AdditionalProviders = []infrav1alpha1.RecoveryAdditionalProvider{{Namespace: ns2, Name: p2.Name, UID: string(p2.UID)}}
	}
	denied := f.file(alice, "wide-denied", wide)
	requirePhase(t, f.eval(denied), infrav1alpha1.PhaseRejected, ReasonRequesterNotAuthorized)

	grantRecovery(t, f.admin, ns2, alice.name)
	req := f.file(alice, "wide", wide)
	requirePhase(t, f.eval(req), infrav1alpha1.PhasePending, ReasonAwaitingApprovals)
	f.approve(bob, req, infrav1alpha1.DecisionApprove, nil)
	st := f.eval(req)
	requirePhase(t, st, infrav1alpha1.PhasePending, ReasonAwaitingApprovals)
	assert.Contains(t, st.Approvals[0].Reason, ns2, "bob may not approve for the second Provider")
	assert.ElementsMatch(t, []string{string(f.provider.UID), string(p2.UID)}, st.ObservedProviderUIDs)

	wrongUID := f.file(alice, "wrong-uid", func(r *infrav1alpha1.FencingRecoveryRequest) {
		r.Spec.AdditionalProviders = []infrav1alpha1.RecoveryAdditionalProvider{{Namespace: ns2, Name: p2.Name, UID: "not-its-uid"}}
	})
	requirePhase(t, f.eval(wrongUID), infrav1alpha1.PhaseRejected, ReasonProviderMismatch)
	missing := f.file(alice, "missing", func(r *infrav1alpha1.FencingRecoveryRequest) { r.Spec.ProviderRef.Name = "nope" })
	requirePhase(t, f.eval(missing), infrav1alpha1.PhaseRejected, ReasonProviderMismatch)

	// A Provider that is not a fencing Provider.
	plain := &infrav1beta1.Provider{ObjectMeta: metav1.ObjectMeta{Namespace: f.ns, Name: "plain"},
		Spec: infrav1beta1.ProviderSpec{Type: infrav1beta1.ProviderTypeLibvirt, Endpoint: "https://l.invalid",
			CredentialSecretRef: infrav1beta1.ObjectRef{Name: "creds"},
			Runtime:             &infrav1beta1.ProviderRuntimeSpec{Image: "registry.invalid/l:dev"}}}
	require.NoError(t, f.cl.Create(ctx, plain))
	notFencing := f.file(alice, "not-fencing", func(r *infrav1alpha1.FencingRecoveryRequest) {
		r.Spec.ProviderRef.Name, r.Spec.ProviderUID = plain.Name, string(plain.UID)
	})
	requirePhase(t, f.eval(notFencing), infrav1alpha1.PhaseRejected, ReasonProviderMismatch)
}

// A change of the recovery policy (here an edit of the authority objects
// policy's binding, put back afterwards) records a new policy that takes
// force at its observation: a request or approval created before is never
// acted on (guard fencing-recovery-created-after-policy), and one created
// after is.
func TestRecovery_PolicyContinuity(t *testing.T) {
	ctx := context.Background()
	f := newRecFixture(t)
	old := f.file(alice, "before", nil)
	early := f.approve(bob, old, infrav1alpha1.DecisionApprove, nil)
	requirePhase(t, f.eval(old), infrav1alpha1.PhaseApproved, ReasonApproved)

	bindings := f.admin.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings()
	edit := func(actions ...admissionregistrationv1.ValidationAction) {
		b, err := bindings.Get(ctx, AuthorityPolicyName, metav1.GetOptions{})
		require.NoError(t, err)
		b.Spec.ValidationActions = actions
		_, err = bindings.Update(ctx, b, metav1.UpdateOptions{})
		require.NoError(t, err)
	}
	edit(admissionregistrationv1.Deny, admissionregistrationv1.Audit)
	edit(admissionregistrationv1.Deny)
	requirePhase(t, f.eval(old), infrav1alpha1.PhaseRejected, ReasonCreatedBeforePolicy)

	// The change took force at its observation, rounded up to the second;
	// creation times are truncated to the second.
	time.Sleep(2100 * time.Millisecond)
	fresh := f.file(alice, "after", nil)
	// An approval from before the change (of another request) cannot be
	// reused; it names another request anyway, so use a fresh one.
	st := f.eval(fresh)
	requirePhase(t, st, infrav1alpha1.PhasePending, ReasonAwaitingApprovals)
	f.approve(bob, fresh, infrav1alpha1.DecisionApprove, nil)
	requirePhase(t, f.eval(fresh), infrav1alpha1.PhaseApproved, ReasonApproved)
	assert.NotEmpty(t, early.Name)
}

// An approval created before the policy in force took force does not
// count, even for a request created after it.
func TestRecovery_ApprovalBeforePolicy(t *testing.T) {
	f := newRecFixture(t)
	req := f.file(alice, "restore", nil)
	digest, err := SpecDigest(req.Spec)
	require.NoError(t, err)
	// An approval object as the API server would hold it, created a second
	// before the request (an approval cannot be created before its request
	// through the API, so it is evaluated from a fake client).
	bobCS := func() kubernetes.Interface { _, cs := as(t, f.cfg, bob); return cs }()
	a := newApproval(f.ns, "stale", identityOf(t, bobCS), req, digest, infrav1alpha1.DecisionApprove)
	a.CreationTimestamp = metav1.NewTime(time.Unix(1, 0))
	a.UID = "approval-uid"
	r := cloneReconciler(f.r)
	r.Client = fakeReader(t, a)
	st := r.Evaluate(context.Background(), req).Status
	requirePhase(t, st, infrav1alpha1.PhasePending, ReasonAwaitingApprovals)
	require.Len(t, st.Approvals, 1)
	assert.Contains(t, st.Approvals[0].Reason, "before the recovery policy")
}

// The manager checks again what admission enforces: a system identity as
// requester or approver, a system:masters approver, and notAfter (guards
// fencing-recovery-no-system-identity, fencing-recovery-not-after).
func TestRecovery_ManagerRechecks(t *testing.T) {
	ctx := context.Background()
	f := newRecFixture(t)
	req := f.file(alice, "restore", nil)

	sys := req.DeepCopy()
	sys.Spec.Requester = infrav1alpha1.RecoveryIdentity{Username: "system:serviceaccount:" + f.ns + ":robot"}
	st := f.r.Evaluate(ctx, sys).Status
	requirePhase(t, st, infrav1alpha1.PhaseRejected, ReasonInvalidRequest)

	long := req.DeepCopy()
	long.Spec.NotAfter = metav1.NewTime(long.CreationTimestamp.Add(48 * time.Hour))
	st = f.r.Evaluate(ctx, long).Status
	requirePhase(t, st, infrav1alpha1.PhaseRejected, ReasonInvalidRequest)

	later := cloneReconciler(f.r)
	later.Now = func() time.Time { return req.Spec.NotAfter.Add(time.Second) }
	st = later.Evaluate(ctx, req).Status
	requirePhase(t, st, infrav1alpha1.PhaseExpired, ReasonExpired)

	// A system:masters approver and a system identity approver, as stored
	// objects that admission would have refused (a fake client).
	digest, err := SpecDigest(req.Spec)
	require.NoError(t, err)
	_, err = f.admin.RbacV1().RoleBindings(f.ns).Create(ctx, roleBindingFor("recovery-root", "recovery", "root"), metav1.CreateOptions{})
	require.NoError(t, err)
	root := newApproval(f.ns, "root", infrav1alpha1.RecoveryIdentity{Username: "root",
		Groups: []string{SystemMastersGroup, "system:authenticated"}}, req, digest, infrav1alpha1.DecisionApprove)
	root.CreationTimestamp, root.UID = metav1.NewTime(time.Now()), "root-uid"
	robot := newApproval(f.ns, "robot", infrav1alpha1.RecoveryIdentity{Username: "system:serviceaccount:" + f.ns + ":robot",
		Groups: []string{SystemMastersGroup}}, req, digest, infrav1alpha1.DecisionApprove)
	robot.CreationTimestamp, robot.UID = metav1.NewTime(time.Now()), "robot-uid"
	r := cloneReconciler(f.r)
	r.Client = fakeReader(t, root, robot)
	st = r.Evaluate(ctx, req).Status
	requirePhase(t, st, infrav1alpha1.PhasePending, ReasonAwaitingApprovals)
	for _, a := range st.Approvals {
		assert.False(t, a.Counted, a.Approval)
	}
}

// No request is acted on while the seal policy is not as expected (guard
// fencing-recovery-seal-check); here its binding only warns.
func TestRecovery_SealPolicyMissing(t *testing.T) {
	ctx := context.Background()
	f := newRecFixture(t)
	req := f.file(alice, "restore", nil)
	f.approve(bob, req, infrav1alpha1.DecisionApprove, nil)
	bindings := f.admin.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings()
	set := func(a admissionregistrationv1.ValidationAction) {
		b, err := bindings.Get(ctx, RecoverySealPolicyName, metav1.GetOptions{})
		require.NoError(t, err)
		b.Spec.ValidationActions = []admissionregistrationv1.ValidationAction{a}
		_, err = bindings.Update(ctx, b, metav1.UpdateOptions{})
		require.NoError(t, err)
	}
	set(admissionregistrationv1.Warn)
	t.Cleanup(func() { set(admissionregistrationv1.Deny) })
	requirePhase(t, f.eval(req), infrav1alpha1.PhasePending, ReasonRecoveryPolicyMissing)
}

// The regulated profile needs two approvers for a generation-advancing
// action and verified approver signatures, which do not exist yet: no
// approval counts. Non-advancing actions need one approver in both.
func TestRecovery_RequiredApprovers(t *testing.T) {
	assert.Equal(t, 1, RequiredApprovers(RecoveryProfileStandard, infrav1alpha1.ActionAuthorityRestore))
	assert.Equal(t, 2, RequiredApprovers(RecoveryProfileRegulated, infrav1alpha1.ActionAuthorityRestore))
	assert.Equal(t, 2, RequiredApprovers(RecoveryProfileRegulated, infrav1alpha1.ActionClockFloorReset))
	assert.Equal(t, 1, RequiredApprovers(RecoveryProfileRegulated, infrav1alpha1.ActionQuarantine))

	f := newRecFixture(t)
	f.r.Profile = RecoveryProfileRegulated
	req := f.file(alice, "restore", nil)
	f.approve(bob, req, infrav1alpha1.DecisionApprove, nil)
	f.approve(carol, req, infrav1alpha1.DecisionApprove, nil)
	st := f.eval(req)
	requirePhase(t, st, infrav1alpha1.PhasePending, ReasonAwaitingApprovals)
	assert.Contains(t, st.Approvals[0].Reason, "signatures")
}

// The impersonation reach check warns when anyone besides system:masters
// may impersonate users, and says Unknown when RBAC cannot be listed.
func TestRecovery_ImpersonationReach(t *testing.T) {
	ctx := context.Background()
	f := newRecFixture(t)
	req := f.file(alice, "restore", nil)
	cond := func(r *RecoveryReconciler) *metav1.Condition {
		st := r.Evaluate(ctx, f.get(req)).Status
		return meta.FindStatusCondition(st.Conditions, RecoveryConditionApproverImpersonable)
	}
	c := cond(f.r)
	require.NotNil(t, c)
	before := c.Status

	_, err := f.admin.RbacV1().ClusterRoles().Create(ctx, &rbacv1.ClusterRole{
		ObjectMeta: metav1.ObjectMeta{Name: "impersonator-" + f.ns},
		Rules:      []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"users"}, Verbs: []string{"impersonate"}}},
	}, metav1.CreateOptions{})
	require.NoError(t, err)
	_, err = f.admin.RbacV1().ClusterRoleBindings().Create(ctx, &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "impersonator-" + f.ns},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "impersonator-" + f.ns},
		Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: "eve-" + f.ns}},
	}, metav1.CreateOptions{})
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = f.admin.RbacV1().ClusterRoleBindings().Delete(ctx, "impersonator-"+f.ns, metav1.DeleteOptions{})
		_ = f.admin.RbacV1().ClusterRoles().Delete(ctx, "impersonator-"+f.ns, metav1.DeleteOptions{})
	})
	fresh := &RecoveryReconciler{Client: f.r.Client, APIReader: f.r.APIReader, SAR: f.r.SAR, Log: f.r.Log,
		InstallID: testInstallID, Profile: RecoveryProfileStandard}
	c = cond(fresh)
	require.NotNil(t, c)
	assert.Equal(t, metav1.ConditionTrue, c.Status, c.Message)
	assert.Contains(t, c.Message, "User/eve-"+f.ns)
	t.Logf("before the grant: %s", before)

	// A reader that may not list RBAC: Unknown.
	noList, _ := as(t, f.cfg, testUser{name: "no-rbac-reader"})
	blind := &RecoveryReconciler{Client: f.r.Client, APIReader: f.r.APIReader, SAR: f.r.SAR, Log: f.r.Log,
		InstallID: testInstallID, Profile: RecoveryProfileStandard}
	blind.APIReader = splitReader{Reader: f.r.APIReader, rbac: noList}
	c = cond(blind)
	require.NotNil(t, c)
	assert.Equal(t, metav1.ConditionUnknown, c.Status)
}

// splitReader reads RBAC through rbac and everything else through Reader.
type splitReader struct {
	client.Reader
	rbac client.Reader
}

// List lists RBAC through rbac.
func (s splitReader) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	switch list.(type) {
	case *rbacv1.ClusterRoleList, *rbacv1.RoleList, *rbacv1.ClusterRoleBindingList, *rbacv1.RoleBindingList:
		return s.rbac.List(ctx, list, opts...)
	}
	return s.Reader.List(ctx, list, opts...)
}

// The reconciler refuses an incomplete configuration.
func TestRecovery_SetupRefusesIncompleteConfig(t *testing.T) {
	r := &RecoveryReconciler{Profile: "lenient"}
	require.Error(t, r.SetupWithManager(nil))
	r = &RecoveryReconciler{}
	require.Error(t, r.SetupWithManager(nil))
}

// cloneReconciler returns a reconciler configured as r, with its own
// impersonation cache.
func cloneReconciler(r *RecoveryReconciler) *RecoveryReconciler {
	return &RecoveryReconciler{Client: r.Client, APIReader: r.APIReader, SAR: r.SAR, Log: r.Log, InstallID: r.InstallID,
		Profile: r.Profile, Recorder: r.Recorder, Now: r.Now}
}
