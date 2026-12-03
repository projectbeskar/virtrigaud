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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
	"github.com/projectbeskar/virtrigaud/internal/operation"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

const (
	poolStateReady    = providerv1.StoragePoolReadiness_STORAGE_POOL_READINESS_READY
	poolStateNotReady = providerv1.StoragePoolReadiness_STORAGE_POOL_READINESS_NOT_READY
)

// storageOf is a storage state of two pools, the default pool first, each
// ready or not ready for its reason ("" is ready).
func storageOf(defaultReason, spareReason string) *providerv1.HostStorage {
	pool := func(name, reason string) *providerv1.StoragePoolState {
		p := &providerv1.StoragePoolState{Name: name, State: poolStateReady, FsType: "xfs", Reflink: true, CapacityBytes: 100 << 30,
			FreeBytes: 60 << 30, CacheBytes: 2 << 30, Bindings: 3, HeldBindings: 1}
		if reason != "" {
			p.State, p.Reason, p.CapacityBytes, p.FreeBytes = poolStateNotReady, reason, 0, 0
		}
		return p
	}
	return &providerv1.HostStorage{Pools: []*providerv1.StoragePoolState{pool("default", defaultReason), pool("spare", spareReason)}}
}

// currentStorageAgent makes f's host answer as an agent of the storage
// report's API version, which also reports its store capacity.
func currentStorageAgent(f *invFixture) {
	f.signed.apiVersion = hostidentity.StorageAgentAPIVersion
	f.signed.storeCapacity = func() *providerv1.StoreCapacity { return capacityOf(10) }
}

// storageEvents returns the recorded events of the StorageReady condition.
func storageEvents(r *record.FakeRecorder) []string {
	var out []string
	for _, e := range drainEvents(r) {
		if strings.Contains(e, " "+infravirtrigaudiov1beta1.HostReasonStoragePoolsReady+" ") ||
			strings.Contains(e, "storage pool") {
			out = append(out, e)
		}
	}
	return out
}

// The heartbeat asks for the storage state, and each verified answer sets the
// mirror and StorageReady: True while the default pool is ready, False with
// the pool's reason while it is not; an event marks each change of status
// (Warning to False, Normal to True) and none is emitted while it holds.
func TestHostStorage_Transitions(t *testing.T) {
	f := newInvFixture(t, testPolicy(t))
	currentStorageAgent(f)
	defaultReason, spareReason := "", ""
	f.signed.storage = func() *providerv1.HostStorage { return storageOf(defaultReason, spareReason) }

	h := f.reconcile(t)
	assert.EqualValues(t, hostidentity.StorageVersion, f.lastQuery(t).StorageVersion)
	requireCond(t, h, infravirtrigaudiov1beta1.HostConditionStorageReady, metav1.ConditionTrue, infravirtrigaudiov1beta1.HostReasonStoragePoolsReady)
	ev := storageEvents(f.events)
	require.Len(t, ev, 1, "absent to True is a transition")
	assert.True(t, strings.HasPrefix(ev[0], corev1.EventTypeNormal+" "), ev[0])
	m := h.Status.AgentStorage
	require.NotNil(t, m)
	require.NotNil(t, m.ObservedAt)
	assert.Equal(t, []infravirtrigaudiov1beta1.HostAgentStoragePool{
		{Name: "default", Ready: true, FSType: "xfs", Reflink: true, CapacityBytes: 100 << 30, FreeBytes: 60 << 30, CacheBytes: 2 << 30,
			Bindings: 3, HeldBindings: 1},
		{Name: "spare", Ready: true, FSType: "xfs", Reflink: true, CapacityBytes: 100 << 30, FreeBytes: 60 << 30, CacheBytes: 2 << 30,
			Bindings: 3, HeldBindings: 1},
	}, m.Pools)

	steps := []struct {
		def, spare string
		status     metav1.ConditionStatus
		reason     string
		event      string
	}{
		{"", "", metav1.ConditionTrue, infravirtrigaudiov1beta1.HostReasonStoragePoolsReady, ""},
		{"", hostidentity.StoragePoolNotMounted, metav1.ConditionTrue, infravirtrigaudiov1beta1.HostReasonStoragePoolsReady, ""},
		{hostidentity.StoragePoolFsyncFault, "", metav1.ConditionFalse, hostidentity.StoragePoolFsyncFault, corev1.EventTypeWarning},
		{hostidentity.StoragePoolFsyncFault, "", metav1.ConditionFalse, hostidentity.StoragePoolFsyncFault, ""},
		{hostidentity.StoragePoolLowSpace, hostidentity.StoragePoolNotMounted, metav1.ConditionFalse, hostidentity.StoragePoolLowSpace, ""},
		{"", "", metav1.ConditionTrue, infravirtrigaudiov1beta1.HostReasonStoragePoolsReady, corev1.EventTypeNormal},
	}
	for i, s := range steps {
		defaultReason, spareReason = s.def, s.spare
		f.clock.advance(time.Second)
		h = f.reconcile(t)
		c := requireCond(t, h, infravirtrigaudiov1beta1.HostConditionStorageReady, s.status, s.reason)
		assert.Equal(t, h.Generation, c.ObservedGeneration)
		if s.spare != "" {
			assert.Contains(t, c.Message, "spare ("+s.spare+")", "step %d: the message names the pools not ready", i)
		}
		ev := storageEvents(f.events)
		if s.event == "" {
			assert.Empty(t, ev, "step %d: no event without a change of status", i)
			continue
		}
		require.Len(t, ev, 1, "step %d: one event on the transition", i)
		assert.True(t, strings.HasPrefix(ev[0], s.event+" "+s.reason+" "), ev[0])
	}
	assert.Equal(t, hostidentity.StoragePoolNotMounted, func() string {
		spareReason = hostidentity.StoragePoolNotMounted
		f.clock.advance(time.Second)
		return f.reconcile(t).Status.AgentStorage.Pools[1].Reason
	}(), "the mirror carries the pool reason")
}

