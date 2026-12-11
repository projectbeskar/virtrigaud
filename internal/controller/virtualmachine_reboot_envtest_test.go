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
	"fmt"
	"strings"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/k8s"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
)

// rebootTestProvider is a single-host Provider for the reboot specs: it
// reports describe, records every power operation, and answers a power
// operation with powerTask (asynchronous) or powerErr, and IsTaskComplete
// with taskDone/taskErr.
type rebootTestProvider struct {
	stubProvider
	mu        sync.Mutex
	describe  contracts.DescribeResponse
	ops       []contracts.PowerOp
	powerTask string
	powerErr  error
	// onPower, when set, runs as Power is called (before it answers).
	onPower  func()
	taskDone bool
	taskErr  error
}

func (p *rebootTestProvider) Describe(_ context.Context, _ contracts.VMRef) (contracts.DescribeResponse, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.describe, nil
}

func (p *rebootTestProvider) Power(_ context.Context, _ contracts.VMRef, op contracts.PowerOp) (string, error) {
	p.mu.Lock()
	hook := p.onPower
	p.mu.Unlock()
	if hook != nil {
		hook()
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.ops = append(p.ops, op)
	if p.powerErr != nil {
		return "", p.powerErr
	}
	return p.powerTask, nil
}

func (p *rebootTestProvider) IsTaskComplete(_ context.Context, _ string) (bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.taskDone, p.taskErr
}

// count is how many power operations op were sent.
func (p *rebootTestProvider) count(op contracts.PowerOp) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := 0
	for _, o := range p.ops {
		if o == op {
			n++
		}
	}
	return n
}

// set changes the provider's answers under its lock.
func (p *rebootTestProvider) set(edit func(*rebootTestProvider)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	edit(p)
}

// rebootEnv is one bound single-host VM on an API server and its Provider.
type rebootEnv struct {
	key      client.ObjectKey
	rp       *rebootTestProvider
	recorder *record.FakeRecorder
	created  time.Time
}

// newRebootEnv creates a VM bound to a Provider that reports it in power
// state reported, with spec.powerState desired and its size recorded (no
// Reconfigure is due).
func newRebootEnv(desired infravirtrigaudiov1beta1.PowerState, reported contracts.PowerState) *rebootEnv {
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "reboot-"}}
	Expect(k8sClient.Create(ctx, ns)).To(Succeed())
	prov := holdTestProvider(ns.Name)
	Expect(k8sClient.Create(ctx, prov)).To(Succeed())
	prov.Status.Runtime = &infravirtrigaudiov1beta1.ProviderRuntimeStatus{Phase: "Running", Endpoint: "provider:9443"}
	Expect(k8sClient.Status().Update(ctx, prov)).To(Succeed())
	Expect(k8sClient.Create(ctx, envtestClass(ns.Name, "small", nil))).To(Succeed())
	vm := &infravirtrigaudiov1beta1.VirtualMachine{
		ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: ns.Name, Finalizers: []string{infravirtrigaudiov1beta1.VirtualMachineFinalizer}},
		Spec: infravirtrigaudiov1beta1.VirtualMachineSpec{
			ProviderRef:  infravirtrigaudiov1beta1.ObjectRef{Name: prov.Name},
			ClassRef:     infravirtrigaudiov1beta1.ObjectRef{Name: "small"},
			ImportedDisk: &infravirtrigaudiov1beta1.ImportedDiskRef{DiskID: "disk-1", Format: "qcow2", Source: "manual"},
			PowerState:   desired,
		},
	}
	Expect(k8sClient.Create(ctx, vm)).To(Succeed())
	removeVMFinalizersOnCleanup(vm)
	cpu, mem := int32(2), int64(2048)
	vm.Status.ID = "vm-1"
	vm.Status.BoundProvider = &infravirtrigaudiov1beta1.BoundProviderRef{Namespace: ns.Name, Name: prov.Name, UID: string(prov.UID)}
	vm.Status.CurrentResources = &infravirtrigaudiov1beta1.VirtualMachineResources{CPU: &cpu, MemoryMiB: &mem}
	Expect(k8sClient.Status().Update(ctx, vm)).To(Succeed())
	return &rebootEnv{
		key:      client.ObjectKeyFromObject(vm),
		rp:       &rebootTestProvider{describe: contracts.DescribeResponse{Exists: true, PowerState: string(reported), IPs: []string{"10.0.0.5"}}},
		recorder: record.NewFakeRecorder(100),
		created:  vm.CreationTimestamp.Time,
	}
}

