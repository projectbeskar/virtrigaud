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

package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"golang.org/x/sys/unix"

	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/config"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/hostsup/hostsuppb"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/layout"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/role"
	"github.com/projectbeskar/virtrigaud/internal/agent/launcher/profile"
	"github.com/projectbeskar/virtrigaud/internal/agent/launcher/report"
)

// testKVMGID is the kvm group of the tests' configuration.
const testKVMGID = 992

// enableVMs enables VM leaves in a test configuration: four leaves of at
// most 8 GiB and 256 tasks, the kvm group 992.
func enableVMs(c *config.Config) {
	c.VMLeaves = &config.VMLeaves{MaxVMLeaves: 4, MemoryMaxBytes: 8 << 30, PidsMax: 256, HostMemoryBytes: 32 << 30}
	c.KVMGID = testKVMGID
}

// newVMHarness is a spawn harness with VM leaves enabled and a private state
// directory; mod changes the configuration further.
func newVMHarness(t *testing.T, mod func(*config.Config), omod func(*VMMOptions)) (*spawnHarness, string) {
	t.Helper()
	state := t.TempDir()
	h := newSpawnHarnessOpts(t, func(c *config.Config) {
		enableVMs(c)
		if mod != nil {
			mod(c)
		}
	}, func(o *VMMOptions) {
		o.StateDir = state
		fakeVMHost(t, o)
		if omod != nil {
			omod(o)
		}
	})
	return h, state
}

// vmUID is the uid the tests' agent claims for a VM: the i-th uid of the
// range for vm-<letter>, by the name's last letter.
func (h *spawnHarness) vmUID(name string) uint32 {
	return h.cfg.VMUIDs.Base + uint32(name[len(name)-1]) // #nosec G115 -- a test name
}

// createVM creates a VM leaf claiming uid (0: none) and returns its answer.
func (h *spawnHarness) createVM(name string, uid uint32, l *pb.LeafLimits) leafOutcome {
	if l == nil {
		l = &pb.LeafLimits{MemoryMax: 4 << 30, PidsMax: 128, CpuWeight: 200}
	}
	return h.b.createLeaf(h.gen, &pb.CreateLeaf{Kind: pb.LeafKind_LEAF_KIND_VM, Name: name, Limits: l, VmUid: uid})
}

// mustCreateVM creates a VM leaf claiming the VM's test uid and returns it.
func (h *spawnHarness) mustCreateVM(name string) uint32 {
	h.t.Helper()
	o := h.createVM(name, h.vmUID(name), nil)
	expectLeaf(h.t, "create "+name, o, pb.Status_OK, "")
	return o.leaf.GetVmUid()
}

// listener returns a listening AF_UNIX stream socket.
func (h *spawnHarness) listener() int {
	h.t.Helper()
	fd, err := unix.Socket(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		h.t.Fatal(err)
	}
	if err := unix.Bind(fd, &unix.SockaddrUnix{Name: filepath.Join(h.t.TempDir(), "api.sock")}); err != nil {
		h.t.Fatal(err)
	}
	if err := unix.Listen(fd, 4); err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() { _ = unix.Close(fd) })
	return fd
}

// vmFDs opens a VMM spawn's descriptors: stdout and stderr pipes, the API
// listener and the VM's binding directory (read-only) on the pool.
func (h *spawnHarness) vmFDs() []int {
	fds := h.spawnFDs(unix.O_RDONLY)
	_ = unix.Close(fds[2])
	return []int{fds[0], fds[1], h.listener(), h.bindingDir()}
}

// bindingDir opens a directory on the pool, read-only.
func (h *spawnHarness) bindingDir() int {
	h.t.Helper()
	dir, err := os.MkdirTemp(h.pool, "binding-")
	if err != nil {
		h.t.Fatal(err)
	}
	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() { _ = unix.Close(fd) })
	return fd
}

// aclDirFor makes every directory's ACL one search entry for uid (a binding
// directory) and every file's one entry for uid.
func (h *spawnHarness) aclDirFor(uid uint32) {
	h.setACL(func(fd int) ([]byte, error) {
		var st unix.Stat_t
		if err := unix.Fstat(fd, &st); err == nil && st.Mode&unix.S_IFMT == unix.S_IFDIR {
			return aclWith(aclSearch, 0, 0, aclEnt{aclUser, aclSearch, uid}), nil
		}
		return aclBytes(uid), nil
	})
}

// vmReq is the cloud-hypervisor SPAWN of name as uid.
func vmReq(name string, uid uint32, nfds int) *pb.Spawn {
	return &pb.Spawn{
		Kind: pb.LeafKind_LEAF_KIND_VM, Leaf: name, VmUid: uid,
		Profile: pb.Profile_PROFILE_CLOUD_HYPERVISOR, ProfileVersion: 1,
		Params: []*pb.SpawnParam{
			{Slot: 0, Value: &pb.SpawnParam_Number{Number: 2}},
			{Slot: 1, Value: &pb.SpawnParam_Number{Number: 1024}},
		},
		FdCount: uint32(nfds), // #nosec G115 -- a test count
	}
}

// spawnVM creates name's leaf (unless it exists) and spawns its VMM as the
// VM's test uid.
func (h *spawnHarness) spawnVM(name string) (spawnOutcome, uint32) {
	h.t.Helper()
	if _, err := os.Stat(h.vmLeaf(name)); err != nil {
		h.mustCreateVM(name)
	}
	uid := h.vmUID(name)
	h.aclDirFor(uid)
	fds := h.vmFDs()
	return h.b.spawn(context.Background(), h.gen, nil, vmReq(name, uid, len(fds)), fds), uid
}

// vmLeaf is the fake tree's directory of a VM leaf.
func (h *spawnHarness) vmLeaf(name string) string {
	return filepath.Join(h.k.scopePath(), layout.VMsDir, name)
}

// TestVMLeafCreateBindsUID: CREATE_LEAF kind VM makes the leaf with the
// request's limits and binds the claimed uid to the VM, durably; claiming
// it again is the same, a leaf named without a uid answers its binding, and
// another uid for the VM or the VM's uid for another VM is refused.
func TestVMLeafCreateBindsUID(t *testing.T) {
	h, state := newVMHarness(t, nil, nil)
	o := h.createVM("vm-a", 0, nil)
	expectLeaf(t, "create without a uid", o, pb.Status_OK, "")
	if o.leaf.GetVmUid() != 0 || o.leaf.GetCgroupId() == 0 || o.leaf.GetPopulated() {
		t.Fatalf("leaf %+v", o.leaf)
	}
	a := h.vmUID("vm-a")
	o = h.createVM("vm-a", a, nil)
	expectLeaf(t, "create", o, pb.Status_OK, "")
	if o.leaf.GetVmUid() != a {
		t.Fatalf("bound %d, claimed %d", o.leaf.GetVmUid(), a)
	}
	for f, want := range map[string]string{layout.FileMemoryMax: strconv.Itoa(4 << 30), layout.FilePidsMax: "128", layout.FileCPUWeight: "200",
		layout.FileMemorySwapMax: "0"} {
		if got := h.k.read(t, filepath.Join(layout.ScopeUnit, layout.VMsDir, "vm-a", f)); got != want {
			t.Errorf("%s = %s, want %s", f, got, want)
		}
	}
	if again := h.mustCreateVM("vm-a"); again != a {
		t.Fatalf("a second CREATE_LEAF bound %d, the first %d", again, a)
	}
	if o := h.createVM("vm-a", 0, nil); o.leaf.GetVmUid() != a {
		t.Fatalf("CREATE_LEAF without a uid answered %d, the binding is %d", o.leaf.GetVmUid(), a)
	}
	expectLeaf(t, "another uid for the VM", h.createVM("vm-a", a+1, nil), pb.Status_TARGET_MISMATCH, role.ReasonTarget)
	expectLeaf(t, "the uid for another VM", h.createVM("vm-b", a, nil), pb.Status_TARGET_MISMATCH, role.ReasonTarget)
	expectLeaf(t, "a uid outside the range", h.createVM("vm-b", h.cfg.VMUIDs.Base-1, nil), pb.Status_OUT_OF_RANGE, role.ReasonRange)
	expectLeaf(t, "a slot uid", h.createVM("vm-b", h.cfg.SlotUIDs.Base, nil), pb.Status_OUT_OF_RANGE, role.ReasonRange)
	h.mustCreateVM("vm-b")
	raw, err := os.ReadFile(filepath.Join(state, vmUIDFile))
	if err != nil {
		t.Fatal(err)
	}
	var rec vmUIDRecord
	if err := json.Unmarshal(raw, &rec); err != nil || rec.Bindings["vm-a"] != a || len(rec.Bindings) != 2 {
		t.Fatalf("record %s (%v)", raw, err)
	}
}

// TestVMLeafRefusals: VM leaves on a host that does not enable them, names
// outside the grammar, limits above the configured maxima, a CPU weight out
// of range, the leaf cap, a uid run in another VM leaf, and a running VM's
// limits.
func TestVMLeafRefusals(t *testing.T) {
	t.Run("not configured", func(t *testing.T) {
		h := newSpawnHarness(t, nil)
		expectLeaf(t, "create", h.createVM("vm-a", 0, nil), pb.Status_NOT_YET, role.ReasonLeafKindVM)
	})
	h, _ := newVMHarness(t, nil, nil)
	expectLeaf(t, "name", h.createVM("VM_A", 0, nil), pb.Status_BAD_REQUEST, role.ReasonInvalid)
	expectLeaf(t, "memory", h.createVM("vm-a", 0, &pb.LeafLimits{MemoryMax: 9 << 30}), pb.Status_OUT_OF_RANGE, role.ReasonRange)
	expectLeaf(t, "pids", h.createVM("vm-a", 0, &pb.LeafLimits{PidsMax: 257}), pb.Status_OUT_OF_RANGE, role.ReasonRange)
	expectLeaf(t, "weight", h.createVM("vm-a", 0, &pb.LeafLimits{CpuWeight: 10001}), pb.Status_OUT_OF_RANGE, role.ReasonRange)
	for i := 0; i < 4; i++ {
		h.mustCreateVM(fmt.Sprintf("vm-%d", i))
	}
	expectLeaf(t, "binding cap", h.createVM("vm-9", h.vmUID("vm-9"), nil), pb.Status_OUT_OF_RANGE, role.ReasonLeafCount)
	expectLeaf(t, "leaf cap", h.createVM("vm-8", 0, nil), pb.Status_OUT_OF_RANGE, role.ReasonLeafCount)
	t.Run("uid run in another VM leaf", func(t *testing.T) {
		h, _ := newVMHarness(t, nil, nil)
		// A process runs as vm-a's uid in a VM leaf whose binding is lost.
		h.placeVMProcess("ghost", 61000, h.vmUID("vm-a"))
		expectLeaf(t, "claim", h.createVM("vm-a", h.vmUID("vm-a"), nil), pb.Status_TARGET_MISMATCH, role.ReasonTarget)
	})
	t.Run("running VM", func(t *testing.T) {
		h, _ := newVMHarness(t, nil, nil)
		o, _ := h.spawnVM("vm-a")
		expectSpawn(t, "spawn", o, pb.Status_OK, "")
		expectLeaf(t, "create over a running VM", h.createVM("vm-a", 0, &pb.LeafLimits{MemoryMax: 1 << 30}), pb.Status_LEAF_BUSY, role.ReasonLeafPopulated)
		if got := h.k.read(t, filepath.Join(layout.ScopeUnit, layout.VMsDir, "vm-a", layout.FileMemoryMax)); got != strconv.Itoa(4<<30) {
			t.Fatalf("a running VM's memory.max was rewritten to %s", got)
		}
	})
}

