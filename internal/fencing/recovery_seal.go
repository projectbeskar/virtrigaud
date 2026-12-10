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

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	infrav1alpha1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1alpha1"
)

// Recovery request objects and the policy that seals them.
const (
	// RecoverySealPolicyName names the ValidatingAdmissionPolicy (and its
	// binding) that seals recovery requests and approvals to their
	// creators.
	RecoverySealPolicyName = "virtrigaud-fencing-recovery-seal"
	// RecoveryRequestResource is the recovery request resource.
	RecoveryRequestResource = "fencingrecoveryrequests"
	// RecoveryApprovalResource is the recovery approval resource.
	RecoveryApprovalResource = "fencingrecoveryapprovals"
	// RecoveryRequestCRDName names the recovery request
	// CustomResourceDefinition.
	RecoveryRequestCRDName = RecoveryRequestResource + ".infra.virtrigaud.io"
	// RecoveryApprovalCRDName names the recovery approval
	// CustomResourceDefinition.
	RecoveryApprovalCRDName = RecoveryApprovalResource + ".infra.virtrigaud.io"
	// MaxRecoveryRequestLifetime bounds a request's notAfter after its
	// creation: an approval's authorisation is checked again when the
	// request is processed, but a stale group membership must not stay
	// usable for long.
	MaxRecoveryRequestLifetime = "24h"
	// SystemUserPrefix starts every Kubernetes system identity's user name
	// (ServiceAccounts, nodes, control plane components): none may file or
	// approve a recovery request.
	SystemUserPrefix = "system:"
	// SystemMastersGroup is the group that bypasses authorisation; its
	// members may not approve a recovery request.
	SystemMastersGroup = "system:masters"
	// RecoveryRequesterRole names the opt-in ClusterRole that may file
	// recovery requests (the chart binds it to nobody).
	RecoveryRequesterRole = "virtrigaud-fencing-requester"
	// RecoveryApproverRole names the opt-in ClusterRole that may approve
	// recovery requests (the chart binds it to nobody).
	RecoveryApproverRole = "virtrigaud-fencing-approver"
)

// RecoverySealPolicy returns the ValidatingAdmissionPolicy that seals
// recovery requests and approvals, and its binding. The chart renders the
// same policy (charts/virtrigaud/templates/fencing-recovery.yaml).
//
// On CREATE of a request or an approval:
//
//   - the requester (approver) must equal the creating user field by field:
//     user name, uid, groups (as a set) and extra (there is no key, so no
//     key can become the identity root);
//   - no system identity (a user name starting "system:", which covers
//     ServiceAccounts) may create either;
//   - no member of system:masters may approve;
//   - a request's notAfter must lie after its creation and at most 24 hours
//     after it.
//
// On UPDATE (of the objects themselves; status updates of a request go to
// its status subresource, which the policy does not match), the spec must
// not change. The CRDs carry the same rule, but the policy keeps it even if
// a CRD's rule is removed, so nobody can re-stamp an identity. The binding
// Denies and narrows nothing.
func RecoverySealPolicy() (*admissionregistrationv1.ValidatingAdmissionPolicy,
	*admissionregistrationv1.ValidatingAdmissionPolicyBinding) {
	fail := admissionregistrationv1.Fail
	group := infrav1alpha1.GroupVersion.Group
	ops := []admissionregistrationv1.OperationType{admissionregistrationv1.Create, admissionregistrationv1.Update}
	onCreate := func(expr string) string { return "request.operation != 'CREATE' || (" + expr + ")" }
	validations := []admissionregistrationv1.Validation{
		{
			Expression: onCreate("variables.identity.username == request.userInfo.username"),
			Message:    "the requester or approver must be the creating user (user name)",
		},
		{
			Expression: onCreate("(has(variables.identity.uid) ? variables.identity.uid : '') == " +
				"(has(request.userInfo.uid) ? request.userInfo.uid : '')"),
			Message: "the requester or approver must be the creating user (uid)",
		},
		{
			Expression: onCreate("size(variables.specGroups) == size(variables.userGroups) && " +
				"variables.specGroups.all(g, g in variables.userGroups) && " +
				"variables.userGroups.all(g, g in variables.specGroups)"),
			Message: "the requester or approver must be the creating user (groups)",
		},
		{
			Expression: onCreate("size(variables.specExtra) == size(variables.userExtra) && " +
				"variables.specExtra.all(k, k in variables.userExtra && " +
				"size(variables.specExtra[k]) == size(variables.userExtra[k]) && " +
				"variables.specExtra[k].all(v, v in variables.userExtra[k]) && " +
				"variables.userExtra[k].all(v, v in variables.specExtra[k]))"),
			Message: "the requester or approver must be the creating user (extra)",
		},
		{
			Expression: onCreate("!request.userInfo.username.startsWith(" + celString(SystemUserPrefix) + ")"),
			Message:    "a ServiceAccount or other system identity may not file or approve a fencing recovery request",
		},
		{
			Expression: onCreate("!variables.isApproval || !(" + celString(SystemMastersGroup) + " in variables.userGroups)"),
			Message:    "a member of system:masters may not approve a fencing recovery request",
		},
		{
			Expression: onCreate("variables.isApproval || " +
				"(timestamp(string(object.spec.notAfter)) > timestamp(string(object.metadata.creationTimestamp)) && " +
				"timestamp(string(object.spec.notAfter)) <= timestamp(string(object.metadata.creationTimestamp)) + " +
				"duration(" + celString(MaxRecoveryRequestLifetime) + "))"),
			Message: "a fencing recovery request's notAfter must lie after its creation and at most 24h after it",
		},
		{
			Expression: "request.operation != 'UPDATE' || object.spec == oldObject.spec",
			Message:    "the spec of a fencing recovery request or approval is immutable",
		},
	}
	if mutationOff(guardRecoverySealUpdate) {
		// The mutant seals CREATE only and leaves immutability to the CRDs.
		ops = ops[:1]
		validations = validations[:len(validations)-1]
	}
	policy := &admissionregistrationv1.ValidatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: RecoverySealPolicyName},
		Spec: admissionregistrationv1.ValidatingAdmissionPolicySpec{
			FailurePolicy: &fail,
			MatchConstraints: &admissionregistrationv1.MatchResources{
				ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
					RuleWithOperations: admissionregistrationv1.RuleWithOperations{
						Operations: ops,
						Rule: admissionregistrationv1.Rule{
							APIGroups:   []string{group},
							APIVersions: []string{infrav1alpha1.GroupVersion.Version},
							Resources:   []string{RecoveryRequestResource, RecoveryApprovalResource},
						},
					},
				}},
			},
			Variables: []admissionregistrationv1.Variable{
				{Name: "isApproval", Expression: "request.resource.resource == " + celString(RecoveryApprovalResource)},
				{Name: "identity", Expression: "variables.isApproval ? object.spec.approver : object.spec.requester"},
				{Name: "specGroups", Expression: "has(variables.identity.groups) ? variables.identity.groups : []"},
				{Name: "userGroups", Expression: "has(request.userInfo.groups) ? request.userInfo.groups : []"},
				{Name: "specExtra", Expression: "has(variables.identity.extra) ? variables.identity.extra : {}"},
				{Name: "userExtra", Expression: "has(request.userInfo.extra) ? request.userInfo.extra : {}"},
			},
			Validations: validations,
		},
	}
	binding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{
		ObjectMeta: metav1.ObjectMeta{Name: RecoverySealPolicyName},
		Spec: admissionregistrationv1.ValidatingAdmissionPolicyBindingSpec{
			PolicyName:        RecoverySealPolicyName,
			ValidationActions: []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny},
		},
	}
	return policy, binding
}

