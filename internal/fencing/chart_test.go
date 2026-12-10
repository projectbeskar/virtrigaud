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
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"sigs.k8s.io/yaml"
)

const chartNamespace = "virtrigaud-system"

// renderChart runs helm template on the chart; it skips without helm.
func renderChart(t *testing.T, args ...string) (string, error) {
	t.Helper()
	helm, err := exec.LookPath("helm")
	if err != nil {
		t.Skip("helm not installed")
	}
	all := append([]string{"template", "rel", filepath.Join("..", "..", "charts", "virtrigaud"), "--namespace", chartNamespace}, args...)
	out, err := exec.Command(helm, all...).CombinedOutput() // #nosec G204 -- test-controlled arguments
	return string(out), err
}

// chartDocs splits a rendered stream into documents with their kind.
func chartDocs(t *testing.T, raw string) map[string][]string {
	t.Helper()
	out := map[string][]string{}
	for _, doc := range strings.Split(raw, "\n---\n") {
		var head struct {
			Kind string `json:"kind"`
		}
		if err := yaml.Unmarshal([]byte(doc), &head); err != nil || head.Kind == "" {
			continue
		}
		out[head.Kind] = append(out[head.Kind], doc)
	}
	return out
}

// managerRules returns every RBAC rule of a Role or ClusterRole in the
// render that its RoleBinding or ClusterRoleBinding grants to the manager's
// ServiceAccount (the chart's manager roles are bound to it by name).
func managerRules(t *testing.T, docs map[string][]string) []rbacv1.PolicyRule {
	t.Helper()
	var rules []rbacv1.PolicyRule
	for _, kind := range []string{"Role", "ClusterRole"} {
		for _, d := range docs[kind] {
			var r rbacv1.ClusterRole
			require.NoError(t, yaml.Unmarshal([]byte(d), &r))
			if strings.Contains(r.Name, "manager") || strings.Contains(r.Name, "fencing-authority") ||
				r.Name == "rel-virtrigaud" {
				rules = append(rules, r.Rules...)
			}
		}
	}
	return rules
}

// The chart's fencing values render the admission policy exactly as
// AuthorityPolicy builds it for the chart's manager ServiceAccount, the
// manager's Lease and ConfigMap grants without delete (and without the
// cluster-wide Lease rule), and the policy read grant; default values render
// none of it and keep the release Lease rule.
func TestChart_FencingAuthority(t *testing.T) {
	on := []string{"--set", "experimental.fencing.enabled=true", "--set", "experimental.fencing.developmentBuild=true"}
	raw, err := renderChart(t, on...)
	require.NoError(t, err, raw)
	docs := chartDocs(t, raw)

	require.Len(t, docs["ValidatingAdmissionPolicy"], 3, "the reserved-keys policy, the fencing policy and the recovery seal")
	var got *admissionregistrationv1.ValidatingAdmissionPolicy
	for _, d := range docs["ValidatingAdmissionPolicy"] {
		p := &admissionregistrationv1.ValidatingAdmissionPolicy{}
		require.NoError(t, yaml.UnmarshalStrict([]byte(d), p))
		if p.Name == AuthorityPolicyName {
			got = p
		}
	}
	require.NotNil(t, got)
	var gotBinding *admissionregistrationv1.ValidatingAdmissionPolicyBinding
	for _, d := range docs["ValidatingAdmissionPolicyBinding"] {
		b := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{}
		require.NoError(t, yaml.UnmarshalStrict([]byte(d), b))
		if b.Name == AuthorityPolicyName {
			gotBinding = b
		}
	}
	require.NotNil(t, gotBinding)
	want, wantBinding := AuthorityPolicy(chartNamespace, "system:serviceaccount:"+chartNamespace+":rel-virtrigaud",
		LeaderElectionID, DefaultCeremonyGroup)
	assert.Equal(t, want.Spec, got.Spec, "the chart's policy is AuthorityPolicy's")
	assert.Equal(t, wantBinding.Spec, gotBinding.Spec)

	rules := managerRules(t, docs)
	var leaseVerbs, cmVerbs []string
	for _, r := range rules {
		if slices.Contains(r.Resources, "leases") {
			leaseVerbs = append(leaseVerbs, r.Verbs...)
			if !slices.Equal(r.Verbs, []string{"create"}) {
				assert.Equal(t, []string{LeaderElectionID}, r.ResourceNames, "Lease rules other than create are by name")
			}
		}
		if slices.Contains(r.Resources, "configmaps") {
			cmVerbs = append(cmVerbs, r.Verbs...)
		}
		if slices.Contains(r.Resources, "validatingadmissionpolicies") {
			assert.Equal(t, []string{"get"}, r.Verbs)
			assert.Equal(t, []string{AuthorityPolicyName}, r.ResourceNames)
		}
	}
	assert.ElementsMatch(t, []string{"create", "get", "update", "patch"}, leaseVerbs)
	assert.ElementsMatch(t, []string{"get", "list", "create", "patch"}, cmVerbs)

	// Default values: nothing of the above; the release Lease rule stays.
	raw, err = renderChart(t)
	require.NoError(t, err, raw)
	docs = chartDocs(t, raw)
	for _, d := range docs["ValidatingAdmissionPolicy"] {
		assert.NotContains(t, d, AuthorityPolicyName)
	}
	assert.NotContains(t, raw, "app.kubernetes.io/component: fencing-authority")
	leaseVerbs = nil
	for _, r := range managerRules(t, docs) {
		if slices.Contains(r.Resources, "leases") {
			leaseVerbs = append(leaseVerbs, r.Verbs...)
			assert.Empty(t, r.ResourceNames)
		}
		if slices.Contains(r.Resources, "configmaps") || slices.Contains(r.Resources, "leases") {
			assert.NotContains(t, r.Verbs, "delete")
		}
	}
	assert.ElementsMatch(t, []string{"create", "get", "list", "update"}, leaseVerbs, "release leader election unchanged")

	// Refusals.
	out, err := renderChart(t, "--set", "experimental.fencing.enabled=true")
	require.Error(t, err)
	assert.Contains(t, out, "developmentBuild=true")
	out, err = renderChart(t, append(on, "--kube-version", "1.29.0")...)
	require.Error(t, err)
	assert.Contains(t, out, "Kubernetes 1.30 or later")
}

