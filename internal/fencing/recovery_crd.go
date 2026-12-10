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
	"fmt"
	"strings"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	infrav1alpha1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1alpha1"
)

// CheckRecoveryCRDs verifies the content of the two recovery CRDs, read
// whole (r must read from the API server, not a cache): no conversion
// other than None (a conversion webhook would rewrite every request and
// approval the manager reads), exactly one version, v1alpha1, served and
// stored, and no x-kubernetes-preserve-unknown-fields on the spec (fields
// the schema does not know would bypass its validation and immutability
// rules). It returns the uid and generation of each CRD it checked (roles
// PolicyRoleRequestCRD and PolicyRoleApprovalCRD), so that the caller can
// require that the objects it records in the recovery policy are the ones
// checked. No recovery request is acted on while it fails.
func CheckRecoveryCRDs(ctx context.Context, r client.Reader) ([]RecoveryPolicyObject, error) {
	var problems []string
	var out []RecoveryPolicyObject
	for _, ref := range []struct{ role, name string }{
		{PolicyRoleApprovalCRD, RecoveryApprovalCRDName}, {PolicyRoleRequestCRD, RecoveryRequestCRDName},
	} {
		u := &unstructured.Unstructured{}
		u.SetGroupVersionKind(apiextensionsv1.SchemeGroupVersion.WithKind("CustomResourceDefinition"))
		if err := r.Get(ctx, client.ObjectKey{Name: ref.name}, u); err != nil {
			return nil, fmt.Errorf("read CustomResourceDefinition %s: %w", ref.name, err)
		}
		crd := &apiextensionsv1.CustomResourceDefinition{}
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, crd); err != nil {
			return nil, fmt.Errorf("decode CustomResourceDefinition %s: %w", ref.name, err)
		}
		out = append(out, RecoveryPolicyObject{Role: ref.role, Name: crd.Name, UID: string(crd.UID), Generation: crd.Generation})
		for _, p := range recoveryCRDProblems(crd) {
			problems = append(problems, ref.name+": "+p)
		}
	}
	if len(problems) > 0 && !mutationOff(guardRecoveryCRDShape) {
		return out, fmt.Errorf("the fencing recovery CRDs are not as expected: %s", strings.Join(problems, "; "))
	}
	return out, nil
}

// recoveryCRDProblems lists what is wrong with a recovery CRD.
func recoveryCRDProblems(crd *apiextensionsv1.CustomResourceDefinition) []string {
	var problems []string
	if c := crd.Spec.Conversion; c != nil && c.Strategy != "" && c.Strategy != apiextensionsv1.NoneConverter {
		problems = append(problems, "the conversion strategy is not None")
	}
	if len(crd.Spec.Versions) != 1 {
		return append(problems, "it does not define exactly one version")
	}
	v := crd.Spec.Versions[0]
	if v.Name != infrav1alpha1.GroupVersion.Version || !v.Served || !v.Storage {
		problems = append(problems, "its one version is not "+infrav1alpha1.GroupVersion.Version+", served and stored")
	}
	if v.Schema == nil || v.Schema.OpenAPIV3Schema == nil {
		return append(problems, "it has no schema")
	}
	root := v.Schema.OpenAPIV3Schema
	spec, ok := root.Properties["spec"]
	switch {
	case root.XPreserveUnknownFields != nil && *root.XPreserveUnknownFields:
		problems = append(problems, "the schema preserves unknown fields")
	case !ok:
		problems = append(problems, "the schema has no spec")
	case spec.XPreserveUnknownFields != nil && *spec.XPreserveUnknownFields:
		problems = append(problems, "the spec preserves unknown fields")
	}
	return problems
}

// sameCRDs reports whether the recovery policy p records exactly the CRDs
// checked (uid and generation).
func sameCRDs(checked []RecoveryPolicyObject, p RecoveryPolicy) bool {
	found := 0
	for _, c := range checked {
		for _, o := range p.Objects {
			if o.Role == c.Role {
				if o != c {
					return false
				}
				found++
			}
		}
	}
	return found == len(checked) && len(checked) == 2
}
