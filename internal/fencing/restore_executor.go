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
	"crypto/x509"
	"errors"
	"fmt"
	"slices"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	infrav1alpha1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1alpha1"
)

// The authority restore executor carries out an approved authority_restore
// request, install-wide (development builds only). In order:
//
//  1. Verify: every fencing Provider's log is surveyed over every object
//     version. A covered (restored) Provider's head is verified current
//     when it is the floor record's applied position (or, for a jammed log,
//     the last valid record, with no valid version after it); a supplied
//     record is verified but never makes a head current. Every other
//     fencing Provider must not be held for an authority log reason.
//  2. Consume: the request is consumed (request_consumed) in every restored
//     log that reads, after the uncached reads and the locked evaluation
//     (restore_consume.go); the restored Providers are held from here on.
//  3. Propose: generation g, one above every generation known, with the
//     margin unless every restored head is verified current; the request
//     waits for the ceremony principal (AwaitingIssuer).
//  4. Certify: the issuer ConfigMap of g is verified (anchor, profile,
//     name, the request it is bound to, custody's key for g, no other
//     certificate of g), and issuer_certified is appended to every log that
//     reads. A g already certified for the request is reused, never
//     allocated twice.
//  5. Open: each restored log gets incarnation g (a restore record and a
//     checkpoint; past a jam when it is jammed but consistent, or when an
//     old incarnation holds a tail), every other log a generation advance.
//  6. Replay: every revoked enrolment the restored logs name, in any
//     version, is retired.
//  7. Move: the floor records, then the Lease (generation, the restored
//     epochs, a fresh term nonce), then the missing initialised markers.
//  8. Delegate: the grant key moves to g; the restored Providers leave the
//     ceremony hold.
//  9. Gate: every floor record carries the ceremony time, so operation
//     markers older than the ceremony are never retired as unknown.
//
// Then the request is Completed; every host of every fencing Provider waits
// to be attested at g, which the GenerationDriver carries on as its own task
// (GenerationAttestation; the Host condition AwaitingGenerationAttestation
// and the request's status.hosts show the progress).
//
// Every step is idempotent and lands in the authority log or the authority
// objects before the status, so a manager that stops anywhere resumes from
// the log: nothing in the request's status is trusted.

// RestoreCustody is the signing custody the executor moves to a new
// generation (the custody signer).
type RestoreCustody interface {
	// IssuerCertificate returns the custody's issuer certificate of
	// generation g, loading it when the custody does not hold it yet.
	IssuerCertificate(ctx context.Context, g uint64) (*x509.Certificate, error)
	// PrepareRecordGeneration lets the ceremony's own records (restore
	// records, their checkpoints, generation advances) be signed by
	// generation g's issuer while every other record stays at the current
	// record generation.
	PrepareRecordGeneration(ctx context.Context, g uint64) error
	// UseRecordGeneration makes authority log records signed by
	// generation g's issuer.
	UseRecordGeneration(ctx context.Context, g uint64) error
	// UseGrantGeneration delegates a grant key under generation g's issuer
	// and discards the old one.
	UseGrantGeneration(ctx context.Context, g uint64) error
}

// HostEvidence reports what hosts proved about a Provider's epoch counters.
type HostEvidence interface {
	// HighestAckedCounter is the highest epoch counter a verified answer of
	// any host of the Provider acknowledged (0: none).
	HighestAckedCounter(ctx context.Context, providerUID string) (uint64, error)
}

// CeremonyHost is one host of a fencing Provider after a restore ceremony.
type CeremonyHost struct {
	// Provider is the host's Provider.
	Provider ProviderRef
	// Namespace and Name locate the Host.
	Namespace, Name string
	// Restored reports that the request covered the host's Provider.
	Restored bool
	// Excluded reports that the request excludes the host.
	Excluded bool
}

// CeremonyOutcome is a completed restore ceremony, for the per-host
// attestation at the new generation that follows it.
type CeremonyOutcome struct {
	// RequestUID is the request's uid.
	RequestUID string
	// RequestNamespace and RequestName locate the request (its status
	// lists the hosts' progress).
	RequestNamespace, RequestName string
	// Generation is the new authority generation.
	Generation uint64
	// VerifiedCurrent reports that no margin was taken.
	VerifiedCurrent bool
	// Records maps each fencing Provider's uid to the position of its
	// ceremony record: the restore record of a restored Provider, the
	// generation advance of every other.
	Records map[string]LogPosition
	// Hosts are the hosts of every fencing Provider.
	Hosts []CeremonyHost
}

