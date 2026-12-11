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
	"context"
	"errors"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/k8s"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
)

// A reboot request (spec.rebootRequestedAt) is an edge trigger: the operator
// reboots the VM once for each value later than the one it last acted on
// (status.lastRebootRequestedAt). The request is decided after the VM was
// described, before its power state and size are reconciled:
//
//   - more than RebootRequestMaxFutureSkew in the future: recorded as not
//     applied (RebootNotAppliedFuture), so it never fires later;
//   - not later than the VM's creation: recorded (RebootNotAppliedPredatesVM);
//   - spec.powerState Off or OffGraceful: the power change wins; the request
//     is recorded as not applied (RebootNotAppliedPowerOff);
//   - older than --reboot-request-max-age: recorded (RebootExpired);
//   - the VM is the source of a VMMigration in progress, or Suspended or
//     Unknown: the request waits (RebootWaiting);
//   - the VM observed Off: recorded as not applied (RebootNotAppliedVMOff);
//   - On: one reboot is sent through the Provider's power operation, as a
//     signed Reboot attempt for a Provider that requires operation identity.
//
// Never twice for one value: before the reboot is sent, the operator writes
// status.rebootInProgress (the request, and for a signed Provider the number
// of the VM's latest Reboot attempt). A reconcile that finds that record
// does not send again; it learns the outcome:
//
//   - a signed Provider: the Reboot attempt after the recorded number is the
//     reboot. Its Terminal outcome decides (Succeeded: RebootCompleted; not
//     performed: RebootRefused; FailedDirty or Superseded:
//     RebootOutcomeUnknown). No such attempt yet means none was written, so
//     nothing was sent, and the attempt is started (the attempt machinery
//     itself serialises it, de-duplicates its re-sends and survives a
//     restart);
//   - any other Provider: a task the reboot returned is recorded with the
//     record and status.lastTaskRef and polled; with no task recorded the
//     operator cannot tell whether the reboot was sent (it restarted between
//     the record and the answer), so the request is recorded as
//     RebootOutcomeUnknown and not sent again.
//
// status.lastRebootRequestedAt is written only once the reboot completed,
// was definitely refused, or its outcome cannot be learned, and never moves
// backwards. A request whose reboot the Provider proved it did not perform
// (IsNothingDone) is kept and sent again after a backoff, until it expires.
// A stale copy of the VM never decides an outcome: a record without a task is
// confirmed with the API server first (rebootAnswerLost), and a conflicting
// write is applied only over the record this reconcile decided from
// (writeRebootStatus).

// rebootEventMessages are the messages of the RebootRequested condition and of
// the events, by reason.
var rebootEventMessages = map[string]string{
	k8s.ReasonRebootWaiting: "The VM is Suspended or in an Unknown state; the reboot request waits until it is On or Off",
	k8s.ReasonRebootInProgress: "A reboot was requested through spec.rebootRequestedAt and is being performed " +
		"by the Provider",
	k8s.ReasonRebootCompleted: "The VM was rebooted for spec.rebootRequestedAt",
	k8s.ReasonRebootNotAppliedVMOff: "The VM is powered off: the reboot request is recorded and not applied " +
		"(nothing was rebooted)",
	k8s.ReasonRebootNotAppliedPowerOff: "spec.powerState asks for the VM to be powered off: the power change wins and " +
		"the reboot request is recorded as not applied",
	k8s.ReasonRebootNotAppliedPredatesVM: "spec.rebootRequestedAt is not later than the VirtualMachine's creation: " +
		"the request is recorded as not applied",
	k8s.ReasonRebootExpired: "The reboot request was older than the manager's --reboot-request-max-age when it would " +
		"have been acted on: it is recorded and not applied; set spec.rebootRequestedAt to the current time to ask again",
	k8s.ReasonRebootUnsupported: "The VM's Provider does not support a reboot: the request is recorded and not applied",
	k8s.ReasonRebootRefused: "The Provider did not perform the reboot: the request is recorded and not applied; " +
		"set spec.rebootRequestedAt to the current time to ask again",
	k8s.ReasonRebootFailed: "The Provider answered the reboot with an error; whether the VM rebooted is not known. " +
		"The request is recorded; set spec.rebootRequestedAt to the current time to ask again",
	k8s.ReasonRebootOutcomeUnknown: "The operator cannot tell whether the reboot it recorded was performed; it is not " +
		"sent again for this request. Set spec.rebootRequestedAt to the current time to ask again",
	k8s.ReasonRebootNotAppliedFuture: fmt.Sprintf("spec.rebootRequestedAt was more than %s in the future: the request is "+
		"recorded as not applied and never fires later. A later request is acted on only once it is later than this value",
		infravirtrigaudiov1beta1.RebootRequestMaxFutureSkew),
}

