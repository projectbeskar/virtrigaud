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
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// installPolicy installs the authority policy for ns (named after ns so
// tests do not collide), grants tenant and the manager ServiceAccount every
// verb on ConfigMaps and Leases in ns, and returns clients acting as each.
func installPolicy(t *testing.T, admin kubernetes.Interface, ns string) (tenant, manager kubernetes.Interface, managerUser string) {
	t.Helper()
	ctx := context.Background()
	managerUser = "system:serviceaccount:" + ns + ":manager"
	policy, binding := AuthorityPolicy(ns, managerUser, LeaderElectionID, DefaultCeremonyGroup)
	policy.Name = AuthorityPolicyName + "-" + ns
	binding.Name, binding.Spec.PolicyName = policy.Name, policy.Name
	_, err := admin.AdmissionregistrationV1().ValidatingAdmissionPolicies().Create(ctx, policy, metav1.CreateOptions{})
	require.NoError(t, err, "the policy compiles (CEL and its cost)")
	_, err = admin.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Create(ctx, binding, metav1.CreateOptions{})
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = admin.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Delete(ctx, binding.Name, metav1.DeleteOptions{})
		_ = admin.AdmissionregistrationV1().ValidatingAdmissionPolicies().Delete(ctx, policy.Name, metav1.DeleteOptions{})
	})
	_, err = admin.RbacV1().Roles(ns).Create(ctx, &rbacv1.Role{
		ObjectMeta: metav1.ObjectMeta{Name: "all"},
		Rules: []rbacv1.PolicyRule{
			{APIGroups: []string{""}, Resources: []string{"configmaps"}, Verbs: []string{"*"}},
			{APIGroups: []string{"coordination.k8s.io"}, Resources: []string{"leases"}, Verbs: []string{"*"}},
		},
	}, metav1.CreateOptions{})
	require.NoError(t, err)
	_, err = admin.RbacV1().RoleBindings(ns).Create(ctx, &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "all"},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: "all"},
		Subjects: []rbacv1.Subject{
			{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: "tenant"},
			{Kind: rbacv1.ServiceAccountKind, Name: "manager", Namespace: ns},
		},
	}, metav1.CreateOptions{})
	require.NoError(t, err)
	as := func(user string) kubernetes.Interface {
		c := rest.CopyConfig(testEnv(t))
		c.Impersonate = rest.ImpersonationConfig{UserName: user}
		cs, err := kubernetes.NewForConfig(c)
		require.NoError(t, err)
		return cs
	}
	tenant, manager = as("tenant"), as(managerUser)
	// The policy takes effect asynchronously: probe until it refuses.
	require.Eventually(t, func() bool {
		_, err := tenant.CoreV1().ConfigMaps(ns).Create(ctx, &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{GenerateName: InitConfigMapPrefix}}, metav1.CreateOptions{})
		return err != nil && strings.Contains(err.Error(), "only the VirtRigaud manager may create")
	}, 30*time.Second, 200*time.Millisecond)
	return tenant, manager, managerUser
}

// requireDenied requires err to be the policy's denial carrying msg.
func requireDenied(t *testing.T, err error, msg string) {
	t.Helper()
	require.Error(t, err)
	assert.True(t, apierrors.IsInvalid(err) || apierrors.IsForbidden(err), err.Error())
	assert.Contains(t, err.Error(), msg)
}

func cmPatch(t *testing.T, cs kubernetes.Interface, ns, name, body string) error {
	t.Helper()
	_, err := cs.CoreV1().ConfigMaps(ns).Patch(context.Background(), name, types.JSONPatchType, []byte(body), metav1.PatchOptions{})
	return err
}

func leasePatch(t *testing.T, cs kubernetes.Interface, ns, body string) error {
	t.Helper()
	_, err := cs.CoordinationV1().Leases(ns).Patch(context.Background(), LeaderElectionID, types.JSONPatchType, []byte(body),
		metav1.PatchOptions{})
	return err
}

