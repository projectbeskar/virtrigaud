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
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"

	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/anchor"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/cgroupfs"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/config"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/hostsup/hostsuppb"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/layout"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/role"
	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
)

// The vmm role's leaf verbs. Every one names its leaf by (kind, name)
// only, through layout.LeafPath, and carries the scope generation (the
// scope's cgroup id) the agent expects: the scope directory is opened once
// per request, its inode compared with that generation, and every leaf is
// reached from that one descriptor. A VM leaf is created only on a host
// whose configuration enables VM leaves (vm_linux.go). The anchor is never
// addressable.

// VMMOptions are the vmm role's dependencies. Every field has a host
// default.
type VMMOptions struct {
	// OpenScope opens the scope's cgroup directory (default layout.ScopeDir).
	OpenScope func() (cgroupfs.Dir, error)
	// Proc is the proc file system the scan reads (default /proc).
	Proc string
	// Wait configures the kill waits.
	Wait cgroupfs.WaitOptions
	// Now is the scan's clock (default time.Now).
	Now func() time.Time
	// ScanBudget bounds one scan (default DefaultScanBudget).
	ScanBudget time.Duration
	// ScanEvery is the shortest time between two scans; callers within it
	// share the last result (default DefaultScanEvery).
	ScanEvery time.Duration
	// LauncherPath is the launcher (default LauncherPath).
	LauncherPath string
	// LauncherSHA256 is the launcher's pinned digest, embedded by the
	// helper's build; without it every SPAWN answers LAUNCHER_UNVERIFIED.
	LauncherSHA256 []byte
	// SweepDirs are swept of a released slot uid's files (default
	// DefaultSweepDirs).
	SweepDirs []string
	// PoolDevices returns the devices of the configured pools (default: the
	// configured pool mount points' devices).
	PoolDevices func() (map[uint64]bool, error)
	// SelfExe is the link to the helper's own executable (default
	// /proc/self/exe).
	SelfExe string
	// StateDir holds the VM uid record (default DefaultStateDir).
	StateDir string
	// KVMDevice, PasswdPath and GroupPath are what the VM host checks read
	// (defaults DefaultKVMDevice, DefaultPasswdPath, DefaultGroupPath).
	KVMDevice, PasswdPath, GroupPath string

	// start starts a launcher (default processStarter{}.start).
	start starter
	// verifyLauncher opens the verified launcher (default: the launcher
	// check of LauncherPath and LauncherSHA256).
	verifyLauncher func() (*os.File, error)
	// getACL reads a descriptor's access ACL (default getACL).
	getACL func(fd int) ([]byte, error)
	// seccompFilters is the helper's own seccomp filter count
	// (Options.SeccompFilters).
	seccompFilters int
	// watchPidfd opens a pidfd of a VMM to adopt (default openPidfdWatch).
	watchPidfd pidfdWatch
	// statKVM stats the KVM device (default unix.Stat).
	statKVM func(path string, st *unix.Stat_t) error
}

// vmmBackend serves the vmm role's leaf, slot, spawn, wait and scan verbs.
type vmmBackend struct {
	o   VMMOptions
	cfg *config.Config

	// scanMu coalesces scans.
	scanMu   sync.Mutex
	lastScan *pb.ScanResult
	lastAt   time.Time

	// slots are the workload slots; leafLocks serialise SPAWNs per leaf.
	slots     *slotTable
	leafLocks leafLocks
	// filters and filterIDs are the profiles' compiled filters; filterErr
	// refuses every SPAWN when they could not be read.
	filters   map[string][32]byte
	filterIDs map[string]string
	filterErr error
	// self tells whether the helper's own binary changed on disk; selfErr
	// is why the helper could not identify its binary at start (it then
	// refuses SPAWN, and never restarts for it).
	self    interface{ changed() bool }
	selfErr error
	// launcherVerified is set once the launcher verified (at start or at a
	// later SPAWN): only a launcher that verified and then fails counts as
	// a change that drains the helper for a restart.
	launcherVerified atomic.Bool
	// draining is set once the binary or the launcher changed: no new slot
	// or workload; drain is closed then, once.
	draining  atomic.Bool
	drainOnce sync.Once
	drain     chan struct{}
	// startGate is held shared by every start into a helper leaf and
	// exclusively by KILL_HELPERS of every operation, so that no workload
	// starts while all of them are killed.
	startGate sync.RWMutex
	// vmUIDs binds VM leaves to VM uids; vms are the running VMMs.
	vmUIDs *vmUIDTable
	vms    vmTable
	// betweenStartSteps, in tests only, runs between the two steps that end
	// a VMM start's mark (the scan's drop and the mark's release).
	betweenStartSteps func()
	// afterVMStart, in tests only, runs once a VMM's process is in its leaf,
	// before its readiness.
	afterVMStart func()
	// vmHostErr is why this host cannot run VMMs (checkVMHost at start):
	// every VM verb is refused with it.
	vmHostErr error
}

