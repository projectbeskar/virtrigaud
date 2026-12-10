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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	infrav1alpha1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1alpha1"
)

// Digests of recovery requests, approvals and approvers. Each hashes a
// domain separator (ASCII, ending in a zero byte) and then its content, so a
// digest of one kind can never be read as another.
const (
	// specDigestDomain separates a request spec digest.
	specDigestDomain = "virtrigaud.io/fencing-recovery-spec/v1\x00"
	// approvalDigestDomain separates an approval spec digest.
	approvalDigestDomain = "virtrigaud.io/fencing-recovery-approval/v1\x00"
	// identityDigestDomain separates an approver identity digest (the
	// proto's EALApproval.identity_digest).
	identityDigestDomain = "virtrigaud.io/approver-identity/v1\x00"
)

// SpecDigest is the SHA-256 digest (lower-case hex) of a recovery request's
// spec: the domain separator and the spec's JSON encoding as the manager
// marshals it (struct fields in declaration order, map keys sorted, empty
// optional fields omitted). Approvals must name it.
func SpecDigest(spec infrav1alpha1.FencingRecoveryRequestSpec) (string, error) {
	b, err := json.Marshal(spec)
	if err != nil {
		return "", fmt.Errorf("encode the recovery request spec: %w", err)
	}
	return domainDigest(specDigestDomain, b), nil
}

// ApprovalDigest is the SHA-256 digest (lower-case hex) of an approval's
// spec, encoded as SpecDigest encodes a request's.
func ApprovalDigest(spec infrav1alpha1.FencingRecoveryApprovalSpec) (string, error) {
	b, err := json.Marshal(spec)
	if err != nil {
		return "", fmt.Errorf("encode the recovery approval spec: %w", err)
	}
	return domainDigest(approvalDigestDomain, b), nil
}

// IdentityDigest is the SHA-256 digest (lower-case hex) that names a person
// in an authority log record: the domain separator, the 16-byte install id,
// the user name, a zero byte and the user's uid. User names are never
// written to the log. The digest is pseudonymous, not anonymous: anyone who
// knows a user name and the install id can test it.
func IdentityDigest(installID []byte, username, uid string) string {
	h := sha256.New()
	h.Write([]byte(identityDigestDomain))
	h.Write(installID)
	h.Write([]byte(username))
	h.Write([]byte{0})
	h.Write([]byte(uid))
	return hex.EncodeToString(h.Sum(nil))
}

// domainDigest hashes domain and b.
func domainDigest(domain string, b []byte) string {
	h := sha256.New()
	h.Write([]byte(domain))
	h.Write(b)
	return hex.EncodeToString(h.Sum(nil))
}

// RecoveryProfile selects how many approvers a recovery request needs.
type RecoveryProfile string

// Recovery profiles.
const (
	// RecoveryProfileStandard: one approver besides the requester.
	RecoveryProfileStandard RecoveryProfile = "standard"
	// RecoveryProfileRegulated: two approvers besides the requester for an
	// action that advances the authority generation, each with a verified
	// approver signature (not implemented yet: no approval counts).
	RecoveryProfileRegulated RecoveryProfile = "regulated"
)

// RequiredApprovers is how many distinct approvers besides the requester a
// request for action needs under profile: one, or two for an action that
// advances the authority generation in the regulated profile. Every
// consumed request record therefore names at least two distinct people.
func RequiredApprovers(profile RecoveryProfile, action infrav1alpha1.FencingRecoveryAction) int {
	if profile == RecoveryProfileRegulated && action.GenerationBumping() {
		return 2
	}
	return 1
}

// Recovery policy roles: what each observed object is to the policy. The
// policy record lists them in this (ascending) order.
const (
	// PolicyRoleApprovalCRD: the recovery approval CRD.
	PolicyRoleApprovalCRD = "approval_crd"
	// PolicyRoleAuthorityBinding: the authority objects policy's binding.
	PolicyRoleAuthorityBinding = "authority_binding"
	// PolicyRoleAuthorityPolicy: the authority objects policy.
	PolicyRoleAuthorityPolicy = "authority_policy"
	// PolicyRoleRequestCRD: the recovery request CRD.
	PolicyRoleRequestCRD = "request_crd"
	// PolicyRoleSealBinding: the seal policy's binding.
	PolicyRoleSealBinding = "seal_binding"
	// PolicyRoleSealPolicy: the seal policy.
	PolicyRoleSealPolicy = "seal_policy"
)

// policyObjectRef names one object of the recovery policy.
type policyObjectRef struct {
	role string
	gvk  schema.GroupVersionKind
	name string
}

// recoveryPolicyObjects lists the recovery policy's objects in role order.
func recoveryPolicyObjects() []policyObjectRef {
	crd := schema.GroupVersionKind{Group: "apiextensions.k8s.io", Version: "v1", Kind: "CustomResourceDefinition"}
	vap := schema.GroupVersionKind{Group: "admissionregistration.k8s.io", Version: "v1", Kind: "ValidatingAdmissionPolicy"}
	vapb := schema.GroupVersionKind{Group: "admissionregistration.k8s.io", Version: "v1", Kind: "ValidatingAdmissionPolicyBinding"}
	return []policyObjectRef{
		{PolicyRoleApprovalCRD, crd, RecoveryApprovalCRDName},
		{PolicyRoleAuthorityBinding, vapb, AuthorityPolicyName},
		{PolicyRoleAuthorityPolicy, vap, AuthorityPolicyName},
		{PolicyRoleRequestCRD, crd, RecoveryRequestCRDName},
		{PolicyRoleSealBinding, vapb, RecoverySealPolicyName},
		{PolicyRoleSealPolicy, vap, RecoverySealPolicyName},
	}
}

