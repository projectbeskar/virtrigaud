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
	"os"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	chexec "github.com/projectbeskar/virtrigaud/internal/agent/executor/cloudhypervisor"
	"github.com/projectbeskar/virtrigaud/internal/agent/systemd"
)

// storeNotifier is a notifier that is also a file descriptor store.
type storeNotifier struct {
	stored, removed []string
}

func (n *storeNotifier) Notify(string) error { return nil }
func (n *storeNotifier) Store(name string, _ *os.File) error {
	n.stored = append(n.stored, name)
	return nil
}
func (n *storeNotifier) Remove(name string) error {
	n.removed = append(n.removed, name)
	return nil
}

// outputsExec records what the agent hands to an output executor.
type outputsExec struct {
	store chexec.OutputStore
	held  []chexec.HeldOutput
}

func (o *outputsExec) AttachOutputs(store chexec.OutputStore, held []chexec.HeldOutput, _ logr.Logger) (int, int) {
	o.store, o.held = store, held
	return len(held), 0
}

func heldPipe(t *testing.T, name string) systemd.NamedFD {
	t.Helper()
	r, w, err := os.Pipe()
	require.NoError(t, err)
	t.Cleanup(func() { _ = r.Close(); _ = w.Close() })
	return systemd.NamedFD{Name: name, File: r}
}

// The output executor gets the store (the notifier) and every descriptor
// systemd gave back; nothing is left for the agent to drop.
func TestAttachOutputsHandsHeldFDs(t *testing.T) {
	n := &storeNotifier{}
	d := &daemon{log: logr.Discard(), notifier: n}
	d.o.HeldFDs = []systemd.NamedFD{heldPipe(t, "vm-a-serial"), heldPipe(t, "vm-a-log")}
	x := &outputsExec{}
	d.attachOutputs(x)
	assert.Equal(t, chexec.OutputStore(n), x.store)
	require.Len(t, x.held, 2)
	assert.Equal(t, "vm-a-serial", x.held[0].Name)
	assert.Nil(t, d.o.HeldFDs, "the executor took them")
	d.releaseHeldFDs()
	assert.Empty(t, n.removed)
}

// Descriptors no executor took are closed and dropped from the store; an
// executor without output pipes takes none.
func TestReleaseHeldFDs(t *testing.T) {
	n := &storeNotifier{}
	d := &daemon{log: logr.Discard(), notifier: n}
	h := heldPipe(t, "vm-a-serial")
	d.o.HeldFDs = []systemd.NamedFD{h}
	d.attachOutputs(struct{}{})
	d.releaseHeldFDs()
	assert.Equal(t, []string{"vm-a-serial"}, n.removed)
	_, err := h.File.Stat()
	assert.Error(t, err, "the descriptor is closed")
	assert.Nil(t, d.o.HeldFDs)
}