// newVMMBackend fills in the defaults.
func newVMMBackend(o VMMOptions, cfg *config.Config) *vmmBackend {
	if o.OpenScope == nil {
		o.OpenScope = func() (cgroupfs.Dir, error) {
			return cgroupfs.Open(layout.ScopeDir, cgroupfs.Options{Writable: layout.VMMWritable})
		}
	}
	if o.Proc == "" {
		o.Proc = defaultProc
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.ScanBudget <= 0 {
		o.ScanBudget = DefaultScanBudget
	}
	if o.ScanEvery <= 0 {
		o.ScanEvery = DefaultScanEvery
	}
	if o.LauncherPath == "" {
		o.LauncherPath = LauncherPath
	}
	if o.SweepDirs == nil {
		o.SweepDirs = DefaultSweepDirs
	}
	if o.PoolDevices == nil {
		mounts := make([]string, 0, len(cfg.Pools))
		for _, p := range cfg.Pools {
			mounts = append(mounts, p.Mount)
		}
		ops := realFSOps()
		o.PoolDevices = func() (map[uint64]bool, error) { return poolDevices(mounts, ops) }
	}
	if o.SelfExe == "" {
		o.SelfExe = anchor.SelfExe
	}
	if o.start == nil {
		o.start = processStarter{}.start
	}
	if o.verifyLauncher == nil {
		lc := launcherCheck{path: o.LauncherPath, pin: o.LauncherSHA256}
		o.verifyLauncher = lc.open
	}
	if o.getACL == nil {
		o.getACL = getACL
	}
	if o.StateDir == "" {
		o.StateDir = DefaultStateDir
	}
	if o.watchPidfd == nil {
		o.watchPidfd = openPidfdWatch
	}
	if o.KVMDevice == "" {
		o.KVMDevice = DefaultKVMDevice
	}
	if o.PasswdPath == "" {
		o.PasswdPath = DefaultPasswdPath
	}
	if o.GroupPath == "" {
		o.GroupPath = DefaultGroupPath
	}
	if o.statKVM == nil {
		o.statKVM = unix.Stat
	}
	v := &vmmBackend{o: o, cfg: cfg, drain: make(chan struct{})}
	v.filters, v.filterIDs, v.filterErr = profileFilters()
	if self, err := readSelf(o.SelfExe); err != nil {
		// Without its own identity the helper cannot tell a stale binary:
		// it refuses SPAWN, and keeps serving the other verbs (a restart
		// would not help, and a loop of them would take the kills down
		// with the unit's start limit).
		v.self, v.selfErr = unchanged{}, err
	} else {
		v.self = self
	}
	// The launcher's state at start: a launcher that does not verify now
	// (none pinned, not installed, another digest) is refused at every
	// SPAWN without a restart.
	if f, err := o.verifyLauncher(); err == nil {
		_ = f.Close()
		v.launcherVerified.Store(true)
	}
	slots := min(int(cfg.Slots), int(cfg.SlotUIDs.Count))
	v.slots = newSlotTable(cfg.SlotUIDs.Base, cfg.SlotUIDs.Count, slots, o.Now,
		func(uid uint32) error { return sweepOwned(o.SweepDirs, uid) }, v.slotsInUse)
	v.vmUIDs = newVMUIDTable(o.StateDir, cfg.VMUIDs, cfg.VMLeafCapacity())
	v.vmHostErr = checkVMHost(o, cfg)
	v.adoptVMs()
	return v
}

// unchanged is the self check of a helper that could not read its own
// executable (selfErr refuses its SPAWNs instead).
type unchanged struct{}

func (unchanged) changed() bool { return false }

// startDrain makes the backend refuse new slots and workloads and signals
// the server to exit for a restart once the running workloads are done.
func (v *vmmBackend) startDrain() {
	v.drainOnce.Do(func() {
		v.draining.Store(true)
		close(v.drain)
	})
}

// leafOutcome is a leaf verb's answer.
type leafOutcome struct {
	status pb.Status
	reason string
	err    error
	leaf   *pb.LeafInfo
	target string
}

func leafFail(s pb.Status, reason string, err error) leafOutcome {
	return leafOutcome{status: s, reason: reason, err: err}
}

// kindOf maps the protocol's leaf kind.
func kindOf(k pb.LeafKind) layout.Kind {
	switch k {
	case pb.LeafKind_LEAF_KIND_HELPER:
		return layout.KindHelper
	case pb.LeafKind_LEAF_KIND_VM:
		return layout.KindVM
	}
	return layout.KindUnknown
}

// openScope opens the scope directory and checks its generation.
func (v *vmmBackend) openScope(gen uint64) (cgroupfs.Dir, *leafOutcome) {
	sd, err := v.o.OpenScope()
	if errors.Is(err, fs.ErrNotExist) {
		o := leafFail(pb.Status_SCOPE_UNKNOWN, role.ReasonScopeMissing, err)
		return nil, &o
	}
	if err != nil {
		o := leafFail(pb.Status_SCOPE_UNKNOWN, role.ReasonUnreadable, err)
		return nil, &o
	}
	ino, err := sd.Ino()
	if err != nil {
		_ = sd.Close()
		o := leafFail(pb.Status_SCOPE_UNKNOWN, role.ReasonUnreadable, err)
		return nil, &o
	}
	if (gen == 0 || ino != gen) && !guard.Off(guard.VMMScopeGeneration) {
		_ = sd.Close()
		o := leafFail(pb.Status_SCOPE_GENERATION, role.ReasonGeneration, fmt.Errorf("the live scope is %d, the request names %d", ino, gen))
		return nil, &o
	}
	return sd, nil
}

// leafArgs checks a (kind, name) pair; it returns the parent directory name
// and the leaf name.
func leafArgs(k pb.LeafKind, name string) (parent, leaf string, out *leafOutcome) {
	parent, leaf, err := layout.LeafPath(kindOf(k), name)
	if err != nil {
		o := leafFail(pb.Status_BAD_REQUEST, role.ReasonInvalid, err)
		return "", "", &o
	}
	return parent, leaf, nil
}

// createLeaf serves CREATE_LEAF.
func (v *vmmBackend) createLeaf(gen uint64, req *pb.CreateLeaf) leafOutcome {
	if kindOf(req.GetKind()) == layout.KindVM {
		return v.createVMLeaf(gen, req)
	}
	parentName, name, bad := leafArgs(req.GetKind(), req.GetName())
	if bad != nil {
		return *bad
	}
	mem, pids, bad := v.limits(req.GetLimits())
	if bad != nil {
		return *bad
	}
	sd, bad := v.openScope(gen)
	if bad != nil {
		return *bad
	}
	defer func() { _ = sd.Close() }()
	parent, err := sd.Open(parentName)
	if err != nil {
		return leafFail(pb.Status_SCOPE_UNKNOWN, role.ReasonUnreadable, err)
	}
	defer func() { _ = parent.Close() }()
	target := parentName + "/" + name
	leaf, err := parent.Open(name)
	if errors.Is(err, fs.ErrNotExist) {
		kids, lerr := parent.Children()
		if lerr != nil {
			return leafFail(pb.Status_SCOPE_UNKNOWN, role.ReasonUnreadable, lerr)
		}
		if uint32(len(kids)) >= v.cfg.Leaves.MaxHelperLeaves && !guard.Off(guard.VMMLeafCountCap) { // #nosec G115 -- a bounded directory listing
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
	for file, val := range map[string]string{layout.FileMemoryMax: strconv.FormatUint(mem, 10), layout.FilePidsMax: strconv.FormatUint(uint64(pids), 10)} {
		if err := leaf.Write(file, val); err != nil {
			return leafOutcome{status: pb.Status_INTERNAL, reason: role.ReasonInternal, err: err, target: target}
		}
	}
	info, err := leafInfo(leaf)
	if err != nil {
		return leafOutcome{status: pb.Status_INTERNAL, reason: role.ReasonInternal, err: err, target: target}
	}
	return leafOutcome{status: pb.Status_OK, reason: role.ReasonNone, leaf: info, target: target}
}

// limits checks a leaf's limits against the configured maxima; zero asks
// for the maximum. A helper leaf takes no CPU weight.
func (v *vmmBackend) limits(l *pb.LeafLimits) (uint64, uint32, *leafOutcome) {
	mem, pids := l.GetMemoryMax(), l.GetPidsMax()
	if mem == 0 {
		mem = v.cfg.Leaves.MemoryMaxBytes
	}
	if pids == 0 {
		pids = v.cfg.Leaves.PidsMax
	}
	if (mem > v.cfg.Leaves.MemoryMaxBytes || pids > v.cfg.Leaves.PidsMax || l.GetCpuWeight() != 0) && !guard.Off(guard.VMMLeafLimits) {
		o := leafFail(pb.Status_OUT_OF_RANGE, role.ReasonRange, errors.New("a leaf limit above the configured maximum"))
		return 0, 0, &o
	}
	return mem, pids, nil
}

// leafInfo describes a leaf.
func leafInfo(d cgroupfs.Dir) (*pb.LeafInfo, error) {
	ino, err := d.Ino()
	if err != nil {
		return nil, err
	}
	ev, err := cgroupfs.ReadEvents(d)
	if err != nil {
		return nil, err
	}
	return &pb.LeafInfo{CgroupId: ino, Populated: ev.Populated}, nil
}

// killDeadline checks a requested kill wait.
func killDeadline(ms uint32) (time.Duration, *leafOutcome) {
	d := time.Duration(ms) * time.Millisecond
	if d > role.MaxKillDeadline {
		o := leafFail(pb.Status_OUT_OF_RANGE, role.ReasonRange, fmt.Errorf("a %v kill wait", d))
		return 0, &o
	}
	if d == 0 {
		d = role.DefaultKillDeadline
	}
	return d, nil
}

// killAndWait kills every process of d and waits until it is unpopulated.
func (v *vmmBackend) killAndWait(ctx context.Context, d cgroupfs.Dir, wait time.Duration) error {
	if err := d.Write(layout.FileKill, "1"); err != nil {
		return err
	}
	if guard.Off(guard.VMMKillWait) {
		return nil
	}
	wctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	return cgroupfs.WaitUnpopulated(wctx, d, v.o.Wait)
}

// killLeaf serves KILL_LEAF: an absent leaf is already dead.
func (v *vmmBackend) killLeaf(ctx context.Context, gen uint64, req *pb.KillLeaf) leafOutcome {
	parentName, name, bad := leafArgs(req.GetKind(), req.GetName())
	if bad != nil {
		return *bad
	}
	wait, bad := killDeadline(req.GetDeadlineMs())
	if bad != nil {
		return *bad
	}
	target := parentName + "/" + name
	if kindOf(req.GetKind()) == layout.KindVM && !guard.Off(guard.VMMVMKillSerialised) {
		// Serialised with a SPAWN of the VM: a start in flight finishes
		// first and is killed here.
		defer v.leafLocks.lock(vmLockKey(name))()
	}
	return v.withLeaf(gen, parentName, name, func(leaf cgroupfs.Dir) leafOutcome {
		if leaf == nil {
			return leafOutcome{status: pb.Status_OK, reason: role.ReasonNone, leaf: &pb.LeafInfo{}, target: target}
		}
		if err := v.killAndWait(ctx, leaf, wait); err != nil {
			return killFailure(err, target)
		}
		info, err := leafInfo(leaf)
		if errors.Is(err, fs.ErrNotExist) {
			info, err = &pb.LeafInfo{}, nil
		}
		if err != nil {
			return leafOutcome{status: pb.Status_INTERNAL, reason: role.ReasonInternal, err: err, target: target}
		}
		return leafOutcome{status: pb.Status_OK, reason: role.ReasonNone, leaf: info, target: target}
	})
}

// killFailure maps a failed kill.
func killFailure(err error, target string) leafOutcome {
	if errors.Is(err, cgroupfs.ErrTimeout) {
		return leafOutcome{status: pb.Status_TIMEOUT, reason: role.ReasonDeadline, err: err, target: target}
	}
	return leafOutcome{status: pb.Status_INTERNAL, reason: role.ReasonInternal, err: err, target: target}
}

// withLeaf opens the scope (generation checked), the parent and the leaf
// (nil when absent) and runs fn.
func (v *vmmBackend) withLeaf(gen uint64, parentName, name string, fn func(leaf cgroupfs.Dir) leafOutcome) leafOutcome {
	sd, bad := v.openScope(gen)
	if bad != nil {
		return *bad
	}
	defer func() { _ = sd.Close() }()
	parent, err := sd.Open(parentName)
	if err != nil {
		return leafFail(pb.Status_SCOPE_UNKNOWN, role.ReasonUnreadable, err)
	}
	defer func() { _ = parent.Close() }()
	leaf, err := parent.Open(name)
	if errors.Is(err, fs.ErrNotExist) {
		return fn(nil)
	}
	if err != nil {
		return leafFail(pb.Status_SCOPE_UNKNOWN, role.ReasonUnreadable, err)
	}
	defer func() { _ = leaf.Close() }()
	return fn(leaf)
}

// killHelpers serves KILL_HELPERS: one operation's helper leaf, or with no
// operation id the whole helpers/ subtree at once.
func (v *vmmBackend) killHelpers(ctx context.Context, gen uint64, req *pb.KillHelpers) leafOutcome {
	wait, bad := killDeadline(req.GetDeadlineMs())
	if bad != nil {
		return *bad
	}
	serialise := !guard.Off(guard.HelperSpawnLeafAtomic)
	if op := req.GetOpId(); len(op) != 0 {
		name, err := layout.HelperLeafName(op)
		if err != nil {
			return leafFail(pb.Status_BAD_REQUEST, role.ReasonInvalid, err)
		}
		// Under the leaf's lock: a SPAWN in flight finishes its start
		// first (and is killed here), and one that comes later finds the
		// reservation killed.
		if serialise {
			defer v.leafLocks.lock(name)()
		}
		o := v.killLeaf(ctx, gen, &pb.KillLeaf{Kind: pb.LeafKind_LEAF_KIND_HELPER, Name: name, DeadlineMs: uint32(wait / time.Millisecond)}) // #nosec G115 -- at most 60000
		if o.status == pb.Status_OK {
			v.slots.markKilled(opKey(op), false)
		}
		return o
	}
	if serialise {
		v.startGate.Lock()
		defer v.startGate.Unlock()
	}
	sd, bad := v.openScope(gen)
	if bad != nil {
		return *bad
	}
	defer func() { _ = sd.Close() }()
	helpers, err := sd.Open(layout.HelpersDir)
	if errors.Is(err, fs.ErrNotExist) {
		return leafOutcome{status: pb.Status_OK, reason: role.ReasonNone, leaf: &pb.LeafInfo{}, target: layout.HelpersDir}
	}
	if err != nil {
		return leafFail(pb.Status_SCOPE_UNKNOWN, role.ReasonUnreadable, err)
	}
	defer func() { _ = helpers.Close() }()
	if err := v.killAndWait(ctx, helpers, wait); err != nil {
		return killFailure(err, layout.HelpersDir)
	}
	v.slots.markKilled(opKey{}, true)
	info, err := leafInfo(helpers)
	if err != nil {
		return leafOutcome{status: pb.Status_INTERNAL, reason: role.ReasonInternal, err: err, target: layout.HelpersDir}
	}
	return leafOutcome{status: pb.Status_OK, reason: role.ReasonNone, leaf: info, target: layout.HelpersDir}
}

// removeLeaf serves REMOVE_LEAF: an absent leaf is already removed; a
// populated one is refused.
func (v *vmmBackend) removeLeaf(gen uint64, req *pb.RemoveLeaf) (out leafOutcome) {
	parentName, name, bad := leafArgs(req.GetKind(), req.GetName())
	if bad != nil {
		return *bad
	}
	target := parentName + "/" + name
	vm := kindOf(req.GetKind()) == layout.KindVM
	if vm && !guard.Off(guard.VMMVMKillSerialised) {
		// Serialised with a SPAWN of the VM; a removed (or absent) VM leaf
		// releases the VM's uid.
		defer v.leafLocks.lock(vmLockKey(name))()
	}
	if vm {
		if r := v.vms.live(name); r != nil {
			return leafOutcome{status: pb.Status_LEAF_BUSY, reason: role.ReasonLeafPopulated,
				err: fmt.Errorf("the VM's VMM runs (pid %d)", r.pid), target: target}
		}
		defer func() {
			if out.status == pb.Status_OK {
				out = v.releaseVMUID(name, target)
			}
		}()
	}
	if kindOf(req.GetKind()) == layout.KindHelper && !guard.Off(guard.HelperSpawnLeafAtomic) {
		// Serialised with SPAWN; a removed (or absent) helper leaf kills
		// its operation's reservation.
		defer v.leafLocks.lock(name)()
		defer func() {
			if out.status == pb.Status_OK {
				if op, err := hex.DecodeString(name); err == nil && len(op) == len(opKey{}) {
					v.slots.markKilled(opKey(op), false)
				}
			}
		}()
	}
	sd, bad := v.openScope(gen)
	if bad != nil {
		return *bad
	}
	defer func() { _ = sd.Close() }()
	parent, err := sd.Open(parentName)
	if err != nil {
		return leafFail(pb.Status_SCOPE_UNKNOWN, role.ReasonUnreadable, err)
	}
	defer func() { _ = parent.Close() }()
	leaf, err := parent.Open(name)
	if errors.Is(err, fs.ErrNotExist) {
		return leafOutcome{status: pb.Status_OK, reason: role.ReasonNone, leaf: &pb.LeafInfo{}, target: target}
	}
	if err != nil {
		return leafFail(pb.Status_SCOPE_UNKNOWN, role.ReasonUnreadable, err)
	}
	ev, err := cgroupfs.ReadEvents(leaf)
	_ = leaf.Close()
	if err != nil {
		return leafOutcome{status: pb.Status_SCOPE_UNKNOWN, reason: role.ReasonUnreadable, err: err, target: target}
	}
	if ev.Populated {
		return leafOutcome{status: pb.Status_LEAF_BUSY, reason: role.ReasonLeafPopulated, target: target}
	}
	if err := parent.Rmdir(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
		if errors.Is(err, unix.EBUSY) {
			return leafOutcome{status: pb.Status_LEAF_BUSY, reason: role.ReasonLeafPopulated, err: err, target: target}
		}
		return leafOutcome{status: pb.Status_INTERNAL, reason: role.ReasonInternal, err: err, target: target}
	}
	return leafOutcome{status: pb.Status_OK, reason: role.ReasonNone, leaf: &pb.LeafInfo{}, target: target}
}
