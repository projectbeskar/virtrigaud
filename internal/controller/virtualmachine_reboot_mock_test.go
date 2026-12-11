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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/k8s"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
)

// TestReconcileVM_RebootThroughTheMockProvider runs a reboot request end to
// end through the manager's gRPC client against the built-in mock provider,
// whose reboot is an asynchronous task: the reboot is sent once, its task is
// polled, and the request is recorded when the task completes.
func TestReconcileVM_RebootThroughTheMockProvider(t *testing.T) {
	ctx := context.Background()
	_, cli := startMockImageProvider(t, 0)

	created, err := cli.Create(ctx, contracts.CreateRequest{Name: "reboot-mock",
		Owner: contracts.ObjectIdentity{Namespace: "default", Name: "test-vm", UID: "uid-reboot-mock"}})
	require.NoError(t, err)
	ref := contracts.VMRef{ID: created.ID}
	_, err = cli.Power(ctx, ref, contracts.PowerOpOn)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		d, err := cli.Describe(ctx, ref)
		return err == nil && d.PowerState == string(contracts.PowerStateOn)
	}, 10*time.Second, 100*time.Millisecond, "the mock VM is on")

	r, vm := boundSingleHostVM(t, &stubResolver{provider: cli})
	vm.Status.ID = created.ID
	cpu, mem := int32(4), int64(8192)
	vm.Status.CurrentResources = &infravirtrigaudiov1beta1.VirtualMachineResources{CPU: &cpu, MemoryMiB: &mem}
	require.NoError(t, r.Status().Update(ctx, vm))
	at := metav1.NewTime(time.Now().Add(2 * time.Second).Truncate(time.Second))
	vm.Spec.RebootRequestedAt = &at
	require.NoError(t, r.Update(ctx, vm))

	got := reconcileOnce(t, r, vm)
	require.NotNil(t, got.Status.RebootInProgress, "the reboot is recorded before it is sent")
	require.NotEmpty(t, got.Status.RebootInProgress.TaskRef, "the mock answers a task")
	assert.Equal(t, got.Status.RebootInProgress.TaskRef, got.Status.LastTaskRef)
	assert.Nil(t, got.Status.LastRebootRequestedAt)
	taskRef := got.Status.LastTaskRef

	require.Eventually(t, func() bool {
		got = reconcileOnce(t, r, got)
		return got.Status.LastRebootRequestedAt != nil
	}, 15*time.Second, 200*time.Millisecond, "the request is recorded once the reboot task completed")
	assert.True(t, got.Status.LastRebootRequestedAt.Equal(&at))
	assert.Nil(t, got.Status.RebootInProgress)
	assert.Empty(t, got.Status.LastTaskRef)
	assert.Equal(t, k8s.ReasonRebootCompleted, rebootReason(got))

	// No second reboot for the same value: the recorded task stays the last one.
	for range 3 {
		got = reconcileOnce(t, r, got)
	}
	assert.Empty(t, got.Status.LastTaskRef, "no new task was started")
	stored := &infravirtrigaudiov1beta1.VirtualMachine{}
	require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(vm), stored))
	assert.True(t, stored.Status.LastRebootRequestedAt.Equal(&at))
	assert.NotEmpty(t, taskRef)
}