// placeVMProcess puts a process of uid into the VM leaf name (made if
// absent), with its /proc entry.
func (h *spawnHarness) placeVMProcess(name string, pid int, uid uint32) {
	h.t.Helper()
	dir := h.vmLeaf(name)
	if _, err := os.Stat(dir); err != nil {
		if err := os.Mkdir(dir, 0o755); err != nil {
			h.t.Fatal(err)
		}
		h.k.initDir(dir)
	}
	h.k.place(dir, pid)
	st := &procState{uid: fmt.Sprint(uid), gid: fmt.Sprint(uid), caps: map[string]string{}, nnp: "1", seccomp: "2",
		filters: "3", cgroup: layout.ScopeCgroupPath + "/" + layout.VMsDir + "/" + name, startTime: 555, limits: map[string][2]string{}}
	for _, f := range capFields {
		st.caps[f] = "0000000000000000"
	}
	h.l.writeProc(pid, st)
}

// TestVMUIDSurvivesRestart: a restarted helper (a new backend on the same
// state directory) keeps every binding and never binds a bound uid to
// another VM; nor a uid a process in a VM leaf runs as.
func TestVMUIDSurvivesRestart(t *testing.T) {
	h, state := newVMHarness(t, nil, nil)
	a := h.mustCreateVM("vm-a")
	h.placeVMProcess("ghost", 61001, h.vmUID("vm-c"))
	b2 := newVMMBackend(h.b.o, h.cfg)
	if b2.o.StateDir != state {
		t.Fatal("the restarted backend reads another state directory")
	}
	uid, ok, err := b2.vmUIDs.lookup("vm-a")
	if err != nil || !ok || uid != a {
		t.Fatalf("after a restart vm-a is %d %v (%v), was %d", uid, ok, err, a)
	}
	h.b = b2
	expectLeaf(t, "vm-a's uid for vm-b", h.createVM("vm-b", a, nil), pb.Status_TARGET_MISMATCH, role.ReasonTarget)
	expectLeaf(t, "the ghost's uid for vm-c", h.createVM("vm-c", h.vmUID("vm-c"), nil), pb.Status_TARGET_MISMATCH, role.ReasonTarget)
	h.mustCreateVM("vm-b")
}

// TestVMUIDPersistFirst: a binding whose record cannot be written is
// refused and binds nothing; the leaf is not made; a spawn that would bind
// the uid is refused before anything starts.
func TestVMUIDPersistFirst(t *testing.T) {
	h, _ := newVMHarness(t, nil, nil)
	h.b.vmUIDs.write = func(string, []byte) error { return errFake }
	expectLeaf(t, "create", h.createVM("vm-a", h.vmUID("vm-a"), nil), pb.Status_INTERNAL, role.ReasonInternal)
	if _, ok, _ := h.b.vmUIDs.lookup("vm-a"); ok {
		t.Fatal("a failed write left a binding")
	}
	if _, err := os.Stat(h.vmLeaf("vm-a")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the leaf was made (%v)", err)
	}
	h.b.vmUIDs.write = writeDurable
	expectLeaf(t, "create without a uid", h.createVM("vm-a", 0, nil), pb.Status_OK, "")
	h.b.vmUIDs.write = func(string, []byte) error { return errFake }
	o, _ := h.spawnVM("vm-a")
	expectSpawn(t, "spawn", o, pb.Status_INTERNAL, role.ReasonInternal)
	if h.l.starts() != 0 {
		t.Fatal("started without a binding")
	}
}

// TestVMUIDRecordStrict: a record with a binding outside the VM range, a uid
// bound twice, a name outside the grammar or an unknown field is refused
// whole, and every VM verb fails on it.
func TestVMUIDRecordStrict(t *testing.T) {
	base := testConfig(t, nil).VMUIDs.Base
	for name, rec := range map[string]string{
		"outside the range": fmt.Sprintf(`{"version":1,"bindings":{"vm-a":%d},"released":{},"clock":0}`, base-1),
		"bound twice":       fmt.Sprintf(`{"version":1,"bindings":{"vm-a":%d,"vm-b":%d},"released":{},"clock":0}`, base, base),
		"bad name":          fmt.Sprintf(`{"version":1,"bindings":{"VM/A":%d},"released":{},"clock":0}`, base),
		"unknown field":     `{"version":1,"bindings":{},"released":{},"clock":0,"extra":1}`,
		"version":           `{"version":3,"bindings":{}}`,
		"v2 release order":  fmt.Sprintf(`{"version":2,"bindings":{},"released":{"%d":1},"clock":1}`, base),
	} {
		t.Run(name, func(t *testing.T) {
			h, state := newVMHarness(t, nil, nil)
			if err := os.WriteFile(filepath.Join(state, vmUIDFile), []byte(rec), 0o600); err != nil {
				t.Fatal(err)
			}
			h.b = newVMMBackend(h.b.o, h.cfg)
			expectLeaf(t, "create", h.createVM("vm-c", h.vmUID("vm-c"), nil), pb.Status_INTERNAL, role.ReasonInternal)
		})
	}
}

// TestVMUIDReleasedOnRemove: removing a VM leaf (or finding it absent)
// releases its uid, durably, and another VM may then claim it.
func TestVMUIDReleasedOnRemove(t *testing.T) {
	h, _ := newVMHarness(t, nil, nil)
	a := h.mustCreateVM("vm-a")
	expectLeaf(t, "remove", h.b.removeLeaf(h.gen, &pb.RemoveLeaf{Kind: pb.LeafKind_LEAF_KIND_VM, Name: "vm-a"}), pb.Status_OK, "")
	if _, ok, _ := h.b.vmUIDs.lookup("vm-a"); ok {
		t.Fatal("the removed VM keeps its uid")
	}
	expectLeaf(t, "the released uid for vm-b", h.createVM("vm-b", a, nil), pb.Status_OK, "")
	expectLeaf(t, "remove absent", h.b.removeLeaf(h.gen, &pb.RemoveLeaf{Kind: pb.LeafKind_LEAF_KIND_VM, Name: "vm-z"}), pb.Status_OK, "")
	h.b.vmUIDs.write = func(string, []byte) error { return errFake }
	expectLeaf(t, "remove, record not written", h.b.removeLeaf(h.gen, &pb.RemoveLeaf{Kind: pb.LeafKind_LEAF_KIND_VM, Name: "vm-b"}),
		pb.Status_INTERNAL, role.ReasonInternal)
	if _, ok, _ := h.b.vmUIDs.lookup("vm-b"); !ok {
		t.Fatal("a release that was not written dropped the binding")
	}
}

// TestVMSpawnStarts: SPAWN kind VM starts the cloud-hypervisor profile in
// the VM's leaf as its bound uid with the kvm group, answers its pid, start
// time, uid and pidfd, and the helper forgets the VMM once it exited.
func TestVMSpawnStarts(t *testing.T) {
	h, _ := newVMHarness(t, nil, nil)
	o, uid := h.spawnVM("vm-a")
	expectSpawn(t, "spawn", o, pb.Status_OK, "")
	st := o.started
	if st.GetVmUid() != uid || st.GetSlotUid() != 0 || st.GetPid() == 0 || st.GetStartTime() != 777 || o.pidfd < 0 {
		t.Fatalf("started %+v pidfd %d", st, o.pidfd)
	}
	_ = unix.Close(o.pidfd)
	spec := h.l.lastSpec()
	ids := strconv.FormatUint(uint64(uid), 10)
	for k, want := range map[string]string{"profile": "cloud-hypervisor", "uid": ids, "gid": ids, "sgid": strconv.Itoa(testKVMGID),
		"p-vcpus": "2", "p-memory-mib": "1024"} {
		if got := argValue(spec.argv, k); got != want {
			t.Errorf("--%s=%q, want %q", k, got, want)
		}
	}
	pid := int(st.GetPid())
	if h.k.where(pid) != h.vmLeaf("vm-a") {
		t.Fatalf("the VMM runs in %q", h.k.where(pid))
	}
	if h.b.vms.live("vm-a") == nil {
		t.Fatal("the helper does not know the VMM runs")
	}
	h.l.exitChild(pid, &pb.WaitResult{Exited: true})
	waitFor(t, "the VMM reaped and forgotten", func() bool { return h.l.child(pid).wasReaped() && h.b.vms.live("vm-a") == nil })
}

// TestVMSpawnBindsUID: a spawn into a leaf made without a uid binds the
// claimed uid (durably); a later spawn with another uid is refused.
func TestVMSpawnBindsUID(t *testing.T) {
	h, _ := newVMHarness(t, nil, nil)
	expectLeaf(t, "create", h.createVM("vm-a", 0, nil), pb.Status_OK, "")
	o, uid := h.spawnVM("vm-a")
	expectSpawn(t, "spawn", o, pb.Status_OK, "")
	_ = unix.Close(o.pidfd)
	if got, ok, _ := newVMMBackend(h.b.o, h.cfg).vmUIDs.lookup("vm-a"); !ok || got != uid {
		t.Fatalf("binding %d %v, want %d", got, ok, uid)
	}
	h.l.exitChild(int(o.started.GetPid()), &pb.WaitResult{Exited: true})
	waitFor(t, "the VMM forgotten", func() bool { return h.b.vms.live("vm-a") == nil })
	h.aclDirFor(uid + 1)
	fds := h.vmFDs()
	other := h.b.spawn(context.Background(), h.gen, nil, vmReq("vm-a", uid+1, len(fds)), fds)
	expectSpawn(t, "another uid", other, pb.Status_TARGET_MISMATCH, role.ReasonTarget)
	if h.l.starts() != 1 {
		t.Fatalf("%d starts", h.l.starts())
	}
}

