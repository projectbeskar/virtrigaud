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

package controller

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/log"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
	"github.com/projectbeskar/virtrigaud/internal/k8s"
	"github.com/projectbeskar/virtrigaud/internal/operation"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// Outcomes of operation attempts from signed host answers only (development
// builds; a Provider whose type requires operation identity). Every attempt
// in flight is moved by asking its host about its op_id, with a fresh nonce,
// and reading the answer only once it verified (hostidentity.VerifyAnswer),
// its store continuity holds, its agent is READY and it binds to the
// attempt's MAC-verified intent (op_id, enrolment, kind, attempt, VM,
// binding, intent digest). Everything else is no answer: the attempt stays
// as it is and the host is asked again; nothing is concluded from the
// Provider's unsigned fields (a send's answer or refusal, a task status, a
// Describe's exists). In particular:
//
//   - a not-performed outcome (FAILED_CLEAN, RETIRED) counts only signed and
//     bound, so a lying Provider cannot make the manager mint a second
//     attempt;
//   - a re-send of the same op_id follows only a signed NO_RECORD under the
//     host's current enrolment, never a predecessor's;
//   - a Delete releases its VM's finalizer only on a signed COMPLETED of the
//     Delete's op_id or a signed DELETED of the VM's placement;
//   - a regression of the host's store holds the host.

// msgHostAnswersUnavailable is the hold of a manager that cannot verify host
// answers.
var msgHostAnswersUnavailable = "the Provider requires operation identity, and this manager cannot verify signed host answers " +
	"(a development build needs per-host agent enrolment, --" + DevHostEnrolmentNamespaceFlagName + "), or the Provider's client " +
	"cannot ask for them: nothing is sent"

// msgCreateNotPerformedUnconfirmed is the hold of a VM being deleted whose
// latest Create is recorded not performed but not signed again by its host.
var msgCreateNotPerformedUnconfirmed = "the VM's latest Create is recorded not performed, but its host does not sign that again " +
	"(its stored intent is gone, or the host has no record of it under its current enrolment), so the finalizer is kept; " +
	operationHoldRecovery

// msgHostStoreRegressed is the hold of a VM whose host's store regressed.
var msgHostStoreRegressed = "the host's operation store was replaced, rolled back or forked since the manager last verified it; " +
	"nothing it answers is acted on until it is re-enrolled; " + operationHoldRecovery

// grantEnrolment returns the enrolment a new attempt's grants name on host:
// the host's current enrolment from its trust. It holds vm (ok false) when
// the host has none, its store regressed, or it has no recent verified host
// answer from a READY agent that implements the manager's grant version.
func (r *VirtualMachineReconciler) grantEnrolment(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine, ia identityAttempt,
	host string) (operation.Enrolment, attemptStep, ctrl.Result, bool) {
	hr, err := r.HostAnswers.begin(ctx, ia.providerCR, host)
	switch {
	case errors.Is(err, errHostRegressed):
		return operation.Enrolment{}, stepHeld, r.holdOperation(ctx, vm, k8s.ReasonOperationHostStoreRegressed, msgHostStoreRegressed,
			operationHoldRecheckInterval), false
	case err != nil:
		log.FromContext(ctx).Info("No operation-identity enrolment for the host; nothing is sent", "host", host, "error", err.Error())
		return operation.Enrolment{}, stepHeld, r.holdOperation(ctx, vm, k8s.ReasonOperationEnrolmentUnavailable,
			fmt.Sprintf("no operation-identity enrolment is configured for host %s; nothing is sent", host), operationHoldRecheckInterval), false
	}
	if hr.trust.FencingMode && hr.trust.Enrolment.Epoch.Counter == 0 && !mutationOff(guardFencingNoEpochHold) {
		// A host in fencing mode takes grants only under the manager term's
		// epoch, and the manager holds none for the Provider now (held,
		// deposed, or no fencing authority): nothing is minted.
		return operation.Enrolment{}, stepHeld, r.holdOperation(ctx, vm, k8s.ReasonOperationHostAnswerUnavailable, fmt.Sprintf(
			"host %s is in fencing mode and the manager holds no epoch for its Provider (see the Provider's %s condition); "+
				"nothing new is signed for it", host, ProviderConditionFencingAuthorityHeld), operationHoldRecheckInterval), false
	}
	if orphans := r.HostAnswers.orphanHold(ia.providerCR, host, string(vm.UID)); len(orphans) > 0 {
		// The host holds an operation for this VM from an earlier epoch that
		// no open attempt names: nothing new is sent for the VM until an
		// operator resolves it.
		return operation.Enrolment{}, stepHeld, r.holdOperation(ctx, vm, k8s.ReasonOperationOrphan, fmt.Sprintf(
			"host %s holds %d operation(s) for this VM from an earlier manager term that no open attempt names (op_id %s); "+
				"nothing new is sent for the VM until an operator resolves them", host, len(orphans), orphans[0]),
			operationHoldRecheckInterval), false
	}
	_, err = r.HostAnswers.grantReady(ia.providerCR, host, hr.trust.Enrolment.EnrolmentID)
	if err != nil && ia.reader != nil && r.HostAnswers.ledgerAsk(ia.providerCR, host) > 0 {
		// A host the host ledger drives is attested on demand (the Host
		// heartbeat drives it too), then asked again.
		r.HostAnswers.DriveHostLedger(ctx, ia.providerCR, ia.reader, host)
		_, err = r.HostAnswers.grantReady(ia.providerCR, host, hr.trust.Enrolment.EnrolmentID)
	}
	if err != nil {
		return operation.Enrolment{}, stepHeld, r.holdOperation(ctx, vm, k8s.ReasonOperationHostAnswerUnavailable,
			fmt.Sprintf("host %s has no recent verified signed host answer (%s); nothing new is signed for it", host, err.Error()),
			operationHoldRecheckInterval), false
	}
	return hr.trust.Enrolment, stepWaiting, ctrl.Result{}, true
}

