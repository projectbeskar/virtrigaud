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
	"encoding/hex"
	"errors"
	"fmt"
	"slices"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	infrav1alpha1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1alpha1"
)

// batchView is what the surveyed logs of every fencing Provider say about
// generation batches.
type batchView struct {
	// open is the batch some log leaves open.
	open *GenerationBatchOpen
	// opens and closes are every batch's open and close, by generation.
	opens  map[uint64]GenerationBatchOpen
	closes map[uint64]GenerationBatchClose
	// named are the requests any batch names; resets those with a reset
	// record.
	named, resets map[string]bool
	// openIn and closedIn are, per Provider uid, the generations of the
	// batches its log opens (a record, or a checkpoint's open batch) and
	// closes.
	openIn, closedIn map[string]map[uint64]bool
}

// errBatchesDisagree reports logs that record different batches of one
// generation, or different open batches.
var errBatchesDisagree = errors.New("the authority logs disagree on a generation batch")

// batchViewOf reads w's surveys.
func batchViewOf(w *restoreWorld) (batchView, error) {
	bv := batchView{opens: map[uint64]GenerationBatchOpen{}, closes: map[uint64]GenerationBatchClose{}, named: map[string]bool{},
		resets: map[string]bool{}, openIn: map[string]map[uint64]bool{}, closedIn: map[string]map[uint64]bool{}}
	noteOpen := func(p string, b GenerationBatchOpen) error {
		if cur, ok := bv.opens[b.Generation]; ok && !cur.Equal(b) {
			return fmt.Errorf("%w: two batches of generation %d", errBatchesDisagree, b.Generation)
		}
		bv.opens[b.Generation] = *b.clone()
		if bv.openIn[p] == nil {
			bv.openIn[p] = map[uint64]bool{}
		}
		bv.openIn[p][b.Generation] = true
		for _, u := range b.RequestUIDs {
			bv.named[u] = true
		}
		return nil
	}
	for _, p := range w.all() {
		recs := w.surveys[p.UID].Records
		if ob := openBatchOf(recs); ob != nil {
			if bv.open != nil && !bv.open.Equal(*ob) {
				return bv, fmt.Errorf("%w: two open batches", errBatchesDisagree)
			}
			bv.open = ob
		}
		noteClose := func(c GenerationBatchClose) error {
			if cur, ok := bv.closes[c.Generation]; ok && (cur.Abandoned != c.Abandoned || !slices.Equal(cur.RequestUIDs, c.RequestUIDs)) {
				return fmt.Errorf("%w: two closes of generation %d", errBatchesDisagree, c.Generation)
			}
			c.RequestUIDs = slices.Clone(c.RequestUIDs)
			bv.closes[c.Generation] = c
			if bv.closedIn[p.UID] == nil {
				bv.closedIn[p.UID] = map[uint64]bool{}
			}
			bv.closedIn[p.UID][c.Generation] = true
			return nil
		}
		for _, r := range recs {
			switch {
			case r.Kind == LogRecordCheckpoint && r.Checkpoint != nil:
				if ob := r.Checkpoint.OpenBatch; ob != nil {
					if err := noteOpen(p.UID, *ob); err != nil {
						return bv, err
					}
				}
				// A batch closed before the checkpoint: its records may
				// have expired, so the checkpoint names its open and its
				// close, and a request it names ends as the batch ended it.
				if mutationOff(guardBatchFinishedCarried) {
					break
				}
				for _, f := range r.Checkpoint.FinishedBatches {
					if err := noteOpen(p.UID, f.Open); err != nil {
						return bv, err
					}
					if err := noteClose(f.Close); err != nil {
						return bv, err
					}
				}
			case r.Kind == LogRecordGenerationBatchOpen && r.BatchOpen != nil:
				if err := noteOpen(p.UID, *r.BatchOpen); err != nil {
					return bv, err
				}
			case r.Kind == LogRecordGenerationBatchClose && r.BatchClose != nil:
				if err := noteClose(*r.BatchClose); err != nil {
					return bv, err
				}
			case r.Kind == LogRecordClockFloorReset && r.Reset != nil:
				bv.resets[r.Reset.Request.RequestUID] = true
			}
		}
	}
	return bv, nil
}