// ObserveRecoveryPolicy reads the recovery policy's objects (the seal policy
// and binding, the authority objects policy and binding, and the two recovery
// CRDs; metadata only) and returns them by uid and generation, with
// EffectiveSince the newest of their creation times and the times their
// managed fields record. r must read from the API server (not a cache). A
// missing object is an error: no request is acted on without the whole
// policy.
func ObserveRecoveryPolicy(ctx context.Context, r client.Reader) (RecoveryPolicy, error) {
	var p RecoveryPolicy
	for _, ref := range recoveryPolicyObjects() {
		m := &metav1.PartialObjectMetadata{}
		m.SetGroupVersionKind(ref.gvk)
		if err := r.Get(ctx, client.ObjectKey{Name: ref.name}, m); err != nil {
			return RecoveryPolicy{}, fmt.Errorf("read %s %s: %w", ref.gvk.Kind, ref.name, err)
		}
		p.Objects = append(p.Objects, RecoveryPolicyObject{Role: ref.role, Name: ref.name, UID: string(m.UID),
			Generation: m.Generation})
		p.EffectiveSince = latest(p.EffectiveSince, m.CreationTimestamp.Time)
		for _, mf := range m.ManagedFields {
			if mf.Time != nil {
				p.EffectiveSince = latest(p.EffectiveSince, mf.Time.Time)
			}
		}
	}
	if err := checkPolicy(p); err != nil {
		return RecoveryPolicy{}, fmt.Errorf("the recovery policy's objects: %w", err)
	}
	return p, nil
}

// SubjectAccessReviewer creates SubjectAccessReviews (the typed client's
// SubjectAccessReviews() satisfies it).
type SubjectAccessReviewer interface {
	// Create asks the API server's authorizer.
	Create(ctx context.Context, sar *authorizationv1.SubjectAccessReview, opts metav1.CreateOptions) (*authorizationv1.SubjectAccessReview, error)
}

// The resource and subresource a recovery authorisation names: verb
// <action> (requester) or approve (approver) on providers/fencing of the
// target Provider.
const (
	providerResource      = "providers"
	providerFencingSubres = "fencing"
	recoveryApproveVerb   = "approve"
)

// coveredProvider is one Provider a request covers, as verified.
type coveredProvider struct {
	namespace, name, uid string
}

// authorised asks whether id may verb providers/fencing of p, with the
// identity exactly as sealed (user name, uid, groups, extra), in p's
// namespace and naming p.
func authorised(ctx context.Context, sar SubjectAccessReviewer, id infrav1alpha1.RecoveryIdentity, verb string,
	p coveredProvider) (bool, error) {
	attrs := &authorizationv1.ResourceAttributes{Namespace: p.namespace, Verb: verb, Group: infrav1alpha1.GroupVersion.Group,
		Resource: providerResource, Subresource: providerFencingSubres, Name: p.name}
	if mutationOff(guardRecoverySARVerb) {
		attrs.Verb = "get"
	}
	review := &authorizationv1.SubjectAccessReview{Spec: authorizationv1.SubjectAccessReviewSpec{
		User: id.Username, UID: id.UID, Groups: slices.Clone(id.Groups), ResourceAttributes: attrs,
	}}
	if len(id.Extra) > 0 {
		review.Spec.Extra = map[string]authorizationv1.ExtraValue{}
		for k, v := range id.Extra {
			review.Spec.Extra[k] = authorizationv1.ExtraValue(slices.Clone(v))
		}
	}
	out, err := sar.Create(ctx, review, metav1.CreateOptions{})
	if err != nil {
		return false, fmt.Errorf("subject access review: %w", err)
	}
	return out.Status.Allowed && !out.Status.Denied, nil
}

// systemIdentity reports whether id is a system identity (a user name
// starting "system:", which covers ServiceAccounts and nodes).
func systemIdentity(id infrav1alpha1.RecoveryIdentity) bool {
	return strings.HasPrefix(id.Username, SystemUserPrefix)
}

// samePerson reports whether a and b may be the same person: the same user
// name, or the same non-empty uid. A person is (user name, uid), but uid is
// empty for many OIDC users, and an account re-created under the same name
// gets a new uid; both readings are refused.
func samePerson(a, b infrav1alpha1.RecoveryIdentity) bool {
	return a.Username == b.Username || (a.UID != "" && a.UID == b.UID)
}

// requestLifetimeOK reports whether a request's notAfter lies after its
// creation and at most 24 hours after it (the seal policy enforces the same
// on create; the manager checks again).
func requestLifetimeOK(created, notAfter time.Time) bool {
	max, err := time.ParseDuration(MaxRecoveryRequestLifetime)
	if err != nil {
		return false
	}
	return notAfter.After(created) && !notAfter.After(created.Add(max))
}
