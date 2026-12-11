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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/types"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/k8s"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
)

// TestAgentIdentity_PreScheduleCheckOnRealAgents: a new clustered VM on the
// cloudhypervisor Provider passes the pre-schedule uniqueness check through
// the real client, Provider and agent — it is never held
// ProviderLacksListOwnerFilter or UniquenessCheckFailed — and is created
// once. The agent recorded the VM's namespace and name, so a VirtualMachine
// that comes back with the same namespace and name under another UID (its
// object was lost and recreated) is held RestorePending, with nothing
// created for it.
func TestAgentIdentity_PreScheduleCheckOnRealAgents(t *testing.T) {
	e := newAgentEnv(t)
	caps, err := e.cli.GetCapabilities(context.Background())
	require.NoError(t, err)
	require.True(t, caps.SupportsListOwnerFilter, "the Provider reports the owner filter")

	e.step(t, 1)
	first := e.vm(t)
	require.NotNil(t, first)
	if placed := placedCondition(first); placed != nil {
		assert.NotEqual(t, k8s.ReasonProviderLacksListOwnerFilter, placed.Reason)
		assert.NotEqual(t, k8s.ReasonUniquenessCheckFailed, placed.Reason)
	}
	vm := e.waitCreated(t)
	assert.Equal(t, 1, e.createOps(t), "exactly one Create executed")

	list, err := e.cli.ListVMsForOwner(context.Background(), contracts.OwnerFilter{Namespace: vm.Namespace, Name: vm.Name})
	require.NoError(t, err)
	require.True(t, list.OwnerFilterApplied)
	require.Len(t, list.VMs, 1)
	assert.Equal(t, agentHost, list.VMs[0].HostID)
	assert.Equal(t, []string{string(vm.UID)}, contracts.OwnerUIDs(list.VMs[0]))
	assert.Equal(t, vm.Namespace, list.VMs[0].OwnerNamespace, "the agent recorded the owner's namespace")
	assert.Equal(t, vm.Name, list.VMs[0].OwnerName, "the agent recorded the owner's name")
	assert.NotContains(t, list.VMs[0].ProviderRaw, contracts.VMInfoOwnerStampStateKey)

	// The VirtualMachine object is lost (its finalizer dropped) and created
	// again under a new UID, with no status.
	ctx := context.Background()
	vm.Finalizers = nil
	require.NoError(t, e.r.Update(ctx, vm))
	require.NoError(t, e.r.Delete(ctx, vm))
	again := clusterVM(vm.Name, vm.Namespace, vm.Spec.ProviderRef.Name)
	again.UID = types.UID("a1b2c3d4-0000-4000-8000-00000000000b")
	again.Finalizers = []string{infravirtrigaudiov1beta1.VirtualMachineFinalizer}
	again.Spec.PowerState = infravirtrigaudiov1beta1.PowerStateOff
	require.NoError(t, e.r.Create(ctx, again))

	e.step(t, 3)
	got := e.vm(t)
	require.NotNil(t, got)
	placed := placedCondition(got)
	require.NotNil(t, placed)
	assert.Equal(t, k8s.ReasonRestorePending, placed.Reason, "the previous incarnation on the agent holds the VM")
	assert.Empty(t, got.Status.ID)
	assert.Empty(t, pendingHost(got))
	assert.Equal(t, 1, e.createOps(t), "nothing is created for the recreated VM")
}
