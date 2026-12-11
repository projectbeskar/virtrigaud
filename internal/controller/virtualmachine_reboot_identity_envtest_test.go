//go:build virtrigaud_dev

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
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/k8s"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// These specs run spec.rebootRequestedAt against a cloudhypervisor Provider
// that requires operation identity (the instrumented fake behind TLS gRPC, as
// in virtualmachine_operation_identity_kinds_envtest_test.go): the request is
// sent as a signed Reboot attempt, with the attempt machinery of PowerOn and
// PowerOff, and a manager restarted at any crash point of that attempt ends
// with exactly one executed reboot and the request recorded.

// requestIdentityReboot sets the VM's spec.rebootRequestedAt to n seconds
// after its creation and returns the value.
func (e *identityEnv) requestIdentityReboot(ctx context.Context, key client.ObjectKey, n int) metav1.Time {
	at := metav1.NewTime(getIdentityVM(ctx, Default, key).CreationTimestamp.Add(time.Duration(n) * time.Second))
	e.patchVM(ctx, key, func(vm *infravirtrigaudiov1beta1.VirtualMachine) { vm.Spec.RebootRequestedAt = &at })
	return at
}

// waitRebootRecorded waits (finishing the fake's tasks) until the VM records
// at as the reboot request acted on, with reason.
func (e *identityEnv) waitRebootRecorded(ctx context.Context, key client.ObjectKey, at metav1.Time, reason string) {
	Eventually(func(g Gomega) {
		g.Expect(e.target.FinishTasks()).To(Succeed())
		vm := getIdentityVM(ctx, g, key)
		g.Expect(vm.Status.LastRebootRequestedAt).NotTo(BeNil())
		g.Expect(vm.Status.LastRebootRequestedAt.Equal(&at)).To(BeTrue())
		g.Expect(vm.Status.RebootInProgress).To(BeNil())
		g.Expect(rebootReason(vm)).To(Equal(reason))
	}, "60s", "100ms").Should(Succeed())
}