// rebootEventTypes are the event types of the reasons that record a request:
// Normal for one acted on as asked or that could not apply, Warning for one
// that failed.
var rebootEventTypes = map[string]string{
	k8s.ReasonRebootCompleted:            corev1.EventTypeNormal,
	k8s.ReasonRebootNotAppliedVMOff:      corev1.EventTypeNormal,
	k8s.ReasonRebootNotAppliedPowerOff:   corev1.EventTypeNormal,
	k8s.ReasonRebootNotAppliedPredatesVM: corev1.EventTypeNormal,
	k8s.ReasonRebootNotAppliedFuture:     corev1.EventTypeWarning,
	k8s.ReasonRebootExpired:              corev1.EventTypeWarning,
	k8s.ReasonRebootUnsupported:          corev1.EventTypeWarning,
	k8s.ReasonRebootRefused:              corev1.EventTypeWarning,
	k8s.ReasonRebootFailed:               corev1.EventTypeWarning,
	k8s.ReasonRebootOutcomeUnknown:       corev1.EventTypeWarning,
}

// setRebootCondition sets vm's RebootRequested condition to status with
// reason and its message.
func setRebootCondition(vm *infravirtrigaudiov1beta1.VirtualMachine, status metav1.ConditionStatus, reason string) {
	setRebootConditionMessage(vm, status, reason, rebootEventMessages[reason])
}

// setRebootConditionMessage sets vm's RebootRequested condition to status
// with reason and msg.
func setRebootConditionMessage(vm *infravirtrigaudiov1beta1.VirtualMachine, status metav1.ConditionStatus, reason, msg string) {
	k8s.SetCondition(&vm.Status.Conditions, k8s.ConditionRebootRequested, status, reason, msg, vm.Generation)
}

// DefaultRebootRequestMaxAge is the default of the manager's
// --reboot-request-max-age: a reboot request older than this when it would
// be acted on is recorded as RebootExpired instead.
const DefaultRebootRequestMaxAge = 15 * time.Minute

// rebootRetryMaxInterval caps the backoff of a reboot the Provider proved it
// did not perform.
const rebootRetryMaxInterval = 2 * time.Minute

// finishReboot records the request at as acted on with reason: it becomes
// status.lastRebootRequestedAt, status.rebootInProgress is cleared and the
// RebootRequested condition is set False. The caller writes the status and,
// once that write succeeded, records the event (rebootEvent): a write that is
// refused (and retried by a later reconcile) records no event.
func (r *VirtualMachineReconciler) finishReboot(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine, at metav1.Time,
	reason string) {
	// status.lastRebootRequestedAt never moves backwards.
	if !laterTime(vm.Status.LastRebootRequestedAt, &at) {
		done := at
		vm.Status.LastRebootRequestedAt = &done
	}
	vm.Status.RebootInProgress = nil
	r.rebootRetry.reset(vmSchedulingUID(vm))
	setRebootCondition(vm, metav1.ConditionFalse, reason)
	log.FromContext(ctx).Info("Reboot request recorded", "requestedAt", at.UTC(), "reason", reason)
}

// rebootEvent records the event of a request recorded with reason
// (finishReboot), after its status write succeeded.
func (r *VirtualMachineReconciler) rebootEvent(vm *infravirtrigaudiov1beta1.VirtualMachine, reason string) {
	eventType := rebootEventTypes[reason]
	if eventType == "" {
		eventType = corev1.EventTypeNormal
	}
	r.recordEvent(vm, eventType, reason, rebootEventMessages[reason])
}

// errVMRecreated is writeRebootStatus' answer when the VirtualMachine it
// re-reads is another object of the same name.
var errVMRecreated = errors.New("the VirtualMachine was re-created")

// finishRebootAndWrite is finishReboot followed by the status write
// (writeRebootStatus). A failed write is retried by the next reconcile: the
// record stays in place, so nothing is sent again.
func (r *VirtualMachineReconciler) finishRebootAndWrite(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine,
	at metav1.Time, reason string) error {
	r.finishReboot(ctx, vm, at, reason)
	if err := r.writeRebootStatus(ctx, vm); err != nil {
		return err
	}
	r.rebootEvent(vm, reason)
	return nil
}