// GenerationAttestation re-attests every host at a new authority generation
// after a restore ceremony completed (GenerationDriver).
type GenerationAttestation interface {
	// Begin starts the attestation of o's hosts at o.Generation. It must
	// not block; it is called again (idempotently) when the completion is
	// evaluated again.
	Begin(ctx context.Context, o CeremonyOutcome) error
}

// restorePoint names a point of the executor at which a test may stop it.
type restorePoint int

// The executor's stop points, in order.
const (
	pointAfterConsume restorePoint = iota + 1
	pointAfterPropose
	pointAfterCertify
	pointAfterOpen
	pointAfterAdvance
	pointAfterReplay
	pointAfterFloors
	pointAfterLease
	pointAfterMarkers
	pointAfterGrant
)

// errRestoreStopped is returned by a test hook to stop the executor at a
// point, as a crash would (nothing more is written, not even the status).
var errRestoreStopped = errors.New("restore stopped by a test hook")

// RestoreExecutor carries out approved authority_restore and site_restore
// requests (see the
// package comment above). The RecoveryReconciler runs it for every
// authority_restore and site_restore request when it is set.
type RestoreExecutor struct {
	// Authority is the fencing authority.
	Authority *Authority
	// Surveyor surveys the authority log (the ObjectLog).
	Surveyor LogSurveyor
	// Custody is the signing custody.
	Custody RestoreCustody
	// Issuers verifies issuer certificates of the install.
	Issuers IssuerVerifier
	// HostEvidence, when set, reports the hosts' acknowledged counters;
	// they raise the new generation and the counter floors.
	HostEvidence HostEvidence
	// RetireEnrolments retires the enrolments ids name on every Host of
	// Provider p (by id, never touching a Host's spec). Required.
	RetireEnrolments func(ctx context.Context, p ProviderRef, ids []string) error
	// Attestation, when set, is told of every completed ceremony.
	Attestation GenerationAttestation
	// Providers, when set, lists the fencing Providers of the install
	// (default: every Provider of a fencing type in the cluster).
	Providers func(ctx context.Context) ([]ProviderRef, error)
	// SettleInterval replaces APIServiceSettleInterval when not 0 (tests).
	SettleInterval time.Duration
	// Now is the wall clock (default time.Now); Monotonic the clock of
	// the settle interval (default time.Now, which carries a monotonic
	// reading).
	Now       func() time.Time
	Monotonic func() time.Time

	seen apiServiceSeen
	// hook, when set (tests), is called at each restorePoint; an error
	// stops the executor there.
	hook func(restorePoint) error
}

// clock is the wall clock.
func (x *RestoreExecutor) clock() time.Time {
	if x.Now != nil {
		return x.Now()
	}
	return time.Now()
}

// monotonic is the settle interval's clock.
func (x *RestoreExecutor) monotonic() time.Time {
	if x.Monotonic != nil {
		return x.Monotonic()
	}
	return time.Now()
}

// settleInterval is the effective settle interval.
func (x *RestoreExecutor) settleInterval() time.Duration {
	if x.SettleInterval > 0 {
		return x.SettleInterval
	}
	return APIServiceSettleInterval
}

// stop runs the test hook at p.
func (x *RestoreExecutor) stop(p restorePoint) error {
	if x.hook == nil {
		return nil
	}
	if err := x.hook(p); err != nil {
		return fmt.Errorf("%w: %w", errRestoreStopped, err)
	}
	return nil
}

// check refuses an incomplete executor.
func (x *RestoreExecutor) check() error {
	if x.Authority == nil || x.Surveyor == nil || x.Custody == nil || x.RetireEnrolments == nil || x.Issuers.TrustDomain == "" ||
		len(x.Issuers.Anchors) == 0 {
		return errors.New("restore executor: an authority, a log surveyor, a custody, an enrolment retirement and the issuer " +
			"verifier are required")
	}
	return nil
}

// Execution condition and reasons of a restore request.
const (
	// RecoveryConditionExecution reports where the manager stands in
	// carrying out an approved authority restore.
	RecoveryConditionExecution = "Execution"
	// ReasonPreconditionFailed: an approved request cannot be consumed now.
	ReasonPreconditionFailed = "PreconditionFailed"
	// ReasonAPIServiceSettling: the APIService version is too recent.
	ReasonAPIServiceSettling = "APIServiceSettling"
	// ReasonAwaitingIssuer: the proposed generation's issuer is not
	// certified yet.
	ReasonAwaitingIssuer = "AwaitingIssuerCertification"
	// ReasonExecuting: a step is in progress or is retried.
	ReasonExecuting = "Executing"
	// ReasonExecutionFailed: the ceremony cannot complete.
	ReasonExecutionFailed = "ExecutionFailed"
	// ReasonCompleted: the ceremony completed.
	ReasonCompleted = "Completed"
)