// opPoll is one signed poll of an attempt.
type opPoll struct {
	verdict answerVerdict
	v       hostidentity.VerifiedAnswer
	read    contracts.SignedRead
	// ledger is true for an answer from a host the host ledger drives,
	// read in the ledger's adopted session (or from a quarantined agent).
	ledger bool
}

// state is the answer's operation state.
func (p opPoll) state() providerv1.OperationRecordState { return p.v.Operation.GetState() }

// predecessor reports whether the answer is about an op_id of an enrolment
// other than the host's current one.
func (p opPoll) predecessor() bool {
	return !bytes.Equal(p.v.Operation.GetOpEnrolmentId(), p.v.Context.GetEnrolmentId())
}

// definiteOpState reports whether s decides an attempt.
func definiteOpState(s providerv1.OperationRecordState) bool {
	switch s {
	case providerv1.OperationRecordState_OPERATION_RECORD_STATE_COMPLETED, providerv1.OperationRecordState_OPERATION_RECORD_STATE_FAILED_CLEAN,
		providerv1.OperationRecordState_OPERATION_RECORD_STATE_FAILED_DIRTY, providerv1.OperationRecordState_OPERATION_RECORD_STATE_RETIRED:
		return true
	}
	return false
}

// showsRecord reports whether s is the state of an operation record the host
// holds (any state but NO_RECORD and UNKNOWN_TO_AGENT).
func showsRecord(s providerv1.OperationRecordState) bool {
	switch s {
	case providerv1.OperationRecordState_OPERATION_RECORD_STATE_UNSPECIFIED,
		providerv1.OperationRecordState_OPERATION_RECORD_STATE_NO_RECORD,
		providerv1.OperationRecordState_OPERATION_RECORD_STATE_UNKNOWN_TO_AGENT:
		return false
	}
	return true
}