// batchOf is the newest batch that names request uid.
func (bv batchView) batchOf(uid string) (GenerationBatchOpen, bool) {
	var out GenerationBatchOpen
	found := false
	for g, b := range bv.opens {
		if b.Has(uid) && (!found || g > out.Generation) {
			out, found = b, true
		}
	}
	return out, found
}

// advancedTo reports whether any log of w reached generation g.
func (w *restoreWorld) anyAdvancedTo(g uint64) bool {
	for _, p := range w.all() {
		if w.advancedTo(p.UID, g) {
			return true
		}
	}
	return false
}

// certifiedDigest is the issuer certificate digest of generation g some log
// of w records ("" when none does).
func (w *restoreWorld) certifiedDigest(g uint64) string {
	for _, p := range w.all() {
		if c, ok := w.surveys[p.UID].Certified[g]; ok {
			return c.CertificateDigest
		}
	}
	return ""
}

// observe reads the world again.
func (run *resetRun) observe(ctx context.Context, w *restoreWorld) (*restoreWorld, batchView, error) {
	nw, err := run.e.Restore.observeWorld(ctx, run.rr.r, w.uid, w.digest, nil)
	if err != nil {
		return nil, batchView{}, err
	}
	bv, err := batchViewOf(nw)
	return nw, bv, err
}

// generationStatus is the request's generation status in batch b.
func generationStatus(b GenerationBatchOpen, digest string) *infrav1alpha1.RecoveryGenerationStatus {
	st := &infrav1alpha1.RecoveryGenerationStatus{Proposed: int64(b.Generation), // #nosec G115 -- below 2^23
		IssuerConfigMap: IssuerConfigMapName(b.Generation)}
	if digest != "" {
		st.Certified, st.IssuerCertificateDigest = true, digest
	}
	return st
}

// carry carries batch b, which names the run's request, as far as it can.
func (run *resetRun) carry(ctx context.Context, w *restoreWorld, bv batchView, b GenerationBatchOpen) RecoveryEvaluation {
	if c, ok := bv.closes[b.Generation]; ok {
		if c.Abandoned {
			return run.abandon(ctx, w, bv, b, infrav1alpha1.PhaseFailed,
				fmt.Sprintf("the request's generation batch %d was abandoned before its generation advance; nothing was signed "+
					"at it; file a new request", b.Generation))
		}
		return run.complete(ctx, w, bv, b, c, nil)
	}
	return run.drive(ctx, w, bv, b)
}

// abandon closes the open batch b as abandoned in every log that opens it
// (it is refused once a log reached b's generation) and ends the run's
// request with phase and msg.
func (run *resetRun) abandon(ctx context.Context, w *restoreWorld, bv batchView, b GenerationBatchOpen,
	phase infrav1alpha1.FencingRecoveryPhase, msg string) RecoveryEvaluation {
	x := run.e.Restore
	if w.anyAdvancedTo(b.Generation) {
		return run.rr.transient(infrav1alpha1.PhaseExecuting, fmt.Errorf("generation batch %d is past its generation advance; "+
			"it is closed, never abandoned", b.Generation))
	}
	for _, p := range w.all() {
		if !bv.openIn[p.UID][b.Generation] || bv.closedIn[p.UID][b.Generation] {
			continue
		}
		if _, err := x.Authority.AbandonGenerationBatch(ctx, p.UID, b); err != nil {
			return run.rr.transient(infrav1alpha1.PhaseExecuting, fmt.Errorf("abandon generation batch %d in Provider %s/%s's log: %w",
				b.Generation, p.Namespace, p.Name, err))
		}
	}
	reason := ReasonExecutionFailed
	if phase == infrav1alpha1.PhaseExpired {
		reason = ReasonExpired
	}
	return run.rr.out(phase, metav1.ConditionFalse, reason, msg, 0)
}