// restoreRequeue is how soon a restore request in progress is evaluated
// again.
const restoreRequeue = 30 * time.Second

// restoreRun is one run of the executor over a request.
type restoreRun struct {
	x  *RestoreExecutor
	r  *RecoveryReconciler
	fr *infrav1alpha1.FencingRecoveryRequest
	st infrav1alpha1.FencingRecoveryRequestStatus
}

// out is the evaluation of the run: phase, the Execution condition, and
// when to look again (0: never).
func (rr *restoreRun) out(phase infrav1alpha1.FencingRecoveryPhase, cs metav1.ConditionStatus, reason, msg string,
	requeue time.Duration) RecoveryEvaluation {
	rr.st.Phase = phase
	meta.SetStatusCondition(&rr.st.Conditions, metav1.Condition{Type: RecoveryConditionExecution, Status: cs, Reason: reason,
		Message: msg, ObservedGeneration: rr.fr.Generation, LastTransitionTime: metav1.NewTime(rr.x.clock())})
	if rr.st.Execution != nil {
		rr.st.Execution.Message = msg
	}
	return RecoveryEvaluation{Status: rr.st, RequeueAfter: requeue}
}

// transient is an evaluation that keeps phase and retries with back-off
// (or, for a test hook's stop, writes nothing).
func (rr *restoreRun) transient(phase infrav1alpha1.FencingRecoveryPhase, err error) RecoveryEvaluation {
	if errors.Is(err, errRestoreStopped) {
		return RecoveryEvaluation{Transient: err, skipStatus: true}
	}
	ev := rr.out(phase, metav1.ConditionFalse, ReasonExecuting, err.Error(), 0)
	ev.Transient = err
	return ev
}

// fail ends the request as Failed and releases the ceremony hold.
func (rr *restoreRun) fail(err error) RecoveryEvaluation {
	rr.x.Authority.releaseCeremony(string(rr.fr.UID))
	return rr.out(infrav1alpha1.PhaseFailed, metav1.ConditionFalse, ReasonExecutionFailed, err.Error(), 0)
}

// step records s as the last step completed.
func (rr *restoreRun) step(s infrav1alpha1.RecoveryExecutionStep) {
	if rr.st.Execution == nil {
		rr.st.Execution = &infrav1alpha1.RecoveryExecutionStatus{}
	}
	rr.st.Execution.Step = s
}

// action is the restore action the run's request names, as records name it
// (CauseAuthorityRestore, or CauseSiteRestore for a site restore, whose
// record also puts every host of the restored Providers into restored mode).
func (rr *restoreRun) action() string {
	if rr.fr.Spec.Action == infrav1alpha1.ActionSiteRestore && !mutationOff(guardSiteRestoreRecorded) {
		return CauseSiteRestore
	}
	return CauseAuthorityRestore
}

