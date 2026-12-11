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
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"
	"golang.org/x/sys/unix"

	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/anchor"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/cgroupfs"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/config"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/hostsup/hostsuppb"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/layout"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/role"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/sysdbus"
	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
)

// The scope role keeps one VM scope, vrtg-vms.scope in vrtg.slice, and its
// layout (see package layout). ENSURE_SCOPE, serialised by one mutex:
//
//  1. If the unit is active and its directory present: read every mandatory
//     property back and compare it by its rule; move an anchor-uid process
//     out of the scope root into anchor/ (any other process there is a
//     conflict); re-anchor an empty anchor/; enable the controllers; create
//     helpers/ and vms/; bound the descendant counts. Return.
//  2. Otherwise the scope is created only when it is missing on both
//     signals: systemd does not have the unit (or has it inactive) and the
//     directory is absent. Any other state is unknown or a conflict.
//  3. The state mount and every pool must be mounted with their identity.
//  4. An anchor is started, still held by its lifeline.
//  5. The scope is started with the anchor (by pidfd where systemd takes
//     one) and its job awaited. A unit that already exists means another
//     creator won: the scope is read again, never created twice.
//  6. Every mandatory property is read back, and the scope must hold
//     exactly the anchor. Any failure releases the anchor (it exits, the
//     scope empties and systemd collects it); only if it does not exit,
//     and the scope still holds exactly it, is the scope root killed.
//  7. The anchor moves to anchor/; 8. the layout is completed; 9. the anchor
//     is told the scope is complete, and the scope's cgroup id returned.
//
// The role holds no capability effective, except while it starts an anchor
// under the anchor's uid.

// Scope role defaults.
const (
	// DefaultJobTimeout bounds the wait for the scope's start job.
	DefaultJobTimeout = 10 * time.Second
	// DefaultReleaseTimeout bounds the wait for a released anchor to exit.
	DefaultReleaseTimeout = 2 * time.Second
	// DefaultCreateBackoff is how long a failed creation is answered again
	// without a new attempt, whatever the agent asks.
	DefaultCreateBackoff = 5 * time.Second
	// BootIDPath holds the boot id (under /proc/sys: hidden by ProcSubset=pid).
	BootIDPath = "/proc/sys/kernel/random/boot_id"
	// helperLeafMargin is the room above the slot count in helpers/.
	helperLeafMargin = 4
	// scopeFixedDirs counts anchor/, helpers/ and vms/.
	scopeFixedDirs = 3
	// unsubscribeTimeout bounds the Unsubscribe after a creation.
	unsubscribeTimeout = time.Second
	// probeUnitPrefix starts the name of a throwaway probe scope.
	probeUnitPrefix = "vrtg-probe-"
	// Layout readback entries of SCOPE_STATUS and ENSURE_SCOPE.
	layoutAnchor   = "layout.anchor"
	layoutComplete = "layout.complete"
	layoutPresent  = "present"
	layoutAbsent   = "absent"
	// layoutMountOrder reports the scope's ordering after the configured
	// mounts: mountOrderCovered, or mountOrderUncovered and the mount units.
	layoutMountOrder    = "layout.mount_order"
	mountOrderCovered   = "covered"
	mountOrderUncovered = "uncovered"
)

// ScopeOptions are the scope role's dependencies. Every field has a host
// default.
type ScopeOptions struct {
	// Dial connects to systemd (default sysdbus.Dial on its private socket).
	Dial func(ctx context.Context) (sysdbus.Manager, error)
	// OpenSlice opens the slice's cgroup directory (default layout.SliceDir).
	OpenSlice func() (cgroupfs.Dir, error)
	// Anchors starts anchors (default anchor.ExecSpawner under the
	// configured anchor uid).
	Anchors anchor.Spawner
	// Mounts checks the mount precondition (default MountInfoChecker).
	Mounts MountChecker
	// BootID reads the boot id (default /proc/sys/kernel/random/boot_id).
	BootID func() ([16]byte, error)
	// ProcUID reads a process's real uid (default /proc/<pid>/status).
	ProcUID func(pid int) (uint32, error)
	// JobTimeout bounds the scope job (default DefaultJobTimeout).
	JobTimeout time.Duration
	// ReleaseTimeout bounds a released anchor's exit (default
	// DefaultReleaseTimeout).
	ReleaseTimeout time.Duration
	// PidRef pins a process by pid, so that a move during repair acts on
	// the process whose uid was checked (default: a pidfd).
	PidRef func(pid int) (PidRef, error)
	// Now is the clock of the creation backoff (default time.Now).
	Now func() time.Time
	// CreateBackoff is how long ENSURE_SCOPE answers the last failure
	// again, without retrying, after a failed creation (default
	// DefaultCreateBackoff).
	CreateBackoff time.Duration
}

// PidRef is a process pinned by a pidfd.
type PidRef interface {
	// Alive reports whether the pinned process still runs; while it does,
	// its pid cannot name another process.
	Alive() bool
	// Close releases the pin.
	Close() error
}

// pidfdRef is a PidRef over a pidfd.
type pidfdRef struct{ fd int }

// Alive implements PidRef: signal 0 is delivered, or refused with EPERM. The
// scope helper runs as root with no effective capability, so it may not
// signal the anchor, which runs under the anchor's uid: the kernel answers
// EPERM for a process that exists (a process that is gone answers ESRCH).
func (r pidfdRef) Alive() bool {
	err := unix.PidfdSendSignal(r.fd, 0, nil, 0)
	return err == nil || errors.Is(err, unix.EPERM)
}
func (r pidfdRef) Close() error { return unix.Close(r.fd) }

