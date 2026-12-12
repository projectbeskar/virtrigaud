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
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	infrav1alpha1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1alpha1"
	infrav1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/operation"
)

// The clock-floor reset executor carries out approved clock_floor_reset
// requests in generation batches, install-wide (development builds only).
// It is the restore executor's machinery (the uncached consumption, policy
// continuity, the ceremony principal's issuer certification, the move of
// the authority objects and the attestation of every host at the new
// generation) around a generation batch (logrecord_batch.go). In order:
//
//  1. Consume: an approved request whose host's clock floor is ahead of
//     the authenticated time is consumed (request_consumed in its covered
//     Providers' logs) after the uncached reads and the locked evaluation;
//     no Provider is held.
//  2. Collect: consumed requests wait for the batch window (Window, from
//     the first consumption, at least one window before the earliest
//     notAfter), so that a fleet-wide clock incident is one generation
//     bump, not one per host.
//  3. Open: generation g, one above every generation known, is proposed
//     and a batch {g, requests, lead} is opened in every fencing
//     Provider's log. The lead is the request with the latest notAfter;
//     the ceremony principal certifies g for it (vrtg authority
//     certify-issuer).
//  4. Certify: as a restore (the lead's issuer ConfigMap, custody's key,
//     issuer_certified in every log). A certification that fails or
//     expires abandons the batch: nothing was written at g.
//  5. Advance (the commit point): every log gets the generation advance
//     to g (cause clock_floor_reset, naming the batch: GenerationBatchUID).
//  6. Reset: for each request, the host's RESET challenge and current
//     floor (ResetHosts) and the authenticated time (TimeSources) make the
//     reset record in the host's Provider's log; the record is read back
//     (Records) and its RESET grant, minted by the reset custody from those
//     stored bytes, delivered to the host (ResetHosts.Reset). A host whose
//     challenge is gone first is recorded again with a new challenge; a
//     request whose host check, time, delivery or grant fails for good is
//     left out of the batch (Failed).
//  7. Close: every log gets the close naming the requests whose host
//     applied its reset.
//  8. Move, delegate, gate: as a restore, for every Provider; then each
//     request is Completed (or Failed when left out) and every host waits
//     to be attested at g.
//
// Every step is idempotent and lands in the authority log or the authority
// objects before the status, so a manager that stops anywhere resumes from
// the logs: a delivery is repeated, and a host answers that it applied a
// record already. The host's side (the verification of the RESET grant
// against its reset pins and the record, probation and the time proof that
// ends it) is the agent's.

// Batch window defaults and bounds.
const (
	// DefaultResetWindow is how long consumed clock_floor_reset requests are
	// collected before their batch opens.
	DefaultResetWindow = 15 * time.Minute
	// DefaultResetTimeTolerance is how far two authenticated time readings
	// may lie apart beyond their radii, and how far a host's clock floor
	// must lie ahead of the authenticated time to be reset.
	DefaultResetTimeTolerance = 2 * time.Second
	// DefaultResetMaxRadius is the largest radius an authenticated time
	// reading may have.
	DefaultResetMaxRadius = 10 * time.Second
	// maxSourceNameLen bounds a time source's name.
	maxSourceNameLen = 64
	// MaxResetTimeAttempts is how many runs in a row may fail to read the
	// authenticated time for one request of a batch past its generation
	// advance before the request is left out of the batch (the batch is
	// then closed without it, so that the fencing Providers are not held
	// for a time source that stays down).
	MaxResetTimeAttempts = 5
	// MaxResetDeliveryAttempts is how many runs in a row may fail to
	// deliver a request's RESET grant (no verified answer from the host)
	// before the request is left out of the batch.
	MaxResetDeliveryAttempts = 5
	// MaxResetRecords is how many reset records one request may get in a
	// batch: a host whose RESET challenge is gone before its grant is
	// delivered (the agent restarted, or the challenge expired) is
	// recorded again with a new challenge, at most this many times.
	MaxResetRecords = 4
	// ResetMinLead is how far a host's clock floor must lie ahead of the
	// authenticated time to be reset: two of the host's corroboration
	// bounds (operation.ResetEpsilon). A floor ahead by less only refuses
	// certificates within that much of their expiry; it is waited out.
	ResetMinLead = 2 * operation.ResetEpsilon
)