// rebootFields is a VM's reboot record: status.lastRebootRequestedAt,
// status.rebootInProgress, status.lastTaskRef (the task of an asynchronous
// reboot is recorded there too) and, for a Provider that requires operation
// identity, the number and phase of the VM's Reboot attempt marker. A copy of
// the VM that lacks a just-written marker therefore never matches the stored
// record: it cannot record a not-sent reason while the signed Reboot runs.
type rebootFields struct {
	last         *metav1.Time
	rec          *infravirtrigaudiov1beta1.RebootInProgress
	task         string
	attempt      int64
	attemptPhase infravirtrigaudiov1beta1.OperationAttemptPhase
}

// rebootFieldsOf is a copy of vm's reboot record.
func rebootFieldsOf(vm *infravirtrigaudiov1beta1.VirtualMachine) rebootFields {
	f := rebootFields{last: vm.Status.LastRebootRequestedAt.DeepCopy(), rec: vm.Status.RebootInProgress.DeepCopy(),
		task: vm.Status.LastTaskRef}
	if a := findAttempt(vm, contracts.OperationKindReboot); a != nil {
		f.attempt, f.attemptPhase = a.Attempt, a.Phase
	}
	return f
}

// equal reports whether f and o are the same reboot record.
func (f rebootFields) equal(o rebootFields) bool {
	return equality.Semantic.DeepEqual(f.last, o.last) && equality.Semantic.DeepEqual(f.rec, o.rec) && f.task == o.task &&
		f.attempt == o.attempt && f.attemptPhase == o.attemptPhase
}

// rebootBaselineKey is the context key of the reconcile's rebootBaseline.
type rebootBaselineKey struct{}

// rebootBaseline is the reboot record the reconcile last knew stored: as read
// at its start (withRebootBaseline), then as written by each of its successful
// status writes (noteRebootBaseline).
type rebootBaseline struct {
	uid    string
	fields rebootFields
}

// withRebootBaseline returns ctx carrying vm's reboot record as read.
func withRebootBaseline(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine) context.Context {
	return context.WithValue(ctx, rebootBaselineKey{}, &rebootBaseline{uid: string(vm.UID), fields: rebootFieldsOf(vm)})
}

// noteRebootBaseline records vm's reboot record, just stored, as the
// reconcile's baseline.
func noteRebootBaseline(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine) {
	if b, ok := ctx.Value(rebootBaselineKey{}).(*rebootBaseline); ok && b.uid == string(vm.UID) {
		b.fields = rebootFieldsOf(vm)
	}
}

// noteRebootAttemptBaseline records the Reboot attempt marker of vm, just
// written through the operation-attempt patch (writeIdentityStatus, which
// writes no other reboot field), as the reconcile's baseline.
func noteRebootAttemptBaseline(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine) {
	if b, ok := ctx.Value(rebootBaselineKey{}).(*rebootBaseline); ok && b.uid == string(vm.UID) {
		f := rebootFieldsOf(vm)
		b.fields.attempt, b.fields.attemptPhase = f.attempt, f.attemptPhase
	}
}

// rebootBaselineOf returns the reconcile's baseline for vm, if it has one.
func rebootBaselineOf(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine) (rebootFields, bool) {
	b, ok := ctx.Value(rebootBaselineKey{}).(*rebootBaseline)
	if !ok || b.uid != string(vm.UID) {
		return rebootFields{}, false
	}
	return b.fields, true
}

// errRebootRecordChanged is writeRebootStatus' answer when the stored reboot
// record is no longer the one this reconcile decided from (another reconcile
// or another manager changed it, or this one read a stale copy): nothing is
// written, and the VM is reconciled again from what is stored.
var errRebootRecordChanged = errors.New("the VirtualMachine's reboot record changed since it was read")

// rebootRecordChangedRetry is how soon a reconcile whose reboot write found
// the record changed (or whose copy of it is stale) is retried.
const rebootRecordChangedRetry = time.Second

// rebootResult maps the error of a reboot write to the reconcile's result: a
// changed record (errRebootRecordChanged) is a requeue, not an error.
func rebootResult(err error) (ctrl.Result, bool, error) {
	if errors.Is(err, errRebootRecordChanged) {
		return ctrl.Result{RequeueAfter: rebootRecordChangedRetry}, true, nil
	}
	return ctrl.Result{}, true, err
}

// laterTime reports whether a is set and later than b (or b is unset).
func laterTime(a, b *metav1.Time) bool {
	return a != nil && (b == nil || a.After(b.Time))
}

