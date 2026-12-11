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
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strconv"
	"sync"

	"golang.org/x/sys/unix"

	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/cgroupfs"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/config"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/hostsup/hostsuppb"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/layout"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/role"
	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/agent/launcher/profile"
)

// VM leaves and VMMs (development builds only).
//
// CREATE_LEAF kind VM makes vms/<vm> and binds the VM to its uid
// (vmuid_linux.go); its limits are the request's within the configured VM
// leaf maxima, set while the leaf holds no process. SPAWN kind VM starts the
// VMM of a VM whose leaf exists, as the VM's bound uid (which the request
// must name), with the configured kvm group as its one supplementary
// group, through the cloud-hypervisor launcher profile. It never creates the
// leaf, takes no reservation and no limits, and is refused while the leaf
// holds a process or the helper knows the VM's VMM to run. The VMM is long
// lived: the helper reaps it when it exits but keeps no exit status (there
// is no WAIT); the agent watches the pidfd the answer carries and stops the
// VMM with KILL_LEAF. Every SPAWN, CREATE_LEAF, KILL_LEAF and REMOVE_LEAF of
// a VM leaf holds that VM's lock, so a kill or removal never interleaves
// with a start. A VMM outlives the helper (it lives in its leaf, not in the
// helper's unit); a restarted helper adopts the VMMs it finds in VM leaves
// (pidfds, without reaping them) and refuses a second one for their VMs.

// The cpu.weight range of cgroup v2.
const (
	minCPUWeight = 1
	maxCPUWeight = 10000
)

// vmLockKey is a VM leaf's key in the leaf locks (apart from the helper
// leaves, whose names could also be VM names).
func vmLockKey(name string) string { return "vm/" + name }

// vmmRecord is a VMM the helper knows runs: one it started (and reaps) or
// one it adopted at start.
type vmmRecord struct {
	name      string
	uid       uint32
	pid       int
	startTime uint64
	adopted   bool
	done      chan struct{}
}

// vmTable is the VMMs the helper knows run, by VM.
type vmTable struct {
	mu sync.Mutex
	m  map[string]*vmmRecord
}

// live returns the running VMM of name, or nil.
func (t *vmTable) live(name string) *vmmRecord {
	t.mu.Lock()
	defer t.mu.Unlock()
	r := t.m[name]
	if r == nil {
		return nil
	}
	select {
	case <-r.done:
		return nil
	default:
		return r
	}
}

// add records a running VMM.
func (t *vmTable) add(r *vmmRecord) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.m == nil {
		t.m = map[string]*vmmRecord{}
	}
	t.m[r.name] = r
}

// ended marks r as exited and forgets it.
func (t *vmTable) ended(r *vmmRecord) {
	t.mu.Lock()
	defer t.mu.Unlock()
	close(r.done)
	if t.m[r.name] == r {
		delete(t.m, r.name)
	}
}

// vmLimits checks a VM leaf's limits against the configured VM maxima; zero
// memory or pids asks for the maximum, zero CPU weight leaves the kernel's.
func (v *vmmBackend) vmLimits(l *pb.LeafLimits) (mem uint64, pids uint32, weight uint32, out *leafOutcome) {
	max := v.cfg.VMLeaves
	if max == nil {
		// Only with the VM leaf guard switched off: no maximum at all.
		max = &config.VMLeaves{}
	}
	mem, pids, weight = l.GetMemoryMax(), l.GetPidsMax(), l.GetCpuWeight()
	if mem == 0 {
		mem = max.MemoryMaxBytes
	}
	if pids == 0 {
		pids = max.PidsMax
	}
	bad := mem > max.MemoryMaxBytes || pids > max.PidsMax || (weight != 0 && (weight < minCPUWeight || weight > maxCPUWeight))
	if bad && !guard.Off(guard.VMMLeafLimits) {
		o := leafFail(pb.Status_OUT_OF_RANGE, role.ReasonRange, errors.New("a VM leaf limit outside the configured maximum"))
		return 0, 0, 0, &o
	}
	return mem, pids, weight, nil
}