// openPidRef pins pid with a pidfd.
func openPidRef(pid int) (PidRef, error) {
	fd, err := unix.PidfdOpen(pid, 0)
	if err != nil {
		return nil, fmt.Errorf("pidfd of process %d: %w", pid, err)
	}
	return pidfdRef{fd: fd}, nil
}

// PlaceholderUUID is the UUID the shipped configuration carries until the
// operator fills in the real one; the scope is never created over it.
const PlaceholderUUID = "00000000-0000-0000-0000-000000000000"

// DefaultScopeOptions returns the host's scope options for cfg.
func DefaultScopeOptions(cfg *config.Config) *ScopeOptions {
	return &ScopeOptions{
		Anchors: anchor.ExecSpawner{UID: cfg.AnchorUID, GID: cfg.AnchorUID, Privileged: func(fn func() error) error {
			return WithRoleCapabilities(role.Scope, fn)
		}},
	}
}

// scopeBackend serves ENSURE_SCOPE and SCOPE_STATUS.
type scopeBackend struct {
	o   ScopeOptions
	cfg *config.Config
	log logr.Logger

	// mu serialises ENSURE_SCOPE.
	mu sync.Mutex
	// failUntil and lastFail are the creation backoff (under mu).
	failUntil time.Time
	lastFail  outcome
	// probeSeq numbers the probe scopes of this process (under mu).
	probeSeq int

	// probeMu guards the probe results, written by ENSURE_SCOPE and read
	// by every answer.
	probeMu sync.RWMutex
	// probed: the optional properties and the pidfd route were decided.
	probed   bool
	pidfds   bool
	accepted map[string]bool

	// orderMu guards lastOrder, the last uncovered mount order logged, so
	// that it is logged once per change, not at every status read.
	orderMu   sync.Mutex
	lastOrder string
}