// bindsTo reports whether a verified OperationAnswer is about the attempt p
// (from a full or a redacted intent): its op_id and enrolment, and, for an
// answer from a record, its kind, attempt, VM, binding and the intent digest
// of the attempt's exact request bytes.
func bindsTo(a *providerv1.OperationAnswer, p intentRef) bool {
	id := p.Identity
	if !bytes.Equal(a.GetOpId(), id.OpID) || !bytes.Equal(a.GetOpEnrolmentId(), id.EnrolmentID) {
		return false
	}
	switch a.GetState() {
	case providerv1.OperationRecordState_OPERATION_RECORD_STATE_NO_RECORD,
		providerv1.OperationRecordState_OPERATION_RECORD_STATE_UNKNOWN_TO_AGENT:
		return true
	}
	wire, ok := wireKinds[p.Kind]
	return ok && a.GetKind() == int32(wire) && a.GetAttempt() == id.Attempt && a.GetVmUid() == id.VMUID &&
		bytes.Equal(a.GetBindingId(), id.BindingID) &&
		len(p.Digest) > 0 && subtle.ConstantTimeCompare(a.GetIntentDigest(), p.Digest) == 1
}

// pollSigned asks the host of attempt p about its op_id and returns the
// verified, bound answer, or a verdict of no answer or a regressed host. A
// verified answer that does not bind to p is no answer (and logged).
func (r *VirtualMachineReconciler) pollSigned(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine, ia identityAttempt,
	p intentRef) opPoll {
	logger := log.FromContext(ctx)
	host := p.Identity.HostID
	opIDHex := hex.EncodeToString(p.Identity.OpID)
	hr, err := r.HostAnswers.begin(ctx, ia.providerCR, host)
	if errors.Is(err, errHostRegressed) {
		return opPoll{verdict: answerRegressed}
	}
	if err != nil {
		logger.Info("Cannot ask the host about the attempt", "host", host, "error", err.Error())
		return opPoll{verdict: answerNone}
	}
	hr.ledgerVersion = r.HostAnswers.ledgerAsk(ia.providerCR, host)
	_, read, rerr := ia.reader.OperationAnswer(ctx, contracts.OperationAnswerQuery{OpID: p.Identity.OpID,
		OpEnrolmentID: p.Identity.EnrolmentID, HostID: host, ContinuitySeq: hr.snapshot.ContinuitySeq(), LedgerVersion: hr.ledgerVersion})
	if rerr != nil && read.Answer == nil {
		logger.Info("The host was not asked about the attempt, or did not answer", "host", host, "error", providerFailureDetail(rerr))
		return opPoll{verdict: answerNone, read: read}
	}
	definite := func(v hostidentity.VerifiedAnswer) bool {
		if !v.Ready() || !bindsTo(v.Operation, p) {
			return false
		}
		// A NO_RECORD under the host's current enrolment authorises a
		// re-send: its position is persisted first, like a definite
		// outcome's, so a restart and a rollback between the persisted and
		// the in-memory position cannot pass a stale NO_RECORD.
		noRecord := v.Operation.GetState() == providerv1.OperationRecordState_OPERATION_RECORD_STATE_NO_RECORD &&
			bytes.Equal(v.Operation.GetOpEnrolmentId(), v.Context.GetEnrolmentId())
		// The first answer of the attempt that shows its record is
		// persisted too (one write per attempt): a later NO_RECORD from a
		// store rolled back to before that record then fails continuity.
		firstRecord := showsRecord(v.Operation.GetState()) && !r.HostAnswers.recordIsAnchored(ia.providerCR, host, opIDHex)
		// On a host the ledger drives, any NO_RECORD may decide the attempt
		// (a retirement, or the closure of a frozen enrolment's attempt).
		ledgerNoRecord := hr.ledgerVersion > 0 &&
			v.Operation.GetState() == providerv1.OperationRecordState_OPERATION_RECORD_STATE_NO_RECORD
		return definiteOpState(v.Operation.GetState()) || noRecord || firstRecord || ledgerNoRecord
	}
	v, verdict := r.HostAnswers.finish(ctx, ia.providerCR, host, hr, hostidentity.BodyTypeOperationAnswer, read, definite)
	if verdict == answerVerified && !bindsTo(v.Operation, p) {
		logger.Info("The host's signed answer is about another operation than the attempt; nothing is concluded", "host", host)
		return opPoll{verdict: answerNone, read: read}
	}
	if verdict == answerVerified && v.Ready() && showsRecord(v.Operation.GetState()) {
		r.HostAnswers.setRecordAnchored(ia.providerCR, host, opIDHex, true)
	}
	if verdict == answerVerified && hr.ledgerVersion > 0 && v.Context.GetAgentState() == providerv1.AgentState_AGENT_STATE_QUARANTINED {
		// A host the ledger drives whose agent signs that its store is
		// quarantined: the host is held, and the attempt reaches the
		// quarantine hold with the agent's reason.
		r.HostAnswers.holdQuarantined(ctx, ia.providerCR, host, v.Position.StoreID)
		return opPoll{verdict: verdict, v: v, read: read, ledger: true}
	}
	if verdict == answerVerified && hr.ledgerVersion > 0 && !r.HostAnswers.inLedgerSession(ia.providerCR, host, v) {
		// A host the host ledger drives answers definitely only from the
		// ledger's adopted session: an answer from any other session (an
		// agent that restarted, a session not yet adopted) is no answer, and
		// the agent is attested again before anything it answers moves the
		// attempt.
		logger.Info("The host's answer is not from its ledger's adopted session; it is attested again first", "host", host)
		r.HostAnswers.DriveHostLedger(ctx, ia.providerCR, ia.reader, host)
		return opPoll{verdict: answerNone, read: read}
	}
	return opPoll{verdict: verdict, v: v, read: read, ledger: verdict == answerVerified && hr.ledgerVersion > 0}
}