// drive carries the open batch b from its open records to its close.
func (run *resetRun) drive(ctx context.Context, w *restoreWorld, bv batchView, b GenerationBatchOpen) RecoveryEvaluation {
	e, x := run.e, run.e.Restore
	g := b.Generation
	run.rr.st.Generation = generationStatus(b, "")
	// The batch opens in every log first (a stop between them resumes
	// here).
	for _, p := range w.all() {
		if bv.openIn[p.UID][g] || bv.closedIn[p.UID][g] {
			continue
		}
		if _, err := x.Authority.OpenGenerationBatch(ctx, p.UID, b); err != nil {
			return run.rr.transient(infrav1alpha1.PhaseExecuting, fmt.Errorf("open generation batch %d in Provider %s/%s's log: %w",
				g, p.Namespace, p.Name, err))
		}
		if err := e.stop(resetAfterOpen); err != nil {
			return run.rr.transient(infrav1alpha1.PhaseExecuting, err)
		}
	}
	run.rr.step(infrav1alpha1.StepBatchOpened)
	if err := run.loadRequests(ctx); err != nil {
		return run.rr.transient(infrav1alpha1.PhaseExecuting, err)
	}
	lead := run.requests[b.LeadRequestUID]
	var certDigest string
	if !w.anyAdvancedTo(g) {
		if lead == nil {
			return run.abandon(ctx, w, bv, b, infrav1alpha1.PhaseFailed,
				fmt.Sprintf("generation batch %d's lead request no longer exists; the batch is abandoned; file a new request", g))
		}
		cert, ev, done := run.certify(ctx, w, b, lead)
		if !done {
			return ev
		}
		certDigest = cert
		if err := e.stop(resetAfterCertify); err != nil {
			return run.rr.transient(infrav1alpha1.PhaseExecuting, err)
		}
	} else if certDigest = w.certifiedDigest(g); certDigest == "" {
		return run.rr.transient(infrav1alpha1.PhaseExecuting, fmt.Errorf("no log records generation %d's issuer certification", g))
	}
	run.rr.step(infrav1alpha1.StepCertified)
	run.rr.st.Generation = generationStatus(b, certDigest)
	if x.Authority.gen() < g {
		if err := x.Custody.PrepareRecordGeneration(ctx, g); err != nil {
			return run.rr.transient(infrav1alpha1.PhaseExecuting, fmt.Errorf("prepare records at generation %d: %w", g, err))
		}
	}
	// The commit point: every log advances to g. The advance names the
	// batch, not one of its requests: a host journals the advance's cause
	// request as executed, and the lead request's own reset must not find
	// it there.
	for _, p := range w.all() {
		if w.advancedTo(p.UID, g) {
			continue
		}
		adv := GenerationAdvance{Generation: g, Cause: b.Cause, CauseRequestUID: GenerationBatchUID(g), VerifiedCurrent: true,
			IssuerCertDigest: certDigest}
		if _, err := x.Authority.appendAdvance(ctx, p.UID, adv); err != nil {
			return run.rr.transient(infrav1alpha1.PhaseExecuting, fmt.Errorf("advance Provider %s/%s's log to generation %d: %w",
				p.Namespace, p.Name, g, err))
		}
		if err := e.stop(resetAfterAdvance); err != nil {
			return run.rr.transient(infrav1alpha1.PhaseExecuting, err)
		}
	}
	w, bv, err := run.observe(ctx, w)
	if err != nil {
		return run.rr.transient(infrav1alpha1.PhaseExecuting, err)
	}
	// One reset record per request, in its host's Provider's log.
	skipped := map[string]string{}
	for _, m := range b.RequestUIDs {
		if bv.resets[m] {
			continue
		}
		reason, err := run.resetOne(ctx, w, b, m, certDigest)
		if err != nil {
			return run.rr.transient(infrav1alpha1.PhaseExecuting, err)
		}
		if reason != "" {
			skipped[m] = reason
			continue
		}
		if err := e.stop(resetAfterReset); err != nil {
			return run.rr.transient(infrav1alpha1.PhaseExecuting, err)
		}
	}
	if w, bv, err = run.observe(ctx, w); err != nil {
		return run.rr.transient(infrav1alpha1.PhaseExecuting, err)
	}
	run.rr.step(infrav1alpha1.StepResetsRecorded)
	var done []string
	for _, m := range b.RequestUIDs {
		if bv.resets[m] {
			done = append(done, m)
		}
	}
	return run.complete(ctx, w, bv, b, GenerationBatchClose{Generation: g, Cause: b.Cause, RequestUIDs: done}, skipped)
}

