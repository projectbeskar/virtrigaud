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

package answer_test

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/projectbeskar/virtrigaud/internal/agent/answer"
	"github.com/projectbeskar/virtrigaud/internal/agent/trust/trusttest"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

func storagePools() []*providerv1.StoragePoolState {
	return []*providerv1.StoragePoolState{
		{Name: "fast", State: providerv1.StoragePoolReadiness_STORAGE_POOL_READINESS_READY, FsType: "xfs", Reflink: true,
			CapacityBytes: 100, FreeBytes: 40, CacheBytes: 10, Bindings: 2},
		{Name: "slow", State: providerv1.StoragePoolReadiness_STORAGE_POOL_READINESS_NOT_READY, Reason: hostidentity.StoragePoolNotMounted},
	}
}

// TestHostAnswerStorage: the storage state goes into the answer only of a
// request that asked for it (storage_version >= 1), whatever the caller
// passed, echoing the request's version, with the pools in the order given;
// asked for, it is never left out, even with no pools (an agent that runs no
// local storage), so a manager can detect a stripped request; and the agent
// is at the API version from which managers rely on that.
func TestHostAnswerStorage(t *testing.T) {
	p := trusttest.New(t)
	assert.GreaterOrEqual(t, answer.AgentAPIVersion, hostidentity.StorageAgentAPIVersion)

	h := testHost(p)
	h.StorageRequested, h.StoragePools = 1, storagePools()
	a, err := answer.HostAnswer(h)
	require.NoError(t, err)
	st := a.GetStorage()
	require.NotNil(t, st)
	assert.EqualValues(t, 1, st.GetRequestedVersion())
	assert.EqualValues(t, 1, st.GetVersion())
	require.Len(t, st.GetPools(), 2)
	for i, want := range storagePools() {
		assert.True(t, proto.Equal(want, st.GetPools()[i]), "pool %d", i)
	}
	require.NoError(t, hostidentity.VerifyStorage(st, 1, a.GetAgentApiVersion()))

	t.Run("the echo is the request's version", func(t *testing.T) {
		h := testHost(p)
		h.StorageRequested = 5
		a, err := answer.HostAnswer(h)
		require.NoError(t, err)
		assert.EqualValues(t, 5, a.GetStorage().GetRequestedVersion())
		assert.EqualValues(t, 1, a.GetStorage().GetVersion(), "min(requested, supported)")
	})
	t.Run("not asked: never a storage state", func(t *testing.T) {
		h := testHost(p)
		h.StoragePools = storagePools()
		a, err := answer.HostAnswer(h)
		require.NoError(t, err)
		assert.Nil(t, a.GetStorage())
	})
	t.Run("asked, no local storage: an empty state, never left out", func(t *testing.T) {
		h := testHost(p)
		h.StorageRequested = 1
		a, err := answer.HostAnswer(h)
		require.NoError(t, err)
		require.NotNil(t, a.GetStorage())
		assert.Empty(t, a.GetStorage().GetPools())
		require.NoError(t, hostidentity.VerifyStorage(a.GetStorage(), 1, a.GetAgentApiVersion()))
	})
	t.Run("a state that breaks a rule is never signed", func(t *testing.T) {
		for name, edit := range map[string]func([]*providerv1.StoragePoolState){
			"a path as reason": func(ps []*providerv1.StoragePoolState) { ps[1].Reason = "NOT_MOUNTED /srv/slow" },
			"a path as name":   func(ps []*providerv1.StoragePoolState) { ps[0].Name = "/srv/fast" },
			"repeated name":    func(ps []*providerv1.StoragePoolState) { ps[1].Name = ps[0].Name },
		} {
			h := testHost(p)
			pools := storagePools()
			edit(pools)
			h.StorageRequested, h.StoragePools = 1, pools
			_, err := answer.HostAnswer(h)
			assert.True(t, errors.Is(err, answer.ErrInvalidStorage), "%s: %v", name, err)
		}
	})
}
