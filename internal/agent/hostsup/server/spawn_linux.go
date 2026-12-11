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
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/cgroupfs"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/hostsup/hostsuppb"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/layout"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/role"
	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/agent/launcher/golden"
	"github.com/projectbeskar/virtrigaud/internal/agent/launcher/profile"
	"github.com/projectbeskar/virtrigaud/internal/agent/launcher/report"
)

// SPAWN kind HELPER starts one workload through the launcher, in its
// operation's helper leaf, as its reservation's slot uid (SPAWN kind VM is
// vm_linux.go's: the same launcher, descriptor checks, report and readiness
// sample, in the VM's leaf, as its bound uid). In order:
//
//  1. The request: a helper leaf named by the request's operation id, a
//     profile compiled into this build, its typed parameters, leaf limits
//     within the configured maxima, and as many descriptors as the
//     profile's map plus standard output and error.
//  2. The helper's own binary has not changed on disk.
//  3. The operation's reservation (its id must match; it is used once).
//  4. The descriptors: standard output and error write-only pipes; each
//     profile descriptor of its type and access mode; every regular file on
//     a configured pool's device and carrying exactly one named-user access
//     entry, for the slot uid (read from the descriptor; the helper never
//     writes on the agent's descriptors).
//  5. The launcher, verified against the pinned digest.
//  6. Under the leaf's lock: the leaf exists (created now if not) and is
//     unpopulated; the launcher is started in the helper's own cgroup, held
//     at its gate (its first action), moved into the leaf and verified
//     there (its /proc cgroup is the leaf's, the leaf holds only it), and
//     only then admitted (the gate's byte); otherwise it never ran, it is
//     killed and the answer is SPAWN_FAILED, READINESS_FAILED or LEAF_BUSY.
//  7. The launcher's report until its pipe's end: one ready record for this
//     profile, slot and descriptor count, from a shipped (not test) build,
//     naming the profile's compiled filter.
//  8. The child's state, through its pidfd and without reaping it: an exit
//     with status 127 (the launcher's failure) is SPAWN_FAILED; a running
//     child is sampled (readiness_linux.go) and any mismatch kills it.
//  9. The answer carries the pid, start time, slot uid, the readiness
//     report and a duplicate of the pidfd; the helper reaps the workload
//     and keeps its exit status for WAIT.

// Spawn bounds.
const (
	// reportTimeout bounds the wait for the launcher's report.
	reportTimeout = 10 * time.Second
	// maxReportRecords bounds the report stream read.
	maxReportRecords = 4
	// devNull is the workload's standard input.
	devNull = "/dev/null"
	// launcherFD is the launcher's descriptor in the child; its path there
	// is what the child executes.
	launcherFD = 4
	// launcherExecPath executes the verified launcher descriptor.
	launcherExecPath = "/proc/self/fd/4"
	// launcherArgv0 is the launcher's argv[0].
	launcherArgv0 = "vrtg-launcher"
	// stdioFDs are the standard output and error descriptors a SPAWN passes
	// before the profile's.
	stdioFDs = 2
)

// spawnOutcome is SPAWN's answer.
type spawnOutcome struct {
	status  pb.Status
	reason  string
	err     error
	started *pb.Started
	// pidfd is the descriptor sent with the answer (-1: none).
	pidfd  int
	target string
}

func spawnFail(s pb.Status, reason string, err error) spawnOutcome {
	return spawnOutcome{status: s, reason: reason, err: err, pidfd: -1}
}

// spawnProfile returns the profile a request names: compiled into this
// build and not test-only. A profile of a later version of the helper is
// NOT_YET; anything else is refused.
func spawnProfile(p pb.Profile, version uint32) (*profile.Profile, *spawnOutcome) {
	for _, prof := range profile.All() {
		if prof.TestOnly || uint32(prof.ID) != uint32(p) {
			continue
		}
		if uint32(prof.Version) != version {
			o := spawnFail(pb.Status_BAD_REQUEST, role.ReasonInvalid, fmt.Errorf("profile %s is version %d, not %d", prof.Name, prof.Version, version))
			return nil, &o
		}
		return &prof, nil
	}
	if p != pb.Profile_PROFILE_UNSPECIFIED {
		o := spawnFail(pb.Status_NOT_YET, role.ReasonProfile, fmt.Errorf("profile %s is not in this build", p))
		return nil, &o
	}
	o := spawnFail(pb.Status_BAD_REQUEST, role.ReasonInvalid, errors.New("no profile"))
	return nil, &o
}