// TestChart_ProviderFencingLeaseGrant: with
// experimental.agentProviderInventoryWatch.fencingLease each listed Provider's
// ServiceAccount gets a Role in the manager namespace with get and watch on
// exactly the election Lease (by name, no wildcard, no write), bound by a
// RoleBinding in the manager namespace to the ServiceAccount in the
// Provider's namespace; without it, no such grant renders.
func TestChart_ProviderFencingLeaseGrant(t *testing.T) {
	base := []string{"--set", "experimental.agentProviderInventoryWatch.enabled=true",
		"--set", "experimental.agentProviderInventoryWatch.developmentBuild=true",
		"--set", "experimental.agentProviderInventoryWatch.providers[0].namespace=infra",
		"--set", "experimental.agentProviderInventoryWatch.providers[0].name=ch"}
	out, err := renderChart(t, append(base, "--set", "experimental.agentProviderInventoryWatch.fencingLease=true")...)
	require.NoError(t, err, out)
	docs := chartDocs(t, out)
	const name = "virtrigaud-provider-infra-ch-fencing-lease"
	var role *rbacv1.Role
	for _, d := range docs["Role"] {
		var r rbacv1.Role
		require.NoError(t, yaml.Unmarshal([]byte(d), &r))
		if r.Name == name {
			role = &r
		}
	}
	require.NotNil(t, role, "the Provider's lease Role renders")
	assert.Equal(t, chartNamespace, role.Namespace)
	require.Len(t, role.Rules, 1)
	rule := role.Rules[0]
	assert.Equal(t, []string{"coordination.k8s.io"}, rule.APIGroups)
	assert.Equal(t, []string{"leases"}, rule.Resources)
	assert.ElementsMatch(t, []string{"get", "watch"}, rule.Verbs)
	assert.Equal(t, []string{LeaderElectionID}, rule.ResourceNames)
	var binding *rbacv1.RoleBinding
	for _, d := range docs["RoleBinding"] {
		var b rbacv1.RoleBinding
		require.NoError(t, yaml.Unmarshal([]byte(d), &b))
		if b.Name == name {
			binding = &b
		}
	}
	require.NotNil(t, binding)
	assert.Equal(t, chartNamespace, binding.Namespace)
	assert.Equal(t, name, binding.RoleRef.Name)
	require.Len(t, binding.Subjects, 1)
	assert.Equal(t, rbacv1.Subject{Kind: "ServiceAccount", Name: "virtrigaud-provider-infra-ch", Namespace: "infra"}, binding.Subjects[0])

	out, err = renderChart(t, base...)
	require.NoError(t, err, out)
	assert.NotContains(t, out, "fencing-lease", "no lease grant without fencingLease")
}

// authorityLogChartValues enable the fencing authority, the custody signer
// and the external authority log.
var authorityLogChartValues = []string{
	"--set", "experimental.fencing.enabled=true", "--set", "experimental.fencing.developmentBuild=true",
	"--set", "rbac.secrets.scope=namespaced", "--set", "rbac.secrets.providerNamespaces={virt-a}",
	"--set", "experimental.authorityCustody.enabled=true",
	"--set", "experimental.authorityCustody.developmentBuild=true",
	"--set", "experimental.authorityCustody.image.repository=registry.invalid/vrtg-authority-signer",
	"--set", "experimental.authorityCustody.image.tag=dev",
	"--set", "experimental.authorityCustody.keySecret=authority-custody",
	"--set", "experimental.authorityCustody.intentKeySecret=operation-intent-key",
	"--set", "experimental.fencing.authorityLog.enabled=true",
	"--set", "experimental.fencing.authorityLog.bucket=authority-log",
}