// ReasonBatching is the Execution reason of a consumed clock_floor_reset
// request that waits for its batch (or for another batch to close).
const ReasonBatching = "Batching"

// TimeReading is an authenticated time reading: true time lies within
// Radius of Midpoint.
type TimeReading struct {
	// Midpoint is the reading.
	Midpoint time.Time
	// Radius is its uncertainty.
	Radius time.Duration
}

// ResetTimeSource is an authenticated time source independent of the
// fleet's NTP (a Roughtime server with a pinned key, or an HSM clock) that a
// reset floor is taken from.
type ResetTimeSource interface {
	// Name names the source in reset records: lower-case letters, digits,
	// '-' and '.', at most 64 characters.
	Name() string
	// ReadTime reads the source.
	ReadTime(ctx context.Context) (TimeReading, error)
	// KeyDigest is the SHA-256 digest of the source's public key, the key
	// hosts pin for it: reset records carry it, so that a host judges the
	// independence of its pinned sources by key and not by name alone.
	KeyDigest() []byte
}

// ResetTarget is what a host reported for its clock-floor reset.
type ResetTarget struct {
	// HostID is the host identity the host's records name.
	HostID string
	// EnrolmentID is the host's current enrolment (hex, 16 bytes).
	EnrolmentID string
	// ChallengeNonce is the 16-byte nonce of the host's RESET challenge.
	ChallengeNonce []byte
	// ClockFloor is the host's clock floor as it reported it with that
	// challenge.
	ClockFloor time.Time
	// Activated is the epoch the host has activated, as it reported it.
	Activated operation.Epoch
	// HostWall is the host's wall clock when it answered.
	HostWall time.Time
	// AppliedCeremonyDigest is the SHA-256 digest of the body of the last
	// ceremony record the host applied, as its verified signed answer
	// reported it (applied_ceremony_digest); empty when it applied none.
	AppliedCeremonyDigest []byte
}

// ResetOrder is a RESET grant to deliver: the reset custody mints it from
// the exact stored reset record (operation.MintResetGrant), never from
// anything else the executor holds.
type ResetOrder struct {
	// Record is the exact stored reset record (ObjectLog.ResetRecord).
	Record []byte
	// TargetNamespace is the Provider's namespace.
	TargetNamespace string
	// Epoch is the epoch the host reported activated with its newest RESET
	// challenge.
	Epoch operation.Epoch
	// HostWall is the host's wall clock with that challenge.
	HostWall time.Time
	// CustodyTime is the authenticated time now (its lower bound).
	CustodyTime time.Time
}

// ResetOutcome is what a host answered, in a verified signed answer, to a
// RESET grant.
type ResetOutcome struct {
	// Applied reports that the host's clock floor is reset by this record:
	// now, or already (the host journalled the record before).
	Applied bool
	// ChallengeGone reports that the host no longer holds the record's
	// challenge (expired, used, or the agent restarted): the request is
	// recorded again with a new challenge.
	ChallengeGone bool
	// Final reports a refusal the host will repeat for this record.
	Final bool
	// Reason is the host's reason, or why no verified answer came.
	Reason string
}

// ResetHosts is the host side of the reset: it draws a host's RESET
// challenge (reading the host's clock floor with it) and delivers a RESET
// grant (the agent-facing reset implements it).
type ResetHosts interface {
	// ResetTarget challenges Host host of Provider p for a reset.
	ResetTarget(ctx context.Context, p ProviderRef, host string) (ResetTarget, error)
	// Reset has the reset custody mint the RESET grant of o and delivers it
	// to Host host of Provider p. An error is no verified answer.
	Reset(ctx context.Context, p ProviderRef, host string, o ResetOrder) (ResetOutcome, error)
}