// spawnArgs checks the typed parameters against the profile: every slot
// exactly once, a decimal within its range, an enum value by index. It
// returns the launcher's parameter arguments and the profile's rlimits
// with slot values resolved.
func spawnArgs(p *profile.Profile, params []*pb.SpawnParam) ([]string, map[profile.Resource]uint64, error) {
	if len(params) != len(p.Slots) {
		return nil, nil, fmt.Errorf("%d parameters for %d slots", len(params), len(p.Slots))
	}
	vals := make([]string, len(p.Slots))
	nums := make([]uint64, len(p.Slots))
	seen := make([]bool, len(p.Slots))
	for _, sp := range params {
		i := int(sp.GetSlot())
		if i >= len(p.Slots) || seen[i] {
			return nil, nil, fmt.Errorf("parameter slot %d unknown or repeated", sp.GetSlot())
		}
		seen[i] = true
		s := p.Slots[i]
		switch v := sp.GetValue().(type) {
		case *pb.SpawnParam_Number:
			if s.Type != profile.SlotDecimal || v.Number < s.Min || v.Number > s.Max {
				return nil, nil, fmt.Errorf("parameter %s: %d is not a decimal in its range", s.Name, v.Number)
			}
			vals[i], nums[i] = strconv.FormatUint(v.Number, 10), v.Number
		case *pb.SpawnParam_EnumValue:
			if s.Type != profile.SlotEnum || int(v.EnumValue) >= len(s.Values) {
				return nil, nil, fmt.Errorf("parameter %s: enum value %d", s.Name, v.EnumValue)
			}
			vals[i] = s.Values[v.EnumValue]
		default:
			return nil, nil, fmt.Errorf("parameter %s has no value", s.Name)
		}
	}
	args := make([]string, 0, len(p.Slots))
	for i, s := range p.Slots {
		args = append(args, "--p-"+s.Name+"="+vals[i])
	}
	rl := map[profile.Resource]uint64{}
	for _, r := range p.Rlimits {
		var slot uint64
		if r.Slot != "" {
			i := slices.IndexFunc(p.Slots, func(s profile.Slot) bool { return s.Name == r.Slot })
			if i < 0 {
				return nil, nil, fmt.Errorf("rlimit slot %s unknown", r.Slot)
			}
			slot = nums[i]
		}
		// The launcher computes the same (slot << shift) + value.
		v, ok := profile.RlimitValue(r, slot)
		if !ok {
			return nil, nil, fmt.Errorf("rlimit %d overflows", r.Resource)
		}
		rl[r.Resource] = v
	}
	return args, rl, nil
}

// leafLocks are the per-leaf locks of SPAWN, freed when unused.
type leafLocks struct {
	mu sync.Mutex
	m  map[string]*leafLock
}

type leafLock struct {
	sync.Mutex
	refs int
}

// lock takes name's lock and returns its release.
func (l *leafLocks) lock(name string) func() {
	l.mu.Lock()
	if l.m == nil {
		l.m = map[string]*leafLock{}
	}
	k, ok := l.m[name]
	if !ok {
		k = &leafLock{}
		l.m[name] = k
	}
	k.refs++
	l.mu.Unlock()
	k.Lock()
	return func() {
		k.Unlock()
		l.mu.Lock()
		k.refs--
		if k.refs == 0 {
			delete(l.m, name)
		}
		l.mu.Unlock()
	}
}

// spawn serves SPAWN. fds are the request's descriptors (the caller closes
// them after the answer).
func (v *vmmBackend) spawn(ctx context.Context, gen uint64, opID []byte, sp *pb.Spawn, fds []int) spawnOutcome {
	if v.draining.Load() {
		return spawnFail(pb.Status_BUSY, role.ReasonDraining, nil)
	}
	if kindOf(sp.GetKind()) == layout.KindVM {
		return v.spawnVM(ctx, gen, sp, fds)
	}
	name, prof, args, rl, bad := v.checkSpawn(opID, sp, len(fds))
	if bad != nil {
		return *bad
	}
	if v.filterErr != nil {
		return spawnFail(pb.Status_INTERNAL, role.ReasonInternal, v.filterErr)
	}
	target := layout.HelpersDir + "/" + name
	if v.selfErr != nil {
		o := spawnFail(pb.Status_LAUNCHER_UNVERIFIED, role.ReasonHelperIdentity, v.selfErr)
		o.target = target
		return o
	}
	if v.self.changed() {
		v.startDrain()
		o := spawnFail(pb.Status_LAUNCHER_UNVERIFIED, role.ReasonHelperChanged, errors.New("the helper's binary changed on disk"))
		o.target = target
		return o
	}
	var op opKey
	copy(op[:], opID)
	res, so := v.slots.claim(op, sp.GetReservationId())
	if so != nil {
		return spawnOutcome{status: so.status, reason: so.reason, err: so.err, pidfd: -1, target: target}
	}
	out := v.spawnClaimed(ctx, gen, name, prof, args, rl, sp, fds, res)
	out.target = target
	return out
}

// checkSpawn checks a SPAWN request (step 1).
func (v *vmmBackend) checkSpawn(opID []byte, sp *pb.Spawn, nfds int) (string, *profile.Profile, []string, map[profile.Resource]uint64, *spawnOutcome) {
	fail := func(s pb.Status, reason string, err error) (string, *profile.Profile, []string, map[profile.Resource]uint64, *spawnOutcome) {
		o := spawnFail(s, reason, err)
		return "", nil, nil, nil, &o
	}
	if kindOf(sp.GetKind()) != layout.KindHelper {
		return fail(pb.Status_BAD_REQUEST, role.ReasonInvalid, errors.New("no leaf kind"))
	}
	name, err := layout.HelperLeafName(opID)
	if err != nil {
		return fail(pb.Status_BAD_REQUEST, role.ReasonInvalid, err)
	}
	if sp.GetLeaf() != name || sp.GetVmUid() != 0 {
		return fail(pb.Status_BAD_REQUEST, role.ReasonInvalid, errors.New("a helper workload runs in its operation's leaf, with no VM uid"))
	}
	prof, bad := spawnProfile(sp.GetProfile(), sp.GetProfileVersion())
	if bad != nil {
		return "", nil, nil, nil, bad
	}
	// A VM's profile (its VMM) never runs as a slot uid in a helper leaf.
	if prof.UIDSource != profile.UIDHelperSlot && !guard.Off(guard.VMMSpawnProfileKind) {
		return fail(pb.Status_BAD_REQUEST, role.ReasonInvalid, fmt.Errorf("profile %s does not run as a slot uid", prof.Name))
	}
	args, rl, err := spawnArgs(prof, sp.GetParams())
	if err != nil {
		return fail(pb.Status_BAD_REQUEST, role.ReasonInvalid, err)
	}
	l := sp.GetLimits()
	if l.GetRlimitAs() != 0 || l.GetRlimitCpuS() != 0 || l.GetRlimitFsize() != 0 {
		return fail(pb.Status_BAD_REQUEST, role.ReasonInvalid, errors.New("the profile fixes the resource limits"))
	}
	if _, _, bad := v.limits(&pb.LeafLimits{MemoryMax: l.GetMemoryMax(), PidsMax: l.GetPidsMax()}); bad != nil {
		return fail(bad.status, bad.reason, bad.err)
	}
	if int(sp.GetFdCount()) != nfds || nfds != stdioFDs+len(prof.FDs) {
		return fail(pb.Status_BAD_REQUEST, role.ReasonFDMap, fmt.Errorf("%d descriptors (fd_count %d) for a map of %d", nfds, sp.GetFdCount(), stdioFDs+len(prof.FDs)))
	}
	return name, prof, args, rl, nil
}

