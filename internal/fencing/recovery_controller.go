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
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	eventrecord "k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	infrav1alpha1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1alpha1"
	infrav1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
)

// Recovery request conditions and reasons.
const (
	// RecoveryConditionApproved is True once the request is approved.
	RecoveryConditionApproved = "Approved"
	// RecoveryConditionApproverImpersonable is True when anyone besides
	// system:masters can impersonate users, groups or uids: an approval is
	// then only as strong as the impersonation grants (a warning, never a
	// refusal).
	RecoveryConditionApproverImpersonable = "FencingApproverImpersonable"

	// ReasonApproved: enough distinct, authorised approvers approved.
	ReasonApproved = "Approved"
	// ReasonAwaitingApprovals: not enough approvals count yet.
	ReasonAwaitingApprovals = "AwaitingApprovals"
	// ReasonRecoveryPolicyMissing: the seal policy, its binding, the
	// authority objects policy or a recovery CRD is missing or not as
	// expected; no request is acted on.
	ReasonRecoveryPolicyMissing = "RecoveryPolicyMissing"
	// ReasonRecoveryHistoryUnavailable: a covered Provider's authority log
	// cannot be read or written now.
	ReasonRecoveryHistoryUnavailable = "RecoveryHistoryUnavailable"
	// ReasonRequesterNotAuthorized: the requester may not ask for the
	// action on every covered Provider.
	ReasonRequesterNotAuthorized = "RequesterNotAuthorized"
	// ReasonInvalidRequest: the request can never be acted on.
	ReasonInvalidRequest = "InvalidRequest"
	// ReasonProviderMismatch: a covered Provider is missing, has another
	// uid, or is not a fencing Provider.
	ReasonProviderMismatch = "ProviderMismatch"
	// ReasonCreatedBeforePolicy: the request was created at or before the
	// recovery policy in force took force.
	ReasonCreatedBeforePolicy = "CreatedBeforePolicy"
	// ReasonRequestConsumed: a covered Provider's authority log records the
	// request as consumed.
	ReasonRequestConsumed = "RequestConsumed"
	// ReasonApprovalRejected: an authorised approver rejected the request.
	ReasonApprovalRejected = "ApprovalRejected"
	// ReasonExpired: notAfter passed.
	ReasonExpired = "Expired"
	// ReasonImpersonable: subjects besides system:masters can impersonate.
	ReasonImpersonable = "ImpersonationGranted"
	// ReasonNotImpersonable: nobody besides system:masters can impersonate
	// (as far as RBAC shows; webhook authorizers are not seen).
	ReasonNotImpersonable = "NoImpersonationGrant"
	// ReasonImpersonationUnknown: RBAC could not be listed.
	ReasonImpersonationUnknown = "ImpersonationCheckNotPermitted"
)

// Requeue intervals of recovery requests.
const (
	// recoveryPendingRequeue re-evaluates a pending request (authorisation
	// and the authority log may change without an event on the request).
	recoveryPendingRequeue = 30 * time.Second
	// impersonationCacheTTL is how long an impersonation reach result is
	// reused.
	impersonationCacheTTL = 5 * time.Minute
)

// RecoveryLog is the part of the fencing authority that recovery requests
// use (implemented by *Authority).
type RecoveryLog interface {
	// RecoveryHistory reads a Provider's recovery history.
	RecoveryHistory(ctx context.Context, providerUID string) (RecoveryHistory, error)
	// RecordRecoveryPolicy records (or returns) the recovery policy in
	// force for a Provider.
	RecordRecoveryPolicy(ctx context.Context, providerUID string, observed RecoveryPolicy, now time.Time) (RecoveryPolicy, error)
}

