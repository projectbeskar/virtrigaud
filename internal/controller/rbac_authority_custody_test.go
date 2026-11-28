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

package controller

import (
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"sigs.k8s.io/yaml"
)

// authorityCustodyChartValues enable the custody sidecar on top of the host
// ledger proof's values (enrolment, the namespaced Secret grant and the
// inventory watch).
var authorityCustodyChartValues = append(slices.Clone(hostLedgerChartValues),
	"--set", "experimental.authorityCustody.enabled=true",
	"--set", "experimental.authorityCustody.developmentBuild=true",
	"--set", "experimental.authorityCustody.image.repository=registry.invalid/vrtg-authority-signer",
	"--set", "experimental.authorityCustody.image.tag=dev",
	"--set", "experimental.authorityCustody.keySecret=authority-custody",
	"--set", "experimental.authorityCustody.intentKeySecret=operation-intent-key",
)

// managerDeployment returns the rendered manager Deployment.
func managerDeployment(t *testing.T, docs [][]byte) *appsv1.Deployment {
	t.Helper()
	for _, doc := range docs {
		if !strings.Contains(string(doc), "kind: Deployment") || !strings.Contains(string(doc), "app.kubernetes.io/component: manager") {
			continue
		}
		var d appsv1.Deployment
		require.NoError(t, yaml.Unmarshal(doc, &d))
		return &d
	}
	t.Fatal("no manager Deployment rendered")
	return nil
}

// containerNamed returns the container called name.
func containerNamed(t *testing.T, cs []corev1.Container, name string) corev1.Container {
	t.Helper()
	for _, c := range cs {
		if c.Name == name {
			return c
		}
	}
	t.Fatalf("no container %s", name)
	return corev1.Container{}
}

// mounts returns the volume names c mounts.
func mounts(c corev1.Container) []string {
	var out []string
	for _, m := range c.VolumeMounts {
		out = append(out, m.Name)
	}
	return out
}

