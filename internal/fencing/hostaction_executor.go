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

// The host action executor carries out approved host action requests
// (quarantine, fence, jump_approval, reenrol; development builds with the
// fencing authority only). They need no new authority generation and one
// approver besides the requester; the evaluation up to Approved is the one
// every request kind gets (authorisation by SubjectAccessReview, the seal,
// the recovery policy and its continuity, distinct approvers).
//
// Order, with the authority log first at every step:
//
//  1. An approved request whose hosts pass the action's preconditions is
//     consumed: under the Provider's evaluation lock the request is read
//     again uncached, evaluated in full (approvals listed uncached), and a
//     request_consumed record appended to the target Provider's log. From
//     then on the request is Executing and is never consumed again.
//  2. A fence then records its counter floor in a Provider-level host
//     action record (one above every counter the floor record and the Lease
//     name), and forces a new acquisition of the Provider's epoch only while
//     the term's epoch is below that floor (its reservation record lands in
//     the log before the Lease is moved). Checkpoints carry the floor, and a
//     restarted manager's new term reserved its epoch after the record, so a
//     fence is acquired at most once.
//  3. Each host, at its next verified answer, gets a host_action record in
//     the log naming the host, the enrolment and (for a quarantine or a
//     jump approval) the store from that signed answer, before anything is
//     sent to it or done for it. The first record of a host is the one the
//     action follows.
//  4. The effect: a quarantine or a jump approval is an administrative
//     grant delivered to the host (a jump approval carries its record); a
//     fence is the activation of the new epoch, which every host goes
//     through; a re-enrolment requests the Host's re-key window by the exact
//     value its record names, and a new enrolment is then requested and
//     approved as every re-key is.
//  5. A host is applied when the effect is shown: the administrative
//     answer (QUARANTINED, or APPLIED for a jump approval), an epoch at or
//     above the fence's floor activated, or the re-key window requested
//     (for a re-enrolment, applied means the window was requested, not that
//     the host was enrolled again). The request is
//     Completed when every host is applied, Failed when one failed for good
//     or had not completed by the request's notAfter.
//
// Nothing about a host is trusted from status: after a manager restart the
// consumption and the records are read from the log again, every host is
// pending again, and each completes at its next answer (a quarantined host
// answers the grant again with QUARANTINED, a held jump approval with
// ALREADY_APPLIED, a restarted manager's term re-activates every host at a
// new epoch above the fence's floor, a re-enrolled Host shows its window).
// Checkpoints carry a request's per-host records and fence floor until the
// request's finished record (written before its status ends), and only that
// it finished afterwards: a restarted run acts on each host only as its
// first record says (a quarantine always names the store it was approved
// for), never acquires a fence twice, and never acts on a finished request.

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"sort"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	infrav1alpha1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1alpha1"
	infrav1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/operation"
)

// HostAction reports whether a is a host action this executor carries out.
func HostAction(a infrav1alpha1.FencingRecoveryAction) bool {
	switch a {
	case infrav1alpha1.ActionQuarantine, infrav1alpha1.ActionFence, infrav1alpha1.ActionJumpApproval, infrav1alpha1.ActionReenrol:
		return true
	}
	return false
}

// HostActionRecordReader reads the exact stored SignedBlob of a record of a
// Provider's authority log (ObjectLog.RecordBlob).
type HostActionRecordReader interface {
	// RecordBlob returns the stored record at pos of providerUID's log.
	RecordBlob(ctx context.Context, providerUID string, pos LogPosition) ([]byte, error)
}

// HostActionView is what a verified answer of a host in fencing mode shows,
// as the host attestation driver hands it to the executor.
type HostActionView struct {
	// EnrolmentID is the host's active enrolment (16 bytes).
	EnrolmentID []byte
	// StoreID is the host's operation store (16 bytes).
	StoreID []byte
	// Activated is the epoch the host activated, as its signed answer
	// reports it (zero when not known).
	Activated operation.Epoch
}

// HostActionAttempt is one administrative grant a host is to receive now.
type HostActionAttempt struct {
	// Action is HostActionQuarantine or HostActionJumpApproval.
	Action string
	// RequestUID and SpecDigest (32 bytes) name the request.
	RequestUID string
	SpecDigest []byte
	// TargetNamespace is the Provider's namespace.
	TargetNamespace string
	// EnrolmentID and StoreID are those the host's record names.
	EnrolmentID []byte
	StoreID     []byte
	// Epoch is the epoch the grant is issued under: the term's, whose
	// counter is the record's target counter for a jump approval.
	Epoch operation.Epoch
	// EALSeq is the log head's sequence number at or after the record.
	EALSeq uint64
	// Record is the stored SignedBlob of the host's record, for a jump
	// approval (nil for a quarantine).
	Record []byte
}