// vmsEnabled refuses the VM verbs on a host without VM leaves configured.
func (v *vmmBackend) vmsEnabled() bool {
	return v.cfg.VMEnabled() || guard.Off(guard.VMMLeafKindVM)
}

// createVMLeaf serves CREATE_LEAF kind VM.
func (v *vmmBackend) createVMLeaf(gen uint64, req *pb.CreateLeaf) leafOutcome {
	if !v.vmsEnabled() {
		return leafFail(pb.Status_NOT_YET, role.ReasonLeafKindVM, errors.New("VM leaves are not configured on this host"))
	}
	parentName, name, bad := leafArgs(req.GetKind(), req.GetName())
	if bad != nil {
		return *bad
	}
	mem, pids, weight, bad := v.vmLimits(req.GetLimits())
	if bad != nil {
		return *bad
	}
	defer v.leafLocks.lock(vmLockKey(name))()
	return v.createVMLeafLocked(gen, parentName, name, mem, pids, weight)
}

// createVMLeafLocked creates (or re-limits) a VM leaf under its VM's lock.
func (v *vmmBackend) createVMLeafLocked(gen uint64, parentName, name string, mem uint64, pids, weight uint32) leafOutcome {
	sd, bad := v.openScope(gen)
	if bad != nil {
		return *bad
	}
	defer func() { _ = sd.Close() }()
	target := parentName + "/" + name
	parent, err := sd.Open(parentName)
	if err != nil {
		return leafFail(pb.Status_SCOPE_UNKNOWN, role.ReasonUnreadable, err)
	}
	defer func() { _ = parent.Close() }()
	inUse, err := v.vmUIDsInUse(parent)
	if err != nil {
		return leafOutcome{status: pb.Status_SCOPE_UNKNOWN, reason: role.ReasonUnreadable, err: err, target: target}
	}
	uid, err := v.vmUIDs.bind(name, inUse)
	switch {
	case errors.Is(err, errVMBindingsFull):
		return leafOutcome{status: pb.Status_OUT_OF_RANGE, reason: role.ReasonLeafCount, err: err, target: target}
	case errors.Is(err, errVMUIDsFull):
		return leafOutcome{status: pb.Status_OUT_OF_RANGE, reason: role.ReasonRange, err: err, target: target}
	case err != nil:
		return leafOutcome{status: pb.Status_INTERNAL, reason: role.ReasonInternal, err: err, target: target}
	}
	leaf, err := parent.Open(name)
	if errors.Is(err, fs.ErrNotExist) {
		kids, lerr := parent.Children()
		if lerr != nil {
			return leafFail(pb.Status_SCOPE_UNKNOWN, role.ReasonUnreadable, lerr)
		}
		if len(kids) >= v.cfg.VMLeafCapacity() && !guard.Off(guard.VMMLeafCountCap) {
			return leafOutcome{status: pb.Status_OUT_OF_RANGE, reason: role.ReasonLeafCount, target: target}
		}
		if err := parent.Mkdir(name); err != nil && !errors.Is(err, fs.ErrExist) {
			if errors.Is(err, unix.EAGAIN) {
				return leafOutcome{status: pb.Status_OUT_OF_RANGE, reason: role.ReasonLeafCount, err: err, target: target}
			}
			return leafOutcome{status: pb.Status_INTERNAL, reason: role.ReasonInternal, err: err, target: target}
		}
		leaf, err = parent.Open(name)
	}
	if err != nil {
		return leafOutcome{status: pb.Status_INTERNAL, reason: role.ReasonInternal, err: err, target: target}
	}
	defer func() { _ = leaf.Close() }()
	info, err := leafInfo(leaf)
	if err != nil {
		return leafOutcome{status: pb.Status_INTERNAL, reason: role.ReasonInternal, err: err, target: target}
	}
	// A running VM's limits are never rewritten under it.
	if info.GetPopulated() {
		return leafOutcome{status: pb.Status_LEAF_BUSY, reason: role.ReasonLeafPopulated, target: target}
	}
	writes := []struct{ file, val string }{
		{layout.FileMemoryMax, strconv.FormatUint(mem, 10)}, {layout.FilePidsMax, strconv.FormatUint(uint64(pids), 10)},
	}
	if weight != 0 {
		writes = append(writes, struct{ file, val string }{layout.FileCPUWeight, strconv.FormatUint(uint64(weight), 10)})
	}
	for _, w := range writes {
		if err := leaf.Write(w.file, w.val); err != nil {
			return leafOutcome{status: pb.Status_INTERNAL, reason: role.ReasonInternal, err: err, target: target}
		}
	}
	info.VmUid = uid
	return leafOutcome{status: pb.Status_OK, reason: role.ReasonNone, leaf: info, target: target}
}