// resetPoint names a point of the reset executor at which a test may stop
// it.
type resetPoint int

// The reset executor's stop points, in order.
const (
	resetAfterConsume resetPoint = iota + 1
	resetAfterOpen
	resetAfterCertify
	resetAfterAdvance
	resetAfterReset
	resetAfterClose
	resetAfterMove
	resetAfterGrant
)

// ResetExecutor carries out approved clock_floor_reset requests (see the
// comment above). The RecoveryReconciler runs it for every
// clock_floor_reset request when it is set.
type ResetExecutor struct {
	// Restore is the restore executor whose machinery the batches use (its
	// authority, log surveyor, custody, issuer verifier, Provider listing,
	// host evidence, attestation and clocks). Required.
	Restore *RestoreExecutor
	// Hosts draws hosts' RESET challenges and delivers RESET grants.
	// Required.
	Hosts ResetHosts
	// Records reads the stored reset records the grants are minted from.
	// Required.
	Records ResetRecords
	// TimeSources are the authenticated time sources; every one is read
	// and they must agree. At least MinResetTimeSources with distinct
	// names, unless AllowSingleTimeSource is set.
	TimeSources []ResetTimeSource
	// AllowSingleTimeSource accepts a single time source, for development
	// and test installs only: a single source is trusted alone, so a fault
	// or a compromise of that one source sets every reset floor, with no
	// second reading to disagree with it.
	AllowSingleTimeSource bool
	// Window is the batch window (default DefaultResetWindow).
	Window time.Duration
	// Tolerance is the time tolerance (default DefaultResetTimeTolerance).
	Tolerance time.Duration
	// MaxRadius bounds a reading's radius (default DefaultResetMaxRadius).
	MaxRadius time.Duration

	// mu guards seen: when this process first saw each consumed request
	// waiting for a batch (the window runs on this process's clock: it
	// schedules a batch and decides nothing about authority, so a restart
	// that starts it again only delays the batch).
	mu   sync.Mutex
	seen map[string]time.Time
	// failures counts, per batch generation, request and kind of failure,
	// the runs in a row that failed past the batch's generation advance
	// (guarded by mu).
	failures map[string]int

	// hook, when set (tests), is called at each resetPoint; an error
	// stops the executor there.
	hook func(resetPoint) error
}

// firstSeen is when this process first saw request uid waiting for a batch
// (now, the first time it is asked).
func (e *ResetExecutor) firstSeen(uid string, now time.Time) time.Time {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.seen == nil {
		e.seen = map[string]time.Time{}
	}
	at, ok := e.seen[uid]
	if !ok {
		e.seen[uid] = now
		if len(e.seen) > 4*MaxBatchRequests {
			for k, t := range e.seen {
				if now.Sub(t) > 24*time.Hour {
					delete(e.seen, k)
				}
			}
		}
		return now
	}
	return at
}

// The kinds of failure counted per request of a batch.
const (
	failureTime     = "time"
	failureDelivery = "delivery"
)

// noteFailure counts one more run that failed (kind) for request uid of the
// batch of generation g, and returns the count.
func (e *ResetExecutor) noteFailure(g uint64, uid, kind string) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.failures == nil {
		e.failures = map[string]int{}
	}
	k := strconv.FormatUint(g, 10) + "/" + uid + "/" + kind
	e.failures[k]++
	return e.failures[k]
}

// clearFailure forgets the failures (kind) counted for request uid of the
// batch of generation g.
func (e *ResetExecutor) clearFailure(g uint64, uid, kind string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	delete(e.failures, strconv.FormatUint(g, 10)+"/"+uid+"/"+kind)
}

// MinResetTimeSources is the fewest authenticated time sources, with
// distinct names, a reset executor reads unless AllowSingleTimeSource is
// set: a reset floor is taken only where two independent sources agree.
const MinResetTimeSources = 2

