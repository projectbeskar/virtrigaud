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
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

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
	c.VMLeaves = &config.VMLeaves{MaxVMLeaves: 4, MemoryMaxBytes: 8 << 30, PidsMax: 256}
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
		if omod != nil {
			omod(o)
		}
	})
	return h, state
}

// createVM creates a VM leaf and returns its answer.
func (h *spawnHarness) createVM(name string, l *pb.LeafLimits) leafOutcome {
	if l == nil {
		l = &pb.LeafLimits{MemoryMax: 4 << 30, PidsMax: 128, CpuWeight: 200}
	}
	return h.b.createLeaf(h.gen, &pb.CreateLeaf{Kind: pb.LeafKind_LEAF_KIND_VM, Name: name, Limits: l})
}

// mustCreateVM creates a VM leaf and returns its uid.
func (h *spawnHarness) mustCreateVM(name string) uint32 {
	h.t.Helper()
	o := h.createVM(name, nil)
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
// listener, the root disk (read-write) and the seed (read-only) on the pool.
func (h *spawnHarness) vmFDs() []int {
	fds := h.spawnFDs(unix.O_RDWR, unix.O_RDONLY)
	return []int{fds[0], fds[1], h.listener(), fds[2], fds[3]}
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

// spawnVM creates name's leaf (unless it exists) and spawns its VMM.
func (h *spawnHarness) spawnVM(name string) (spawnOutcome, uint32) {
	h.t.Helper()
	uid, ok, err := h.b.vmUIDs.lookup(name)
	if err != nil {
		h.t.Fatal(err)
	}
	if !ok {
		uid = h.mustCreateVM(name)
	}
	h.aclFor(uid)
	fds := h.vmFDs()
	return h.b.spawn(context.Background(), h.gen, nil, vmReq(name, uid, len(fds)), fds), uid
}

// vmLeaf is the fake tree's directory of a VM leaf.
func (h *spawnHarness) vmLeaf(name string) string {
	return filepath.Join(h.k.scopePath(), layout.VMsDir, name)
}

// TestVMLeafCreateBindsUID: CREATE_LEAF kind VM makes the leaf with the
// request's limits and binds one VM uid to the VM, durably; asking again
// returns the same uid, another VM gets another uid.
func TestVMLeafCreateBindsUID(t *testing.T) {
	h, state := newVMHarness(t, nil, nil)
	o := h.createVM("vm-a", nil)
	expectLeaf(t, "create", o, pb.Status_OK, "")
	a := o.leaf.GetVmUid()
	if !inRange(a, h.cfg.VMUIDs) || o.leaf.GetCgroupId() == 0 || o.leaf.GetPopulated() {
		t.Fatalf("leaf %+v", o.leaf)
	}
	for f, want := range map[string]string{layout.FileMemoryMax: strconv.Itoa(4 << 30), layout.FilePidsMax: "128", layout.FileCPUWeight: "200"} {
		if got := h.k.read(t, filepath.Join(layout.ScopeUnit, layout.VMsDir, "vm-a", f)); got != want {
			t.Errorf("%s = %s, want %s", f, got, want)
		}
	}
	if again := h.mustCreateVM("vm-a"); again != a {
		t.Fatalf("a second CREATE_LEAF bound %d, the first %d", again, a)
	}
	if b := h.mustCreateVM("vm-b"); b == a {
		t.Fatalf("two VMs share uid %d", a)
	}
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
// of range, the leaf cap, an exhausted uid range, and a running VM's limits.
func TestVMLeafRefusals(t *testing.T) {
	t.Run("not configured", func(t *testing.T) {
		h := newSpawnHarness(t, nil)
		expectLeaf(t, "create", h.createVM("vm-a", nil), pb.Status_NOT_YET, role.ReasonLeafKindVM)
	})
	h, _ := newVMHarness(t, nil, nil)
	expectLeaf(t, "name", h.createVM("VM_A", nil), pb.Status_BAD_REQUEST, role.ReasonInvalid)
	expectLeaf(t, "memory", h.createVM("vm-a", &pb.LeafLimits{MemoryMax: 9 << 30}), pb.Status_OUT_OF_RANGE, role.ReasonRange)
	expectLeaf(t, "pids", h.createVM("vm-a", &pb.LeafLimits{PidsMax: 257}), pb.Status_OUT_OF_RANGE, role.ReasonRange)
	expectLeaf(t, "weight", h.createVM("vm-a", &pb.LeafLimits{CpuWeight: 10001}), pb.Status_OUT_OF_RANGE, role.ReasonRange)
	for i := 0; i < 4; i++ {
		h.mustCreateVM(fmt.Sprintf("vm-%d", i))
	}
	expectLeaf(t, "leaf cap", h.createVM("vm-9", nil), pb.Status_OUT_OF_RANGE, role.ReasonLeafCount)
	t.Run("uid range exhausted", func(t *testing.T) {
		h, _ := newVMHarness(t, func(c *config.Config) { c.VMUIDs.Count = 4 }, nil)
		h.mustCreateVM("vm-0")
		h.mustCreateVM("vm-1")
		h.mustCreateVM("vm-2")
		// The fourth uid runs as a process in a VM leaf whose binding is lost.
		h.placeVMProcess("ghost", 61000, h.cfg.VMUIDs.Base+3)
		expectLeaf(t, "range", h.createVM("vm-3", nil), pb.Status_OUT_OF_RANGE, role.ReasonRange)
	})
	t.Run("running VM", func(t *testing.T) {
		h, _ := newVMHarness(t, nil, nil)
		o, _ := h.spawnVM("vm-a")
		expectSpawn(t, "spawn", o, pb.Status_OK, "")
		expectLeaf(t, "create over a running VM", h.createVM("vm-a", &pb.LeafLimits{MemoryMax: 1 << 30}), pb.Status_LEAF_BUSY, role.ReasonLeafPopulated)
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
	h.placeVMProcess("ghost", 61001, h.cfg.VMUIDs.Base+1)
	b2 := newVMMBackend(h.b.o, h.cfg)
	if b2.o.StateDir != state {
		t.Fatal("the restarted backend reads another state directory")
	}
	uid, ok, err := b2.vmUIDs.lookup("vm-a")
	if err != nil || !ok || uid != a {
		t.Fatalf("after a restart vm-a is %d %v (%v), was %d", uid, ok, err, a)
	}
	h.b = b2
	b := h.mustCreateVM("vm-b")
	c := h.mustCreateVM("vm-c")
	if b == a || c == a || b == c || b == h.cfg.VMUIDs.Base+1 || c == h.cfg.VMUIDs.Base+1 {
		t.Fatalf("uids a=%d b=%d c=%d (ghost %d)", a, b, c, h.cfg.VMUIDs.Base+1)
	}
}

// TestVMUIDPersistFirst: a binding whose record cannot be written is
// refused and binds nothing; the leaf is not made.
func TestVMUIDPersistFirst(t *testing.T) {
	h, _ := newVMHarness(t, nil, nil)
	h.b.vmUIDs.write = func(string, []byte) error { return errFake }
	expectLeaf(t, "create", h.createVM("vm-a", nil), pb.Status_INTERNAL, role.ReasonInternal)
	if _, ok, _ := h.b.vmUIDs.lookup("vm-a"); ok {
		t.Fatal("a failed write left a binding")
	}
	if _, err := os.Stat(h.vmLeaf("vm-a")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the leaf was made (%v)", err)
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
		"released ahead":    fmt.Sprintf(`{"version":1,"bindings":{},"released":{"%d":5},"clock":1}`, base),
		"version":           `{"version":2,"bindings":{},"released":{},"clock":0}`,
	} {
		t.Run(name, func(t *testing.T) {
			h, state := newVMHarness(t, nil, nil)
			if err := os.WriteFile(filepath.Join(state, vmUIDFile), []byte(rec), 0o600); err != nil {
				t.Fatal(err)
			}
			h.b = newVMMBackend(h.b.o, h.cfg)
			expectLeaf(t, "create", h.createVM("vm-c", nil), pb.Status_INTERNAL, role.ReasonInternal)
		})
	}
}

// TestVMUIDReleasedOnRemove: removing a VM leaf (or finding it absent)
// releases its uid, durably; the released uid is bound again last.
func TestVMUIDReleasedOnRemove(t *testing.T) {
	h, _ := newVMHarness(t, nil, nil)
	a := h.mustCreateVM("vm-a")
	expectLeaf(t, "remove", h.b.removeLeaf(h.gen, &pb.RemoveLeaf{Kind: pb.LeafKind_LEAF_KIND_VM, Name: "vm-a"}), pb.Status_OK, "")
	if _, ok, _ := h.b.vmUIDs.lookup("vm-a"); ok {
		t.Fatal("the removed VM keeps its uid")
	}
	if b := h.mustCreateVM("vm-b"); b == a {
		t.Fatalf("the uid released last (%d) was bound first", a)
	}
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
		{name: "another uid", req: func(sp *pb.Spawn, uid uint32) { sp.VmUid = uid + 1 }, status: pb.Status_TARGET_MISMATCH, reason: role.ReasonTarget},
		{name: "no uid", req: func(sp *pb.Spawn, uid uint32) { sp.VmUid = 0 }, status: pb.Status_TARGET_MISMATCH, reason: role.ReasonTarget},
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
		{name: "missing descriptor", fds: func(h *spawnHarness, fds []int) []int { return fds[:4] }, status: pb.Status_BAD_REQUEST, reason: role.ReasonFDMap},
		{name: "fd_count", req: func(sp *pb.Spawn, uid uint32) { sp.FdCount = 4 }, status: pb.Status_BAD_REQUEST, reason: role.ReasonFDMap},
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
		{name: "read-write seed", fds: func(h *spawnHarness, fds []int) []int {
			fds[4] = h.spawnFDs(unix.O_RDWR)[2]
			return fds
		}, status: pb.Status_BAD_REQUEST, reason: role.ReasonFDMap},
		{name: "disk reachable by a slot uid", setup: func(h *spawnHarness, uid uint32) { h.aclFor(h.cfg.SlotUIDs.Base) },
			status: pb.Status_TARGET_MISMATCH, reason: role.ReasonSlotACL},
		{name: "disk reachable by two uids", setup: func(h *spawnHarness, uid uint32) {
			h.setACL(func(int) ([]byte, error) { return aclBytes(uid, uid+1), nil })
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
			h.aclFor(uid)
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
	h.aclFor(uid)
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
		h.placeVMProcess("vm-b", 62000, h.cfg.VMUIDs.Base)
		opts := h.b.o
		opts.watchPidfd = func(p int) (*os.File, error) {
			// The process changed between the read and the pidfd.
			st := &procState{uid: fmt.Sprint(h.cfg.VMUIDs.Base), gid: "1", caps: map[string]string{}, cgroup: "/x", startTime: 556,
				limits: map[string][2]string{}}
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