// driveSigned moves the attempt a (its verified intent prepared) on its
// host's signed answer about its op_id. predecessor is true for an intent
// under a predecessor enrolment (asked about, never re-sent); sent is true
// when this reconcile already delivered the attempt (no second delivery).
func (r *VirtualMachineReconciler) driveSigned(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine, ia identityAttempt,
	a *infravirtrigaudiov1beta1.OperationAttempt, prepared contracts.PreparedOperation, predecessor, sent bool) (attemptStep, ctrl.Result, error) {
	ref := refOf(prepared)
	if d, done := r.storeLost(ctx, vm, ia, a, prepared); done {
		return d.step, d.res, d.err
	}
	poll := r.pollSigned(ctx, vm, ia, ref)
	isDelete := a.Kind == infravirtrigaudiov1beta1.OperationAttemptKindDelete
	switch poll.verdict {
	case answerRegressed:
		return stepHeld, r.holdOperation(ctx, vm, k8s.ReasonOperationHostStoreRegressed, msgHostStoreRegressed, operationHoldRecheckInterval), nil
	case answerNone:
		if isDelete {
			if step, res, done := r.deleteByVMAnswer(ctx, vm, ia, a, ref); done {
				return step, res, nil
			}
		}
		return r.noSignedAnswer(ctx, vm, a, "the host gave no verified signed answer about it")
	}
	ctxState := poll.v.Context.GetAgentState()
	if !poll.v.Ready() {
		if ctxState == providerv1.AgentState_AGENT_STATE_QUARANTINED {
			return stepHeld, r.holdOperation(ctx, vm, k8s.ReasonOperationOutcomeUnknown, fmt.Sprintf(
				"the host's agent is quarantined (%s): nothing it answers is definite; %s", poll.v.Context.GetStateReason(),
				operationHoldRecovery), operationHoldRecheckInterval), nil
		}
		return r.noSignedAnswer(ctx, vm, a, "the host's agent has not yet proved the continuity of its store")
	}
	pre := predecessor || poll.predecessor()
	switch st := poll.state(); st {
	case providerv1.OperationRecordState_OPERATION_RECORD_STATE_ACCEPTED, providerv1.OperationRecordState_OPERATION_RECORD_STATE_EXECUTING:
		if !pre && r.HostAnswers.adoptionPending(ia.providerCR, a.HostID, a.OpID) {
			// An operation the host holds from an earlier manager term:
			// delivered again, same op_id, under the term's epoch, so the
			// host adopts it and it resumes at its next step.
			return r.sendAttempt(ctx, vm, ia, a, prepared, false)
		}
		cur := a
		if vr := r.acceptedAnswerReceipt(ctx, ia, a, prepared, poll); vr != nil {
			// The answer stands for the operation's receipt (its reply was
			// lost): it is recorded on the marker first, as a send's receipt
			// is, then the ledger and the agent's mark are raised over it.
			if a.Receipt == nil {
				m, err := r.markSentWith(ctx, vm, a, nil, vr)
				if err != nil {
					return stepWaiting, ctrl.Result{RequeueAfter: providerErrorRetryInterval}, nil
				}
				cur = m
			}
			r.HostAnswers.ledgerReceipt(ctx, ia.providerCR, ia.reader, a.HostID, vr.receipt)
		} else if !attemptDelivered(a.Phase) {
			m, err := r.markSent(ctx, vm, a, nil)
			if err != nil {
				return stepWaiting, ctrl.Result{RequeueAfter: providerErrorRetryInterval}, nil
			}
			cur = m
		}
		if r.runningPastDeadline(cur) {
			return stepHeld, r.holdOperation(ctx, vm, k8s.ReasonOperationOutcomeUnknown, fmt.Sprintf(
				"%s attempt %d has been reported running for more than %s; its outcome is treated as unknown (it is still asked "+
					"about, and a Delete of the VM supersedes it); %s", a.Kind, a.Attempt, sentAttemptDeadline, operationHoldRecovery),
				operationHoldRecheckInterval), nil
		}
		return stepWaiting, r.operationInProgress(ctx, vm, cur, operationPollInterval), nil
	case providerv1.OperationRecordState_OPERATION_RECORD_STATE_COMPLETED:
		if a.Kind == infravirtrigaudiov1beta1.OperationAttemptKindCreate && a.ID == "" {
			return r.learnCreateID(ctx, vm, ia, a, prepared, sent || pre)
		}
		return r.closeSigned(ctx, vm, ia, a, poll, infravirtrigaudiov1beta1.OperationAttemptOutcomeSucceeded)
	case providerv1.OperationRecordState_OPERATION_RECORD_STATE_FAILED_CLEAN:
		return r.closeSigned(ctx, vm, ia, a, poll, infravirtrigaudiov1beta1.OperationAttemptOutcomeFailedClean)
	case providerv1.OperationRecordState_OPERATION_RECORD_STATE_FAILED_DIRTY:
		return r.closeSigned(ctx, vm, ia, a, poll, infravirtrigaudiov1beta1.OperationAttemptOutcomeFailedDirty)
	case providerv1.OperationRecordState_OPERATION_RECORD_STATE_RETIRED:
		if pre {
			return r.holdPredecessor(ctx, vm, a, "RETIRED")
		}
		return r.closeSigned(ctx, vm, ia, a, poll, infravirtrigaudiov1beta1.OperationAttemptOutcomeRetired)
	case providerv1.OperationRecordState_OPERATION_RECORD_STATE_NO_RECORD:
		if isDelete {
			if step, res, done := r.deleteByVMAnswer(ctx, vm, ia, a, ref); done {
				return step, res, nil
			}
		}
		if pre {
			if poll.ledger {
				if d, done := r.frozenClosure(ctx, vm, ia, a, prepared, poll); done {
					return d.step, d.res, d.err
				}
			}
			return r.holdPredecessor(ctx, vm, a, "NO_RECORD")
		}
		if sent {
			return r.noSignedAnswer(ctx, vm, a, "the host has no record of it after it was delivered; it is delivered again later")
		}
		if poll.ledger {
			// A host the ledger drives retires an operation it holds no
			// record of, when the attempt is one the ledger retires; it is
			// then never re-sent.
			if d, done := r.retireUnknown(ctx, vm, ia, a, prepared, poll); done {
				return d.step, d.res, d.err
			}
		}
		// The host signed that it has no record under its current
		// enrolment: a delivery may be lost, so the same op_id is
		// delivered again under a fresh grant.
		return r.sendAttempt(ctx, vm, ia, a, prepared, false)
	case providerv1.OperationRecordState_OPERATION_RECORD_STATE_UNKNOWN_TO_AGENT:
		if isDelete {
			if step, res, done := r.deleteByVMAnswer(ctx, vm, ia, a, ref); done {
				return step, res, nil
			}
		}
		return stepHeld, r.holdOperation(ctx, vm, k8s.ReasonOperationUnknownToAgent, msgOperationUnknownToAgent, operationHoldRecheckInterval), nil
	default: // OUTCOME_UNKNOWN
		if isDelete {
			if step, res, done := r.deleteByVMAnswer(ctx, vm, ia, a, ref); done {
				return step, res, nil
			}
		}
		return stepHeld, r.holdOperation(ctx, vm, k8s.ReasonOperationOutcomeUnknown,
			fmt.Sprintf("the host signed that it cannot tell what %s attempt %d did (%s); it is asked again periodically; %s", a.Kind,
				a.Attempt, poll.v.Operation.GetOutcomeReason(), operationHoldRecovery), operationHoldRecheckInterval), nil
	}
}