// spawnClaimed runs a SPAWN that holds its reservation (steps 4 to 9).
func (v *vmmBackend) spawnClaimed(ctx context.Context, gen uint64, name string, prof *profile.Profile, args []string,
	rl map[profile.Resource]uint64, sp *pb.Spawn, fds []int, res *reservation) spawnOutcome {
	started := false
	defer func() {
		if !started {
			v.slots.unclaim(res)
		}
	}()
	if bad := v.checkFDs(fds, prof, res.uid); bad != nil {
		return *bad
	}
	launcher, err := v.o.verifyLauncher()
	if err != nil {
		// Only a launcher that verified before and fails now changed: the
		// helper drains for a restart with the binary that pins the new
		// one. One that never verified (none pinned, not installed) is
		// refused without a restart, which could not fix it.
		if v.launcherVerified.Load() {
			v.startDrain()
		}
		return spawnFail(pb.Status_LAUNCHER_UNVERIFIED, role.ReasonLauncherDigest, err)
	}
	v.launcherVerified.Store(true)
	defer func() { _ = launcher.Close() }()
	files, rd, closeFiles, err := v.childFiles(launcher, fds)
	if err != nil {
		return spawnFail(pb.Status_INTERNAL, role.ReasonInternal, err)
	}
	defer func() { _ = rd.Close() }()
	argv := append([]string{launcherArgv0, "--profile=" + prof.Name, "--version=" + strconv.Itoa(int(prof.Version)),
		"--uid=" + strconv.FormatUint(uint64(res.uid), 10), "--gid=" + strconv.FormatUint(uint64(res.uid), 10)}, args...)
	limits := &pb.LeafLimits{MemoryMax: sp.GetLimits().GetMemoryMax(), PidsMax: sp.GetLimits().GetPidsMax()}
	// Right before the start, under the leaf's lock: the operation's
	// helpers were not killed meanwhile and the request's time is not up.
	check := func() *leafOutcome {
		if v.slots.killed(res) {
			o := leafFail(pb.Status_NO_RESERVATION, role.ReasonReservation, errors.New("the operation's helpers were killed"))
			return &o
		}
		if err := ctx.Err(); err != nil {
			o := leafFail(pb.Status_TIMEOUT, role.ReasonDeadline, err)
			return &o
		}
		return nil
	}
	c, leaf, lo := v.startInLeaf(ctx, gen, pb.LeafKind_LEAF_KIND_HELPER, name, limits, check, func() (child, error) {
		return v.o.start(&startSpec{path: launcherExecPath, argv: argv, files: files})
	})
	closeFiles()
	if c == nil {
		return spawnOutcome{status: lo.status, reason: lo.reason, err: lo.err, pidfd: -1}
	}
	defer func() { _ = leaf.Close() }()
	// A process ran under the slot: from here the reservation is used, and
	// the workload is reaped whatever the answer.
	started = true
	w := &workload{pid: c.PID(), done: make(chan struct{})}
	v.slots.started(res, w)
	if lo.status != pb.Status_OK {
		v.killChild(ctx, c, leaf)
		v.reap(c, w)
		return spawnOutcome{status: lo.status, reason: lo.reason, err: lo.err, pidfd: -1}
	}
	exp := readyExpectation{uid: res.uid, cgroup: layout.ScopeCgroupPath + "/" + layout.HelpersDir + "/" + name}
	out := v.awaitReady(ctx, c, prof, rl, exp, rd)
	if out.status != pb.Status_OK {
		v.killChild(ctx, c, leaf)
		v.reap(c, w)
		return out
	}
	pidfd, err := c.DupPidFD()
	if err != nil {
		v.killChild(ctx, c, leaf)
		v.reap(c, w)
		return spawnFail(pb.Status_INTERNAL, role.ReasonInternal, err)
	}
	v.reap(c, w)
	out.pidfd = pidfd
	return out
}

