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
	"slices"
	"strings"
	"unicode/utf8"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// AuthorityPolicyName names the ValidatingAdmissionPolicy (and its binding)
// that protects the authority objects.
const AuthorityPolicyName = "virtrigaud-authority-objects"

// celString quotes s as a CEL string literal. The values it quotes are a
// namespace, a ServiceAccount username and a Lease name, none of which can
// hold a quote or a backslash.
func celString(s string) string { return "'" + s + "'" }

// AuthorityPolicy returns the ValidatingAdmissionPolicy that protects the
// authority objects of the manager running as managerUsername in namespace,
// and its binding. The chart renders the same policy
// (charts/virtrigaud/templates/fencing-authority.yaml).
//
// It matches by name, never by label: the election Lease, and ConfigMaps
// whose names start with the floor record, initialised marker, tombstone or
// issuer certificate prefixes, in the manager namespace only:
//
//   - CREATE: only the manager (closes squatting an initialised marker or
//     pre-poisoning a floor record); an issuer certificate ConfigMap only by
//     a member of ceremonyGroup (the ceremony principal), never by the
//     manager.
//   - UPDATE: only the manager; for everyone, a floor record's issued
//     counter, generation and applied log position, and every epoch and the
//     generation on the Lease, may only rise; an initialised marker, a
//     tombstone or an issuer certificate ConfigMap is never updated.
//   - DELETE: nobody, unless the namespace is being deleted (an uninstall
//     that deletes the namespace is not wedged).
//
// ceremonyGroup must be a ValidCeremonyGroup.
func AuthorityPolicy(namespace, managerUsername, leaseName, ceremonyGroup string) (*admissionregistrationv1.ValidatingAdmissionPolicy,
	*admissionregistrationv1.ValidatingAdmissionPolicyBinding) {
	fail := admissionregistrationv1.Fail
	ops := []admissionregistrationv1.OperationType{admissionregistrationv1.Create, admissionregistrationv1.Update,
		admissionregistrationv1.Delete}
	rule := func(group, resource string) admissionregistrationv1.NamedRuleWithOperations {
		return admissionregistrationv1.NamedRuleWithOperations{RuleWithOperations: admissionregistrationv1.RuleWithOperations{
			Operations: ops,
			Rule: admissionregistrationv1.Rule{
				APIGroups: []string{group}, APIVersions: []string{"v1"}, Resources: []string{resource},
			},
		}}
	}
	epoch := celString(EpochAnnotationPrefix)
	gen := celString(GenerationAnnotation)
	policy := &admissionregistrationv1.ValidatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: AuthorityPolicyName},
		Spec: admissionregistrationv1.ValidatingAdmissionPolicySpec{
			FailurePolicy: &fail,
			MatchConstraints: &admissionregistrationv1.MatchResources{
				NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{
					"kubernetes.io/metadata.name": namespace,
				}},
				ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{
					rule("", "configmaps"), rule("coordination.k8s.io", "leases"),
				},
			},
			Variables: []admissionregistrationv1.Variable{
				{Name: "name", Expression: "request.name != '' ? request.name : " +
					"(request.operation == 'CREATE' && has(object.metadata.generateName) ? object.metadata.generateName : '')"},
				{Name: "kind", Expression: "request.resource.resource == 'leases' ? " +
					"(variables.name == " + celString(leaseName) + " ? 'lease' : '') : " +
					"(variables.name.startsWith(" + celString(FloorConfigMapPrefix) + ") ? 'floor' : " +
					"variables.name.startsWith(" + celString(InitConfigMapPrefix) + ") ? 'init' : " +
					"variables.name.startsWith(" + celString(RetiredConfigMapPrefix) + ") ? 'retired' : " +
					"variables.name.startsWith(" + celString(IssuerConfigMapPrefix) + ") ? 'issuer' : '')"},
				{Name: "isManager", Expression: "request.userInfo.username == " + celString(managerUsername)},
				{Name: "isCeremony", Expression: "has(request.userInfo.groups) && " + celString(ceremonyGroup) +
					" in request.userInfo.groups && !request.userInfo.username.startsWith(" + celString(SystemUserPrefix) + ")"},
				{Name: "terminating", Expression: "namespaceObject != null && has(namespaceObject.status) && " +
					"has(namespaceObject.status.phase) && namespaceObject.status.phase == 'Terminating'"},
			},
			Validations: []admissionregistrationv1.Validation{
				{
					Expression: "variables.kind in ['', 'issuer'] || request.operation != 'CREATE' || variables.isManager",
					Message:    "only the VirtRigaud manager may create a fencing authority object",
				},
				{
					Expression: "variables.kind != 'issuer' || request.operation != 'CREATE' || " +
						"(variables.isCeremony && !variables.isManager)",
					Message: "only a member of the ceremony group may create an authority issuer certificate",
				},
				{
					Expression: "variables.kind != 'issuer' || request.operation != 'CREATE' || " +
						"(has(object.metadata.annotations) && " +
						celString(IssuerRequestUIDAnnotation) + " in object.metadata.annotations && " +
						"object.metadata.annotations[" + celString(IssuerRequestUIDAnnotation) + "].matches('" +
						requestUIDAnnotationPattern + "') && " +
						celString(IssuerSpecDigestAnnotation) + " in object.metadata.annotations && " +
						"object.metadata.annotations[" + celString(IssuerSpecDigestAnnotation) + "].matches('^[0-9a-f]{64}$') && " +
						"has(object.metadata.labels) && " + celString(IssuerConfigMapLabel) + " in object.metadata.labels && " +
						"object.metadata.labels[" + celString(IssuerConfigMapLabel) + "] == " + celString(IssuerConfigMapLabelValue) + ")",
					Message: "an authority issuer certificate must name the request uid and spec digest it was certified for, " +
						"and carry the issuer label",
				},
				{
					Expression: "variables.kind == '' || request.operation != 'DELETE' || variables.terminating",
					Message:    "fencing authority objects are never deleted while their namespace is live",
				},
				{
					Expression: "variables.kind == '' || request.operation != 'UPDATE' || variables.isManager",
					Message:    "only the VirtRigaud manager may change a fencing authority object",
				},
				{
					Expression: "!(variables.kind in ['init', 'retired', 'issuer']) || request.operation != 'UPDATE'",
					Message:    "a fencing initialised marker, retirement tombstone or issuer certificate is never changed",
				},
				{
					Expression: "variables.kind != 'floor' || request.operation != 'UPDATE' || " +
						"(has(object.data) && " +
						"['issued', 'generation', 'ealAppliedIncarnation', 'ealAppliedSeq'].all(k, k in object.data) && " +
						"int(object.data['issued']) >= int(oldObject.data['issued']) && " +
						"int(object.data['generation']) >= int(oldObject.data['generation']) && " +
						"(int(object.data['ealAppliedIncarnation']) > int(oldObject.data['ealAppliedIncarnation']) || " +
						"(int(object.data['ealAppliedIncarnation']) == int(oldObject.data['ealAppliedIncarnation']) && " +
						"int(object.data['ealAppliedSeq']) >= int(oldObject.data['ealAppliedSeq']))))",
					Message: "a fencing floor record may only be raised",
				},
				{
					Expression: "variables.kind != 'lease' || request.operation != 'UPDATE' || " +
						"!has(oldObject.metadata.annotations) || " +
						"(oldObject.metadata.annotations.all(k, !k.startsWith(" + epoch + ") || " +
						"(has(object.metadata.annotations) && k in object.metadata.annotations && " +
						"int(object.metadata.annotations[k]) >= int(oldObject.metadata.annotations[k]))) && " +
						"(!(" + gen + " in oldObject.metadata.annotations) || " +
						"(has(object.metadata.annotations) && " + gen + " in object.metadata.annotations && " +
						"int(object.metadata.annotations[" + gen + "]) >= int(oldObject.metadata.annotations[" + gen + "]))))",
					Message: "fencing epochs and the authority generation on the leader Lease may only rise",
				},
			},
		},
	}
	binding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{
		ObjectMeta: metav1.ObjectMeta{Name: AuthorityPolicyName},
		Spec: admissionregistrationv1.ValidatingAdmissionPolicyBindingSpec{
			PolicyName:        AuthorityPolicyName,
			ValidationActions: []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny},
		},
	}
	return policy, binding
}

