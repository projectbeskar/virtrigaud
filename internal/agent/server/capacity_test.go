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
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/projectbeskar/virtrigaud/internal/agent/server"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// TestHostInfoCapacity: GetHostInfo reports the host's own size (its logical
// CPUs and total memory, before overcommit and before VMs), so the manager's
// scheduler can place a VM on it; without it every host has no capacity.
func TestHostInfoCapacity(t *testing.T) {
	e := newEnvWith(t, server.Throttle{}, func(o *server.Options) {
		o.Capacity = func() (int32, int64) { return 4, 8192 }
	})
	pc := providerv1.NewProviderClient(e.dial(e.provider(), 0))
	info, err := pc.GetHostInfo(ctx(t), &providerv1.GetHostInfoRequest{AnswerNonce: nonce(1)})
	require.NoError(t, err)
	assert.Equal(t, int32(4), info.GetAllocatableCpu())
	assert.Equal(t, int64(8192), info.GetAllocatableMemMib())

	cpus, mem := server.HostCapacity()
	assert.Equal(t, int32(runtime.NumCPU()), cpus)
	if runtime.GOOS == "linux" {
		assert.Positive(t, mem, "the total memory is read")
	}
}