// Host action execution reasons (the Execution condition).
const (
	// ReasonHostActionsPending: hosts have not answered with the effect
	// yet.
	ReasonHostActionsPending = "HostActionsPending"
	// ReasonHostActionFailed: a host's action failed for good.
	ReasonHostActionFailed = "HostActionFailed"
)

// Pacing of the attempts on one host.
const (
	// hostActionRetryMin is the first wait after an attempt that did not
	// complete; each further one doubles it.
	hostActionRetryMin = 5 * time.Second
	// hostActionRetryMax bounds the wait.
	hostActionRetryMax = 5 * time.Minute
	// hostActionRequeue is how soon an executing request is evaluated
	// again.
	hostActionRequeue = 15 * time.Second
)

// HostActionExecutor carries out approved host action requests (see the
// comment at the top of this file). The RecoveryReconciler runs it for every
// host action request when it is set; the host attestation driver hands it
// every verified answer of a host in fencing mode.
type HostActionExecutor struct {
	// Authority is the fencing authority.
	Authority *Authority
	// Records reads stored records (a jump approval carries its record).
	Records HostActionRecordReader
	// Client reads Hosts and opens a re-enrolled Host's re-key window.
	Client client.Client
	// RekeyTaken, when set, reports whether the enrolment state of Host
	// namespace/name took the exact re-key request value (its open window's
	// value, or the last value it used or refused).
	RekeyTaken func(ctx context.Context, namespace, name, value string) (bool, error)
	// SettleInterval replaces APIServiceSettleInterval when not 0 (tests).
	SettleInterval time.Duration
	// Now is the wall clock (default time.Now); Monotonic the clock of the
	// settle interval and of the pacing (default time.Now).
	Now       func() time.Time
	Monotonic func() time.Time

	seen apiServiceSeen
	mu   sync.Mutex
	runs map[string]*hostActionRun
}

// hostActionRun is the execution of one consumed request.
type hostActionRun struct {
	uid       string
	request   types.NamespacedName
	action    string
	digest    string
	provider  ProviderRef
	notAfter  time.Time
	target    uint64
	fence     uint64
	hosts     map[string]*hostActionHost
	recordsAt time.Time
}

// hostActionHost is one host's progress.
type hostActionHost struct {
	step    infrav1alpha1.RecoveryHostStep
	reason  string
	final   bool
	record  *LogRecord
	retryAt time.Time
	backoff time.Duration
	busy    bool
	// windowOpened reports that the re-key window was requested for the
	// record's enrolment.
	windowOpened bool
}

// clock is the wall clock.
func (x *HostActionExecutor) clock() time.Time {
	if x.Now != nil {
		return x.Now()
	}
	return time.Now()
}

// monotonic is the pacing clock.
func (x *HostActionExecutor) monotonic() time.Time {
	if x.Monotonic != nil {
		return x.Monotonic()
	}
	return time.Now()
}

// settleInterval is the effective settle interval.
func (x *HostActionExecutor) settleInterval() time.Duration {
	if x.SettleInterval > 0 {
		return x.SettleInterval
	}
	return APIServiceSettleInterval
}

// check refuses an incomplete executor.
func (x *HostActionExecutor) check() error {
	if x.Authority == nil || x.Records == nil || x.Client == nil {
		return errors.New("host action executor: an authority, a record reader and a client are required")
	}
	return nil
}

// hostsOf returns the hosts fr names: spec.hosts, or for a jump approval
// the host its parameters name (spec.hosts empty or exactly that host). An
// empty result with a message is an invalid request.
func hostsOf(fr *infrav1alpha1.FencingRecoveryRequest) ([]string, string) {
	hosts := slices.Clone(fr.Spec.Hosts)
	if fr.Spec.Action == infrav1alpha1.ActionJumpApproval {
		p := fr.Spec.Parameters
		if p == nil || p.JumpApproval == nil || p.JumpApproval.Host == "" || p.JumpApproval.TargetCounter <= 0 {
			return nil, "a jump approval names its host and a positive target counter in parameters.jumpApproval"
		}
		if len(hosts) > 1 || (len(hosts) == 1 && hosts[0] != p.JumpApproval.Host) {
			return nil, "a jump approval's hosts must be empty or exactly parameters.jumpApproval.host"
		}
		hosts = []string{p.JumpApproval.Host}
	}
	if len(hosts) == 0 {
		return nil, "a host action names its hosts"
	}
	slices.Sort(hosts)
	return slices.Compact(hosts), ""
}

// hostActionPass is one evaluation of a host action request.
type hostActionPass struct {
	x  *HostActionExecutor
	r  *RecoveryReconciler
	fr *infrav1alpha1.FencingRecoveryRequest
	st infrav1alpha1.FencingRecoveryRequestStatus
}