// TestVMSpawnSerialPipe: a VMM's serial console and log are pipes the agent
// drains: its standard input is /dev/null and its standard output the
// agent's pipe itself; a regular file (append-only or not) is refused, so
// no VMM output can fill a file system.
func TestVMSpawnSerialPipe(t *testing.T) {
	file := func(h *spawnHarness, flags int) int {
		fd, err := unix.Open(filepath.Join(h.t.TempDir(), "serial.log"), flags|unix.O_CREAT|unix.O_CLOEXEC, 0o600)
		if err != nil {
			h.t.Fatal(err)
		}
		h.t.Cleanup(func() { _ = unix.Close(fd) })
		return fd
	}
	h, _ := newVMHarness(t, nil, nil)
	uid := h.mustCreateVM("vm-a")
	h.aclDirFor(uid)
	fds := h.vmFDs()
	o := h.b.spawn(context.Background(), h.gen, nil, vmReq("vm-a", uid, len(fds)), fds)
	expectSpawn(t, "serial pipe", o, pb.Status_OK, "")
	_ = unix.Close(o.pidfd)
	in, out := h.l.stdin, h.l.stdout
	var serial, null unix.Stat_t
	if err := unix.Stat("/dev/null", &null); err != nil {
		t.Fatal(err)
	}
	if in.Rdev != null.Rdev || in.Mode&unix.S_IFMT != unix.S_IFCHR {
		t.Fatalf("standard input is %v/%#x, not /dev/null", in.Rdev, in.Mode)
	}
	if err := unix.Fstat(fds[0], &serial); err != nil {
		t.Fatal(err)
	}
	if out.Ino != serial.Ino || out.Dev != serial.Dev || out.Mode&unix.S_IFMT != unix.S_IFIFO {
		t.Fatal("standard output is not the agent's serial pipe")
	}
	for name, flags := range map[string][2]int{
		"append-only serial file": {0, unix.O_WRONLY | unix.O_APPEND},
		"serial file":             {0, unix.O_WRONLY},
		"log file":                {1, unix.O_WRONLY},
	} {
		h2, _ := newVMHarness(t, nil, nil)
		uid := h2.mustCreateVM("vm-a")
		h2.aclDirFor(uid)
		fds := h2.vmFDs()
		fds[flags[0]] = file(h2, flags[1])
		expectSpawn(t, name, h2.b.spawn(context.Background(), h2.gen, nil, vmReq("vm-a", uid, len(fds)), fds),
			pb.Status_BAD_REQUEST, role.ReasonFDMap)
		if h2.l.starts() != 0 {
			t.Fatalf("%s: started", name)
		}
	}
}

// TestVMSpawnOneVMMPerVM: a second SPAWN of a running VM is refused, by its
// populated leaf and, when the VMM left its leaf, by the helper's own
// record of it.
func TestVMSpawnOneVMMPerVM(t *testing.T) {
	h, _ := newVMHarness(t, nil, nil)
	o, _ := h.spawnVM("vm-a")
	expectSpawn(t, "first", o, pb.Status_OK, "")
	again, _ := h.spawnVM("vm-a")
	expectSpawn(t, "second", again, pb.Status_LEAF_BUSY, role.ReasonLeafPopulated)
	// The VMM leaves its leaf (but runs): the record still refuses.
	h.k.exit(int(o.started.GetPid()))
	escaped, _ := h.spawnVM("vm-a")
	expectSpawn(t, "after the VMM left its leaf", escaped, pb.Status_LEAF_BUSY, role.ReasonLeafPopulated)
	if h.l.starts() != 1 {
		t.Fatalf("%d starts", h.l.starts())
	}
}

// TestVMSpawnRefusals: everything a VMM spawn refuses before or instead of a
// start.
func TestVMSpawnRefusals(t *testing.T) {
	type tc struct {
		name   string
		setup  func(h *spawnHarness, uid uint32)
		req    func(sp *pb.Spawn, uid uint32)
		fds    func(h *spawnHarness, fds []int) []int
		status pb.Status
		reason string
	}
	cases := []tc{
		{name: "another uid", setup: func(h *spawnHarness, uid uint32) { h.aclDirFor(uid + 1) },
			req: func(sp *pb.Spawn, uid uint32) { sp.VmUid = uid + 1 }, status: pb.Status_TARGET_MISMATCH, reason: role.ReasonTarget},
		{name: "another VM's uid", setup: func(h *spawnHarness, uid uint32) {
			expectLeaf(h.t, "vm-b", h.createVM("vm-b", uid+7, nil), pb.Status_OK, "")
			if err := os.RemoveAll(h.vmLeaf("vm-a")); err != nil {
				h.t.Fatal(err)
			}
		}, req: func(sp *pb.Spawn, uid uint32) { sp.Leaf, sp.VmUid = "vm-b", uid }, status: pb.Status_TARGET_MISMATCH, reason: role.ReasonTarget},
		{name: "no uid", req: func(sp *pb.Spawn, uid uint32) { sp.VmUid = 0 }, status: pb.Status_OUT_OF_RANGE, reason: role.ReasonRange},
		{name: "slot uid", req: func(sp *pb.Spawn, uid uint32) { sp.VmUid = 3000000 }, status: pb.Status_OUT_OF_RANGE, reason: role.ReasonRange},
		{name: "no leaf made", req: func(sp *pb.Spawn, uid uint32) { sp.Leaf = "vm-other" }, status: pb.Status_LEAF_UNKNOWN, reason: role.ReasonLeafMissing},
		{name: "leaf gone", setup: func(h *spawnHarness, uid uint32) {
			if err := os.RemoveAll(h.vmLeaf("vm-a")); err != nil {
				h.t.Fatal(err)
			}
		}, status: pb.Status_LEAF_UNKNOWN, reason: role.ReasonLeafMissing},
		{name: "slot profile", req: func(sp *pb.Spawn, uid uint32) {
			sp.Profile, sp.Params = pb.Profile_PROFILE_SELFTEST, spawnReq(testOpID(1), nil, 0).Params
		}, status: pb.Status_BAD_REQUEST, reason: role.ReasonInvalid},
		{name: "reservation", req: func(sp *pb.Spawn, uid uint32) { sp.ReservationId = make([]byte, 16) }, status: pb.Status_BAD_REQUEST, reason: role.ReasonInvalid},
		{name: "limits", req: func(sp *pb.Spawn, uid uint32) { sp.Limits = &pb.SpawnLimits{MemoryMax: 1 << 30} }, status: pb.Status_BAD_REQUEST, reason: role.ReasonInvalid},
		{name: "rlimits", req: func(sp *pb.Spawn, uid uint32) { sp.Limits = &pb.SpawnLimits{RlimitAs: 1 << 30} }, status: pb.Status_BAD_REQUEST, reason: role.ReasonInvalid},
		{name: "vcpus out of range", req: func(sp *pb.Spawn, uid uint32) { sp.Params[0].Value = &pb.SpawnParam_Number{Number: 0} }, status: pb.Status_BAD_REQUEST, reason: role.ReasonInvalid},
		{name: "memory out of range", req: func(sp *pb.Spawn, uid uint32) {
			sp.Params[1].Value = &pb.SpawnParam_Number{Number: profile.MaxMemoryMiB + 1}
		}, status: pb.Status_BAD_REQUEST, reason: role.ReasonInvalid},
		{name: "missing parameter", req: func(sp *pb.Spawn, uid uint32) { sp.Params = sp.Params[:1] }, status: pb.Status_BAD_REQUEST, reason: role.ReasonInvalid},
		{name: "profile version", req: func(sp *pb.Spawn, uid uint32) { sp.ProfileVersion = 2 }, status: pb.Status_BAD_REQUEST, reason: role.ReasonInvalid},
		{name: "missing descriptor", fds: func(h *spawnHarness, fds []int) []int { return fds[:3] }, status: pb.Status_BAD_REQUEST, reason: role.ReasonFDMap},
		{name: "fd_count", req: func(sp *pb.Spawn, uid uint32) { sp.FdCount = 3 }, status: pb.Status_BAD_REQUEST, reason: role.ReasonFDMap},
		{name: "regular file as the API socket", fds: func(h *spawnHarness, fds []int) []int {
			fds[2] = h.spawnFDs(unix.O_RDWR)[2]
			return fds
		}, status: pb.Status_BAD_REQUEST, reason: role.ReasonFDMap},
		{name: "connected socket as the API socket", fds: func(h *spawnHarness, fds []int) []int {
			p, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
			if err != nil {
				h.t.Fatal(err)
			}
			h.t.Cleanup(func() { _ = unix.Close(p[0]); _ = unix.Close(p[1]) })
			fds[2] = p[0]
			return fds
		}, status: pb.Status_BAD_REQUEST, reason: role.ReasonFDMap},
		{name: "datagram socket as the API socket", fds: func(h *spawnHarness, fds []int) []int {
			fd, err := unix.Socket(unix.AF_UNIX, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
			if err != nil {
				h.t.Fatal(err)
			}
			h.t.Cleanup(func() { _ = unix.Close(fd) })
			fds[2] = fd
			return fds
		}, status: pb.Status_BAD_REQUEST, reason: role.ReasonFDMap},
		{name: "regular file as the binding directory", fds: func(h *spawnHarness, fds []int) []int {
			fds[3] = h.spawnFDs(unix.O_RDONLY)[2]
			return fds
		}, status: pb.Status_BAD_REQUEST, reason: role.ReasonFDMap},
		{name: "binding directory searchable by a slot uid", setup: func(h *spawnHarness, uid uint32) { h.aclDirFor(h.cfg.SlotUIDs.Base) },
			status: pb.Status_TARGET_MISMATCH, reason: role.ReasonSlotACL},
		{name: "binding directory listable by the VM uid", setup: func(h *spawnHarness, uid uint32) {
			h.setACL(func(int) ([]byte, error) {
				return aclWith(aclRead|aclSearch, 0, 0, aclEnt{aclUser, aclRead | aclSearch, uid}), nil
			})
		}, status: pb.Status_TARGET_MISMATCH, reason: role.ReasonSlotACL},
		{name: "binding directory searchable by others", setup: func(h *spawnHarness, uid uint32) {
			h.setACL(func(int) ([]byte, error) {
				return aclWith(aclSearch, 0, aclSearch, aclEnt{aclUser, aclSearch, uid}), nil
			})
		}, status: pb.Status_TARGET_MISMATCH, reason: role.ReasonSlotACL},
		{name: "binding directory searchable by two uids", setup: func(h *spawnHarness, uid uint32) {
			h.setACL(func(int) ([]byte, error) {
				return aclWith(aclSearch, 0, 0, aclEnt{aclUser, aclSearch, uid}, aclEnt{aclUser, aclSearch, uid + 1}), nil
			})
		}, status: pb.Status_TARGET_MISMATCH, reason: role.ReasonSlotACL},
		{name: "launcher digest", setup: func(h *spawnHarness, uid uint32) { h.launcherErr = errFake },
			status: pb.Status_LAUNCHER_UNVERIFIED, reason: role.ReasonLauncherDigest},
		{name: "helper changed", setup: func(h *spawnHarness, uid uint32) { h.self.set(true) },
			status: pb.Status_LAUNCHER_UNVERIFIED, reason: role.ReasonHelperChanged},
		{name: "draining", setup: func(h *spawnHarness, uid uint32) { h.b.startDrain() }, status: pb.Status_BUSY, reason: role.ReasonDraining},
		{name: "scope generation", setup: func(h *spawnHarness, uid uint32) { h.gen++ }, status: pb.Status_SCOPE_GENERATION, reason: role.ReasonGeneration},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h, _ := newVMHarness(t, nil, nil)
			uid := h.mustCreateVM("vm-a")
			h.aclDirFor(uid)
			if c.setup != nil {
				c.setup(h, uid)
			}
			fds := h.vmFDs()
			if c.fds != nil {
				fds = c.fds(h, fds)
			}
			sp := vmReq("vm-a", uid, len(fds))
			if c.req != nil {
				c.req(sp, uid)
			}
			o := h.b.spawn(context.Background(), h.gen, nil, sp, fds)
			expectSpawn(t, c.name, o, c.status, c.reason)
			if h.l.starts() != 0 {
				t.Fatalf("%d starts", h.l.starts())
			}
		})
	}
	t.Run("not configured", func(t *testing.T) {
		h := newSpawnHarness(t, nil)
		fds := h.vmFDs()
		expectSpawn(t, "spawn", h.b.spawn(context.Background(), h.gen, nil, vmReq("vm-a", h.cfg.VMUIDs.Base, len(fds)), fds),
			pb.Status_NOT_YET, role.ReasonLeafKindVM)
	})
	t.Run("VMM profile in a helper leaf", func(t *testing.T) {
		h, _ := newVMHarness(t, nil, nil)
		op := testOpID(3)
		info := h.reserve(op)
		h.aclFor(info.GetSlotUid())
		fds := h.vmFDs()
		sp := vmReq("", 0, len(fds))
		sp.Kind, sp.Leaf, sp.ReservationId = pb.LeafKind_LEAF_KIND_HELPER, hexName(op), info.GetReservationId()
		expectSpawn(t, "spawn", h.b.spawn(context.Background(), h.gen, op, sp, fds), pb.Status_BAD_REQUEST, role.ReasonInvalid)
		if h.l.starts() != 0 {
			t.Fatal("started")
		}
	})
}