// newScopeBackend fills in the defaults.
func newScopeBackend(o ScopeOptions, cfg *config.Config, log logr.Logger) *scopeBackend {
	if o.Dial == nil {
		o.Dial = func(ctx context.Context) (sysdbus.Manager, error) { return sysdbus.Dial(ctx, sysdbus.PrivateSocket) }
	}
	if o.OpenSlice == nil {
		o.OpenSlice = func() (cgroupfs.Dir, error) {
			return cgroupfs.Open(layout.SliceDir, cgroupfs.Options{Writable: layout.ScopeWritable})
		}
	}
	if o.Anchors == nil {
		o.Anchors = anchor.ExecSpawner{UID: cfg.AnchorUID, GID: cfg.AnchorUID}
	}
	if o.Mounts == nil {
		o.Mounts = MountInfoChecker{}
	}
	if o.BootID == nil {
		o.BootID = readBootID
	}
	if o.ProcUID == nil {
		o.ProcUID = procUID
	}
	if o.JobTimeout <= 0 {
		o.JobTimeout = DefaultJobTimeout
	}
	if o.ReleaseTimeout <= 0 {
		o.ReleaseTimeout = DefaultReleaseTimeout
	}
	if o.PidRef == nil {
		o.PidRef = openPidRef
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.CreateBackoff <= 0 {
		o.CreateBackoff = DefaultCreateBackoff
	}
	return &scopeBackend{o: o, cfg: cfg, log: log, accepted: map[string]bool{}}
}

// outcome is a verb's answer.
type outcome struct {
	status pb.Status
	reason string
	err    error
	info   *pb.ScopeInfo
}

func fail(s pb.Status, reason string, err error) outcome {
	return outcome{status: s, reason: reason, err: err}
}

// unitState is what inspect found.
type unitState uint8

const (
	stateUnreadable unitState = iota
	stateActive
	stateMissing
	stateConflict
)

// inspection is the scope's state on both signals.
type inspection struct {
	state    unitState
	unitPath string
	err      error
}

// inspect reads the unit (systemd) and the directory (cgroupfs).
func (b *scopeBackend) inspect(ctx context.Context, m sysdbus.Manager, slice cgroupfs.Dir) inspection {
	unitMissing := false
	path, err := m.GetUnit(ctx, layout.ScopeUnit)
	switch {
	case sysdbus.ErrorName(err) == sysdbus.ErrNoSuchUnit:
		unitMissing = true
	case err != nil:
		return inspection{state: stateUnreadable, err: err}
	default:
		v, err := m.Get(ctx, path, sysdbus.InterfaceUnit, propActiveState)
		if err != nil {
			return inspection{state: stateUnreadable, err: err}
		}
		s, _ := v.String()
		switch s {
		case valueActive:
		case "inactive", "failed":
			unitMissing = true
		default:
			return inspection{state: stateUnreadable, err: fmt.Errorf("the scope unit is %q", s)}
		}
	}
	d, err := slice.Open(layout.ScopeUnit)
	dirAbsent := errors.Is(err, fs.ErrNotExist)
	if err != nil && !dirAbsent {
		return inspection{state: stateUnreadable, err: err}
	}
	if d != nil {
		_ = d.Close()
	}
	switch {
	case !unitMissing && !dirAbsent:
		return inspection{state: stateActive, unitPath: path}
	case unitMissing && dirAbsent:
		return inspection{state: stateMissing}
	}
	return inspection{state: stateConflict, err: fmt.Errorf("unit missing %v, directory absent %v", unitMissing, dirAbsent)}
}

// ensure serves ENSURE_SCOPE.
func (b *scopeBackend) ensure(ctx context.Context) outcome {
	b.mu.Lock()
	defer b.mu.Unlock()
	m, err := b.o.Dial(ctx)
	if err != nil {
		return fail(pb.Status_SCOPE_UNKNOWN, role.ReasonUnreadable, err)
	}
	defer func() { _ = m.Close() }()
	slice, err := b.o.OpenSlice()
	if err != nil {
		return fail(pb.Status_SCOPE_UNKNOWN, role.ReasonUnreadable, err)
	}
	defer func() { _ = slice.Close() }()
	for attempt := 0; attempt < 2; attempt++ {
		in := b.inspect(ctx, m, slice)
		switch in.state {
		case stateActive:
			return b.verify(ctx, m, slice, in.unitPath, !guard.Off(guard.ScopeLayoutRepair))
		case stateUnreadable:
			return fail(pb.Status_SCOPE_UNKNOWN, role.ReasonUnreadable, in.err)
		case stateConflict:
			return fail(pb.Status_SCOPE_CONFLICT, role.ReasonScopeConflict, in.err)
		}
		if now := b.o.Now(); now.Before(b.failUntil) && !guard.Off(guard.ScopeCreateBackoff) {
			o := b.lastFail
			o.err = fmt.Errorf("a creation failed less than %v ago: %w", b.o.CreateBackoff, o.err)
			return o
		}
		out, lost := b.create(ctx, m, slice)
		if !lost {
			if out.status != pb.Status_OK {
				b.failUntil, b.lastFail = b.o.Now().Add(b.o.CreateBackoff), out
			}
			return out
		}
		if guard.Off(guard.ScopeUnitExistsReread) {
			return fail(pb.Status_INTERNAL, role.ReasonScopeCreateFailed, errors.New("another creator won"))
		}
		// Another creator won: read the scope again.
	}
	return fail(pb.Status_SCOPE_UNKNOWN, role.ReasonUnreadable, errors.New("the scope changed while it was read"))
}

// status serves SCOPE_STATUS: read-only.
func (b *scopeBackend) status(ctx context.Context) outcome {
	m, err := b.o.Dial(ctx)
	if err != nil {
		return fail(pb.Status_SCOPE_UNKNOWN, role.ReasonUnreadable, err)
	}
	defer func() { _ = m.Close() }()
	slice, err := b.o.OpenSlice()
	if err != nil {
		return fail(pb.Status_SCOPE_UNKNOWN, role.ReasonUnreadable, err)
	}
	defer func() { _ = slice.Close() }()
	in := b.inspect(ctx, m, slice)
	switch in.state {
	case stateActive:
		return b.verify(ctx, m, slice, in.unitPath, false)
	case stateMissing:
		return fail(pb.Status_SCOPE_UNKNOWN, role.ReasonScopeMissing, nil)
	case stateConflict:
		return fail(pb.Status_SCOPE_CONFLICT, role.ReasonScopeConflict, in.err)
	}
	return fail(pb.Status_SCOPE_UNKNOWN, role.ReasonUnreadable, in.err)
}

// readProps reads the unit and scope interfaces of the unit object.
func readProps(ctx context.Context, m sysdbus.Manager, unitPath string) (unit, scope map[string]sysdbus.Value, err error) {
	if unit, err = m.GetAll(ctx, unitPath, sysdbus.InterfaceUnit); err != nil {
		return nil, nil, err
	}
	if scope, err = m.GetAll(ctx, unitPath, sysdbus.InterfaceScope); err != nil {
		return nil, nil, err
	}
	return unit, scope, nil
}

// verify is step 1: the readback of an existing scope and, when repair is
// set, the repair of its layout. Without repair (SCOPE_STATUS) nothing is
// changed and the layout's state is reported.
//
// An existing scope's After= is compared with the base set only: a pool
// added to the configuration after the scope was created has no ordering
// in it, and systemd offers no way to add one to a running scope through
// the methods this role may send. That is reported (layout.mount_order)
// and logged, never a conflict and never an incomplete layout: re-creating
// the scope, which stops every VM, stays an operator's decision.
func (b *scopeBackend) verify(ctx context.Context, m sysdbus.Manager, slice cgroupfs.Dir, unitPath string, repair bool) outcome {
	_, units := scopeMounts(b.cfg)
	unit, scope, err := readProps(ctx, m, unitPath)
	if err != nil {
		return fail(pb.Status_SCOPE_UNKNOWN, role.ReasonUnreadable, err)
	}
	rb, mismatch := readback(mandatoryProps(nil), unit, scope)
	if mismatch != nil {
		return fail(pb.Status_SCOPE_CONFLICT, role.ReasonScopeProperty, mismatch)
	}
	sd, err := slice.Open(layout.ScopeUnit)
	if err != nil {
		return fail(pb.Status_SCOPE_UNKNOWN, role.ReasonUnreadable, err)
	}
	defer func() { _ = sd.Close() }()
	complete, anchored, out := b.checkLayout(sd, repair)
	if out != nil {
		return *out
	}
	rb = append(rb, b.droppedReadback(unit, scope)...)
	order := b.mountOrder(units, unit)
	rb = append(rb, propReadback{layoutAnchor, presence(anchored)}, propReadback{layoutComplete, strconv.FormatBool(complete)}, order)
	return b.info(sd, rb)
}

// mountOrder reports whether the scope's After= covers the mount unit of the
// state mount and of every configured pool: "covered", or "uncovered"
// followed by the mount units it lacks. An uncovered mount is logged.
func (b *scopeBackend) mountOrder(units []string, unit map[string]sysdbus.Value) propReadback {
	after, _ := unit[propAfter].Strings()
	var missing []string
	for _, u := range units {
		if !slices.Contains(after, u) {
			missing = append(missing, u)
		}
	}
	if len(missing) == 0 || guard.Off(guard.ScopeMountOrderReported) {
		return propReadback{layoutMountOrder, mountOrderCovered}
	}
	value := truncate(mountOrderUncovered+" "+strings.Join(missing, " "), readbackValueMaxBytes)
	b.orderMu.Lock()
	changed := value != b.lastOrder
	b.lastOrder = value
	b.orderMu.Unlock()
	if changed {
		b.log.Info("the VM scope is not ordered after every configured mount: at shutdown it may stop after them; re-creating the scope (which stops every VM) adds the ordering",
			"audit", true, "uncovered", missing)
	}
	return propReadback{layoutMountOrder, value}
}

// droppedReadback renders the optional properties as read back.
func (b *scopeBackend) droppedReadback(unit, scope map[string]sysdbus.Value) []propReadback {
	paths, _ := scopeMounts(b.cfg)
	var out []propReadback
	for _, p := range optionalProps(paths) {
		src := scope
		if p.iface == sysdbus.InterfaceUnit {
			src = unit
		}
		got, ok := src[p.name]
		out = append(out, propReadback{p.name, render(p, got, ok)})
	}
	return out
}

func presence(ok bool) string {
	if ok {
		return layoutPresent
	}
	return layoutAbsent
}

// checkLayout checks (and with repair, repairs) the layout under the scope
// directory sd: no process in the scope root but anchor-uid ones (moved to
// anchor/), a live anchor in anchor/ (re-anchored when empty), the
// controllers, helpers/ and vms/, and the descendant bounds. It returns
// whether the layout is complete and anchored, or a refusal.
func (b *scopeBackend) checkLayout(sd cgroupfs.Dir, repair bool) (complete, anchored bool, out *outcome) {
	refuse := func(o outcome) (bool, bool, *outcome) { return false, false, &o }
	rootProcs, err := cgroupfs.ReadProcs(sd)
	if err != nil {
		return refuse(fail(pb.Status_SCOPE_UNKNOWN, role.ReasonUnreadable, err))
	}
	for _, pid := range rootProcs {
		uid, err := b.o.ProcUID(pid)
		if err != nil {
			return refuse(fail(pb.Status_SCOPE_UNKNOWN, role.ReasonUnreadable, err))
		}
		if uid != b.cfg.AnchorUID && !guard.Off(guard.ScopeRootForeignProcess) {
			return refuse(fail(pb.Status_SCOPE_CONFLICT, role.ReasonScopeConflict,
				fmt.Errorf("process %d of uid %d in the scope root", pid, uid)))
		}
	}
	complete = true
	anchorDir, err := sd.Open(layout.AnchorDir)
	switch {
	case errors.Is(err, fs.ErrNotExist) && repair:
		if err := sd.Mkdir(layout.AnchorDir); err != nil {
			return refuse(fail(pb.Status_INTERNAL, role.ReasonInternal, err))
		}
		if anchorDir, err = sd.Open(layout.AnchorDir); err != nil {
			return refuse(fail(pb.Status_INTERNAL, role.ReasonInternal, err))
		}
	case errors.Is(err, fs.ErrNotExist):
		complete = false
	case err != nil:
		return refuse(fail(pb.Status_SCOPE_UNKNOWN, role.ReasonUnreadable, err))
	}
	if anchorDir != nil {
		defer func() { _ = anchorDir.Close() }()
		if repair {
			for _, pid := range rootProcs {
				if o := b.moveToAnchor(anchorDir, pid); o != nil {
					return refuse(*o)
				}
			}
			rootProcs = nil
		}
		procs, err := cgroupfs.ReadProcs(anchorDir)
		if err != nil {
			return refuse(fail(pb.Status_SCOPE_UNKNOWN, role.ReasonUnreadable, err))
		}
		for _, pid := range procs {
			uid, err := b.o.ProcUID(pid)
			if err != nil {
				return refuse(fail(pb.Status_SCOPE_UNKNOWN, role.ReasonUnreadable, err))
			}
			if uid != b.cfg.AnchorUID && !guard.Off(guard.ScopeRootForeignProcess) {
				return refuse(fail(pb.Status_SCOPE_CONFLICT, role.ReasonScopeConflict,
					fmt.Errorf("process %d of uid %d in anchor/", pid, uid)))
			}
		}
		anchored = len(procs) > 0
		if !anchored && repair {
			if err := b.reanchor(anchorDir); err != nil {
				return refuse(fail(pb.Status_INTERNAL, role.ReasonInternal, err))
			}
			anchored = true
		}
	}
	if len(rootProcs) > 0 {
		complete = false
	}
	ok, err := b.completeLayout(sd, repair)
	if err != nil {
		return refuse(fail(pb.Status_INTERNAL, role.ReasonInternal, err))
	}
	return complete && ok && anchored, anchored, nil
}

// moveToAnchor moves an anchor-uid process of the scope root into anchor/,
// pinned by a pidfd: the uid is checked again while the pin is held, and
// the process must still be alive after the move, so a recycled pid never
// moves another process. A process that exited before the move is skipped.
func (b *scopeBackend) moveToAnchor(anchorDir cgroupfs.Dir, pid int) *outcome {
	ref, err := b.o.PidRef(pid)
	if err != nil {
		if errors.Is(err, unix.ESRCH) {
			return nil
		}
		o := fail(pb.Status_SCOPE_UNKNOWN, role.ReasonUnreadable, err)
		return &o
	}
	defer func() { _ = ref.Close() }()
	uid, err := b.o.ProcUID(pid)
	if !ref.Alive() {
		return nil
	}
	if err != nil {
		o := fail(pb.Status_SCOPE_UNKNOWN, role.ReasonUnreadable, err)
		return &o
	}
	if uid != b.cfg.AnchorUID && !guard.Off(guard.ScopeRootForeignProcess) {
		o := fail(pb.Status_SCOPE_CONFLICT, role.ReasonScopeConflict, fmt.Errorf("process %d of uid %d in the scope root", pid, uid))
		return &o
	}
	if err := anchorDir.Write(layout.FileProcs, strconv.Itoa(pid)); err != nil {
		o := fail(pb.Status_INTERNAL, role.ReasonInternal, err)
		return &o
	}
	if !ref.Alive() && !guard.Off(guard.ScopeMovePinned) {
		b.log.Info("a process exited while it was moved into anchor/; its pid may now name another process", "audit", true, "pid", pid)
		o := fail(pb.Status_INTERNAL, role.ReasonInternal, fmt.Errorf("process %d exited during the move", pid))
		return &o
	}
	return nil
}

// reanchor starts a new anchor directly in anchor/ of a scope that lives on
// without one, checks it landed there, and tells it the scope is complete.
func (b *scopeBackend) reanchor(anchorDir cgroupfs.Dir) error {
	h, err := b.o.Anchors.Spawn(anchorDir.Fd())
	if err != nil {
		return fmt.Errorf("re-anchor: %w", err)
	}
	defer func() { _ = h.Close() }()
	procs, err := cgroupfs.ReadProcs(anchorDir)
	if err != nil || !slices.Contains(procs, h.PID()) {
		h.Release(b.o.ReleaseTimeout)
		return fmt.Errorf("re-anchor: the anchor is not in anchor/ (%v)", err)
	}
	if err := h.Anchor(); err != nil {
		return fmt.Errorf("re-anchor: %w", err)
	}
	b.log.Info("VM scope re-anchored", "audit", true, "pid", h.PID())
	return nil
}

// completeLayout enables the controllers and creates helpers/ and vms/
// with their controllers and descendant bounds (when repair is set); it
// reports whether everything was already, or now is, in place.
func (b *scopeBackend) completeLayout(sd cgroupfs.Dir, repair bool) (bool, error) {
	complete := true
	ok, err := ensureControllers(sd, delegatedControllers, repair)
	if err != nil {
		return false, err
	}
	complete = complete && ok
	helpersMax := int(b.cfg.Slots) + helperLeafMargin
	for _, d := range []struct {
		name  string
		ctrls []string
		max   int
	}{
		{layout.HelpersDir, []string{"memory", "pids"}, helpersMax},
		{layout.VMsDir, []string{"cpu", "memory", "pids"}, b.cfg.VMLeafCapacity()},
	} {
		c, err := sd.Open(d.name)
		if errors.Is(err, fs.ErrNotExist) && repair {
			if err := sd.Mkdir(d.name); err != nil && !errors.Is(err, fs.ErrExist) {
				return false, err
			}
			c, err = sd.Open(d.name)
		}
		if errors.Is(err, fs.ErrNotExist) {
			complete = false
			continue
		}
		if err != nil {
			return false, err
		}
		// A scope made before the helpers set a cgroup's mode explicitly
		// has these 0700 (the helpers' umask): the agent, which reads its
		// leaves' cgroup.events itself, could not reach them.
		okMode, err := sd.RepairMode(d.name, repair)
		if err != nil {
			_ = c.Close()
			return false, err
		}
		complete = complete && okMode
		ok, err := ensureControllers(c, d.ctrls, repair)
		if err == nil {
			var okMax bool
			okMax, err = ensureMax(c, d.max, repair)
			ok = ok && okMax
		}
		if err == nil && d.name == layout.VMsDir {
			var okMem bool
			okMem, err = ensureVMsMemory(c, b.cfg, repair)
			ok = ok && okMem
		}
		_ = c.Close()
		if err != nil {
			return false, err
		}
		complete = complete && ok
	}
	// The room for VM leaves is the configuration's (Config.VMLeafCapacity:
	// 0 unless VM leaves are configured), so a scope made before they were
	// is repaired to it.
	ok, err = ensureMax(sd, scopeFixedDirs+helpersMax+b.cfg.VMLeafCapacity(), repair)
	if err != nil {
		return false, err
	}
	return complete && ok, nil
}

// ensureControllers checks (and enables) controllers in d's subtree.
func ensureControllers(d cgroupfs.Dir, want []string, repair bool) (bool, error) {
	b, err := d.Read(layout.FileSubtreeControl)
	if err != nil {
		return false, err
	}
	have := strings.Fields(string(b))
	var missing []string
	for _, c := range want {
		if !slices.Contains(have, c) {
			missing = append(missing, "+"+c)
		}
	}
	if len(missing) == 0 {
		return true, nil
	}
	if !repair {
		return false, nil
	}
	if err := d.Write(layout.FileSubtreeControl, strings.Join(missing, " ")); err != nil {
		return false, err
	}
	return true, nil
}

// ensureMax checks (and sets) d's cgroup.max.descendants.
func ensureMax(d cgroupfs.Dir, n int, repair bool) (bool, error) {
	if guard.Off(guard.ScopeMaxDescendants) {
		return true, nil
	}
	b, err := d.Read(layout.FileMaxDescendants)
	if err != nil {
		return false, err
	}
	if strings.TrimSpace(string(b)) == strconv.Itoa(n) {
		return true, nil
	}
	if !repair {
		return false, nil
	}
	if err := d.Write(layout.FileMaxDescendants, strconv.Itoa(n)); err != nil {
		return false, err
	}
	return true, nil
}

// ensureVMsMemory checks (and sets) vms/memory.max to the configured memory
// budget of every VM together ("max" without VM leaves).
func ensureVMsMemory(d cgroupfs.Dir, cfg *config.Config, repair bool) (bool, error) {
	if guard.Off(guard.ScopeVMsMemoryBudget) {
		return true, nil
	}
	want := "max"
	if cfg.VMEnabled() {
		want = strconv.FormatUint(cfg.VMLeaves.HostMemoryBytes, 10)
	}
	b, err := d.Read(layout.FileMemoryMax)
	if err != nil {
		return false, err
	}
	if strings.TrimSpace(string(b)) == want {
		return true, nil
	}
	if !repair {
		return false, nil
	}
	if err := d.Write(layout.FileMemoryMax, want); err != nil {
		return false, err
	}
	return true, nil
}

// info builds the answer from the scope directory sd.
func (b *scopeBackend) info(sd cgroupfs.Dir, rb []propReadback) outcome {
	boot, err := b.o.BootID()
	if err != nil {
		return fail(pb.Status_SCOPE_UNKNOWN, role.ReasonUnreadable, err)
	}
	ino, err := sd.Ino()
	if err != nil {
		return fail(pb.Status_SCOPE_UNKNOWN, role.ReasonUnreadable, err)
	}
	si := &pb.ScopeInfo{BootId: boot[:], CgroupId: ino}
	for _, r := range rb {
		si.Properties = append(si.Properties, &pb.PropertyReadback{Name: r.name, Value: r.value})
	}
	paths, _ := scopeMounts(b.cfg)
	b.probeMu.RLock()
	for _, p := range optionalProps(paths) {
		if b.probed && !b.accepted[p.name] {
			si.Dropped = append(si.Dropped, p.name)
		}
	}
	b.probeMu.RUnlock()
	return outcome{status: pb.Status_OK, reason: role.ReasonNone, info: si}
}

// create runs steps 3 to 9 for a missing scope. lost reports that another
// creator won (the unit exists): the caller reads the scope again.
func (b *scopeBackend) create(ctx context.Context, m sysdbus.Manager, slice cgroupfs.Dir) (outcome, bool) {
	paths, units := scopeMounts(b.cfg)
	if !guard.Off(guard.ScopeMountPrecondition) {
		if b.cfg.VMScope.StateMount == "" {
			return fail(pb.Status_UNSUPPORTED_HOST, role.ReasonMount, errors.New("no state mount is configured")), false
		}
		for _, sp := range b.mountSpecs() {
			if sp.FSUUID == "" || sp.FSUUID == PlaceholderUUID {
				return fail(pb.Status_UNSUPPORTED_HOST, role.ReasonMount,
					fmt.Errorf("%s: no filesystem UUID is configured (the placeholder must be replaced)", sp.Path)), false
			}
		}
		if err := b.o.Mounts.Check(b.mountSpecs()); err != nil {
			return fail(pb.Status_UNSUPPORTED_HOST, role.ReasonMount, err), false
		}
	}
	if err := b.probe(ctx, m, paths); err != nil {
		return fail(pb.Status_UNSUPPORTED_HOST, role.ReasonUnsupportedProbe, err), false
	}
	h, err := b.o.Anchors.Spawn(-1)
	if err != nil {
		return fail(pb.Status_INTERNAL, role.ReasonInternal, err), false
	}
	defer func() { _ = h.Close() }()
	props := mandatoryProps(units)
	b.probeMu.RLock()
	for _, p := range optionalProps(paths) {
		if b.accepted[p.name] {
			props = append(props, p)
		}
	}
	b.probeMu.RUnlock()
	all := make([]sysdbus.Property, 0, len(props)+1)
	for _, p := range props {
		all = append(all, sysdbus.Property{Name: p.name, Value: p.value})
	}
	all = append(all, b.anchorProperty(h))
	if err := m.Subscribe(ctx); err != nil {
		b.abort(slice, h)
		return fail(pb.Status_SCOPE_UNKNOWN, role.ReasonUnreadable, err), false
	}
	unsubscribed := false
	unsubscribe := func() {
		if unsubscribed {
			return
		}
		unsubscribed = true
		uctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), unsubscribeTimeout)
		defer cancel()
		_ = m.Unsubscribe(uctx)
	}
	defer unsubscribe()
	job, err := m.StartTransientUnit(ctx, layout.ScopeUnit, scopeStartMode, all)
	switch {
	case sysdbus.ErrorName(err) == sysdbus.ErrUnitExists:
		b.abort(slice, h)
		return outcome{}, true
	case err != nil && refusedByName(err):
		b.abort(slice, h)
		return fail(pb.Status_UNSUPPORTED_HOST, role.ReasonScopeProperty, err), false
	case err != nil:
		b.abort(slice, h)
		return fail(pb.Status_INTERNAL, role.ReasonScopeCreateFailed, err), false
	}
	jctx, cancel := context.WithTimeout(ctx, b.o.JobTimeout)
	result, err := m.WaitJob(jctx, job)
	cancel()
	// No signal is needed past the job: stop them before the readback.
	unsubscribe()
	if err != nil {
		b.abort(slice, h)
		return fail(pb.Status_TIMEOUT, role.ReasonDeadline, err), false
	}
	if result != "done" {
		b.abort(slice, h)
		return fail(pb.Status_INTERNAL, role.ReasonScopeCreateFailed, fmt.Errorf("scope job %s", result)), false
	}
	out := b.finish(ctx, m, slice, h, props)
	if out.status != pb.Status_OK {
		b.abort(slice, h)
		return out, false
	}
	b.log.Info("VM scope created", "audit", true, "cgroup_id", out.info.GetCgroupId(), "anchor_pid", h.PID(),
		"dropped", out.info.GetDropped())
	return out, false
}

