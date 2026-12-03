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

package server_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/projectbeskar/virtrigaud/internal/agent/server"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
	agentv1 "github.com/projectbeskar/virtrigaud/proto/rpc/agent/v1"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// storageFunc is a server.StorageSource.
type storageFunc func() server.StorageState

func (f storageFunc) StorageState(context.Context) server.StorageState { return f() }

func reportedPools() []*providerv1.StoragePoolState {
	return []*providerv1.StoragePoolState{
		{Name: "default", State: providerv1.StoragePoolReadiness_STORAGE_POOL_READINESS_READY, FsType: "xfs", Reflink: true,
			CapacityBytes: 100 << 30, FreeBytes: 50 << 30, CacheBytes: 1 << 30, Bindings: 4, HeldBindings: 1},
		{Name: "spare", State: providerv1.StoragePoolReadiness_STORAGE_POOL_READINESS_NOT_READY, Reason: hostidentity.StoragePoolNotMounted},
	}
}

// TestGetHostInfoStorage: only GetHostInfo, only with a nonce and a
// storage_version of at least 1, carries the storage state, signed, in the
// source's order; asked for, an agent without local storage answers an empty
// state; the unsigned allocatable storage is the source's.
func TestGetHostInfoStorage(t *testing.T) {
	src := storageFunc(func() server.StorageState {
		return server.StorageState{Pools: reportedPools(), AllocatableBytes: 49 << 30}
	})
	e := newEnvWith(t, server.Throttle{}, func(o *server.Options) { o.Storage = src })
	pc := providerv1.NewProviderClient(e.dial(e.provider(), 0))
	ask := func(t *testing.T, req *providerv1.GetHostInfoRequest) (*providerv1.HostInfo, *providerv1.HostAnswer) {
		t.Helper()
		info, err := pc.GetHostInfo(ctx(t), req)
		require.NoError(t, err)
		return info, verifyAnswer(t, e, info.GetHostAnswer())
	}

	info, a := ask(t, &providerv1.GetHostInfoRequest{AnswerNonce: nonce(3), StorageVersion: 1})
	st := a.GetStorage()
	require.NotNil(t, st)
	assert.EqualValues(t, 1, st.GetRequestedVersion())
	require.Len(t, st.GetPools(), 2)
	for i, want := range reportedPools() {
		assert.True(t, proto.Equal(want, st.GetPools()[i]), "pool %d", i)
	}
	assert.EqualValues(t, 49<<30, info.GetAllocatableStorage())
	require.NoError(t, hostidentity.VerifyStorage(st, 1, a.GetAgentApiVersion()))

	t.Run("requested 0 gives none", func(t *testing.T) {
		info, a := ask(t, &providerv1.GetHostInfoRequest{AnswerNonce: nonce(4), StoreCapacityVersion: 1})
		assert.Nil(t, a.GetStorage())
		assert.EqualValues(t, 49<<30, info.GetAllocatableStorage(), "the allocatable storage is not part of the signed state")
	})
	t.Run("a version without a nonce is refused", func(t *testing.T) {
		_, err := pc.GetHostInfo(ctx(t), &providerv1.GetHostInfoRequest{StorageVersion: 1})
		assert.Equal(t, codes.InvalidArgument, status.Code(err))
	})
	t.Run("never in the agent service", func(t *testing.T) {
		ac := agentv1.NewAgentServiceClient(e.dial(e.provider(), 0))
		h, err := ac.Hello(ctx(t), &agentv1.HelloRequest{AnswerNonce: nonce(5), CallerApiVersion: 1})
		require.NoError(t, err)
		assert.Nil(t, verifyAnswer(t, e, h.GetHostAnswer()).GetStorage())
	})
	t.Run("a state that breaks the contract gives no signed answer", func(t *testing.T) {
		bad := newEnvWith(t, server.Throttle{}, func(o *server.Options) {
			o.Storage = storageFunc(func() server.StorageState {
				ps := reportedPools()
				ps[1].Reason = "NOT_MOUNTED at /srv/spare"
				return server.StorageState{Pools: ps}
			})
		})
		info, err := providerv1.NewProviderClient(bad.dial(bad.provider(), 0)).GetHostInfo(ctx(t),
			&providerv1.GetHostInfoRequest{AnswerNonce: nonce(6), StorageVersion: 1})
		require.NoError(t, err)
		assert.Nil(t, info.GetHostAnswer())
	})
}

// TestGetHostInfoStorageNone: an agent that runs no local storage answers a
// request that asks for the storage state with an empty one (never none, so
// a manager can detect a stripped request) and no allocatable storage.
func TestGetHostInfoStorageNone(t *testing.T) {
	e := newEnv(t)
	info, err := providerv1.NewProviderClient(e.dial(e.provider(), 0)).GetHostInfo(ctx(t),
		&providerv1.GetHostInfoRequest{AnswerNonce: nonce(3), StorageVersion: 1})
	require.NoError(t, err)
	a := verifyAnswer(t, e, info.GetHostAnswer())
	require.NotNil(t, a.GetStorage())
	assert.Empty(t, a.GetStorage().GetPools())
	assert.Zero(t, info.GetAllocatableStorage())
	require.NoError(t, hostidentity.VerifyStorage(a.GetStorage(), 1, a.GetAgentApiVersion()))
}
