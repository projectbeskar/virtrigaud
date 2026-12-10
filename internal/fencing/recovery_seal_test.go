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
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	infrav1alpha1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1alpha1"
)

// The seal policy against a real API server: a request or approval created
// in the creator's own name is stored; one claiming another user, or the
// creator with a group, uid or extra value changed, added or dropped, is
// denied; system identities may not file or approve, system:masters may not
// approve; notAfter must be within 24 hours of creation; and the spec cannot
// be changed afterwards (the CRDs' immutability rule).
func TestRecoverySeal_Envtest(t *testing.T) {
	cfg := recoveryEnv(t)
	admin, ns := testClient(t)
	ctx := context.Background()
	grantRecovery(t, admin, ns, "alice", "bob", "root", "system:node:worker-1")
	sa := "system:serviceaccount:" + ns + ":robot"
	grantRecovery2 := func() {
		_, err := admin.RbacV1().RoleBindings(ns).Create(ctx, roleBindingFor("recovery-sa", "recovery", sa), metav1.CreateOptions{})
		require.NoError(t, err)
	}
	grantRecovery2()

	alice := testUser{name: "alice", uid: "uid-alice", groups: []string{"team-a"}, extra: map[string][]string{"scopes": {"x", "y"}}}
	aliceCl, aliceCS := as(t, cfg, alice)
	aliceID := identityOf(t, aliceCS)
	require.Contains(t, aliceID.Groups, "system:authenticated")

	// The policy takes effect asynchronously: probe until it refuses a
	// forgery.
	require.Eventually(t, func() bool {
		forged := aliceID
		forged.Username = "mallory"
		err := aliceCl.Create(ctx, newRequest(ns, "probe-"+newUID()[:6], forged, "p", "u"))
		return err != nil && strings.Contains(err.Error(), "must be the creating user")
	}, 30*time.Second, 200*time.Millisecond)

	ok := newRequest(ns, "own-name", aliceID, "p", "u")
	require.NoError(t, aliceCl.Create(ctx, ok), "a request in the creator's own name is stored")

	forgeries := map[string]func(*infrav1alpha1.RecoveryIdentity){
		"another user":  func(id *infrav1alpha1.RecoveryIdentity) { id.Username = "bob" },
		"claimed uid":   func(id *infrav1alpha1.RecoveryIdentity) { id.UID = "uid-bob" },
		"dropped uid":   func(id *infrav1alpha1.RecoveryIdentity) { id.UID = "" },
		"added group":   func(id *infrav1alpha1.RecoveryIdentity) { id.Groups = append(id.Groups, "admins") },
		"dropped group": func(id *infrav1alpha1.RecoveryIdentity) { id.Groups = id.Groups[1:] },
		"added extra": func(id *infrav1alpha1.RecoveryIdentity) {
			id.Extra["more"] = infrav1alpha1.RecoveryExtraValue{"z"}
		},
		"changed extra": func(id *infrav1alpha1.RecoveryIdentity) {
			id.Extra["scopes"] = infrav1alpha1.RecoveryExtraValue{"x"}
		},
		"dropped extra": func(id *infrav1alpha1.RecoveryIdentity) { id.Extra = nil },
	}
	for name, forge := range forgeries {
		id := aliceID
		id.Groups = append([]string(nil), aliceID.Groups...)
		id.Extra = map[string]infrav1alpha1.RecoveryExtraValue{}
		for k, v := range aliceID.Extra {
			id.Extra[k] = v
		}
		forge(&id)
		err := aliceCl.Create(ctx, newRequest(ns, "forged-"+strings.ReplaceAll(name, " ", "-"), id, "p", "u"))
		requireDenied(t, err, "must be the creating user")
	}

	// Groups are compared as a set: the order does not matter.
	reordered := aliceID
	reordered.Groups = append([]string(nil), aliceID.Groups...)
	reordered.Groups[0], reordered.Groups[len(reordered.Groups)-1] = reordered.Groups[len(reordered.Groups)-1], reordered.Groups[0]
	require.NoError(t, aliceCl.Create(ctx, newRequest(ns, "reordered", reordered, "p", "u")))

	// System identities may not file.
	for _, sys := range []string{sa, "system:node:worker-1"} {
		cl, cs := as(t, cfg, testUser{name: sys})
		err := cl.Create(ctx, newRequest(ns, "system-"+newUID()[:6], identityOf(t, cs), "p", "u"))
		requireDenied(t, err, "system identity")
	}

	// notAfter: within 24 hours of creation, after it.
	late := newRequest(ns, "late", aliceID, "p", "u")
	late.Spec.NotAfter = metav1.NewTime(time.Now().Add(25 * time.Hour))
	requireDenied(t, aliceCl.Create(ctx, late), "at most 24h")
	past := newRequest(ns, "past", aliceID, "p", "u")
	past.Spec.NotAfter = metav1.NewTime(time.Now().Add(-time.Minute))
	requireDenied(t, aliceCl.Create(ctx, past), "at most 24h")

	// The spec is immutable.
	got := &infrav1alpha1.FencingRecoveryRequest{}
	require.NoError(t, aliceCl.Get(ctx, client.ObjectKeyFromObject(ok), got))
	got.Spec.Reason = "changed"
	requireDenied(t, aliceCl.Update(ctx, got), "spec is immutable")

	// Approvals: in the approver's own name; system:masters may not approve.
	bobCl, bobCS := as(t, cfg, testUser{name: "bob", groups: []string{"team-b"}})
	bobID := identityOf(t, bobCS)
	appr := newApproval(ns, "bob-approves", bobID, got, strings.Repeat("ab", 32), infrav1alpha1.DecisionApprove)
	require.NoError(t, bobCl.Create(ctx, appr))
	forgedAppr := newApproval(ns, "bob-as-alice", aliceID, got, strings.Repeat("ab", 32), infrav1alpha1.DecisionApprove)
	requireDenied(t, bobCl.Create(ctx, forgedAppr), "must be the creating user")
	rootCl, rootCS := as(t, cfg, testUser{name: "root", groups: []string{SystemMastersGroup}})
	rootID := identityOf(t, rootCS)
	requireDenied(t, rootCl.Create(ctx, newApproval(ns, "root-approves", rootID, got, strings.Repeat("ab", 32),
		infrav1alpha1.DecisionApprove)), "system:masters may not approve")
	require.NoError(t, rootCl.Create(ctx, newRequest(ns, "root-files", rootID, "p", "u")), "system:masters may file")
	stored := &infrav1alpha1.FencingRecoveryApproval{}
	require.NoError(t, bobCl.Get(ctx, client.ObjectKeyFromObject(appr), stored))
	stored.Spec.Decision = infrav1alpha1.DecisionReject
	requireDenied(t, bobCl.Update(ctx, stored), "spec is immutable")
}