// check refuses an incomplete executor, and one with fewer than
// MinResetTimeSources time sources of distinct names unless a single source
// is explicitly allowed.
func (e *ResetExecutor) check() error {
	if e.Restore == nil || e.Hosts == nil || e.Records == nil || len(e.TimeSources) == 0 {
		return errors.New("clock-floor reset executor: a restore executor, a host reset source, a reset record reader and a " +
			"time source are required")
	}
	names, keys := map[string]bool{}, map[string]bool{}
	for _, s := range e.TimeSources {
		if s == nil {
			return errors.New("clock-floor reset executor: a time source is nil")
		}
		names[s.Name()] = true
		k := s.KeyDigest()
		if len(k) != sha256.Size {
			return fmt.Errorf("clock-floor reset executor: time source %s has no key digest", s.Name())
		}
		keys[hex.EncodeToString(k)] = true
	}
	if len(names) != len(e.TimeSources) {
		return errors.New("clock-floor reset executor: two time sources have the same name")
	}
	if len(keys) != len(e.TimeSources) && !mutationOff(guardResetSourceKeys) {
		return errors.New("clock-floor reset executor: two time sources have the same key (one source under two names " +
			"is not two independent sources)")
	}
	if len(names) < MinResetTimeSources && !e.AllowSingleTimeSource && !mutationOff(guardResetTwoSources) {
		return fmt.Errorf("clock-floor reset executor: %d time source configured, at least %d independent sources are required "+
			"(a single source is accepted only in development and test installs)", len(names), MinResetTimeSources)
	}
	return e.Restore.check()
}

// window, tolerance and maxRadius are the effective settings.
func (e *ResetExecutor) window() time.Duration {
	if e.Window > 0 {
		return e.Window
	}
	return DefaultResetWindow
}

func (e *ResetExecutor) tolerance() time.Duration {
	if e.Tolerance > 0 {
		return e.Tolerance
	}
	return DefaultResetTimeTolerance
}

func (e *ResetExecutor) maxRadius() time.Duration {
	if e.MaxRadius > 0 {
		return e.MaxRadius
	}
	return DefaultResetMaxRadius
}

// stop runs the test hook at p.
func (e *ResetExecutor) stop(p resetPoint) error {
	if e.hook == nil {
		return nil
	}
	if err := e.hook(p); err != nil {
		return fmt.Errorf("%w: %w", errRestoreStopped, err)
	}
	return nil
}

// resetRun is one run of the executor over a request.
type resetRun struct {
	e  *ResetExecutor
	rr *restoreRun
	// requests are the install's recovery requests, by uid (read once per
	// run, uncached).
	requests map[string]*infrav1alpha1.FencingRecoveryRequest
}