// Run carries the authority_restore or site_restore request fr as far as it
// can now and
// returns its evaluated status.
func (x *RestoreExecutor) Run(ctx context.Context, r *RecoveryReconciler, fr *infrav1alpha1.FencingRecoveryRequest) RecoveryEvaluation {
	digest, err := SpecDigest(fr.Spec)
	if err != nil {
		return r.Evaluate(ctx, fr)
	}
	x.noteAPIService(ctx, r.APIReader)
	rr := &restoreRun{x: x, r: r, fr: fr}
	w, err := x.observe(ctx, r, fr, digest)
	if err != nil {
		rr.st = *fr.Status.DeepCopy()
		phase := fr.Status.Phase
		if phase == "" {
			phase = infrav1alpha1.PhasePending
		}
		return rr.transient(phase, err)
	}
	// Only an authority log's evidence (the request's consumed record, a
	// restore record of it, or its issuer certification) lets the ceremony
	// resume with the relaxed evaluation. An issuer ConfigMap bound to the
	// request is not such evidence: anyone in the ceremony group can create
	// one. It only keeps the request from expiring when it was created by
	// notAfter (on an install whose restored logs are all jammed, no log
	// takes a record before the new incarnations open); the request is
	// evaluated and its preconditions checked in full, every time.
	consumed := w.consumedEvidence()
	var certifiedAt time.Time
	if !consumed {
		names, err := x.issuerConfigMaps(ctx, r.APIReader)
		if err != nil {
			rr.st = *fr.Status.DeepCopy()
			return rr.transient(infrav1alpha1.PhaseApproved, err)
		}
		for g, ic := range names.verified {
			if !names.atNow[g] || ic.RequestUID != string(fr.UID) || ic.SpecDigest != digest {
				continue
			}
			if mutationOff(guardExecResumeNeedsLogEvidence) {
				consumed = true
			}
			if !ic.Created.IsZero() && (certifiedAt.IsZero() || ic.Created.Before(certifiedAt)) {
				certifiedAt = ic.Created
			}
		}
	}
	if !consumed {
		ev := r.evaluateWith(ctx, fr, evalSources{log: restoreLog{a: x.Authority, w: w}, lists: r.Client, certifiedAt: certifiedAt})
		if ev.Status.Phase.Terminal() {
			// A hold this process placed for the request (a consumption
			// that left no record in a jammed log) ends with it.
			x.Authority.releaseCeremony(string(fr.UID))
		}
		if ev.Status.Phase != infrav1alpha1.PhaseApproved || ev.Transient != nil {
			return ev
		}
		rr.st = ev.Status
		if reason, final := x.preconditions(ctx, r, w, fr); reason != "" {
			if final {
				return rr.out(infrav1alpha1.PhaseRejected, metav1.ConditionFalse, ReasonPreconditionFailed, reason, 0)
			}
			return rr.out(infrav1alpha1.PhaseApproved, metav1.ConditionFalse, ReasonPreconditionFailed, reason, restoreRequeue)
		}
		co, err := x.consume(ctx, r, fr, w, true, false, certifiedAt)
		switch {
		case err != nil:
			return rr.transient(infrav1alpha1.PhaseApproved, err)
		case co.settle > 0:
			return rr.out(infrav1alpha1.PhaseApproved, metav1.ConditionFalse, ReasonAPIServiceSettling,
				"waiting for the v1alpha1 APIService to stay unchanged for the settle interval", co.settle)
		case co.record == nil:
			return co.ev
		}
		rr.st = co.ev.Status
		if err := x.stop(pointAfterConsume); err != nil {
			return rr.transient(infrav1alpha1.PhaseApproved, err)
		}
		if w, err = x.observe(ctx, r, fr, digest); err != nil {
			return rr.transient(infrav1alpha1.PhaseAwaitingIssuer, err)
		}
		return rr.advance(ctx, w, co.record)
	}
	rr.st = *fr.Status.DeepCopy()
	rr.st.ObservedGeneration, rr.st.SpecDigest = fr.Generation, digest
	return rr.advance(ctx, w, nil)
}

// preconditions says why an approved request cannot be consumed now (""
// when it can); final when it never can.
func (x *RestoreExecutor) preconditions(ctx context.Context, r *RecoveryReconciler, w *restoreWorld,
	fr *infrav1alpha1.FencingRecoveryRequest) (string, bool) {
	if other, err := x.otherCeremony(ctx, r, w); err != nil {
		return err.Error(), false
	} else if other != "" && !mutationOff(guardExecOneCeremony) {
		return "the restore ceremony of request " + other + " is in progress; one ceremony runs at a time", false
	}
	if b, ok := w.openBatch(); ok && !mutationOff(guardRestoreNoOpenBatch) {
		return fmt.Sprintf("generation batch %d (%s) is open; one ceremony runs at a time", b.Generation, b.Cause), false
	}
	for _, p := range w.others {
		if why := x.otherHealthy(w, p); why != "" && !mutationOff(guardExecOthersHealthy) {
			return fmt.Sprintf("fencing Provider %s/%s is held for an authority log reason (%s) and the request does not cover it; "+
				"file a request that covers it", p.Namespace, p.Name, why), false
		}
	}
	for _, p := range w.restored {
		s := w.surveys[p.UID]
		if s.Retired {
			return fmt.Sprintf("Provider %s/%s is retired in its authority log and is never restored", p.Namespace, p.Name), true
		}
		if s.Jam == nil && len(w.floors[p.UID].pending) > 0 {
			return fmt.Sprintf("Provider %s/%s has revocations queued in its floor record that its log does not hold yet",
				p.Namespace, p.Name), false
		}
		if len(s.Records) == 0 {
			return fmt.Sprintf("Provider %s/%s's authority log was never initialised", p.Namespace, p.Name), false
		}
	}
	pl, err := x.plan(ctx, r.APIReader, w, fr)
	if err != nil {
		return err.Error(), errors.Is(err, errRestoreFinal)
	}
	var unverified []string
	for _, p := range w.restored {
		if v := pl.verdicts[p.UID]; !v.current {
			unverified = append(unverified, fmt.Sprintf("%s/%s: %s", p.Namespace, p.Name, v.reason))
		}
	}
	params := fr.Spec.Parameters
	ack := params != nil && params.AuthorityRestore != nil && params.AuthorityRestore.AcknowledgeUnverifiedHead
	if len(unverified) > 0 && !ack && !mutationOff(guardExecUnverifiedAcknowledged) {
		return "a restored log head is not verified current (" + joinLimited(unverified, 4) + "); the generation margin would be " +
			"taken, which the request does not acknowledge (parameters.authorityRestore.acknowledgeUnverifiedHead)", false
	}
	if params != nil && params.AuthorityRestore != nil && params.AuthorityRestore.ExpectedHead != nil {
		eh := params.AuthorityRestore.ExpectedHead
		h := pl.verdicts[w.restored[0].UID].head
		if uint64(eh.Incarnation) != h.Position.Incarnation || uint64(eh.Seq) != h.Position.Seq || eh.Digest != h.Digest { // #nosec G115 -- validated positive
			return fmt.Sprintf("the target Provider's log head is %d/%d (%s), not the expected head", h.Position.Incarnation,
				h.Position.Seq, h.Digest), false
		}
	}
	return "", false
}