// The request CRD's own rules: parameters match the action, host actions
// name hosts, and only generation-advancing actions cover other Providers
// or exclude hosts.
func TestRecoveryRequestSchema_Envtest(t *testing.T) {
	cfg := recoveryEnv(t)
	admin, ns := testClient(t)
	ctx := context.Background()
	grantRecovery(t, admin, ns, "carol")
	cl, cs := as(t, cfg, testUser{name: "carol"})
	id := identityOf(t, cs)
	cases := []struct {
		name string
		edit func(*infrav1alpha1.FencingRecoveryRequestSpec)
		msg  string
	}{
		{"reset without parameters", func(s *infrav1alpha1.FencingRecoveryRequestSpec) {
			s.Action = infrav1alpha1.ActionClockFloorReset
		}, "clockFloorReset is required"},
		{"jump parameters on a restore", func(s *infrav1alpha1.FencingRecoveryRequestSpec) {
			s.Parameters = &infrav1alpha1.RecoveryParameters{JumpApproval: &infrav1alpha1.JumpApprovalParameters{Host: "h", TargetCounter: 9}}
		}, "jumpApproval is required"},
		{"fence without hosts", func(s *infrav1alpha1.FencingRecoveryRequestSpec) {
			s.Action = infrav1alpha1.ActionFence
		}, "need hosts"},
		{"quarantine covering another Provider", func(s *infrav1alpha1.FencingRecoveryRequestSpec) {
			s.Action, s.Hosts = infrav1alpha1.ActionQuarantine, []string{"h"}
			s.AdditionalProviders = []infrav1alpha1.RecoveryAdditionalProvider{{Namespace: "x", Name: "y", UID: "z"}}
		}, "additionalProviders is only"},
		{"pin_change is not an action", func(s *infrav1alpha1.FencingRecoveryRequestSpec) {
			s.Action = "pin_change"
		}, "Unsupported value"},
	}
	for _, c := range cases {
		r := newRequest(ns, "schema-"+newUID()[:6], id, "p", "u")
		c.edit(&r.Spec)
		err := cl.Create(ctx, r)
		require.Error(t, err, c.name)
		assert.Contains(t, err.Error(), c.msg, c.name)
	}
	r := newRequest(ns, "fence-ok", id, "p", "u")
	r.Spec.Action, r.Spec.Hosts = infrav1alpha1.ActionFence, []string{"host-a"}
	require.NoError(t, cl.Create(ctx, r))
}

