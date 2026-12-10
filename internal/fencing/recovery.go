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
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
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
// optional fields omitted). Approvals must name it. The set lists (the
// requester's groups, hosts, excluded hosts) are sorted and the map list
// (additional Providers) is sorted by its key (namespace, name) first: the
// API server treats a reorder of them as no change, so the digest does too.
func SpecDigest(spec infrav1alpha1.FencingRecoveryRequestSpec) (string, error) {
	if !mutationOff(guardSpecDigestCanonical) {
		spec = canonicalSpec(spec)
	}
	b, err := json.Marshal(spec)
	if err != nil {
		return "", fmt.Errorf("encode the recovery request spec: %w", err)
	}
	return domainDigest(specDigestDomain, b), nil
}

// canonicalSpec returns a copy of spec with its set lists sorted and its map
// list sorted by key; the input is not changed.
func canonicalSpec(spec infrav1alpha1.FencingRecoveryRequestSpec) infrav1alpha1.FencingRecoveryRequestSpec {
	out := *spec.DeepCopy()
	slices.Sort(out.Requester.Groups)
	slices.Sort(out.Hosts)
	slices.Sort(out.ExcludedHosts)
	slices.SortFunc(out.AdditionalProviders, func(a, b infrav1alpha1.RecoveryAdditionalProvider) int {
		if c := strings.Compare(a.Namespace, b.Namespace); c != 0 {
			return c
		}
		return strings.Compare(a.Name, b.Name)
	})
	return out
}

// ApprovalDigest is the SHA-256 digest (lower-case hex) of an approval's
// spec, encoded as SpecDigest encodes a request's.
func ApprovalDigest(spec infrav1alpha1.FencingRecoveryApprovalSpec) (string, error) {
	if !mutationOff(guardSpecDigestCanonical) {
		spec = *spec.DeepCopy()
		slices.Sort(spec.Approver.Groups)
	}
	b, err := json.Marshal(spec)
	if err != nil {
		return "", fmt.Errorf("encode the recovery approval spec: %w", err)
	}
	return domainDigest(approvalDigestDomain, b), nil
}

// IdentityDigest is the SHA-256 digest (lower-case hex) that names a person
// in an authority log record: the domain separator, the 16-byte install id,
// then the user name and the user's uid, each preceded by its length in
// bytes as a 4-byte big-endian number (so no choice of name and uid can be
// read as another). User names are never written to the log. The digest is
// pseudonymous, not anonymous: anyone who knows a user name and the install
// id can test it.
func IdentityDigest(installID []byte, username, uid string) string {
	h := sha256.New()
	h.Write([]byte(identityDigestDomain))
	h.Write(installID)
	for _, s := range []string{username, uid} {
		var n [4]byte
		binary.BigEndian.PutUint32(n[:], uint32(len(s))) // #nosec G115 -- bounded by the CRD schema (512 and 256 bytes)
		h.Write(n[:])
		h.Write([]byte(s))
	}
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
	// PolicyRoleAPIService: the APIService of the recovery kinds' group
	// version (served locally from the CRDs).
	PolicyRoleAPIService = "api_service"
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
		{PolicyRoleAPIService, apiServiceGVK, RecoveryAPIServiceName},
		{PolicyRoleApprovalCRD, crd, RecoveryApprovalCRDName},
		{PolicyRoleAuthorityBinding, vapb, AuthorityPolicyName},
		{PolicyRoleAuthorityPolicy, vap, AuthorityPolicyName},
		{PolicyRoleRequestCRD, crd, RecoveryRequestCRDName},
		{PolicyRoleSealBinding, vapb, RecoverySealPolicyName},
		{PolicyRoleSealPolicy, vap, RecoverySealPolicyName},
	}
}

// apiServiceGVK is the APIService kind (read unstructured: the aggregator's
// types are not in the manager's scheme).
var apiServiceGVK = schema.GroupVersionKind{Group: "apiregistration.k8s.io", Version: "v1", Kind: "APIService"}

// RecoveryAPIServiceName names the APIService of the recovery kinds' group
// version. It must be local (no spec.service): an APIService that delegates
// to an aggregated server would let that server answer every read of
// requests and approvals.
const RecoveryAPIServiceName = "v1alpha1.infra.virtrigaud.io"

// ObservedRecoveryPolicy is one observation of the recovery policy's
// objects.
type ObservedRecoveryPolicy struct {
	// Policy names the objects by uid and generation, with EffectiveSince
	// the newest of their creation times and managed-field times.
	Policy RecoveryPolicy
	// APIServiceWrittenAt is the newest time the APIService's managed
	// fields record. The API server does not count APIService generations
	// (the policy records generation 1 for it), so a request or approval
	// written at or before the APIService's last write is never acted on:
	// a delegation to an aggregated server and back, made between two
	// evaluations, still invalidates what was filed before it.
	APIServiceWrittenAt time.Time
}