// Run carries the clock_floor_reset request fr as far as it can now and
// returns its evaluated status.
func (e *ResetExecutor) Run(ctx context.Context, r *RecoveryReconciler, fr *infrav1alpha1.FencingRecoveryRequest) RecoveryEvaluation {
	x := e.Restore
	digest, err := SpecDigest(fr.Spec)
	if err != nil {
		return r.Evaluate(ctx, fr)
	}
	x.noteAPIService(ctx, r.APIReader)
	run := &resetRun{e: e, rr: &restoreRun{x: x, r: r, fr: fr, st: *fr.Status.DeepCopy()}}
	run.rr.st.ObservedGeneration, run.rr.st.SpecDigest = fr.Generation, digest
	phase := fr.Status.Phase
	if phase == "" {
		phase = infrav1alpha1.PhasePending
	}
	uid := string(fr.UID)
	w, err := x.observeWorld(ctx, r, uid, digest, nil)
	if err != nil {
		return run.rr.transient(phase, err)
	}
	bv, err := batchViewOf(w)
	if err != nil {
		return run.rr.transient(phase, err)
	}
	if b, ok := bv.batchOf(uid); ok {
		return run.carry(ctx, w, bv, b)
	}
	if bv.open != nil && !mutationOff(guardResetOneBatch) {
		// Another batch is open: this request is neither consumed nor
		// batched until it is closed.
		return run.wait(phase, fmt.Sprintf("generation batch %d is open; the request joins the next batch once it is closed",
			bv.open.Generation))
	}
	if !w.consumedIn(uid, coveredProviders(fr)) {
		ev := r.evaluateWith(ctx, fr, evalSources{log: restoreLog{a: x.Authority, w: w}, lists: r.Client})
		if ev.Status.Phase != infrav1alpha1.PhaseApproved || ev.Transient != nil {
			return ev
		}
		run.rr.st = ev.Status
		if reason, final := run.preconditions(ctx, w, fr); reason != "" {
			if final {
				return run.rr.out(infrav1alpha1.PhaseRejected, metav1.ConditionFalse, ReasonPreconditionFailed, reason, 0)
			}
			return run.rr.out(infrav1alpha1.PhaseApproved, metav1.ConditionFalse, ReasonPreconditionFailed, reason, restoreRequeue)
		}
		wr := *w
		wr.restored = coveredProviders(fr)
		co, err := x.consumeWith(ctx, r, fr, &wr, consumeOptions{appendRecords: true})
		switch {
		case err != nil:
			return run.rr.transient(infrav1alpha1.PhaseApproved, err)
		case co.settle > 0:
			return run.rr.out(infrav1alpha1.PhaseApproved, metav1.ConditionFalse, ReasonAPIServiceSettling,
				"waiting for the v1alpha1 APIService to stay unchanged for the settle interval", co.settle)
		case co.record == nil:
			return co.ev
		}
		run.rr.st = co.ev.Status
		if err := e.stop(resetAfterConsume); err != nil {
			return run.rr.transient(infrav1alpha1.PhaseApproved, err)
		}
		if w, err = x.observeWorld(ctx, r, uid, digest, nil); err != nil {
			return run.rr.transient(infrav1alpha1.PhaseApproved, err)
		}
		if bv, err = batchViewOf(w); err != nil {
			return run.rr.transient(infrav1alpha1.PhaseApproved, err)
		}
	}
	run.rr.step(infrav1alpha1.StepConsumed)
	return run.collect(ctx, w, bv)
}

// wait is an evaluation of a request that waits for a batch.
func (run *resetRun) wait(phase infrav1alpha1.FencingRecoveryPhase, msg string) RecoveryEvaluation {
	if phase == infrav1alpha1.PhasePending {
		phase = infrav1alpha1.PhaseApproved
	}
	return run.rr.out(phase, metav1.ConditionFalse, ReasonBatching, msg, restoreRequeue)
}