// learnCreateID handles a Create the host signed COMPLETED whose provider id
// the manager never received (the send's answer was lost): the same op_id is
// delivered once more (the host answers a known op_id from its record, and
// executes nothing again), and the id it returns is recorded on the marker;
// the Create closes on the next signed COMPLETED. noSend is true when this
// reconcile already delivered the attempt, or when the attempt was sent
// under a predecessor enrolment (never re-sent): the VM is then held.
func (r *VirtualMachineReconciler) learnCreateID(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine, ia identityAttempt,
	a *infravirtrigaudiov1beta1.OperationAttempt, prepared contracts.PreparedOperation, noSend bool) (attemptStep, ctrl.Result, error) {
	if !noSend && len(prepared.RequestBytes) > 0 {
		answer, err := r.signedSend(ctx, vm, ia, a, &prepared, false)
		if err == nil && answer.ID != "" {
			if _, werr := r.markSent(ctx, vm, a, &answer); werr == nil {
				return stepWaiting, ctrl.Result{RequeueAfter: operationPollInterval}, nil
			}
		}
	}
	return stepHeld, r.holdOperation(ctx, vm, k8s.ReasonOperationIntentLost, msgOperationIntentLost, operationHoldRecheckInterval), nil
}

// closeSigned closes a on the verified answer of poll with outcome, after an
// audit record of the signed decision.
func (r *VirtualMachineReconciler) closeSigned(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine, ia identityAttempt,
	a *infravirtrigaudiov1beta1.OperationAttempt, poll opPoll, outcome infravirtrigaudiov1beta1.OperationAttemptOutcome) (attemptStep, ctrl.Result, error) {
	if r.operationCrashed(ctx, crashAfterReply) {
		return stepWaiting, ctrl.Result{}, errOperationCrashed
	}
	r.HostAnswers.setRecordAnchored(ia.providerCR, a.HostID, a.OpID, false)
	summary := auditSignedDecision(ctx, poll.read, poll.v, fmt.Sprintf("%s attempt %d closed %s", a.Kind, a.Attempt, outcome), a.OpID)
	r.recordEvent(vm, corev1.EventTypeNormal, eventReasonSignedOutcome, summary)
	if a.Kind == infravirtrigaudiov1beta1.OperationAttemptKindReconfigure {
		// The flags of the answer that accepted the Reconfigure, as recorded
		// on the Sent marker under its task tag (verified before the poll).
		ia.noteResult(nil, &contracts.OperationAnswer{TaskRef: a.TaskRef, Honest: a.Honest, RestartRequired: a.RestartRequired})
	}
	return r.closeAttempt(ctx, vm, ia, a, outcome, poll.v.Operation.GetOutcomeReason(), a.ID)
}

