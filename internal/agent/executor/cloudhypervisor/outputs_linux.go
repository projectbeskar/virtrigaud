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

package cloudhypervisor

import (
	"os"
	"strings"

	"github.com/go-logr/logr"
	"golang.org/x/sys/unix"

	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
)

// The names a VM's output pipes are kept under in the agent's file
// descriptor store: "<vm-uid>-serial" and "<vm-uid>-log".
const (
	serialFDSuffix = "-serial"
	logFDSuffix    = "-log"
)

// OutputStore keeps the read ends of the VMs' output pipes outside the
// agent (systemd's file descriptor store), so that a running VMM's serial
// output and log survive an agent restart: the VMM's writes never meet a
// pipe without a reader (EPIPE). *systemd.SocketNotifier satisfies it.
type OutputStore interface {
	// Store keeps a copy of f under name.
	Store(name string, f *os.File) error
	// Remove drops every copy kept under name.
	Remove(name string) error
}

// HeldOutput is a descriptor the agent got back from its store at start.
type HeldOutput struct {
	// Name is the name it was kept under.
	Name string
	// File is the descriptor.
	File *os.File
}

// AttachOutputs gives the executor the agent's output store (nil: none,
// and a VMM's output then ends with the agent, as its writes fail) and the
// output pipes the store gave back at start. Each one is checked: its name
// is a VM's serial or log pipe, it is the read end of a pipe, and the VM
// has a record here; it is then drained into its file again. Any other is
// closed and dropped from the store. log reports the drains' waits and
// ends. It returns how many were kept and how many dropped.
func (e *Executor) AttachOutputs(store OutputStore, held []HeldOutput, log logr.Logger) (kept, dropped int) {
	e.mu.Lock()
	e.outputs, e.log = store, log
	e.mu.Unlock()
	lim := e.outputLimits()
	for _, h := range held {
		if e.adoptOutput(h, lim) {
			kept++
			continue
		}
		dropped++
		_ = h.File.Close()
		if store != nil {
			_ = store.Remove(h.Name)
		}
	}
	return kept, dropped
}

// adoptOutput drains the held output h again when it is a known VM's output
// pipe (see AttachOutputs).
func (e *Executor) adoptOutput(h HeldOutput, lim outputLimits) bool {
	vm, file, ok := outputOf(h.Name)
	if !ok || h.File == nil {
		return false
	}
	if !guard.Off(guard.CHHeldOutputChecked) {
		// Read through the raw descriptor: (*os.File).Fd would change the
		// mode of the open file description systemd's copy shares.
		rc, err := h.File.SyscallConn()
		if err != nil {
			return false
		}
		shaped := false
		if err := rc.Control(func(fd uintptr) {
			var st unix.Stat_t
			fl, ferr := unix.FcntlInt(fd, unix.F_GETFL, 0)
			shaped = unix.Fstat(int(fd), &st) == nil && st.Mode&unix.S_IFMT == unix.S_IFIFO && // #nosec G115 -- a descriptor number
				ferr == nil && fl&unix.O_ACCMODE == unix.O_RDONLY
		}); err != nil || !shaped {
			return false
		}
		if _, known, err := e.rec.read(vm); err != nil || !known {
			return false
		}
	}
	dir, _, _, err := e.paths(vm)
	if err != nil {
		return false
	}
	out, err := openOutput(dir, file)
	if err != nil {
		return false
	}
	lim.name = h.Name
	go drainOutput(h.File, out, lim)
	return true
}

// outputLimits returns the drain limits of the VMs' outputs, with the
// executor's logger.
func (e *Executor) outputLimits() outputLimits {
	lim := limitsFor(e.o.SerialMaxBytes, e.o.SerialRateBytes)
	e.mu.Lock()
	lim.log = e.log
	e.mu.Unlock()
	return lim
}

// outputOf returns the VM and the output file a held descriptor's name
// names.
func outputOf(name string) (vm, file string, ok bool) {
	if v, cut := strings.CutSuffix(name, serialFDSuffix); cut && vmUIDRE.MatchString(v) {
		return v, SerialFileName, true
	}
	if v, cut := strings.CutSuffix(name, logFDSuffix); cut && vmUIDRE.MatchString(v) {
		return v, LogFileName, true
	}
	return "", "", false
}

// keepOutput returns the hook that keeps a new output pipe's read end of
// vm under name (vm plus suffix) in the store, replacing what an earlier
// launch kept there. Without a store, or when the store refuses, the pipe
// lives only in the agent.
func (e *Executor) keepOutput(vm, suffix string) func(*os.File) {
	e.mu.Lock()
	store := e.outputs
	e.mu.Unlock()
	return func(r *os.File) {
		if store == nil {
			return
		}
		_ = store.Remove(vm + suffix)
		_ = store.Store(vm+suffix, r)
	}
}

// dropOutputs drops vm's output pipes from the store (the VM is forgotten).
func (e *Executor) dropOutputs(vm string) {
	e.mu.Lock()
	store := e.outputs
	e.mu.Unlock()
	if store == nil {
		return
	}
	_ = store.Remove(vm + serialFDSuffix)
	_ = store.Remove(vm + logFDSuffix)
}