func hexName(op []byte) string {
	n, _ := layout.HelperLeafName(op)
	return n
}

// TestVMSpawnReadiness: a VMM whose report or /proc does not show the kvm
// group, the profile's asset, the VM's uid or its leaf is killed and
// refused.
func TestVMSpawnReadiness(t *testing.T) {
	for name, mod := range map[string]func(h *spawnHarness, uid uint32){
		"report without the group": func(h *spawnHarness, uid uint32) {
			r := readyRecordFor(h.t, fakeProfile(h.t, "cloud-hypervisor"), uid, "")
			h.l.records = [][]byte{encodeRecord(r)}
		},
		"report with another group": func(h *spawnHarness, uid uint32) {
			r := readyRecordFor(h.t, fakeProfile(h.t, "cloud-hypervisor"), uid, "27")
			h.l.records = [][]byte{encodeRecord(r)}
		},
		"report without the asset": func(h *spawnHarness, uid uint32) {
			r := readyRecordFor(h.t, fakeProfile(h.t, "cloud-hypervisor"), uid, strconv.Itoa(testKVMGID))
			r.NAssets = 0
			h.l.records = [][]byte{encodeRecord(r)}
		},
		"report of the test build": func(h *spawnHarness, uid uint32) {
			r := readyRecordFor(h.t, fakeProfile(h.t, "cloud-hypervisor"), uid, strconv.Itoa(testKVMGID))
			r.Flags = report.FlagTestBuild
			h.l.records = [][]byte{encodeRecord(r)}
		},
		"report of Landlock ABI 2": func(h *spawnHarness, uid uint32) {
			r := readyRecordFor(h.t, fakeProfile(h.t, "cloud-hypervisor"), uid, strconv.Itoa(testKVMGID))
			r.LandlockABI = 2
			h.l.records = [][]byte{encodeRecord(r)}
		},
		"report without Landlock": func(h *spawnHarness, uid uint32) {
			r := readyRecordFor(h.t, fakeProfile(h.t, "cloud-hypervisor"), uid, strconv.Itoa(testKVMGID))
			r.LandlockABI = 0
			h.l.records = [][]byte{encodeRecord(r)}
		},
		"another group in /proc": func(h *spawnHarness, uid uint32) { h.l.state = func(st *procState) { st.groups = "27" } },
		"two groups in /proc": func(h *spawnHarness, uid uint32) {
			h.l.state = func(st *procState) { st.groups = strconv.Itoa(testKVMGID) + " 27" }
		},
		"no group in /proc": func(h *spawnHarness, uid uint32) { h.l.state = func(st *procState) { st.groups = "" } },
		"another leaf":      func(h *spawnHarness, uid uint32) { h.l.state = func(st *procState) { st.cgroup += "x" } },
		"a capability": func(h *spawnHarness, uid uint32) {
			h.l.state = func(st *procState) { st.caps["CapEff:"] = "0000000000000400" }
		},
		"another address cap": func(h *spawnHarness, uid uint32) {
			h.l.state = func(st *procState) { st.limits[limitNames[profile.RlimitAS]] = [2]string{"1", "1"} }
		},
		"exited at once": func(h *spawnHarness, uid uint32) {
			h.l.exitAtStart = &pb.WaitResult{Exited: true, ExitCode: 1}
		},
	} {
		t.Run(name, func(t *testing.T) {
			h, _ := newVMHarness(t, nil, nil)
			uid := h.mustCreateVM("vm-a")
			mod(h, uid)
			o, _ := h.spawnVM("vm-a")
			expectSpawn(t, name, o, pb.Status_READINESS_FAILED, role.ReasonReadiness)
			if h.b.vms.live("vm-a") != nil {
				t.Fatal("a refused VMM is recorded as running")
			}
			waitFor(t, "the refused VMM reaped", func() bool {
				c := h.l.child(40001)
				return c != nil && c.wasReaped()
			})
		})
	}
}

// TestVMSpawnRefusedUnsignalled: a refused VMM runs under the VM's uid,
// which the helper (no CAP_KILL) may not signal through its pidfd (EPERM):
// the VM leaf's cgroup.kill, which needs no capability, still kills it, and
// it is reaped.
func TestVMSpawnRefusedUnsignalled(t *testing.T) {
	h, _ := newVMHarness(t, nil, nil)
	h.mustCreateVM("vm-a")
	h.l.killErr = unix.EPERM
	h.l.state = func(st *procState) { st.groups = "" }
	o, _ := h.spawnVM("vm-a")
	expectSpawn(t, "refused", o, pb.Status_READINESS_FAILED, role.ReasonReadiness)
	c := h.l.child(40001)
	if c == nil || c.wasKilled() {
		t.Fatal("the pidfd kill was not refused")
	}
	if !slices.Contains(h.k.killed, 40001) {
		t.Fatalf("the leaf's cgroup.kill did not end the VMM: killed %v", h.k.killed)
	}
	waitFor(t, "the refused VMM reaped", func() bool { return c.wasReaped() })
	if h.b.vms.live("vm-a") != nil {
		t.Fatal("a refused VMM is recorded as running")
	}
}

// TestVMKillAndRemove: KILL_LEAF of a VM kills its VMM, which the helper
// reaps and forgets; REMOVE_LEAF is refused while the VMM runs and releases
// the uid once the leaf is removed.
func TestVMKillAndRemove(t *testing.T) {
	h, _ := newVMHarness(t, nil, nil)
	o, _ := h.spawnVM("vm-a")
	expectSpawn(t, "spawn", o, pb.Status_OK, "")
	pid := int(o.started.GetPid())
	expectLeaf(t, "remove while running", h.b.removeLeaf(h.gen, &pb.RemoveLeaf{Kind: pb.LeafKind_LEAF_KIND_VM, Name: "vm-a"}),
		pb.Status_LEAF_BUSY, role.ReasonLeafPopulated)
	k := h.b.killLeaf(context.Background(), h.gen, &pb.KillLeaf{Kind: pb.LeafKind_LEAF_KIND_VM, Name: "vm-a"})
	expectLeaf(t, "kill", k, pb.Status_OK, "")
	if k.leaf.GetPopulated() || !slices.Contains(h.k.killed, pid) {
		t.Fatalf("after the kill: %+v, killed %v", k.leaf, h.k.killed)
	}
	waitFor(t, "the VMM forgotten", func() bool { return h.b.vms.live("vm-a") == nil })
	expectLeaf(t, "remove", h.b.removeLeaf(h.gen, &pb.RemoveLeaf{Kind: pb.LeafKind_LEAF_KIND_VM, Name: "vm-a"}), pb.Status_OK, "")
	if _, ok, _ := h.b.vmUIDs.lookup("vm-a"); ok {
		t.Fatal("the uid outlived the leaf")
	}
}