// preconditions says why an approved request cannot be consumed now (""
// when it can); final when it never can.
func (run *resetRun) preconditions(ctx context.Context, w *restoreWorld, fr *infrav1alpha1.FencingRecoveryRequest) (string, bool) {
	x, r := run.e.Restore, run.rr.r
	other, err := x.otherCeremonyWhere(ctx, r, w, func(o *infrav1alpha1.FencingRecoveryRequest) bool {
		return o.Spec.Action != infrav1alpha1.ActionClockFloorReset
	})
	if err != nil {
		return err.Error(), false
	}
	if other != "" && !mutationOff(guardResetNoRestore) {
		return "the restore ceremony of request " + other + " is in progress; one ceremony runs at a time", false
	}
	for _, p := range w.all() {
		if why := x.otherHealthy(w, p); why != "" && !mutationOff(guardResetOthersHealthy) {
			return fmt.Sprintf("fencing Provider %s/%s is held for an authority log reason (%s); a reset batch advances every "+
				"Provider's log", p.Namespace, p.Name, why), false
		}
	}
	params := fr.Spec.Parameters
	if params == nil || params.ClockFloorReset == nil {
		return "the request names no host", true
	}
	host := &infrav1beta1.Host{}
	if err := r.APIReader.Get(ctx, client.ObjectKey{Namespace: fr.Namespace, Name: params.ClockFloorReset.Host}, host); err != nil {
		if apierrors.IsNotFound(err) {
			return fmt.Sprintf("Host %s/%s does not exist", fr.Namespace, params.ClockFloorReset.Host), true
		}
		return fmt.Sprintf("read Host %s/%s: %v", fr.Namespace, params.ClockFloorReset.Host, err), false
	}
	if host.Spec.ProviderRef.Name != fr.Spec.ProviderRef.Name && !mutationOff(guardResetHostOfProvider) {
		return fmt.Sprintf("Host %s/%s is not a Host of Provider %s", fr.Namespace, host.Name, fr.Spec.ProviderRef.Name), true
	}
	p := ProviderRef{Namespace: fr.Namespace, Name: fr.Spec.ProviderRef.Name, UID: fr.Spec.ProviderUID}
	target, err := run.e.Hosts.ResetTarget(ctx, p, host.Name)
	if err != nil {
		return fmt.Sprintf("challenge Host %s/%s for a reset: %v", fr.Namespace, host.Name, err), false
	}
	floor, _, err := run.e.authenticatedFloor(ctx)
	if err != nil {
		return err.Error(), false
	}
	if reason := run.e.checkTarget(target, params.ClockFloorReset.ObservedFloor.Time, floor); reason != "" {
		return reason, true
	}
	return "", false
}

// custodySources are the time sources a reset floor was taken from, as a
// reset record names them.
type custodySources struct {
	// names are the sources' names, sorted and joined by commas.
	names string
	// keys are the SHA-256 digests (hex) of their public keys, in the order
	// of names.
	keys []string
}

// authenticatedFloor reads every time source and returns the reset floor:
// the earliest lower bound (midpoint - radius) of the readings, which must
// each be precise to MaxRadius and agree pairwise within their radii and
// the tolerance; and the sources (custodySources).
func (e *ResetExecutor) authenticatedFloor(ctx context.Context) (time.Time, custodySources, error) {
	var floor time.Time
	var names []string
	var reads []TimeReading
	digests := map[string][]byte{}
	for _, s := range e.TimeSources {
		name := s.Name()
		if !validSourceName(name) {
			return time.Time{}, custodySources{}, fmt.Errorf("the time source name %q is not a lower-case name", name)
		}
		rd, err := s.ReadTime(ctx)
		if err != nil {
			return time.Time{}, custodySources{}, fmt.Errorf("read the authenticated time from %s: %w", name, err)
		}
		if (rd.Radius < 0 || rd.Radius > e.maxRadius()) && !mutationOff(guardResetTimeRadius) {
			return time.Time{}, custodySources{}, fmt.Errorf("the authenticated time from %s has a radius of %s, above %s", name, rd.Radius,
				e.maxRadius())
		}
		for i, o := range reads {
			gap := rd.Midpoint.Sub(o.Midpoint)
			if gap < 0 {
				gap = -gap
			}
			if gap > rd.Radius+o.Radius+e.tolerance() && !mutationOff(guardResetTimeAgreement) {
				return time.Time{}, custodySources{}, fmt.Errorf("the authenticated times from %s and %s disagree by %s", names[i], name, gap)
			}
		}
		lo := rd.Midpoint.Add(-rd.Radius)
		if floor.IsZero() || lo.Before(floor) {
			floor = lo
		}
		names = append(names, name)
		reads = append(reads, rd)
		digests[name] = s.KeyDigest()
	}
	if len(reads) == 0 {
		return time.Time{}, custodySources{}, errors.New("no authenticated time source is configured")
	}
	sorted := slices.Clone(names)
	slices.Sort(sorted)
	keys := make([]string, 0, len(sorted))
	for _, n := range sorted {
		keys = append(keys, hex.EncodeToString(digests[n]))
	}
	return floor.UTC(), custodySources{names: strings.Join(sorted, ","), keys: keys}, nil
}