// out is the evaluation of the pass: phase, the Execution condition, and
// when to look again (0: never).
func (p *hostActionPass) out(phase infrav1alpha1.FencingRecoveryPhase, cs metav1.ConditionStatus, reason, msg string,
	requeue time.Duration) RecoveryEvaluation {
	p.st.Phase = phase
	meta.SetStatusCondition(&p.st.Conditions, metav1.Condition{Type: RecoveryConditionExecution, Status: cs, Reason: reason,
		Message: msg, ObservedGeneration: p.fr.Generation, LastTransitionTime: metav1.NewTime(p.x.clock())})
	return RecoveryEvaluation{Status: p.st, RequeueAfter: requeue}
}

// transient keeps phase and retries with back-off.
func (p *hostActionPass) transient(phase infrav1alpha1.FencingRecoveryPhase, err error) RecoveryEvaluation {
	ev := p.out(phase, metav1.ConditionFalse, ReasonExecuting, err.Error(), 0)
	ev.Transient = err
	return ev
}

// Run carries the host action request fr as far as it can now and returns
// its evaluated status.
func (x *HostActionExecutor) Run(ctx context.Context, r *RecoveryReconciler, fr *infrav1alpha1.FencingRecoveryRequest) RecoveryEvaluation {
	p := &hostActionPass{x: x, r: r, fr: fr}
	digest, err := SpecDigest(fr.Spec)
	if err != nil {
		return r.Evaluate(ctx, fr)
	}
	x.noteAPIService(ctx, r.APIReader)
	hist, err := x.Authority.RecoveryHistory(ctx, fr.Spec.ProviderUID)
	if err != nil {
		if fr.Status.Phase == infrav1alpha1.PhaseExecuting {
			p.st = *fr.Status.DeepCopy()
			return p.transient(infrav1alpha1.PhaseExecuting, err)
		}
		// The evaluation reports a log it cannot read.
		return r.Evaluate(ctx, fr)
	}
	if hist.Consumed[string(fr.UID)] {
		if spec, ok := hist.ConsumedSpec[string(fr.UID)]; ok && spec != digest && !mutationOff(guardHostActionConsumedSpec) {
			p.st = *fr.Status.DeepCopy()
			return p.out(infrav1alpha1.PhaseFailed, metav1.ConditionFalse, ReasonExecutionFailed,
				"the authority log consumed this request with another spec", 0)
		}
		p.st = *fr.Status.DeepCopy()
		p.st.ObservedGeneration, p.st.SpecDigest = fr.Generation, digest
		completed, finished, err := x.Authority.HostActionFinished(ctx, fr.Spec.ProviderUID, string(fr.UID))
		switch {
		case err != nil:
			return p.transient(infrav1alpha1.PhaseExecuting, err)
		case finished && !mutationOff(guardHostActionFinishedRecorded):
			// The log ended the request (a status write that did not land,
			// or a restart): it is never acted on again.
			x.forget(string(fr.UID))
			if completed {
				return p.out(infrav1alpha1.PhaseCompleted, metav1.ConditionTrue, ReasonCompleted,
					"the authority log records that the action took effect on every host", 0)
			}
			return p.out(infrav1alpha1.PhaseFailed, metav1.ConditionFalse, ReasonHostActionFailed,
				"the authority log records that the action did not take effect on every host", 0)
		}
		return p.execute(ctx, digest)
	}
	ev := r.Evaluate(ctx, fr)
	if ev.Status.Phase != infrav1alpha1.PhaseApproved || ev.Transient != nil {
		return ev
	}
	p.st = ev.Status
	hosts, invalid := hostsOf(fr)
	if invalid != "" {
		return p.out(infrav1alpha1.PhaseRejected, metav1.ConditionFalse, ReasonPreconditionFailed, invalid, 0)
	}
	if reason, final := x.preconditions(ctx, fr, hosts); reason != "" {
		if final {
			return p.out(infrav1alpha1.PhaseRejected, metav1.ConditionFalse, ReasonPreconditionFailed, reason, 0)
		}
		return p.out(infrav1alpha1.PhaseApproved, metav1.ConditionFalse, ReasonPreconditionFailed, reason, hostActionRequeue)
	}
	settle, consumed, cev, err := x.consume(ctx, r, fr)
	switch {
	case err != nil:
		return p.transient(infrav1alpha1.PhaseApproved, err)
	case settle > 0:
		return p.out(infrav1alpha1.PhaseApproved, metav1.ConditionFalse, ReasonAPIServiceSettling,
			"waiting for the v1alpha1 APIService to stay unchanged for the settle interval", settle)
	case !consumed:
		return cev
	}
	p.st = cev.Status
	return p.execute(ctx, digest)
}