// TestVMKillSerialisedWithSpawn: a KILL_LEAF of a VM that arrives while its
// VMM is being started waits for the start and kills the new VMM: it never
// answers that the leaf is empty while a start can still populate it.
func TestVMKillSerialisedWithSpawn(t *testing.T) {
	h, _ := newVMHarness(t, nil, nil)
	uid := h.mustCreateVM("vm-a")
	h.aclDirFor(uid)
	arrived, release := make(chan struct{}), make(chan struct{})
	h.l.arrive = func() {
		close(arrived)
		<-release
	}
	fds := h.vmFDs()
	spawned := make(chan spawnOutcome, 1)
	go func() { spawned <- h.b.spawn(context.Background(), h.gen, nil, vmReq("vm-a", uid, len(fds)), fds) }()
	<-arrived
	killed := make(chan leafOutcome, 1)
	go func() {
		killed <- h.b.killLeaf(context.Background(), h.gen, &pb.KillLeaf{Kind: pb.LeafKind_LEAF_KIND_VM, Name: "vm-a"})
	}()
	select {
	case k := <-killed:
		t.Fatalf("the kill answered %s while the start was in flight", k.status)
	case <-time.After(300 * time.Millisecond):
	}
	close(release)
	o := <-spawned
	k := <-killed
	expectLeaf(t, "kill", k, pb.Status_OK, "")
	if o.status == pb.Status_OK {
		_ = unix.Close(o.pidfd)
	}
	if len(h.k.readProcs(h.vmLeaf("vm-a"))) != 0 {
		t.Fatal("a VMM runs in the leaf after the kill answered")
	}
}