// certify verifies batch b's issuer certification for its lead request
// (restoreRun.certify, on the lead): the certificate digest when done; else
// the run's request's evaluation (waiting, or the batch abandoned when the
// certification failed or the lead expired).
func (run *resetRun) certify(ctx context.Context, w *restoreWorld, b GenerationBatchOpen,
	lead *infrav1alpha1.FencingRecoveryRequest) (string, RecoveryEvaluation, bool) {
	x, r := run.e.Restore, run.rr.r
	leadDigest, err := SpecDigest(lead.Spec)
	if err != nil {
		return "", run.rr.transient(infrav1alpha1.PhaseAwaitingIssuer, err), false
	}
	wl := *w
	wl.uid, wl.digest = string(lead.UID), leadDigest
	pl := restorePlan{g: b.Generation, verdicts: map[string]providerVerdict{}}
	names, err := x.issuerConfigMaps(ctx, r.APIReader)
	if err != nil {
		return "", run.rr.transient(infrav1alpha1.PhaseAwaitingIssuer, err), false
	}
	if ic, ok := names.verified[b.Generation]; ok && names.atNow[b.Generation] && ic.RequestUID == wl.uid && ic.SpecDigest == wl.digest {
		pl.own = &ic
	}
	for _, p := range w.all() {
		if c, ok := w.surveys[p.UID].Certified[b.Generation]; ok && c.CauseRequestUID == wl.uid {
			cc := c
			pl.ownLogged = &cc
		}
	}
	lrr := &restoreRun{x: x, r: r, fr: lead, st: *lead.Status.DeepCopy()}
	cert, done, ev := lrr.certify(ctx, &wl, pl)
	if done {
		return cert.Digest, RecoveryEvaluation{}, true
	}
	if ev.skipStatus {
		return "", ev, false
	}
	c := meta.FindStatusCondition(ev.Status.Conditions, RecoveryConditionExecution)
	msg := ""
	if c != nil {
		msg = c.Message
	}
	if (ev.Status.Phase == infrav1alpha1.PhaseFailed || ev.Status.Phase == infrav1alpha1.PhaseExpired) &&
		!mutationOff(guardResetAbandonOnFailure) {
		return "", run.abandon(ctx, w, batchViewMust(w), b, ev.Status.Phase,
			fmt.Sprintf("generation batch %d is abandoned: %s", b.Generation, msg)), false
	}
	if lead.UID != run.rr.fr.UID {
		msg = fmt.Sprintf("in generation batch %d led by request %s/%s: %s", b.Generation, lead.Namespace, lead.Name, msg)
	}
	phase := ev.Status.Phase
	if phase == "" || phase.Terminal() {
		phase = infrav1alpha1.PhaseAwaitingIssuer
	}
	reason, cs := ReasonAwaitingIssuer, metav1.ConditionFalse
	if c != nil {
		reason, cs = c.Reason, c.Status
	}
	out := run.rr.out(phase, cs, reason, msg, ev.RequeueAfter)
	out.Transient = ev.Transient
	return "", out, false
}

// batchViewMust is batchViewOf for a world already read without error.
func batchViewMust(w *restoreWorld) batchView {
	bv, _ := batchViewOf(w)
	return bv
}