// otherCeremony names another request whose restore ceremony is in progress
// ("" when none): one that holds a Provider in this process, or one the logs
// show consumed or certified for without a restore record of it, while the
// request still exists and is not final.
func (x *RestoreExecutor) otherCeremony(ctx context.Context, r *RecoveryReconciler, w *restoreWorld) (string, error) {
	return x.otherCeremonyWhere(ctx, r, w, nil)
}

// otherCeremonyWhere is otherCeremony counting, among the requests the logs
// show consumed or certified for, only those keep accepts (nil: all).
func (x *RestoreExecutor) otherCeremonyWhere(ctx context.Context, r *RecoveryReconciler, w *restoreWorld,
	keep func(*infrav1alpha1.FencingRecoveryRequest) bool) (string, error) {
	for _, p := range w.all() {
		for _, h := range x.Authority.ceremonyHolders(p.UID) {
			if h != w.uid {
				return h, nil
			}
		}
	}
	candidates := map[string]bool{}
	restored := map[string]bool{}
	for _, p := range w.all() {
		s := w.surveys[p.UID]
		for u := range s.Consumed {
			candidates[u] = true
		}
		for _, c := range s.Certified {
			candidates[c.CauseRequestUID] = true
		}
		for u := range s.Restored {
			restored[u] = true
		}
	}
	delete(candidates, w.uid)
	for u := range restored {
		delete(candidates, u)
	}
	if len(candidates) == 0 {
		return "", nil
	}
	list := &infrav1alpha1.FencingRecoveryRequestList{}
	if err := r.APIReader.List(ctx, list); err != nil {
		return "", fmt.Errorf("list the recovery requests: %w", err)
	}
	for i := range list.Items {
		o := &list.Items[i]
		if candidates[string(o.UID)] && !o.Status.Phase.Terminal() && (keep == nil || keep(o)) {
			return string(o.UID), nil
		}
	}
	return "", nil
}

// consumedFromLogs is the request_consumed record of the request in a
// restored log, when one is still readable.
func consumedFromLogs(w *restoreWorld) *ConsumedRequest {
	for _, p := range w.restored {
		for _, r := range w.surveys[p.UID].Records {
			if r.Kind == LogRecordRequestConsumed && r.Consumed != nil && r.Consumed.RequestUID == w.uid {
				c := *r.Consumed
				c.Approvals = slices.Clone(r.Consumed.Approvals)
				return &c
			}
		}
	}
	return nil
}