// TestVMAdoptionAfterRestart: a restarted helper adopts the VMM a previous
// helper process started (found in its leaf, its start time checked),
// refuses a second VMM for the VM even when the leaf reads empty, and
// forgets it when it exits.
func TestVMAdoptionAfterRestart(t *testing.T) {
	h, _ := newVMHarness(t, nil, nil)
	o, _ := h.spawnVM("vm-a")
	expectSpawn(t, "spawn", o, pb.Status_OK, "")
	_ = unix.Close(o.pidfd)
	pid := int(o.started.GetPid())
	efd, err := unix.Eventfd(0, unix.EFD_CLOEXEC|unix.EFD_NONBLOCK)
	if err != nil {
		t.Fatal(err)
	}
	opts := h.b.o
	var watched []int
	opts.watchPidfd = func(p int) (*os.File, error) {
		watched = append(watched, p)
		d, err := unix.FcntlInt(uintptr(efd), unix.F_DUPFD_CLOEXEC, 0)
		if err != nil {
			return nil, err
		}
		return os.NewFile(uintptr(d), "pidfd"), nil
	}
	defer func() { _ = unix.Close(efd) }()
	b2 := newVMMBackend(opts, h.cfg)
	b2.self = h.self
	r := b2.vms.live("vm-a")
	if r == nil || r.pid != pid || !r.adopted || len(watched) != 1 {
		t.Fatalf("adopted %+v, watched %v", r, watched)
	}
	h.b = b2
	h.k.exit(pid) // the leaf reads empty; the adopted VMM still runs
	again, _ := h.spawnVM("vm-a")
	expectSpawn(t, "spawn over an adopted VMM", again, pb.Status_LEAF_BUSY, role.ReasonLeafPopulated)
	if _, err := unix.Write(efd, []byte{1, 0, 0, 0, 0, 0, 0, 0}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the adopted VMM forgotten", func() bool { return b2.vms.live("vm-a") == nil })
	t.Run("start time changed", func(t *testing.T) {
		h, _ := newVMHarness(t, nil, nil)
		uid := h.mustCreateVM("vm-b")
		h.placeVMProcess("vm-b", 62000, uid)
		opts := h.b.o
		opts.watchPidfd = func(p int) (*os.File, error) {
			// The process changed between the read and the pidfd (it is
			// otherwise the same: the VM's uid, the VM's leaf).
			st := &procState{uid: fmt.Sprint(uid), gid: "1", caps: map[string]string{},
				cgroup: layout.ScopeCgroupPath + "/" + layout.VMsDir + "/vm-b", startTime: 556, limits: map[string][2]string{}}
			h.l.writeProc(p, st)
			d, _ := unix.Eventfd(0, unix.EFD_CLOEXEC|unix.EFD_NONBLOCK)
			return os.NewFile(uintptr(d), "pidfd"), nil
		}
		if r := newVMMBackend(opts, h.cfg).vms.live("vm-b"); r != nil {
			t.Fatalf("adopted a process whose start time changed: %+v", r)
		}
	})
	t.Run("not a VM uid", func(t *testing.T) {
		h, _ := newVMHarness(t, nil, nil)
		h.placeVMProcess("vm-c", 62001, h.cfg.SlotUIDs.Base)
		if r := newVMMBackend(h.b.o, h.cfg).vms.live("vm-c"); r != nil {
			t.Fatalf("adopted a slot uid's process: %+v", r)
		}
	})
	t.Run("bound and in its leaf", func(t *testing.T) {
		h, _ := newVMHarness(t, nil, nil)
		uid := h.mustCreateVM("vm-b")
		h.placeVMProcess("vm-b", 62002, uid)
		opts := h.b.o
		opts.watchPidfd = eventPidfd
		if r := newVMMBackend(opts, h.cfg).vms.live("vm-b"); r == nil || r.uid != uid {
			t.Fatalf("did not adopt the VM's own VMM: %+v", r)
		}
	})
	t.Run("another VM uid than the binding", func(t *testing.T) {
		h, _ := newVMHarness(t, nil, nil)
		uid := h.mustCreateVM("vm-b")
		h.placeVMProcess("vm-b", 62003, uid+1)
		opts := h.b.o
		opts.watchPidfd = eventPidfd
		if r := newVMMBackend(opts, h.cfg).vms.live("vm-b"); r != nil {
			t.Fatalf("adopted a process of another VM uid: %+v", r)
		}
	})
	t.Run("no binding", func(t *testing.T) {
		h, _ := newVMHarness(t, nil, nil)
		h.placeVMProcess("vm-b", 62004, h.cfg.VMUIDs.Base)
		opts := h.b.o
		opts.watchPidfd = eventPidfd
		if r := newVMMBackend(opts, h.cfg).vms.live("vm-b"); r != nil {
			t.Fatalf("adopted a process of a VM without a binding: %+v", r)
		}
	})
	t.Run("left its leaf", func(t *testing.T) {
		h, _ := newVMHarness(t, nil, nil)
		uid := h.mustCreateVM("vm-b")
		h.placeVMProcess("vm-b", 62005, uid)
		opts := h.b.o
		opts.watchPidfd = func(p int) (*os.File, error) {
			// The same process, moved out of the VM's leaf before the pidfd.
			st := &procState{uid: fmt.Sprint(uid), gid: fmt.Sprint(uid), caps: map[string]string{}, cgroup: "/user.slice",
				startTime: 555, limits: map[string][2]string{}}
			h.l.writeProc(p, st)
			d, _ := unix.Eventfd(0, unix.EFD_CLOEXEC|unix.EFD_NONBLOCK)
			return os.NewFile(uintptr(d), "pidfd"), nil
		}
		if r := newVMMBackend(opts, h.cfg).vms.live("vm-b"); r != nil {
			t.Fatalf("adopted a process that left its leaf: %+v", r)
		}
	})
}

// TestScanReportsVMMsInLeaves: the scan lists the processes inside VM leaves
// apart from its entries (processes outside their leaves).
func TestScanReportsVMMsInLeaves(t *testing.T) {
	h, _ := newVMHarness(t, nil, nil)
	h.placeVMProcess("vm-a", 63000, h.cfg.VMUIDs.Base)
	st := &procState{uid: fmt.Sprint(h.cfg.VMUIDs.Base + 1), gid: "1", caps: map[string]string{}, cgroup: "/user.slice",
		startTime: 9, limits: map[string][2]string{}}
	h.l.writeProc(63001, st)
	res := scanProc(h.l.proc, h.cfg, time.Now().Add(time.Minute), time.Now)
	if len(res.GetVmms()) != 1 || res.GetVmms()[0].GetPid() != 63000 ||
		!strings.HasSuffix(res.GetVmms()[0].GetCgroup(), "/"+layout.VMsDir+"/vm-a") {
		t.Fatalf("vmms %+v", res.GetVmms())
	}
	if len(res.GetEntries()) != 1 || res.GetEntries()[0].GetPid() != 63001 {
		t.Fatalf("entries %+v", res.GetEntries())
	}
}

// TestVMMUnitStateAndKVM: the vmm unit gives the helper its state
// directory (the VM uid record) and binds /dev/kvm into its private /dev.
func TestVMMUnitStateAndKVM(t *testing.T) {
	b, err := os.ReadFile("../../../../packaging/systemd/vrtg-helper-vmm.service")
	if err != nil {
		t.Fatal(err)
	}
	u := string(b)
	for _, want := range []string{"\nStateDirectory=" + filepath.Base(DefaultStateDir) + "\n", "\nStateDirectoryMode=0700\n",
		"\nBindReadOnlyPaths=/run/systemd/notify -/dev/kvm\n", "\nPrivateDevices=yes\n"} {
		if !strings.Contains(u, want) {
			t.Errorf("the vmm unit lacks %q", strings.TrimSpace(want))
		}
	}
	if filepath.Dir(DefaultStateDir) != "/var/lib" {
		t.Errorf("the state directory %s is not under /var/lib", DefaultStateDir)
	}
}

// TestVMSpawnAbandonedWhenRequesterGone: a VMM start whose requester hung up
// before its last check starts nothing and binds nothing.
func TestVMSpawnAbandonedWhenRequesterGone(t *testing.T) {
	h, _ := newVMHarness(t, nil, nil)
	expectLeaf(t, "create", h.createVM("vm-a", 0, nil), pb.Status_OK, "")
	uid := h.vmUID("vm-a")
	h.aclDirFor(uid)
	fds := h.vmFDs()
	ctx := withRequester(context.Background(), func() bool { return true })
	expectSpawn(t, "spawn", h.b.spawn(ctx, h.gen, nil, vmReq("vm-a", uid, len(fds)), fds), pb.Status_TIMEOUT, role.ReasonDeadline)
	if h.l.starts() != 0 {
		t.Fatal("started for a requester that hung up")
	}
	if _, ok, _ := h.b.vmUIDs.lookup("vm-a"); ok {
		t.Fatal("bound a uid for a requester that hung up")
	}
	if len(h.b.vms.inFlight()) != 0 {
		t.Fatal("a start stays in flight")
	}
}

// TestPeerGone: a hung-up peer reads as gone, a connected one does not.
func TestPeerGone(t *testing.T) {
	p, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	f := os.NewFile(uintptr(p[0]), "a")
	c, err := net.FileConn(f)
	_ = f.Close()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	uc, ok := c.(*net.UnixConn)
	if !ok {
		t.Fatalf("a %T", c)
	}
	if peerGone(uc) {
		t.Fatal("a connected peer reads as gone")
	}
	_ = unix.Close(p[1])
	if !peerGone(uc) {
		t.Fatal("a hung-up peer reads as present")
	}
}

// TestScanListsStartInFlight: from the VMM start's last check until its
// process is in the leaf, the scan lists the VM (pid 0); afterwards it lists
// the process, even within the scan's sharing interval.
func TestScanListsStartInFlight(t *testing.T) {
	h, _ := newVMHarness(t, nil, func(o *VMMOptions) { o.ScanEvery = time.Hour })
	uid := h.mustCreateVM("vm-a")
	h.aclDirFor(uid)
	if before := h.b.scan(""); len(before.GetVmms()) != 0 {
		t.Fatalf("vmms before the start %+v", before.GetVmms())
	}
	var during *pb.ScanResult
	h.l.arrive = func() { during = h.b.scan("") }
	fds := h.vmFDs()
	o := h.b.spawn(context.Background(), h.gen, nil, vmReq("vm-a", uid, len(fds)), fds)
	expectSpawn(t, "spawn", o, pb.Status_OK, "")
	_ = unix.Close(o.pidfd)
	if len(during.GetVmms()) != 1 || during.GetVmms()[0].GetPid() != 0 ||
		during.GetVmms()[0].GetCgroup() != layout.ScopeCgroupPath+"/"+layout.VMsDir+"/vm-a" {
		t.Fatalf("vmms during the start %+v", during.GetVmms())
	}
	after := h.b.scan("")
	if len(after.GetVmms()) != 1 || after.GetVmms()[0].GetPid() != o.started.GetPid() {
		t.Fatalf("vmms after the start %+v", after.GetVmms())
	}
}

// TestVMSpawnClearsListenerNonblock: the agent's non-blocking listener is
// handed to the VMM blocking, still listening, with nothing else changed.
func TestVMSpawnClearsListenerNonblock(t *testing.T) {
	h, _ := newVMHarness(t, nil, nil)
	uid := h.mustCreateVM("vm-a")
	h.aclDirFor(uid)
	fds := h.vmFDs()
	if err := unix.SetNonblock(fds[2], true); err != nil {
		t.Fatal(err)
	}
	o := h.b.spawn(context.Background(), h.gen, nil, vmReq("vm-a", uid, len(fds)), fds)
	expectSpawn(t, "spawn", o, pb.Status_OK, "")
	_ = unix.Close(o.pidfd)
	fl, err := unix.FcntlInt(uintptr(fds[2]), unix.F_GETFL, 0)
	if err != nil {
		t.Fatal(err)
	}
	if fl&unix.O_NONBLOCK != 0 {
		t.Fatal("the VMM's API listener is non-blocking")
	}
	if v, err := unix.GetsockoptInt(fds[2], unix.SOL_SOCKET, unix.SO_ACCEPTCONN); err != nil || v != 1 {
		t.Fatalf("the listener no longer listens (%d, %v)", v, err)
	}
}

// TestVMSpawnRefusedKeepsListenerNonblock: a SPAWN refused by a check (here
// the VM's VMM already runs, so the claim and the start never happen)
// leaves the agent's listener non-blocking.
func TestVMSpawnRefusedKeepsListenerNonblock(t *testing.T) {
	h, _ := newVMHarness(t, nil, nil)
	o, uid := h.spawnVM("vm-a")
	expectSpawn(t, "first spawn", o, pb.Status_OK, "")
	_ = unix.Close(o.pidfd)
	fds := h.vmFDs()
	if err := unix.SetNonblock(fds[2], true); err != nil {
		t.Fatal(err)
	}
	o = h.b.spawn(context.Background(), h.gen, nil, vmReq("vm-a", uid, len(fds)), fds)
	if o.status == pb.Status_OK {
		t.Fatal("a second VMM of the VM started")
	}
	fl, err := unix.FcntlInt(uintptr(fds[2]), unix.F_GETFL, 0)
	if err != nil {
		t.Fatal(err)
	}
	if fl&unix.O_NONBLOCK == 0 {
		t.Fatalf("a refused SPAWN (%v) changed the agent's listener", o.status)
	}
}

// TestVMUIDNeverPrivilegedOrAgent: even with a configuration whose VM range
// covers root, the agent, the signer, the anchor or a slot uid, none of them
// is bound to a VM or runs a VMM.
func TestVMUIDNeverPrivilegedOrAgent(t *testing.T) {
	for name, pick := range map[string]func(c *config.Config) uint32{
		"root":   func(c *config.Config) uint32 { return 0 },
		"agent":  func(c *config.Config) uint32 { return c.Agent.UID },
		"signer": func(c *config.Config) uint32 { return c.SignerUID },
		"anchor": func(c *config.Config) uint32 { return c.AnchorUID },
		"slot":   func(c *config.Config) uint32 { return c.SlotUIDs.Base },
	} {
		t.Run(name, func(t *testing.T) {
			// A range from 0 that covers every identity (never valid on disk).
			h, _ := newVMHarness(t, func(c *config.Config) { c.VMUIDs = config.Range{Base: 0, Count: 1<<32 - 1} }, func(o *VMMOptions) {
				// No local account to collide with the all-covering range.
				writeFile(t, o.PasswdPath, "")
				writeFile(t, o.GroupPath, "")
			})
			uid := pick(h.cfg)
			if uid != 0 {
				expectLeaf(t, "claim", h.createVM("vm-a", uid, nil), pb.Status_OUT_OF_RANGE, role.ReasonRange)
			}
			expectLeaf(t, "create", h.createVM("vm-a", 0, nil), pb.Status_OK, "")
			h.aclDirFor(uid)
			fds := h.vmFDs()
			expectSpawn(t, "spawn", h.b.spawn(context.Background(), h.gen, nil, vmReq("vm-a", uid, len(fds)), fds),
				pb.Status_OUT_OF_RANGE, role.ReasonRange)
			if h.l.starts() != 0 {
				t.Fatal("started")
			}
		})
	}
}

// TestStartMarkTokens: the in-flight mark counts starts: one start's end
// leaves another start of the same VM marked, and a release is once only.
func TestStartMarkTokens(t *testing.T) {
	var vt vmTable
	a, b := vt.markStarting("vm-a"), vt.markStarting("vm-a")
	a()
	a()
	if got := vt.inFlight(); len(got) != 1 || got[0] != "vm-a" {
		t.Fatalf("after one release: %v", got)
	}
	b()
	if got := vt.inFlight(); len(got) != 0 {
		t.Fatalf("after both: %v", got)
	}
}

// TestScanAtStartEnd: between the two steps that end a start's mark, a scan
// lists the VM (its process, from a fresh walk, or the start), even when
// the shared result was read before the start.
func TestScanAtStartEnd(t *testing.T) {
	h, _ := newVMHarness(t, nil, func(o *VMMOptions) { o.ScanEvery = time.Hour })
	uid := h.mustCreateVM("vm-a")
	h.aclDirFor(uid)
	_ = h.b.scan("") // the shared result, read before the start
	var mid *pb.ScanResult
	h.b.betweenStartSteps = func() { mid = h.b.scan("") }
	fds := h.vmFDs()
	o := h.b.spawn(context.Background(), h.gen, nil, vmReq("vm-a", uid, len(fds)), fds)
	expectSpawn(t, "spawn", o, pb.Status_OK, "")
	_ = unix.Close(o.pidfd)
	if mid == nil || len(mid.GetVmms()) == 0 {
		t.Fatalf("a scan at the start's end lists nothing: %+v", mid.GetVmms())
	}
}

// TestScanConcurrentWithStart: scans running concurrently with a VMM start
// all list the VM once its start passed its last check.
func TestScanConcurrentWithStart(t *testing.T) {
	h, _ := newVMHarness(t, nil, func(o *VMMOptions) { o.ScanEvery = time.Millisecond })
	uid := h.mustCreateVM("vm-a")
	h.aclDirFor(uid)
	var marked atomic.Bool
	h.l.arrive = func() { marked.Store(true) } // after the mark, before the process
	stop := make(chan struct{})
	misses := make(chan int, 1)
	go func() {
		n := 0
		defer func() { misses <- n }()
		for {
			select {
			case <-stop:
				return
			default:
			}
			was := marked.Load()
			if res := h.b.scan(""); was && len(res.GetVmms()) == 0 {
				n++
			}
		}
	}()
	fds := h.vmFDs()
	o := h.b.spawn(context.Background(), h.gen, nil, vmReq("vm-a", uid, len(fds)), fds)
	expectSpawn(t, "spawn", o, pb.Status_OK, "")
	_ = unix.Close(o.pidfd)
	for i := 0; i < 50; i++ {
		_ = h.b.scan("")
	}
	close(stop)
	if n := <-misses; n != 0 {
		t.Fatalf("%d scans after the mark listed no VMM", n)
	}
}

// TestVMRefusedStartNeverKillsLaterVMM: a start refused at its readiness
// (its process gone from the leaf meanwhile) holds the VM's lock through its
// cleanup: a concurrent SPAWN waits, and the cleanup's kill of the leaf never
// reaches the VMM that SPAWN starts.
func TestVMRefusedStartNeverKillsLaterVMM(t *testing.T) {
	h, _ := newVMHarness(t, nil, nil)
	uid := h.mustCreateVM("vm-a")
	h.aclDirFor(uid)
	second := make(chan spawnOutcome, 1)
	first := true
	h.b.afterVMStart = func() {
		if !first {
			return
		}
		first = false
		// The first VMM exits at once (it leaves its leaf): its readiness
		// will fail and its cleanup will kill the leaf.
		h.l.exitChild(40001, &pb.WaitResult{Exited: true, ExitCode: 1})
		fds := h.vmFDs()
		go func() { second <- h.b.spawn(context.Background(), h.gen, nil, vmReq("vm-a", uid, len(fds)), fds) }()
		select {
		case o := <-second:
			second <- o
		case <-time.After(300 * time.Millisecond):
		}
	}
	fds := h.vmFDs()
	o := h.b.spawn(context.Background(), h.gen, nil, vmReq("vm-a", uid, len(fds)), fds)
	expectSpawn(t, "first", o, pb.Status_READINESS_FAILED, role.ReasonReadiness)
	o2 := <-second
	expectSpawn(t, "second", o2, pb.Status_OK, "")
	_ = unix.Close(o2.pidfd)
	pid := int(o2.started.GetPid())
	if h.l.child(pid).wasKilled() || h.k.where(pid) != h.vmLeaf("vm-a") {
		t.Fatal("the refused start's cleanup killed the later VMM")
	}
}

// TestVMLeafCPUMax: a VMM's leaf gets cpu.max of its vCPUs plus half a CPU
// before the VMM starts.
func TestVMLeafCPUMax(t *testing.T) {
	h, _ := newVMHarness(t, nil, nil)
	var seen string
	h.l.arrive = func() { seen = h.k.read(t, filepath.Join(layout.ScopeUnit, layout.VMsDir, "vm-a", layout.FileCPUMax)) }
	o, _ := h.spawnVM("vm-a")
	expectSpawn(t, "spawn", o, pb.Status_OK, "")
	_ = unix.Close(o.pidfd)
	if seen != "250000 100000" {
		t.Fatalf("cpu.max at the start %q, want 2 vCPUs and half a CPU", seen)
	}
}

// TestVMLeafCPUMaxKeptWhileRunning: a SPAWN refused because the VM's VMM
// runs leaves that VMM's cpu.max as it was.
func TestVMLeafCPUMaxKeptWhileRunning(t *testing.T) {
	h, _ := newVMHarness(t, nil, nil)
	o, uid := h.spawnVM("vm-a")
	expectSpawn(t, "spawn", o, pb.Status_OK, "")
	_ = unix.Close(o.pidfd)
	path := filepath.Join(layout.ScopeUnit, layout.VMsDir, "vm-a", layout.FileCPUMax)
	before := h.k.read(t, path)
	fds := h.vmFDs()
	req := vmReq("vm-a", uid, len(fds))
	req.Params[0] = &pb.SpawnParam{Slot: 0, Value: &pb.SpawnParam_Number{Number: 8}}
	o = h.b.spawn(context.Background(), h.gen, nil, req, fds)
	expectSpawn(t, "second spawn", o, pb.Status_LEAF_BUSY, role.ReasonLeafPopulated)
	if got := h.k.read(t, path); got != before {
		t.Fatalf("a refused SPAWN changed the running VMM's cpu.max from %q to %q", before, got)
	}
}

// TestVMsMemoryBudget: the scope gives vms/ the configured memory budget of
// every VM together, and repairs it.
func TestVMsMemoryBudget(t *testing.T) {
	h := newScopeHarness(t)
	enableVMs(h.cfg)
	h.b = newScopeBackend(h.options(), h.cfg, logr.Discard())
	expectOutcome(t, "create", h.ensure(t), pb.Status_OK, "")
	path := filepath.Join(layout.ScopeUnit, layout.VMsDir, layout.FileMemoryMax)
	if got := h.k.read(t, path); got != strconv.Itoa(32<<30) {
		t.Fatalf("vms/ memory.max %s", got)
	}
	if err := os.WriteFile(filepath.Join(h.k.root, path), []byte("max"), 0o600); err != nil {
		t.Fatal(err)
	}
	expectOutcome(t, "repair", h.ensure(t), pb.Status_OK, "")
	if got := h.k.read(t, path); got != strconv.Itoa(32<<30) {
		t.Fatalf("vms/ memory.max after the repair %s", got)
	}
}

// TestScanVMMBudgetApart: a VMM list at its bound marks its own overflow
// and the walk still reports every escape after it.
func TestScanVMMBudgetApart(t *testing.T) {
	h, _ := newVMHarness(t, func(c *config.Config) { c.VMLeaves.MaxVMLeaves = 4 }, nil)
	for i := 0; i < maxVMMEntries+5; i++ {
		h.placeVMProcess(fmt.Sprintf("vm-%d", i), 70000+i, h.cfg.VMUIDs.Base+uint32(i)) // #nosec G115 -- a test index
	}
	// An escape whose pid sorts after every VMM.
	st := &procState{uid: fmt.Sprint(h.cfg.VMUIDs.Base + 9999), gid: "1", caps: map[string]string{}, cgroup: "/user.slice",
		startTime: 9, limits: map[string][2]string{}}
	h.l.writeProc(99999, st)
	res := scanProc(h.l.proc, h.cfg, time.Now().Add(time.Minute), time.Now)
	if !res.GetVmmsOverflow() || len(res.GetVmms()) > maxVMMEntries {
		t.Fatalf("vmms %d, overflow %v", len(res.GetVmms()), res.GetVmmsOverflow())
	}
	if res.GetOverflow() || res.GetUnknown() || len(res.GetEntries()) != 1 || res.GetEntries()[0].GetPid() != 99999 {
		t.Fatalf("entries %+v overflow %v unknown %v", res.GetEntries(), res.GetOverflow(), res.GetUnknown())
	}
}

// fakeVMHost points the VM host checks at a KVM device of the tests' kvm
// group and account files with the agent's users only.
func fakeVMHost(t *testing.T, o *VMMOptions) {
	t.Helper()
	o.statKVM = func(_ string, st *unix.Stat_t) error {
		*st = unix.Stat_t{Mode: unix.S_IFCHR | 0o660, Rdev: unix.Mkdev(kvmMajor, kvmMinor), Gid: testKVMGID}
		return nil
	}
	dir := t.TempDir()
	o.PasswdPath, o.GroupPath = filepath.Join(dir, "passwd"), filepath.Join(dir, "group")
	writeFile(t, o.PasswdPath, "root:x:0:0:root:/root:/bin/sh\nvirtrigaud-agent:x:564:564::/var/lib/virtrigaud-agent:/usr/sbin/nologin\n")
	writeFile(t, o.GroupPath, "root:x:0:\nkvm:x:992:\nvirtrigaud-agent:x:564:\n")
}

func writeFile(t *testing.T, path, data string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestVMHostChecks: VM verbs are refused on a host whose KVM device is not
// the configured kvm group's, is not the KVM device, or whose local
// accounts fall in the VM uid range or give the kvm group to a service user.
func TestVMHostChecks(t *testing.T) {
	cases := map[string]func(h *spawnHarness, o *VMMOptions){
		"another group": func(h *spawnHarness, o *VMMOptions) {
			o.statKVM = func(_ string, st *unix.Stat_t) error {
				*st = unix.Stat_t{Mode: unix.S_IFCHR | 0o660, Rdev: unix.Mkdev(kvmMajor, kvmMinor), Gid: testKVMGID + 1}
				return nil
			}
		},
		"no group access": func(h *spawnHarness, o *VMMOptions) {
			o.statKVM = func(_ string, st *unix.Stat_t) error {
				*st = unix.Stat_t{Mode: unix.S_IFCHR | 0o600, Rdev: unix.Mkdev(kvmMajor, kvmMinor), Gid: testKVMGID}
				return nil
			}
		},
		"not the KVM device": func(h *spawnHarness, o *VMMOptions) {
			o.statKVM = func(_ string, st *unix.Stat_t) error {
				*st = unix.Stat_t{Mode: unix.S_IFCHR | 0o660, Rdev: unix.Mkdev(1, 3), Gid: testKVMGID}
				return nil
			}
		},
		"no KVM device": func(h *spawnHarness, o *VMMOptions) {
			o.statKVM = func(string, *unix.Stat_t) error { return unix.ENOENT }
		},
		"a user in the VM range": func(h *spawnHarness, o *VMMOptions) {
			writeFile(t, o.PasswdPath, fmt.Sprintf("someone:x:%d:100::/:/bin/sh\n", h.cfg.VMUIDs.Base+7))
		},
		"a group in the VM range": func(h *spawnHarness, o *VMMOptions) {
			writeFile(t, o.GroupPath, fmt.Sprintf("someones:x:%d:\n", h.cfg.VMUIDs.Base+7))
		},
		"the kvm group a service user's": func(h *spawnHarness, o *VMMOptions) {
			writeFile(t, o.PasswdPath, fmt.Sprintf("virtrigaud-signer:x:%d:%d::/:/sbin/nologin\n", h.cfg.SignerUID, testKVMGID))
		},
	}
	for name, mod := range cases {
		t.Run(name, func(t *testing.T) {
			h, _ := newVMHarness(t, nil, nil)
			o := h.b.o
			mod(h, &o)
			h.b = newVMMBackend(o, h.cfg)
			h.b.self = h.self
			expectLeaf(t, "create", h.createVM("vm-a", h.vmUID("vm-a"), nil), pb.Status_UNSUPPORTED_HOST, role.ReasonUnsupportedProbe)
			fds := h.vmFDs()
			expectSpawn(t, "spawn", h.b.spawn(context.Background(), h.gen, nil, vmReq("vm-a", h.vmUID("vm-a"), len(fds)), fds),
				pb.Status_UNSUPPORTED_HOST, role.ReasonUnsupportedProbe)
		})
	}
}

// TestVMUIDRecordV1: a first-version record is read (its release order
// ignored) and rewritten in the current format at the next change.
func TestVMUIDRecordV1(t *testing.T) {
	h, state := newVMHarness(t, nil, nil)
	a := h.vmUID("vm-a")
	rec := fmt.Sprintf(`{"version":1,"bindings":{"vm-a":%d},"released":{"%d":3},"clock":3}`, a, a+1)
	writeFile(t, filepath.Join(state, vmUIDFile), rec)
	h.b = newVMMBackend(h.b.o, h.cfg)
	if got, ok, err := h.b.vmUIDs.lookup("vm-a"); err != nil || !ok || got != a {
		t.Fatalf("vm-a %d %v %v", got, ok, err)
	}
	h.mustCreateVM("vm-b")
	raw, err := os.ReadFile(filepath.Join(state, vmUIDFile))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "released") || !strings.Contains(string(raw), `"version":2`) {
		t.Fatalf("rewritten record %s", raw)
	}
}

// TestVMUIDClaimRefusedWhileRunning: a uid that any process on the host
// runs as, outside the VM's own leaf, is never bound.
func TestVMUIDClaimRefusedWhileRunning(t *testing.T) {
	h, _ := newVMHarness(t, nil, nil)
	uid := h.vmUID("vm-a")
	st := &procState{uid: fmt.Sprint(uid), gid: "1", caps: map[string]string{}, cgroup: "/user.slice/user-1000.slice",
		startTime: 9, limits: map[string][2]string{}}
	h.l.writeProc(64000, st)
	expectLeaf(t, "claim", h.createVM("vm-a", uid, nil), pb.Status_TARGET_MISMATCH, role.ReasonTarget)
	if err := os.RemoveAll(filepath.Join(h.l.proc, "64000")); err != nil {
		t.Fatal(err)
	}
	expectLeaf(t, "claim after it exited", h.createVM("vm-a", uid, nil), pb.Status_OK, "")
}

// TestVMSpawnLandlockABI3: Landlock ABI 3, the first that governs
// truncation, is enough for the VMM's profile.
func TestVMSpawnLandlockABI3(t *testing.T) {
	h, _ := newVMHarness(t, nil, nil)
	uid := h.mustCreateVM("vm-a")
	r := readyRecordFor(t, fakeProfile(t, "cloud-hypervisor"), uid, strconv.Itoa(testKVMGID))
	r.LandlockABI = minLandlockABI
	h.l.records = [][]byte{encodeRecord(r)}
	o, _ := h.spawnVM("vm-a")
	expectSpawn(t, "spawn", o, pb.Status_OK, "")
	_ = unix.Close(o.pidfd)
}

// eventPidfd stands in for a pidfd of a fake process: an eventfd that never
// polls readable (the process never exits).
func eventPidfd(int) (*os.File, error) {
	d, err := unix.Eventfd(0, unix.EFD_CLOEXEC|unix.EFD_NONBLOCK)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(d), "pidfd"), nil
}