// writeRebootStatus writes vm's status after a reboot was sent or its outcome
// learned. A conflict (the VirtualMachine changed since it was read, typically
// its spec: a new reboot request) would otherwise leave what the Provider
// answered unrecorded. So on a conflict the VirtualMachine is read again from
// the API server and, only while its stored reboot record is still the one
// this reconcile decided from (the reconcile's baseline), the reboot record
// (status.lastRebootRequestedAt, status.rebootInProgress, status.lastTaskRef
// and the RebootRequested condition) is written onto it; the rest of vm's
// status is written by the next reconcile, and vm takes the new
// resourceVersion. A stored record that changed (another reconcile or
// manager moved it on, or vm was a stale copy) is never overwritten: nothing
// is written and errRebootRecordChanged is returned.
// status.lastRebootRequestedAt never moves backwards.
func (r *VirtualMachineReconciler) writeRebootStatus(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine) error {
	err := r.writeStatus(ctx, vm)
	if err == nil || !apierrors.IsConflict(err) {
		if err != nil {
			return fmt.Errorf("record the reboot request of VirtualMachine %s/%s: %w", vm.Namespace, vm.Name, err)
		}
		return nil
	}
	baseline, ok := rebootBaselineOf(ctx, vm)
	if !ok {
		return fmt.Errorf("record the reboot request of VirtualMachine %s/%s: %w", vm.Namespace, vm.Name, errRebootRecordChanged)
	}
	want := rebootFieldsOf(vm)
	cond := meta.FindStatusCondition(vm.Status.Conditions, k8s.ConditionRebootRequested)
	err = retry.RetryOnConflict(retry.DefaultRetry, func() error {
		fresh := &infravirtrigaudiov1beta1.VirtualMachine{}
		if err := r.apiReader().Get(ctx, client.ObjectKeyFromObject(vm), fresh); err != nil {
			return err
		}
		if fresh.UID != vm.UID {
			return errVMRecreated
		}
		if !rebootFieldsOf(fresh).equal(baseline) || laterTime(fresh.Status.LastRebootRequestedAt, want.last) {
			return errRebootRecordChanged
		}
		fresh.Status.LastRebootRequestedAt = want.last
		fresh.Status.RebootInProgress = want.rec
		fresh.Status.LastTaskRef = want.task
		if cond != nil {
			meta.SetStatusCondition(&fresh.Status.Conditions, *cond)
		}
		if err := r.Status().Update(ctx, fresh); err != nil {
			return err
		}
		vm.ResourceVersion = fresh.ResourceVersion
		noteRebootBaseline(ctx, fresh)
		return nil
	})
	if err != nil {
		if errors.Is(err, errRebootRecordChanged) {
			log.FromContext(ctx).Info("The reboot record changed since it was read; nothing is written, and the VM is reconciled again")
		}
		return fmt.Errorf("record the reboot request of VirtualMachine %s/%s: %w", vm.Namespace, vm.Name, err)
	}
	return nil
}

// apiReader is the reader that goes to the API server: APIReader, or the
// client when none is set.
func (r *VirtualMachineReconciler) apiReader() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

// rebootAnswerLost reports whether the API server confirms that vm's recorded
// reboot rec (a Provider that does not require operation identity) has no
// stored answer: the stored VM still records rec, with no task, and
// status.lastRebootRequestedAt is earlier than rec's request. Anything else
// (a task recorded, the request already recorded, another record, or a read
// that failed) means vm is a stale copy or the answer is being written: the
// reboot must not be recorded as RebootOutcomeUnknown from it.
func (r *VirtualMachineReconciler) rebootAnswerLost(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine,
	rec *infravirtrigaudiov1beta1.RebootInProgress) bool {
	fresh := &infravirtrigaudiov1beta1.VirtualMachine{}
	if err := r.apiReader().Get(ctx, client.ObjectKeyFromObject(vm), fresh); err != nil || fresh.UID != vm.UID {
		return false
	}
	stored := fresh.Status.RebootInProgress
	if stored == nil || stored.TaskRef != "" || fresh.Status.LastTaskRef != "" || !stored.RequestedAt.Equal(&rec.RequestedAt) {
		return false
	}
	last := fresh.Status.LastRebootRequestedAt
	return last == nil || last.Before(&rec.RequestedAt)
}

// rebootOutcomeOf maps the Terminal outcome of a signed Reboot attempt to the
// reason the request is recorded with.
func rebootOutcomeOf(outcome infravirtrigaudiov1beta1.OperationAttemptOutcome) string {
	switch {
	case outcome == infravirtrigaudiov1beta1.OperationAttemptOutcomeSucceeded:
		return k8s.ReasonRebootCompleted
	case notPerformed(outcome):
		return k8s.ReasonRebootRefused
	}
	return k8s.ReasonRebootOutcomeUnknown
}