// advance carries a consumed request from the proposal on.
func (rr *restoreRun) advance(ctx context.Context, w *restoreWorld, consumed *ConsumedRequest) RecoveryEvaluation {
	x, fr := rr.x, rr.fr
	uids := make([]string, 0, len(w.restored))
	for _, p := range w.restored {
		uids = append(uids, p.UID)
	}
	x.Authority.holdCeremony(uids, w.uid)
	rr.st.ObservedProviderUIDs = uids
	rr.step(infrav1alpha1.StepConsumed)

	// Propose.
	pl, err := x.plan(ctx, rr.r.APIReader, w, fr)
	if err != nil {
		if errors.Is(err, errRestoreFinal) {
			return rr.fail(err)
		}
		return rr.transient(infrav1alpha1.PhaseAwaitingIssuer, err)
	}
	g := pl.g
	rr.st.Generation = pl.status(w, pl.own)
	if err := x.stop(pointAfterPropose); err != nil {
		return rr.transient(infrav1alpha1.PhaseAwaitingIssuer, err)
	}

	// Certify.
	cert, done, ev := rr.certify(ctx, w, pl)
	if !done {
		return ev
	}
	rr.st.Generation = pl.status(w, &cert)
	rr.step(infrav1alpha1.StepCertified)
	if err := x.stop(pointAfterCertify); err != nil {
		return rr.transient(infrav1alpha1.PhaseExecuting, err)
	}

	// Open the new incarnations and advance every other log.
	if ev, ok := rr.open(ctx, w, pl, cert, consumed); !ok {
		return ev
	}
	if w, err = x.observe(ctx, rr.r, fr, w.digest); err != nil {
		return rr.transient(infrav1alpha1.PhaseExecuting, err)
	}
	rr.step(infrav1alpha1.StepIncarnationsOpened)

	// Replay the authority history.
	if err := x.replayHistory(ctx, w); err != nil {
		return rr.transient(infrav1alpha1.PhaseExecuting, err)
	}
	rr.step(infrav1alpha1.StepHistoryReplayed)
	if err := x.stop(pointAfterReplay); err != nil {
		return rr.transient(infrav1alpha1.PhaseExecuting, err)
	}

	// Move the authority objects, then the authority itself and its
	// record signing.
	if err := x.moveAuthority(ctx, w, g); err != nil {
		return rr.transient(infrav1alpha1.PhaseExecuting, err)
	}
	x.Authority.setGeneration(g)
	if err := x.Custody.UseRecordGeneration(ctx, g); err != nil {
		return rr.transient(infrav1alpha1.PhaseExecuting, fmt.Errorf("sign records at generation %d: %w", g, err))
	}
	rr.step(infrav1alpha1.StepAuthorityMoved)
	if err := x.stop(pointAfterMarkers); err != nil {
		return rr.transient(infrav1alpha1.PhaseExecuting, err)
	}

	// Delegate the grant key: the covered Providers leave the hold.
	if err := x.Custody.UseGrantGeneration(ctx, g); err != nil {
		return rr.transient(infrav1alpha1.PhaseExecuting, fmt.Errorf("delegate a grant key under generation %d: %w", g, err))
	}
	x.Authority.releaseCeremony(w.uid)
	rr.step(infrav1alpha1.StepGrantKeyDelegated)
	if err := x.stop(pointAfterGrant); err != nil {
		return rr.transient(infrav1alpha1.PhaseExecuting, err)
	}

	// Gate the operation markers older than the ceremony.
	gated, err := x.floorsAtGeneration(ctx, w, g)
	if err != nil {
		return rr.transient(infrav1alpha1.PhaseExecuting, err)
	}
	if !gated {
		return rr.transient(infrav1alpha1.PhaseExecuting, errors.New("a floor record does not carry the ceremony yet"))
	}
	rr.step(infrav1alpha1.StepMarkersGated)

	// Complete: every host waits to be attested at g.
	hosts, err := x.ceremonyHosts(ctx, rr.r.APIReader, w, fr)
	if err != nil {
		return rr.transient(infrav1alpha1.PhaseExecuting, err)
	}
	if err := x.markHosts(ctx, rr.r.Client, hosts, g); err != nil {
		return rr.transient(infrav1alpha1.PhaseExecuting, err)
	}
	if x.Attestation != nil && !mutationOff(guardGenAttestBegun) {
		o := CeremonyOutcome{RequestUID: w.uid, RequestNamespace: fr.Namespace, RequestName: fr.Name, Generation: g,
			VerifiedCurrent: !pl.margin, Records: map[string]LogPosition{}, Hosts: hosts}
		for _, p := range w.all() {
			o.Records[p.UID] = ceremonyRecordOf(w, p, g)
		}
		if err := x.Attestation.Begin(ctx, o); err != nil {
			return rr.transient(infrav1alpha1.PhaseExecuting, fmt.Errorf("begin the attestation at generation %d: %w", g, err))
		}
	}
	rr.st.Hosts, rr.st.HostsOmitted = hostStatuses(hosts)
	return rr.out(infrav1alpha1.PhaseCompleted, metav1.ConditionTrue, ReasonCompleted,
		fmt.Sprintf("the install is at authority generation %d; every host is attested at it next", g), 0)
}

// ceremonyRecordOf is the position of p's ceremony record at g.
func ceremonyRecordOf(w *restoreWorld, p ProviderRef, g uint64) LogPosition {
	if w.isRestored(p.UID) {
		return LogPosition{Incarnation: g, Seq: 1}
	}
	for _, r := range w.surveys[p.UID].Records {
		if r.Kind == LogRecordGenerationAdvance && r.Advance != nil && r.Advance.Generation == g {
			return r.Position
		}
	}
	return LogPosition{}
}

