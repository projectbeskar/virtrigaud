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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	authorizationv1 "k8s.io/api/authorization/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/yaml"

	infrav1alpha1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1alpha1"
)

// A reorder of the set lists or the map list (which admission treats as no
// change) leaves the request and approval digests unchanged; a content
// change does not (guard fencing-spec-digest-canonical).
func TestSpecDigest_Canonical(t *testing.T) {
	spec := infrav1alpha1.FencingRecoveryRequestSpec{
		Requester: infrav1alpha1.RecoveryIdentity{Username: "alice", Groups: []string{"b", "a", "system:authenticated"}},
		Action:    infrav1alpha1.ActionAuthorityRestore, ProviderRef: infrav1alpha1.RecoveryProviderRef{Name: "p"}, ProviderUID: "u",
		AdditionalProviders: []infrav1alpha1.RecoveryAdditionalProvider{
			{Namespace: "ns2", Name: "q", UID: "u2"}, {Namespace: "ns1", Name: "r", UID: "u3"}, {Namespace: "ns1", Name: "a", UID: "u4"}},
		ExcludedHosts: []string{"h2", "h1"},
		Reason:        "restore", NotAfter: metav1.NewTime(time.Unix(1_800_000_000, 0)),
	}
	d1, err := SpecDigest(spec)
	require.NoError(t, err)
	re := *spec.DeepCopy()
	re.Requester.Groups = []string{"system:authenticated", "a", "b"}
	re.AdditionalProviders[0], re.AdditionalProviders[2] = re.AdditionalProviders[2], re.AdditionalProviders[0]
	re.ExcludedHosts = []string{"h1", "h2"}
	d2, err := SpecDigest(re)
	require.NoError(t, err)
	assert.Equal(t, d1, d2)
	assert.Equal(t, []string{"b", "a", "system:authenticated"}, spec.Requester.Groups, "the input is not changed")
	re.ExcludedHosts = []string{"h1", "h3"}
	d3, err := SpecDigest(re)
	require.NoError(t, err)
	assert.NotEqual(t, d1, d3)

	host := *spec.DeepCopy()
	host.Action, host.AdditionalProviders, host.ExcludedHosts = infrav1alpha1.ActionFence, nil, nil
	host.Hosts = []string{"y", "x"}
	h1, err := SpecDigest(host)
	require.NoError(t, err)
	host.Hosts = []string{"x", "y"}
	h2, err := SpecDigest(host)
	require.NoError(t, err)
	assert.Equal(t, h1, h2)

	a := infrav1alpha1.FencingRecoveryApprovalSpec{Approver: infrav1alpha1.RecoveryIdentity{Username: "bob", Groups: []string{"z", "y"}},
		RequestRef: infrav1alpha1.RecoveryRequestRef{Name: "r", UID: "u"}, SpecDigest: d1, Decision: infrav1alpha1.DecisionApprove}
	a1, err := ApprovalDigest(a)
	require.NoError(t, err)
	a.Approver.Groups = []string{"y", "z"}
	a2, err := ApprovalDigest(a)
	require.NoError(t, err)
	assert.Equal(t, a1, a2)
}

// sarAnswer answers every review with status.
type sarAnswer struct {
	status authorizationv1.SubjectAccessReviewStatus
}

// Create answers.
func (s sarAnswer) Create(_ context.Context, r *authorizationv1.SubjectAccessReview, _ metav1.CreateOptions) (*authorizationv1.SubjectAccessReview, error) {
	out := r.DeepCopy()
	out.Status = s.status
	return out, nil
}

// A review the authorizer failed to evaluate (not allowed, an evaluation
// error, not explicitly denied) is transient, never a final denial (guard
// fencing-recovery-sar-evaluation-error-transient); an explicit denial is
// final even with an evaluation error.
func TestAuthorised_EvaluationError(t *testing.T) {
	ctx := context.Background()
	id := infrav1alpha1.RecoveryIdentity{Username: "alice"}
	p := coveredProvider{namespace: "ns", name: "p", uid: "u"}
	ok, err := authorised(ctx, sarAnswer{authorizationv1.SubjectAccessReviewStatus{EvaluationError: "webhook timed out"}}, id, "approve", p)
	require.ErrorIs(t, err, ErrAuthorizationUndecided)
	assert.False(t, ok)
	assert.NotContains(t, err.Error(), "webhook", "the authorizer's error is not repeated")
	ok, err = authorised(ctx, sarAnswer{authorizationv1.SubjectAccessReviewStatus{Denied: true, EvaluationError: "x"}}, id, "approve", p)
	require.NoError(t, err)
	assert.False(t, ok)
	ok, err = authorised(ctx, sarAnswer{authorizationv1.SubjectAccessReviewStatus{}}, id, "approve", p)
	require.NoError(t, err)
	assert.False(t, ok)
	ok, err = authorised(ctx, sarAnswer{authorizationv1.SubjectAccessReviewStatus{Allowed: true}}, id, "approve", p)
	require.NoError(t, err)
	assert.True(t, ok)
}