// finish runs steps 6 to 9 once the scope's job is done.
func (b *scopeBackend) finish(ctx context.Context, m sysdbus.Manager, slice cgroupfs.Dir, h anchor.Handle, props []scopeProp) outcome {
	path, err := m.GetUnit(ctx, layout.ScopeUnit)
	if err != nil {
		return fail(pb.Status_SCOPE_UNKNOWN, role.ReasonUnreadable, err)
	}
	unit, scope, err := readProps(ctx, m, path)
	if err != nil {
		return fail(pb.Status_SCOPE_UNKNOWN, role.ReasonUnreadable, err)
	}
	rb, mismatch := readback(props, unit, scope)
	if mismatch != nil {
		return fail(pb.Status_UNSUPPORTED_HOST, role.ReasonScopeProperty, mismatch)
	}
	sd, err := slice.Open(layout.ScopeUnit)
	if err != nil {
		return fail(pb.Status_SCOPE_UNKNOWN, role.ReasonUnreadable, err)
	}
	defer func() { _ = sd.Close() }()
	// The anchor's PIDs/PIDFDs cannot be read back: the scope must hold
	// exactly the anchor.
	procs, err := cgroupfs.ReadProcs(sd)
	if err != nil {
		return fail(pb.Status_SCOPE_UNKNOWN, role.ReasonUnreadable, err)
	}
	if len(procs) != 1 || procs[0] != h.PID() {
		return fail(pb.Status_SCOPE_CONFLICT, role.ReasonScopeConflict, fmt.Errorf("the new scope holds %v, not the anchor %d", procs, h.PID()))
	}
	if err := sd.Mkdir(layout.AnchorDir); err != nil && !errors.Is(err, fs.ErrExist) {
		return fail(pb.Status_INTERNAL, role.ReasonInternal, err)
	}
	ad, err := sd.Open(layout.AnchorDir)
	if err != nil {
		return fail(pb.Status_INTERNAL, role.ReasonInternal, err)
	}
	defer func() { _ = ad.Close() }()
	if err := ad.Write(layout.FileProcs, strconv.Itoa(h.PID())); err != nil {
		return fail(pb.Status_INTERNAL, role.ReasonInternal, err)
	}
	moved, err := cgroupfs.ReadProcs(ad)
	if err != nil || !slices.Contains(moved, h.PID()) || !h.Alive() {
		return fail(pb.Status_INTERNAL, role.ReasonInternal, fmt.Errorf("the anchor did not reach anchor/ (%v)", err))
	}
	ok, err := b.completeLayout(sd, true)
	if err != nil || !ok {
		return fail(pb.Status_INTERNAL, role.ReasonInternal, fmt.Errorf("complete the scope layout: %v", err))
	}
	if err := h.Anchor(); err != nil {
		return fail(pb.Status_INTERNAL, role.ReasonInternal, err)
	}
	rb = append(rb, b.droppedReadback(unit, scope)...)
	rb = append(rb, propReadback{layoutAnchor, layoutPresent}, propReadback{layoutComplete, "true"}, propReadback{layoutMountOrder, mountOrderCovered})
	return b.info(sd, rb)
}