// rebootAttemptOf returns vm's Reboot attempt marker if it is the attempt of
// the recorded reboot rec (numbered after rec.PreviousAttempt), or nil when
// that attempt was not written yet.
func rebootAttemptOf(vm *infravirtrigaudiov1beta1.VirtualMachine,
	rec *infravirtrigaudiov1beta1.RebootInProgress) *infravirtrigaudiov1beta1.OperationAttempt {
	a := findAttempt(vm, contracts.OperationKindReboot)
	if a == nil || a.Attempt <= rec.PreviousAttempt {
		return nil
	}
	return a
}

// latestRebootAttempt is the number of vm's latest Reboot attempt, 0 for none.
func latestRebootAttempt(vm *infravirtrigaudiov1beta1.VirtualMachine) int64 {
	if a := findAttempt(vm, contracts.OperationKindReboot); a != nil {
		return a.Attempt
	}
	return 0
}

// rebootTaskRecorded reports whether vm's recorded task (status.lastTaskRef)
// is the task its recorded reboot returned.
func rebootTaskRecorded(vm *infravirtrigaudiov1beta1.VirtualMachine) bool {
	rec := vm.Status.RebootInProgress
	return rec != nil && rec.TaskRef != "" && rec.TaskRef == vm.Status.LastTaskRef
}

// rebootTaskDone records the request of vm's recorded reboot once its task
// (status.lastTaskRef, rebootTaskRecorded) is over: RebootCompleted when it
// ended well, RebootFailed when it ended in failure (taskErr). The task is
// forgotten, the "Adjusting power state" marker settled, and the VM is
// described next. A failed task does not start the power-retry backoff: the
// reboot is not sent again for this request.
func (r *VirtualMachineReconciler) rebootTaskDone(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine,
	taskErr error) (ctrl.Result, error) {
	reason := k8s.ReasonRebootCompleted
	if taskErr != nil {
		log.FromContext(ctx).Error(taskErr, "Reboot task failed", "taskRef", vm.Status.LastTaskRef)
		reason = k8s.ReasonRebootFailed
	}
	vm.Status.LastTaskRef = ""
	r.powerTasks.Delete(vmSchedulingUID(vm))
	if powerAdjusting(vm) {
		k8s.SetReconfiguringCondition(&vm.Status.Conditions, metav1.ConditionFalse, k8s.ReasonReconcileSuccess,
			powerAdjustedMessage, vm.Generation)
	}
	if err := r.finishRebootAndWrite(ctx, vm, vm.Status.RebootInProgress.RequestedAt, reason); err != nil {
		res, _, rerr := rebootResult(err)
		return res, rerr
	}
	return ctrl.Result{RequeueAfter: createdDescribeFallback}, nil
}