// preconditions says why an approved request cannot be consumed now (""
// when it can); final when it never can. Every host must be a Host of the
// target Provider; a fence needs the Provider not held; a jump approval
// needs the term's epoch counter to be the target counter (the epoch the
// host refuses as too large a jump).
func (x *HostActionExecutor) preconditions(ctx context.Context, fr *infrav1alpha1.FencingRecoveryRequest, hosts []string) (string, bool) {
	for _, h := range hosts {
		host := &infrav1beta1.Host{}
		if err := x.Client.Get(ctx, types.NamespacedName{Namespace: fr.Namespace, Name: h}, host); err != nil {
			if client.IgnoreNotFound(err) != nil {
				return fmt.Sprintf("read Host %s/%s: %v", fr.Namespace, h, err), false
			}
			return fmt.Sprintf("Host %s/%s does not exist", fr.Namespace, h), true
		}
		if host.Spec.ProviderRef.Name != fr.Spec.ProviderRef.Name && !mutationOff(guardHostActionHostOfProvider) {
			return fmt.Sprintf("Host %s/%s belongs to another Provider", fr.Namespace, h), true
		}
	}
	switch fr.Spec.Action {
	case infrav1alpha1.ActionFence:
		if st := x.Authority.Evaluate(ctx, fr.Spec.ProviderUID); st.Held {
			return fmt.Sprintf("the Provider is held (%s); a fence acquires a new epoch, which a held Provider cannot", st.Reason), false
		}
	case infrav1alpha1.ActionJumpApproval:
		target := uint64(fr.Spec.Parameters.JumpApproval.TargetCounter) // #nosec G115 -- checked positive by hostsOf
		st := x.Authority.Evaluate(ctx, fr.Spec.ProviderUID)
		switch {
		case st.Held:
			return fmt.Sprintf("the Provider is held (%s)", st.Reason), false
		case st.Epoch.Counter > target && !mutationOff(guardHostActionJumpTarget):
			return fmt.Sprintf("the term's epoch counter %d is past the target counter %d", st.Epoch.Counter, target), true
		case st.Epoch.Counter != target && !mutationOff(guardHostActionJumpTarget):
			return fmt.Sprintf("the term's epoch counter is %d, not the target counter %d", st.Epoch.Counter, target), false
		}
	}
	return "", false
}

// noteAPIService records the APIService version this term saw first.
func (x *HostActionExecutor) noteAPIService(ctx context.Context, r client.Reader) {
	if rv, err := apiServiceRV(ctx, r); err == nil {
		x.seen.note(x.term(), rv, x.monotonic())
	}
}

// term is the authority's current term nonce ("" when none).
func (x *HostActionExecutor) term() string {
	n, ok := x.Authority.cfg.Lock.Term()
	if !ok {
		return ""
	}
	return n
}

// consume consumes fr (see the file comment): the APIService read before
// and after, unchanged and settled; the request read uncached; the full
// evaluation under the Provider's evaluation lock; the request_consumed
// record. It returns how long to wait for the APIService to settle, or
// whether it consumed, with the evaluation it took.
func (x *HostActionExecutor) consume(ctx context.Context, r *RecoveryReconciler,
	fr *infrav1alpha1.FencingRecoveryRequest) (time.Duration, bool, RecoveryEvaluation, error) {
	rv, err := apiServiceRV(ctx, r.APIReader)
	if err != nil {
		return 0, false, RecoveryEvaluation{}, err
	}
	if since := x.seen.note(x.term(), rv, x.monotonic()); since < x.settleInterval() && !mutationOff(guardHostActionAPIService) {
		return x.settleInterval() - since, false, RecoveryEvaluation{}, nil
	}
	unlock := x.Authority.lockProviders([]string{fr.Spec.ProviderUID})
	defer unlock()
	fresh := &infrav1alpha1.FencingRecoveryRequest{}
	if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(fr), fresh); err != nil {
		return 0, false, RecoveryEvaluation{}, fmt.Errorf("read the request uncached: %w", err)
	}
	if fresh.UID != fr.UID {
		return 0, false, RecoveryEvaluation{}, errors.New("the request was replaced by another of the same name")
	}
	ev := r.evaluateWith(ctx, fresh, evalSources{log: lockedLog{a: x.Authority}, lists: r.APIReader})
	if ev.Status.Phase != infrav1alpha1.PhaseApproved || ev.Transient != nil {
		return 0, false, ev, nil
	}
	after, err := apiServiceRV(ctx, r.APIReader)
	if err != nil {
		return 0, false, RecoveryEvaluation{}, err
	}
	if after != rv && !mutationOff(guardHostActionAPIService) {
		return 0, false, RecoveryEvaluation{}, errAPIServiceChanged
	}
	c, err := ConsumedRecord(r.InstallID, fresh, ev)
	if err != nil {
		return 0, false, RecoveryEvaluation{}, err
	}
	if _, err := x.Authority.consumeRequestLocked(ctx, fr.Spec.ProviderUID, c); err != nil {
		return 0, false, RecoveryEvaluation{}, fmt.Errorf("consume the request in the Provider's log: %w", err)
	}
	return 0, true, ev, nil
}