// The authority policy: only the manager creates or changes the authority
// objects; floor records, epochs and the generation only rise; markers and
// tombstones never change; nothing is deleted while the namespace is live,
// and everything may be deleted once it is terminating.
func TestAuthorityPolicy_Envtest(t *testing.T) {
	admin, ns := testClient(t)
	ctx := context.Background()
	tenant, manager, _ := installPolicy(t, admin, ns)
	uid := newUID()
	cm := func(name string, data map[string]string) *corev1.ConfigMap {
		return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: name}, Data: data}
	}
	floor := floorData(uid, 5, 1, LogPosition{Incarnation: 1, Seq: 3}, 1)

	// CREATE: reserved names only by the manager.
	for _, name := range []string{FloorName(uid), InitName(uid), RetiredName(uid)} {
		_, err := tenant.CoreV1().ConfigMaps(ns).Create(ctx, cm(name, floor), metav1.CreateOptions{})
		requireDenied(t, err, "only the VirtRigaud manager may create")
		_, err = admin.CoreV1().ConfigMaps(ns).Create(ctx, cm(name, floor), metav1.CreateOptions{})
		requireDenied(t, err, "only the VirtRigaud manager may create")
	}
	_, err := tenant.CoreV1().ConfigMaps(ns).Create(ctx, cm("ordinary", nil), metav1.CreateOptions{})
	require.NoError(t, err, "other ConfigMaps are not matched")
	require.NoError(t, tenant.CoreV1().ConfigMaps(ns).Delete(ctx, "ordinary", metav1.DeleteOptions{}))
	holder := "x"
	_, err = tenant.CoordinationV1().Leases(ns).Create(ctx, &coordinationv1.Lease{
		ObjectMeta: metav1.ObjectMeta{Name: LeaderElectionID}, Spec: coordinationv1.LeaseSpec{HolderIdentity: &holder}},
		metav1.CreateOptions{})
	requireDenied(t, err, "only the VirtRigaud manager may create")

	_, err = manager.CoreV1().ConfigMaps(ns).Create(ctx, cm(FloorName(uid), floor), metav1.CreateOptions{})
	require.NoError(t, err)
	_, err = manager.CoreV1().ConfigMaps(ns).Create(ctx, cm(InitName(uid), map[string]string{"providerUID": uid}),
		metav1.CreateOptions{})
	require.NoError(t, err)

	// UPDATE of the floor record: the manager, raising only.
	requireDenied(t, cmPatch(t, tenant, ns, FloorName(uid), `[{"op":"replace","path":"/data/issued","value":"6"}]`),
		"only the VirtRigaud manager may change")
	require.NoError(t, cmPatch(t, manager, ns, FloorName(uid), `[{"op":"replace","path":"/data/issued","value":"6"}]`))
	requireDenied(t, cmPatch(t, manager, ns, FloorName(uid), `[{"op":"replace","path":"/data/issued","value":"4"}]`),
		"may only be raised")
	requireDenied(t, cmPatch(t, manager, ns, FloorName(uid), `[{"op":"replace","path":"/data/ealAppliedSeq","value":"2"}]`),
		"may only be raised")
	requireDenied(t, cmPatch(t, manager, ns, FloorName(uid), `[{"op":"remove","path":"/data/generation"}]`),
		"may only be raised")
	require.NoError(t, cmPatch(t, manager, ns, FloorName(uid),
		`[{"op":"replace","path":"/data/ealAppliedIncarnation","value":"2"},{"op":"replace","path":"/data/ealAppliedSeq","value":"1"}]`),
		"a new incarnation restarts the sequence")
	requireDenied(t, cmPatch(t, admin, ns, FloorName(uid), `[{"op":"replace","path":"/data/issued","value":"1"}]`),
		"only the VirtRigaud manager may change")

	// The marker never changes.
	requireDenied(t, cmPatch(t, manager, ns, InitName(uid), `[{"op":"add","path":"/data/x","value":"y"}]`), "never changed")

	// The Lease: epochs and the generation only rise; renews pass.
	_, err = manager.CoordinationV1().Leases(ns).Create(ctx, &coordinationv1.Lease{
		ObjectMeta: metav1.ObjectMeta{Name: LeaderElectionID, Annotations: map[string]string{
			TermNonceAnnotation: "n1", GenerationAnnotation: "1", EpochAnnotation(uid): "5"}},
		Spec: coordinationv1.LeaseSpec{HolderIdentity: &holder}}, metav1.CreateOptions{})
	require.NoError(t, err)
	epochPath := annotationPath(EpochAnnotation(uid))
	require.NoError(t, leasePatch(t, manager, ns, `[{"op":"replace","path":"/spec/holderIdentity","value":"y"}]`))
	require.NoError(t, leasePatch(t, manager, ns, `[{"op":"replace","path":"`+epochPath+`","value":"7"}]`))
	requireDenied(t, leasePatch(t, manager, ns, `[{"op":"replace","path":"`+epochPath+`","value":"6"}]`), "may only rise")
	requireDenied(t, leasePatch(t, manager, ns, `[{"op":"remove","path":"`+epochPath+`"}]`), "may only rise")
	requireDenied(t, leasePatch(t, manager, ns,
		`[{"op":"replace","path":"`+annotationPath(GenerationAnnotation)+`","value":"0"}]`), "may only rise")
	requireDenied(t, leasePatch(t, tenant, ns, `[{"op":"replace","path":"/spec/holderIdentity","value":"t"}]`),
		"only the VirtRigaud manager may change")

	// DELETE: nobody while the namespace is live.
	requireDenied(t, manager.CoreV1().ConfigMaps(ns).Delete(ctx, FloorName(uid), metav1.DeleteOptions{}), "never deleted")
	requireDenied(t, admin.CoreV1().ConfigMaps(ns).Delete(ctx, InitName(uid), metav1.DeleteOptions{}), "never deleted")
	requireDenied(t, admin.CoordinationV1().Leases(ns).Delete(ctx, LeaderElectionID, metav1.DeleteOptions{}), "never deleted")

	// Deleting the namespace (an uninstall) is not wedged: once it is
	// terminating, deletes pass (envtest runs no namespace controller, so
	// the test deletes the objects itself).
	require.NoError(t, admin.CoreV1().Namespaces().Delete(ctx, ns, metav1.DeleteOptions{}))
	require.Eventually(t, func() bool {
		return admin.CoreV1().ConfigMaps(ns).Delete(ctx, FloorName(uid), metav1.DeleteOptions{}) == nil
	}, 30*time.Second, 200*time.Millisecond)
	require.NoError(t, admin.CoreV1().ConfigMaps(ns).Delete(ctx, InitName(uid), metav1.DeleteOptions{}))
	require.NoError(t, admin.CoordinationV1().Leases(ns).Delete(ctx, LeaderElectionID, metav1.DeleteOptions{}))
}