// childFiles builds the child's descriptors: /dev/null, standard output and
// error, the report pipe's write end, the launcher, the profile's
// descriptors. They are duplicates of the request's (the caller keeps and
// closes those); close closes every one after the start. rd is the report
// pipe's read end.
func (v *vmmBackend) childFiles(launcher *os.File, fds []int) (files []*os.File, rd *os.File, closeFiles func(), err error) {
	var owned []*os.File
	closeFiles = func() {
		for _, f := range owned {
			_ = f.Close()
		}
		owned = nil
	}
	null, err := os.Open(devNull)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("open %s: %w", devNull, err)
	}
	owned = append(owned, null)
	rd, wr, err := os.Pipe()
	if err != nil {
		closeFiles()
		return nil, nil, nil, fmt.Errorf("report pipe: %w", err)
	}
	owned = append(owned, wr)
	dup := func(fd int) (*os.File, error) {
		d, err := unix.FcntlInt(uintptr(fd), unix.F_DUPFD_CLOEXEC, 0) // #nosec G115 -- a descriptor number
		if err != nil {
			return nil, err
		}
		f := os.NewFile(uintptr(d), "spawn")
		owned = append(owned, f)
		return f, nil
	}
	files = []*os.File{null}
	for _, fd := range fds[:stdioFDs] {
		f, err := dup(fd)
		if err != nil {
			_ = rd.Close()
			closeFiles()
			return nil, nil, nil, fmt.Errorf("duplicate a descriptor: %w", err)
		}
		files = append(files, f)
	}
	files = append(files, wr, launcher)
	for _, fd := range fds[stdioFDs:] {
		f, err := dup(fd)
		if err != nil {
			_ = rd.Close()
			closeFiles()
			return nil, nil, nil, fmt.Errorf("duplicate a descriptor: %w", err)
		}
		files = append(files, f)
	}
	return files, rd, closeFiles, nil
}

// startInLeaf starts a child in a leaf under the leaf's lock: a helper leaf
// is created (or re-limited), a VM leaf must exist (CREATE_LEAF made it and
// set its limits); either must be unpopulated. The child starts held at its
// gate in the helper's own cgroup; it is moved into the leaf, verified there
// (its /proc cgroup is the leaf's, and the leaf holds only it) and only then
// admitted (admit), so nothing of the launcher runs outside the leaf. It
// returns the child (nil when nothing started) and the open leaf (to kill
// it later; the caller closes it), with the outcome: OK, or the refusal (a
// child that started but was refused is returned too, never admitted, for
// the caller to kill and reap).
func (v *vmmBackend) startInLeaf(ctx context.Context, gen uint64, kind pb.LeafKind, name string, limits *pb.LeafLimits, check func() *leafOutcome,
	start func() (child, error)) (child, cgroupfs.Dir, leafOutcome) {
	vm := kindOf(kind) == layout.KindVM
	atomic := !guard.Off(guard.HelperSpawnLeafAtomic)
	switch {
	case vm:
		// The caller (spawnVM) holds the VM leaf's lock, which serialises
		// the whole start, readiness included, with KILL_LEAF, REMOVE_LEAF,
		// CREATE_LEAF and SPAWN of the VM; KILL_HELPERS does not concern it.
	case atomic:
		defer v.leafLocks.lock(name)()
		// KILL_HELPERS of every operation holds the gate exclusively.
		v.startGate.RLock()
		defer v.startGate.RUnlock()
	}
	parentName := layout.HelpersDir
	if vm {
		parentName = layout.VMsDir
		if guard.Off(guard.VMMVMLeafExists) && v.cfg.VMLeaves != nil {
			// Under the VM's lock, which this start holds.
			_ = v.createVMLeafLocked(gen, layout.VMsDir, name, 0, v.cfg.VMLeaves.MemoryMaxBytes, v.cfg.VMLeaves.PidsMax, 0)
		}
	} else if o := v.createLeaf(gen, &pb.CreateLeaf{Kind: pb.LeafKind_LEAF_KIND_HELPER, Name: name, Limits: limits}); o.status != pb.Status_OK {
		return nil, nil, o
	}
	sd, bad := v.openScope(gen)
	if bad != nil {
		return nil, nil, *bad
	}
	defer func() { _ = sd.Close() }()
	parent, err := sd.Open(parentName)
	if err != nil {
		return nil, nil, leafFail(pb.Status_SCOPE_UNKNOWN, role.ReasonUnreadable, err)
	}
	defer func() { _ = parent.Close() }()
	leaf, err := parent.Open(name)
	if vm && errors.Is(err, os.ErrNotExist) {
		return nil, nil, leafFail(pb.Status_LEAF_UNKNOWN, role.ReasonLeafMissing, errors.New("the VM's leaf does not exist (CREATE_LEAF first)"))
	}
	if err != nil {
		return nil, nil, leafFail(pb.Status_SCOPE_UNKNOWN, role.ReasonUnreadable, err)
	}
	keep := false
	defer func() {
		if !keep {
			_ = leaf.Close()
		}
	}()
	ev, err := cgroupfs.ReadEvents(leaf)
	if err != nil {
		return nil, nil, leafFail(pb.Status_SCOPE_UNKNOWN, role.ReasonUnreadable, err)
	}
	procs, err := cgroupfs.ReadProcs(leaf)
	if err != nil {
		return nil, nil, leafFail(pb.Status_SCOPE_UNKNOWN, role.ReasonUnreadable, err)
	}
	if ev.Populated || len(procs) != 0 {
		return nil, nil, leafFail(pb.Status_LEAF_BUSY, role.ReasonLeafPopulated, errors.New("the leaf holds a process"))
	}
	if check != nil && (atomic || vm) {
		if o := check(); o != nil {
			return nil, nil, *o
		}
	}
	c, err := start()
	if err != nil {
		return nil, nil, leafFail(pb.Status_SPAWN_FAILED, role.ReasonExec, err)
	}
	keep = true
	if o := v.admit(c, leaf, layout.ScopeCgroupPath+"/"+parentName+"/"+name); o != nil {
		return c, leaf, *o
	}
	return c, leaf, leafOutcome{status: pb.Status_OK}
}