// eventReasonSignedOutcome is the event of a decision a signed host answer
// drove.
const eventReasonSignedOutcome = "OperationSignedOutcome"

// noSignedAnswer leaves a as it is: nothing is concluded, and the host is
// asked again.
func (r *VirtualMachineReconciler) noSignedAnswer(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine,
	a *infravirtrigaudiov1beta1.OperationAttempt, why string) (attemptStep, ctrl.Result, error) {
	msg := fmt.Sprintf("%s attempt %d: %s; nothing is concluded and the host is asked again", a.Kind, a.Attempt, why)
	k8s.SetReadyCondition(&vm.Status.Conditions, metav1.ConditionFalse, k8s.ReasonOperationAnswerUnverified, msg, vm.Generation)
	r.updateStatus(ctx, vm)
	return stepHeld, ctrl.Result{RequeueAfter: blockedRetryMin}, nil
}

// holdPredecessor holds a, an attempt under a predecessor enrolment that the
// host answered state about: never definite, never re-sent.
func (r *VirtualMachineReconciler) holdPredecessor(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine,
	a *infravirtrigaudiov1beta1.OperationAttempt, state string) (attemptStep, ctrl.Result, error) {
	return stepHeld, r.holdOperation(ctx, vm, k8s.ReasonOperationOutcomeUnknown, fmt.Sprintf(
		"%s attempt %d was sent under an earlier enrolment of its host, which answers %s about it: that is not definite after a "+
			"re-enrolment, and the attempt is never re-sent; %s", a.Kind, a.Attempt, state, operationHoldRecovery), operationHoldRecheckInterval), nil
}