// vmUIDsInUse lists the VM-range uids of the processes in the VM leaves.
func (v *vmmBackend) vmUIDsInUse(vms cgroupfs.Dir) (map[uint32]bool, error) {
	out := map[uint32]bool{}
	kids, err := vms.Children()
	if err != nil {
		return nil, err
	}
	for _, k := range kids {
		leaf, err := vms.Open(k)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		pids, err := cgroupfs.ReadProcs(leaf)
		_ = leaf.Close()
		if err != nil {
			return nil, err
		}
		for _, pid := range pids {
			p, err := readProc(v.o.Proc, pid)
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				return nil, err
			}
			for _, id := range p.uids {
				if inRange(id, v.cfg.VMUIDs) {
					out[id] = true
				}
			}
		}
	}
	return out, nil
}

// releaseVMUID unbinds a removed VM leaf's uid.
func (v *vmmBackend) releaseVMUID(name, target string) leafOutcome {
	if err := v.vmUIDs.release(name); err != nil {
		return leafOutcome{status: pb.Status_INTERNAL, reason: role.ReasonInternal, err: err, target: target}
	}
	return leafOutcome{status: pb.Status_OK, reason: role.ReasonNone, leaf: &pb.LeafInfo{}, target: target}
}

// spawnVM serves SPAWN kind VM (spawn checked the drain).
func (v *vmmBackend) spawnVM(ctx context.Context, gen uint64, sp *pb.Spawn, fds []int) spawnOutcome {
	if !v.vmsEnabled() {
		return spawnFail(pb.Status_NOT_YET, role.ReasonLeafKindVM, errors.New("VM leaves are not configured on this host"))
	}
	_, name, bad := leafArgs(pb.LeafKind_LEAF_KIND_VM, sp.GetLeaf())
	if bad != nil {
		return spawnFail(bad.status, bad.reason, bad.err)
	}
	target := layout.VMsDir + "/" + name
	fail := func(s pb.Status, reason string, err error) spawnOutcome {
		o := spawnFail(s, reason, err)
		o.target = target
		return o
	}
	l := sp.GetLimits()
	if (len(sp.GetReservationId()) != 0 || l.GetRlimitAs() != 0 || l.GetRlimitCpuS() != 0 || l.GetRlimitFsize() != 0 ||
		l.GetMemoryMax() != 0 || l.GetPidsMax() != 0) && !guard.Off(guard.VMMVMSpawnShape) {
		return fail(pb.Status_BAD_REQUEST, role.ReasonInvalid, errors.New("a VMM takes no reservation and no limits (its leaf's are set by CREATE_LEAF)"))
	}
	prof, bo := spawnProfile(sp.GetProfile(), sp.GetProfileVersion())
	if bo != nil {
		bo.target = target
		return *bo
	}
	if prof.UIDSource != profile.UIDVM && !guard.Off(guard.VMMSpawnProfileKind) {
		return fail(pb.Status_BAD_REQUEST, role.ReasonInvalid, fmt.Errorf("profile %s does not run as a VM uid", prof.Name))
	}
	args, rl, err := spawnArgs(prof, sp.GetParams())
	if err != nil {
		return fail(pb.Status_BAD_REQUEST, role.ReasonInvalid, err)
	}
	if int(sp.GetFdCount()) != len(fds) || len(fds) != stdioFDs+len(prof.FDs) {
		return fail(pb.Status_BAD_REQUEST, role.ReasonFDMap, fmt.Errorf("%d descriptors (fd_count %d) for a map of %d", len(fds), sp.GetFdCount(), stdioFDs+len(prof.FDs)))
	}
	if v.filterErr != nil {
		return fail(pb.Status_INTERNAL, role.ReasonInternal, v.filterErr)
	}
	if v.selfErr != nil {
		return fail(pb.Status_LAUNCHER_UNVERIFIED, role.ReasonHelperIdentity, v.selfErr)
	}
	if v.self.changed() {
		v.startDrain()
		return fail(pb.Status_LAUNCHER_UNVERIFIED, role.ReasonHelperChanged, errors.New("the helper's binary changed on disk"))
	}
	uid, bound, err := v.vmUIDs.lookup(name)
	switch {
	case err != nil:
		return fail(pb.Status_INTERNAL, role.ReasonInternal, err)
	case !bound:
		return fail(pb.Status_LEAF_UNKNOWN, role.ReasonLeafMissing, errors.New("the VM has no leaf (CREATE_LEAF first)"))
	case (sp.GetVmUid() != uid || !inRange(uid, v.cfg.VMUIDs)) && !guard.Off(guard.VMMVMUIDMatch):
		return fail(pb.Status_TARGET_MISMATCH, role.ReasonTarget, fmt.Errorf("vm_uid %d is not the VM's uid %d", sp.GetVmUid(), uid))
	}
	if guard.Off(guard.VMMVMUIDMatch) {
		uid = sp.GetVmUid()
	}
	if bo := v.checkFDs(fds, prof, uid); bo != nil {
		bo.target = target
		return *bo
	}
	launcher, err := v.o.verifyLauncher()
	if err != nil {
		if v.launcherVerified.Load() {
			v.startDrain()
		}
		return fail(pb.Status_LAUNCHER_UNVERIFIED, role.ReasonLauncherDigest, err)
	}
	v.launcherVerified.Store(true)
	defer func() { _ = launcher.Close() }()
	files, rd, closeFiles, err := v.childFiles(launcher, fds)
	if err != nil {
		return fail(pb.Status_INTERNAL, role.ReasonInternal, err)
	}
	defer func() { _ = rd.Close() }()
	ids := strconv.FormatUint(uint64(uid), 10)
	argv := []string{launcherArgv0, "--profile=" + prof.Name, "--version=" + strconv.Itoa(int(prof.Version)), "--uid=" + ids, "--gid=" + ids}
	exp := readyExpectation{uid: uid, cgroup: layout.ScopeCgroupPath + "/" + layout.VMsDir + "/" + name}
	if prof.Group == profile.GroupKVM {
		exp.sgid = v.cfg.KVMGID
		argv = append(argv, "--sgid="+strconv.FormatUint(uint64(v.cfg.KVMGID), 10))
	}
	argv = append(argv, args...)
	// Right before the start, under the VM's lock: no VMM of this VM runs
	// that the helper knows of (one that left its leaf included), and the
	// request's time is not up.
	check := func() *leafOutcome {
		if r := v.vms.live(name); r != nil && !guard.Off(guard.VMMVMOneVMM) {
			o := leafFail(pb.Status_LEAF_BUSY, role.ReasonLeafPopulated, fmt.Errorf("the VM's VMM runs (pid %d)", r.pid))
			return &o
		}
		if err := ctx.Err(); err != nil {
			o := leafFail(pb.Status_TIMEOUT, role.ReasonDeadline, err)
			return &o
		}
		return nil
	}
	c, leaf, lo := v.startInLeaf(ctx, gen, pb.LeafKind_LEAF_KIND_VM, name, nil, check, func(cgroupFD int) (child, error) {
		return v.o.start(&startSpec{path: launcherExecPath, argv: argv, files: files, cgroupFD: cgroupFD})
	})
	closeFiles()
	if c == nil {
		return spawnOutcome{status: lo.status, reason: lo.reason, err: lo.err, pidfd: -1, target: target}
	}
	defer func() { _ = leaf.Close() }()
	if lo.status != pb.Status_OK {
		v.killChild(ctx, c, leaf)
		v.reapVMM(c, nil)
		return spawnOutcome{status: lo.status, reason: lo.reason, err: lo.err, pidfd: -1, target: target}
	}
	out := v.awaitReady(ctx, c, prof, rl, exp, rd)
	if out.status != pb.Status_OK {
		v.killChild(ctx, c, leaf)
		v.reapVMM(c, nil)
		out.target = target
		return out
	}
	pidfd, err := c.DupPidFD()
	if err != nil {
		v.killChild(ctx, c, leaf)
		v.reapVMM(c, nil)
		return fail(pb.Status_INTERNAL, role.ReasonInternal, err)
	}
	rec := &vmmRecord{name: name, uid: uid, pid: c.PID(), startTime: out.started.GetStartTime(), done: make(chan struct{})}
	v.vms.add(rec)
	v.reapVMM(c, rec)
	out.started.SlotUid, out.started.VmUid = 0, uid
	out.pidfd, out.target = pidfd, target
	return out
}