// admit moves the child, held at its gate, into the leaf, verifies that it
// is there and alone, and only then opens its gate. The child is pinned (a
// child this helper has not reaped, with a pidfd), so its pid names it
// throughout. Any failure leaves the gate shut (the caller kills and reaps
// the child, which never ran).
func (v *vmmBackend) admit(c child, leaf cgroupfs.Dir, cgroup string) *leafOutcome {
	pid := c.PID()
	if err := leaf.Write(layout.FileProcs, strconv.Itoa(pid)); err != nil {
		o := leafFail(pb.Status_SPAWN_FAILED, role.ReasonExec, fmt.Errorf("move the launcher into its leaf: %w", err))
		return &o
	}
	if !guard.Off(guard.SpawnGateVerifiedFirst) {
		p, err := readProc(v.o.Proc, pid)
		if err != nil || p.cgroup != cgroup {
			o := leafFail(pb.Status_READINESS_FAILED, role.ReasonReadiness, fmt.Errorf("the launcher is in %q, not its leaf %q (%v)", p.cgroup, cgroup, err))
			return &o
		}
		procs, err := cgroupfs.ReadProcs(leaf)
		if err != nil {
			o := leafFail(pb.Status_SCOPE_UNKNOWN, role.ReasonUnreadable, err)
			return &o
		}
		if len(procs) != 1 || procs[0] != pid {
			o := leafFail(pb.Status_LEAF_BUSY, role.ReasonLeafPopulated, fmt.Errorf("the leaf holds %v, not only the new process %d", procs, pid))
			return &o
		}
	}
	if err := c.Admit(); err != nil {
		o := leafFail(pb.Status_SPAWN_FAILED, role.ReasonExec, err)
		return &o
	}
	return nil
}

// killChild kills a refused child and its leaf. The pidfd kill is a first
// attempt only: once the launcher dropped to the workload's uid (a slot uid,
// or a VM uid for a VMM), the helper, which holds no CAP_KILL, may not signal
// it (EPERM). The leaf's cgroup.kill needs no capability (only write access
// to the file) and kills whatever runs in the leaf, so it is what makes the
// kill certain.
func (v *vmmBackend) killChild(ctx context.Context, c child, leaf cgroupfs.Dir) {
	if guard.Off(guard.SpawnRefusedKilled) {
		return
	}
	// A child refused before its admission is still the helper's uid (it
	// waits at its gate as root): its pidfd kill succeeds, and it may not be
	// in the leaf yet, so the leaf's kill alone would not reach it.
	_ = c.Kill()
	if leaf != nil {
		// The request's deadline may be what refused the child: the kill
		// gets its own bound.
		kctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), killMargin)
		defer cancel()
		_ = v.killAndWait(kctx, leaf, killMargin)
	}
}

// killMargin bounds the wait for a refused child's leaf to empty: the
// leaf's cgroup.kill ends every process in it at once.
const killMargin = 2 * time.Second

// reap reaps c in the background and records its exit in w. The goroutine
// ends when the child exits: every refused child was killed, and every
// running workload lives in a leaf the agent kills at its deadline.
func (v *vmmBackend) reap(c child, w *workload) {
	go func() {
		res, err := c.Reap()
		c.Release()
		if err != nil || res == nil {
			// Not expected for a child of this process; the exit is
			// recorded as unknown (no status, no signal) rather than lost.
			res = &pb.WaitResult{Exited: true, ExitCode: -1}
		}
		v.slots.reaped(w, res)
	}()
}

// readyExpectation is who a started workload must be: its uid (also its
// primary group), its supplementary group (0: none) and its leaf's cgroup
// path.
type readyExpectation struct {
	uid, sgid uint32
	cgroup    string
}

// awaitReady reads the launcher's report and corroborates it with the
// child's state (steps 7 and 8).
func (v *vmmBackend) awaitReady(ctx context.Context, c child, prof *profile.Profile,
	rl map[profile.Resource]uint64, exp readyExpectation, rd *os.File) spawnOutcome {
	uid := exp.uid
	dl := time.Now().Add(reportTimeout) // I/O deadlines run on the wall clock
	if d, ok := ctx.Deadline(); ok && d.Before(dl) {
		dl = d
	}
	_ = rd.SetReadDeadline(dl)
	b, err := io.ReadAll(io.LimitReader(rd, maxReportRecords*report.Size+1))
	if err != nil {
		return spawnFail(pb.Status_SPAWN_FAILED, role.ReasonExec, fmt.Errorf("launcher report: %w", err))
	}
	recs, err := report.Decode(b)
	if err != nil {
		return spawnFail(pb.Status_SPAWN_FAILED, role.ReasonExec, err)
	}
	rec, err := report.ExecAttempted(recs)
	if err != nil {
		return spawnFail(pb.Status_SPAWN_FAILED, role.ReasonExec, err)
	}
	if err := v.checkRecord(rec, prof, exp); err != nil {
		return spawnFail(pb.Status_READINESS_FAILED, role.ReasonReadiness, err)
	}
	// The report alone means only that the exec was attempted: corroborate
	// with the child, which is not reaped, so its pid is still its own.
	e := readinessExpect{
		pid: c.PID(), uid: uid, gid: uid, minFilters: v.o.seccompFilters + 1, cgroup: exp.cgroup, rlimits: rl,
	}
	if exp.sgid != 0 {
		e.groups = []uint32{exp.sgid}
	}
	sample, serr := sampleReadiness(v.o.Proc, e)
	st, perr := c.Peek()
	switch {
	case perr != nil:
		return spawnFail(pb.Status_INTERNAL, role.ReasonInternal, perr)
	case st != nil && st.GetExitCode() == launcherFailExit && st.GetSignal() == 0:
		return spawnFail(pb.Status_SPAWN_FAILED, role.ReasonExec, errors.New("the launcher exited with status 127"))
	case serr != nil && !errors.Is(serr, errNotSampled):
		return spawnFail(pb.Status_READINESS_FAILED, role.ReasonReadiness, serr)
	case serr != nil && readinessRequired(prof):
		return spawnFail(pb.Status_READINESS_FAILED, role.ReasonReadiness, serr)
	case st != nil && readinessRequired(prof):
		// A long-lived workload (a VMM) must be seen running: one that
		// already exited is not started.
		return spawnFail(pb.Status_READINESS_FAILED, role.ReasonReadiness, fmt.Errorf("%w: the workload exited before it was sampled running", errReadiness))
	}
	sampled := serr == nil && st == nil
	return spawnOutcome{status: pb.Status_OK, reason: role.ReasonNone, pidfd: -1, started: &pb.Started{
		Pid: int32(c.PID()), StartTime: sample.startTime, SlotUid: uid, // #nosec G115 -- a pid fits in int32
		Readiness: &pb.ReadinessReport{
			FilterSha256: rec.FilterSHA256[:], FilterId: v.filterIDs[prof.Key()],
			LandlockAbi: rec.LandlockABI, PostExecSampled: sampled,
		},
	}}
}

