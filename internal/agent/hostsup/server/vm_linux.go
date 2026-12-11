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
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"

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

// vmTable is the VMMs the helper knows run, by VM, and the VMM starts in
// flight.
type vmTable struct {
	mu sync.Mutex
	m  map[string]*vmmRecord
	// starting counts the starts in flight per VM: each start holds one
	// token from its last check until its process is in the leaf and the
	// shared scan result was dropped (or nothing started).
	starting map[string]int
}

// markStarting records a start in flight for name (under its VM's lock)
// and returns its token's release, which ends that start's mark only.
func (t *vmTable) markStarting(name string) (done func()) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.starting == nil {
		t.starting = map[string]int{}
	}
	t.starting[name]++
	var once sync.Once
	return func() {
		once.Do(func() {
			t.mu.Lock()
			defer t.mu.Unlock()
			if t.starting[name]--; t.starting[name] <= 0 {
				delete(t.starting, name)
			}
		})
	}
}

// inFlight lists the VMs with a start in flight.
func (t *vmTable) inFlight() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]string, 0, len(t.starting))
	for n := range t.starting {
		out = append(out, n)
	}
	return out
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
	if v.vmHostErr != nil {
		return leafFail(pb.Status_UNSUPPORTED_HOST, role.ReasonUnsupportedProbe, v.vmHostErr)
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
	return v.createVMLeafLocked(gen, parentName, name, req.GetVmUid(), mem, pids, weight)
}

// vmUIDAllowed reports whether uid may run a VMM: inside the VM uid range
// and, whatever the configuration says, never root (the helper's own uid),
// the agent's, the signer's or the anchor's, nor a slot uid. The
// configuration already keeps these apart; this does not rely on it.
func (v *vmmBackend) vmUIDAllowed(uid uint32) bool {
	c := v.cfg
	return inRange(uid, c.VMUIDs) && uid != 0 && uid != c.Agent.UID && uid != c.SignerUID && uid != c.AnchorUID &&
		!inRange(uid, c.SlotUIDs)
}

// claimOutcome maps a refused VM uid claim.
func claimOutcome(err error, target string) leafOutcome {
	switch {
	case errors.Is(err, errVMBindingsFull):
		return leafOutcome{status: pb.Status_OUT_OF_RANGE, reason: role.ReasonLeafCount, err: err, target: target}
	case errors.Is(err, errVMUIDRange):
		return leafOutcome{status: pb.Status_OUT_OF_RANGE, reason: role.ReasonRange, err: err, target: target}
	case errors.Is(err, errVMUIDOther), errors.Is(err, errVMUIDTaken):
		return leafOutcome{status: pb.Status_TARGET_MISMATCH, reason: role.ReasonTarget, err: err, target: target}
	}
	return leafOutcome{status: pb.Status_INTERNAL, reason: role.ReasonInternal, err: err, target: target}
}

// claimIn binds (or checks) name's claimed uid. It returns the binding (0 when uid is 0 and none exists).
func (v *vmmBackend) claimIn(name string, uid uint32, target string) (uint32, *leafOutcome) {
	if uid == 0 {
		cur, _, err := v.vmUIDs.lookup(name)
		if err != nil {
			o := leafOutcome{status: pb.Status_INTERNAL, reason: role.ReasonInternal, err: err, target: target}
			return 0, &o
		}
		return cur, nil
	}
	if !v.vmUIDAllowed(uid) && !guard.Off(guard.VMMVMUIDMatch) {
		o := leafOutcome{status: pb.Status_OUT_OF_RANGE, reason: role.ReasonRange, err: fmt.Errorf("uid %d is not a VM uid", uid), target: target}
		return 0, &o
	}
	inUse, err := v.vmUIDsRunning(name)
	if err != nil {
		o := leafOutcome{status: pb.Status_SCOPE_UNKNOWN, reason: role.ReasonUnreadable, err: err, target: target}
		return 0, &o
	}
	if err := v.vmUIDs.claim(name, uid, inUse); err != nil {
		o := claimOutcome(err, target)
		return 0, &o
	}
	return uid, nil
}

// claimForSpawn binds (or checks) a spawned VM's uid, under the VM's lock.
func (v *vmmBackend) claimForSpawn(gen uint64, name string, uid uint32) *leafOutcome {
	target := layout.VMsDir + "/" + name
	sd, bad := v.openScope(gen)
	if bad != nil {
		return bad
	}
	defer func() { _ = sd.Close() }()
	vms, err := sd.Open(layout.VMsDir)
	if err != nil {
		o := leafFail(pb.Status_SCOPE_UNKNOWN, role.ReasonUnreadable, err)
		return &o
	}
	defer func() { _ = vms.Close() }()
	_, o := v.claimIn(name, uid, target)
	return o
}