// RecoveryReconciler evaluates FencingRecoveryRequests (development builds
// with the fencing authority only): it verifies the request, its covered
// Providers, the recovery policy and its continuity in the authority log,
// the request's consumption, and the authorisation and distinctness of the
// requester and each approver, and reports the request Pending, Approved,
// Rejected or Expired. It carries out no action: an approved request stays
// Approved until it expires.
//
// Nothing in a request's status is trusted: every evaluation derives the
// outcome again from the spec, the approvals, SubjectAccessReviews and the
// authority log. Only terminal phases (Rejected, Expired) are kept.
type RecoveryReconciler struct {
	// Client reads requests and approvals (cached) and writes request
	// status.
	Client client.Client
	// APIReader reads Providers, the recovery policy's objects and RBAC
	// uncached.
	APIReader client.Reader
	// SAR asks the API server's authorizer.
	SAR SubjectAccessReviewer
	// Log is the fencing authority's recovery history.
	Log RecoveryLog
	// InstallID is the install's 16-byte id (identity digests).
	InstallID []byte
	// Profile selects the approval count (default standard).
	Profile RecoveryProfile
	// Recorder, when set, records phase changes as Events.
	Recorder eventrecord.EventRecorder
	// Now reads the clock (tests replace it; default time.Now).
	Now func() time.Time

	impersonation impersonationCache
}

// impersonationCache keeps the last impersonation reach result.
type impersonationCache struct {
	mu       sync.Mutex
	at       time.Time
	cond     metav1.Condition
	computed bool
}

// SetupWithManager registers the reconciler: requests (spec changes and
// creation; status writes do not re-trigger) and the approvals that name
// them.
func (r *RecoveryReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.Profile == "" {
		r.Profile = RecoveryProfileStandard
	}
	if r.Profile != RecoveryProfileStandard && r.Profile != RecoveryProfileRegulated {
		return fmt.Errorf("unknown recovery profile %q", r.Profile)
	}
	if len(r.InstallID) != recordIDLen || r.Log == nil || r.SAR == nil || r.APIReader == nil {
		return errors.New("recovery reconciler: an install id, a recovery log, a SubjectAccessReview client and an API reader are required")
	}
	return ctrl.NewControllerManagedBy(mgr).
		Named("fencingrecoveryrequest").
		For(&infrav1alpha1.FencingRecoveryRequest{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(&infrav1alpha1.FencingRecoveryApproval{}, handler.EnqueueRequestsFromMapFunc(approvalToRequest)).
		Complete(r)
}

// approvalToRequest maps an approval to the request it names.
func approvalToRequest(_ context.Context, o client.Object) []reconcile.Request {
	a, ok := o.(*infrav1alpha1.FencingRecoveryApproval)
	if !ok || a.Spec.RequestRef.Name == "" {
		return nil
	}
	return []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: a.Namespace, Name: a.Spec.RequestRef.Name}}}
}