// resetOne writes request m's reset record in batch b: the host's RESET
// challenge and current floor, and the authenticated time. It returns why
// the request is left out of the batch ("" when its record is written), or
// a transient error. The batch is past its commit point, so a failure that
// would hold it for good is not transient: an authenticated time that
// cannot be read in MaxResetTimeAttempts runs in a row leaves the request
// out, as a failed host check does.
func (run *resetRun) resetOne(ctx context.Context, w *restoreWorld, b GenerationBatchOpen, m, certDigest string) (string, error) {
	e, x := run.e, run.e.Restore
	o := run.requests[m]
	if o == nil || o.Spec.Parameters == nil || o.Spec.Parameters.ClockFloorReset == nil {
		return "the request no longer exists, or names no host", nil
	}
	params := o.Spec.Parameters.ClockFloorReset
	p := ProviderRef{Namespace: o.Namespace, Name: o.Spec.ProviderRef.Name, UID: o.Spec.ProviderUID}
	c := consumedRecordOf(w, p.UID, m)
	if c == nil {
		return fmt.Sprintf("its consumption record cannot be read from Provider %s/%s's log", p.Namespace, p.Name), nil
	}
	target, err := e.Hosts.ResetTarget(ctx, p, params.Host)
	if err != nil {
		return fmt.Sprintf("challenge Host %s/%s for the reset: %v", o.Namespace, params.Host, err), nil
	}
	floor, src, err := e.authenticatedFloor(ctx)
	if err != nil {
		if n := e.noteTimeFailure(b.Generation, m); n < MaxResetTimeAttempts || mutationOff(guardResetTimeGivesUp) {
			return "", fmt.Errorf("%w (attempt %d of %d before the request is left out)", err, n, MaxResetTimeAttempts)
		}
		e.clearTimeFailures(b.Generation, m)
		return fmt.Sprintf("the authenticated time could not be read in %d attempts: %v", MaxResetTimeAttempts, err), nil
	}
	e.clearTimeFailures(b.Generation, m)
	if reason := e.checkTarget(target, params.ObservedFloor.Time, floor); reason != "" {
		return reason, nil
	}
	rec := LogRecord{Kind: LogRecordClockFloorReset, HostID: target.HostID, EnrolmentID: target.EnrolmentID,
		Reset: &ClockFloorReset{ChallengeNonce: hex.EncodeToString(target.ChallengeNonce), PreconditionFloor: target.ClockFloor.UTC(),
			ResetFloor: floor, GenerationFloor: b.Generation - 1, CustodySource: src, IssuerCertDigest: certDigest, Request: *c}}
	if _, err := x.Authority.AppendClockFloorReset(ctx, p.UID, b.Generation, rec); err != nil {
		if errors.Is(err, errRecordInvalid) {
			return fmt.Sprintf("its reset record is refused: %v", err), nil
		}
		return "", fmt.Errorf("record the reset of Host %s/%s: %w", o.Namespace, params.Host, err)
	}
	return "", nil
}