// launcherFailExit is the launcher's exit status when a step fails.
const launcherFailExit = 127

// readinessRequired reports whether a profile's workload must be sampled
// running: short-lived helper workloads (a converter that may finish before
// the sample) proceed on the report when they already exited.
func readinessRequired(p *profile.Profile) bool { return p.UIDSource != profile.UIDHelperSlot }

// minLandlockABI is the lowest Landlock ABI a profile that requires
// Landlock may run under: ABI 3 is the first that governs truncation, so
// below it a workload could truncate any file it may open for writing.
const minLandlockABI uint32 = 3

// checkRecord checks the ready record against the request: this profile,
// the workload's ids and supplementary group, the descriptor and asset
// counts, a shipped build, the profile's compiled filter, and for a profile
// that requires Landlock at least minLandlockABI enforced.
func (v *vmmBackend) checkRecord(r *report.Record, p *profile.Profile, exp readyExpectation) error {
	want, ok := v.filters[p.Key()]
	ngroups := uint32(0)
	if exp.sgid != 0 {
		ngroups = 1
	}
	groupsBad := (r.NGroups != ngroups || r.SGID != exp.sgid || int(r.NAssets) != len(p.Assets)) && !guard.Off(guard.VMMVMReportGroups)
	switch {
	case r.ProfileID != p.ID || r.ProfileVersion != p.Version:
		return fmt.Errorf("%w: the report names profile %d/%d", errReadiness, r.ProfileID, r.ProfileVersion)
	case r.UID != exp.uid || r.GID != exp.uid || groupsBad:
		return fmt.Errorf("%w: the report names uid %d gid %d, %d groups (%d) and %d assets", errReadiness, r.UID, r.GID,
			r.NGroups, r.SGID, r.NAssets)
	case int(r.NFDs) != len(p.FDs):
		return fmt.Errorf("%w: the report names %d descriptors", errReadiness, r.NFDs)
	case r.Flags&report.FlagTestBuild != 0:
		return fmt.Errorf("%w: the launcher is a test build", errReadiness)
	case !ok || r.FilterSHA256 != want:
		return fmt.Errorf("%w: the report names another filter", errReadiness)
	case p.Landlock.Required && r.LandlockABI < minLandlockABI && !guard.Off(guard.VMMSpawnLandlockABI):
		return fmt.Errorf("%w: the report names Landlock ABI %d, below %d", errReadiness, r.LandlockABI, minLandlockABI)
	}
	return nil
}

// profileFilters returns the compiled filter digest and id of every
// profile the helper may spawn, from the launcher's golden files.
func profileFilters() (map[string][32]byte, map[string]string, error) {
	sums, ids := map[string][32]byte{}, map[string]string{}
	for _, p := range profile.All() {
		if p.TestOnly {
			continue
		}
		f, err := golden.Load(strings.TrimSuffix(golden.FileName(p.Name, p.Version), ".json"))
		if err != nil {
			return nil, nil, err
		}
		b, err := hex.DecodeString(f.SHA256)
		if err != nil || len(b) != 32 {
			return nil, nil, fmt.Errorf("golden %s: a malformed filter digest", p.Key())
		}
		var s [32]byte
		copy(s[:], b)
		sums[p.Key()], ids[p.Key()] = s, f.FilterID
	}
	return sums, ids, nil
}