// CheckPolicy verifies that the authority policy and its binding are
// installed as AuthorityPolicy builds them for this manager: failure policy
// Fail, the same match constraints, variables and validations, and a binding
// that Denies, names the policy and narrows nothing. A manager holds every
// fencing Provider while it fails. r must read from the API server (not a
// cache).
func CheckPolicy(ctx context.Context, r client.Reader, namespace, managerUsername, leaseName, ceremonyGroup string) error {
	if !ValidCeremonyGroup(ceremonyGroup) {
		return fmt.Errorf("the ceremony group %q is not a valid group name", ceremonyGroup)
	}
	want, wantBinding := AuthorityPolicy(namespace, managerUsername, leaseName, ceremonyGroup)
	got := &admissionregistrationv1.ValidatingAdmissionPolicy{}
	if err := r.Get(ctx, client.ObjectKey{Name: AuthorityPolicyName}, got); err != nil {
		return fmt.Errorf("read ValidatingAdmissionPolicy %s: %w", AuthorityPolicyName, err)
	}
	gotBinding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{}
	if err := r.Get(ctx, client.ObjectKey{Name: AuthorityPolicyName}, gotBinding); err != nil {
		return fmt.Errorf("read ValidatingAdmissionPolicyBinding %s: %w", AuthorityPolicyName, err)
	}
	var problems []string
	if got.Spec.FailurePolicy == nil || *got.Spec.FailurePolicy != admissionregistrationv1.Fail {
		problems = append(problems, "failurePolicy is not Fail")
	}
	if len(got.Spec.MatchConditions) > 0 {
		problems = append(problems, "the policy has match conditions")
	}
	if got.Spec.ParamKind != nil {
		problems = append(problems, "the policy has a paramKind")
	}
	// matchPolicy must stay Equivalent (the API server's default when it is
	// unset): the rules name v1 only, and Exact would let a write through
	// another served version of Leases or ConfigMaps pass unchecked.
	if mc := got.Spec.MatchConstraints; mc != nil && mc.MatchPolicy != nil && *mc.MatchPolicy != admissionregistrationv1.Equivalent {
		problems = append(problems, "the match policy is not Equivalent")
	}
	if got.Spec.MatchConstraints == nil ||
		!equality.Semantic.DeepEqual(got.Spec.MatchConstraints.NamespaceSelector, want.Spec.MatchConstraints.NamespaceSelector) ||
		!sameRules(got.Spec.MatchConstraints.ResourceRules, want.Spec.MatchConstraints.ResourceRules) ||
		len(got.Spec.MatchConstraints.ExcludeResourceRules) > 0 ||
		(got.Spec.MatchConstraints.ObjectSelector != nil && (len(got.Spec.MatchConstraints.ObjectSelector.MatchLabels) > 0 ||
			len(got.Spec.MatchConstraints.ObjectSelector.MatchExpressions) > 0)) {
		problems = append(problems, "the match constraints differ")
	}
	if !equality.Semantic.DeepEqual(got.Spec.Variables, want.Spec.Variables) {
		problems = append(problems, "the variables differ")
	}
	if !sameValidations(got.Spec.Validations, want.Spec.Validations) {
		problems = append(problems, "the validations differ")
	}
	b := gotBinding.Spec
	if b.PolicyName != wantBinding.Spec.PolicyName {
		problems = append(problems, "the binding names another policy")
	}
	if !slices.Equal(b.ValidationActions, wantBinding.Spec.ValidationActions) {
		problems = append(problems, "the binding does not Deny alone")
	}
	if b.ParamRef != nil {
		problems = append(problems, "the binding has a paramRef")
	}
	if m := b.MatchResources; m != nil && (len(m.ResourceRules) > 0 || len(m.ExcludeResourceRules) > 0 ||
		(m.NamespaceSelector != nil && (len(m.NamespaceSelector.MatchLabels) > 0 || len(m.NamespaceSelector.MatchExpressions) > 0)) ||
		(m.ObjectSelector != nil && (len(m.ObjectSelector.MatchLabels) > 0 || len(m.ObjectSelector.MatchExpressions) > 0))) {
		problems = append(problems, "the binding narrows what the policy matches")
	}
	if len(problems) > 0 {
		return fmt.Errorf("the fencing authority admission policy is not as expected: %s", strings.Join(problems, "; "))
	}
	return nil
}

