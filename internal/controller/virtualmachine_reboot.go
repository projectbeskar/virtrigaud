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
//   - spec.powerState Off or OffGraceful: the power change wins; the request
//     is recorded as not applied (RebootNotAppliedPowerOff);
//   - the VM observed Off: recorded as not applied (RebootNotAppliedVMOff);
//   - Suspended or Unknown: the request waits (RebootWaiting);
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
// was definitely refused, or its outcome cannot be learned. A request whose
// reboot the Provider proved it did not perform (IsNothingDone) is kept and
// sent again later.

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
	k8s.ReasonRebootUnsupported: "The VM's Provider does not support a reboot: the request is recorded and not applied",
	k8s.ReasonRebootRefused: "The Provider did not perform the reboot: the request is recorded and not applied; " +
		"set spec.rebootRequestedAt to the current time to ask again",
	k8s.ReasonRebootFailed: "The Provider answered the reboot with an error; whether the VM rebooted is not known. " +
		"The request is recorded; set spec.rebootRequestedAt to the current time to ask again",
	k8s.ReasonRebootOutcomeUnknown: "The operator cannot tell whether the reboot it recorded was performed; it is not " +
		"sent again for this request. Set spec.rebootRequestedAt to the current time to ask again",
	k8s.ReasonRebootRequestInFuture: fmt.Sprintf("spec.rebootRequestedAt is more than %s in the future and is not acted on; "+
		"set it to the current time to request a reboot", infravirtrigaudiov1beta1.RebootRequestMaxFutureSkew),
}

// rebootEventTypes are the event types of the reasons that record a request:
// Normal for one acted on as asked or that could not apply, Warning for one
// that failed.
var rebootEventTypes = map[string]string{
	k8s.ReasonRebootCompleted:            corev1.EventTypeNormal,
	k8s.ReasonRebootNotAppliedVMOff:      corev1.EventTypeNormal,
	k8s.ReasonRebootNotAppliedPowerOff:   corev1.EventTypeNormal,
	k8s.ReasonRebootNotAppliedPredatesVM: corev1.EventTypeNormal,
	k8s.ReasonRebootUnsupported:          corev1.EventTypeWarning,
	k8s.ReasonRebootRefused:              corev1.EventTypeWarning,
	k8s.ReasonRebootFailed:               corev1.EventTypeWarning,
	k8s.ReasonRebootOutcomeUnknown:       corev1.EventTypeWarning,
}

// setRebootCondition sets vm's RebootRequested condition to status with
// reason and its message.
func setRebootCondition(vm *infravirtrigaudiov1beta1.VirtualMachine, status metav1.ConditionStatus, reason string) {
	k8s.SetCondition(&vm.Status.Conditions, k8s.ConditionRebootRequested, status, reason, rebootEventMessages[reason], vm.Generation)
}

// finishReboot records the request at as acted on with reason: it becomes
// status.lastRebootRequestedAt, status.rebootInProgress is cleared, the
// RebootRequested condition is set False and an event is recorded. The
// caller writes the status.
func (r *VirtualMachineReconciler) finishReboot(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine, at metav1.Time,
	reason string) {
	done := at
	vm.Status.LastRebootRequestedAt = &done
	vm.Status.RebootInProgress = nil
	setRebootCondition(vm, metav1.ConditionFalse, reason)
	log.FromContext(ctx).Info("Reboot request recorded", "requestedAt", at.UTC(), "reason", reason)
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
	return r.writeRebootStatus(ctx, vm)
}