// TestHostStorage_DefaultPoolDecides: a ready pool other than the default
// does not make the host ready for storage; the reason is the default pool's
// (the first pool that is not ready).
func TestHostStorage_DefaultPoolDecides(t *testing.T) {
	f := newInvFixture(t, testPolicy(t))
	currentStorageAgent(f)
	f.signed.storage = func() *providerv1.HostStorage { return storageOf(hostidentity.StoragePoolNotMounted, "") }
	h := f.reconcile(t)
	c := requireCond(t, h, infravirtrigaudiov1beta1.HostConditionStorageReady, metav1.ConditionFalse, hostidentity.StoragePoolNotMounted)
	assert.Contains(t, c.Message, "default")
	assert.NotContains(t, c.Message, "/", "no path in the message")
}

// TestStorageReadyCondition pins the rule on its own: True needs a ready
// default pool; False carries the first not-ready pool's reason.
func TestStorageReadyCondition(t *testing.T) {
	for name, tc := range map[string]struct {
		s      *providerv1.HostStorage
		status metav1.ConditionStatus
		reason string
	}{
		"all ready":         {storageOf("", ""), metav1.ConditionTrue, infravirtrigaudiov1beta1.HostReasonStoragePoolsReady},
		"spare not ready":   {storageOf("", hostidentity.StoragePoolJournalLost), metav1.ConditionTrue, infravirtrigaudiov1beta1.HostReasonStoragePoolsReady},
		"default not ready": {storageOf(hostidentity.StoragePoolRecovering, ""), metav1.ConditionFalse, hostidentity.StoragePoolRecovering},
		"none ready": {storageOf(hostidentity.StoragePoolForeignHost, hostidentity.StoragePoolLowSpace), metav1.ConditionFalse,
			hostidentity.StoragePoolForeignHost},
		"one pool, not ready": {&providerv1.HostStorage{Pools: storageOf(hostidentity.StoragePoolMarkerChanged, "").GetPools()[:1]},
			metav1.ConditionFalse, hostidentity.StoragePoolMarkerChanged},
	} {
		status, reason, msg := storageReadyCondition(tc.s)
		assert.Equal(t, tc.status, status, name)
		assert.Equal(t, tc.reason, reason, name)
		assert.NotEmpty(t, msg, name)
	}
}

// TestHostStorage_AbsentIsUnknown: an agent older than the report (no
// storage state) leaves no condition and no mirror, and removes earlier ones;
// an agent that runs no local storage (no pools) has a mirror without pools
// and no condition. Neither is ever False.
func TestHostStorage_AbsentIsUnknown(t *testing.T) {
	f := newInvFixture(t, testPolicy(t))
	h := f.reconcile(t)
	requireCond(t, h, HostConditionAgentAnswer, metav1.ConditionTrue, reasonHostAnswerVerified)
	assert.Nil(t, meta.FindStatusCondition(h.Status.Conditions, infravirtrigaudiov1beta1.HostConditionStorageReady))
	assert.Nil(t, h.Status.AgentStorage)

	currentStorageAgent(f)
	f.signed.storage = func() *providerv1.HostStorage { return storageOf(hostidentity.StoragePoolFsyncFault, "") }
	f.clock.advance(time.Second)
	h = f.reconcile(t)
	requireCond(t, h, infravirtrigaudiov1beta1.HostConditionStorageReady, metav1.ConditionFalse, hostidentity.StoragePoolFsyncFault)

	f.signed.storage = func() *providerv1.HostStorage { return &providerv1.HostStorage{} }
	f.clock.advance(time.Second)
	h = f.reconcile(t)
	assert.Nil(t, meta.FindStatusCondition(h.Status.Conditions, infravirtrigaudiov1beta1.HostConditionStorageReady))
	require.NotNil(t, h.Status.AgentStorage)
	assert.Empty(t, h.Status.AgentStorage.Pools)

	// Rolled back to an agent without the report: warned once, the mirror
	// dropped, the (absent) condition left absent.
	drainEvents(f.events)
	f.signed.storage, f.signed.apiVersion, f.signed.storeCapacity = nil, 0, nil
	f.clock.advance(time.Second)
	h = f.reconcile(t)
	requireCond(t, h, HostConditionAgentAnswer, metav1.ConditionTrue, reasonHostAnswerVerified)
	assert.Nil(t, meta.FindStatusCondition(h.Status.Conditions, infravirtrigaudiov1beta1.HostConditionStorageReady))
	assert.Nil(t, h.Status.AgentStorage)
	assert.Len(t, withdrawnEvents(f.events), 1)
}