// certify verifies the proposed generation's issuer certification and
// records it in every log that reads. done reports that it is verified and
// recorded; otherwise ev is the request's evaluation.
func (rr *restoreRun) certify(ctx context.Context, w *restoreWorld, pl restorePlan) (IssuerCertificate, bool, RecoveryEvaluation) {
	x, fr, g := rr.x, rr.fr, pl.g
	if pl.own == nil && pl.ownLogged == nil {
		if !x.clock().Before(fr.Spec.NotAfter.Time) {
			x.Authority.releaseCeremony(w.uid)
			ev := rr.out(infrav1alpha1.PhaseExpired, metav1.ConditionFalse, ReasonExpired,
				"notAfter passed before the new generation's issuer was certified; no generation was used", 0)
			return IssuerCertificate{}, false, ev
		}
		ic, err := x.Issuers.ReadIssuerCertificate(ctx, rr.r.APIReader, x.Authority.obj.namespace, g, x.clock())
		switch {
		case apierrors.IsNotFound(err):
			until := fr.Spec.NotAfter.Sub(x.clock())
			return IssuerCertificate{}, false, rr.out(infrav1alpha1.PhaseAwaitingIssuer, metav1.ConditionFalse, ReasonAwaitingIssuer,
				fmt.Sprintf("waiting for the ceremony principal to certify generation %d (vrtg authority certify-issuer)", g),
				min(restoreRequeue, max(until, time.Second)))
		case err != nil:
			return IssuerCertificate{}, false, rr.fail(fmt.Errorf("the issuer ConfigMap of generation %d does not verify: %w", g, err))
		}
		if (ic.RequestUID != w.uid || ic.SpecDigest != w.digest) && !mutationOff(guardExecCertBinding) {
			return IssuerCertificate{}, false, rr.fail(fmt.Errorf("the issuer ConfigMap of generation %d is bound to another request", g))
		}
		pl.own = &ic
	}
	var cert IssuerCertificate
	if pl.own != nil {
		cert = *pl.own
		if !cert.Created.IsZero() && cert.Created.After(fr.Spec.NotAfter.Time) && !mutationOff(guardExecCertBeforeNotAfter) {
			return cert, false, rr.fail(fmt.Errorf("the issuer ConfigMap of generation %d was created after the request's notAfter", g))
		}
	} else {
		cert = IssuerCertificate{Generation: g, Digest: pl.ownLogged.CertificateDigest, RequestUID: w.uid, SpecDigest: w.digest}
	}
	held, err := x.Custody.IssuerCertificate(ctx, g)
	if err != nil {
		return cert, false, rr.out(infrav1alpha1.PhaseAwaitingIssuer, metav1.ConditionFalse, ReasonAwaitingIssuer,
			fmt.Sprintf("the custody does not hold generation %d's issuer yet: %v", g, err), restoreRequeue)
	}
	if cert.Cert != nil && !certKeyEqual(held, cert.Cert) && !mutationOff(guardExecCertKeyMatchesCustody) {
		return cert, false, rr.fail(fmt.Errorf("the certified issuer of generation %d does not carry the custody's key", g))
	}
	if cert.Cert == nil && CertDigest(held) != cert.Digest && !mutationOff(guardExecCertKeyMatchesCustody) {
		return cert, false, rr.fail(fmt.Errorf("the custody's issuer of generation %d is not the one the logs certify", g))
	}
	for _, p := range w.all() {
		if c, ok := w.surveys[p.UID].Certified[g]; ok && c.CertificateDigest != cert.Digest && !mutationOff(guardExecCertOnce) {
			return cert, false, rr.fail(fmt.Errorf("Provider %s's log certifies another issuer of generation %d", p.UID, g))
		}
	}
	c := IssuerCertification{Generation: g, CertificateDigest: cert.Digest, CauseRequestUID: w.uid, CauseSpecDigest: w.digest}
	for _, p := range w.all() {
		s := w.surveys[p.UID]
		if s.Jam != nil {
			continue // its restore record names the issuer itself
		}
		if _, ok := s.Certified[g]; ok {
			continue
		}
		if _, err := x.Authority.AppendIssuerCertified(ctx, p.UID, c); err != nil {
			return cert, false, rr.transient(infrav1alpha1.PhaseAwaitingIssuer,
				fmt.Errorf("record the issuer certification in Provider %s/%s's log: %w", p.Namespace, p.Name, err))
		}
	}
	rr.st.Phase = infrav1alpha1.PhaseExecuting
	return cert, true, RecoveryEvaluation{}
}