// complete closes batch b with close c in every log (a stop between them
// resumes here), then moves the authority, the record signing and the grant
// key to b's generation, gates the operation markers, has every host
// attested at it, and ends the run's request: Completed when the close
// names it, Failed (with skipped's reason when known) otherwise.
func (run *resetRun) complete(ctx context.Context, w *restoreWorld, bv batchView, b GenerationBatchOpen, c GenerationBatchClose,
	skipped map[string]string) RecoveryEvaluation {
	e, x, fr := run.e, run.e.Restore, run.rr.fr
	g := b.Generation
	digest := w.certifiedDigest(g)
	run.rr.st.Generation = generationStatus(b, digest)
	for _, p := range w.all() {
		if bv.closedIn[p.UID][g] {
			continue
		}
		if x.Authority.gen() < g {
			if err := x.Custody.PrepareRecordGeneration(ctx, g); err != nil {
				return run.rr.transient(infrav1alpha1.PhaseExecuting, fmt.Errorf("prepare records at generation %d: %w", g, err))
			}
		}
		if _, err := x.Authority.CloseGenerationBatch(ctx, p.UID, b, c.RequestUIDs); err != nil {
			return run.rr.transient(infrav1alpha1.PhaseExecuting, fmt.Errorf("close generation batch %d in Provider %s/%s's log: %w",
				g, p.Namespace, p.Name, err))
		}
		if err := e.stop(resetAfterClose); err != nil {
			return run.rr.transient(infrav1alpha1.PhaseExecuting, err)
		}
	}
	w, bv, err := run.observe(ctx, w)
	if err != nil {
		return run.rr.transient(infrav1alpha1.PhaseExecuting, err)
	}
	for _, p := range w.all() {
		if !bv.closedIn[p.UID][g] {
			return run.rr.transient(infrav1alpha1.PhaseExecuting, fmt.Errorf("Provider %s/%s's log does not close generation batch %d yet",
				p.Namespace, p.Name, g))
		}
	}
	run.rr.step(infrav1alpha1.StepBatchClosed)

	// Move the authority objects, the authority and its record signing.
	if err := x.moveAuthority(ctx, w, g); err != nil {
		return run.rr.transient(infrav1alpha1.PhaseExecuting, err)
	}
	if err := e.stop(resetAfterMove); err != nil {
		return run.rr.transient(infrav1alpha1.PhaseExecuting, err)
	}
	x.Authority.setGeneration(g)
	if err := x.Custody.UseRecordGeneration(ctx, g); err != nil {
		return run.rr.transient(infrav1alpha1.PhaseExecuting, fmt.Errorf("sign records at generation %d: %w", g, err))
	}
	run.rr.step(infrav1alpha1.StepAuthorityMoved)

	// Delegate the grant key at g, once.
	if err := x.Authority.CheckGrantGeneration(g); err != nil {
		return run.rr.transient(infrav1alpha1.PhaseExecuting, err)
	}
	if cg, ok := x.Custody.(interface{ AuthorityGeneration() uint64 }); !ok || cg.AuthorityGeneration() < g {
		if err := x.Custody.UseGrantGeneration(ctx, g); err != nil {
			return run.rr.transient(infrav1alpha1.PhaseExecuting, fmt.Errorf("delegate a grant key under generation %d: %w", g, err))
		}
	}
	if err := e.stop(resetAfterGrant); err != nil {
		return run.rr.transient(infrav1alpha1.PhaseExecuting, err)
	}
	run.rr.step(infrav1alpha1.StepGrantKeyDelegated)

	gated, err := x.floorsAtGeneration(ctx, w, g)
	if err != nil {
		return run.rr.transient(infrav1alpha1.PhaseExecuting, err)
	}
	if !gated {
		return run.rr.transient(infrav1alpha1.PhaseExecuting, errors.New("a floor record does not carry the ceremony yet"))
	}
	run.rr.step(infrav1alpha1.StepMarkersGated)

	// Every host of every fencing Provider is attested at g next.
	if err := run.loadRequests(ctx); err != nil {
		return run.rr.transient(infrav1alpha1.PhaseExecuting, err)
	}
	scope := &infrav1alpha1.FencingRecoveryRequest{}
	statusOf := fr
	for _, m := range b.RequestUIDs {
		if o := run.requests[m]; o != nil {
			scope.Spec.ExcludedHosts = append(scope.Spec.ExcludedHosts, o.Spec.ExcludedHosts...)
		}
	}
	if lead := run.requests[b.LeadRequestUID]; lead != nil {
		statusOf = lead
	}
	hosts, err := x.ceremonyHosts(ctx, run.rr.r.APIReader, w, scope)
	if err != nil {
		return run.rr.transient(infrav1alpha1.PhaseExecuting, err)
	}
	if err := x.markHosts(ctx, run.rr.r.Client, hosts, g); err != nil {
		return run.rr.transient(infrav1alpha1.PhaseExecuting, err)
	}
	if x.Attestation != nil {
		o := CeremonyOutcome{RequestUID: string(statusOf.UID), RequestNamespace: statusOf.Namespace, RequestName: statusOf.Name,
			Generation: g, VerifiedCurrent: true, Records: map[string]LogPosition{}, Hosts: hosts}
		for _, p := range w.all() {
			o.Records[p.UID] = ceremonyRecordOf(w, p, g)
		}
		if err := x.Attestation.Begin(ctx, o); err != nil {
			return run.rr.transient(infrav1alpha1.PhaseExecuting, fmt.Errorf("begin the attestation at generation %d: %w", g, err))
		}
	}
	run.rr.st.Hosts, run.rr.st.HostsOmitted = hostStatuses(hosts)
	if slices.Contains(c.RequestUIDs, string(fr.UID)) {
		return run.rr.out(infrav1alpha1.PhaseCompleted, metav1.ConditionTrue, ReasonCompleted,
			fmt.Sprintf("the host's clock-floor reset is recorded in generation batch %d; the install is at authority generation "+
				"%d and every host is attested at it next", g, g), 0)
	}
	why := skipped[string(fr.UID)]
	if why == "" {
		why = "the batch did not reset the request's host"
	}
	return run.rr.out(infrav1alpha1.PhaseFailed, metav1.ConditionFalse, ReasonExecutionFailed,
		fmt.Sprintf("generation batch %d closed without the request: %s; file a new request", g, why), 0)
}