// lockedLog is the recovery log for an evaluation whose caller holds the
// Provider's evaluation lock.
type lockedLog struct{ a *Authority }

// RecoveryHistory implements RecoveryLog.
func (l lockedLog) RecoveryHistory(ctx context.Context, providerUID string) (RecoveryHistory, error) {
	return l.a.recoveryHistoryLocked(ctx, providerUID)
}

// RecordRecoveryPolicy implements RecoveryLog.
func (l lockedLog) RecordRecoveryPolicy(ctx context.Context, providerUID string, observed RecoveryPolicy,
	now time.Time) (RecoveryPolicy, error) {
	return l.a.recordRecoveryPolicyLocked(ctx, providerUID, observed, now)
}

// execute carries a consumed request on: the run (re-read from the log after
// a restart), a fence's forced acquisition, the re-key windows, and the
// status from the hosts' progress.
func (p *hostActionPass) execute(ctx context.Context, digest string) RecoveryEvaluation {
	x, fr := p.x, p.fr
	run, err := x.runOf(ctx, fr, digest)
	if err != nil {
		return p.transient(infrav1alpha1.PhaseExecuting, err)
	}
	if run.action == HostActionFence && run.fence == 0 {
		floor, err := x.Authority.AcquireFence(ctx, run.provider.UID, run.uid, run.digest)
		if err != nil {
			return p.transient(infrav1alpha1.PhaseExecuting, fmt.Errorf("fence: %w", err))
		}
		x.mu.Lock()
		run.fence = floor
		x.mu.Unlock()
	}
	if run.action == HostActionReenrol {
		x.openWindows(ctx, run)
	}
	return p.status(ctx, run)
}