// withdrawnEvents returns the recorded StorageReportWithdrawn events.
func withdrawnEvents(r *record.FakeRecorder) []string {
	var out []string
	for _, e := range drainEvents(r) {
		if strings.Contains(e, " "+eventReasonStorageReportWithdrawn+" ") {
			out = append(out, e)
		}
	}
	return out
}

// TestHostStorage_DowngradeKeepsFalse: a host whose agent is downgraded below
// the storage report's API version after it reported a False StorageReady
// keeps the False (the host stays out of placement), with one Warning event,
// not one per heartbeat; a True becomes Unknown.
func TestHostStorage_DowngradeKeepsFalse(t *testing.T) {
	for _, tc := range []struct {
		defaultReason string
		status        metav1.ConditionStatus
		reason        string
	}{
		{hostidentity.StoragePoolFsyncFault, metav1.ConditionFalse, hostidentity.StoragePoolFsyncFault},
		{"", metav1.ConditionUnknown, infravirtrigaudiov1beta1.HostReasonStorageStale},
	} {
		f := newInvFixture(t, testPolicy(t))
		currentStorageAgent(f)
		f.signed.storage = func() *providerv1.HostStorage { return storageOf(tc.defaultReason, "") }
		f.reconcile(t)
		drainEvents(f.events)

		f.signed.storage, f.signed.apiVersion = nil, hostidentity.StorageAgentAPIVersion-1
		for i := 0; i < 3; i++ {
			f.clock.advance(time.Second)
			h := f.reconcile(t)
			requireCond(t, h, HostConditionAgentAnswer, metav1.ConditionTrue, reasonHostAnswerVerified)
			requireCond(t, h, infravirtrigaudiov1beta1.HostConditionStorageReady, tc.status, tc.reason)
			assert.Nil(t, h.Status.AgentStorage)
			ev := withdrawnEvents(f.events)
			if i == 0 {
				require.Len(t, ev, 1, "one Warning on the downgrade")
				assert.True(t, strings.HasPrefix(ev[0], corev1.EventTypeWarning+" "), ev[0])
			} else {
				assert.Empty(t, ev, "heartbeat %d: no repeated warning", i)
			}
		}
	}
}

