//go:build virtrigaud_dev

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
	"context"
	"errors"
	"os"
)

// ErrNoVMM is returned when no VMM implementation is wired: the executor
// then refuses every step, and the agent refuses to start, rather than fall
// back to anything else.
var ErrNoVMM = errors.New("cloudhypervisor: no VMM implementation is configured")

// Process identifies one VMM process: its pid and its start time (in clock
// ticks since boot, field 22 of /proc/<pid>/stat), so that a recycled pid is
// never taken for it.
type Process struct {
	// PID is the process id.
	PID int32
	// StartTime is the process start time in clock ticks since boot.
	StartTime uint64
}

// VMSpawn is everything a VMM implementation needs to start one VM's
// cloud-hypervisor process. The process is started with its API socket only:
// the agent configures the VM over the API (vm.create), so no VM
// configuration travels on the command line.
type VMSpawn struct {
	// OpID is the operation that starts the VMM (16 bytes). It is a log
	// and audit identity only; the leaf is named by VMUID.
	OpID []byte
	// VMUID is the VirtualMachine metadata.uid; it names the VM's leaf.
	VMUID string
	// UnixUID is the uid the VMM runs as: the subject of the access
	// entries of the VM's disks and seed. It is inside the VM uid range
	// and is never the agent's uid (the executor refuses a range that
	// holds it, and the implementation must refuse it too): the agent
	// trusts an API socket whose listener runs under its own uid.
	UnixUID uint32
	// VCPUs and MemoryMiB are the VM's size; an implementation may use
	// them for the leaf's limits. The VM's configuration itself is the
	// agent's vm.create request.
	VCPUs     uint32
	MemoryMiB uint64
	// APIListener is the VMM's API socket: a unix stream socket the agent
	// created, bound at <runtimeDir>/<vm-uid>/api/api.sock (a directory
	// the agent owns, mode 0700, that the VM uid need not write) and
	// listens on. The implementation passes it to the VMM
	// (cloud-hypervisor --api-socket fd=N) and must not keep it after
	// Spawn. The VMM must never call listen() on the inherited descriptor
	// again (nor bind or listen on another socket at the path): the
	// credentials of a unix stream socket are those of the process that
	// listened, and the agent refuses every connection whose peer uid is
	// not its own.
	APIListener *os.File
	// Firmware is the firmware file, opened read-only.
	Firmware string
	// RootDisk is the root disk (read-write) and Seed the NoCloud seed
	// (read-only), as the agent's verified boot handle names them. The VMM
	// opens them by path at vm.boot as UnixUID; the agent then checks that
	// the VMM holds a lock on the very inodes it verified.
	RootDisk, Seed string
	// DataDisks are the data disks (read-write), in order.
	DataDisks []string
	// Serial is the write end of a pipe the agent drains into its bounded
	// serial file: the VMM's standard output, where the guest's serial port
	// goes (serial mode "Tty"). Never a file: a VMM must not be able to fill
	// a file system. It is non-blocking, so that a full pipe fails the
	// VMM's write (EAGAIN) instead of stalling its vCPU: the
	// implementation passes the descriptor without (*os.File).Fd, which
	// would make it blocking, and must not keep it open after Spawn.
	Serial *os.File
	// Log is the write end of another pipe the agent drains into its
	// bounded VMM log file: the process's standard error. Never a file,
	// and non-blocking, like Serial. The implementation passes the
	// descriptor and must not keep it open after Spawn.
	Log *os.File
}

// VMM starts, finds and kills the cloud-hypervisor processes of VMs. Every
// VM has at most one VMM, in its own leaf named by its VM UID. The
// implementation (the privileged host helper's VM leaves and VM spawns) is
// wired by the agent; the executor never starts or signals a process
// itself.
//
// Every method answers for the VM's leaf as a whole, never for a pid alone.
// An error means the answer is unknown: the executor then decides nothing
// from it.
type VMM interface {
	// EnsureLeaf creates the VM's leaf, or re-limits an existing one, for
	// a VM of memoryMiB, and binds unixUID (the VM record's uid, inside the
	// VM uid range) to it; a leaf bound to another uid is refused. It
	// starts nothing.
	EnsureLeaf(ctx context.Context, vmUID string, unixUID uint32, memoryMiB uint64) error
	// Spawn starts the VM's VMM in its leaf, running as s.UnixUID. It
	// refuses when a process already lives in the leaf: at most one VMM
	// per VM.
	Spawn(ctx context.Context, s VMSpawn) (Process, error)
	// Find reports the VM's VMM process, also after an agent or helper
	// restart (adoption). found is false only when the leaf is positively
	// empty or absent. unixUID is the uid the VM claims (0: none): a
	// process in the leaf running as any other uid is not the VM's VMM, and
	// the answer is then unknown (an error), never found.
	Find(ctx context.Context, vmUID string, unixUID uint32) (p Process, found bool, err error)
	// Kill kills every process in the VM's leaf and returns once the leaf
	// is empty. An absent leaf is already dead.
	Kill(ctx context.Context, vmUID string) error
	// Remove removes the VM's empty leaf, which releases the leaf's uid
	// binding; an absent leaf is already removed. It is refused while a
	// process lives in the leaf. The executor calls it only once the VM's
	// files are gone, before it releases the VM's uid claim.
	Remove(ctx context.Context, vmUID string) error
}
