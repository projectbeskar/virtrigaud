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
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"

	chexec "github.com/projectbeskar/virtrigaud/internal/agent/executor/cloudhypervisor"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/client"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/hostsup/hostsuppb"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/layout"
	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/agent/launcher/profile"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/helper"
)

// chLeafOverheadBytes is the VMM's own memory on top of the guest's in a VM
// leaf's memory.max.
const chLeafOverheadBytes = 512 << 20

// The cloud-hypervisor profile's parameter slots.
const (
	chParamVCPUs     = 0
	chParamMemoryMiB = 1
)

// chHelper is what the VMM adapter asks the vmm helper: the VM leaf's
// creation with its uid, the VMM spawn, the leaf removal and the VMM scan.
// *client.Client satisfies it.
type chHelper interface {
	CreateVMLeaf(ctx context.Context, gen uint64, name string, l client.LeafLimits, vmUID uint32) (client.LeafInfo, error)
	Spawn(ctx context.Context, r client.SpawnRequest) (client.Started, error)
	RemoveLeaf(ctx context.Context, gen uint64, k layout.Kind, name string) error
	ScanVMMFor(ctx context.Context, vm string) (client.ScanResult, error)
}

var _ chHelper = (*client.Client)(nil)

// chFence is what the VMM adapter asks the real fence: the verified scope
// generation, the leaf's emptiness and the confirmed kill. *vmmfence.Scope
// satisfies it.
type chFence interface {
	Generation(ctx context.Context) (uint64, error)
	Absent(ctx context.Context, vmUID string) (bool, error)
	KillAndWait(ctx context.Context, vmUID string) error
}

// chVMM is the cloudhypervisor executor's VMM over the host helpers: VM
// leaves and VMM spawns of the vmm helper, the VMM scan for adoption, and
// the real fence for emptiness and kills (the agent re-reads the leaf
// itself after every kill).
type chVMM struct {
	h     chHelper
	fence chFence
	// gate returns the spawn gate of the local storage once the scope
	// watcher runs (nil before): a VMM holds pool files, so it is spawned
	// only onto a pool the VM scope is ordered after.
	gate func() helper.PoolGate
	// pool is the pool every binding is placed on.
	pool string
	// version is the cloud-hypervisor profile's version in this build.
	version uint32
}

var _ chexec.VMM = (*chVMM)(nil)

// newCHVMMOver returns the VMM adapter. Every dependency is required.
func newCHVMMOver(h chHelper, f chFence, gate func() helper.PoolGate, pool string) (*chVMM, error) {
	if h == nil || f == nil || gate == nil || pool == "" {
		return nil, errors.New("the cloudhypervisor VMM needs the vmm helper, the real fence, the spawn gate and a pool")
	}
	for _, p := range profile.All() {
		if p.ID == profile.IDCloudHypervisor && !p.TestOnly {
			return &chVMM{h: h, fence: f, gate: gate, pool: pool, version: uint32(p.Version)}, nil
		}
	}
	return nil, errors.New("the cloud-hypervisor launcher profile is not in this build")
}

// EnsureLeaf implements chexec.VMM: CREATE_LEAF kind VM with the VM's uid.
func (v *chVMM) EnsureLeaf(ctx context.Context, vmUID string, unixUID uint32, memoryMiB uint64) error {
	gen, err := v.fence.Generation(ctx)
	if err != nil {
		return err
	}
	if memoryMiB == 0 || memoryMiB > profile.MaxMemoryMiB {
		return fmt.Errorf("cloudhypervisor VMM: memory %d MiB is out of range", memoryMiB)
	}
	li, err := v.h.CreateVMLeaf(ctx, gen, vmUID, client.LeafLimits{MemoryMax: memoryMiB<<20 + chLeafOverheadBytes}, unixUID)
	if err != nil {
		return fmt.Errorf("create the VM leaf: %w", err)
	}
	if li.VMUID != unixUID && !guard.Off(guard.CHLeafUIDBound) {
		return fmt.Errorf("the VM leaf is bound to uid %d, not %d", li.VMUID, unixUID)
	}
	return nil
}