// open opens incarnation g of every restored log and appends the
// generation advance to every other one. ok false ends the run with ev.
func (rr *restoreRun) open(ctx context.Context, w *restoreWorld, pl restorePlan, cert IssuerCertificate,
	consumed *ConsumedRequest) (RecoveryEvaluation, bool) {
	x, fr, g := rr.x, rr.fr, pl.g
	// The authority and every ordinary record stay at the old generation
	// until the Lease moves; only the ceremony's own records (the restore
	// records, their checkpoints and the generation advances) are signed
	// at g, which the custody prepares for.
	if err := x.Custody.PrepareRecordGeneration(ctx, g); err != nil {
		return rr.transient(infrav1alpha1.PhaseExecuting, fmt.Errorf("prepare records at generation %d: %w", g, err)), false
	}
	pending := false
	for _, p := range w.restored {
		_, opened, err := w.openedAt(p.UID, g)
		if err != nil {
			return rr.fail(err), false
		}
		pending = pending || !opened
		if v := pl.verdicts[p.UID]; !opened && !pl.margin && !v.current && !mutationOff(guardExecCurrentAtOpen) {
			return rr.fail(fmt.Errorf("Provider %s/%s's log head is no longer verified current (%s), and generation %d takes no "+
				"margin; file a new request", p.Namespace, p.Name, v.reason, g)), false
		}
	}
	if consumed == nil && pending {
		consumed = consumedFromLogs(w)
	}
	if consumed == nil && pending {
		co, err := x.consume(ctx, rr.r, fr, w, false, true, time.Time{})
		switch {
		case err != nil:
			return rr.transient(infrav1alpha1.PhaseExecuting, err), false
		case co.settle > 0:
			return rr.out(infrav1alpha1.PhaseExecuting, metav1.ConditionFalse, ReasonAPIServiceSettling,
				"waiting for the v1alpha1 APIService to stay unchanged for the settle interval", co.settle), false
		case co.record == nil:
			return rr.fail(errors.New("the request's approvals no longer approve it; its approver list cannot be recorded")), false
		}
		consumed = co.record
	}
	var policy *RecoveryPolicy
	if obs, err := ObserveRecoveryPolicy(ctx, rr.r.APIReader); err == nil {
		policy = &obs.Policy
	} else {
		return rr.transient(infrav1alpha1.PhaseExecuting, err), false
	}
	excluded := slices.Clone(fr.Spec.ExcludedHosts)
	slices.Sort(excluded)
	excluded = slices.Compact(excluded)
	for _, p := range w.restored {
		_, opened, err := w.openedAt(p.UID, g)
		if err != nil {
			return rr.fail(err), false
		}
		if opened {
			continue
		}
		floor, err := x.counterFloor(ctx, w, p, g, pl.supplied)
		if err != nil {
			return rr.fail(err), false
		}
		restore := IncarnationRestore{Action: rr.action(), CounterFloor: floor, VerifiedCurrent: !pl.margin,
			ExcludedHosts: excluded, IssuerCertDigest: cert.Digest, Request: *consumed}
		o := openOptions{now: x.clock(), generation: g}
		if s := w.surveys[p.UID]; s.Jam != nil {
			o.survey = &s
		} else {
			c := IssuerCertification{Generation: g, CertificateDigest: cert.Digest, CauseRequestUID: w.uid, CauseSpecDigest: w.digest}
			o.certification, o.policy, o.consumed = &c, policy, consumed
		}
		if _, err := x.Authority.openIncarnation(ctx, p.UID, restore, o); err != nil {
			return rr.transient(infrav1alpha1.PhaseExecuting, fmt.Errorf("open incarnation %d of Provider %s/%s's log: %w", g,
				p.Namespace, p.Name, err)), false
		}
		if err := x.stop(pointAfterOpen); err != nil {
			return rr.transient(infrav1alpha1.PhaseExecuting, err), false
		}
	}
	for _, p := range w.others {
		if w.advancedTo(p.UID, g) {
			continue
		}
		adv := GenerationAdvance{Generation: g, Cause: rr.action(), CauseRequestUID: w.uid, VerifiedCurrent: !pl.margin,
			IssuerCertDigest: cert.Digest}
		if _, err := x.Authority.appendAdvance(ctx, p.UID, adv); err != nil {
			return rr.transient(infrav1alpha1.PhaseExecuting, fmt.Errorf("advance Provider %s/%s's log to generation %d: %w",
				p.Namespace, p.Name, g, err)), false
		}
		if err := x.stop(pointAfterAdvance); err != nil {
			return rr.transient(infrav1alpha1.PhaseExecuting, err), false
		}
	}
	return RecoveryEvaluation{}, true
}
