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
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// eventReasonStorageReportWithdrawn is the reason of the Warning event of a
// host whose agent stopped reporting its storage (an agent downgrade).
const eventReasonStorageReportWithdrawn = "StorageReportWithdrawn"

// storageReadyCondition is the StorageReady status, reason and message of a
// verified storage state s that names at least one pool: True when at least
// one pool is ready and the default pool (the first) is ready; False
// otherwise, with the reason of the first pool that is not ready (the
// default pool's, when it is not ready). The message names the pools that
// are not ready and their reasons, by configured name only.
func storageReadyCondition(s *providerv1.HostStorage) (metav1.ConditionStatus, string, string) {
	pools := s.GetPools()
	anyReady, firstNotReady := false, -1
	var notReady []string
	for i, p := range pools {
		if p.GetState() == providerv1.StoragePoolReadiness_STORAGE_POOL_READINESS_READY {
			anyReady = true
			continue
		}
		if firstNotReady < 0 {
			firstNotReady = i
		}
		notReady = append(notReady, fmt.Sprintf("%s (%s)", p.GetName(), p.GetReason()))
	}
	defaultReady := pools[0].GetState() == providerv1.StoragePoolReadiness_STORAGE_POOL_READINESS_READY ||
		mutationOff(guardStorageDefaultPoolReady)
	if anyReady && defaultReady {
		msg := fmt.Sprintf("the default storage pool %s is ready", pools[0].GetName())
		if len(notReady) > 0 {
			msg += "; not ready: " + strings.Join(notReady, ", ")
		}
		return metav1.ConditionTrue, infravirtrigaudiov1beta1.HostReasonStoragePoolsReady, msg
	}
	if firstNotReady < 0 {
		firstNotReady = 0
	}
	return metav1.ConditionFalse, pools[firstNotReady].GetReason(), fmt.Sprintf(
		"the host's default storage pool %s is not ready, so no new VM is placed on the host; not ready: %s",
		pools[0].GetName(), strings.Join(notReady, ", "))
}

// storageMirror is the Host status mirror of a verified storage state.
func storageMirror(s *providerv1.HostStorage, at metav1.Time) *infravirtrigaudiov1beta1.HostAgentStorageStatus {
	m := &infravirtrigaudiov1beta1.HostAgentStorageStatus{ObservedAt: &at}
	for _, p := range s.GetPools() {
		m.Pools = append(m.Pools, infravirtrigaudiov1beta1.HostAgentStoragePool{
			Name:          p.GetName(),
			Ready:         p.GetState() == providerv1.StoragePoolReadiness_STORAGE_POOL_READINESS_READY,
			Reason:        p.GetReason(),
			FSType:        p.GetFsType(),
			Reflink:       p.GetReflink(),
			CapacityBytes: clampInt64(p.GetCapacityBytes()),
			FreeBytes:     clampInt64(p.GetFreeBytes()),
			CacheBytes:    clampInt64(p.GetCacheBytes()),
			Bindings:      int64(p.GetBindings()),
			HeldBindings:  int64(p.GetHeldBindings()),
		})
	}
	return m
}