// reapVMM reaps a started VMM in the background; rec, when set, is
// forgotten once it exited. No exit status is kept: a VMM has no WAIT.
func (v *vmmBackend) reapVMM(c child, rec *vmmRecord) {
	go func() {
		_, _ = c.Reap()
		c.Release()
		if rec != nil {
			v.vms.ended(rec)
		}
	}()
}

// pidfdWatch is a VMM the helper did not start: it watches its exit through
// a pidfd, without reaping it (another process is its parent).
type pidfdWatch func(pid int) (*os.File, error)

// openPidfdWatch opens a non-blocking pidfd of pid.
func openPidfdWatch(pid int) (*os.File, error) {
	fd, err := unix.PidfdOpen(pid, unix.PIDFD_NONBLOCK)
	if err != nil {
		return nil, fmt.Errorf("pidfd of process %d: %w", pid, err)
	}
	return os.NewFile(uintptr(fd), "pidfd"), nil
}

// adoptVMs records the VMMs a previous helper process started: every
// VM-range process in a VM leaf, pinned by a pidfd whose process is checked
// to be the one read (its start time unchanged). A VM leaf the helper
// cannot read is left alone: its process still makes a SPAWN find the leaf
// populated. Best effort, at start.
func (v *vmmBackend) adoptVMs() {
	if !v.cfg.VMEnabled() {
		return
	}
	sd, err := v.o.OpenScope()
	if err != nil {
		return
	}
	defer func() { _ = sd.Close() }()
	vms, err := sd.Open(layout.VMsDir)
	if err != nil {
		return
	}
	defer func() { _ = vms.Close() }()
	kids, err := vms.Children()
	if err != nil {
		return
	}
	for _, name := range kids {
		if !layout.ValidName(layout.KindVM, name) {
			continue
		}
		leaf, err := vms.Open(name)
		if err != nil {
			continue
		}
		pids, err := cgroupfs.ReadProcs(leaf)
		_ = leaf.Close()
		if err != nil {
			continue
		}
		for _, pid := range pids {
			v.adoptOne(name, pid)
		}
	}
}

// adoptOne adopts the VMM pid of the VM name.
func (v *vmmBackend) adoptOne(name string, pid int) {
	before, err := readProc(v.o.Proc, pid)
	if err != nil || before.kernel || !inRange(before.uids[0], v.cfg.VMUIDs) {
		return
	}
	f, err := v.o.watchPidfd(pid)
	if err != nil {
		return
	}
	after, err := readProc(v.o.Proc, pid)
	if err != nil || after.start != before.start {
		_ = f.Close()
		return
	}
	rec := &vmmRecord{name: name, uid: before.uids[0], pid: pid, startTime: before.start, adopted: true, done: make(chan struct{})}
	v.vms.add(rec)
	go func() {
		waitReadable(f)
		_ = f.Close()
		v.vms.ended(rec)
	}()
}

// waitReadable waits until f polls readable (a pidfd: its process exited).
func waitReadable(f *os.File) {
	rc, err := f.SyscallConn()
	if err != nil {
		return
	}
	_ = rc.Read(func(fd uintptr) bool {
		p := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}} // #nosec G115 -- a descriptor number
		n, err := unix.Poll(p, 0)
		return err != nil || n > 0
	})
}