// now reads the clock.
func (r *RecoveryReconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// Reconcile evaluates one request and writes its status when it changed.
func (r *RecoveryReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := ctrl.LoggerFrom(ctx)
	fr := &infrav1alpha1.FencingRecoveryRequest{}
	if err := r.Client.Get(ctx, req.NamespacedName, fr); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if fr.Status.Phase.Terminal() {
		return ctrl.Result{}, nil
	}
	status, requeue := r.Evaluate(ctx, fr)
	if !sameRecoveryStatus(fr.Status, status) {
		old := fr.Status.Phase
		fr.Status = status
		if err := r.Client.Status().Update(ctx, fr); err != nil {
			if apierrors.IsConflict(err) {
				return ctrl.Result{Requeue: true}, nil
			}
			return ctrl.Result{}, fmt.Errorf("update FencingRecoveryRequest %s status: %w", req.NamespacedName, err)
		}
		if old != status.Phase {
			log.Info("fencing recovery request phase changed", "request", req.NamespacedName, "action", fr.Spec.Action,
				"phase", status.Phase)
			if r.Recorder != nil {
				c := meta.FindStatusCondition(status.Conditions, RecoveryConditionApproved)
				reason := ""
				if c != nil {
					reason = c.Reason
				}
				r.Recorder.Eventf(fr, corev1.EventTypeNormal, "Phase"+string(status.Phase), "phase %s (%s)", status.Phase, reason)
			}
		}
	}
	return ctrl.Result{RequeueAfter: requeue}, nil
}

// sameRecoveryStatus compares two statuses, ignoring when approvals and
// conditions were last observed.
func sameRecoveryStatus(a, b infrav1alpha1.FencingRecoveryRequestStatus) bool {
	strip := func(s infrav1alpha1.FencingRecoveryRequestStatus) infrav1alpha1.FencingRecoveryRequestStatus {
		s = *s.DeepCopy()
		for i := range s.Approvals {
			s.Approvals[i].ObservedAt = metav1.Time{}
		}
		for i := range s.Conditions {
			s.Conditions[i].LastTransitionTime = metav1.Time{}
		}
		return s
	}
	return equality.Semantic.DeepEqual(strip(a), strip(b))
}

// evaluation is one request evaluation in progress.
type evaluation struct {
	r      *RecoveryReconciler
	fr     *infrav1alpha1.FencingRecoveryRequest
	now    time.Time
	status infrav1alpha1.FencingRecoveryRequestStatus
}

// finish sets the phase and the Approved condition and returns the status
// and when to evaluate again.
func (e *evaluation) finish(phase infrav1alpha1.FencingRecoveryPhase, reason, msg string) (infrav1alpha1.FencingRecoveryRequestStatus, time.Duration) {
	e.status.Phase = phase
	st := metav1.ConditionFalse
	if phase == infrav1alpha1.PhaseApproved {
		st = metav1.ConditionTrue
	}
	e.setCondition(RecoveryConditionApproved, st, reason, msg)
	if phase.Terminal() {
		return e.status, 0
	}
	until := e.fr.Spec.NotAfter.Sub(e.now)
	if until <= 0 {
		until = time.Second
	}
	if phase == infrav1alpha1.PhaseApproved {
		return e.status, until
	}
	return e.status, min(recoveryPendingRequeue, until)
}

// setCondition sets a condition, keeping its transition time when only the
// message changed.
func (e *evaluation) setCondition(t string, st metav1.ConditionStatus, reason, msg string) {
	meta.SetStatusCondition(&e.status.Conditions, metav1.Condition{Type: t, Status: st, Reason: reason, Message: msg,
		ObservedGeneration: e.fr.Generation, LastTransitionTime: metav1.NewTime(e.now)})
}

// Evaluate derives a request's status. It returns the status and when to
// evaluate again (0: never, the phase is terminal). It writes nothing to the
// API server; it may append a recovery policy record to a covered
// Provider's authority log.
func (r *RecoveryReconciler) Evaluate(ctx context.Context, fr *infrav1alpha1.FencingRecoveryRequest) (infrav1alpha1.FencingRecoveryRequestStatus, time.Duration) {
	e := &evaluation{r: r, fr: fr, now: r.now()}
	e.status = infrav1alpha1.FencingRecoveryRequestStatus{ObservedGeneration: fr.Generation,
		Conditions: slices.Clone(fr.Status.Conditions)}
	e.status.Conditions = slices.DeleteFunc(e.status.Conditions, func(c metav1.Condition) bool {
		return c.Type != RecoveryConditionApproved && c.Type != RecoveryConditionApproverImpersonable
	})
	r.noteImpersonation(ctx, e)

	digest, err := SpecDigest(fr.Spec)
	if err != nil {
		return e.finish(infrav1alpha1.PhaseRejected, ReasonInvalidRequest, err.Error())
	}
	e.status.SpecDigest = digest
	created := fr.CreationTimestamp.Time
	if !e.now.Before(fr.Spec.NotAfter.Time) && !mutationOff(guardRecoveryNotAfter) {
		return e.finish(infrav1alpha1.PhaseExpired, ReasonExpired, "notAfter passed before the request was acted on")
	}
	if !requestLifetimeOK(created, fr.Spec.NotAfter.Time) && !mutationOff(guardRecoveryNotAfter) {
		return e.finish(infrav1alpha1.PhaseRejected, ReasonInvalidRequest, "notAfter must lie after the creation and at most 24h after it")
	}
	if systemIdentity(fr.Spec.Requester) && !mutationOff(guardRecoveryNoSystemIdentity) {
		return e.finish(infrav1alpha1.PhaseRejected, ReasonInvalidRequest, "a system identity may not file a fencing recovery request")
	}
	if err := CheckRecoverySealPolicy(ctx, r.APIReader); err != nil && !mutationOff(guardRecoverySealCheck) {
		return e.finish(infrav1alpha1.PhasePending, ReasonRecoveryPolicyMissing, err.Error())
	}
	providers, final, err := r.coveredProviders(ctx, fr)
	if err != nil {
		if final {
			return e.finish(infrav1alpha1.PhaseRejected, ReasonProviderMismatch, err.Error())
		}
		return e.finish(infrav1alpha1.PhasePending, ReasonProviderMismatch, err.Error())
	}
	for _, p := range providers {
		e.status.ObservedProviderUIDs = append(e.status.ObservedProviderUIDs, p.uid)
	}

	// Policy continuity: the policy in force for every covered Provider,
	// recorded in its authority log; the request must be newer than each.
	observed, err := ObserveRecoveryPolicy(ctx, r.APIReader)
	if err != nil {
		return e.finish(infrav1alpha1.PhasePending, ReasonRecoveryPolicyMissing, err.Error())
	}
	var effective time.Time
	for i, p := range providers {
		pol, err := r.Log.RecordRecoveryPolicy(ctx, p.uid, observed, e.now)
		if err != nil {
			return e.finish(infrav1alpha1.PhasePending, ReasonRecoveryHistoryUnavailable, err.Error())
		}
		if i == 0 {
			e.status.Policy = policyStatus(pol)
		}
		effective = latest(effective, pol.EffectiveSince)
	}
	if !created.After(effective) && !mutationOff(guardRecoveryCreatedAfterPolicy) {
		return e.finish(infrav1alpha1.PhaseRejected, ReasonCreatedBeforePolicy,
			"the request was created at or before the recovery policy in force took force; file it again")
	}
	for _, p := range providers {
		h, err := r.Log.RecoveryHistory(ctx, p.uid)
		if err != nil {
			return e.finish(infrav1alpha1.PhasePending, ReasonRecoveryHistoryUnavailable, err.Error())
		}
		if h.Consumed[string(fr.UID)] && !mutationOff(guardRecoveryConsumedCheck) {
			return e.finish(infrav1alpha1.PhaseRejected, ReasonRequestConsumed, "the authority log records this request as consumed")
		}
	}
	for _, p := range providers {
		ok, err := authorised(ctx, r.SAR, fr.Spec.Requester, string(fr.Spec.Action), p)
		if err != nil {
			return e.finish(infrav1alpha1.PhasePending, ReasonRequesterNotAuthorized, err.Error())
		}
		if !ok {
			return e.finish(infrav1alpha1.PhasePending, ReasonRequesterNotAuthorized,
				fmt.Sprintf("the requester may not %s Provider %s/%s", fr.Spec.Action, p.namespace, p.name))
		}
		if mutationOff(guardRecoverySAREveryProvider) {
			break
		}
	}

	approved, rejected, err := r.approvals(ctx, e, digest, effective, providers)
	if err != nil {
		return e.finish(infrav1alpha1.PhasePending, ReasonAwaitingApprovals, err.Error())
	}
	if rejected != "" && !mutationOff(guardRecoveryRejectFinal) {
		return e.finish(infrav1alpha1.PhaseRejected, ReasonApprovalRejected, "rejected by approval "+rejected)
	}
	need := RequiredApprovers(r.Profile, fr.Spec.Action)
	if approved >= need || mutationOff(guardRecoveryApprovalCount) {
		return e.finish(infrav1alpha1.PhaseApproved, ReasonApproved, fmt.Sprintf("%d of %d approvals", approved, need))
	}
	return e.finish(infrav1alpha1.PhasePending, ReasonAwaitingApprovals, fmt.Sprintf("%d of %d approvals", approved, need))
}

// policyStatus converts a recovery policy for the status.
func policyStatus(p RecoveryPolicy) *infrav1alpha1.RecoveryPolicyStatus {
	out := &infrav1alpha1.RecoveryPolicyStatus{EffectiveSince: metav1.NewTime(p.EffectiveSince)}
	for _, o := range p.Objects {
		out.Objects = append(out.Objects, infrav1alpha1.RecoveryPolicyObjectStatus{Role: o.Role, Name: o.Name, UID: o.UID,
			Generation: o.Generation})
	}
	return out
}

// coveredProviders resolves the target Provider and every additional one,
// uncached: each must exist, carry the uid the request names, and be a
// fencing Provider; none may be named twice. final reports that the request
// can never be acted on (rather than a read failure).
func (r *RecoveryReconciler) coveredProviders(ctx context.Context, fr *infrav1alpha1.FencingRecoveryRequest) ([]coveredProvider, bool, error) {
	want := []coveredProvider{{namespace: fr.Namespace, name: fr.Spec.ProviderRef.Name, uid: fr.Spec.ProviderUID}}
	for _, a := range fr.Spec.AdditionalProviders {
		want = append(want, coveredProvider{namespace: a.Namespace, name: a.Name, uid: a.UID})
	}
	seen := map[string]bool{}
	for _, w := range want {
		key := w.namespace + "/" + w.name
		if seen[key] || seen[w.uid] {
			return nil, true, fmt.Errorf("Provider %s is named twice", key)
		}
		seen[key], seen[w.uid] = true, true
		p := &infrav1beta1.Provider{}
		if err := r.APIReader.Get(ctx, client.ObjectKey{Namespace: w.namespace, Name: w.name}, p); err != nil {
			if apierrors.IsNotFound(err) {
				return nil, true, fmt.Errorf("Provider %s does not exist", key)
			}
			return nil, false, fmt.Errorf("read Provider %s: %w", key, err)
		}
		if string(p.UID) != w.uid && !mutationOff(guardRecoveryProviderUID) {
			return nil, true, fmt.Errorf("Provider %s has another uid than the request names", key)
		}
		if !AppliesTo(p.Spec.Type) {
			return nil, true, fmt.Errorf("Provider %s is not a fencing Provider", key)
		}
	}
	return want, false, nil
}

// approvals evaluates the request's approvals and records each in the
// status. It returns how many count as approvals, and the name of a counted
// rejection (empty if none).
func (r *RecoveryReconciler) approvals(ctx context.Context, e *evaluation, digest string, effective time.Time,
	providers []coveredProvider) (int, string, error) {
	list := &infrav1alpha1.FencingRecoveryApprovalList{}
	if err := r.Client.List(ctx, list, client.InNamespace(e.fr.Namespace)); err != nil {
		return 0, "", fmt.Errorf("list approvals: %w", err)
	}
	items := slices.DeleteFunc(list.Items, func(a infrav1alpha1.FencingRecoveryApproval) bool {
		return a.Spec.RequestRef.Name != e.fr.Name
	})
	sort.Slice(items, func(i, j int) bool {
		if !items[i].CreationTimestamp.Equal(&items[j].CreationTimestamp) {
			return items[i].CreationTimestamp.Before(&items[j].CreationTimestamp)
		}
		return items[i].Name < items[j].Name
	})
	counted := []infrav1alpha1.RecoveryIdentity{e.fr.Spec.Requester}
	approved, rejected := 0, ""
	for i := range items {
		a := &items[i]
		reason, err := r.approvalProblem(ctx, e, a, digest, effective, providers, counted)
		if err != nil {
			return 0, "", err
		}
		st := infrav1alpha1.RecoveryApprovalStatus{Approval: a.Name, Username: a.Spec.Approver.Username,
			Decision: a.Spec.Decision, Counted: reason == "", Reason: reason, ObservedAt: metav1.NewTime(e.now)}
		e.status.Approvals = append(e.status.Approvals, st)
		if reason != "" {
			continue
		}
		counted = append(counted, a.Spec.Approver)
		if a.Spec.Decision == infrav1alpha1.DecisionReject {
			if rejected == "" {
				rejected = a.Name
			}
			continue
		}
		approved++
	}
	return approved, rejected, nil
}

// approvalProblem says why approval a does not count (empty: it counts).
func (r *RecoveryReconciler) approvalProblem(ctx context.Context, e *evaluation, a *infrav1alpha1.FencingRecoveryApproval,
	digest string, effective time.Time, providers []coveredProvider, counted []infrav1alpha1.RecoveryIdentity) (string, error) {
	switch {
	case a.Spec.RequestRef.UID != string(e.fr.UID) && !mutationOff(guardRecoveryApprovalBinding):
		return "the approval names another request uid", nil
	case a.Spec.SpecDigest != digest && !mutationOff(guardRecoveryApprovalBinding):
		return "the approval names another spec digest", nil
	case !a.CreationTimestamp.After(effective) && !mutationOff(guardRecoveryCreatedAfterPolicy):
		return "created at or before the recovery policy in force took force", nil
	case systemIdentity(a.Spec.Approver) && !mutationOff(guardRecoveryNoSystemIdentity):
		return "a system identity may not approve", nil
	case slices.Contains(a.Spec.Approver.Groups, SystemMastersGroup) && !mutationOff(guardRecoveryNoSystemIdentity):
		return "a member of system:masters may not approve", nil
	case r.Profile == RecoveryProfileRegulated:
		return "approver signatures are not verified yet; no approval counts in the regulated profile", nil
	}
	if !mutationOff(guardRecoveryApproverDistinct) {
		for _, c := range counted {
			if samePerson(c, a.Spec.Approver) {
				return "the approver is the requester or has already approved", nil
			}
		}
	}
	for _, p := range providers {
		ok, err := authorised(ctx, r.SAR, a.Spec.Approver, recoveryApproveVerb, p)
		if err != nil {
			return "", err
		}
		if !ok {
			return fmt.Sprintf("the approver may not approve for Provider %s/%s", p.namespace, p.name), nil
		}
		if mutationOff(guardRecoverySAREveryProvider) {
			break
		}
	}
	return "", nil
}

// ConsumedRecord builds the request_consumed record of an approved request
// from its evaluated status: the request uid and spec digest, and the
// approver list with the requester first, each named by an identity digest
// (never a user name). Only counted approvals are listed. It refuses a
// request that is not Approved.
func ConsumedRecord(installID []byte, fr *infrav1alpha1.FencingRecoveryRequest,
	approvals []infrav1alpha1.FencingRecoveryApproval) (ConsumedRequest, error) {
	if fr.Status.Phase != infrav1alpha1.PhaseApproved || fr.Status.SpecDigest == "" {
		return ConsumedRequest{}, errors.New("only an approved request is consumed")
	}
	c := ConsumedRequest{RequestUID: string(fr.UID), SpecDigest: fr.Status.SpecDigest, Approvals: []LogApproval{{
		ApprovalUID: string(fr.UID), ApprovalDigest: fr.Status.SpecDigest,
		IdentityDigest: IdentityDigest(installID, fr.Spec.Requester.Username, fr.Spec.Requester.UID),
	}}}
	countedNames := map[string]bool{}
	for _, s := range fr.Status.Approvals {
		if s.Counted && s.Decision == infrav1alpha1.DecisionApprove {
			countedNames[s.Approval] = true
		}
	}
	for _, a := range approvals {
		if !countedNames[a.Name] {
			continue
		}
		d, err := ApprovalDigest(a.Spec)
		if err != nil {
			return ConsumedRequest{}, err
		}
		c.Approvals = append(c.Approvals, LogApproval{ApprovalUID: string(a.UID), ApprovalDigest: d,
			IdentityDigest: IdentityDigest(installID, a.Spec.Approver.Username, a.Spec.Approver.UID)})
	}
	if err := checkConsumed(c); err != nil {
		return ConsumedRequest{}, err
	}
	return c, nil
}

// joinLimited joins at most n of items.
func joinLimited(items []string, n int) string {
	if len(items) <= n {
		return strings.Join(items, ", ")
	}
	return strings.Join(items[:n], ", ") + fmt.Sprintf(" and %d more", len(items)-n)
}