// The manager's own lock and acquisition pass the policy: the policy does
// not get in the way of what the manager legitimately writes, and a second
// term's commit raises the epoch.
func TestAuthorityPolicy_ManagerAcquisitionPasses(t *testing.T) {
	admin, ns := testClient(t)
	_, manager, _ := installPolicy(t, admin, ns)
	log := &DirLog{Dir: t.TempDir()}
	uid := newUID()
	la := newTestLock(t, manager, ns, "a")
	becomeLeader(t, la)
	require.Equal(t, uint64(2), requireEpoch(t, newTestAuthority(t, manager, la, log), uid))
	require.NoError(t, renew(context.Background(), la))
	lb := newTestLock(t, manager, ns, "b")
	becomeLeader(t, lb)
	require.Equal(t, uint64(3), requireEpoch(t, newTestAuthority(t, manager, lb, log), uid))
	require.NoError(t, newTestAuthority(t, manager, lb, log).Retire(context.Background(), uid))
}

// CheckPolicy accepts the policy as built and refuses a missing policy or
// binding, a binding that narrows the match, a binding that only warns,
// and a policy whose validations were changed.
func TestCheckPolicy(t *testing.T) {
	admin, ns := testClient(t)
	ctx := context.Background()
	scheme := clientgoscheme.Scheme
	r, err := client.New(testEnv(t), client.Options{Scheme: scheme})
	require.NoError(t, err)
	user := "system:serviceaccount:" + ns + ":manager"
	check := func() error { return CheckPolicy(ctx, r, ns, user, LeaderElectionID, DefaultCeremonyGroup) }
	vaps := admin.AdmissionregistrationV1().ValidatingAdmissionPolicies()
	bindings := admin.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings()

	require.Error(t, check(), "missing")
	policy, binding := AuthorityPolicy(ns, user, LeaderElectionID, DefaultCeremonyGroup)
	_, err = vaps.Create(ctx, policy, metav1.CreateOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = vaps.Delete(ctx, AuthorityPolicyName, metav1.DeleteOptions{}) })
	require.Error(t, check(), "binding missing")
	_, err = bindings.Create(ctx, binding, metav1.CreateOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = bindings.Delete(ctx, AuthorityPolicyName, metav1.DeleteOptions{}) })
	require.NoError(t, check())
	require.Error(t, CheckPolicy(ctx, r, ns, "system:serviceaccount:"+ns+":other", LeaderElectionID, DefaultCeremonyGroup), "another manager")
	require.ErrorContains(t, CheckPolicy(ctx, r, ns, user, LeaderElectionID, "other-group"), "variables",
		"a policy naming another ceremony group")
	require.Error(t, CheckPolicy(ctx, r, ns, user, LeaderElectionID, "a'b"), "an unquotable ceremony group")

	mutateBinding := func(f func(*admissionregistrationv1.ValidatingAdmissionPolicyBinding)) {
		b, err := bindings.Get(ctx, AuthorityPolicyName, metav1.GetOptions{})
		require.NoError(t, err)
		f(b)
		_, err = bindings.Update(ctx, b, metav1.UpdateOptions{})
		require.NoError(t, err)
	}
	mutateBinding(func(b *admissionregistrationv1.ValidatingAdmissionPolicyBinding) {
		b.Spec.MatchResources = &admissionregistrationv1.MatchResources{
			NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"x": "y"}}}
	})
	require.ErrorContains(t, check(), "narrows")
	mutateBinding(func(b *admissionregistrationv1.ValidatingAdmissionPolicyBinding) {
		b.Spec.MatchResources = nil
		b.Spec.ValidationActions = []admissionregistrationv1.ValidationAction{admissionregistrationv1.Warn}
	})
	require.ErrorContains(t, check(), "Deny")
	mutateBinding(func(b *admissionregistrationv1.ValidatingAdmissionPolicyBinding) {
		b.Spec.ValidationActions = []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny}
	})
	require.NoError(t, check())

	p, err := vaps.Get(ctx, AuthorityPolicyName, metav1.GetOptions{})
	require.NoError(t, err)
	p.Spec.Validations = p.Spec.Validations[1:]
	_, err = vaps.Update(ctx, p, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.ErrorContains(t, check(), "validations")
}