// ObserveRecoveryPolicy reads the recovery policy's objects (the v1alpha1
// APIService, the seal policy and binding, the authority objects policy and
// binding, and the two recovery CRDs; metadata only, and the APIService's
// spec.service). r must read from the API server (not a cache). A missing
// object, or an APIService that delegates to an aggregated server, is an
// error: no request is acted on without the whole policy.
func ObserveRecoveryPolicy(ctx context.Context, r client.Reader) (ObservedRecoveryPolicy, error) {
	var o ObservedRecoveryPolicy
	p := &o.Policy
	for _, ref := range recoveryPolicyObjects() {
		m, err := readPolicyObject(ctx, r, ref)
		if err != nil {
			return ObservedRecoveryPolicy{}, err
		}
		gen := m.Generation
		if ref.gvk == apiServiceGVK {
			gen = max(gen, 1)
		}
		p.Objects = append(p.Objects, RecoveryPolicyObject{Role: ref.role, Name: ref.name, UID: string(m.UID), Generation: gen})
		written := m.CreationTimestamp.Time
		for _, mf := range m.ManagedFields {
			if mf.Time != nil {
				written = latest(written, mf.Time.Time)
			}
		}
		p.EffectiveSince = latest(p.EffectiveSince, written)
		if ref.gvk == apiServiceGVK {
			o.APIServiceWrittenAt = latest(written)
		}
	}
	if err := checkPolicy(*p); err != nil {
		return ObservedRecoveryPolicy{}, fmt.Errorf("the recovery policy's objects: %w", err)
	}
	return o, nil
}

// readPolicyObject reads one policy object's metadata. The APIService is
// read whole, and refused unless it is served locally (no spec.service).
func readPolicyObject(ctx context.Context, r client.Reader, ref policyObjectRef) (metav1.ObjectMeta, error) {
	if ref.gvk == apiServiceGVK {
		u := &unstructured.Unstructured{}
		u.SetGroupVersionKind(ref.gvk)
		if err := r.Get(ctx, client.ObjectKey{Name: ref.name}, u); err != nil {
			return metav1.ObjectMeta{}, fmt.Errorf("read %s %s: %w", ref.gvk.Kind, ref.name, err)
		}
		svc, found, err := unstructured.NestedFieldNoCopy(u.Object, "spec", "service")
		if (err != nil || (found && svc != nil)) && !mutationOff(guardRecoveryLocalAPIService) {
			return metav1.ObjectMeta{}, fmt.Errorf("APIService %s delegates to an aggregated server; recovery requests are "+
				"read only from the API server's own storage", ref.name)
		}
		m := metav1.ObjectMeta{UID: u.GetUID(), Generation: u.GetGeneration(), CreationTimestamp: u.GetCreationTimestamp(),
			ManagedFields: u.GetManagedFields()}
		return m, nil
	}
	m := &metav1.PartialObjectMetadata{}
	m.SetGroupVersionKind(ref.gvk)
	if err := r.Get(ctx, client.ObjectKey{Name: ref.name}, m); err != nil {
		return metav1.ObjectMeta{}, fmt.Errorf("read %s %s: %w", ref.gvk.Kind, ref.name, err)
	}
	return m.ObjectMeta, nil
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
	switch {
	case out.Status.Allowed && !out.Status.Denied:
		return true, nil
	case out.Status.Denied:
		return false, nil
	case out.Status.EvaluationError != "" && !mutationOff(guardRecoverySAREvaluationErrorTransient):
		// The authorizer could not decide (a webhook timed out, a policy
		// failed to evaluate): not a denial, so the caller retries rather
		// than rejecting the request for good.
		return false, fmt.Errorf("%w: the authorizer could not decide", ErrAuthorizationUndecided)
	}
	return false, nil
}

// ErrAuthorizationUndecided reports a SubjectAccessReview that neither
// allowed nor denied because the authorizer failed to evaluate (its
// evaluation error is not returned: it may name internal policy).
var ErrAuthorizationUndecided = errors.New("authorization not decided")

// RecoveryApproveVerb is the verb an approver must be allowed on
// providers/fencing of every covered Provider.
const RecoveryApproveVerb = recoveryApproveVerb

// RecoveryAuthorised asks, as the manager does, whether id (exactly as
// sealed) may verb providers/fencing of Provider namespace/name: true when
// allowed, false when denied, and an error when the review cannot be made
// or the authorizer could not decide. The command-line ceremony tool runs
// it with its user's own credentials.
func RecoveryAuthorised(ctx context.Context, sar SubjectAccessReviewer, id infrav1alpha1.RecoveryIdentity, verb, namespace,
	name string) (bool, error) {
	return authorised(ctx, sar, id, verb, coveredProvider{namespace: namespace, name: name})
}

// SamePerson reports whether a and b may be the same person (the same user
// name, or the same non-empty uid).
func SamePerson(a, b infrav1alpha1.RecoveryIdentity) bool { return samePerson(a, b) }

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
