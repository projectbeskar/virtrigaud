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

package cloudhypervisor_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	ch "github.com/projectbeskar/virtrigaud/internal/agent/executor/cloudhypervisor"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
)

// fakeOutputStore records what the executor keeps and drops.
type fakeOutputStore struct {
	mu      sync.Mutex
	stored  map[string]uint32 // name: the stored descriptor's file type
	removed []string
}

func (s *fakeOutputStore) Store(name string, f *os.File) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var st syscall.Stat_t
	if err := syscall.Fstat(int(f.Fd()), &st); err != nil {
		return err
	}
	if s.stored == nil {
		s.stored = map[string]uint32{}
	}
	s.stored[name] = st.Mode & syscall.S_IFMT
	return nil
}

func (s *fakeOutputStore) Remove(name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.stored, name)
	s.removed = append(s.removed, name)
	return nil
}

func (s *fakeOutputStore) snapshot() (map[string]uint32, []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := map[string]uint32{}
	for k, v := range s.stored {
		m[k] = v
	}
	return m, slices.Clone(s.removed)
}

// A launch keeps the read ends of the VM's serial and log pipes in the
// store under the VM's names; forgetting the VM drops them.
func TestOutputsKeptInStore(t *testing.T) {
	x := newHx(t)
	store := &fakeOutputStore{}
	kept, dropped := x.exec.AttachOutputs(store, nil, logr.Discard())
	require.Zero(t, kept+dropped)
	vm, b := "vm-a", rid()
	require.Equal(t, opstore.StateCompleted, x.run(vm, b, kCreate, payload(t, smallClass)).State)
	stored, _ := store.snapshot()
	assert.Equal(t, map[string]uint32{"vm-a-serial": syscall.S_IFIFO, "vm-a-log": syscall.S_IFIFO}, stored)
	require.Equal(t, opstore.StateCompleted, x.run(vm, b, kDelete, nil).State)
	stored, removed := store.snapshot()
	assert.Empty(t, stored, "a forgotten VM's pipes leave the store")
	assert.Contains(t, removed, "vm-a-serial")
	assert.Contains(t, removed, "vm-a-log")
}

// After a restart the pipes the store gave back are checked: a known VM's
// pipe read end is drained into its file again; anything else is closed and
// dropped from the store.
func TestHeldOutputsChecked(t *testing.T) {
	x := newHx(t)
	vm, b := "vm-a", rid()
	require.Equal(t, opstore.StateCompleted, x.run(vm, b, kCreate, payload(t, smallClass)).State)
	x.newExec() // the agent restarted

	pipe := func() (*os.File, *os.File) {
		r, w, err := os.Pipe()
		require.NoError(t, err)
		t.Cleanup(func() { _ = r.Close(); _ = w.Close() })
		return r, w
	}
	goodR, goodW := pipe()
	unknownR, _ := pipe()
	_, writeEnd := pipe()
	badNameR, _ := pipe()
	regular, err := os.CreateTemp(t.TempDir(), "f")
	require.NoError(t, err)
	store := &fakeOutputStore{}
	kept, dropped := x.exec.AttachOutputs(store, []ch.HeldOutput{
		{Name: "vm-a-serial", File: goodR},
		{Name: "vm-zz-serial", File: unknownR},
		{Name: "vm-a-log", File: writeEnd},
		{Name: "vm-a-console", File: badNameR},
		{Name: "vm-a-log", File: regular},
	}, logr.Discard())
	assert.Equal(t, 1, kept)
	assert.Equal(t, 4, dropped)
	_, removed := store.snapshot()
	assert.ElementsMatch(t, []string{"vm-zz-serial", "vm-a-log", "vm-a-console", "vm-a-log"}, removed)

	_, err = goodW.WriteString("after the restart\n")
	require.NoError(t, err)
	require.NoError(t, goodW.Close())
	path := filepath.Join(x.opts.RuntimeDir, vm, ch.SerialFileName)
	require.Eventually(t, func() bool {
		b, err := os.ReadFile(path)
		// The VMM still running writes to the same file through its own pipe.
		return err == nil && strings.Contains(string(b), "after the restart\n")
	}, 15*time.Second, 5*time.Millisecond, "the kept pipe is drained into the VM's serial file")
}
