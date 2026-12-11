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
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	authenticationv1 "k8s.io/api/authentication/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	infrav1alpha1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1alpha1"
	infrav1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
)

// devCRDDir is where the chart keeps the development-only CRDs.
var devCRDDir = filepath.Join("..", "..", "charts", "virtrigaud", "files", "dev-crds")

var (
	recoveryOnce sync.Once
	recoveryErr  error
)

// recoveryScheme is the scheme of the recovery tests' clients.
func recoveryScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(s))
	require.NoError(t, infrav1alpha1.AddToScheme(s))
	require.NoError(t, infrav1beta1.AddToScheme(s))
	return s
}

// recoveryEnv installs (once) the recovery CRDs from the chart's files, the
// Provider CRD, and the seal policy with its binding, and returns the admin
// config.
func recoveryEnv(t *testing.T) *rest.Config {
	t.Helper()
	cfg := testEnv(t)
	recoveryOnce.Do(func() { recoveryErr = installRecovery(cfg) })
	require.NoError(t, recoveryErr)
	return cfg
}

// installRecovery installs into the API server of cfg the recovery CRDs from
// the chart's files, the Provider CRD, the seal policy with its binding, and
// the authority objects policy under its own name.
func installRecovery(cfg *rest.Config) error {
	if _, err := envtest.InstallCRDs(cfg, envtest.CRDInstallOptions{
		Paths:              []string{devCRDDir, filepath.Join("..", "..", "config", "crd", "bases", "infra.virtrigaud.io_providers.yaml")},
		ErrorIfPathMissing: true,
	}); err != nil {
		return err
	}
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return err
	}
	policy, binding := RecoverySealPolicy()
	ctx := context.Background()
	if _, err := cs.AdmissionregistrationV1().ValidatingAdmissionPolicies().Create(ctx, policy, metav1.CreateOptions{}); err != nil {
		return err
	}
	if _, err := cs.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Create(ctx, binding, metav1.CreateOptions{}); err != nil {
		return err
	}
	// The authority objects policy under its own name (part of the
	// recovery policy), for a namespace no test uses. TestCheckPolicy
	// (policy_test.go, which runs before this file's tests) creates and
	// deletes objects of the same names.
	ap, ab := AuthorityPolicy("virtrigaud-recovery-tests", "system:serviceaccount:virtrigaud-recovery-tests:manager",
		LeaderElectionID, DefaultCeremonyGroup)
	if _, err := cs.AdmissionregistrationV1().ValidatingAdmissionPolicies().Create(ctx, ap, metav1.CreateOptions{}); err != nil {
		return err
	}
	_, err = cs.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Create(ctx, ab, metav1.CreateOptions{})
	return err
}

// testUser is an identity a test impersonates.
type testUser struct {
	name   string
	uid    string
	groups []string
	extra  map[string][]string
}

// as returns a controller-runtime client and a clientset acting as u.
func as(t *testing.T, cfg *rest.Config, u testUser) (client.Client, kubernetes.Interface) {
	t.Helper()
	c := rest.CopyConfig(cfg)
	c.Impersonate = rest.ImpersonationConfig{UserName: u.name, UID: u.uid, Groups: u.groups, Extra: u.extra}
	cl, err := client.New(c, client.Options{Scheme: recoveryScheme(t)})
	require.NoError(t, err)
	cs, err := kubernetes.NewForConfig(c)
	require.NoError(t, err)
	return cl, cs
}

// identityOf returns u's identity as the API server reports it (what the
// command-line tool puts in a request), from a SelfSubjectReview.
func identityOf(t *testing.T, cs kubernetes.Interface) infrav1alpha1.RecoveryIdentity {
	t.Helper()
	r, err := cs.AuthenticationV1().SelfSubjectReviews().Create(context.Background(), &authenticationv1.SelfSubjectReview{},
		metav1.CreateOptions{})
	require.NoError(t, err)
	return identityFromUserInfo(r.Status.UserInfo)
}