// reconciler is a new reconciler: a new manager process, with nothing in
// memory.
func (e *rebootEnv) reconciler() *VirtualMachineReconciler {
	return &VirtualMachineReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), APIReader: k8sClient,
		RemoteResolver: &stubResolver{provider: e.rp}, Recorder: e.recorder}
}

func (e *rebootEnv) reconcile(r *VirtualMachineReconciler) {
	_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: e.key})
	Expect(err).NotTo(HaveOccurred())
}

func (e *rebootEnv) get() *infravirtrigaudiov1beta1.VirtualMachine {
	got := &infravirtrigaudiov1beta1.VirtualMachine{}
	Expect(k8sClient.Get(ctx, e.key, got)).To(Succeed())
	return got
}

func (e *rebootEnv) update(mutate func(*infravirtrigaudiov1beta1.VirtualMachine)) {
	Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
		fresh := e.get()
		mutate(fresh)
		return k8sClient.Update(ctx, fresh)
	})).To(Succeed())
}

// request sets spec.rebootRequestedAt to n seconds after the VM's creation.
func (e *rebootEnv) request(n int) metav1.Time {
	at := metav1.NewTime(e.created.Add(time.Duration(n) * time.Second))
	e.update(func(vm *infravirtrigaudiov1beta1.VirtualMachine) { vm.Spec.RebootRequestedAt = &at })
	return at
}

// rebootReason is the VM's RebootRequested reason, or "".
func rebootReason(vm *infravirtrigaudiov1beta1.VirtualMachine) string {
	c := meta.FindStatusCondition(vm.Status.Conditions, k8s.ConditionRebootRequested)
	if c == nil {
		return ""
	}
	return c.Reason
}

// recordedAt reports whether vm records at as the request acted on.
func recordedAt(vm *infravirtrigaudiov1beta1.VirtualMachine, at metav1.Time) bool {
	return vm.Status.LastRebootRequestedAt != nil && vm.Status.LastRebootRequestedAt.Equal(&at)
}

// hasEvent reports whether the recorder holds an event with reason (it
// drains what it reads).
func (e *rebootEnv) hasEvent(reason string) bool {
	found := false
	for {
		select {
		case ev := <-e.recorder.Events:
			if !found {
				found = strings.Contains(ev, " "+reason+" ")
			}
		default:
			return found
		}
	}
}

