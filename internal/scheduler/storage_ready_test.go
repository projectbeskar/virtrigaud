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

package scheduler

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
)

// These tests pin Request.RequireStorageReady: for the hosts of a Provider
// whose type runs a per-host agent, a host whose StorageReady condition is
// False is not a candidate; an absent or Unknown condition is never False.

// withStorageReady sets the StorageReady condition of a host.
func withStorageReady(status metav1.ConditionStatus, reason string) hostOpt {
	return func(h *v1beta1.Host) {
		h.Status.Conditions = append(h.Status.Conditions, metav1.Condition{Type: v1beta1.HostConditionStorageReady, Status: status,
			Reason: reason})
	}
}

// withDefaultPoolFree sets the host's verified storage mirror, observed at
// observed, with a default pool of free bytes, and StorageReady True.
func withDefaultPoolFree(free int64, observed time.Time) hostOpt {
	return func(h *v1beta1.Host) {
		at := metav1.NewTime(observed)
		h.Status.AgentStorage = &v1beta1.HostAgentStorageStatus{ObservedAt: &at, Pools: []v1beta1.HostAgentStoragePool{
			{Name: "default", Ready: true, FreeBytes: free, CapacityBytes: free * 2},
			{Name: "spare", Ready: true, FreeBytes: free * 100, CapacityBytes: free * 200},
		}}
		withStorageReady(metav1.ConditionTrue, v1beta1.HostReasonStoragePoolsReady)(h)
	}
}

func TestScheduleStorageReadyFilter(t *testing.T) {
	// The not-ready host would win Spread: it has by far the most room.
	notReady := newHost("host-not-ready", 64, 1<<20, withStorageReady(metav1.ConditionFalse, "FSYNC_FAULT"))
	ready := newHost("host-ready", 8, 16384, withStorageReady(metav1.ConditionTrue, v1beta1.HostReasonStoragePoolsReady))
	req := baseReq(notReady, ready)
	req.RequireStorageReady = true
	res, err := Schedule(req)
	require.NoError(t, err)
	assert.Equal(t, "host-ready", res.HostID)

	req = baseReq(notReady)
	req.RequireStorageReady = true
	_, err = Schedule(req)
	require.Error(t, err)
	var nfe *NoFeasibleHostError
	require.True(t, errors.As(err, &nfe))
	assert.Equal(t, 1, nfe.Tally()[rejStorageNotReady])

	t.Run("not required: the condition is ignored (non-agent Providers)", func(t *testing.T) {
		res, err := Schedule(baseReq(notReady, ready))
		require.NoError(t, err)
		assert.Equal(t, "host-not-ready", res.HostID)
	})
	t.Run("absent or Unknown is never False", func(t *testing.T) {
		for _, h := range []v1beta1.Host{
			newHost("host-absent", 64, 1<<20),
			newHost("host-unknown", 64, 1<<20, withStorageReady(metav1.ConditionUnknown, v1beta1.HostReasonStorageStale)),
		} {
			req := baseReq(h)
			req.RequireStorageReady = true
			res, err := Schedule(req)
			require.NoError(t, err, h.Name)
			assert.Equal(t, h.Name, res.HostID)
		}
	})
}

// TestScheduleStorageDefaultPoolFree: with RequireStorageReady, a disk need
// is checked against the default pool's free space less the agent's headroom
// when the host's report is current (not the sum over its pools), and
// against the allocatable figure otherwise.
func TestScheduleStorageDefaultPoolFree(t *testing.T) {
	const gib = int64(1 << 30)
	now := time.Unix(1_800_000_000, 0)
	lots := 1000 * gib
	host := func(name string, free int64, opts ...hostOpt) v1beta1.Host {
		h := newHost(name, 8, 16384, append([]hostOpt{withDefaultPoolFree(free, now.Add(-time.Minute))}, opts...)...)
		h.Status.AllocatableStorageBytes = &lots // the sum over every pool
		hb := metav1.NewTime(now)
		h.Status.LastHeartbeatTime = &hb
		return h
	}
	schedule := func(need int64, hosts ...v1beta1.Host) (Result, error) {
		req := baseReq(hosts...)
		req.RequireStorageReady, req.RequiredStorageBytes = true, need
		req.HeartbeatMaxAge, req.Now = 5*time.Minute, now
		return Schedule(req)
	}

	small := host("host-small-default", 10*gib)
	small.Status.AllocatableCPU = p32(64)
	res, err := schedule(20*gib, small, host("host-roomy-default", 50*gib))
	require.NoError(t, err)
	assert.Equal(t, "host-roomy-default", res.HostID, "the small default pool cannot hold the disk")

	// The headroom is subtracted: 20 GiB free holds 19 GiB, not 20.
	_, err = schedule(20*gib, host("host-exact", 20*gib))
	require.Error(t, err)
	res, err = schedule(19*gib, host("host-exact", 20*gib))
	require.NoError(t, err)
	assert.Equal(t, "host-exact", res.HostID)

	// A report that is not current proves nothing: the host is rejected
	// (fail closed), whatever the unsigned all-pool allocatable figure says.
	for name, h := range map[string]v1beta1.Host{
		"StorageReady Unknown": host("host-unknown", 10*gib, func(h *v1beta1.Host) {
			h.Status.Conditions = nil
			withStorageReady(metav1.ConditionUnknown, v1beta1.HostReasonStorageStale)(h)
		}),
		"StorageReady absent": host("host-absent", 10*gib, func(h *v1beta1.Host) { h.Status.Conditions = nil }),
		"observed too long ago": host("host-old", 10*gib, func(h *v1beta1.Host) {
			at := metav1.NewTime(now.Add(-time.Hour))
			h.Status.AgentStorage.ObservedAt = &at
		}),
		"never observed": host("host-unobserved", 10*gib, func(h *v1beta1.Host) { h.Status.AgentStorage.ObservedAt = nil }),
	} {
		_, err := schedule(20*gib, h)
		requireTally(t, err, rejInsufficientStorage, name)
		// Without a disk-space need the report is not consulted.
		res, err := schedule(0, h)
		require.NoError(t, err, name)
		assert.Equal(t, h.Name, res.HostID, name)
	}

	unreported := newHost("host-no-mirror", 8, 16384)
	unreported.Status.AllocatableStorageBytes = &lots
	hb := metav1.NewTime(now)
	unreported.Status.LastHeartbeatTime = &hb
	_, err = schedule(20*gib, unreported)
	requireTally(t, err, rejInsufficientStorage, "without a mirror the space cannot be proven")

	req := baseReq(small)
	req.RequiredStorageBytes = 20 * gib
	res, err = Schedule(req)
	require.NoError(t, err)
	assert.Equal(t, "host-small-default", res.HostID, "other Providers keep the allocatable figure")
}

// requireTally asserts a no-fit that rejected one host for reason.
func requireTally(t *testing.T, err error, reason, msg string) {
	t.Helper()
	require.Error(t, err, msg)
	var nfe *NoFeasibleHostError
	require.True(t, errors.As(err, &nfe), msg)
	assert.Equal(t, 1, nfe.Tally()[reason], msg)
}
