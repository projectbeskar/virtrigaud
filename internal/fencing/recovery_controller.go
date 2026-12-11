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
	// action on every covered Provider (final), or the authorisation could
	// not be checked (pending, retried with back-off).
	ReasonRequesterNotAuthorized = "RequesterNotAuthorized"
	// ReasonTooManyRequests: the namespace has more non-final requests
	// than the manager evaluates at once; this one waits.
	ReasonTooManyRequests = "TooManyRequests"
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
// Rejected or Expired. The restore executor and the host action executor,
// when set, carry out approved requests of their actions; any other
// approved request stays Approved until it expires.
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
	// MaxPendingPerNamespace caps the non-final requests of one namespace
	// that are evaluated past the requester's authorisation (and so reach
	// the authority log); the oldest are evaluated, the others wait with
	// reason TooManyRequests (default DefaultMaxPendingRecoveryRequests).
	MaxPendingPerNamespace int
	// Restore, when set, carries out approved authority_restore and
	// site_restore requests
	// (without it an approved request stays Approved until it expires).
	Restore *RestoreExecutor
	// HostActions, when set, carries out approved host action requests
	// (quarantine, fence, jump_approval, reenrol; without it such a request
	// stays Approved until it expires).
	HostActions *HostActionExecutor
	// Reset, when set, carries out approved clock_floor_reset requests in
	// generation batches (without it such a request stays Approved until it
	// expires).
	Reset *ResetExecutor

	impersonation impersonationCache
}

// DefaultMaxPendingRecoveryRequests is the default per-namespace cap on
// non-final recovery requests evaluated past authorisation.
const DefaultMaxPendingRecoveryRequests = 16

// MaxMaxPendingRecoveryRequests bounds MaxPendingPerNamespace.
const MaxMaxPendingRecoveryRequests = 1024