// CheckRecoverySealPolicy verifies that the seal policy and its binding are
// installed as RecoverySealPolicy builds them: failure policy Fail, the same
// match constraints, variables and validations, no match conditions or
// parameters, and a binding that Denies, names the policy and narrows
// nothing; the match rules must name exactly CREATE and UPDATE. The manager
// processes no recovery request while it fails. r must read from the API
// server (not a cache). It returns the uid and generation of the policy and
// binding it checked, so that the caller can require that the objects it
// records in the recovery policy are the ones checked.
func CheckRecoverySealPolicy(ctx context.Context, r client.Reader) (SealObservation, error) {
	want, wantBinding := RecoverySealPolicy()
	got := &admissionregistrationv1.ValidatingAdmissionPolicy{}
	if err := r.Get(ctx, client.ObjectKey{Name: RecoverySealPolicyName}, got); err != nil {
		return SealObservation{}, fmt.Errorf("read ValidatingAdmissionPolicy %s: %w", RecoverySealPolicyName, err)
	}
	gotBinding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{}
	if err := r.Get(ctx, client.ObjectKey{Name: RecoverySealPolicyName}, gotBinding); err != nil {
		return SealObservation{}, fmt.Errorf("read ValidatingAdmissionPolicyBinding %s: %w", RecoverySealPolicyName, err)
	}
	seen := SealObservation{
		Policy:  RecoveryPolicyObject{Role: PolicyRoleSealPolicy, Name: got.Name, UID: string(got.UID), Generation: got.Generation},
		Binding: RecoveryPolicyObject{Role: PolicyRoleSealBinding, Name: gotBinding.Name, UID: string(gotBinding.UID), Generation: gotBinding.Generation},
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
	mc := got.Spec.MatchConstraints
	if mc != nil && mc.MatchPolicy != nil && *mc.MatchPolicy != admissionregistrationv1.Equivalent {
		problems = append(problems, "the match policy is not Equivalent")
	}
	if mc == nil || !sameRules(mc.ResourceRules, want.Spec.MatchConstraints.ResourceRules) ||
		len(mc.ExcludeResourceRules) > 0 || !emptySelector(mc.NamespaceSelector) || !emptySelector(mc.ObjectSelector) {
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
		!emptySelector(m.NamespaceSelector) || !emptySelector(m.ObjectSelector)) {
		problems = append(problems, "the binding narrows what the policy matches")
	}
	if len(problems) > 0 {
		// The objects read are named even on a refusal (callers must not
		// act on them).
		return seen, fmt.Errorf("the fencing recovery seal policy is not as expected: %s", strings.Join(problems, "; "))
	}
	return seen, nil
}

// SealObservation names the seal policy and binding a content check read.
type SealObservation struct {
	// Policy is the seal policy as checked.
	Policy RecoveryPolicyObject
	// Binding is its binding as checked.
	Binding RecoveryPolicyObject
}

// sameAs reports whether the recovery policy p records exactly the seal
// policy and binding s checked (uid and generation).
func (s SealObservation) sameAs(p RecoveryPolicy) bool {
	found := 0
	for _, o := range p.Objects {
		switch o.Role {
		case PolicyRoleSealPolicy:
			if o != s.Policy {
				return false
			}
			found++
		case PolicyRoleSealBinding:
			if o != s.Binding {
				return false
			}
			found++
		}
	}
	return found == 2
}

// emptySelector reports whether s selects everything (nil or empty).
func emptySelector(s *metav1.LabelSelector) bool {
	return s == nil || (len(s.MatchLabels) == 0 && len(s.MatchExpressions) == 0)
}