// runOf returns the run of fr, creating it (and reading the request's host
// action records from the log) when this process has none.
func (x *HostActionExecutor) runOf(ctx context.Context, fr *infrav1alpha1.FencingRecoveryRequest, digest string) (*hostActionRun, error) {
	x.mu.Lock()
	if x.runs == nil {
		x.runs = map[string]*hostActionRun{}
	}
	run := x.runs[string(fr.UID)]
	x.mu.Unlock()
	if run != nil {
		return run, nil
	}
	hosts, invalid := hostsOf(fr)
	if invalid != "" {
		return nil, errors.New(invalid)
	}
	recs, err := x.Authority.HostActionRecords(ctx, fr.Spec.ProviderUID, string(fr.UID))
	if err != nil {
		return nil, err
	}
	run = &hostActionRun{uid: string(fr.UID), request: client.ObjectKeyFromObject(fr), action: string(fr.Spec.Action), digest: digest,
		provider: ProviderRef{Namespace: fr.Namespace, Name: fr.Spec.ProviderRef.Name, UID: fr.Spec.ProviderUID},
		notAfter: fr.Spec.NotAfter.Time, hosts: map[string]*hostActionHost{}, recordsAt: x.clock()}
	if fr.Spec.Action == infrav1alpha1.ActionJumpApproval {
		run.target = uint64(fr.Spec.Parameters.JumpApproval.TargetCounter) // #nosec G115 -- checked positive by hostsOf
	}
	for _, h := range hosts {
		hh := &hostActionHost{step: infrav1alpha1.HostStepPending}
		if rec, ok := recs[h]; ok {
			hh.record = &rec
		}
		run.hosts[h] = hh
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	if cur := x.runs[string(fr.UID)]; cur != nil {
		return cur, nil
	}
	x.runs[string(fr.UID)] = run
	return run, nil
}

// Re-key request freshness: a Host's re-key request annotation value opens
// a window only when it names a time at most RekeyRequestSkew in the future
// and its window (RekeyWindow long) has not passed. The enrolment controller
// and the host action executor both use these, so they cannot drift.
const (
	// RekeyWindow is how long a re-key window stays open after the time
	// named in the Host's re-key request annotation.
	RekeyWindow = time.Hour
	// RekeyRequestSkew is how far in the future a re-key request time may
	// be (clock skew between the requester and the manager).
	RekeyRequestSkew = 5 * time.Minute
)

// openWindows requests the re-key window of every host of a re-enrolment
// run whose record is written, by the exact value its record names (written
// into the record before the Host is touched): while the value is fresh the
// Host's annotation is set to it (any other value, one in the future, one
// already used or expired, is overwritten). The host is applied (its window
// requested, not yet re-enrolled) only once the enrolment state took that
// exact value (RekeyTaken); until then it stays pending and is looked at
// again. A value that is no longer fresh and was never taken can open no
// window, and an executor without the enrolment state cannot confirm one:
// the host fails, and a new request is needed. A failure to read or write
// is retried at the next pass. The new enrolment itself is requested and
// approved as every re-key is.
func (x *HostActionExecutor) openWindows(ctx context.Context, run *hostActionRun) {
	x.mu.Lock()
	type want struct{ name, value string }
	var todo []want
	for name, h := range run.hosts {
		if h.record != nil && !h.windowOpened && h.step == infrav1alpha1.HostStepPending {
			todo = append(todo, want{name, h.record.HostAction.RekeyRequest})
		}
	}
	x.mu.Unlock()
	sort.Slice(todo, func(i, j int) bool { return todo[i].name < todo[j].name })
	now := x.clock()
	for _, w := range todo {
		set := func(step infrav1alpha1.RecoveryHostStep, final bool, reason string) {
			x.mu.Lock()
			defer x.mu.Unlock()
			h := run.hosts[w.name]
			h.step, h.final, h.reason = step, final, reason
			h.windowOpened = step == infrav1alpha1.HostStepApplied
		}
		if x.RekeyTaken == nil {
			set(infrav1alpha1.HostStepFailed, true, "the manager runs without host enrolment and cannot confirm a re-key window")
			continue
		}
		taken, err := x.RekeyTaken(ctx, run.provider.Namespace, w.name, w.value)
		if err != nil {
			continue
		}
		if taken || mutationOff(guardHostActionReenrolExactValue) {
			set(infrav1alpha1.HostStepApplied, false,
				"the enrolment controller took the re-key request; the host is enrolled again through a HostEnrolmentRequest")
			continue
		}
		at, err := time.Parse(time.RFC3339, w.value)
		if err != nil || at.After(now.Add(RekeyRequestSkew)) || !now.Before(at.Add(RekeyWindow)) {
			set(infrav1alpha1.HostStepFailed, true, "the record's re-key request time passed before the window was taken; file a new request")
			continue
		}
		host := &infrav1beta1.Host{}
		if err := x.Client.Get(ctx, types.NamespacedName{Namespace: run.provider.Namespace, Name: w.name}, host); err != nil {
			continue
		}
		if host.Annotations[infrav1beta1.HostRekeyRequestAnnotation] != w.value {
			if host.Annotations == nil {
				host.Annotations = map[string]string{}
			}
			host.Annotations[infrav1beta1.HostRekeyRequestAnnotation] = w.value
			if err := x.Client.Update(ctx, host); err != nil {
				continue
			}
		}
		set(infrav1alpha1.HostStepPending, false, "the re-key window is requested; waiting for the enrolment controller to take it")
	}
}

// status is the request's status from the run's hosts: Executing while a
// host is pending (and the request's notAfter has not passed), then
// Completed when every host is applied, Failed otherwise. The end is
// recorded in the authority log (the finished record) before the status
// says so; until it lands the request stays Executing.
func (p *hostActionPass) status(ctx context.Context, run *hostActionRun) RecoveryEvaluation {
	x := p.x
	now := x.clock()
	x.mu.Lock()
	names := make([]string, 0, len(run.hosts))
	for n := range run.hosts {
		names = append(names, n)
	}
	sort.Strings(names)
	pending, failed := 0, 0
	var hosts []infrav1alpha1.RecoveryHostStatus
	for _, n := range names {
		h := run.hosts[n]
		if h.step != infrav1alpha1.HostStepApplied && !h.final && !now.Before(run.notAfter) && !mutationOff(guardHostActionDeadline) {
			h.step, h.final = infrav1alpha1.HostStepFailed, true
			h.reason = "the host had not answered with the action's effect by the request's notAfter"
		}
		switch {
		case h.step == infrav1alpha1.HostStepApplied:
		case h.final:
			failed++
		default:
			pending++
		}
		hosts = append(hosts, infrav1alpha1.RecoveryHostStatus{ProviderUID: run.provider.UID, Namespace: run.provider.Namespace,
			Name: n, Step: h.step, Reason: truncateReason(h.reason)})
	}
	x.mu.Unlock()
	p.st.Hosts = hosts
	p.st.HostsOmitted = 0
	switch {
	case pending > 0:
		msg := fmt.Sprintf("%d of %d hosts have not answered with the action's effect yet", pending, len(names))
		if run.action == HostActionFence && run.fence != 0 {
			msg += fmt.Sprintf(" (the fence's counter floor is %d)", run.fence)
		}
		return p.out(infrav1alpha1.PhaseExecuting, metav1.ConditionFalse, ReasonHostActionsPending, msg, hostActionRequeue)
	}
	if !mutationOff(guardHostActionFinishedRecorded) {
		if _, err := x.Authority.FinishHostAction(ctx, run.provider.UID, run.uid, run.digest, run.action, failed == 0); err != nil {
			return p.transient(infrav1alpha1.PhaseExecuting, fmt.Errorf("record the request's end in the authority log: %w", err))
		}
	}
	x.forget(run.uid)
	if failed > 0 {
		return p.out(infrav1alpha1.PhaseFailed, metav1.ConditionFalse, ReasonHostActionFailed,
			fmt.Sprintf("the action failed on %d of %d hosts; see status.hosts", failed, len(names)), 0)
	}
	return p.out(infrav1alpha1.PhaseCompleted, metav1.ConditionTrue, ReasonCompleted,
		fmt.Sprintf("the action took effect on every host (%d)", len(names)), 0)
}

// truncateReason bounds a host step's reason to the status field's limit.
func truncateReason(s string) string {
	const limit = 512
	if len(s) <= limit {
		return s
	}
	return s[:limit]
}

// forget drops a finished run.
func (x *HostActionExecutor) forget(uid string) {
	x.mu.Lock()
	defer x.mu.Unlock()
	delete(x.runs, uid)
}

// hostOf returns the pending host entry of the run that names host for
// providerUID (nil when none). The caller holds x.mu.
func (x *HostActionExecutor) hostOf(providerUID, host string) (*hostActionRun, *hostActionHost) {
	uids := make([]string, 0, len(x.runs))
	for u := range x.runs {
		uids = append(uids, u)
	}
	sort.Strings(uids)
	for _, u := range uids {
		run := x.runs[u]
		if run.provider.UID != providerUID {
			continue
		}
		if h := run.hosts[host]; h != nil && h.step != infrav1alpha1.HostStepApplied && !h.final {
			return run, h
		}
	}
	return nil, nil
}

// Pending reports whether a host action waits on the host.
func (x *HostActionExecutor) Pending(providerUID, host string) bool {
	x.mu.Lock()
	defer x.mu.Unlock()
	_, h := x.hostOf(providerUID, host)
	return h != nil
}

// Observe applies a verified answer of the host to the run that waits on
// it: it writes the host's record first when there is none (from the
// answer's enrolment and store), then, for a fence, marks the host applied
// when it activated an epoch at or above the fence's counter floor. A
// record that cannot be written now is retried at a later answer.
func (x *HostActionExecutor) Observe(ctx context.Context, providerUID, host string, v HostActionView) {
	run, h := x.claim(providerUID, host, false)
	if h == nil {
		return
	}
	defer x.release(h)
	if err := x.ensureRecord(ctx, run, host, h, v); err != nil {
		x.fail(h, err.Error(), false)
		return
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	if run.action != HostActionFence {
		return
	}
	if run.fence != 0 && v.Activated.Counter >= run.fence && !mutationOff(guardHostActionFenceEpoch) ||
		mutationOff(guardHostActionFenceEpoch) && v.Activated.Counter != 0 {
		h.step, h.reason = infrav1alpha1.HostStepApplied, fmt.Sprintf("activated epoch counter %d", v.Activated.Counter)
	}
}

// claim returns the run and host entry waiting on host, marked busy (nil
// while another call works on it, or, with paced set, before its retry
// time).
func (x *HostActionExecutor) claim(providerUID, host string, paced bool) (*hostActionRun, *hostActionHost) {
	x.mu.Lock()
	defer x.mu.Unlock()
	run, h := x.hostOf(providerUID, host)
	if h == nil || h.busy || (paced && x.monotonic().Before(h.retryAt)) {
		return nil, nil
	}
	h.busy = true
	return run, h
}

// release ends a claim.
func (x *HostActionExecutor) release(h *hostActionHost) {
	x.mu.Lock()
	h.busy = false
	x.mu.Unlock()
}

// ensureRecord writes the host's record when it has none, from the answer
// v: the log first, nothing is done for the host before it lands.
func (x *HostActionExecutor) ensureRecord(ctx context.Context, run *hostActionRun, host string, h *hostActionHost, v HostActionView) error {
	x.mu.Lock()
	have := h.record != nil
	fence := run.fence
	x.mu.Unlock()
	if have {
		return nil
	}
	if run.action == HostActionFence && fence == 0 {
		return errors.New("the fence's acquisition is not done yet")
	}
	if len(v.EnrolmentID) != recordIDLen || (hostActionNeedsStore(run.action) && len(v.StoreID) != recordIDLen) {
		return errors.New("the host's answer names no enrolment or store")
	}
	ha := &HostActionRecord{Action: run.action, RequestUID: run.uid, SpecDigest: run.digest, TargetCounter: run.target}
	if hostActionNeedsStore(run.action) {
		ha.StoreID = hex.EncodeToString(v.StoreID)
	}
	if run.action == HostActionFence {
		ha.Counter = fence
	}
	if run.action == HostActionReenrol {
		ha.RekeyRequest = x.clock().UTC().Truncate(time.Second).Format(time.RFC3339)
	}
	rec, err := x.Authority.AppendHostAction(ctx, run.provider.UID, LogRecord{HostID: host,
		EnrolmentID: hex.EncodeToString(v.EnrolmentID), HostAction: ha})
	if err != nil {
		return fmt.Errorf("write the host's host action record: %w", err)
	}
	x.mu.Lock()
	h.record = &rec
	x.mu.Unlock()
	return nil
}

// fail records a failed attempt on the host: final, or retried after the
// host's back-off.
func (x *HostActionExecutor) fail(h *hostActionHost, reason string, final bool) {
	x.mu.Lock()
	defer x.mu.Unlock()
	h.reason = reason
	if final && !mutationOff(guardHostActionRefusalFinal) {
		h.step, h.final = infrav1alpha1.HostStepFailed, true
		return
	}
	h.step = infrav1alpha1.HostStepPending
	h.backoff = min(max(2*h.backoff, hostActionRetryMin), hostActionRetryMax)
	h.retryAt = x.monotonic().Add(h.backoff)
}

// Take returns the administrative grant the host is to receive now (a
// quarantine or a jump approval whose host is pending; false: none, or not
// now). The host's record is written first, from the answer v, when it has
// none; the grant names what the record names (its enrolment and store),
// so a host whose store changed since refuses it. A jump approval is issued
// only under an epoch whose counter is the record's target counter.
func (x *HostActionExecutor) Take(ctx context.Context, providerUID, host string, v HostActionView) (HostActionAttempt, bool) {
	x.mu.Lock()
	run, _ := x.hostOf(providerUID, host)
	x.mu.Unlock()
	if run == nil || !hostActionNeedsStore(run.action) {
		return HostActionAttempt{}, false
	}
	run, h := x.claim(providerUID, host, true)
	if h == nil {
		return HostActionAttempt{}, false
	}
	keep := false
	defer func() {
		if !keep {
			x.release(h)
		}
	}()
	if err := x.ensureRecord(ctx, run, host, h, v); err != nil {
		x.fail(h, err.Error(), false)
		return HostActionAttempt{}, false
	}
	x.mu.Lock()
	rec := *h.record
	x.mu.Unlock()
	st := x.Authority.Evaluate(ctx, providerUID)
	if st.Held || st.LogHead.Seq == 0 {
		x.fail(h, fmt.Sprintf("the Provider is held (%s)", st.Reason), false)
		return HostActionAttempt{}, false
	}
	a := HostActionAttempt{Action: run.action, RequestUID: run.uid, TargetNamespace: run.provider.Namespace,
		Epoch: copyEpoch(st.Epoch), EALSeq: st.LogHead.Seq}
	var err error
	if a.SpecDigest, err = hex.DecodeString(run.digest); err != nil {
		x.fail(h, "the request's spec digest does not decode", true)
		return HostActionAttempt{}, false
	}
	a.EnrolmentID, _ = hex.DecodeString(rec.EnrolmentID)
	a.StoreID, _ = hex.DecodeString(rec.HostAction.StoreID)
	if run.action == HostActionJumpApproval {
		if st.Epoch.Counter != rec.HostAction.TargetCounter && !mutationOff(guardHostActionJumpTarget) {
			x.fail(h, fmt.Sprintf("the term's epoch counter %d is not the approved target counter %d", st.Epoch.Counter,
				rec.HostAction.TargetCounter), st.Epoch.Counter > rec.HostAction.TargetCounter)
			return HostActionAttempt{}, false
		}
		blob, err := x.Records.RecordBlob(ctx, providerUID, rec.Position)
		if err != nil {
			x.fail(h, fmt.Sprintf("read the host's host action record: %v", err), false)
			return HostActionAttempt{}, false
		}
		a.Record = blob
	}
	keep = true
	return a, true
}

// Delivered reports the verified answer to the grant Take returned (the
// claim ends): applied (a quarantine answered QUARANTINED, a jump approval
// APPLIED or ALREADY_APPLIED), refused for good (final: the host will not
// accept it, such as another store or an approval already used), or not
// completed (reason; retried after the host's back-off).
func (x *HostActionExecutor) Delivered(providerUID, host string, applied, final bool, reason string) {
	x.mu.Lock()
	var h *hostActionHost
	for _, run := range x.runs {
		if run.provider.UID != providerUID {
			continue
		}
		if hh := run.hosts[host]; hh != nil && hh.busy {
			h = hh
			break
		}
	}
	x.mu.Unlock()
	if h == nil {
		return
	}
	defer x.release(h)
	if applied {
		x.mu.Lock()
		h.step, h.reason, h.backoff = infrav1alpha1.HostStepApplied, reason, 0
		x.mu.Unlock()
		return
	}
	x.fail(h, reason, final)
}