// validSourceName reports whether n is a time source name a reset record
// may carry.
func validSourceName(n string) bool {
	if n == "" || len(n) > maxSourceNameLen {
		return false
	}
	for _, c := range n {
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' && c != '.' {
			return false
		}
	}
	return true
}

// checkTarget says why target cannot be reset to floor ("" when it can):
// its challenge nonce is not 16 bytes, its clock floor is below the floor
// the request observed (a floor only rises: another host, or one reset
// since), or not ahead of the authenticated time by ResetMinLead (nothing
// to reset: a smaller lead is waited out).
func (e *ResetExecutor) checkTarget(target ResetTarget, observed, floor time.Time) string {
	if len(target.ChallengeNonce) != resetNonceLen {
		return "the host's RESET challenge nonce is not 16 bytes"
	}
	if target.ClockFloor.Before(observed) && !mutationOff(guardResetObservedFloor) {
		return fmt.Sprintf("the host's clock floor %s is below the floor the request observed (%s)",
			target.ClockFloor.UTC().Format(time.RFC3339), observed.UTC().Format(time.RFC3339))
	}
	if !target.ClockFloor.After(floor.Add(ResetMinLead)) && !mutationOff(guardResetFloorAhead) {
		return fmt.Sprintf("the host's clock floor %s is not ahead of the authenticated time %s; there is nothing to reset",
			target.ClockFloor.UTC().Format(time.RFC3339), floor.Format(time.RFC3339))
	}
	return ""
}

// consumedIn reports whether a log of the Providers ps records request uid
// as consumed.
func (w *restoreWorld) consumedIn(uid string, ps []ProviderRef) bool {
	for _, p := range ps {
		if w.surveys[p.UID].Consumed[uid] {
			return true
		}
	}
	return false
}

// consumedRecordOf is request uid's request_consumed record in the log of
// Provider providerUID (nil when it cannot be read there).
func consumedRecordOf(w *restoreWorld, providerUID, uid string) *ConsumedRequest {
	for _, r := range w.surveys[providerUID].Records {
		if r.Kind == LogRecordRequestConsumed && r.Consumed != nil && r.Consumed.RequestUID == uid {
			c := *r.Consumed
			c.Approvals = slices.Clone(r.Consumed.Approvals)
			return &c
		}
	}
	return nil
}

// loadRequests reads the install's recovery requests uncached, once per run.
func (run *resetRun) loadRequests(ctx context.Context) error {
	if run.requests != nil {
		return nil
	}
	list := &infrav1alpha1.FencingRecoveryRequestList{}
	if err := run.rr.r.APIReader.List(ctx, list); err != nil {
		return fmt.Errorf("list the recovery requests: %w", err)
	}
	run.requests = map[string]*infrav1alpha1.FencingRecoveryRequest{}
	for i := range list.Items {
		run.requests[string(list.Items[i].UID)] = &list.Items[i]
	}
	return nil
}