// anchorProperty hands the anchor to systemd: by pidfd where systemd takes
// one, else by pid (the anchor is an unreaped child, so its pid cannot be
// reused meanwhile).
func (b *scopeBackend) anchorProperty(h anchor.Handle) sysdbus.Property {
	b.probeMu.RLock()
	pidfds := b.pidfds
	b.probeMu.RUnlock()
	if pidfds && h.PidFD() >= 0 {
		return sysdbus.Property{Name: propPIDFDs, Value: sysdbus.PIDFDsValue([]int{h.PidFD()})}
	}
	return sysdbus.Property{Name: propPIDs, Value: sysdbus.PIDsValue([]uint32{uint32(h.PID())})} // #nosec G115 -- a pid is positive and fits in 32 bits
}

// abort ends a failed creation: the lifeline is closed without the
// Anchored byte, so the anchor exits and the scope (if any) empties and is
// collected. Only an anchor that does not exit in time, sitting alone in
// the scope root, is killed through the scope root's cgroup.kill.
func (b *scopeBackend) abort(slice cgroupfs.Dir, h anchor.Handle) {
	if guard.Off(guard.AnchorLifeline) {
		return
	}
	if h.Release(b.o.ReleaseTimeout) {
		return
	}
	sd, err := slice.Open(layout.ScopeUnit)
	if err != nil {
		b.log.Error(err, "an anchor did not exit and the scope cannot be read", "pid", h.PID())
		return
	}
	defer func() { _ = sd.Close() }()
	procs, err := cgroupfs.ReadProcs(sd)
	exactly := err == nil && len(procs) == 1 && procs[0] == h.PID()
	// cgroup.kill kills the whole subtree: the root holding only the anchor
	// must also have no child cgroup at all.
	if exactly && !guard.Off(guard.ScopeKillNoDescendants) {
		kids, kerr := sd.Children()
		if kerr != nil || len(kids) != 0 {
			exactly = false
			err = kerr
		}
	}
	if !exactly && !guard.Off(guard.ScopeKillOnlyAnchor) {
		b.log.Error(err, "an anchor did not exit; the scope root holds other processes and is not killed", "pid", h.PID(), "procs", procs)
		return
	}
	if err := sd.Write(layout.FileKill, "1"); err != nil {
		b.log.Error(err, "cannot kill the scope root holding only the anchor", "pid", h.PID())
		return
	}
	b.log.Info("killed the scope root holding only an anchor that did not exit", "audit", true, "pid", h.PID())
}