// bindingDir returns the one directory that holds the root disk, the seed
// and every data disk: the VMM's binding directory descriptor names it.
func bindingDir(s chexec.VMSpawn) (string, error) {
	dir := filepath.Dir(s.RootDisk)
	if !filepath.IsAbs(s.RootDisk) || filepath.Clean(s.RootDisk) != s.RootDisk {
		return "", fmt.Errorf("the root disk %q is not a clean absolute path", s.RootDisk)
	}
	for _, p := range append([]string{s.Seed}, s.DataDisks...) {
		if filepath.Clean(p) != p || filepath.Dir(p) != dir {
			return "", fmt.Errorf("%q is not in the binding directory %s", p, dir)
		}
	}
	return dir, nil
}

// Spawn implements chexec.VMM: SPAWN kind VM, with the serial pipe as
// standard output, the VMM log pipe as standard error, the API listener and the
// binding directory (O_RDONLY|O_DIRECTORY). It keeps no descriptor.
func (v *chVMM) Spawn(ctx context.Context, s chexec.VMSpawn) (chexec.Process, error) {
	if s.Serial == nil || s.Log == nil || s.APIListener == nil {
		return chexec.Process{}, errors.New("cloudhypervisor VMM: a spawn needs the serial pipe, the log pipe and the API listener")
	}
	if s.Firmware != profile.CloudHypervisorFirmwarePath && !guard.Off(guard.CHFirmwareProfilePath) {
		return chexec.Process{}, fmt.Errorf("cloudhypervisor VMM: the firmware %q is not the launcher profile's", s.Firmware)
	}
	if s.VCPUs == 0 || s.MemoryMiB == 0 {
		return chexec.Process{}, errors.New("cloudhypervisor VMM: a spawn needs the VM's vCPUs and memory")
	}
	gen, err := v.fence.Generation(ctx)
	if err != nil {
		return chexec.Process{}, err
	}
	dir, err := bindingDir(s)
	if err != nil {
		return chexec.Process{}, fmt.Errorf("cloudhypervisor VMM: %w", err)
	}
	dfd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return chexec.Process{}, fmt.Errorf("cloudhypervisor VMM: open the binding directory: %w", err)
	}
	defer func() { _ = unix.Close(dfd) }()
	if err := v.poolAllowed(dfd); err != nil && !guard.Off(guard.CHSpawnPoolGated) {
		return chexec.Process{}, fmt.Errorf("cloudhypervisor VMM: %w", err)
	}
	// The serial and log write ends are non-blocking (the executor made
	// them so): their numbers are read without (*os.File).Fd, which would
	// put them in blocking mode.
	serial, err := rawFD(s.Serial)
	if err != nil {
		return chexec.Process{}, fmt.Errorf("cloudhypervisor VMM: the serial pipe: %w", err)
	}
	vlog, err := rawFD(s.Log)
	if err != nil {
		return chexec.Process{}, fmt.Errorf("cloudhypervisor VMM: the log pipe: %w", err)
	}
	st, err := v.h.Spawn(ctx, client.SpawnRequest{
		Op: s.OpID, VM: s.VMUID, VMUID: s.UnixUID, Gen: gen,
		Profile: pb.Profile_PROFILE_CLOUD_HYPERVISOR, ProfileVersion: v.version,
		Params: []client.SpawnParam{{Slot: chParamVCPUs, Number: uint64(s.VCPUs)}, {Slot: chParamMemoryMiB, Number: s.MemoryMiB}},
		Stdout: serial, Stderr: vlog,
		Files: []int{int(s.APIListener.Fd()), dfd}, // #nosec G115 -- open descriptors
	})
	if err != nil {
		return chexec.Process{}, fmt.Errorf("spawn the VMM: %w", err)
	}
	// The executor identifies the VMM by (pid, start time) and finds it
	// through the leaf; the pidfd is not kept.
	if st.PidFD >= 0 {
		_ = unix.Close(st.PidFD)
	}
	return chexec.Process{PID: st.PID, StartTime: st.StartTime}, nil
}

// rawFD returns f's descriptor number without changing its mode ((*os.File).Fd
// would make a non-blocking descriptor blocking). It stays valid while f is
// open.
func rawFD(f *os.File) (int, error) {
	rc, err := f.SyscallConn()
	if err != nil {
		return -1, err
	}
	fd := -1
	if err := rc.Control(func(u uintptr) { fd = int(u) }); err != nil { // #nosec G115 -- a descriptor number
		return -1, err
	}
	return fd, nil
}