// authenticatedHostDeleted asks the host of the Delete p (its verified
// intent) whether the VM's placement it names is deleted. deleted reports a
// verified, READY answer, for a request the manager made now, that the
// placement is DELETED, bound to the intent's VM UID and binding and signed
// by the host the Delete was sent to under its current enrolment; sameOp
// that it names p's op_id as the Delete that deleted it. NO_RECORD, another
// binding, an unsigned exists=false or NotFound are never "deleted".
func (r *VirtualMachineReconciler) authenticatedHostDeleted(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine, ia identityAttempt,
	p intentRef) (deleted, sameOp bool, read contracts.SignedRead, v hostidentity.VerifiedAnswer) {
	id := p.Identity
	hr, err := r.HostAnswers.begin(ctx, ia.providerCR, id.HostID)
	if err != nil {
		return false, false, read, v
	}
	ref := contracts.VMRef{ID: vm.Status.ID, HostID: id.HostID, Owner: vmOwnerIdentity(vm)}
	ref.Owner.UID = id.VMUID
	// A host the ledger drives answers with its attestation session, and
	// its answer counts only from the ledger's adopted session (see
	// ledgerVMAnswer).
	hr.ledgerVersion = r.HostAnswers.ledgerAsk(ia.providerCR, id.HostID)
	_, read, rerr := ia.reader.VMAnswer(ctx, contracts.VMAnswerQuery{VM: ref, BindingID: id.BindingID, ContinuitySeq: hr.snapshot.ContinuitySeq(),
		LedgerVersion: hr.ledgerVersion})
	if rerr != nil && read.Answer == nil {
		return false, false, read, v
	}
	bound := func(v hostidentity.VerifiedAnswer) bool {
		return v.Ready() && v.VM.GetPresence() == providerv1.VMPresence_VM_PRESENCE_DELETED && v.VM.GetVmUid() == id.VMUID &&
			bytes.Equal(v.VM.GetBindingId(), id.BindingID)
	}
	v, verdict := r.HostAnswers.finish(ctx, ia.providerCR, id.HostID, hr, hostidentity.BodyTypeVMAnswer, read, bound)
	if verdict != answerVerified || !bound(v) || !r.ledgerVMAnswer(ia, id.HostID, hr, v) {
		return false, false, read, v
	}
	return true, bytes.Equal(v.VM.GetDeleteOpId(), id.OpID), read, v
}

// ledgerVMAnswer reports whether a verified VM answer v of a read begun
// with hr may decide anything: always for a host the host ledger does not
// drive; for one it drives, only from a READY agent in the ledger's adopted
// session, as every operation answer. A placement the host signs DELETED is
// read from its VM tombstone, which no rollback can create (a store rolled
// back loses tombstones, never gains one), so the session rule costs only
// liveness here (a Delete waits for the agent's attestation to be adopted);
// it is applied anyway, so that nothing a host the ledger drives answers
// counts outside the session the ledger adopted.
func (r *VirtualMachineReconciler) ledgerVMAnswer(ia identityAttempt, host string, hr hostRead, v hostidentity.VerifiedAnswer) bool {
	return hr.ledgerVersion == 0 || r.HostAnswers.inLedgerSession(ia.providerCR, host, v)
}

