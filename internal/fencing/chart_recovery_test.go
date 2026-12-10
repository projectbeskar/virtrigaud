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
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"sigs.k8s.io/yaml"
)

// recoveryManagerRole is the chart's manager ClusterRole for recovery
// requests (release name "rel").
const recoveryManagerRole = "rel-virtrigaud-fencing-recovery"

// The chart's fencing values render the recovery CRDs (v1alpha1 only, from
// files/dev-crds), the seal policy exactly as RecoverySealPolicy builds it,
// the manager's recovery grants (no wildcard, by name where Kubernetes
// allows it, RBAC listing only with recoveryImpersonationCheck) and the two
// opt-in roles bound to nobody; default values render none of it, and the
// release CRD directories hold no v1alpha1 kind.
func TestChart_FencingRecovery(t *testing.T) {
	on := []string{"--set", "experimental.fencing.enabled=true", "--set", "experimental.fencing.developmentBuild=true"}
	raw, err := renderChart(t, on...)
	require.NoError(t, err, raw)
	docs := chartDocs(t, raw)

	var crdNames []string
	for _, d := range docs["CustomResourceDefinition"] {
		var crd apiextensionsv1.CustomResourceDefinition
		require.NoError(t, yaml.Unmarshal([]byte(d), &crd))
		crdNames = append(crdNames, crd.Name)
		require.Len(t, crd.Spec.Versions, 1)
		assert.Equal(t, "v1alpha1", crd.Spec.Versions[0].Name)
		assert.Equal(t, apiextensionsv1.NamespaceScoped, crd.Spec.Scope)
		assert.Equal(t, "keep", crd.Annotations["helm.sh/resource-policy"], "kept on uninstall: the audit trail")
		// The rendered CRD is the generated one.
		raw, err := os.ReadFile(filepath.Join(devCRDDir, "infra.virtrigaud.io_"+crd.Spec.Names.Plural+".yaml"))
		require.NoError(t, err)
		var gen apiextensionsv1.CustomResourceDefinition
		require.NoError(t, yaml.Unmarshal(raw, &gen))
		assert.Equal(t, gen.Spec, crd.Spec, crd.Name)
	}
	assert.ElementsMatch(t, []string{RecoveryRequestCRDName, RecoveryApprovalCRDName}, crdNames)

	want, wantBinding := RecoverySealPolicy()
	var got admissionregistrationv1.ValidatingAdmissionPolicy
	var gotBinding admissionregistrationv1.ValidatingAdmissionPolicyBinding
	for _, d := range docs["ValidatingAdmissionPolicy"] {
		var p admissionregistrationv1.ValidatingAdmissionPolicy
		require.NoError(t, yaml.UnmarshalStrict([]byte(d), &p))
		if p.Name == RecoverySealPolicyName {
			got = p
		}
	}
	for _, d := range docs["ValidatingAdmissionPolicyBinding"] {
		var b admissionregistrationv1.ValidatingAdmissionPolicyBinding
		require.NoError(t, yaml.UnmarshalStrict([]byte(d), &b))
		if b.Name == RecoverySealPolicyName {
			gotBinding = b
		}
	}
	assert.Equal(t, want.Spec, got.Spec, "the chart's seal policy is RecoverySealPolicy's")
	assert.Equal(t, wantBinding.Spec, gotBinding.Spec)

	roles := map[string]rbacv1.ClusterRole{}
	for _, d := range docs["ClusterRole"] {
		var r rbacv1.ClusterRole
		require.NoError(t, yaml.Unmarshal([]byte(d), &r))
		roles[r.Name] = r
	}
	mgr, ok := roles[recoveryManagerRole]
	require.True(t, ok)
	for _, r := range mgr.Rules {
		for _, s := range slices.Concat(r.Verbs, r.Resources, r.APIGroups) {
			assert.NotEqual(t, "*", s, "no wildcard")
		}
		assert.NotContains(t, r.Resources, "secrets")
		if slices.Contains(r.Resources, "validatingadmissionpolicies") {
			assert.Equal(t, []string{RecoverySealPolicyName}, r.ResourceNames)
		}
		if slices.Contains(r.Resources, "apiservices") {
			assert.Equal(t, []string{RecoveryAPIServiceName}, r.ResourceNames)
			assert.Equal(t, []string{"get"}, r.Verbs)
		}
		if slices.Contains(r.Resources, "customresourcedefinitions") {
			assert.ElementsMatch(t, []string{RecoveryRequestCRDName, RecoveryApprovalCRDName}, r.ResourceNames)
			assert.Equal(t, []string{"get"}, r.Verbs)
		}
		if slices.Contains(r.Resources, RecoveryRequestResource) {
			assert.ElementsMatch(t, []string{"get", "list", "watch"}, r.Verbs, "the manager never writes a request's spec")
		}
		assert.NotContains(t, r.Resources, "clusterroles", "no RBAC listing by default")
	}
	for _, name := range []string{RecoveryRequesterRole, RecoveryApproverRole} {
		r, ok := roles[name]
		require.True(t, ok, name)
		for _, rule := range r.Rules {
			assert.NotContains(t, rule.Verbs, "*")
			assert.NotContains(t, rule.Verbs, "update", "requests and approvals are never changed")
			assert.NotContains(t, rule.Resources, "fencingrecoveryrequests/status")
		}
		for _, kind := range []string{"ClusterRoleBinding", "RoleBinding"} {
			for _, d := range docs[kind] {
				assert.NotContains(t, d, "name: "+name+"\n", "the opt-in roles are bound to nobody")
			}
		}
	}

	// The impersonation check's RBAC listing, only when asked for.
	raw, err = renderChart(t, append(slices.Clone(on), "--set", "experimental.fencing.recoveryImpersonationCheck=true")...)
	require.NoError(t, err, raw)
	listed := false
	for _, d := range chartDocs(t, raw)["ClusterRole"] {
		var r rbacv1.ClusterRole
		require.NoError(t, yaml.Unmarshal([]byte(d), &r))
		if r.Name != recoveryManagerRole {
			continue
		}
		for _, rule := range r.Rules {
			if slices.Contains(rule.Resources, "clusterroles") {
				listed = true
				assert.Equal(t, []string{"list"}, rule.Verbs)
			}
		}
	}
	assert.True(t, listed)

	// Default values: nothing.
	raw, err = renderChart(t)
	require.NoError(t, err, raw)
	assert.NotContains(t, raw, "fencingrecovery")
	assert.NotContains(t, raw, RecoverySealPolicyName)
	assert.NotContains(t, raw, "app.kubernetes.io/component: fencing-recovery")
	assert.Empty(t, chartDocs(t, raw)["CustomResourceDefinition"])

	// The release CRD directories hold no v1alpha1 kind.
	for _, dir := range []string{filepath.Join("..", "..", "config", "crd", "bases"), filepath.Join("..", "..", "charts", "virtrigaud", "crds")} {
		entries, err := os.ReadDir(dir)
		require.NoError(t, err)
		for _, e := range entries {
			assert.NotContains(t, e.Name(), "fencingrecovery", dir)
		}
	}
}