// checkFDs checks the request's descriptors against the profile's map
// (step 4).
func (v *vmmBackend) checkFDs(fds []int, p *profile.Profile, uid uint32) *spawnOutcome {
	fail := func(s pb.Status, reason string, err error) *spawnOutcome {
		o := spawnFail(s, reason, err)
		return &o
	}
	// Standard output and error are pipes the agent drains, for every
	// workload, a VMM's serial console and log included: a regular file
	// would let the workload fill a file system (it may also clear
	// O_APPEND on it), whereas a pipe nobody drains only fails the writer
	// (EAGAIN on the non-blocking write ends the agent hands over; a
	// blocking one would stall only the writer). A non-blocking write-only
	// pipe is accepted, and the start never changes the flag.
	for i, fd := range fds[:stdioFDs] {
		err := fdShape(fd, profile.FDPipe, profile.AccessWrite)
		if err != nil {
			return fail(pb.Status_BAD_REQUEST, role.ReasonFDMap, fmt.Errorf("standard stream %d: %w", i+1, err))
		}
	}
	var devs map[uint64]bool
	for i, want := range p.FDs {
		fd := fds[stdioFDs+i]
		if err := fdShape(fd, want.Kind, want.Access); err != nil {
			return fail(pb.Status_BAD_REQUEST, role.ReasonFDMap, fmt.Errorf("profile descriptor %d: %w", profile.FirstProfileFD+i, err))
		}
		if want.Kind == profile.FDSocket && !guard.Off(guard.VMMVMSocketListener) {
			if err := unixListener(fd); err != nil {
				return fail(pb.Status_BAD_REQUEST, role.ReasonFDMap, fmt.Errorf("profile descriptor %d: %w", profile.FirstProfileFD+i, err))
			}
		}
		if want.Kind != profile.FDRegular && want.Kind != profile.FDDirectory {
			continue
		}
		if devs == nil {
			var err error
			if devs, err = v.o.PoolDevices(); err != nil {
				return fail(pb.Status_INTERNAL, role.ReasonInternal, err)
			}
		}
		var st unix.Stat_t
		if err := unix.Fstat(fd, &st); err != nil {
			return fail(pb.Status_BAD_REQUEST, role.ReasonFDMap, err)
		}
		if !devs[st.Dev] {
			return fail(pb.Status_TARGET_MISMATCH, role.ReasonTarget, fmt.Errorf("profile descriptor %d is not on a configured pool", profile.FirstProfileFD+i))
		}
		if guard.Off(guard.SlotACLRequired) {
			continue
		}
		acl, err := v.o.getACL(fd)
		if err == nil {
			need := aclNeeded(want.Access)
			if want.Kind == profile.FDDirectory {
				// A VM's binding directory: searchable by the VM uid, and
				// by nobody else but its owner.
				need = aclSearch
			}
			err = aclExactlyOne(acl, uid, need)
		}
		if err != nil {
			return fail(pb.Status_TARGET_MISMATCH, role.ReasonSlotACL, fmt.Errorf("profile descriptor %d: %w", profile.FirstProfileFD+i, err))
		}
	}
	return nil
}

// fdShape checks a descriptor's type and access mode (an O_PATH descriptor
// is none).
func fdShape(fd int, kind profile.FDKind, access profile.Access) error {
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return err
	}
	fl, err := unix.FcntlInt(uintptr(fd), unix.F_GETFL, 0) // #nosec G115 -- a descriptor number
	if err != nil {
		return err
	}
	switch {
	case kind == profile.FDRegular && st.Mode&unix.S_IFMT != unix.S_IFREG:
		return errors.New("not a regular file")
	case kind == profile.FDPipe && st.Mode&unix.S_IFMT != unix.S_IFIFO:
		return errors.New("not a pipe")
	case kind == profile.FDSocket && st.Mode&unix.S_IFMT != unix.S_IFSOCK:
		return errors.New("not a socket")
	case kind == profile.FDDirectory && st.Mode&unix.S_IFMT != unix.S_IFDIR:
		return errors.New("not a directory")
	case fl&unix.O_PATH != 0:
		return errors.New("an O_PATH descriptor")
	case fl&unix.O_ACCMODE != int(access):
		return fmt.Errorf("access mode %d, want %d", fl&unix.O_ACCMODE, access)
	}
	return nil
}

// unixListener checks a socket descriptor: a listening AF_UNIX stream
// socket (the VMM's API socket, which it accepts on and never binds).
func unixListener(fd int) error {
	for _, c := range []struct {
		opt, want int
		what      string
	}{
		{unix.SO_DOMAIN, unix.AF_UNIX, "AF_UNIX"}, {unix.SO_TYPE, unix.SOCK_STREAM, "a stream socket"},
		{unix.SO_ACCEPTCONN, 1, "listening"},
	} {
		v, err := unix.GetsockoptInt(fd, unix.SOL_SOCKET, c.opt)
		if err != nil {
			return fmt.Errorf("read the socket's options: %w", err)
		}
		if v != c.want {
			return fmt.Errorf("the socket is not %s", c.what)
		}
	}
	return nil
}

// POSIX access ACLs (the system.posix_acl_access extended attribute).
const (
	aclXattr    = "system.posix_acl_access"
	aclVersion  = 2
	aclUserObj  = 0x01
	aclUser     = 0x02
	aclGroupObj = 0x04
	aclGroup    = 0x08
	aclMask     = 0x10
	aclOther    = 0x20
	aclEntry    = 8
	aclHeader   = 4
	maxACL      = 4096
)

// getACL reads a descriptor's access ACL.
func getACL(fd int) ([]byte, error) {
	buf := make([]byte, maxACL)
	n, err := unix.Fgetxattr(fd, aclXattr, buf)
	if errors.Is(err, unix.ENODATA) {
		return nil, errors.New("no access ACL")
	}
	if err != nil {
		return nil, fmt.Errorf("read the access ACL: %w", err)
	}
	return buf[:n], nil
}

// The permission bits of an ACL entry.
const (
	aclRead   = 4
	aclWrite  = 2
	aclSearch = 1
)

// aclNeeded is the most an ACL may grant the slot for a descriptor's
// access mode.
func aclNeeded(a profile.Access) uint16 {
	switch a {
	case profile.AccessRead:
		return aclRead
	case profile.AccessWrite:
		return aclWrite
	}
	return aclRead | aclWrite
}

// slotACL checks an access ACL: exactly one named-user entry, for uid, no
// named-group entry, the owning group and others granted nothing, and the
// named user and the mask granting at most what the descriptor's access
// mode needs. So the file is reachable by the slot uid and by its owner,
// and by nobody else, through the ACL or the group and other bits (with a
// mask, the mode's group bits are the mask).
func slotACL(b []byte, uid uint32, access profile.Access) error {
	return aclExactlyOne(b, uid, aclNeeded(access))
}