// mountSpecs are the mounts of the precondition.
func (b *scopeBackend) mountSpecs() []MountSpec {
	specs := []MountSpec{{Path: b.cfg.VMScope.StateMount, FSUUID: b.cfg.VMScope.StateFSUUID}}
	for _, p := range b.cfg.Pools {
		specs = append(specs, MountSpec{Path: p.Mount, FSUUID: p.FSUUID})
	}
	return specs
}

// probe decides, once per helper process, which optional properties
// systemd accepts on a scope and whether it takes the anchor by pidfd: each
// in a throwaway probe scope holding a throwaway anchor, released at once.
// A refusal by D-Bus error name decides "not accepted"; any other error
// leaves the probe undecided and fails the creation.
func (b *scopeBackend) probe(ctx context.Context, m sysdbus.Manager, mounts []string) error {
	b.probeMu.RLock()
	probed := b.probed
	b.probeMu.RUnlock()
	if probed {
		return nil
	}
	accepted := map[string]bool{}
	pidfdProp := scopeProp{name: propPIDFDs}
	for _, p := range append([]scopeProp{pidfdProp}, optionalProps(mounts)...) {
		ok, err := b.probeOne(ctx, m, p)
		if err != nil {
			return fmt.Errorf("probe %s: %w", p.name, err)
		}
		accepted[p.name] = ok
	}
	pidfds := accepted[propPIDFDs]
	delete(accepted, propPIDFDs)
	b.probeMu.Lock()
	b.pidfds, b.accepted, b.probed = pidfds, accepted, true
	b.probeMu.Unlock()
	b.log.Info("VM scope properties probed", "pidfds", pidfds, "accepted", accepted)
	return nil
}