var _ = Describe("VirtualMachine reboot request against a Provider that requires operation identity (envtest, development build)", func() {
	ctx := context.Background()

	It("sends one signed Reboot attempt per value, and a second for a new value", func() {
		e := newIdentityEnv(ctx)
		key := e.settledVM(ctx, "reboot-req", infravirtrigaudiov1beta1.PowerStateOn)
		before := e.target.AcceptedOperations(providerv1.OperationKind_OPERATION_KIND_REBOOT)
		e.startManager(ctx, nil)

		first := e.requestIdentityReboot(ctx, key, 1)
		a := e.waitAttempt(ctx, key, contracts.OperationKindReboot)
		Expect(a.Attempt).To(Equal(int64(1)))
		Expect(e.opIDsOf(providerv1.Provider_Power_FullMethodName)).To(HaveKey(a.OpID), "the Reboot went through the signed Power path")
		e.waitRebootRecorded(ctx, key, first, k8s.ReasonRebootCompleted)
		Consistently(func() int {
			return e.target.AcceptedOperations(providerv1.OperationKind_OPERATION_KIND_REBOOT) - before
		}, "2s", "100ms").Should(Equal(1), "one reboot for one value")

		// A new value: a second attempt (after the repeat gap of the kind).
		second := e.requestIdentityReboot(ctx, key, 2)
		e.waitRebootRecorded(ctx, key, second, k8s.ReasonRebootCompleted)
		Expect(findAttempt(getIdentityVM(ctx, Default, key), contracts.OperationKindReboot).Attempt).To(Equal(int64(2)))
		Consistently(func() int {
			return e.target.AcceptedOperations(providerv1.OperationKind_OPERATION_KIND_REBOOT) - before
		}, "1s", "100ms").Should(Equal(2))
	})

	It("records a request for a VM that is Off without a Reboot attempt", func() {
		e := newIdentityEnv(ctx)
		key := e.settledVM(ctx, "reboot-off", infravirtrigaudiov1beta1.PowerStateOff)
		e.startManager(ctx, nil)
		at := e.requestIdentityReboot(ctx, key, 1)
		e.waitRebootRecorded(ctx, key, at, k8s.ReasonRebootNotAppliedPowerOff)
		Expect(findAttempt(getIdentityVM(ctx, Default, key), contracts.OperationKindReboot)).To(BeNil())
		Expect(e.target.AcceptedOperations(providerv1.OperationKind_OPERATION_KIND_REBOOT)).To(BeZero())
	})

	DescribeTable("a manager restarted at a crash point of the Reboot attempt ends with one reboot and the request recorded",
		func(point operationCrashPoint) {
			e := newIdentityEnv(ctx)
			key := e.settledVM(ctx, "reboot-crash", infravirtrigaudiov1beta1.PowerStateOn)
			before := e.target.AcceptedOperations(providerv1.OperationKind_OPERATION_KIND_REBOOT)

			crashed := make(chan struct{})
			stop := e.startManager(ctx, crashAt(point, contracts.OperationKindReboot, crashed))
			at := e.requestIdentityReboot(ctx, key, 1)
			Eventually(func(g Gomega) {
				g.Expect(e.target.FinishTasks()).To(Succeed())
				g.Expect(crashed).To(BeClosed())
			}, "30s", "100ms").Should(Succeed())
			stop()
			Expect(getIdentityVM(ctx, Default, key).Status.RebootInProgress).NotTo(BeNil(), "the reboot was recorded before it was sent")

			e.startManager(ctx, nil)
			a := e.waitAttempt(ctx, key, contracts.OperationKindReboot)
			Expect(a.Attempt).To(Equal(int64(1)))
			e.waitRebootRecorded(ctx, key, at, k8s.ReasonRebootCompleted)
			Consistently(func() int {
				return e.target.AcceptedOperations(providerv1.OperationKind_OPERATION_KIND_REBOOT) - before
			}, "1s", "100ms").Should(Equal(1), "exactly one Reboot was executed")
		},
		Entry("after Prepared", crashAfterPrepared),
		Entry("after the send", crashAfterSend),
		Entry("after the task's outcome is read", crashAfterReply),
		Entry("after Terminal", crashAfterTerminal),
	)

	It("never records a not-sent reason from a stale copy that lacks the Reboot attempt marker", func() {
		e := newIdentityEnv(ctx)
		key := e.settledVM(ctx, "reboot-stale", infravirtrigaudiov1beta1.PowerStateOn)
		before := e.target.AcceptedOperations(providerv1.OperationKind_OPERATION_KIND_REBOOT)

		// A manager records the reboot, writes its Prepared attempt marker
		// and stops there.
		crashed := make(chan struct{})
		stop := e.startManager(ctx, crashAt(crashAfterPrepared, contracts.OperationKindReboot, crashed))
		at := e.requestIdentityReboot(ctx, key, 1)
		Eventually(crashed, "30s").Should(BeClosed())
		stop()
		stored := getIdentityVM(ctx, Default, key)
		Expect(stored.Status.RebootInProgress).NotTo(BeNil())
		Expect(findAttempt(stored, contracts.OperationKindReboot)).NotTo(BeNil())

		// The owner then asks for Off. A copy of the VM from before the marker
		// was written (a lagging cache) still records the reboot, and sees
		// no attempt: on its own it would decide that nothing was sent and
		// record the request as not applied, while the signed Reboot runs.
		e.patchVM(ctx, key, func(vm *infravirtrigaudiov1beta1.VirtualMachine) {
			vm.Spec.PowerState = infravirtrigaudiov1beta1.PowerStateOff
		})
		stale := stored.DeepCopy()
		stale.Spec.PowerState = infravirtrigaudiov1beta1.PowerStateOff
		var attempts []infravirtrigaudiov1beta1.OperationAttempt
		for _, a := range stale.Status.OperationAttempts {
			if a.Kind != infravirtrigaudiov1beta1.OperationAttemptKindReboot {
				attempts = append(attempts, a)
			}
		}
		stale.Status.OperationAttempts = attempts

		provider := &infravirtrigaudiov1beta1.Provider{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(e.provider), provider)).To(Succeed())
		r := &VirtualMachineReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), APIReader: k8sClient,
			RemoteResolver: identityResolver{p: e.client}, Recorder: record.NewFakeRecorder(100),
			HostAnswers: e.hostAnswers(ctx, e.trust), OperationIntentAuth: e.auth}
		_, err := r.reconcileVM(ctx, stale)
		Expect(err).NotTo(HaveOccurred())
		got := getIdentityVM(ctx, Default, key)
		Expect(got.Status.LastRebootRequestedAt).To(BeNil(), "nothing recorded from the stale copy")
		Expect(got.Status.RebootInProgress).NotTo(BeNil(), "the record of the reboot in flight is kept")

		// A manager with the stored view finishes the Reboot and records it.
		e.startManager(ctx, nil)
		e.waitRebootRecorded(ctx, key, at, k8s.ReasonRebootCompleted)
		Expect(e.target.AcceptedOperations(providerv1.OperationKind_OPERATION_KIND_REBOOT) - before).To(Equal(1))
	})
})