// reconcileReboot decides vm's reboot request after the Describe desc, with
// desired the effective spec.powerState. handled is true when it made the
// reconcile's provider call (or must wait for its record to be written): the
// caller returns res and err. Otherwise the reconcile goes on; whatever was
// recorded is in vm's status, written here when it must be durable before
// anything else is decided.
func (r *VirtualMachineReconciler) reconcileReboot(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine,
	providerCR *infravirtrigaudiov1beta1.Provider, provider contracts.Provider, ref contracts.VMRef, desc contracts.DescribeResponse,
	desired infravirtrigaudiov1beta1.PowerState) (ctrl.Result, bool, error) {
	signed := identityRequired(providerCR)
	rec := vm.Status.RebootInProgress
	if rec != nil {
		if !signed {
			// The task of a recorded reboot is polled (and the record
			// finished) before Describe; a record without a task found here
			// is one whose answer was never stored, unless vm is a stale
			// copy: the API server is asked first. Whether the reboot was
			// sent is unknown, so it is not sent again.
			if !r.rebootAnswerLost(ctx, vm, rec) {
				return ctrl.Result{RequeueAfter: rebootRecordChangedRetry}, true, nil
			}
			if err := r.finishRebootAndWrite(ctx, vm, rec.RequestedAt, k8s.ReasonRebootOutcomeUnknown); err != nil {
				return rebootResult(err)
			}
			rec = nil
		} else if a := rebootAttemptOf(vm, rec); a != nil {
			if attemptInFlight(a.Phase) {
				// The identity gate drives an attempt in flight before
				// anything else; not reached in practice.
				return ctrl.Result{RequeueAfter: operationPollInterval}, true, nil
			}
			if err := r.finishRebootAndWrite(ctx, vm, rec.RequestedAt, rebootOutcomeOf(a.Outcome)); err != nil {
				return rebootResult(err)
			}
			rec = nil
		}
		// Otherwise (signed, no attempt written yet) nothing was sent: the
		// request is decided again below and the record reused.
	}

	if !infravirtrigaudiov1beta1.RebootRequestPending(vm) {
		if rec != nil {
			// The request changed to a value that asks for nothing before
			// its attempt was written: nothing was sent, the record goes.
			vm.Status.RebootInProgress = nil
		}
		return ctrl.Result{}, false, nil
	}
	want := *vm.Spec.RebootRequestedAt
	if rec != nil && !rec.RequestedAt.Equal(&want) {
		// A new value before the recorded reboot's attempt was written:
		// nothing was sent for the old one, which is superseded.
		vm.Status.RebootInProgress, rec = nil, nil
	}

	migration := r.activeSourceMigration(ctx, vm)
	if reason, wait := rebootNotSent(vm, want, desired, desc.PowerState, r.now(), r.RebootRequestMaxAge, migration); reason != "" {
		if wait {
			// Not decided yet: the request is shown, and kept.
			if migration != "" && reason == k8s.ReasonRebootWaiting {
				setRebootConditionMessage(vm, metav1.ConditionTrue, reason, fmt.Sprintf(
					"The VM is the source of VMMigration %s, which is in progress; the reboot request waits until it is over",
					migration))
			} else {
				setRebootCondition(vm, metav1.ConditionTrue, reason)
			}
			vm.Status.RebootInProgress = nil
			return ctrl.Result{}, false, nil
		}
		// Recorded as not applied, durably, before the power state is
		// reconciled (so the decision and its event are made once).
		if err := r.finishRebootAndWrite(ctx, vm, want, reason); err != nil {
			return rebootResult(err)
		}
		return ctrl.Result{}, false, nil
	}

	// A reboot the Provider proved it did not perform is sent again only
	// once its backoff is over (sendReboot). Its RebootWaiting condition was
	// set when the Provider answered.
	if wait := r.rebootRetry.remaining(vmSchedulingUID(vm), r.now()); wait > 0 && rec == nil {
		// The rest of the VM is reconciled meanwhile.
		return ctrl.Result{}, false, nil
	}

	// The VM is On and asked to stay On: record the reboot, durably, before
	// it is sent.
	if rec == nil {
		rec = &infravirtrigaudiov1beta1.RebootInProgress{RequestedAt: want, IssuedAt: metav1.NewTime(r.now())}
		if signed {
			rec.PreviousAttempt = latestRebootAttempt(vm)
		}
		vm.Status.RebootInProgress = rec
		setRebootCondition(vm, metav1.ConditionTrue, k8s.ReasonRebootInProgress)
		if err := r.writeStatus(ctx, vm); err != nil {
			if apierrors.IsConflict(err) {
				// vm is not the stored VM (a stale copy, or it changed):
				// nothing is sent, and it is decided again from what is
				// stored.
				return ctrl.Result{RequeueAfter: rebootRecordChangedRetry}, true, nil
			}
			return ctrl.Result{}, true, fmt.Errorf("record the reboot of VirtualMachine %s/%s before sending it: %w", vm.Namespace, vm.Name, err)
		}
		r.recordEvent(vm, corev1.EventTypeNormal, k8s.ReasonRebootInProgress, rebootEventMessages[k8s.ReasonRebootInProgress])
	}
	// A status write replaces vm's status with the stored one: the record is
	// read back from it, and a copy is what the senders read.
	rec = vm.Status.RebootInProgress.DeepCopy()
	log.FromContext(ctx).Info("Rebooting the VM for spec.rebootRequestedAt", "requestedAt", want.UTC(), "signed", signed)
	if signed {
		return r.startIdentityReboot(ctx, vm, providerCR, provider, ref, rec)
	}
	return r.sendReboot(ctx, vm, provider, ref, rec)
}

