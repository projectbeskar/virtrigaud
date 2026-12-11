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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/k8s"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
)

// TestReconcileVM_RebootRecordedDespiteAConflict: the status write that
// records a reboot the Provider performed meets a conflict (the VM changed
// since it was read). The reboot record is written onto the VM as stored, so
// the request is recorded as completed, not later as RebootOutcomeUnknown,
// and no second reboot is sent.
func TestReconcileVM_RebootRecordedDespiteAConflict(t *testing.T) {
	ctx := context.Background()
	s := coverageTestScheme(t)
	prov, class := providerAndClass("default")
	vm := baseVM("default")
	vm.Finalizers = []string{infravirtrigaudiov1beta1.VirtualMachineFinalizer}
	vm.Status.ID = "vm-100"
	vm.Status.BoundProvider = &infravirtrigaudiov1beta1.BoundProviderRef{Namespace: "default", Name: prov.Name}
	cpu, mem := int32(4), int64(8192)
	vm.Status.CurrentResources = &infravirtrigaudiov1beta1.VirtualMachineResources{CPU: &cpu, MemoryMiB: &mem}
	at := metav1.NewTime(time.Now().Add(2 * time.Second).Truncate(time.Second))
	vm.Spec.RebootRequestedAt = &at

	conflicts := 0
	fc := fake.NewClientBuilder().WithScheme(s).WithObjects(prov, class, vm).
		WithIndex(&infravirtrigaudiov1beta1.VirtualMachine{}, placementProviderIndex, placementProviderIndexValue).
		WithIndex(&infravirtrigaudiov1beta1.VirtualMachine{}, placementHostIndex, placementHostIndexValue).
		WithStatusSubresource(&infravirtrigaudiov1beta1.VirtualMachine{}).
		WithInterceptorFuncs(interceptor.Funcs{SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object,
			opts ...client.SubResourceUpdateOption) error {
			// The first write that records the request conflicts.
			if v, ok := obj.(*infravirtrigaudiov1beta1.VirtualMachine); ok && v.Status.LastRebootRequestedAt != nil && conflicts == 0 {
				conflicts++
				return apierrors.NewConflict(schema.GroupResource{Group: "infra.virtrigaud.io", Resource: "virtualmachines"}, v.Name,
					errConflictForTest)
			}
			return c.SubResource(sub).Update(ctx, obj, opts...)
		}}).Build()
	rp := &rebootTestProvider{describe: contracts.DescribeResponse{Exists: true, PowerState: string(contracts.PowerStateOn)}}
	r := &VirtualMachineReconciler{Client: fc, Scheme: s, RemoteResolver: &stubResolver{provider: rp}}

	stored := &infravirtrigaudiov1beta1.VirtualMachine{}
	require.NoError(t, fc.Get(ctx, client.ObjectKeyFromObject(vm), stored))
	got := reconcileOnce(t, r, stored)
	require.Equal(t, 1, conflicts, "the recording write met a conflict")
	assert.Equal(t, 1, rp.count(contracts.PowerOpReboot))
	require.NotNil(t, got.Status.LastRebootRequestedAt)
	assert.True(t, got.Status.LastRebootRequestedAt.Equal(&at))
	assert.Nil(t, got.Status.RebootInProgress)
	assert.Equal(t, k8s.ReasonRebootCompleted, rebootReason(got))

	got = reconcileOnce(t, r, got)
	assert.Equal(t, 1, rp.count(contracts.PowerOpReboot), "no second reboot")
	assert.Equal(t, k8s.ReasonRebootCompleted, rebootReason(got))
}

// errConflictForTest is the cause of the injected conflict.
var errConflictForTest = errors.New("the object has been modified")