// applyStorage writes the storage state s of a verified host answer (nil when
// the answer carried none) into host: the status mirror and the StorageReady
// condition, with an event on each change of the condition's status (Normal
// to True, Warning to False; none for Unknown back to True). An answer
// without a storage state (an agent older than the report) leaves both
// absent on a host that never reported one; on a host that did (an agent
// downgrade) it emits a Warning, drops the mirror and makes the condition
// stale, keeping a False. A state without pools (an agent that runs no local
// storage) keeps the mirror with no pools and removes the condition.
func (r *HostReconciler) applyStorage(host *infravirtrigaudiov1beta1.Host, s *providerv1.HostStorage) {
	if s == nil {
		if mutationOff(guardStorageDowngradeStale) {
			clearAgentStorage(host)
			return
		}
		if host.Status.AgentStorage == nil {
			// Never reported, or already warned: a condition left by the
			// downgrade stays stale (a False is kept).
			markStorageStale(host)
			return
		}
		// A host that reported its storage now answers from an agent older
		// than the report (a verified answer without one can only come from
		// an agent of API version below hostidentity.StorageAgentAPIVersion):
		// warn once, drop the mirror, and make the verdict stale; a False is
		// kept, so a downgrade never returns the host to placement.
		host.Status.AgentStorage = nil
		markStorageStale(host)
		if r.Recorder != nil {
			r.Recorder.Event(host, corev1.EventTypeWarning, eventReasonStorageReportWithdrawn,
				"the host's agent no longer reports its storage (its API version is older than the report); "+
					"a False StorageReady is kept until a verified report lifts it")
		}
		return
	}
	host.Status.AgentStorage = storageMirror(s, metav1.Now())
	if len(s.GetPools()) == 0 {
		meta.RemoveStatusCondition(&host.Status.Conditions, infravirtrigaudiov1beta1.HostConditionStorageReady)
		return
	}
	var prev metav1.ConditionStatus
	if c := meta.FindStatusCondition(host.Status.Conditions, infravirtrigaudiov1beta1.HostConditionStorageReady); c != nil {
		prev = c.Status
	}
	status, reason, msg := storageReadyCondition(s)
	setHostCondition(host, infravirtrigaudiov1beta1.HostConditionStorageReady, status, reason, msg)
	// No event while the status holds, nor for Unknown back to True: an
	// Unknown only ever follows a True (markStorageStale keeps a False), so
	// that is a heartbeat blip, not a change of verdict.
	if status == prev || (prev == metav1.ConditionUnknown && status == metav1.ConditionTrue) || r.Recorder == nil {
		return
	}
	typ := corev1.EventTypeNormal
	if status == metav1.ConditionFalse {
		typ = corev1.EventTypeWarning
	}
	r.Recorder.Event(host, typ, reason, msg)
}

// markStorageStale is a heartbeat that got no verified answer from a host it
// still polls: a True StorageReady becomes Unknown/StorageStateStale (no
// event), so an old "ready" is never presented as current; a False one is
// kept, so the host stays out of placement until a verified answer lifts it.
// The mirror is kept: its ObservedAt says how old it is.
func markStorageStale(host *infravirtrigaudiov1beta1.Host) {
	c := meta.FindStatusCondition(host.Status.Conditions, infravirtrigaudiov1beta1.HostConditionStorageReady)
	if c == nil || (c.Status == metav1.ConditionFalse && !mutationOff(guardStorageStaleKeepsFalse)) {
		return
	}
	setHostCondition(host, infravirtrigaudiov1beta1.HostConditionStorageReady, metav1.ConditionUnknown,
		infravirtrigaudiov1beta1.HostReasonStorageStale,
		"the last heartbeat got no verified answer from the host, so its last storage report is not current")
}

// clearAgentStorage removes the storage mirror and the StorageReady
// condition of a Host that is no longer polled for, or cannot be checked
// with, signed answers, or whose agent no longer reports its storage.
func clearAgentStorage(host *infravirtrigaudiov1beta1.Host) {
	host.Status.AgentStorage = nil
	meta.RemoveStatusCondition(&host.Status.Conditions, infravirtrigaudiov1beta1.HostConditionStorageReady)
}

// clearAgentAnswerStatus removes what the Host status holds from signed
// answers about the host's agent store and storage (clearStorePressure,
// clearAgentStorage).
func clearAgentAnswerStatus(host *infravirtrigaudiov1beta1.Host) {
	clearStorePressure(host)
	clearAgentStorage(host)
}

// markAgentAnswerStale is a heartbeat that got no verified answer from a
// host it still polls (markStorePressureStale, markStorageStale).
func markAgentAnswerStale(host *infravirtrigaudiov1beta1.Host) {
	markStorePressureStale(host)
	markStorageStale(host)
}