// deleteByVMAnswer settles the Delete attempt a when its host signs that the
// VM's placement is DELETED: by this Delete (the attempt closes Succeeded and
// the finalizer follows), or by another Delete of the same placement on that
// host (the finalizer is released; the attempt is left as it is). done is
// false when the host does not sign that.
func (r *VirtualMachineReconciler) deleteByVMAnswer(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine, ia identityAttempt,
	a *infravirtrigaudiov1beta1.OperationAttempt, p intentRef) (attemptStep, ctrl.Result, bool) {
	deleted, sameOp, read, v := r.authenticatedHostDeleted(ctx, vm, ia, p)
	if !deleted {
		return stepWaiting, ctrl.Result{}, false
	}
	summary := auditSignedDecision(ctx, read, v, "Delete confirmed by a deleted placement", a.OpID, fmtID(v.VM.GetDeleteOpId()))
	r.recordEvent(vm, corev1.EventTypeNormal, eventReasonSignedOutcome, summary)
	if !sameOp {
		return stepSucceeded, ctrl.Result{}, true
	}
	step, res, err := r.closeAttempt(ctx, vm, ia, a, infravirtrigaudiov1beta1.OperationAttemptOutcomeSucceeded, "", "")
	if err != nil {
		return stepWaiting, ctrl.Result{RequeueAfter: providerErrorRetryInterval}, true
	}
	return step, res, true
}

// fmtID is the hex form of an identifier.
func fmtID(b []byte) string { return fmt.Sprintf("%x", b) }

// signedDeleteConfirmed reports whether the host of the Delete d (verified
// intent p) confirms it with a fresh signed answer: the Delete's op_id
// COMPLETED, or the VM's placement DELETED.
func (r *VirtualMachineReconciler) signedDeleteConfirmed(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine, ia identityAttempt,
	d *infravirtrigaudiov1beta1.OperationAttempt, p intentRef) bool {
	poll := r.pollSigned(ctx, vm, ia, p)
	if poll.verdict == answerVerified && poll.v.Ready() &&
		poll.state() == providerv1.OperationRecordState_OPERATION_RECORD_STATE_COMPLETED &&
		poll.v.Operation.GetKind() == int32(providerv1.OperationKind_OPERATION_KIND_DELETE) {
		auditSignedDecision(ctx, poll.read, poll.v, "Delete release confirmed", d.OpID)
		return true
	}
	if poll.verdict == answerRegressed {
		return false
	}
	deleted, _, read, v := r.authenticatedHostDeleted(ctx, vm, ia, p)
	if deleted {
		auditSignedDecision(ctx, read, v, "Delete release confirmed by a deleted placement", d.OpID, fmtID(v.VM.GetDeleteOpId()))
	}
	return deleted
}

// signedNotPerformed reports whether the host of the latest Create c signs
// again, for a request the manager makes now, that c was not performed:
// FAILED_CLEAN, or RETIRED under the host's current enrolment, from c's
// retained intent (redacted once that Create went Terminal: its identity and
// intent digest are all the question needs). A missing or failing intent, an
// intent under a predecessor enrolment, or any other answer, is not.
// checkIntentRequest is not needed here: the request is bound by the intent's
// MAC (over the request bytes, or over their digest for a redacted intent)
// and the host's answer must carry the same digest (bindsTo), and nothing is
// sent from it.
func (r *VirtualMachineReconciler) signedNotPerformed(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine, ia identityAttempt,
	c *infravirtrigaudiov1beta1.OperationAttempt) bool {
	if c.OpID == "" {
		return false
	}
	p, found, err := r.loadPollIntent(ctx, vm, c.OpID, ia.providerCR.Namespace)
	if err != nil || !found {
		return false
	}
	// An intent under a predecessor enrolment is held for this decision, as
	// every predecessor attempt is after a re-enrolment.
	if err := r.checkIntentIdentity(ctx, vm, ia, c, p.Kind, p.Identity); err != nil {
		return false
	}
	poll := r.pollSigned(ctx, vm, ia, p)
	if poll.verdict != answerVerified || !poll.v.Ready() {
		return false
	}
	switch poll.state() {
	case providerv1.OperationRecordState_OPERATION_RECORD_STATE_FAILED_CLEAN:
	case providerv1.OperationRecordState_OPERATION_RECORD_STATE_RETIRED:
		if poll.predecessor() {
			return false
		}
	default:
		return false
	}
	auditSignedDecision(ctx, poll.read, poll.v, "release without a Delete: the latest Create was not performed", c.OpID)
	return true
}