// CheckRecoverySealPolicy accepts the installed policy and refuses a
// missing, weakened or narrowed one.
func TestCheckRecoverySealPolicy(t *testing.T) {
	cfg := recoveryEnv(t)
	cl, err := client.New(cfg, client.Options{Scheme: recoveryScheme(t)})
	require.NoError(t, err)
	ctx := context.Background()
	_, err = CheckRecoverySealPolicy(ctx, cl)
	require.NoError(t, err)

	policy, binding := RecoverySealPolicy()
	weaker := policy.DeepCopy()
	weaker.Spec.Validations = weaker.Spec.Validations[1:]
	warn := binding.DeepCopy()
	warn.Spec.ValidationActions = []admissionregistrationv1.ValidationAction{admissionregistrationv1.Warn}
	narrowed := binding.DeepCopy()
	narrowed.Spec.MatchResources = &admissionregistrationv1.MatchResources{
		NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"x": "y"}}}
	for name, objs := range map[string][]client.Object{
		"weaker validations": {weaker, binding},
		"a Warn binding":     {policy, warn},
		"a narrowed binding": {policy, narrowed},
	} {
		r := fakeReader(t, objs...)
		_, err := CheckRecoverySealPolicy(ctx, r)
		assert.Error(t, err, name)
	}
	_, err = CheckRecoverySealPolicy(ctx, fakeReader(t))
	assert.Error(t, err, "missing")
}

// The example in examples/fencing-recovery-request.yaml decodes strictly and
// passes the CRD schema and the seal policy when filed by the identity it
// names (with notAfter moved to within 24 hours, as its comment says), on a
// server-side dry run.
func TestRecoveryExample(t *testing.T) {
	cfg := recoveryEnv(t)
	admin, _ := testClient(t)
	ctx := context.Background()
	raw, err := os.ReadFile(filepath.Join("..", "..", "examples", "fencing-recovery-request.yaml"))
	require.NoError(t, err)
	n := 0
	for _, doc := range strings.Split(string(raw), "\n---\n") {
		var head struct {
			Kind string `json:"kind"`
		}
		require.NoError(t, yaml.Unmarshal([]byte(doc), &head))
		var obj client.Object
		var id infrav1alpha1.RecoveryIdentity
		switch head.Kind {
		case "FencingRecoveryRequest":
			r := &infrav1alpha1.FencingRecoveryRequest{}
			require.NoError(t, yaml.UnmarshalStrict([]byte(doc), r))
			r.Spec.NotAfter = metav1.NewTime(time.Now().Add(time.Hour))
			obj, id = r, r.Spec.Requester
		case "FencingRecoveryApproval":
			a := &infrav1alpha1.FencingRecoveryApproval{}
			require.NoError(t, yaml.UnmarshalStrict([]byte(doc), a))
			obj, id = a, a.Spec.Approver
		default:
			continue
		}
		n++
		ns := obj.GetNamespace()
		if _, err := admin.CoreV1().Namespaces().Get(ctx, ns, metav1.GetOptions{}); err != nil {
			_, err = admin.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}},
				metav1.CreateOptions{})
			require.NoError(t, err)
		}
		_, _ = admin.RbacV1().Roles(ns).Create(ctx, &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: "example"},
			Rules: []rbacv1.PolicyRule{{APIGroups: []string{infrav1alpha1.GroupVersion.Group},
				Resources: []string{RecoveryRequestResource, RecoveryApprovalResource}, Verbs: []string{"create"}}}},
			metav1.CreateOptions{})
		_, _ = admin.RbacV1().RoleBindings(ns).Create(ctx, roleBindingFor("example-"+strings.ReplaceAll(id.Username, "@", "-"),
			"example", id.Username), metav1.CreateOptions{})
		groups := slices.DeleteFunc(slices.Clone(id.Groups), func(g string) bool { return g == "system:authenticated" })
		cl, _ := as(t, cfg, testUser{name: id.Username, uid: id.UID, groups: groups})
		require.NoError(t, cl.Create(ctx, obj, client.DryRunAll, client.FieldValidation(metav1.FieldValidationStrict)), head.Kind)
	}
	assert.Equal(t, 2, n, "a request and an approval")
}

// newApproval returns an approval of req by id.
func newApproval(ns, name string, id infrav1alpha1.RecoveryIdentity, req *infrav1alpha1.FencingRecoveryRequest,
	digest string, d infrav1alpha1.FencingRecoveryDecision) *infrav1alpha1.FencingRecoveryApproval {
	return &infrav1alpha1.FencingRecoveryApproval{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
		Spec: infrav1alpha1.FencingRecoveryApprovalSpec{
			Approver: id, RequestRef: infrav1alpha1.RecoveryRequestRef{Name: req.Name, UID: string(req.UID)},
			SpecDigest: digest, Decision: d,
		},
	}
}