// TestScanPerVM: a scan about one VM lists that VM's VMM even when the
// host-wide VMM list overflows (no other VM can crowd it out), holds no
// escape entries and no other VM, and is unknown only when the walk keeps
// fewer VM leaves apart than the host has.
func TestScanPerVM(t *testing.T) {
	h, _ := newVMHarness(t, func(c *config.Config) { c.VMLeaves.MaxVMLeaves = 256 }, nil)
	for i := 0; i < maxVMMEntries+5; i++ {
		h.placeVMProcess(fmt.Sprintf("vm-%d", i), 70000+i, h.cfg.VMUIDs.Base+uint32(i)) // #nosec G115 -- a test index
	}
	h.placeVMProcess("vm-target", 79999, h.cfg.VMUIDs.Base+200)
	st := &procState{uid: fmt.Sprint(h.cfg.VMUIDs.Base + 9999), gid: "1", caps: map[string]string{}, cgroup: "/user.slice",
		startTime: 9, limits: map[string][2]string{}}
	h.l.writeProc(99999, st)
	if all := h.b.scan(""); !all.GetVmmsOverflow() {
		t.Fatal("the host-wide VMM list did not overflow; the test proves nothing")
	}
	one := h.b.scan("vm-target")
	if one.GetVmmsOverflow() || one.GetUnknown() || one.GetOverflow() || len(one.GetEntries()) != 0 ||
		len(one.GetVmms()) != 1 || one.GetVmms()[0].GetPid() != 79999 {
		t.Fatalf("the answer about vm-target: %+v", one)
	}
	if none := h.b.scan("vm-absent"); len(none.GetVmms()) != 0 || none.GetVmmsOverflow() {
		t.Fatalf("the answer about a VM without a process: %+v", none)
	}
	t.Run("more VM leaves than kept", func(t *testing.T) {
		h, _ := newVMHarness(t, func(c *config.Config) { c.VMLeaves.MaxVMLeaves = 2 }, nil)
		for i := 0; i < 3; i++ {
			h.placeVMProcess(fmt.Sprintf("vm-%d", i), 71000+i, h.cfg.VMUIDs.Base+uint32(i)) // #nosec G115 -- a test index
		}
		if res := h.b.scan("vm-2"); !res.GetVmmsOverflow() {
			t.Fatalf("an answer from an incomplete per-VM view: %+v", res)
		}
	})
}