// probeOne creates one probe scope with property p (or, for PIDFDs, the
// anchor passed by pidfd).
func (b *scopeBackend) probeOne(ctx context.Context, m sysdbus.Manager, p scopeProp) (bool, error) {
	h, err := b.o.Anchors.Spawn(-1)
	if err != nil {
		return false, err
	}
	defer func() {
		h.Release(b.o.ReleaseTimeout)
		_ = h.Close()
	}()
	props := []sysdbus.Property{
		{Name: propSlice, Value: sysdbus.StringValue(layout.SliceUnit)},
		{Name: propCollectMode, Value: sysdbus.StringValue(valueCollectInactive)},
	}
	if p.name == propPIDFDs {
		if h.PidFD() < 0 {
			return false, nil
		}
		props = append(props, sysdbus.Property{Name: propPIDFDs, Value: sysdbus.PIDFDsValue([]int{h.PidFD()})})
	} else {
		props = append(props, sysdbus.Property{Name: p.name, Value: p.value},
			sysdbus.Property{Name: propPIDs, Value: sysdbus.PIDsValue([]uint32{uint32(h.PID())})}) // #nosec G115 -- a pid fits in 32 bits
	}
	// A name unique to this process and probe: a probe scope left by an
	// earlier one (an anchor that did not exit) can never answer for this
	// probe, and a name that exists all the same is undecided.
	b.probeSeq++
	name := fmt.Sprintf("%s%s-%d-%d.scope", probeUnitPrefix, strings.ToLower(p.name), os.Getpid(), b.probeSeq)
	_, err = m.StartTransientUnit(ctx, name, scopeStartMode, props)
	switch {
	case err == nil:
		return true, nil
	case sysdbus.ErrorName(err) == sysdbus.ErrUnitExists:
		return false, fmt.Errorf("probe scope %s already exists: undecided", name)
	case refusedByName(err):
		return false, nil
	}
	return false, err
}