// rebootNotSent decides a pending request want that is not sent now: the
// reason it is recorded with (wait false), or the reason it waits with (wait
// true). "" means the VM is On and asked to stay On: the reboot is sent.
// Nothing is recorded while the VM is in a state no decision can be made in.
// A request older than maxAge (0: no limit) when it would be acted on is
// recorded as RebootExpired. While migration names a VMMigration in progress
// whose source is the VM, the request waits.
func rebootNotSent(vm *infravirtrigaudiov1beta1.VirtualMachine, want metav1.Time, desired infravirtrigaudiov1beta1.PowerState,
	reported string, now time.Time, maxAge time.Duration, migration string) (reason string, wait bool) {
	switch {
	case infravirtrigaudiov1beta1.RebootRequestInFuture(&want, now):
		// Recorded, so that it can never fire once the clock reaches it.
		return k8s.ReasonRebootNotAppliedFuture, false
	case !want.After(vm.CreationTimestamp.Time):
		return k8s.ReasonRebootNotAppliedPredatesVM, false
	case desired != infravirtrigaudiov1beta1.PowerStateOn:
		// A power change to Off or OffGraceful wins over the reboot.
		return k8s.ReasonRebootNotAppliedPowerOff, false
	case maxAge > 0 && now.Sub(want.Time) > maxAge:
		// Too old to act on: a reboot long after it was asked for would
		// surprise its owner.
		return k8s.ReasonRebootExpired, false
	case migration != "":
		// A reboot of a migration's source could break its snapshot or export.
		return k8s.ReasonRebootWaiting, true
	case powerStateUnmanaged(reported):
		return k8s.ReasonRebootWaiting, true
	case reported == string(contracts.PowerStateOff):
		return k8s.ReasonRebootNotAppliedVMOff, false
	case reported != string(contracts.PowerStateOn):
		// Not reported yet (an empty state): wait for the next Describe.
		return k8s.ReasonRebootWaiting, true
	}
	return "", false
}

// rebootRefusal reports whether err, a Provider's answer to a reboot, proves
// it was not performed for the reason adjustPowerState holds a VM for: an
// owner refusal (ownerRefusalHoldFor: the VM is not this VirtualMachine's, or
// its owner stamp cannot be read) or an image artifact (the object is a
// template, not a VM).
func rebootRefusal(err error) bool {
	if contracts.IsVMIsImageArtifact(err) {
		return true
	}
	_, refused := ownerRefusalHoldFor(err)
	return refused
}

// rebootPowerErrorHold sets vm's condition for err, a failed reboot, as
// adjustPowerState does for a failed power operation, and returns when to
// reconcile again: a clustered VM's host-scoped answer (handleRoutedOpError),
// an image artifact (holdImageArtifactPower), an owner refusal
// (holdOwnerRefusal); any other failure changes nothing more: the
// RebootRequested condition carries it.
func (r *VirtualMachineReconciler) rebootPowerErrorHold(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine,
	ref contracts.VMRef, err error) ctrl.Result {
	if res, handled := r.handleRoutedOpError(ctx, vm, ref, err, errReasonProviderPower); handled {
		return res
	}
	if contracts.IsVMIsImageArtifact(err) {
		return r.holdImageArtifactPower(ctx, vm, err)
	}
	if res, held := r.holdOwnerRefusal(ctx, vm, ref, err, "reboot"); held {
		return res
	}
	return ctrl.Result{RequeueAfter: routedCallRetryAfter(ref, err)}
}

// activeSourceMigration returns the name of a VMMigration in vm's namespace,
// in a non-terminal phase (not Ready, and not Failed for good), whose
// spec.source.vmRef names vm; "" when there is none. A list that fails is
// answered as a migration in progress ("(unknown)"): the reboot waits rather
// than risk one.
func (r *VirtualMachineReconciler) activeSourceMigration(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine) string {
	list := &infravirtrigaudiov1beta1.VMMigrationList{}
	if err := r.List(ctx, list, client.InNamespace(vm.Namespace)); err != nil {
		log.FromContext(ctx).Info("Cannot list the VMMigrations; the reboot request waits", "error", err.Error())
		return migrationUnknown
	}
	for i := range list.Items {
		m := &list.Items[i]
		if m.Spec.Source.VMRef.Name != vm.Name || m.Status.Phase == infravirtrigaudiov1beta1.MigrationPhaseReady ||
			migrationTerminallyFailed(m) {
			continue
		}
		return m.Name
	}
	return ""
}

// migrationUnknown names the migration of activeSourceMigration when the
// VMMigrations could not be listed.
const migrationUnknown = "(unknown)"

// startIdentityReboot starts (or, while it cannot start yet, keeps asking
// for) the signed Reboot attempt of the recorded reboot rec. An attempt that
// ends while this reconcile drives it is recorded at once.
func (r *VirtualMachineReconciler) startIdentityReboot(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine,
	providerCR *infravirtrigaudiov1beta1.Provider, provider contracts.Provider, ref contracts.VMRef,
	rec *infravirtrigaudiov1beta1.RebootInProgress) (ctrl.Result, bool, error) {
	res, err := r.startIdentityPowerOp(ctx, vm, providerCR, provider, ref, contracts.OperationKindReboot)
	if err != nil {
		return res, true, err
	}
	if a := rebootAttemptOf(vm, rec); a != nil && a.Phase == infravirtrigaudiov1beta1.OperationAttemptPhaseTerminal {
		if werr := r.finishRebootAndWrite(ctx, vm, rec.RequestedAt, rebootOutcomeOf(a.Outcome)); werr != nil {
			return rebootResult(werr)
		}
	}
	return res, true, nil
}