// maxPending is the effective per-namespace cap.
func (r *RecoveryReconciler) maxPending() int {
	if r.MaxPendingPerNamespace <= 0 {
		return DefaultMaxPendingRecoveryRequests
	}
	return r.MaxPendingPerNamespace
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
	if r.MaxPendingPerNamespace < 0 || r.MaxPendingPerNamespace > MaxMaxPendingRecoveryRequests {
		return fmt.Errorf("recovery reconciler: the per-namespace cap %d is outside 1..%d", r.MaxPendingPerNamespace,
			MaxMaxPendingRecoveryRequests)
	}
	if len(r.InstallID) != recordIDLen || r.Log == nil || r.SAR == nil || r.APIReader == nil {
		return errors.New("recovery reconciler: an install id, a recovery log, a SubjectAccessReview client and an API reader are required")
	}
	if r.Restore != nil {
		if err := r.Restore.check(); err != nil {
			return err
		}
	}
	if r.HostActions != nil {
		if err := r.HostActions.check(); err != nil {
			return err
		}
	}
	if r.Reset != nil {
		if err := r.Reset.check(); err != nil {
			return err
		}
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

// Reconcile evaluates one request and writes its status when it changed. A
// transient failure (an authorisation check that could not be made) is
// returned as an error after the status is written, so that the request is
// retried with back-off.
func (r *RecoveryReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := ctrl.LoggerFrom(ctx)
	fr := &infrav1alpha1.FencingRecoveryRequest{}
	if err := r.Client.Get(ctx, req.NamespacedName, fr); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if fr.Status.Phase.Terminal() {
		return ctrl.Result{}, nil
	}
	var ev RecoveryEvaluation
	switch {
	case r.Restore != nil && (fr.Spec.Action == infrav1alpha1.ActionAuthorityRestore || fr.Spec.Action == infrav1alpha1.ActionSiteRestore):
		ev = r.Restore.Run(ctx, r, fr)
	case r.HostActions != nil && HostAction(fr.Spec.Action):
		ev = r.HostActions.Run(ctx, r, fr)
	case r.Reset != nil && fr.Spec.Action == infrav1alpha1.ActionClockFloorReset:
		ev = r.Reset.Run(ctx, r, fr)
	default:
		ev = r.Evaluate(ctx, fr)
	}
	if ev.skipStatus {
		return ctrl.Result{}, ev.Transient
	}
	status := ev.Status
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
	if ev.Transient != nil {
		return ctrl.Result{}, fmt.Errorf("evaluate FencingRecoveryRequest %s: %w", req.NamespacedName, ev.Transient)
	}
	return ctrl.Result{RequeueAfter: ev.RequeueAfter}, nil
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

// RecoveryEvaluation is the outcome of one evaluation of a request, derived
// afresh from the request's spec, its approvals, authorisation checks and
// the authority log, never from its status.
type RecoveryEvaluation struct {
	// Status is the request's status as evaluated.
	Status infrav1alpha1.FencingRecoveryRequestStatus
	// RequeueAfter is when to evaluate again (0: never, the phase is
	// final, or Transient is set).
	RequeueAfter time.Duration
	// Transient is set when a check could not be made; the caller retries
	// with back-off.
	Transient error
	// SpecDigest is the digest of the evaluated spec.
	SpecDigest string
	// Counted are the approvals (decision approve) counted towards the
	// request, in evaluation order.
	Counted []infrav1alpha1.FencingRecoveryApproval
	// skipStatus asks Reconcile to write nothing (a test stopped the
	// restore executor where a crash would).
	skipStatus bool
}

// evalSources are what an evaluation reads the authority log and lists the
// namespace's requests and approvals through.
type evalSources struct {
	// log is the recovery history.
	log RecoveryLog
	// lists lists requests and approvals.
	lists client.Reader
	// resume does not refuse a request already consumed: its own restore
	// ceremony needs its approver list again. Only an evaluation backed by
	// an authority log's evidence of the request's full consumption sets it.
	resume bool
	// certifiedAt, when set, is when an issuer ConfigMap bound to the
	// request was created. When that is at or before the request's
	// notAfter, the passing of notAfter does not expire the request; every
	// other check runs in full.
	certifiedAt time.Time
}

// approvalCutoff reports whether an issuer ConfigMap bound to the request
// was created at or before notAfter (ok), and then the latest creation time
// an approval may have to count: the earlier of notAfter and that
// ConfigMap's creation. Such a ConfigMap keeps the request from expiring,
// so approvals filed later must not keep collecting toward its quorum.
func (s evalSources) approvalCutoff(notAfter time.Time) (time.Time, bool) {
	if s.certifiedAt.IsZero() || s.certifiedAt.After(notAfter) {
		return time.Time{}, false
	}
	return s.certifiedAt, true
}

// evaluation is one request evaluation in progress.
type evaluation struct {
	r         *RecoveryReconciler
	src       evalSources
	fr        *infrav1alpha1.FencingRecoveryRequest
	now       time.Time
	status    infrav1alpha1.FencingRecoveryRequestStatus
	digest    string
	counted   []infrav1alpha1.FencingRecoveryApproval
	transient error
}

// finish sets the phase and the Approved condition and returns the
// evaluation and when to evaluate again.
func (e *evaluation) finish(phase infrav1alpha1.FencingRecoveryPhase, reason, msg string) RecoveryEvaluation {
	e.status.Phase = phase
	st := metav1.ConditionFalse
	if phase == infrav1alpha1.PhaseApproved {
		st = metav1.ConditionTrue
	}
	e.setCondition(RecoveryConditionApproved, st, reason, msg)
	out := RecoveryEvaluation{Status: e.status, SpecDigest: e.digest, Transient: e.transient}
	if phase == infrav1alpha1.PhaseApproved {
		out.Counted = e.counted
	}
	if phase.Terminal() || e.transient != nil {
		return out
	}
	until := e.fr.Spec.NotAfter.Sub(e.now)
	if until <= 0 {
		until = time.Second
	}
	if phase == infrav1alpha1.PhaseApproved {
		out.RequeueAfter = until
	} else {
		out.RequeueAfter = min(recoveryPendingRequeue, until)
	}
	return out
}

// setCondition sets a condition, keeping its transition time when only the
// message changed.
func (e *evaluation) setCondition(t string, st metav1.ConditionStatus, reason, msg string) {
	meta.SetStatusCondition(&e.status.Conditions, metav1.Condition{Type: t, Status: st, Reason: reason, Message: msg,
		ObservedGeneration: e.fr.Generation, LastTransitionTime: metav1.NewTime(e.now)})
}

// Evaluate derives a request's status. It writes nothing to the API server;
// past the requester's authorisation and the per-namespace cap it may append
// a recovery policy record to a covered Provider's authority log. The checks
// run cheapest first, and none reads or writes an authority log before the
// requester is authorised for every covered Provider.
func (r *RecoveryReconciler) Evaluate(ctx context.Context, fr *infrav1alpha1.FencingRecoveryRequest) RecoveryEvaluation {
	return r.evaluateWith(ctx, fr, evalSources{log: r.Log, lists: r.Client})
}

// evaluateWith is Evaluate reading through src.
func (r *RecoveryReconciler) evaluateWith(ctx context.Context, fr *infrav1alpha1.FencingRecoveryRequest, src evalSources) RecoveryEvaluation {
	e := &evaluation{r: r, src: src, fr: fr, now: r.now()}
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
	e.digest = digest
	e.status.SpecDigest = digest
	created := fr.CreationTimestamp.Time
	_, certifiedInTime := src.approvalCutoff(fr.Spec.NotAfter.Time)
	if !src.resume && !certifiedInTime && !e.now.Before(fr.Spec.NotAfter.Time) && !mutationOff(guardRecoveryNotAfter) {
		return e.finish(infrav1alpha1.PhaseExpired, ReasonExpired, "notAfter passed before the request was acted on")
	}
	if !src.resume && !requestLifetimeOK(created, fr.Spec.NotAfter.Time) && !mutationOff(guardRecoveryNotAfter) {
		return e.finish(infrav1alpha1.PhaseRejected, ReasonInvalidRequest, "notAfter must lie after the creation and at most 24h after it")
	}
	if systemIdentity(fr.Spec.Requester) && !mutationOff(guardRecoveryNoSystemIdentity) {
		return e.finish(infrav1alpha1.PhaseRejected, ReasonInvalidRequest, "a system identity may not file a fencing recovery request")
	}
	seal, err := CheckRecoverySealPolicy(ctx, r.APIReader)
	if err != nil && !mutationOff(guardRecoverySealCheck) {
		return e.finish(infrav1alpha1.PhasePending, ReasonRecoveryPolicyMissing, err.Error())
	}
	crds, err := CheckRecoveryCRDs(ctx, r.APIReader)
	if err != nil {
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

	// The requester first: no authority log is read or written for a
	// request its requester may not file.
	for _, p := range providers {
		if src.resume {
			break // a certified ceremony completes: the requester is not asked again
		}
		ok, err := authorised(ctx, r.SAR, fr.Spec.Requester, string(fr.Spec.Action), p)
		if err != nil {
			e.transient = err
			return e.finish(infrav1alpha1.PhasePending, ReasonRequesterNotAuthorized,
				"the requester's authorisation could not be checked; retrying")
		}
		if !ok {
			phase := infrav1alpha1.PhaseRejected
			if mutationOff(guardRecoveryRequesterDeniedFinal) {
				phase = infrav1alpha1.PhasePending
			}
			return e.finish(phase, ReasonRequesterNotAuthorized,
				fmt.Sprintf("the requester may not %s Provider %s/%s", fr.Spec.Action, p.namespace, p.name))
		}
		if mutationOff(guardRecoverySAREveryProvider) {
			break
		}
	}
	if over, err := r.overCap(ctx, src.lists, fr); err != nil {
		e.transient = err
		return e.finish(infrav1alpha1.PhasePending, ReasonTooManyRequests, "the namespace's requests could not be listed; retrying")
	} else if over && !mutationOff(guardRecoveryPendingCap) {
		return e.finish(infrav1alpha1.PhasePending, ReasonTooManyRequests,
			fmt.Sprintf("more than %d non-final requests in this namespace; older ones are evaluated first", r.maxPending()))
	}

	// Policy continuity: the policy in force for every covered Provider,
	// recorded in its authority log; the request must be newer than each.
	// The seal policy and binding recorded must be the ones checked above.
	observed, err := ObserveRecoveryPolicy(ctx, r.APIReader)
	if err != nil {
		return e.finish(infrav1alpha1.PhasePending, ReasonRecoveryPolicyMissing, err.Error())
	}
	if !seal.sameAs(observed.Policy) && !mutationOff(guardRecoverySealSameObjects) {
		return e.finish(infrav1alpha1.PhasePending, ReasonRecoveryPolicyMissing,
			"the seal policy or its binding changed while it was being read")
	}
	if !sameCRDs(crds, observed.Policy) && !mutationOff(guardRecoveryCRDShape) {
		return e.finish(infrav1alpha1.PhasePending, ReasonRecoveryPolicyMissing,
			"a recovery CRD changed while it was being read")
	}
	effective := observed.APIServiceWrittenAt
	for i, p := range providers {
		pol, err := src.log.RecordRecoveryPolicy(ctx, p.uid, observed.Policy, e.now)
		if err != nil {
			return e.finish(infrav1alpha1.PhasePending, ReasonRecoveryHistoryUnavailable, err.Error())
		}
		if i == 0 {
			e.status.Policy = policyStatus(pol)
		}
		effective = latest(effective, pol.EffectiveSince)
	}
	if !src.resume && !created.After(effective) && !mutationOff(guardRecoveryCreatedAfterPolicy) {
		return e.finish(infrav1alpha1.PhaseRejected, ReasonCreatedBeforePolicy,
			"the request was created at or before the recovery policy in force took force; file it again")
	}
	for _, p := range providers {
		h, err := src.log.RecoveryHistory(ctx, p.uid)
		if err != nil {
			return e.finish(infrav1alpha1.PhasePending, ReasonRecoveryHistoryUnavailable, err.Error())
		}
		if h.Consumed[string(fr.UID)] && !src.resume && !mutationOff(guardRecoveryConsumedCheck) {
			return e.finish(infrav1alpha1.PhaseRejected, ReasonRequestConsumed, "the authority log records this request as consumed")
		}
	}

	approved, rejected, err := r.approvals(ctx, e, digest, effective, providers)
	if err != nil {
		e.transient = err
		return e.finish(infrav1alpha1.PhasePending, ReasonAwaitingApprovals, "the approvals could not be evaluated; retrying")
	}
	if rejected != "" && !mutationOff(guardRecoveryRejectFinal) {
		return e.finish(infrav1alpha1.PhaseRejected, ReasonApprovalRejected, "rejected by approval "+rejected)
	}
	need := RequiredApprovers(r.Profile, fr.Spec.Action)
	if src.resume {
		// A certified ceremony completes with the approvals that still
		// bind the request: its approver list names at least one.
		need = 1
	}
	if approved >= need || mutationOff(guardRecoveryApprovalCount) {
		return e.finish(infrav1alpha1.PhaseApproved, ReasonApproved, fmt.Sprintf("%d of %d approvals", approved, need))
	}
	return e.finish(infrav1alpha1.PhasePending, ReasonAwaitingApprovals, fmt.Sprintf("%d of %d approvals", approved, need))
}

// overCap reports whether fr is beyond the per-namespace cap: among the
// namespace's non-final requests (as their status says; a status that
// lies only delays requests, it never approves one), ordered by creation,
// fr is not among the first MaxPendingPerNamespace.
func (r *RecoveryReconciler) overCap(ctx context.Context, lists client.Reader, fr *infrav1alpha1.FencingRecoveryRequest) (bool, error) {
	list := &infrav1alpha1.FencingRecoveryRequestList{}
	if err := lists.List(ctx, list, client.InNamespace(fr.Namespace)); err != nil {
		return false, fmt.Errorf("list requests: %w", err)
	}
	open := slices.DeleteFunc(list.Items, func(o infrav1alpha1.FencingRecoveryRequest) bool {
		return o.Status.Phase.Terminal() && o.UID != fr.UID
	})
	sort.Slice(open, func(i, j int) bool {
		if !open[i].CreationTimestamp.Equal(&open[j].CreationTimestamp) {
			return open[i].CreationTimestamp.Before(&open[j].CreationTimestamp)
		}
		return open[i].Name < open[j].Name
	})
	for i, o := range open {
		if o.UID == fr.UID {
			return i >= r.maxPending(), nil
		}
	}
	return false, nil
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
	if err := e.src.lists.List(ctx, list, client.InNamespace(e.fr.Namespace)); err != nil {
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
		e.counted = append(e.counted, *a.DeepCopy())
		approved++
	}
	return approved, rejected, nil
}

// approvedTooLate reports whether approval a was created after the cutoff
// an issuer ConfigMap bound to the request sets (see approvalCutoff).
func approvedTooLate(e *evaluation, a *infrav1alpha1.FencingRecoveryApproval) bool {
	cutoff, ok := e.src.approvalCutoff(e.fr.Spec.NotAfter.Time)
	return ok && a.CreationTimestamp.After(cutoff)
}

// approvalProblem says why approval a does not count (empty: it counts).
func (r *RecoveryReconciler) approvalProblem(ctx context.Context, e *evaluation, a *infrav1alpha1.FencingRecoveryApproval,
	digest string, effective time.Time, providers []coveredProvider, counted []infrav1alpha1.RecoveryIdentity) (string, error) {
	switch {
	case a.DeletionTimestamp != nil && !mutationOff(guardRecoveryApprovalNotDeleting):
		return "the approval is being deleted", nil
	case a.Spec.RequestRef.UID != string(e.fr.UID) && !mutationOff(guardRecoveryApprovalBinding):
		return "the approval names another request uid", nil
	case a.Spec.SpecDigest != digest && !mutationOff(guardRecoveryApprovalBinding):
		return "the approval names another spec digest", nil
	case approvedTooLate(e, a) && !mutationOff(guardExecApprovalBeforeCutoff):
		return "created after the request's notAfter or after its issuer ConfigMap", nil
	case !e.src.resume && !a.CreationTimestamp.After(effective) && !mutationOff(guardRecoveryCreatedAfterPolicy):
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
		if e.src.resume {
			break // a certified ceremony completes: approvers are not asked again
		}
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
// from ev, a fresh evaluation of fr (never from fr's status): the request
// uid, the spec digest recomputed from fr's spec (it must equal the one ev
// evaluated), and the approver list with the requester first and then the
// approvals ev counted, each named by an identity digest (never a user
// name). It refuses an evaluation that is not Approved.
func ConsumedRecord(installID []byte, fr *infrav1alpha1.FencingRecoveryRequest, ev RecoveryEvaluation) (ConsumedRequest, error) {
	phase, digest, counted := ev.Status.Phase, ev.SpecDigest, ev.Counted
	if mutationOff(guardConsumedRecordFresh) {
		// The mutant trusts what the request's status claims.
		phase, digest = fr.Status.Phase, fr.Status.SpecDigest
	}
	if phase != infrav1alpha1.PhaseApproved || len(counted) == 0 && !mutationOff(guardConsumedRecordFresh) {
		return ConsumedRequest{}, errors.New("only a request a fresh evaluation approved is consumed")
	}
	recomputed, err := SpecDigest(fr.Spec)
	if err != nil {
		return ConsumedRequest{}, err
	}
	if recomputed != digest && !mutationOff(guardConsumedRecordFresh) {
		return ConsumedRequest{}, errors.New("the evaluation is of another spec")
	}
	c := ConsumedRequest{RequestUID: string(fr.UID), SpecDigest: recomputed, Approvals: []LogApproval{{
		ApprovalUID: string(fr.UID), ApprovalDigest: recomputed,
		IdentityDigest: IdentityDigest(installID, fr.Spec.Requester.Username, fr.Spec.Requester.UID),
	}}}
	for _, a := range counted {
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