// readBootID reads the boot id.
func readBootID() ([16]byte, error) {
	var out [16]byte
	b, err := os.ReadFile(BootIDPath)
	if err != nil {
		return out, fmt.Errorf("read the boot id: %w", err)
	}
	return parseBootID(string(b))
}

// parseBootID parses a boot id in UUID form.
func parseBootID(s string) ([16]byte, error) {
	var out [16]byte
	h := strings.ReplaceAll(strings.TrimSpace(s), "-", "")
	b, err := hex.DecodeString(h)
	if err != nil || len(b) != 16 {
		return out, fmt.Errorf("malformed boot id %q", strings.TrimSpace(s))
	}
	copy(out[:], b)
	return out, nil
}

// procUID reads a process's real uid from /proc/<pid>/status.
func procUID(pid int) (uint32, error) {
	return procUIDAt("/proc", pid)
}

// procUIDAt reads a process's real uid under a proc root.
func procUIDAt(root string, pid int) (uint32, error) {
	b, err := os.ReadFile(root + "/" + strconv.Itoa(pid) + "/status")
	if err != nil {
		return 0, fmt.Errorf("read the status of process %d: %w", pid, err)
	}
	ids, err := statusIDs(b, "Uid:")
	if err != nil {
		return 0, fmt.Errorf("process %d: %w", pid, err)
	}
	return ids[0], nil
}

// statusIDs parses the four ids of a Uid: or Gid: line of a status file.
func statusIDs(b []byte, key string) ([4]uint32, error) {
	var out [4]uint32
	for _, line := range strings.Split(string(b), "\n") {
		rest, ok := strings.CutPrefix(line, key)
		if !ok {
			continue
		}
		f := strings.Fields(rest)
		if len(f) != 4 {
			return out, fmt.Errorf("malformed %s line", key)
		}
		for i, s := range f {
			v, err := strconv.ParseUint(s, 10, 32)
			if err != nil {
				return out, fmt.Errorf("malformed %s line", key)
			}
			out[i] = uint32(v)
		}
		return out, nil
	}
	return out, fmt.Errorf("no %s line", key)
}