// collect is the step of a consumed request that no batch names yet: it
// waits for the window, then opens the batch of every such request.
func (run *resetRun) collect(ctx context.Context, w *restoreWorld, bv batchView) RecoveryEvaluation {
	e, x, fr := run.e, run.e.Restore, run.rr.fr
	now := x.clock()
	if !now.Before(fr.Spec.NotAfter.Time) && !mutationOff(guardResetPendingExpires) {
		return run.rr.out(infrav1alpha1.PhaseExpired, metav1.ConditionFalse, ReasonExpired,
			"notAfter passed before the request's batch opened; nothing was signed for it", 0)
	}
	if err := run.loadRequests(ctx); err != nil {
		return run.rr.transient(infrav1alpha1.PhaseApproved, err)
	}
	var pending []*infrav1alpha1.FencingRecoveryRequest
	var first time.Time
	openAt := time.Time{}
	for _, o := range run.requests {
		u := string(o.UID)
		if o.Spec.Action != infrav1alpha1.ActionClockFloorReset || bv.named[u] || (o.Status.Phase.Terminal() && u != string(fr.UID)) {
			continue
		}
		if !now.Before(o.Spec.NotAfter.Time) {
			continue
		}
		if !w.consumedIn(u, coveredProviders(o)) {
			continue
		}
		if at := e.firstSeen(u, now); first.IsZero() || at.Before(first) {
			first = at
		}
		if bound := o.Spec.NotAfter.Add(-e.window()); openAt.IsZero() || bound.Before(openAt) {
			openAt = bound
		}
		pending = append(pending, o)
	}
	if !slices.ContainsFunc(pending, func(o *infrav1alpha1.FencingRecoveryRequest) bool { return o.UID == fr.UID }) {
		pending = append(pending, fr)
		if at := e.firstSeen(string(fr.UID), now); first.IsZero() || at.Before(first) {
			first = at
		}
	}
	if byWindow := first.Add(e.window()); openAt.IsZero() || byWindow.Before(openAt) {
		openAt = byWindow
	}
	if now.Before(openAt) && !mutationOff(guardResetWindow) {
		return run.rr.out(infrav1alpha1.PhaseApproved, metav1.ConditionFalse, ReasonBatching,
			fmt.Sprintf("consumed; collected into the clock-floor reset batch that opens at %s (%d requests so far)",
				openAt.UTC().Format(time.RFC3339), len(pending)), min(openAt.Sub(now)+time.Second, restoreRequeue))
	}
	// Open the batch: the lead is the request with the latest notAfter.
	slices.SortFunc(pending, func(a, b *infrav1alpha1.FencingRecoveryRequest) int {
		return strings.Compare(string(a.UID), string(b.UID))
	})
	lead := pending[0]
	for _, o := range pending[1:] {
		if o.Spec.NotAfter.After(lead.Spec.NotAfter.Time) {
			lead = o
		}
	}
	if len(pending) > MaxBatchRequests {
		pending = pending[:MaxBatchRequests]
		if !slices.Contains(pending, lead) {
			pending[len(pending)-1] = lead
		}
	}
	uids := make([]string, 0, len(pending))
	for _, o := range pending {
		uids = append(uids, string(o.UID))
	}
	slices.Sort(uids)
	leadDigest, err := SpecDigest(lead.Spec)
	if err != nil {
		return run.rr.transient(infrav1alpha1.PhaseApproved, err)
	}
	wl := *w
	wl.uid, wl.digest = string(lead.UID), leadDigest
	pl, err := x.plan(ctx, run.rr.r.APIReader, &wl, lead)
	if err != nil {
		return run.rr.transient(infrav1alpha1.PhaseApproved, fmt.Errorf("propose the batch's generation: %w", err))
	}
	b := GenerationBatchOpen{Generation: pl.g, Cause: CauseClockFloorReset, RequestUIDs: uids, LeadRequestUID: string(lead.UID)}
	for _, p := range w.all() {
		if _, err := x.Authority.OpenGenerationBatch(ctx, p.UID, b); err != nil {
			return run.rr.transient(infrav1alpha1.PhaseApproved, fmt.Errorf("open generation batch %d in Provider %s/%s's log: %w",
				b.Generation, p.Namespace, p.Name, err))
		}
		if err := e.stop(resetAfterOpen); err != nil {
			return run.rr.transient(infrav1alpha1.PhaseApproved, err)
		}
	}
	if w, err = x.observeWorld(ctx, run.rr.r, w.uid, w.digest, nil); err != nil {
		return run.rr.transient(infrav1alpha1.PhaseApproved, err)
	}
	if bv, err = batchViewOf(w); err != nil {
		return run.rr.transient(infrav1alpha1.PhaseApproved, err)
	}
	return run.carry(ctx, w, bv, b)
}