// chartCRD reads one of the chart's recovery CRDs.
func chartCRD(t *testing.T, plural string, uid string) *apiextensionsv1.CustomResourceDefinition {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(devCRDDir, "infra.virtrigaud.io_"+plural+".yaml"))
	require.NoError(t, err)
	crd := &apiextensionsv1.CustomResourceDefinition{}
	require.NoError(t, yaml.Unmarshal(raw, crd))
	crd.UID, crd.Generation = types.UID(uid), 3
	return crd
}

// The CRD content check accepts the chart's CRDs and refuses a conversion
// webhook, a second or another version, a version not served or stored, and
// unknown fields preserved on the spec (guard fencing-recovery-crd-shape);
// the CRDs it checked must be the ones the policy records.
func TestCheckRecoveryCRDs(t *testing.T) {
	ctx := context.Background()
	reader := func(mut func(*apiextensionsv1.CustomResourceDefinition)) client.Reader {
		s := recoveryScheme(t)
		require.NoError(t, apiextensionsv1.AddToScheme(s))
		req := chartCRD(t, RecoveryRequestResource, "u-req")
		if mut != nil {
			mut(req)
		}
		return fake.NewClientBuilder().WithScheme(s).WithObjects(req, chartCRD(t, RecoveryApprovalResource, "u-appr")).Build()
	}
	checked, err := CheckRecoveryCRDs(ctx, reader(nil))
	require.NoError(t, err)
	require.Len(t, checked, 2)
	policy := RecoveryPolicy{Objects: []RecoveryPolicyObject{
		{Role: PolicyRoleApprovalCRD, Name: RecoveryApprovalCRDName, UID: "u-appr", Generation: 3},
		{Role: PolicyRoleRequestCRD, Name: RecoveryRequestCRDName, UID: "u-req", Generation: 3},
	}}
	assert.True(t, sameCRDs(checked, policy))
	policy.Objects[1].Generation = 4
	assert.False(t, sameCRDs(checked, policy), "edited between the check and the record")

	yes := true
	for name, mut := range map[string]func(*apiextensionsv1.CustomResourceDefinition){
		"conversion webhook": func(c *apiextensionsv1.CustomResourceDefinition) {
			c.Spec.Conversion = &apiextensionsv1.CustomResourceConversion{Strategy: apiextensionsv1.WebhookConverter}
		},
		"second version": func(c *apiextensionsv1.CustomResourceDefinition) {
			v := c.Spec.Versions[0]
			v.Name, v.Storage = "v1alpha2", false
			c.Spec.Versions = append(c.Spec.Versions, v)
		},
		"another version": func(c *apiextensionsv1.CustomResourceDefinition) { c.Spec.Versions[0].Name = "v1beta1" },
		"not served":      func(c *apiextensionsv1.CustomResourceDefinition) { c.Spec.Versions[0].Served = false },
		"spec preserves unknown fields": func(c *apiextensionsv1.CustomResourceDefinition) {
			s := c.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"]
			s.XPreserveUnknownFields = &yes
			c.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"] = s
		},
		"root preserves unknown fields": func(c *apiextensionsv1.CustomResourceDefinition) {
			c.Spec.Versions[0].Schema.OpenAPIV3Schema.XPreserveUnknownFields = &yes
		},
	} {
		_, err := CheckRecoveryCRDs(ctx, reader(mut))
		assert.ErrorContains(t, err, "not as expected", name)
	}
	none := func(c *apiextensionsv1.CustomResourceDefinition) {
		c.Spec.Conversion = &apiextensionsv1.CustomResourceConversion{Strategy: apiextensionsv1.NoneConverter}
	}
	_, err = CheckRecoveryCRDs(ctx, reader(none))
	require.NoError(t, err, "conversion None is accepted")
}