// poolAllowed checks that the binding directory dfd is on the pool's mount
// and that the spawn gate allows a workload on the pool.
func (v *chVMM) poolAllowed(dfd int) error {
	g := v.gate()
	if g == nil {
		return errors.New("the VM scope's spawn gate is not ready")
	}
	if err := g.SpawnAllowed(v.pool); err != nil {
		return err
	}
	dev, err := g.PoolDevice(v.pool)
	if err != nil {
		return err
	}
	var st unix.Stat_t
	if err := unix.Fstat(dfd, &st); err != nil {
		return fmt.Errorf("stat the binding directory: %w", err)
	}
	if st.Dev != dev {
		return fmt.Errorf("the binding directory is not on pool %q", v.pool)
	}
	return nil
}

// Find implements chexec.VMM. An empty or absent leaf (the fence's own
// read) is not found. A populated leaf is found, with the one process the
// VMM scan lists in it, running as unixUID (the uid the VM claims, which
// the helper bound to the leaf); a VMM start in flight (pid 0), no listed
// process, more than one, a process of another uid, an incomplete scan or
// an overflowed one (even with one match: a second process may be cut off)
// is an error: the answer is unknown, never not found.
func (v *chVMM) Find(ctx context.Context, vmUID string, unixUID uint32) (chexec.Process, bool, error) {
	absent, err := v.fence.Absent(ctx, vmUID)
	if err != nil {
		return chexec.Process{}, false, err
	}
	if absent {
		return chexec.Process{}, false, nil
	}
	// The scan about this VM alone: however many VMs the host runs, they
	// never crowd this one's VMM out of the answer.
	res, err := v.h.ScanVMMFor(ctx, vmUID)
	if err != nil {
		return chexec.Process{}, false, fmt.Errorf("scan the VMMs: %w", err)
	}
	if res.Unknown {
		return chexec.Process{}, false, errors.New("the VMM scan could not complete")
	}
	if (res.Overflow || res.VMMsOverflow) && !guard.Off(guard.CHFindOverflowUnknown) {
		return chexec.Process{}, false, errors.New("the VMM scan overflowed")
	}
	cg := layout.ScopeCgroupPath + "/" + layout.VMsDir + "/" + vmUID
	var got []client.ScanEntry
	for _, e := range res.VMMs {
		if e.Cgroup != cg {
			continue
		}
		if e.PID == 0 && !guard.Off(guard.CHFindPopulatedUnknown) {
			return chexec.Process{}, false, fmt.Errorf("a VMM of VM %s is being started; ask again", vmUID)
		}
		got = append(got, e)
	}
	switch {
	case len(got) == 1 && got[0].UID != unixUID && !guard.Off(guard.CHFindBoundUID):
		return chexec.Process{}, false, fmt.Errorf("the VMM of VM %s runs as uid %d, not the VM's %d", vmUID, got[0].UID, unixUID)
	case len(got) == 1:
		return chexec.Process{PID: got[0].PID, StartTime: got[0].StartTime}, true, nil
	case len(got) > 1:
		return chexec.Process{}, false, fmt.Errorf("the leaf of VM %s holds %d processes", vmUID, len(got))
	case guard.Off(guard.CHFindPopulatedUnknown):
		return chexec.Process{}, false, nil
	case res.Overflow:
		return chexec.Process{}, false, fmt.Errorf("the leaf of VM %s is populated and the VMM scan overflowed", vmUID)
	}
	return chexec.Process{}, false, fmt.Errorf("the leaf of VM %s is populated but the VMM scan lists no process in it", vmUID)
}

// Kill implements chexec.VMM: KILL_LEAF, then the agent's own read of the
// leaf (the real fence); it returns only once the leaf is empty.
func (v *chVMM) Kill(ctx context.Context, vmUID string) error {
	return v.fence.KillAndWait(ctx, vmUID)
}

// Remove implements chexec.VMM: REMOVE_LEAF, which releases the leaf's uid
// binding (an absent leaf is already removed).
func (v *chVMM) Remove(ctx context.Context, vmUID string) error {
	gen, err := v.fence.Generation(ctx)
	if err != nil {
		return err
	}
	if err := v.h.RemoveLeaf(ctx, gen, layout.KindVM, vmUID); err != nil {
		return fmt.Errorf("remove the VM leaf: %w", err)
	}
	return nil
}