// identityFromUserInfo converts a UserInfo.
func identityFromUserInfo(u authenticationv1.UserInfo) infrav1alpha1.RecoveryIdentity {
	id := infrav1alpha1.RecoveryIdentity{Username: u.Username, UID: u.UID, Groups: append([]string(nil), u.Groups...)}
	if len(u.Extra) > 0 {
		id.Extra = map[string]infrav1alpha1.RecoveryExtraValue{}
		for k, v := range u.Extra {
			id.Extra[k] = append(infrav1alpha1.RecoveryExtraValue(nil), v...)
		}
	}
	return id
}

// grantRecovery grants users the opt-in recovery verbs in ns: create and
// read requests and approvals, and every action verb and approve on
// providers/fencing.
func grantRecovery(t *testing.T, admin kubernetes.Interface, ns string, users ...string) {
	t.Helper()
	ctx := context.Background()
	verbs := []string{"approve"}
	for _, a := range recoveryActions() {
		verbs = append(verbs, string(a))
	}
	_, err := admin.RbacV1().Roles(ns).Create(ctx, &rbacv1.Role{
		ObjectMeta: metav1.ObjectMeta{Name: "recovery"},
		Rules: []rbacv1.PolicyRule{
			{APIGroups: []string{infrav1alpha1.GroupVersion.Group}, Resources: []string{RecoveryRequestResource, RecoveryApprovalResource},
				Verbs: []string{"create", "get", "list", "watch", "update", "patch"}},
			{APIGroups: []string{infrav1alpha1.GroupVersion.Group}, Resources: []string{"providers/fencing"}, Verbs: verbs},
		},
	}, metav1.CreateOptions{})
	require.NoError(t, err)
	var subjects []rbacv1.Subject
	for _, u := range users {
		subjects = append(subjects, rbacv1.Subject{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: u})
	}
	_, err = admin.RbacV1().RoleBindings(ns).Create(ctx, &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "recovery"},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: "recovery"},
		Subjects:   subjects,
	}, metav1.CreateOptions{})
	require.NoError(t, err)
}

// recoveryActions lists every recovery action.
func recoveryActions() []infrav1alpha1.FencingRecoveryAction {
	return []infrav1alpha1.FencingRecoveryAction{infrav1alpha1.ActionAuthorityRestore, infrav1alpha1.ActionClockFloorReset,
		infrav1alpha1.ActionWKeyRotate, infrav1alpha1.ActionSiteRestore, infrav1alpha1.ActionFence,
		infrav1alpha1.ActionQuarantine, infrav1alpha1.ActionReenrol, infrav1alpha1.ActionJumpApproval}
}

// newRequest returns an authority_restore request for provider by id,
// expiring in an hour.
func newRequest(ns, name string, id infrav1alpha1.RecoveryIdentity, provider, providerUID string) *infrav1alpha1.FencingRecoveryRequest {
	return &infrav1alpha1.FencingRecoveryRequest{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
		Spec: infrav1alpha1.FencingRecoveryRequestSpec{
			Requester: id, Action: infrav1alpha1.ActionAuthorityRestore,
			ProviderRef: infrav1alpha1.RecoveryProviderRef{Name: provider}, ProviderUID: providerUID,
			Reason: "etcd restored from the 02:00 snapshot", Ticket: "CHG-1",
			NotAfter: metav1.NewTime(time.Now().Add(time.Hour)),
		},
	}
}

// roleBindingFor binds role to user.
func roleBindingFor(name, role, user string) *rbacv1.RoleBinding {
	return &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: role},
		Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: user}},
	}
}

// fakeReader is a fake client holding objs.
func fakeReader(t *testing.T, objs ...client.Object) client.Client {
	t.Helper()
	return fake.NewClientBuilder().WithScheme(recoveryScheme(t)).WithObjects(objs...).Build()
}
