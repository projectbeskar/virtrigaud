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
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/yaml"
)

// Issuer certificate ConfigMaps: created only by a member of the ceremony
// group (not by the manager, not by anyone else), never changed, never
// deleted while the namespace is live; a ceremony member may not create
// another authority object.
func TestAuthorityPolicy_IssuerConfigMaps(t *testing.T) {
	admin, ns := testClient(t)
	ctx := context.Background()
	tenant, manager, _ := installPolicy(t, admin, ns)
	_, err := admin.RbacV1().RoleBindings(ns).Create(ctx, &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "ceremony"},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: "all"},
		Subjects:   []rbacv1.Subject{{Kind: rbacv1.GroupKind, APIGroup: rbacv1.GroupName, Name: DefaultCeremonyGroup}},
	}, metav1.CreateOptions{})
	require.NoError(t, err)
	c := rest.CopyConfig(testEnv(t))
	c.Impersonate = rest.ImpersonationConfig{UserName: "carol", Groups: []string{DefaultCeremonyGroup, "system:authenticated"}}
	ceremony, err := kubernetes.NewForConfig(c)
	require.NoError(t, err)
	issuer := func() *corev1.ConfigMap { return IssuerConfigMap(ns, 7, []byte("cert"), "req-uid", hexDigest("spec")) }

	_, err = tenant.CoreV1().ConfigMaps(ns).Create(ctx, issuer(), metav1.CreateOptions{})
	requireDenied(t, err, "only a member of the ceremony group")
	_, err = manager.CoreV1().ConfigMaps(ns).Create(ctx, issuer(), metav1.CreateOptions{})
	requireDenied(t, err, "only a member of the ceremony group")
	_, err = admin.CoreV1().ConfigMaps(ns).Create(ctx, issuer(), metav1.CreateOptions{})
	requireDenied(t, err, "only a member of the ceremony group")
	_, err = ceremony.CoreV1().ConfigMaps(ns).Create(ctx, &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: FloorName(newUID())}}, metav1.CreateOptions{})
	requireDenied(t, err, "only the VirtRigaud manager may create")

	unbound := issuer()
	unbound.Annotations = map[string]string{IssuerRequestUIDAnnotation: "req-uid", IssuerSpecDigestAnnotation: "not-a-digest"}
	_, err = ceremony.CoreV1().ConfigMaps(ns).Create(ctx, unbound, metav1.CreateOptions{})
	requireDenied(t, err, "must name the request uid and spec digest")
	unbound.Annotations = nil
	_, err = ceremony.CoreV1().ConfigMaps(ns).Create(ctx, unbound, metav1.CreateOptions{})
	requireDenied(t, err, "must name the request uid and spec digest")
	unlabelled := issuer()
	delete(unlabelled.Labels, IssuerConfigMapLabel)
	_, err = ceremony.CoreV1().ConfigMaps(ns).Create(ctx, unlabelled, metav1.CreateOptions{})
	requireDenied(t, err, "carry the issuer label")
	sc := rest.CopyConfig(testEnv(t))
	sc.Impersonate = rest.ImpersonationConfig{UserName: "system:serviceaccount:" + ns + ":other",
		Groups: []string{DefaultCeremonyGroup, "system:authenticated"}}
	saCeremony, err := kubernetes.NewForConfig(sc)
	require.NoError(t, err)
	_, err = saCeremony.CoreV1().ConfigMaps(ns).Create(ctx, issuer(), metav1.CreateOptions{})
	requireDenied(t, err, "only a member of the ceremony group")

	_, err = ceremony.CoreV1().ConfigMaps(ns).Create(ctx, issuer(), metav1.CreateOptions{})
	require.NoError(t, err)
	name := IssuerConfigMapName(7)
	requireDenied(t, cmPatch(t, ceremony, ns, name, `[{"op":"replace","path":"/data/issuer.crt","value":"other"}]`),
		"only the VirtRigaud manager may change")
	requireDenied(t, cmPatch(t, manager, ns, name, `[{"op":"replace","path":"/data/issuer.crt","value":"other"}]`),
		"never changed")
	requireDenied(t, ceremony.CoreV1().ConfigMaps(ns).Delete(ctx, name, metav1.DeleteOptions{}), "never deleted")
	requireDenied(t, admin.CoreV1().ConfigMaps(ns).Delete(ctx, name, metav1.DeleteOptions{}), "never deleted")
}