// managerArgsAndMounts returns the manager container's arguments, volume
// mounts and the pod's volumes, as rendered text.
func managerArgsAndMounts(t *testing.T, raw string) (args []string, mounts, volumes string) {
	t.Helper()
	for _, d := range chartDocs(t, raw)["Deployment"] {
		var dep appsv1.Deployment
		require.NoError(t, yaml.Unmarshal([]byte(d), &dep))
		if dep.Labels["app.kubernetes.io/component"] != "manager" {
			continue
		}
		for _, c := range dep.Spec.Template.Spec.Containers {
			if c.Name != "manager" {
				continue
			}
			m, err := yaml.Marshal(c.VolumeMounts)
			require.NoError(t, err)
			v, err := yaml.Marshal(dep.Spec.Template.Spec.Volumes)
			require.NoError(t, err)
			return c.Args, string(m), string(v)
		}
	}
	t.Fatal("no manager container rendered")
	return nil, "", ""
}

// The chart's authority log values start the manager with the fencing
// authority and the log flags, mount a static credentials Secret into the
// manager container only, and refuse what the manager would refuse; the
// default renders none of it.
func TestChart_AuthorityLog(t *testing.T) {
	raw, err := renderChart(t, append(slices.Clone(authorityLogChartValues),
		"--set", "experimental.fencing.authorityLog.endpoint=https://store.invalid:9000",
		"--set", "experimental.fencing.authorityLog.pathStyle=true",
		"--set", "experimental.fencing.authorityLog.retention=17568h",
		"--set", "experimental.fencing.authorityLog.credentialsSecret=authority-log-creds")...)
	require.NoError(t, err, raw)
	args, mounts, volumes := managerArgsAndMounts(t, raw)
	for _, want := range []string{"--dev-fencing-authority", "--" + DevAuthorityLogBucketFlagName + "=authority-log",
		"--" + DevAuthorityLogPrefixFlagName + "=" + DefaultLogPrefix, "--" + DevAuthorityLogEndpointFlagName + "=https://store.invalid:9000",
		"--" + DevAuthorityLogPathStyleFlagName, "--" + DevAuthorityLogRetentionFlagName + "=17568h",
		"--" + DevAuthorityLogCredentialsDirFlagName + "=/etc/virtrigaud/authority-log-credentials", "--leader-elect"} {
		assert.Contains(t, args, want)
	}
	assert.Contains(t, mounts, "/etc/virtrigaud/authority-log-credentials")
	assert.Contains(t, volumes, "secretName: authority-log-creds")
	assert.Contains(t, volumes, "defaultMode: 256", "0400")
	assert.Equal(t, 1, strings.Count(raw, "secretName: authority-log-creds"), "mounted into the manager only")

	// Workload identity: no credentials mount.
	raw, err = renderChart(t, authorityLogChartValues...)
	require.NoError(t, err, raw)
	args, mounts, _ = managerArgsAndMounts(t, raw)
	assert.NotContains(t, strings.Join(args, " "), DevAuthorityLogCredentialsDirFlagName)
	assert.NotContains(t, mounts, "authority-log-credentials")

	// Default: nothing.
	raw, err = renderChart(t)
	require.NoError(t, err, raw)
	assert.NotContains(t, raw, "dev-authority-log")
	assert.NotContains(t, raw, "--dev-fencing-authority")

	// Refusals.
	for set, want := range map[string]string{
		"experimental.fencing.authorityLog.bucket=":                             "not an S3 bucket name",
		"experimental.fencing.authorityLog.bucket=Bad_Bucket":                   "not an S3 bucket name",
		"experimental.fencing.authorityLog.prefix=/x":                           "leading or trailing slash",
		"experimental.fencing.authorityLog.endpoint=https://h/path":             "no path",
		"experimental.fencing.authorityLog.credentialsSecret=authority-custody": "its own Secret",
		"experimental.fencing.authorityLog.region=Bad Region":                   "not a region name",
		"experimental.fencing.authorityLog.retention=2y":                        "whole number of hours",
		"experimental.fencing.authorityLog.retention=100h":                      "below the minimum",
		"experimental.authorityCustody.enabled=false":                           "authorityCustody.enabled=true",
		"experimental.fencing.enabled=false":                                    "fencing.enabled=true",
	} {
		out, err := renderChart(t, append(slices.Clone(authorityLogChartValues), "--set", set)...)
		require.Error(t, err, set)
		assert.Contains(t, out, want, set)
	}
}