// createVMLeafLocked creates (or re-limits) a VM leaf under its VM's lock,
// binding (or checking) the claimed uid when one is named.
func (v *vmmBackend) createVMLeafLocked(gen uint64, parentName, name string, claimed uint32, mem uint64, pids, weight uint32) leafOutcome {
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
	uid, bo := v.claimIn(name, claimed, target)
	if bo != nil {
		return *bo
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
	if !guard.Off(guard.VMMVMLeafNoSwap) {
		// A VM never swaps around its memory.max.
		writes = append(writes, struct{ file, val string }{layout.FileMemorySwapMax, "0"})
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

// vmUIDsRunning lists the VM-range uids that any process on the host runs
// as (each of its real, effective, saved and file-system uids), but the
// processes of the VM leaf skip itself. A walk that cannot complete (past
// the scan's time bound, an unreadable process) is an error: a claim is
// then refused, never decided on a partial view.
func (v *vmmBackend) vmUIDsRunning(skip string) (map[uint32]bool, error) {
	ents, err := os.ReadDir(v.o.Proc)
	if err != nil {
		return nil, err
	}
	own := layout.ScopeCgroupPath + "/" + layout.VMsDir + "/" + skip
	deadline := v.o.Now().Add(v.o.ScanBudget)
	out := map[uint32]bool{}
	for _, e := range ents {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid <= 0 {
			continue
		}
		if !v.o.Now().Before(deadline) {
			return nil, errors.New("the process walk ran out of time")
		}
		p, err := readProcess(v.o.Proc, pid)
		if procGone(err) {
			continue // the process exited
		}
		if err != nil {
			return nil, err
		}
		if p.kernel || p.cgroup == own || strings.HasPrefix(p.cgroup, own+"/") {
			continue
		}
		for _, id := range p.uids {
			if inRange(id, v.cfg.VMUIDs) {
				out[id] = true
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
	if v.vmHostErr != nil {
		return spawnFail(pb.Status_UNSUPPORTED_HOST, role.ReasonUnsupportedProbe, v.vmHostErr)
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
	// The claimed uid: inside the VM range here, bound to the leaf (or
	// checked against its binding) under the VM's lock right before the
	// start.
	uid := sp.GetVmUid()
	if !v.vmUIDAllowed(uid) && !guard.Off(guard.VMMVMUIDMatch) {
		return fail(pb.Status_OUT_OF_RANGE, role.ReasonRange, fmt.Errorf("vm_uid %d is not a VM uid", uid))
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
	// The VM's lock is held from here until the VMM is recorded as running
	// or, refused, killed and its leaf seen empty: a refused start's
	// cleanup (a kill of the whole leaf) can never reach a VMM a later
	// SPAWN started.
	if guard.Off(guard.VMMVMNonblockLast) {
		if err := clearNonblock(fds, prof); err != nil {
			return fail(pb.Status_INTERNAL, role.ReasonInternal, err)
		}
	}
	unlock := v.leafLocks.lock(vmLockKey(name))
	defer func() {
		if unlock != nil {
			unlock()
		}
	}()
	// The VMM's CPU bandwidth: its vCPUs and a small allowance for its own
	// threads, set on the leaf before anything runs in it.
	if o := v.setVMCPUMax(gen, name, prof, sp.GetParams()); o != nil {
		return spawnOutcome{status: o.status, reason: o.reason, err: o.err, pidfd: -1, target: target}
	}
	var doneStart func()
	check := func() *leafOutcome {
		// An agent that died with its request in flight gets no VMM: the
		// start is abandoned while nothing has run, so a VM it never saw
		// started is never started behind its back.
		if gone := requesterGone(ctx); gone != nil && gone() && !guard.Off(guard.VMMVMRequesterGone) {
			o := leafFail(pb.Status_TIMEOUT, role.ReasonDeadline, errors.New("the requester is gone"))
			return &o
		}
		if r := v.vms.live(name); r != nil && !guard.Off(guard.VMMVMOneVMM) {
			o := leafFail(pb.Status_LEAF_BUSY, role.ReasonLeafPopulated, fmt.Errorf("the VM's VMM runs (pid %d)", r.pid))
			return &o
		}
		if o := v.claimForSpawn(gen, name, uid); o != nil {
			return o
		}
		if err := ctx.Err(); err != nil {
			o := leafFail(pb.Status_TIMEOUT, role.ReasonDeadline, err)
			return &o
		}
		// The agent's listener is non-blocking (a Go listener's): the VMM's
		// API server expects a blocking one. O_NONBLOCK belongs to the open
		// file description the agent shares, so it is cleared only here,
		// past every check and right before the start: a refused SPAWN
		// leaves the agent's listener as it was. Nothing else about the
		// socket changes (no bind, no listen).
		if !guard.Off(guard.VMMVMNonblockLast) {
			if err := clearNonblock(fds, prof); err != nil {
				o := leafFail(pb.Status_INTERNAL, role.ReasonInternal, err)
				return &o
			}
		}
		// Past every check: the start is in flight until its process is in
		// the leaf (and a scan lists it) or nothing started.
		doneStart = v.vms.markStarting(name)
		return nil
	}
	c, leaf, lo := v.startInLeaf(ctx, gen, pb.LeafKind_LEAF_KIND_VM, name, nil, check, func() (child, error) {
		return v.o.start(&startSpec{path: launcherExecPath, argv: argv, files: files})
	})
	// In this order: the process is in the VM's leaf (moved there and
	// verified before its gate opened; refused, it is killed before it
	// ran); the shared scan result is dropped, so no later scan answers from
	// a walk made before it; only then does the start stop being in flight.
	// A scan therefore lists the start, its process, or both, never neither.
	steps := []func(){
		func() {
			if c != nil {
				v.invalidateScan()
			}
		},
		func() {
			if doneStart != nil && !guard.Off(guard.VMMVMStartInFlight) {
				doneStart()
			}
		},
	}
	if guard.Off(guard.VMMVMStartScanOrder) {
		steps[0], steps[1] = steps[1], steps[0]
	}
	steps[0]()
	if v.betweenStartSteps != nil {
		v.betweenStartSteps()
	}
	steps[1]()
	closeFiles()
	if c == nil {
		return spawnOutcome{status: lo.status, reason: lo.reason, err: lo.err, pidfd: -1, target: target}
	}
	defer func() { _ = leaf.Close() }()
	if guard.Off(guard.VMMVMSpawnLockHeld) {
		unlock()
		unlock = nil
	}
	if v.afterVMStart != nil {
		v.afterVMStart()
	}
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

// cpuPeriod is the cgroup CPU bandwidth period (µs); cpuAllowance is the
// quota beyond one period per vCPU (half a CPU for the VMM's own threads).
const (
	cpuPeriod    = 100000
	cpuAllowance = cpuPeriod / 2
)

// setVMCPUMax writes the VM leaf's cpu.max from the spawn's vcpus parameter
// (a profile without one sets nothing); an absent leaf is the start's to
// refuse.
func (v *vmmBackend) setVMCPUMax(gen uint64, name string, prof *profile.Profile, params []*pb.SpawnParam) *leafOutcome {
	if guard.Off(guard.VMMVMLeafCPUMax) {
		return nil
	}
	idx := slices.IndexFunc(prof.Slots, func(s profile.Slot) bool { return s.Name == vcpusSlot })
	if idx < 0 {
		return nil
	}
	var vcpus uint64
	for _, p := range params {
		if int(p.GetSlot()) == idx {
			vcpus = p.GetNumber()
		}
	}
	if vcpus == 0 || vcpus > uint64(profile.MaxVCPUs) {
		o := leafFail(pb.Status_BAD_REQUEST, role.ReasonInvalid, errors.New("no vCPU count"))
		return &o
	}
	quota := vcpus*cpuPeriod + cpuAllowance
	return v.withVMLeaf(gen, name, func(leaf cgroupfs.Dir) *leafOutcome {
		// Never on a populated leaf: a SPAWN refused because the VM's VMM
		// runs must not change that VMM's bandwidth. Under the VM's lock no
		// start can populate the leaf between this read and the write.
		if !guard.Off(guard.VMMVMCPUMaxEmptyLeaf) {
			ev, err := cgroupfs.ReadEvents(leaf)
			if err != nil {
				o := leafFail(pb.Status_SCOPE_UNKNOWN, role.ReasonUnreadable, err)
				return &o
			}
			procs, err := cgroupfs.ReadProcs(leaf)
			if err != nil {
				o := leafFail(pb.Status_SCOPE_UNKNOWN, role.ReasonUnreadable, err)
				return &o
			}
			if ev.Populated || len(procs) != 0 {
				o := leafFail(pb.Status_LEAF_BUSY, role.ReasonLeafPopulated, errors.New("the leaf holds a process"))
				return &o
			}
		}
		if err := leaf.Write(layout.FileCPUMax, fmt.Sprintf("%d %d", quota, cpuPeriod)); err != nil {
			o := leafFail(pb.Status_INTERNAL, role.ReasonInternal, err)
			return &o
		}
		return nil
	})
}

// vcpusSlot is the typed parameter that names a VMM's vCPU count.
const vcpusSlot = "vcpus"

// withVMLeaf opens the VM leaf (the scope's generation checked) and runs fn;
// an absent leaf runs nothing (the start then refuses it).
func (v *vmmBackend) withVMLeaf(gen uint64, name string, fn func(cgroupfs.Dir) *leafOutcome) *leafOutcome {
	sd, bad := v.openScope(gen)
	if bad != nil {
		return bad
	}
	defer func() { _ = sd.Close() }()
	vms, err := sd.Open(layout.VMsDir)
	if err != nil {
		o := leafFail(pb.Status_SCOPE_UNKNOWN, role.ReasonUnreadable, err)
		return &o
	}
	defer func() { _ = vms.Close() }()
	leaf, err := vms.Open(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		o := leafFail(pb.Status_SCOPE_UNKNOWN, role.ReasonUnreadable, err)
		return &o
	}
	defer func() { _ = leaf.Close() }()
	return fn(leaf)
}

// requesterKey carries, in a SPAWN's context, whether its requester hung up.
type requesterKey struct{}

// withRequester returns ctx carrying gone.
func withRequester(ctx context.Context, gone func() bool) context.Context {
	return context.WithValue(ctx, requesterKey{}, gone)
}

// requesterGone returns ctx's requester check, or nil.
func requesterGone(ctx context.Context) func() bool {
	f, _ := ctx.Value(requesterKey{}).(func() bool)
	return f
}

// peerGone reports whether the peer of c hung up (or the socket failed).
func peerGone(c interface {
	SyscallConn() (syscall.RawConn, error)
}) bool {
	rc, err := c.SyscallConn()
	if err != nil {
		return true
	}
	gone := false
	if err := rc.Control(func(fd uintptr) {
		p := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLRDHUP}} // #nosec G115 -- a descriptor number
		n, err := unix.Poll(p, 0)
		gone = err != nil || (n > 0 && p[0].Revents&(unix.POLLHUP|unix.POLLRDHUP|unix.POLLERR) != 0)
	}); err != nil {
		return true
	}
	return gone
}

// clearNonblock clears O_NONBLOCK on the socket descriptors of a spawn.
func clearNonblock(fds []int, p *profile.Profile) error {
	for i, want := range p.FDs {
		if want.Kind != profile.FDSocket || guard.Off(guard.VMMVMListenerBlocking) {
			continue
		}
		fd := fds[stdioFDs+i]
		fl, err := unix.FcntlInt(uintptr(fd), unix.F_GETFL, 0) // #nosec G115 -- a descriptor number
		if err == nil && fl&unix.O_NONBLOCK != 0 {
			_, err = unix.FcntlInt(uintptr(fd), unix.F_SETFL, fl&^unix.O_NONBLOCK) // #nosec G115 -- a descriptor number
		}
		if err != nil {
			return fmt.Errorf("clear O_NONBLOCK on the API socket: %w", err)
		}
	}
	return nil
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

// adoptOne adopts the VMM pid of the VM name: a process that runs (every
// one of its uids) as the uid durably bound to name, and that is, once
// pinned by its pidfd, still the same process (its start time), still in
// name's leaf and still runs as that uid. Anything else is not adopted; it
// still makes a SPAWN of the VM find the leaf populated.
func (v *vmmBackend) adoptOne(name string, pid int) {
	checked := !guard.Off(guard.VMMVMAdoptChecked)
	bound, ok, err := v.vmUIDs.lookup(name)
	if checked && (err != nil || !ok) {
		return
	}
	leafPath := layout.ScopeCgroupPath + "/" + layout.VMsDir + "/" + name
	runsAs := func(p procInfo) bool {
		if !checked {
			return inRange(p.uids[0], v.cfg.VMUIDs)
		}
		for _, id := range p.uids {
			if id != bound {
				return false
			}
		}
		return true
	}
	before, err := readProc(v.o.Proc, pid)
	if err != nil || before.kernel || !runsAs(before) {
		return
	}
	f, err := v.o.watchPidfd(pid)
	if err != nil {
		return
	}
	after, err := readProc(v.o.Proc, pid)
	if err != nil || after.start != before.start || (checked && (after.cgroup != leafPath || !runsAs(after))) {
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