// TestRBAC_AuthorityCustodyChart: the custody sidecar is off by default; when
// on, the custody key Secret is mounted into the sidecar container only, no
// principal may read it through the API (the host ledger RBAC proof, with the
// custody Secret as the key), the sidecar runs as its own user and admits the
// manager's user only, and the manager is started with the custody flags.
func TestRBAC_AuthorityCustodyChart(t *testing.T) {
	off, err := secretRBACRender(t)
	require.NoError(t, err, off)
	assert.NotContains(t, off, "authority-signer")
	assert.NotContains(t, off, "automountServiceAccountToken")
	assert.NotContains(t, off, "dev-authority-custody")

	out, err := secretRBACRender(t, authorityCustodyChartValues...)
	require.NoError(t, err, out)
	docs := splitYAMLDocs(t, []byte(out))
	set := loadRBACSet(t, docs, "virtrigaud-system")
	manager := rbacSubject{kind: rbacv1.ServiceAccountKind, namespace: "virtrigaud-system", name: "rel-virtrigaud"}
	assertHostLedgerRBAC(t, set, "host-agent-pki", "virtrigaud-system", "authority-custody", manager)

	d := managerDeployment(t, docs)
	spec := d.Spec.Template.Spec
	require.Len(t, spec.Containers, 2)
	mgr := containerNamed(t, spec.Containers, "manager")
	side := containerNamed(t, spec.Containers, "authority-signer")
	assert.NotContains(t, mounts(mgr), "authority-custody-key", "the custody key is not mounted into the manager")
	assert.Contains(t, mounts(mgr), "operation-intent-key")
	assert.Contains(t, mounts(mgr), "authority-socket")
	assert.ElementsMatch(t, []string{"authority-socket", "authority-custody-key"}, mounts(side),
		"the sidecar gets no ServiceAccount token")
	require.NotNil(t, spec.AutomountServiceAccountToken)
	assert.False(t, *spec.AutomountServiceAccountToken)
	assert.Contains(t, mounts(mgr), "kube-api-access", "the token is projected into the manager only")
	assert.Empty(t, side.Ports, "the sidecar has no network listener")
	assert.Equal(t, []string{"/vrtg-authority-signer"}, side.Command)
	assert.Contains(t, side.Args, "--allowed-peer-uid=65532")
	require.NotNil(t, side.SecurityContext)
	require.NotNil(t, side.SecurityContext.RunAsUser)
	require.NotNil(t, mgr.SecurityContext.RunAsUser)
	assert.NotEqual(t, *mgr.SecurityContext.RunAsUser, *side.SecurityContext.RunAsUser)
	assert.True(t, *side.SecurityContext.ReadOnlyRootFilesystem)
	assert.False(t, *side.SecurityContext.AllowPrivilegeEscalation)
	assert.Equal(t, []corev1.Capability{"ALL"}, side.SecurityContext.Capabilities.Drop)
	assert.Contains(t, mgr.Args, "--dev-authority-custody-key-secret=virtrigaud-system/authority-custody")
	assert.Contains(t, mgr.Args, "--dev-authority-custody-socket=/var/run/virtrigaud-authority/custody.sock")
	assert.Contains(t, mgr.Args, "--dev-operation-intent-key-file=/etc/virtrigaud/operation-intent/intent")
	for _, v := range spec.Volumes {
		if v.Name == "authority-custody-key" {
			require.NotNil(t, v.Secret)
			assert.Equal(t, "authority-custody", v.Secret.SecretName)
			require.NotNil(t, v.Secret.DefaultMode)
			assert.Equal(t, int32(0o440), *v.Secret.DefaultMode)
		}
	}
	assert.Equal(t, 1, strings.Count(out, "secretName: authority-custody"), "mounted once, into the sidecar")

	for name, c := range map[string]struct {
		args []string
		want string
	}{
		"not a development build": {append(slices.Clone(authorityCustodyChartValues),
			"--set", "experimental.authorityCustody.developmentBuild=false"), "developmentBuild=true"},
		"no image": {append(slices.Clone(authorityCustodyChartValues),
			"--set", "experimental.authorityCustody.image.repository="), "image.repository is required"},
		"no key Secret": {append(slices.Clone(authorityCustodyChartValues),
			"--set", "experimental.authorityCustody.keySecret="), "keySecret"},
		"one Secret for both": {append(slices.Clone(authorityCustodyChartValues),
			"--set", "experimental.authorityCustody.intentKeySecret=authority-custody"), "must be different Secrets"},
		"the host ledger key Secret": {append(slices.Clone(authorityCustodyChartValues),
			"--set", "experimental.authorityCustody.keySecret=host-ledger-key"), "must not be the host ledger key Secret"},
		"cluster Secret scope": {append(slices.Clone(authorityCustodyChartValues),
			"--set", "experimental.hostEnrolment.enabled=false", "--set", "experimental.hostEnrolment.ledgerKeySecret=",
			"--set", "rbac.secrets.scope=cluster"), "rbac.secrets.scope=namespaced"},
		"release namespace granted": {append(slices.Clone(authorityCustodyChartValues),
			"--set", "experimental.hostEnrolment.ledgerKeySecret=",
			"--set", "rbac.secrets.workloadNamespaces={virtrigaud-system}"), "listed in rbac.secrets.providerNamespaces"},
		"an additional Secret rule": {append(slices.Clone(authorityCustodyChartValues),
			"--set", "experimental.hostEnrolment.enabled=false", "--set", "experimental.hostEnrolment.ledgerKeySecret=",
			"--set", "rbac.additionalRules[0].apiGroups={}", "--set", "rbac.additionalRules[0].resources={secrets}",
			"--set", "rbac.additionalRules[0].verbs={get}"), "grants Secret access"},
		"the manager's user": {append(slices.Clone(authorityCustodyChartValues),
			"--set", "experimental.authorityCustody.runAsUser=65532"), "must differ from the manager's user"},
	} {
		t.Run(name, func(t *testing.T) {
			out, err := secretRBACRender(t, c.args...)
			require.Error(t, err, out)
			assert.Contains(t, out, c.want)
		})
	}
}