// sendReboot sends the recorded reboot rec through the Provider's power
// operation (a Provider that does not require operation identity) and
// records what the answer establishes.
func (r *VirtualMachineReconciler) sendReboot(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine,
	provider contracts.Provider, ref contracts.VMRef, rec *infravirtrigaudiov1beta1.RebootInProgress) (ctrl.Result, bool, error) {
	logger := log.FromContext(ctx)
	taskRef, err := provider.Power(ctx, ref, contracts.PowerOpReboot)
	switch {
	case err != nil && contracts.IsNotSupported(err):
		if werr := r.finishRebootAndWrite(ctx, vm, rec.RequestedAt, k8s.ReasonRebootUnsupported); werr != nil {
			return rebootResult(werr)
		}
		return ctrl.Result{RequeueAfter: createdDescribeFallback}, true, nil
	case err != nil && contracts.IsNothingDone(err):
		// Proven not performed: nothing was rebooted, so the request is
		// kept, the record dropped, and the reboot sent again later.
		// It is sent again after a backoff (5 s doubling to
		// rebootRetryMaxInterval), and only while the request has not
		// expired (--reboot-request-max-age).
		wait := r.rebootRetry.nextWithin(vmSchedulingUID(vm), r.now(), providerErrorRetryInterval, rebootRetryMaxInterval)
		logger.Info("The reboot was not performed; it is sent again later", "error", providerFailureDetail(err), "wait", wait)
		vm.Status.RebootInProgress = nil
		setRebootConditionMessage(vm, metav1.ConditionTrue, k8s.ReasonRebootWaiting, fmt.Sprintf(
			"The Provider did not perform the reboot; it is sent again in %s", wait.Round(time.Second)))
		res, handled := r.handleRoutedOpError(ctx, vm, ref, err, errReasonProviderPower)
		if werr := r.writeRebootStatus(ctx, vm); werr != nil {
			return rebootResult(werr)
		}
		if !handled {
			res = ctrl.Result{RequeueAfter: routedCallRetryAfter(ref, err)}
		}
		if res.RequeueAfter < wait {
			res.RequeueAfter = wait
		}
		return res, true, nil
	case err != nil:
		// A refusal that proves the reboot was not performed (the VM is
		// not this VirtualMachine's, its owner stamp cannot be read, or it
		// is an image artifact) is RebootRefused; any other error leaves
		// the outcome unknown (RebootFailed). Either way the request is
		// recorded and never sent again, and the VM's own condition is set
		// as for any power operation (rebootPowerErrorHold).
		reason := k8s.ReasonRebootFailed
		if rebootRefusal(err) {
			reason = k8s.ReasonRebootRefused
			logger.Info("The Provider refused the reboot", "error", providerFailureDetail(err))
		} else {
			logger.Error(err, "The reboot failed")
		}
		r.finishReboot(ctx, vm, rec.RequestedAt, reason)
		res := r.rebootPowerErrorHold(ctx, vm, ref, err)
		// The holds write the status without reporting a failure: the
		// reboot record is written (again) here, so it is never lost.
		if werr := r.writeRebootStatus(ctx, vm); werr != nil {
			return rebootResult(werr)
		}
		r.rebootEvent(vm, reason)
		return res, true, nil
	case taskRef == "":
		// Performed when the Provider answered.
		if werr := r.finishRebootAndWrite(ctx, vm, rec.RequestedAt, k8s.ReasonRebootCompleted); werr != nil {
			return rebootResult(werr)
		}
		return ctrl.Result{RequeueAfter: createdDescribeFallback}, true, nil
	}
	// An asynchronous reboot: its task is polled like any power task, and
	// the request recorded when it ends (rebootTaskDone).
	recorded := rec.DeepCopy()
	recorded.TaskRef = taskRef
	vm.Status.RebootInProgress = recorded
	vm.Status.LastTaskRef = taskRef
	r.powerTasks.Store(vmSchedulingUID(vm), taskRef)
	if mayMarkPowerAdjusting(vm) {
		k8s.SetReconfiguringCondition(&vm.Status.Conditions, metav1.ConditionTrue, k8s.ReasonUpdating, powerAdjustingMessage, vm.Generation)
	}
	if werr := r.writeRebootStatus(ctx, vm); werr != nil {
		return rebootResult(werr)
	}
	return ctrl.Result{RequeueAfter: providerErrorRetryInterval}, true, nil
}