// maxCeremonyGroupLen bounds the ceremony group's name, in characters
// (Unicode code points), as the chart's check counts it.
const maxCeremonyGroupLen = 256

// requestUIDAnnotationPattern is what an issuer ConfigMap's request uid
// annotation must match, in the admission policy and in the manager alike:
// 1 to maxRequestUIDLen printable ASCII characters, so that the policy's
// count (characters) and the manager's (bytes) are the same number.
const requestUIDAnnotationPattern = "^[!-~]{1,128}$"

// validRequestUIDAnnotation reports whether uid matches
// requestUIDAnnotationPattern.
func validRequestUIDAnnotation(uid string) bool {
	if uid == "" || len(uid) > maxRequestUIDLen {
		return false
	}
	for i := 0; i < len(uid); i++ {
		if uid[i] < '!' || uid[i] > '~' {
			return false
		}
	}
	return true
}

// ValidCeremonyGroup reports whether g can name the ceremony group: valid
// UTF-8 of 1 to 256 printable characters (code points, as the chart counts
// them), no quote or backslash (it is quoted into the admission policy's
// CEL), not a system group.
func ValidCeremonyGroup(g string) bool {
	if g == "" || !utf8.ValidString(g) || utf8.RuneCountInString(g) > maxCeremonyGroupLen || strings.HasPrefix(g, SystemUserPrefix) {
		return false
	}
	for _, r := range g {
		if r < 0x20 || r == 0x7f || r == '\'' || r == '"' || r == '\\' {
			return false
		}
	}
	return true
}

// sameRules compares resource rules on what they match.
func sameRules(got, want []admissionregistrationv1.NamedRuleWithOperations) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range want {
		g, w := got[i], want[i]
		if len(g.ResourceNames) > 0 || !slices.Equal(g.Operations, w.Operations) || !slices.Equal(g.APIGroups, w.APIGroups) ||
			!slices.Equal(g.APIVersions, w.APIVersions) || !slices.Equal(g.Resources, w.Resources) {
			return false
		}
		if g.Scope != nil && *g.Scope != admissionregistrationv1.NamespacedScope && *g.Scope != admissionregistrationv1.AllScopes {
			return false
		}
	}
	return true
}

// sameValidations compares validations on their expressions and messages.
func sameValidations(got, want []admissionregistrationv1.Validation) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range want {
		if got[i].Expression != want[i].Expression || got[i].Message != want[i].Message {
			return false
		}
	}
	return true
}