var _ = Describe("VirtualMachine reboot request (envtest)", func() {
	It("reboots a VM that is On once per value, and again for a new value", func() {
		e := newRebootEnv(infravirtrigaudiov1beta1.PowerStateOn, contracts.PowerStateOn)
		r := e.reconciler()
		e.reconcile(r)
		Expect(e.get().Status.LastRebootRequestedAt).To(BeNil())

		first := e.request(1)
		e.reconcile(r)
		Expect(e.rp.count(contracts.PowerOpReboot)).To(Equal(1))
		got := e.get()
		Expect(recordedAt(got, first)).To(BeTrue(), "recorded once the provider answered")
		Expect(got.Status.RebootInProgress).To(BeNil())
		Expect(rebootReason(got)).To(Equal(k8s.ReasonRebootCompleted))
		c := meta.FindStatusCondition(got.Status.Conditions, k8s.ConditionRebootRequested)
		Expect(c.Status).To(Equal(metav1.ConditionFalse))
		Expect(c.ObservedGeneration).To(Equal(got.Generation))
		Expect(e.hasEvent(k8s.ReasonRebootCompleted)).To(BeTrue())

		// The same value again (and a new manager): no second reboot.
		for range 3 {
			e.reconcile(e.reconciler())
		}
		Expect(e.rp.count(contracts.PowerOpReboot)).To(Equal(1), "one reboot for one value")

		// A value moved backwards is ignored.
		e.request(0)
		e.reconcile(r)
		Expect(e.rp.count(contracts.PowerOpReboot)).To(Equal(1), "an earlier value asks for nothing")
		Expect(recordedAt(e.get(), first)).To(BeTrue())

		// A new, later value: one more reboot.
		second := e.request(2)
		e.reconcile(r)
		e.reconcile(r)
		Expect(e.rp.count(contracts.PowerOpReboot)).To(Equal(2))
		Expect(recordedAt(e.get(), second)).To(BeTrue())
		Expect(e.rp.count(contracts.PowerOpOn) + e.rp.count(contracts.PowerOpOff)).To(BeZero())
	})

	It("records a request for a VM that is Off as not applied, and powers it on as its spec asks", func() {
		e := newRebootEnv(infravirtrigaudiov1beta1.PowerStateOn, contracts.PowerStateOff)
		at := e.request(1)
		e.reconcile(e.reconciler())
		got := e.get()
		Expect(recordedAt(got, at)).To(BeTrue())
		Expect(rebootReason(got)).To(Equal(k8s.ReasonRebootNotAppliedVMOff))
		Expect(e.rp.count(contracts.PowerOpReboot)).To(BeZero())
		Expect(e.rp.count(contracts.PowerOpOn)).To(Equal(1), "the power state is reconciled as before")
		Expect(e.hasEvent(k8s.ReasonRebootNotAppliedVMOff)).To(BeTrue())
	})

	It("lets a pending power change to Off win over a reboot request", func() {
		e := newRebootEnv(infravirtrigaudiov1beta1.PowerStateOn, contracts.PowerStateOn)
		at := metav1.NewTime(e.created.Add(time.Second))
		e.update(func(vm *infravirtrigaudiov1beta1.VirtualMachine) {
			vm.Spec.PowerState = infravirtrigaudiov1beta1.PowerStateOffGraceful
			vm.Spec.RebootRequestedAt = &at
		})
		e.reconcile(e.reconciler())
		got := e.get()
		Expect(recordedAt(got, at)).To(BeTrue())
		Expect(rebootReason(got)).To(Equal(k8s.ReasonRebootNotAppliedPowerOff))
		Expect(e.rp.count(contracts.PowerOpReboot)).To(BeZero())
		Expect(e.rp.count(contracts.PowerOpShutdownGraceful)).To(Equal(1))
	})

	It("waits while the VM is Suspended, and reboots it once it is On", func() {
		e := newRebootEnv(infravirtrigaudiov1beta1.PowerStateOn, contracts.PowerState(infravirtrigaudiov1beta1.ObservedPowerStateSuspended))
		at := e.request(1)
		r := e.reconciler()
		e.reconcile(r)
		got := e.get()
		Expect(got.Status.LastRebootRequestedAt).To(BeNil())
		Expect(rebootReason(got)).To(Equal(k8s.ReasonRebootWaiting))
		Expect(e.rp.count(contracts.PowerOpReboot)).To(BeZero())

		e.rp.set(func(p *rebootTestProvider) { p.describe.PowerState = string(contracts.PowerStateOn) })
		e.reconcile(r)
		Expect(e.rp.count(contracts.PowerOpReboot)).To(Equal(1))
		Expect(recordedAt(e.get(), at)).To(BeTrue())
	})

	It("finishes an asynchronous reboot after a manager restart without sending it again", func() {
		e := newRebootEnv(infravirtrigaudiov1beta1.PowerStateOn, contracts.PowerStateOn)
		e.rp.set(func(p *rebootTestProvider) { p.powerTask = "task-reboot-1" })
		at := e.request(1)
		e.reconcile(e.reconciler())
		got := e.get()
		Expect(e.rp.count(contracts.PowerOpReboot)).To(Equal(1))
		Expect(got.Status.LastRebootRequestedAt).To(BeNil(), "not recorded before the task ends")
		Expect(got.Status.RebootInProgress).NotTo(BeNil())
		Expect(got.Status.RebootInProgress.TaskRef).To(Equal("task-reboot-1"))
		Expect(got.Status.LastTaskRef).To(Equal("task-reboot-1"))
		Expect(rebootReason(got)).To(Equal(k8s.ReasonRebootInProgress))

		// The manager restarts while the task runs: nothing is sent.
		restarted := e.reconciler()
		e.reconcile(restarted)
		e.reconcile(restarted)
		Expect(e.rp.count(contracts.PowerOpReboot)).To(Equal(1))

		e.rp.set(func(p *rebootTestProvider) { p.taskDone = true })
		e.reconcile(restarted)
		e.reconcile(restarted)
		got = e.get()
		Expect(recordedAt(got, at)).To(BeTrue())
		Expect(got.Status.RebootInProgress).To(BeNil())
		Expect(got.Status.LastTaskRef).To(BeEmpty())
		Expect(rebootReason(got)).To(Equal(k8s.ReasonRebootCompleted))
		Expect(powerAdjusting(got)).To(BeFalse(), "the power marker is settled")
		Expect(e.rp.count(contracts.PowerOpReboot)).To(Equal(1), "exactly one reboot")
	})

	It("records a failed reboot task without sending the reboot again", func() {
		e := newRebootEnv(infravirtrigaudiov1beta1.PowerStateOn, contracts.PowerStateOn)
		e.rp.set(func(p *rebootTestProvider) { p.powerTask = "task-reboot-1" })
		at := e.request(1)
		r := e.reconciler()
		e.reconcile(r)
		e.rp.set(func(p *rebootTestProvider) {
			p.taskDone, p.taskErr = true, fmt.Errorf("task failed: guest tools not running")
		})
		e.reconcile(r)
		e.reconcile(r)
		got := e.get()
		Expect(recordedAt(got, at)).To(BeTrue())
		Expect(rebootReason(got)).To(Equal(k8s.ReasonRebootFailed))
		Expect(e.rp.count(contracts.PowerOpReboot)).To(Equal(1))
	})

	It("records a reboot whose answer was lost in a restart as RebootOutcomeUnknown, and never sends it again", func() {
		e := newRebootEnv(infravirtrigaudiov1beta1.PowerStateOn, contracts.PowerStateOn)
		at := e.request(1)
		// A manager wrote the record and stopped before it stored the
		// provider's answer.
		Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
			vm := e.get()
			vm.Status.RebootInProgress = &infravirtrigaudiov1beta1.RebootInProgress{RequestedAt: at, IssuedAt: metav1.Now()}
			return k8sClient.Status().Update(ctx, vm)
		})).To(Succeed())

		e.reconcile(e.reconciler())
		e.reconcile(e.reconciler())
		got := e.get()
		Expect(e.rp.count(contracts.PowerOpReboot)).To(BeZero(), "never sent twice for one value")
		Expect(recordedAt(got, at)).To(BeTrue())
		Expect(got.Status.RebootInProgress).To(BeNil())
		Expect(rebootReason(got)).To(Equal(k8s.ReasonRebootOutcomeUnknown))
		Expect(e.hasEvent(k8s.ReasonRebootOutcomeUnknown)).To(BeTrue())
	})

	It("records a Provider that does not support a reboot, and keeps the VM Ready", func() {
		e := newRebootEnv(infravirtrigaudiov1beta1.PowerStateOn, contracts.PowerStateOn)
		r := e.reconciler()
		e.reconcile(r)
		e.rp.set(func(p *rebootTestProvider) { p.powerErr = contracts.NewNotSupportedError("reboot is not supported") })
		at := e.request(1)
		e.reconcile(r)
		e.reconcile(r)
		got := e.get()
		Expect(recordedAt(got, at)).To(BeTrue())
		Expect(rebootReason(got)).To(Equal(k8s.ReasonRebootUnsupported))
		Expect(e.rp.count(contracts.PowerOpReboot)).To(Equal(1), "asked once, never again")
		ready := meta.FindStatusCondition(got.Status.Conditions, k8s.ConditionReady)
		Expect(ready).NotTo(BeNil())
		Expect(ready.Status).To(Equal(metav1.ConditionTrue), "the VM is not failed")
	})

	It("sends a reboot the provider proved it did not perform again after a backoff, once", func() {
		e := newRebootEnv(infravirtrigaudiov1beta1.PowerStateOn, contracts.PowerStateOn)
		e.rp.set(func(p *rebootTestProvider) { p.powerErr = fmt.Errorf("power: %w", contracts.ErrRequestNotSent) })
		at := e.request(1)
		r := e.reconciler()
		var offset time.Duration
		r.clock = func() time.Time { return time.Now().Add(offset) }
		e.reconcile(r)
		got := e.get()
		Expect(got.Status.LastRebootRequestedAt).To(BeNil(), "nothing was done: the request is kept")
		Expect(got.Status.RebootInProgress).To(BeNil())
		Expect(rebootReason(got)).To(Equal(k8s.ReasonRebootWaiting))

		// Refused again: the backoff doubles.
		offset = 6 * time.Second
		e.reconcile(r)
		Expect(e.rp.count(contracts.PowerOpReboot)).To(Equal(2))

		// Within the backoff (10 s now): nothing is sent.
		e.rp.set(func(p *rebootTestProvider) { p.powerErr = nil })
		offset = 12 * time.Second
		e.reconcile(r)
		Expect(e.rp.count(contracts.PowerOpReboot)).To(Equal(2), "not sent within the backoff")

		offset = 20 * time.Second
		e.reconcile(r)
		e.reconcile(r)
		Expect(e.rp.count(contracts.PowerOpReboot)).To(Equal(3), "two refused deliveries, one reboot")
		Expect(recordedAt(e.get(), at)).To(BeTrue())
		Expect(rebootReason(e.get())).To(Equal(k8s.ReasonRebootCompleted))
	})

	It("records a request older than --reboot-request-max-age as expired, also while it is being retried", func() {
		e := newRebootEnv(infravirtrigaudiov1beta1.PowerStateOn, contracts.PowerStateOn)
		r := e.reconciler()
		r.RebootRequestMaxAge = DefaultRebootRequestMaxAge
		var offset time.Duration
		r.clock = func() time.Time { return time.Now().Add(offset) }

		// Waiting while Suspended until it is too old.
		e.rp.set(func(p *rebootTestProvider) {
			p.describe.PowerState = string(infravirtrigaudiov1beta1.ObservedPowerStateSuspended)
		})
		first := e.request(1)
		e.reconcile(r)
		Expect(rebootReason(e.get())).To(Equal(k8s.ReasonRebootWaiting))
		offset = DefaultRebootRequestMaxAge + time.Minute
		e.reconcile(r)
		got := e.get()
		Expect(recordedAt(got, first)).To(BeTrue())
		Expect(rebootReason(got)).To(Equal(k8s.ReasonRebootExpired))
		Expect(e.hasEvent(k8s.ReasonRebootExpired)).To(BeTrue())

		// Refused (nothing done) until it is too old.
		offset = 0
		e.rp.set(func(p *rebootTestProvider) {
			p.describe.PowerState = string(contracts.PowerStateOn)
			p.powerErr = fmt.Errorf("power: %w", contracts.ErrRequestNotSent)
		})
		second := e.request(2)
		e.reconcile(r)
		Expect(e.rp.count(contracts.PowerOpReboot)).To(Equal(1))
		e.rp.set(func(p *rebootTestProvider) { p.powerErr = nil })
		offset = DefaultRebootRequestMaxAge + time.Minute
		e.reconcile(r)
		got = e.get()
		Expect(recordedAt(got, second)).To(BeTrue())
		Expect(rebootReason(got)).To(Equal(k8s.ReasonRebootExpired))
		Expect(e.rp.count(contracts.PowerOpReboot)).To(Equal(1), "an expired request is never sent")
	})

	It("records a request that predates the VM, and records one far in the future so that it never fires", func() {
		e := newRebootEnv(infravirtrigaudiov1beta1.PowerStateOn, contracts.PowerStateOn)
		old := e.request(-60)
		r := e.reconciler()
		e.reconcile(r)
		got := e.get()
		Expect(recordedAt(got, old)).To(BeTrue())
		Expect(rebootReason(got)).To(Equal(k8s.ReasonRebootNotAppliedPredatesVM))

		// The creation second itself is not later than the creation.
		same := e.request(0)
		e.reconcile(r)
		Expect(recordedAt(e.get(), same)).To(BeTrue())
		Expect(rebootReason(e.get())).To(Equal(k8s.ReasonRebootNotAppliedPredatesVM))

		future := metav1.NewTime(time.Now().Add(time.Hour).Truncate(time.Second))
		e.update(func(vm *infravirtrigaudiov1beta1.VirtualMachine) { vm.Spec.RebootRequestedAt = &future })
		e.reconcile(r)
		got = e.get()
		Expect(recordedAt(got, future)).To(BeTrue(), "recorded, so it can never fire later")
		Expect(rebootReason(got)).To(Equal(k8s.ReasonRebootNotAppliedFuture))
		Expect(e.hasEvent(k8s.ReasonRebootNotAppliedFuture)).To(BeTrue())

		// A request earlier than the recorded future value asks for nothing.
		e.request(1)
		for range 2 {
			e.reconcile(r)
		}
		Expect(e.rp.count(contracts.PowerOpReboot)).To(BeZero())
		Expect(recordedAt(e.get(), future)).To(BeTrue())
	})

	It("waits while the VM is the source of a migration in progress, and still expires", func() {
		e := newRebootEnv(infravirtrigaudiov1beta1.PowerStateOn, contracts.PowerStateOn)
		m := &infravirtrigaudiov1beta1.VMMigration{
			ObjectMeta: metav1.ObjectMeta{Name: "move-web", Namespace: e.key.Namespace},
			Spec: infravirtrigaudiov1beta1.VMMigrationSpec{
				Source: infravirtrigaudiov1beta1.MigrationSource{VMRef: infravirtrigaudiov1beta1.LocalObjectReference{Name: e.key.Name}},
				Target: infravirtrigaudiov1beta1.MigrationTarget{Name: "web-moved", ProviderRef: infravirtrigaudiov1beta1.ObjectRef{Name: "prov-1"}},
			},
		}
		Expect(k8sClient.Create(ctx, m)).To(Succeed())
		m.Status.Phase = infravirtrigaudiov1beta1.MigrationPhaseExporting
		Expect(k8sClient.Status().Update(ctx, m)).To(Succeed())

		r := e.reconciler()
		r.RebootRequestMaxAge = DefaultRebootRequestMaxAge
		var offset time.Duration
		r.clock = func() time.Time { return time.Now().Add(offset) }
		first := e.request(1)
		e.reconcile(r)
		got := e.get()
		Expect(e.rp.count(contracts.PowerOpReboot)).To(BeZero(), "no reboot of a migration's source")
		Expect(got.Status.LastRebootRequestedAt).To(BeNil())
		c := meta.FindStatusCondition(got.Status.Conditions, k8s.ConditionRebootRequested)
		Expect(c).NotTo(BeNil())
		Expect(c.Reason).To(Equal(k8s.ReasonRebootWaiting))
		Expect(c.Message).To(ContainSubstring("VMMigration move-web"))

		// Expiry still applies while it waits.
		offset = DefaultRebootRequestMaxAge + time.Minute
		e.reconcile(r)
		got = e.get()
		Expect(recordedAt(got, first)).To(BeTrue())
		Expect(rebootReason(got)).To(Equal(k8s.ReasonRebootExpired))

		// Once the migration is over, a new request reboots the VM.
		offset = 0
		Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(m), m)).To(Succeed())
			m.Status.Phase = infravirtrigaudiov1beta1.MigrationPhaseReady
			return k8sClient.Status().Update(ctx, m)
		})).To(Succeed())
		second := e.request(2)
		e.reconcile(r)
		Expect(e.rp.count(contracts.PowerOpReboot)).To(Equal(1))
		Expect(recordedAt(e.get(), second)).To(BeTrue())
	})

	DescribeTable("records a reboot the Provider refused as RebootRefused, sets the VM's hold, and never sends it again",
		func(refusal error, readyReason string) {
			e := newRebootEnv(infravirtrigaudiov1beta1.PowerStateOn, contracts.PowerStateOn)
			r := e.reconciler()
			e.reconcile(r)
			e.rp.set(func(p *rebootTestProvider) { p.powerErr = refusal })
			at := e.request(1)
			e.reconcile(r)
			got := e.get()
			Expect(recordedAt(got, at)).To(BeTrue())
			Expect(got.Status.RebootInProgress).To(BeNil())
			Expect(rebootReason(got)).To(Equal(k8s.ReasonRebootRefused))
			ready := meta.FindStatusCondition(got.Status.Conditions, k8s.ConditionReady)
			Expect(ready).NotTo(BeNil())
			Expect(ready.Reason).To(Equal(readyReason), "the hold of a refused power operation")

			e.reconcile(r)
			Expect(e.rp.count(contracts.PowerOpReboot)).To(Equal(1))
			Expect(rebootReason(e.get())).To(Equal(k8s.ReasonRebootRefused))
		},
		Entry("the VM is not this VirtualMachine's",
			contracts.NewNotFoundError("reboot: not owned", contracts.ErrVMNotOwned), k8s.ReasonVMNotOwned),
		Entry("an image artifact",
			contracts.NewConflictError("reboot: a template", contracts.ErrVMIsImageArtifact), k8s.ReasonVMIsImageArtifact),
	)

	// The specs below feed the reconciler a stale copy of the VM, as an
	// informer cache that lags the API server, or a second manager, would.

	It("never relabels an asynchronous reboot from a stale copy, and keeps polling its task", func() {
		e := newRebootEnv(infravirtrigaudiov1beta1.PowerStateOn, contracts.PowerStateOn)
		var stale *infravirtrigaudiov1beta1.VirtualMachine
		e.rp.set(func(p *rebootTestProvider) {
			p.powerTask = "task-reboot-1"
			// The record is stored, the task not yet: a cache could still
			// hold this copy after the task is recorded.
			p.onPower = func() { stale = e.get() }
		})
		at := e.request(1)
		r := e.reconciler()
		e.reconcile(r)
		Expect(stale).NotTo(BeNil())
		Expect(stale.Status.RebootInProgress).NotTo(BeNil())
		Expect(stale.Status.RebootInProgress.TaskRef).To(BeEmpty())

		_, err := e.reconciler().reconcileVM(ctx, stale.DeepCopy())
		Expect(err).NotTo(HaveOccurred())
		got := e.get()
		Expect(got.Status.LastRebootRequestedAt).To(BeNil(), "not recorded from the stale copy")
		Expect(got.Status.RebootInProgress).NotTo(BeNil())
		Expect(got.Status.RebootInProgress.TaskRef).To(Equal("task-reboot-1"))
		Expect(got.Status.LastTaskRef).To(Equal("task-reboot-1"), "the task is still polled")
		Expect(rebootReason(got)).To(Equal(k8s.ReasonRebootInProgress))

		e.rp.set(func(p *rebootTestProvider) { p.taskDone = true })
		e.reconcile(r)
		got = e.get()
		Expect(recordedAt(got, at)).To(BeTrue())
		Expect(rebootReason(got)).To(Equal(k8s.ReasonRebootCompleted))
		Expect(e.rp.count(contracts.PowerOpReboot)).To(Equal(1))
	})

	It("never relabels a completed reboot as RebootOutcomeUnknown from a stale copy", func() {
		e := newRebootEnv(infravirtrigaudiov1beta1.PowerStateOn, contracts.PowerStateOn)
		var stale *infravirtrigaudiov1beta1.VirtualMachine
		e.rp.set(func(p *rebootTestProvider) { p.onPower = func() { stale = e.get() } })
		at := e.request(1)
		e.reconcile(e.reconciler())
		Expect(rebootReason(e.get())).To(Equal(k8s.ReasonRebootCompleted))

		for range 2 {
			_, err := e.reconciler().reconcileVM(ctx, stale.DeepCopy())
			Expect(err).NotTo(HaveOccurred())
		}
		got := e.get()
		Expect(recordedAt(got, at)).To(BeTrue())
		Expect(rebootReason(got)).To(Equal(k8s.ReasonRebootCompleted))
		Expect(e.rp.count(contracts.PowerOpReboot)).To(Equal(1))
	})

	It("never moves the recorded request backwards from a stale copy, so a value is never rebooted twice", func() {
		e := newRebootEnv(infravirtrigaudiov1beta1.PowerStateOn, contracts.PowerStateOn)
		e.rp.set(func(p *rebootTestProvider) { p.powerTask = "task-reboot-1" })
		first := e.request(1)
		r := e.reconciler()
		e.reconcile(r)
		staleFirst := e.get() // the first reboot, its task running
		Expect(staleFirst.Status.RebootInProgress.TaskRef).To(Equal("task-reboot-1"))
		e.rp.set(func(p *rebootTestProvider) { p.taskDone = true })
		e.reconcile(r)
		Expect(recordedAt(e.get(), first)).To(BeTrue())

		// A second request, rebooted synchronously.
		e.rp.set(func(p *rebootTestProvider) { p.powerTask = "" })
		second := e.request(2)
		e.reconcile(r)
		Expect(recordedAt(e.get(), second)).To(BeTrue())
		Expect(e.rp.count(contracts.PowerOpReboot)).To(Equal(2))

		// A manager with the first reboot's view finds its task done. Its
		// write is refused, and it records no event.
		e.hasEvent(k8s.ReasonRebootCompleted) // drain
		_, err := e.reconciler().reconcileVM(ctx, staleFirst.DeepCopy())
		Expect(err).NotTo(HaveOccurred())
		Expect(e.hasEvent(k8s.ReasonRebootCompleted)).To(BeFalse(), "no event for a write that was refused")
		got := e.get()
		Expect(recordedAt(got, second)).To(BeTrue(), "status.lastRebootRequestedAt never moves backwards")
		for range 3 {
			e.reconcile(e.reconciler())
		}
		Expect(e.rp.count(contracts.PowerOpReboot)).To(Equal(2), "no value is rebooted twice")
		Expect(recordedAt(e.get(), second)).To(BeTrue())
	})
})