// writeRebootStatus writes vm's status after a reboot was sent or its outcome
// learned. A conflict (the VirtualMachine changed since it was read, typically
// its spec: a new reboot request) would otherwise leave what the Provider
// answered unrecorded, and the next reconcile would have to record the reboot
// as RebootOutcomeUnknown. So on a conflict the VirtualMachine is read again
// from the API server and only the reboot record (status.lastRebootRequestedAt,
// status.rebootInProgress, status.lastTaskRef and the RebootRequested
// condition) is written onto it; the rest of vm's status is written by the
// next reconcile. vm takes the new resourceVersion.
func (r *VirtualMachineReconciler) writeRebootStatus(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine) error {
	err := r.writeStatus(ctx, vm)
	if err == nil || !apierrors.IsConflict(err) {
		if err != nil {
			return fmt.Errorf("record the reboot request of VirtualMachine %s/%s: %w", vm.Namespace, vm.Name, err)
		}
		return nil
	}
	var reader client.Reader = r.Client
	if r.APIReader != nil {
		reader = r.APIReader
	}
	cond := meta.FindStatusCondition(vm.Status.Conditions, k8s.ConditionRebootRequested)
	err = retry.RetryOnConflict(retry.DefaultRetry, func() error {
		fresh := &infravirtrigaudiov1beta1.VirtualMachine{}
		if err := reader.Get(ctx, client.ObjectKeyFromObject(vm), fresh); err != nil {
			return err
		}
		if fresh.UID != vm.UID {
			return errVMRecreated
		}
		fresh.Status.LastRebootRequestedAt = vm.Status.LastRebootRequestedAt.DeepCopy()
		fresh.Status.RebootInProgress = vm.Status.RebootInProgress.DeepCopy()
		fresh.Status.LastTaskRef = vm.Status.LastTaskRef
		if cond != nil {
			meta.SetStatusCondition(&fresh.Status.Conditions, *cond)
		}
		if err := r.Status().Update(ctx, fresh); err != nil {
			return err
		}
		vm.ResourceVersion = fresh.ResourceVersion
		return nil
	})
	if err != nil {
		return fmt.Errorf("record the reboot request of VirtualMachine %s/%s: %w", vm.Namespace, vm.Name, err)
	}
	return nil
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
		return ctrl.Result{}, err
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
			// is one whose answer was never stored. Whether the reboot was
			// sent is unknown, so it is not sent again.
			if err := r.finishRebootAndWrite(ctx, vm, rec.RequestedAt, k8s.ReasonRebootOutcomeUnknown); err != nil {
				return ctrl.Result{}, true, err
			}
			rec = nil
		} else if a := rebootAttemptOf(vm, rec); a != nil {
			if attemptInFlight(a.Phase) {
				// The identity gate drives an attempt in flight before
				// anything else; not reached in practice.
				return ctrl.Result{RequeueAfter: operationPollInterval}, true, nil
			}
			if err := r.finishRebootAndWrite(ctx, vm, rec.RequestedAt, rebootOutcomeOf(a.Outcome)); err != nil {
				return ctrl.Result{}, true, err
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

	if reason, wait := rebootNotSent(vm, want, desired, desc.PowerState, r.now()); reason != "" {
		if wait {
			// Not decided yet: the request is shown, and kept.
			status := metav1.ConditionTrue
			if reason == k8s.ReasonRebootRequestInFuture {
				status = metav1.ConditionFalse
			}
			setRebootCondition(vm, status, reason)
			vm.Status.RebootInProgress = nil
			return ctrl.Result{}, false, nil
		}
		// Recorded as not applied, durably, before the power state is
		// reconciled (so the decision and its event are made once).
		if err := r.finishRebootAndWrite(ctx, vm, want, reason); err != nil {
			return ctrl.Result{}, true, err
		}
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
func rebootNotSent(vm *infravirtrigaudiov1beta1.VirtualMachine, want metav1.Time, desired infravirtrigaudiov1beta1.PowerState,
	reported string, now time.Time) (reason string, wait bool) {
	switch {
	case infravirtrigaudiov1beta1.RebootRequestInFuture(&want, now):
		return k8s.ReasonRebootRequestInFuture, true
	case !want.After(vm.CreationTimestamp.Time):
		return k8s.ReasonRebootNotAppliedPredatesVM, false
	case desired != infravirtrigaudiov1beta1.PowerStateOn:
		// A power change to Off or OffGraceful wins over the reboot.
		return k8s.ReasonRebootNotAppliedPowerOff, false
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
			return ctrl.Result{}, true, werr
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
			return ctrl.Result{}, true, werr
		}
		return ctrl.Result{RequeueAfter: createdDescribeFallback}, true, nil
	case err != nil && contracts.IsNothingDone(err):
		// Proven not performed: nothing was rebooted, so the request is
		// kept, the record dropped, and the reboot sent again later.
		logger.Info("The reboot was not performed; it is sent again later", "error", providerFailureDetail(err))
		vm.Status.RebootInProgress = nil
		if res, handled := r.handleRoutedOpError(ctx, vm, ref, err, errReasonProviderPower); handled {
			return res, true, nil
		}
		r.updateStatus(ctx, vm)
		return ctrl.Result{RequeueAfter: routedCallRetryAfter(ref, err)}, true, nil
	case err != nil:
		logger.Error(err, "The reboot failed")
		r.finishReboot(ctx, vm, rec.RequestedAt, k8s.ReasonRebootFailed)
		if res, handled := r.handleRoutedOpError(ctx, vm, ref, err, errReasonProviderPower); handled {
			return res, true, nil
		}
		if werr := r.writeRebootStatus(ctx, vm); werr != nil {
			return ctrl.Result{}, true, werr
		}
		return ctrl.Result{RequeueAfter: routedCallRetryAfter(ref, err)}, true, nil
	case taskRef == "":
		// Performed when the Provider answered.
		if werr := r.finishRebootAndWrite(ctx, vm, rec.RequestedAt, k8s.ReasonRebootCompleted); werr != nil {
			return ctrl.Result{}, true, werr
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
		return ctrl.Result{}, true, werr
	}
	return ctrl.Result{RequeueAfter: providerErrorRetryInterval}, true, nil
}