// aclExactlyOne is slotACL with the most the entry and the mask may grant.
func aclExactlyOne(b []byte, uid uint32, need uint16) error {
	if len(b) < aclHeader || (len(b)-aclHeader)%aclEntry != 0 || binary.LittleEndian.Uint32(b) != aclVersion {
		return errors.New("a malformed access ACL")
	}
	users := 0
	for off := aclHeader; off < len(b); off += aclEntry {
		tag, perm := binary.LittleEndian.Uint16(b[off:]), binary.LittleEndian.Uint16(b[off+2:])
		switch tag {
		case aclUser:
			users++
			if id := binary.LittleEndian.Uint32(b[off+4:]); id != uid {
				return fmt.Errorf("a named-user entry for uid %d, not the slot's %d", id, uid)
			}
			if perm&^need != 0 {
				return fmt.Errorf("the slot's entry grants %o, more than %o", perm, need)
			}
		case aclGroup:
			return errors.New("a named-group entry")
		case aclGroupObj, aclOther:
			if perm != 0 {
				return fmt.Errorf("the owning group or others are granted %o", perm)
			}
		case aclMask:
			if perm&^need != 0 {
				return fmt.Errorf("the mask grants %o, more than %o", perm, need)
			}
		case aclUserObj:
		default:
			return fmt.Errorf("an unknown ACL entry tag %#x", tag)
		}
	}
	if users != 1 {
		return fmt.Errorf("%d named-user entries, want exactly one for the slot uid %d", users, uid)
	}
	return nil
}

// wait serves WAIT: the operation's exit status, kept until the slot is
// released, or "running" once timeout passes.
func (v *vmmBackend) wait(ctx context.Context, opID []byte, req *pb.Wait) (*pb.WaitResult, *slotOutcome) {
	if len(opID) != len(opKey{}) {
		return nil, slotFail(pb.Status_BAD_REQUEST, role.ReasonInvalid, errors.New("WAIT needs an operation id"))
	}
	d := time.Duration(req.GetTimeoutMs()) * time.Millisecond
	if d > role.MaxWaitTimeout {
		return nil, slotFail(pb.Status_OUT_OF_RANGE, role.ReasonRange, fmt.Errorf("a %v wait", d))
	}
	var op opKey
	copy(op[:], opID)
	w, so := v.slots.workloadOf(op)
	if so != nil {
		return nil, so
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-w.done:
		return v.slots.collect(op, w), nil
	case <-t.C:
	case <-ctx.Done():
	}
	return &pb.WaitResult{}, nil
}

// reserve serves RESERVE_SLOT.
func (v *vmmBackend) reserve(opID []byte) (*pb.SlotInfo, *slotOutcome) {
	if v.draining.Load() {
		return nil, slotFail(pb.Status_BUSY, role.ReasonDraining, nil)
	}
	if len(opID) != len(opKey{}) {
		return nil, slotFail(pb.Status_BAD_REQUEST, role.ReasonInvalid, errors.New("RESERVE_SLOT needs an operation id"))
	}
	var op opKey
	copy(op[:], opID)
	return v.slots.reserve(op)
}

// slotsInUse lists the uids of the processes in the helper leaves (a
// workload an earlier helper process started): those slot uids are never
// handed out. An absent scope holds none.
func (v *vmmBackend) slotsInUse() (map[uint32]bool, error) {
	out := map[uint32]bool{}
	sd, err := v.o.OpenScope()
	if errors.Is(err, os.ErrNotExist) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = sd.Close() }()
	helpers, err := sd.Open(layout.HelpersDir)
	if errors.Is(err, os.ErrNotExist) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = helpers.Close() }()
	kids, err := helpers.Children()
	if err != nil {
		return nil, err
	}
	for _, k := range kids {
		leaf, err := helpers.Open(k)
		if errors.Is(err, os.ErrNotExist) {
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
			p, err := readProcess(v.o.Proc, pid)
			if procGone(err) {
				continue // the process exited
			}
			if err != nil {
				return nil, err
			}
			for _, id := range p.uids {
				out[id] = true
			}
		}
	}
	return out, nil
}

// poolDevices returns the devices of the configured pools. Each pool path
// must be the root of a mount whose root is its file system's root (the
// filesystem role's check, through the same operations): a pool whose file
// system is not mounted (an empty directory on the root file system) names
// no pool device.
func poolDevices(mounts []string, ops *fsOps) (map[uint64]bool, error) {
	out := map[uint64]bool{}
	var info []byte
	for _, m := range mounts {
		// A path descriptor: the vmm role may search a registered pool's
		// root (the agent's, mode 0711) but not read it.
		fd, err := ops.openPoolPath(m)
		if err != nil {
			return nil, fmt.Errorf("pool %s: %w", m, err)
		}
		dev, err := mountedDevice(fd, ops, &info)
		_ = unix.Close(fd)
		if err != nil {
			return nil, fmt.Errorf("pool %s: %w", m, err)
		}
		out[dev] = true
	}
	return out, nil
}

// mountedDevice checks that fd is the root of a mount showing its file
// system's root and returns its device.
func mountedDevice(fd int, ops *fsOps, info *[]byte) (uint64, error) {
	id, isRoot, err := ops.mountOf(fd)
	if err != nil {
		return 0, err
	}
	if !isRoot {
		return 0, errors.New("not the root of a mount")
	}
	if *info == nil {
		if *info, err = ops.mountinfo(); err != nil {
			return 0, fmt.Errorf("read the mount table: %w", err)
		}
	}
	root, _, ok := mountByID(*info, id)
	if !ok || root != "/" {
		return 0, fmt.Errorf("mount %d does not show its file system's root", id)
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return 0, err
	}
	return st.Dev, nil
}