// TestProcGone: a process that exited during a /proc read (its directory
// gone, or ESRCH from a file of a process being reaped) is skipped; any
// other read error is not.
func TestProcGone(t *testing.T) {
	for _, err := range []error{fs.ErrNotExist, &fs.PathError{Op: "open", Path: "/proc/1/status", Err: syscall.ENOENT},
		&fs.PathError{Op: "read", Path: "/proc/1/cgroup", Err: syscall.ESRCH}, fmt.Errorf("status: %w", syscall.ESRCH)} {
		if !procGone(err) {
			t.Errorf("%v: not gone", err)
		}
	}
	for _, err := range []error{nil, syscall.EACCES, errors.New("short read")} {
		if procGone(err) {
			t.Errorf("%v: gone", err)
		}
	}
}

// raceProcRead makes every walk's read of the process racer fail with
// err, as a read of a process that exits between the open and the read of
// its stat file does; the other processes read as they are.
func raceProcRead(t *testing.T, racer int, err error) {
	t.Helper()
	prev := readProcess
	t.Cleanup(func() { readProcess = prev })
	readProcess = func(proc string, pid int) (procInfo, error) {
		if pid == racer {
			return procInfo{pid: pid}, err
		}
		return prev(proc, pid)
	}
}

// TestProcWalksSkipExitRace: a process that exits while a walk of /proc
// reads it (the read answers ESRCH, or ENOENT once its directory is gone)
// is skipped by every walk, which still sees the other processes: the uids
// VM processes run as (a VM leaf claim), the host scan, and the slot uids
// in use. Any other read error still fails each walk.
func TestProcWalksSkipExitRace(t *testing.T) {
	const live, racer = 64000, 64001
	esrch := &fs.PathError{Op: "read", Path: "/proc/64001/stat", Err: syscall.ESRCH}
	enoent := &fs.PathError{Op: "open", Path: "/proc/64001/status", Err: syscall.ENOENT}
	eacces := &fs.PathError{Op: "read", Path: "/proc/64001/stat", Err: syscall.EACCES}
	for _, tc := range []struct {
		name string
		err  error
		ok   bool
	}{{"esrch", esrch, true}, {"enoent", enoent, true}, {"eacces", eacces, false}} {
		t.Run(tc.name, func(t *testing.T) {
			h, _ := newVMHarness(t, nil, nil)
			uid := h.vmUID("vm-a")
			outside := &procState{uid: fmt.Sprint(uid), gid: "1", caps: map[string]string{}, cgroup: "/user.slice/user-1000.slice",
				startTime: 9, limits: map[string][2]string{}}
			h.l.writeProc(live, outside)
			h.l.writeProc(racer, outside)
			raceProcRead(t, racer, tc.err)

			inUse, err := h.b.vmUIDsRunning("vm-b")
			if tc.ok != (err == nil) || (tc.ok && !inUse[uid]) {
				t.Errorf("VM uids running: %v %v", inUse, err)
			}
			res := scanProc(h.l.proc, h.cfg, time.Now().Add(time.Minute), time.Now)
			seen := slices.ContainsFunc(res.GetEntries(), func(e *pb.ScanEntry) bool { return e.GetPid() == live })
			if tc.ok == res.GetUnknown() || (tc.ok && !seen) {
				t.Errorf("scan: unknown %v, live process seen %v", res.GetUnknown(), seen)
			}

			name := testOp
			if o := h.b.createLeaf(h.gen, helperReq(name, nil)); o.status != pb.Status_OK {
				t.Fatal(o.err)
			}
			slot := &procState{uid: "3000005", gid: "3000005", caps: map[string]string{}, limits: map[string][2]string{}}
			h.l.writeProc(live, slot)
			h.k.writeProcs(filepath.Join(h.k.scopePath(), layout.HelpersDir, name), []int{live, racer})
			slots, err := h.b.slotsInUse()
			if tc.ok != (err == nil) || (tc.ok && !slots[3000005]) {
				t.Errorf("slots in use: %v %v", slots, err)
			}
		})
	}
}

// TestVMSpawnKeepsStdioNonblock: non-blocking serial and log write ends
// (what the agent hands over) are accepted, and are still non-blocking once
// the VMM is started: the helper's start never puts them in blocking mode
// (the fake launcher, like the process start, reads each file's
// descriptor).
func TestVMSpawnKeepsStdioNonblock(t *testing.T) {
	h, _ := newVMHarness(t, nil, nil)
	uid := h.mustCreateVM("vm-a")
	h.aclDirFor(uid)
	fds := h.vmFDs()
	for _, fd := range fds[:stdioFDs] {
		if err := unix.SetNonblock(fd, true); err != nil {
			t.Fatal(err)
		}
		if err := fdShape(fd, profile.FDPipe, profile.AccessWrite); err != nil {
			t.Fatalf("a non-blocking write-only pipe refused: %v", err)
		}
	}
	o := h.b.spawn(context.Background(), h.gen, nil, vmReq("vm-a", uid, len(fds)), fds)
	expectSpawn(t, "spawn", o, pb.Status_OK, "")
	_ = unix.Close(o.pidfd)
	for i, fd := range fds[:stdioFDs] {
		fl, err := unix.FcntlInt(uintptr(fd), unix.F_GETFL, 0)
		if err != nil || fl&unix.O_NONBLOCK == 0 {
			t.Fatalf("standard stream %d is blocking after the start (%v)", i+1, err)
		}
	}
}

// TestReceivedNonblockSurvivesFd: the process start passes each file by
// (*os.File).Fd. For a descriptor the helper received already non-blocking
// and wrapped with os.NewFile (as childFiles does), Fd leaves the flag
// alone, so the VMM gets the agent's non-blocking write end.
func TestReceivedNonblockSurvivesFd(t *testing.T) {
	var p [2]int
	if err := unix.Pipe2(p[:], unix.O_CLOEXEC); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(p[0]); _ = unix.Close(p[1]) }()
	if err := unix.SetNonblock(p[1], true); err != nil {
		t.Fatal(err)
	}
	d, err := unix.FcntlInt(uintptr(p[1]), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	f := os.NewFile(uintptr(d), "spawn")
	defer func() { _ = f.Close() }()
	_ = f.Fd()
	fl, err := unix.FcntlInt(uintptr(p[1]), unix.F_GETFL, 0)
	if err != nil || fl&unix.O_NONBLOCK == 0 {
		t.Fatalf("Fd made the received write end blocking (%v)", err)
	}
}
