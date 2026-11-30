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
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime/pkg/reconcile"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/fencing"
	"github.com/projectbeskar/virtrigaud/internal/k8s"
	"github.com/projectbeskar/virtrigaud/internal/operation"
)

// fakeFencing returns a fixed State and records the Providers evaluated.
type fakeFencing struct {
	mu    sync.Mutex
	state fencing.State
	uids  []string
}

func (f *fakeFencing) Evaluate(_ context.Context, uid string) fencing.State {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.uids = append(f.uids, uid)
	return f.state
}

func TestFencingConditionReason(t *testing.T) {
	for in, want := range map[fencing.HeldReason]string{
		fencing.HeldLogAheadUninitialised: "EALAheadUninitialised",
		fencing.HeldNotLeader:             "NotLeader",
		fencing.HeldPolicyMissing:         "AuthorityPolicyMissing",
		fencing.HeldRegionExhausted:       "RegionExhausted",
		"":                                "Unknown",
	} {
		assert.Equal(t, want, fencingConditionReason(in), in)
	}
}

// A fencing Provider's reconcile records its authority in status.fencing and
// the FencingAuthorityHeld condition, held or not, and is re-evaluated
// sooner while held; a Provider of another type, or a manager without
// fencing, never gets status.fencing.
func TestProviderReconcile_FencingStatus(t *testing.T) {
	ctx := context.Background()
	p := devGateProvider(infravirtrigaudiov1beta1.ProviderTypeCloudHypervisor)
	p.UID = types.UID("uid-ch")
	p.Status = infravirtrigaudiov1beta1.ProviderStatus{}
	other := devGateProvider(infravirtrigaudiov1beta1.ProviderTypeLibvirt)
	other.Name, other.UID = "other", types.UID("uid-lv")
	r, _ := newInUseReconciler(t, p, other)
	f := &fakeFencing{state: fencing.State{Held: true, Reason: fencing.HeldLogUnconfigured, Message: "no log", Generation: 1}}
	r.Fencing = f

	res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "ns", Name: "p"}})
	require.NoError(t, err)
	assert.LessOrEqual(t, res.RequeueAfter, fencingHeldRecheck)
	assert.Equal(t, []string{"uid-ch"}, f.uids)
	got := &infravirtrigaudiov1beta1.Provider{}
	require.NoError(t, r.Get(ctx, types.NamespacedName{Namespace: "ns", Name: "p"}, got))
	require.NotNil(t, got.Status.Fencing)
	assert.Equal(t, "eal_unconfigured", got.Status.Fencing.HeldReason)
	require.NotNil(t, got.Status.Fencing.EALConfigured)
	assert.False(t, *got.Status.Fencing.EALConfigured)
	assert.Equal(t, int64(1), got.Status.Fencing.AuthorityGeneration)
	assert.Zero(t, got.Status.Fencing.Epoch)
	cond := k8s.GetCondition(got.Status.Conditions, ProviderConditionFencingAuthorityHeld)
	require.NotNil(t, cond)
	assert.Equal(t, metav1.ConditionTrue, cond.Status)
	assert.Equal(t, "EALUnconfigured", cond.Reason)
	assert.Equal(t, got.Generation, cond.ObservedGeneration)

	f.state = fencing.State{Epoch: operation.Epoch{Counter: 7, Holder: make([]byte, 16)}, Generation: 1, LogConfigured: true,
		LogObjectLock: fencing.LogRetentionCompliance}
	_, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "ns", Name: "p"}})
	require.NoError(t, err)
	require.NoError(t, r.Get(ctx, types.NamespacedName{Namespace: "ns", Name: "p"}, got))
	assert.Empty(t, got.Status.Fencing.HeldReason)
	assert.Equal(t, int64(7), got.Status.Fencing.Epoch)
	assert.True(t, *got.Status.Fencing.EALConfigured)
	assert.Equal(t, "COMPLIANCE", got.Status.Fencing.EALObjectLock)
	cond = k8s.GetCondition(got.Status.Conditions, ProviderConditionFencingAuthorityHeld)
	require.NotNil(t, cond)
	assert.Equal(t, metav1.ConditionFalse, cond.Status)
	rev := k8s.GetCondition(got.Status.Conditions, ProviderConditionRevocationNotLogged)
	require.NotNil(t, rev)
	assert.Equal(t, metav1.ConditionFalse, rev.Status)

	// Revocations queued during a log outage: an alarm, not a hold.
	f.state.RevocationsUnlogged = 2
	_, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "ns", Name: "p"}})
	require.NoError(t, err)
	require.NoError(t, r.Get(ctx, types.NamespacedName{Namespace: "ns", Name: "p"}, got))
	assert.Equal(t, int32(2), got.Status.Fencing.RevocationsUnlogged)
	rev = k8s.GetCondition(got.Status.Conditions, ProviderConditionRevocationNotLogged)
	require.NotNil(t, rev)
	assert.Equal(t, metav1.ConditionTrue, rev.Status)
	assert.Equal(t, "RevocationsQueued", rev.Reason)
	assert.Empty(t, got.Status.Fencing.HeldReason)
	f.state.RevocationsUnlogged = 0

	// Static credentials are shown, not only logged at startup.
	f.state.LogStaticCredentials = true
	_, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "ns", Name: "p"}})
	require.NoError(t, err)
	require.NoError(t, r.Get(ctx, types.NamespacedName{Namespace: "ns", Name: "p"}, got))
	sc := k8s.GetCondition(got.Status.Conditions, ProviderConditionAuthorityLogStaticCredentials)
	require.NotNil(t, sc)
	assert.Equal(t, metav1.ConditionTrue, sc.Status)
	f.state.LogStaticCredentials = false

	// (It has no runtime, so its reconcile fails after the status write.)
	_, _ = r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "ns", Name: "other"}})
	assert.Equal(t, []string{"uid-ch", "uid-ch", "uid-ch", "uid-ch"}, f.uids)
	require.NoError(t, r.Get(ctx, types.NamespacedName{Namespace: "ns", Name: "other"}, got))
	assert.Nil(t, got.Status.Fencing, "not a fencing Provider type")
	assert.Nil(t, k8s.GetCondition(got.Status.Conditions, ProviderConditionFencingAuthorityHeld))

	r.Fencing = nil
	p2 := devGateProvider(infravirtrigaudiov1beta1.ProviderTypeCloudHypervisor)
	p2.Name, p2.Status = "p2", infravirtrigaudiov1beta1.ProviderStatus{}
	r2, _ := newInUseReconciler(t, p2)
	_, err = r2.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "ns", Name: "p2"}})
	require.NoError(t, err)
	require.NoError(t, r2.Get(ctx, types.NamespacedName{Namespace: "ns", Name: "p2"}, got))
	assert.Nil(t, got.Status.Fencing, "a manager without fencing")
}
