//go:build virtrigaud_dev && linux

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

package daemon

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/projectbeskar/virtrigaud/internal/agent/config"
	chexec "github.com/projectbeskar/virtrigaud/internal/agent/executor/cloudhypervisor"
	"github.com/projectbeskar/virtrigaud/internal/agent/executor/fakestorage"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/client"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/vmmfence"
)

// stubVMM is a VMM that finds nothing.
type stubVMM struct{}

func (stubVMM) EnsureLeaf(context.Context, string, uint32, uint64) error { return nil }
func (stubVMM) Spawn(context.Context, chexec.VMSpawn) (chexec.Process, error) {
	return chexec.Process{}, errors.New("stub")
}
func (stubVMM) Find(context.Context, string) (chexec.Process, bool, error) {
	return chexec.Process{}, false, nil
}
func (stubVMM) Kill(context.Context, string) error   { return nil }
func (stubVMM) Remove(context.Context, string) error { return nil }

func newCHExecutor(t *testing.T) *chexec.Executor {
	t.Helper()
	home, err := os.UserHomeDir()
	require.NoError(t, err)
	rt, err := os.MkdirTemp(home, ".chd")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(rt) })
	e, err := chexec.New(chexec.Options{StateDir: t.TempDir(), RuntimeDir: rt, Pool: "pool-a", UIDBase: 300000, UIDCount: 10,
		Firmware: "/etc/passwd"})
	require.NoError(t, err)
	return e
}

// The cloudhypervisor executor keeps the storage records; the fence of its
// bindings is the real one; without the host helpers or without its VMM
// implementation the agent refuses to start it, and never gives it the
// development fence.
func TestCloudHypervisorStorageFence(t *testing.T) {
	assert.True(t, executorsWithStorage[config.ExecutorCloudHypervisor])
	assert.True(t, executorsWithStorage[config.ExecutorFakeStorage])
	assert.False(t, executorsWithStorage[config.ExecutorFake])

	helpers := &hostHelpers{vmm: client.New(client.Options{})}

	_, err := storageFence(config.ExecutorCloudHypervisor, newCHExecutor(t), nil)
	assert.ErrorContains(t, err, "host helpers", "no host helpers")

	e := newCHExecutor(t)
	_, err = storageFence(config.ExecutorCloudHypervisor, e, helpers)
	assert.ErrorIs(t, err, chexec.ErrNoVMM, "no VMM implementation is wired by default")
	_, err = e.Describe(context.Background(), "vm-a")
	assert.ErrorIs(t, err, chexec.ErrNoVMM)

	old := newCHVMM
	t.Cleanup(func() { newCHVMM = old })
	newCHVMM = func(*hostHelpers) (chexec.VMM, error) { return nil, nil }
	_, err = storageFence(config.ExecutorCloudHypervisor, newCHExecutor(t), helpers)
	assert.ErrorIs(t, err, chexec.ErrNoVMM, "a nil VMM implementation is refused")

	newCHVMM = func(*hostHelpers) (chexec.VMM, error) { return stubVMM{}, nil }
	e = newCHExecutor(t)
	f, err := storageFence(config.ExecutorCloudHypervisor, e, helpers)
	require.NoError(t, err)
	assert.IsType(t, &vmmfence.Scope{}, f, "the real fence")
	st, err := e.Describe(context.Background(), "vm-a")
	require.NoError(t, err, "the VMM implementation is attached")
	assert.False(t, st.Exists)
	// Before the scope watcher runs, the fence knows nothing.
	_, err = f.Absent(context.Background(), "vm-a")
	assert.ErrorIs(t, err, vmmfence.ErrUnknown)

	fs, err := fakestorage.New(fakestorage.Options{Dir: t.TempDir(), Pool: "pool-a", UIDBase: 200000, UIDCount: 10})
	require.NoError(t, err)
	f, err = storageFence(config.ExecutorFakeStorage, fs, nil)
	require.NoError(t, err)
	assert.IsType(t, &vmmfence.Dev{}, f)

	gen, ok := watcherSource{}.VerifiedScope()
	assert.False(t, ok)
	assert.Zero(t, gen)
}