// The chart renders the policy for a configured ceremony group exactly as
// AuthorityPolicy builds it, with the opt-in ceremony roles bound to
// nobody, and refuses a group it cannot quote.
func TestChart_CeremonyGroup(t *testing.T) {
	on := []string{"--set", "experimental.fencing.enabled=true", "--set", "experimental.fencing.developmentBuild=true",
		"--set", "experimental.fencing.ceremonyGroup=oidc:ceremony"}
	raw, err := renderChart(t, on...)
	require.NoError(t, err, raw)
	docs := chartDocs(t, raw)
	var got *admissionregistrationv1.ValidatingAdmissionPolicy
	for _, d := range docs["ValidatingAdmissionPolicy"] {
		p := &admissionregistrationv1.ValidatingAdmissionPolicy{}
		require.NoError(t, yaml.UnmarshalStrict([]byte(d), p))
		if p.Name == AuthorityPolicyName {
			got = p
		}
	}
	require.NotNil(t, got)
	want, _ := AuthorityPolicy(chartNamespace, "system:serviceaccount:"+chartNamespace+":rel-virtrigaud", LeaderElectionID,
		"oidc:ceremony")
	assert.Equal(t, want.Spec, got.Spec)
	roles := 0
	for _, kind := range []string{"Role", "ClusterRole"} {
		for _, d := range docs[kind] {
			var r rbacv1.ClusterRole
			require.NoError(t, yaml.Unmarshal([]byte(d), &r))
			if r.Name == "virtrigaud-ceremony" {
				roles++
			}
		}
	}
	assert.Equal(t, 2, roles, "the ceremony ClusterRole and Role")
	for _, kind := range []string{"RoleBinding", "ClusterRoleBinding"} {
		for _, d := range docs[kind] {
			assert.NotContains(t, d, "name: virtrigaud-ceremony\n", "bound to nobody")
		}
	}
	_, err = renderChart(t, append(on, "--set", "experimental.fencing.ceremonyGroup=a'b")...)
	require.Error(t, err)
}

// A ceremony group that cannot be quoted into the policy is refused.
func TestValidCeremonyGroup(t *testing.T) {
	assert.True(t, ValidCeremonyGroup(DefaultCeremonyGroup))
	assert.True(t, ValidCeremonyGroup("oidc:Ceremony Team"))
	for _, g := range []string{"", "a'b", `a"b`, `a\b`, "a\nb", "system:masters", strings.Repeat("g", 257)} {
		assert.False(t, ValidCeremonyGroup(g), "%q", g)
	}
	require.NoError(t, CheckCeremonyGroup(false, DefaultCeremonyGroup))
	require.Error(t, CheckCeremonyGroup(false, "other"))
	require.NoError(t, CheckCeremonyGroup(true, "other"))
	require.Error(t, CheckCeremonyGroup(true, "a'b"))
}

// The ceremony group and the issuer ConfigMap's request uid annotation are
// counted the same way by the manager and by the chart and admission
// policy: the group in characters (code points), the uid as printable ASCII,
// where characters and bytes are the same number.
func TestLengthChecksAgree(t *testing.T) {
	assert.True(t, ValidCeremonyGroup(strings.Repeat("é", maxCeremonyGroupLen)), "256 characters of 512 bytes")
	assert.False(t, ValidCeremonyGroup(strings.Repeat("é", maxCeremonyGroupLen+1)))
	assert.False(t, ValidCeremonyGroup("bad\xffutf8"))
	on := []string{"--set", "experimental.fencing.enabled=true", "--set", "experimental.fencing.developmentBuild=true"}
	raw, err := renderChart(t, append(on, "--set", "experimental.fencing.ceremonyGroup="+strings.Repeat("é", maxCeremonyGroupLen))...)
	require.NoError(t, err, raw)
	_, err = renderChart(t, append(on, "--set", "experimental.fencing.ceremonyGroup="+strings.Repeat("é", maxCeremonyGroupLen+1))...)
	require.Error(t, err)

	assert.True(t, validRequestUIDAnnotation(strings.Repeat("u", maxRequestUIDLen)))
	for _, uid := range []string{"", strings.Repeat("u", maxRequestUIDLen+1), "with space", "é", "tab\t"} {
		assert.False(t, validRequestUIDAnnotation(uid), "%q", uid)
	}
	re := regexp.MustCompile(requestUIDAnnotationPattern)
	for _, uid := range []string{"req-uid", strings.Repeat("u", 128), strings.Repeat("u", 129), "é", "a b", ""} {
		assert.Equal(t, re.MatchString(uid), validRequestUIDAnnotation(uid), "%q", uid)
	}
	assert.Contains(t, raw, requestUIDAnnotationPattern, "the chart's policy uses the same pattern")
}