// TestHostStorage_StaleKeepsFalse: a heartbeat that gets no verified answer
// keeps a False StorageReady (the host stays out of placement) and turns a
// True one Unknown (an old "ready" is never shown as current), without an
// event; the mirror is kept with its observation time.
func TestHostStorage_StaleKeepsFalse(t *testing.T) {
	f := newInvFixture(t, testPolicy(t))
	currentStorageAgent(f)
	defaultReason := hostidentity.StoragePoolFsyncFault
	f.signed.storage = func() *providerv1.HostStorage { return storageOf(defaultReason, "") }
	h := f.reconcile(t)
	requireCond(t, h, infravirtrigaudiov1beta1.HostConditionStorageReady, metav1.ConditionFalse, hostidentity.StoragePoolFsyncFault)
	drainEvents(f.events)

	for name, fail := range map[string]func(){
		"failed heartbeat": func() { f.signed.hostErr = contracts.NewRetryableError("getHostInfo: connection refused", nil) },
		"unsigned answer":  func() { f.signed.unsigned = true },
		// A relay strips storage_version: a current agent answers without a
		// storage state; the manager, which asked, refuses the answer.
		"request stripped, current agent": func() { f.signed.stripStorageRequest = true },
		// The Provider answers GetHostInfo Unimplemented: its own, untrusted
		// claim, which never lifts a False.
		"Unimplemented from the Provider": func() {
			f.signed.hostErr = contracts.NewNotSupportedError("getHostInfo: unimplemented")
		},
		// The manager holds no current enrolment for the host (a re-enrolment
		// in progress): stale, never cleared, while the Host is not revoked.
		"no current enrolment": func() { f.r.HostAnswers.Trust = noEnrolmentTrust{} },
	} {
		t.Run(name, func(t *testing.T) {
			trust := f.r.HostAnswers.Trust
			defer func() { f.r.HostAnswers.Trust = trust }()
			fail()
			f.clock.advance(time.Second)
			h := f.reconcile(t)
			requireCond(t, h, infravirtrigaudiov1beta1.HostConditionStorageReady, metav1.ConditionFalse, hostidentity.StoragePoolFsyncFault)
			require.NotNil(t, h.Status.AgentStorage)
			assert.Empty(t, storageEvents(f.events))
			f.signed.hostErr, f.signed.unsigned, f.signed.stripStorageRequest = nil, false, false
		})
	}

	defaultReason = ""
	f.clock.advance(time.Second)
	h = f.reconcile(t)
	requireCond(t, h, infravirtrigaudiov1beta1.HostConditionStorageReady, metav1.ConditionTrue, infravirtrigaudiov1beta1.HostReasonStoragePoolsReady)
	drainEvents(f.events)
	f.signed.hostErr = contracts.NewRetryableError("getHostInfo: connection refused", nil)
	f.clock.advance(time.Second)
	h = f.reconcile(t)
	requireCond(t, h, infravirtrigaudiov1beta1.HostConditionStorageReady, metav1.ConditionUnknown, infravirtrigaudiov1beta1.HostReasonStorageStale)
	assert.Empty(t, storageEvents(f.events))

	// Back to True after the blip: no event (the verdict did not change).
	f.signed.hostErr = nil
	f.clock.advance(time.Second)
	h = f.reconcile(t)
	requireCond(t, h, infravirtrigaudiov1beta1.HostConditionStorageReady, metav1.ConditionTrue, infravirtrigaudiov1beta1.HostReasonStoragePoolsReady)
	assert.Empty(t, storageEvents(f.events), "Unknown back to True is not a transition worth an event")
}

// noEnrolmentTrust is a trust source with no current enrolment for any
// host.
type noEnrolmentTrust struct{ HostTrustSource }

func (noEnrolmentTrust) HostTrust(context.Context, *infravirtrigaudiov1beta1.Provider, string) (HostTrust, error) {
	return HostTrust{}, fmt.Errorf("Host: %w", operation.ErrNoEnrolment)
}

// TestHostStorage_ClearedWhenProviderStopsRequiringIdentity: a Host no
// longer polled for signed answers has neither the condition nor the mirror.
func TestHostStorage_ClearedWhenProviderStopsRequiringIdentity(t *testing.T) {
	f := newInvFixture(t, testPolicy(t))
	currentStorageAgent(f)
	f.signed.storage = func() *providerv1.HostStorage { return storageOf(hostidentity.StoragePoolFsyncFault, "") }
	h := f.reconcile(t)
	requireCond(t, h, infravirtrigaudiov1beta1.HostConditionStorageReady, metav1.ConditionFalse, hostidentity.StoragePoolFsyncFault)

	p := &infravirtrigaudiov1beta1.Provider{}
	require.NoError(t, f.r.Get(context.Background(), client.ObjectKeyFromObject(f.provider), p))
	p.Spec.Type = infravirtrigaudiov1beta1.ProviderTypeLibvirt
	require.NoError(t, f.r.Update(context.Background(), p))
	f.clock.advance(time.Second)
	h = f.reconcile(t)
	assert.Nil(t, meta.FindStatusCondition(h.Status.Conditions, infravirtrigaudiov1beta1.HostConditionStorageReady))
	assert.Nil(t, h.Status.AgentStorage)
}

// TestHostStorage_RegressedKeepsFalse: a host held for a store regression
// keeps a False StorageReady (stale), and a True becomes Unknown.
func TestHostStorage_RegressedKeepsFalse(t *testing.T) {
	f := newInvFixture(t, testPolicy(t))
	currentStorageAgent(f)
	f.signed.storage = func() *providerv1.HostStorage { return storageOf(hostidentity.StoragePoolFsyncFault, "") }
	for range 4 {
		f.clock.advance(time.Second)
		f.reconcile(t)
	}
	f.signed.host.rollBack(3)
	h := f.reconcile(t)
	requireCond(t, h, HostConditionAgentStoreRegressed, metav1.ConditionTrue, reasonHostStoreRegressed)
	requireCond(t, h, infravirtrigaudiov1beta1.HostConditionStorageReady, metav1.ConditionFalse, hostidentity.StoragePoolFsyncFault)
}
