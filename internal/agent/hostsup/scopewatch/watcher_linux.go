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

// Package scopewatch is the per-host agent's watcher of the VM scope
// (development builds only).
//
// The agent holds no privilege: it reads the cgroup tree (read-only) and
// asks the scope helper. Every pass (every 5 seconds, and before anything
// that relies on the scope) it compares two independent signals, the scope
// directory (opened once, on the cgroup v2 file system, its inode the
// scope's cgroup id) and the scope helper's SCOPE_STATUS, and reaches one
// verdict:
//
//   - verified: both agree on the same scope, in this boot. A generation the
//     journal does not hold yet is recorded first (replaced, when an older
//     one of this boot is replaced: every leaf of the old one is gone).
//   - missing: the slice is readable, the directory absent, and the helper
//     reports the unit missing. Only then does the agent ask for a scope
//     (ENSURE_SCOPE), with a backoff from 5 to 60 seconds.
//   - unreadable: anything else that is an error. Nothing is decided and
//     nothing is created.
//   - conflict: the directory and the unit disagree. Nothing is created;
//     the conflict is logged.
//
// A slow read-back is not a changed scope. The helper's SCOPE_STATUS asks
// systemd over D-Bus, and systemd may be busy for seconds (a host whose
// units and mounts churn). When that read-back is unreadable but not
// negative (neither missing nor a conflict), the directory is present with
// the inode the helper last confirmed, in the same boot, and that
// confirmation is no older than ReadbackGrace, the pass keeps the verified
// scope (State.Held). Anything else (a missing or conflicting answer,
// another directory inode, another boot, or a confirmation older than the
// grace) is decided as before, at once.
//
// A verified scope whose layout is incomplete (its anchor gone, a parent
// directory missing) is repaired through ENSURE_SCOPE. The watcher asks for
// a repair only of a scope it saw on both signals; the scope role may still
// create a new scope if the old one vanished in between, which the watcher
// then reads again and records as a new generation.
package scopewatch

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"

	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/cgroupfs"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/client"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/hostsup/hostsuppb"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/layout"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/role"
	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
)

// Watcher defaults.
const (
	// DefaultEvery is the time between two passes.
	DefaultEvery = 5 * time.Second
	// DefaultMinBackoff and DefaultMaxBackoff bound the wait between two
	// ENSURE_SCOPE requests that failed.
	DefaultMinBackoff = 5 * time.Second
	DefaultMaxBackoff = 60 * time.Second
	// DefaultReadbackGrace is how long after the helper's last confirmation
	// a transiently unreadable read-back keeps the verified scope.
	DefaultReadbackGrace = 30 * time.Second
	// MaxReadbackGrace bounds ReadbackGrace.
	MaxReadbackGrace = time.Minute
	// bootIDPath holds the boot id.
	bootIDPath = "/proc/sys/kernel/random/boot_id"
)

// Verdict is a pass's verdict.
type Verdict uint8

// The verdicts.
const (
	// Unreadable: nothing could be decided.
	Unreadable Verdict = iota
	// Verified: the scope is the one recorded, in this boot.
	Verified
	// Replaced: a new generation was recorded in this pass (then verified).
	Replaced
	// Missing: the scope is missing on both signals.
	Missing
	// Conflict: the signals disagree.
	Conflict
)

// String names the verdict.
func (v Verdict) String() string {
	return [...]string{"unreadable", "verified", "replaced", "missing", "conflict"}[v]
}

// Identity is a scope's identity: boot id and cgroup id.
type Identity struct {
	// BootID is the boot the scope lives in.
	BootID [16]byte
	// CgroupID is the scope directory's inode.
	CgroupID uint64
}

// State is the result of a pass.
type State struct {
	// Verdict is the pass's verdict.
	Verdict Verdict
	// Identity is the scope's, for Verified and Replaced.
	Identity Identity
	// At is when the pass ended.
	At time.Time
	// Err is why the verdict is not Verified, when there is a cause; for a
	// held verdict, why the read-back failed.
	Err error
	// Held is set when the helper's read-back failed transiently and the
	// verdict keeps the scope the helper last confirmed (same directory
	// inode, same boot, within ReadbackGrace).
	Held bool
}

// Helper is the scope helper.
type Helper interface {
	// ScopeStatus reads the scope back.
	ScopeStatus(ctx context.Context) (client.ScopeInfo, error)
	// EnsureScope creates or repairs the scope.
	EnsureScope(ctx context.Context) (client.ScopeInfo, error)
}

// Options configures a Watcher.
type Options struct {
	// Helper is the scope helper. Required.
	Helper Helper
	// Store keeps the generation records. Required.
	Store Store
	// HelperVersion is recorded with a new generation.
	HelperVersion string
	// OpenSlice opens the slice's cgroup directory, read-only (default
	// layout.SliceDir).
	OpenSlice func() (cgroupfs.Dir, error)
	// BootID reads the boot id (default /proc/sys/kernel/random/boot_id).
	BootID func() ([16]byte, error)
	// Now is the clock (default time.Now).
	Now func() time.Time
	// Every is the time between passes (default DefaultEvery).
	Every time.Duration
	// MinBackoff and MaxBackoff bound the ENSURE_SCOPE retries.
	MinBackoff, MaxBackoff time.Duration
	// ReadbackGrace is how long after the helper's last confirmation a
	// transiently unreadable read-back keeps the verified scope (default
	// DefaultReadbackGrace, at most MaxReadbackGrace; negative: never).
	ReadbackGrace time.Duration
	// Log receives the watcher's records.
	Log logr.Logger
}

// Watcher watches the VM scope.
type Watcher struct {
	o Options

	// pass serialises passes.
	pass sync.Mutex

	mu      sync.Mutex
	state   State
	backoff time.Duration
	nextTry time.Time
	// mountOrder is the last mount order seen.
	mountOrder string
	// lastNoted, unverified and prevUnverified pace the logging of
	// unverified passes.
	lastNoted      string
	unverified     int
	prevUnverified bool
	// confirmed and confirmedAt are the scope the helper last confirmed
	// (a verified pass that was not held) and when.
	confirmed   Identity
	confirmedAt time.Time
	// prevHeld is set when the previous pass was held.
	prevHeld bool
}

// New returns a watcher.
func New(o Options) (*Watcher, error) {
	if o.Helper == nil || o.Store == nil {
		return nil, errors.New("scope watcher: a helper and a store are required")
	}
	if o.OpenSlice == nil {
		o.OpenSlice = func() (cgroupfs.Dir, error) { return cgroupfs.Open(layout.SliceDir, cgroupfs.Options{}) }
	}
	if o.BootID == nil {
		o.BootID = readBootID
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Every <= 0 {
		o.Every = DefaultEvery
	}
	if o.MinBackoff <= 0 {
		o.MinBackoff = DefaultMinBackoff
	}
	if o.MaxBackoff < o.MinBackoff {
		o.MaxBackoff = max(DefaultMaxBackoff, o.MinBackoff)
	}
	if o.ReadbackGrace == 0 {
		o.ReadbackGrace = DefaultReadbackGrace
	}
	o.ReadbackGrace = min(o.ReadbackGrace, MaxReadbackGrace)
	return &Watcher{o: o}, nil
}

// Run runs a pass every Every until ctx ends.
func (w *Watcher) Run(ctx context.Context) {
	t := time.NewTicker(w.o.Every)
	defer t.Stop()
	for {
		w.Check(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// State returns the last pass's state.
func (w *Watcher) State() State {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.state
}

// VerifiedScope returns the scope generation of the last pass when it was
// verified and is no older than two periods; ok is false otherwise.
func (w *Watcher) VerifiedScope() (uint64, bool) {
	s := w.State()
	if (s.Verdict != Verified && s.Verdict != Replaced) || w.o.Now().Sub(s.At) > 2*w.o.Every {
		return 0, false
	}
	return s.Identity.CgroupID, true
}

// ErrMountOrder is returned by MountOrderCovers for a mount the scope is
// not known to be ordered after.
var ErrMountOrder = errors.New("the VM scope is not ordered after the mount")

// MountOrderCovers returns nil when the last pass verified the scope (no
// older than two periods) and found it ordered after the mount unit of the
// mount point mountPath. A process spawned into the scope from a pool the
// scope is not ordered after could outlive that pool's mount at shutdown;
// callers refuse such a spawn.
func (w *Watcher) MountOrderCovers(mountPath string) error {
	if _, ok := w.VerifiedScope(); !ok {
		return fmt.Errorf("%w: the scope is not verified", ErrMountOrder)
	}
	w.mu.Lock()
	order := w.mountOrder
	w.mu.Unlock()
	if !(client.ScopeInfo{MountOrder: order}).MountOrderCovers(mountPath) {
		return fmt.Errorf("%w: %s (mount order %q)", ErrMountOrder, mountPath, truncate(order, 128))
	}
	return nil
}

// dirSignal is what the scope directory says.
type dirSignal uint8

const (
	dirUnreadable dirSignal = iota
	dirPresent
	dirAbsent
)

// helperSignal is what the scope helper says.
type helperSignal uint8

const (
	helperUnreadable helperSignal = iota
	helperOK
	helperMissing
	helperConflict
)

// Check runs one pass and returns its state.
func (w *Watcher) Check(ctx context.Context) State {
	w.pass.Lock()
	defer w.pass.Unlock()
	s := w.check(ctx)
	s.At = w.o.Now()
	w.note(s)
	w.mu.Lock()
	w.state = s
	switch {
	case (s.Verdict == Verified || s.Verdict == Replaced) && !s.Held:
		w.confirmed, w.confirmedAt = s.Identity, s.At
	case s.Verdict == Missing || s.Verdict == Conflict:
		// A negative answer ends what a later slow read-back may keep.
		w.confirmed, w.confirmedAt = Identity{}, time.Time{}
	}
	w.mu.Unlock()
	return s
}

// hold returns the verified state a transiently unreadable read-back keeps:
// the directory present with the inode the helper last confirmed, in the
// same boot, that confirmation no older than ReadbackGrace, and the
// helper's error neither missing nor a conflict (the caller's branch) nor
// any other refusal (transient: see transient).
func (w *Watcher) hold(boot [16]byte, ds dirSignal, ino uint64, herr error) (State, bool) {
	if w.o.ReadbackGrace <= 0 || ds != dirPresent || !transient(herr) {
		return State{}, false
	}
	w.mu.Lock()
	id, at := w.confirmed, w.confirmedAt
	w.mu.Unlock()
	if at.IsZero() {
		return State{}, false
	}
	same := id.CgroupID == ino && id.BootID == boot
	if guard.Off(guard.WatcherHoldSameScope) {
		same = true
	}
	if !same {
		return State{}, false
	}
	if w.o.Now().Sub(at) > w.o.ReadbackGrace && !guard.Off(guard.WatcherHoldBounded) {
		return State{}, false
	}
	return State{Verdict: Verified, Identity: id, Err: herr, Held: true}, true
}

// forget drops the helper's last confirmation.
func (w *Watcher) forget() {
	w.mu.Lock()
	w.confirmed, w.confirmedAt = Identity{}, time.Time{}
	w.mu.Unlock()
}

// transient reports whether the helper's error says only that the scope
// could not be read now: an unreadable SCOPE_UNKNOWN, a helper that timed
// out or was busy, or no answer (a timeout or a broken connection). Any
// other status the helper answered is not.
func transient(err error) bool {
	var se *client.StatusError
	if errors.As(err, &se) {
		switch se.Status {
		case pb.Status_SCOPE_UNKNOWN:
			return se.Reason == role.ReasonUnreadable
		case pb.Status_TIMEOUT, pb.Status_BUSY:
			return true
		}
		return false
	}
	return err != nil
}

// unverifiedSummaryEvery is how many unverified passes in a row are summed
// up in one record (about five minutes at the default period).
const unverifiedSummaryEvery = 60

// note logs an unverified verdict when it (or its cause) changes, and then
// a summary every unverifiedSummaryEvery passes while it lasts, instead of
// one record per pass.
func (w *Watcher) note(s State) {
	verified := s.Verdict == Verified || s.Verdict == Replaced
	key := s.Verdict.String() + "|" + errString(s.Err)
	w.mu.Lock()
	changed := key != w.lastNoted
	w.lastNoted = key
	if verified {
		w.unverified = 0
	} else {
		w.unverified++
	}
	n := w.unverified
	prevHeld := w.prevHeld
	w.prevHeld = s.Held
	w.mu.Unlock()
	switch {
	case s.Held && !prevHeld:
		w.o.Log.Info("VM scope read-back slow; keeping the verified scope", "cgroup_id", s.Identity.CgroupID, "cause", errString(s.Err))
	case s.Held:
		// The episode was logged when it started.
	case verified && prevHeld:
		w.o.Log.Info("VM scope read back again")
	case verified && changed && n == 0 && w.wasUnverified():
		w.o.Log.Info("VM scope verified again")
	case !verified && changed:
		w.o.Log.Info("VM scope not verified", "verdict", s.Verdict.String(), "cause", errString(s.Err))
	case !verified && n%unverifiedSummaryEvery == 0:
		w.o.Log.Info("VM scope still not verified", "verdict", s.Verdict.String(), "cause", errString(s.Err), "passes", n)
	}
	w.mu.Lock()
	w.prevUnverified = !verified
	w.mu.Unlock()
}

// wasUnverified reports whether the previous pass was unverified.
func (w *Watcher) wasUnverified() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.prevUnverified
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// check is one pass.
func (w *Watcher) check(ctx context.Context) State {
	boot, err := w.o.BootID()
	if err != nil {
		return State{Verdict: Unreadable, Err: err}
	}
	ds, ino, err := w.readDir()
	if ds == dirUnreadable {
		return State{Verdict: Unreadable, Err: err}
	}
	info, herr := w.o.Helper.ScopeStatus(ctx)
	hs := classify(herr)
	missing := ds == dirAbsent && hs == helperMissing
	if guard.Off(guard.WatcherTwoSignalMissing) {
		missing = ds == dirAbsent || hs == helperMissing
	}
	switch {
	case missing:
		return w.create(ctx, boot)
	case ds == dirPresent && hs == helperOK:
		if info.CgroupID != ino || info.BootID != boot {
			// The scope changed between the two reads: decide nothing now,
			// and keep nothing a later slow read-back could hold.
			w.forget()
			return State{Verdict: Unreadable, Err: fmt.Errorf("the helper reports scope %d, the directory is %d", info.CgroupID, ino)}
		}
		if !info.LayoutComplete {
			if rinfo, ok := w.ensure(ctx); ok {
				if rinfo.CgroupID != ino {
					// The scope changed during the repair: record the
					// one the directory now shows, or nothing.
					ds2, ino2, err := w.readDir()
					if ds2 != dirPresent || ino2 != rinfo.CgroupID || rinfo.BootID != boot {
						return State{Verdict: Unreadable, Err: fmt.Errorf("the scope changed during its repair: %v", err)}
					}
					ino = ino2
				}
				info = rinfo
			}
		}
		w.noteMountOrder(info)
		return w.verified(ctx, boot, ino, info)
	case hs == helperConflict || (ds == dirPresent && hs == helperMissing) || (ds == dirAbsent && hs == helperOK):
		return State{Verdict: Conflict, Err: fmt.Errorf("scope directory and unit disagree: %v", herr)}
	}
	if s, ok := w.hold(boot, ds, ino, herr); ok {
		return s
	}
	return State{Verdict: Unreadable, Err: herr}
}

// noteMountOrder logs, once per change, a scope that is not ordered after
// every configured mount (a pool added after the scope was created). It is
// not repairable without re-creating the scope, which stops every VM: it is
// reported, never acted on.
func (w *Watcher) noteMountOrder(info client.ScopeInfo) {
	w.mu.Lock()
	changed := info.MountOrder != w.mountOrder
	w.mountOrder = info.MountOrder
	w.mu.Unlock()
	if changed && info.MountOrder != "" && !info.MountOrderCovered() {
		w.o.Log.Info("the VM scope is not ordered after every configured mount; re-creating it (which stops every VM) is an operator's decision",
			"mount_order", info.MountOrder)
	}
}

// readDir reads the directory signal: the slice must be readable; the
// scope directory present (its inode) or absent.
func (w *Watcher) readDir() (dirSignal, uint64, error) {
	slice, err := w.o.OpenSlice()
	if err != nil {
		return dirUnreadable, 0, err
	}
	defer func() { _ = slice.Close() }()
	sd, err := slice.Open(layout.ScopeUnit)
	if errors.Is(err, fs.ErrNotExist) {
		return dirAbsent, 0, nil
	}
	if err != nil {
		return dirUnreadable, 0, err
	}
	defer func() { _ = sd.Close() }()
	ino, err := sd.Ino()
	if err != nil {
		return dirUnreadable, 0, err
	}
	return dirPresent, ino, nil
}

// classify reads the helper's answer.
func classify(err error) helperSignal {
	switch {
	case err == nil:
		return helperOK
	case client.IsStatus(err, pb.Status_SCOPE_UNKNOWN, role.ReasonScopeMissing):
		return helperMissing
	case client.IsStatus(err, pb.Status_SCOPE_CONFLICT, ""):
		return helperConflict
	}
	return helperUnreadable
}

// ensure asks the helper for ENSURE_SCOPE, within the backoff.
func (w *Watcher) ensure(ctx context.Context) (client.ScopeInfo, bool) {
	now := w.o.Now()
	w.mu.Lock()
	wait := now.Before(w.nextTry)
	w.mu.Unlock()
	if wait {
		return client.ScopeInfo{}, false
	}
	info, err := w.o.Helper.EnsureScope(ctx)
	w.mu.Lock()
	defer w.mu.Unlock()
	if err != nil {
		w.backoff = min(max(2*w.backoff, w.o.MinBackoff), w.o.MaxBackoff)
		w.nextTry = now.Add(w.backoff)
		w.o.Log.Error(err, "ENSURE_SCOPE failed", "retry_in", w.backoff.String())
		return client.ScopeInfo{}, false
	}
	w.backoff, w.nextTry = 0, time.Time{}
	return info, true
}

// create asks for a scope that is missing, then verifies it.
func (w *Watcher) create(ctx context.Context, boot [16]byte) State {
	info, ok := w.ensure(ctx)
	if !ok {
		return State{Verdict: Missing, Err: errors.New("the VM scope is missing")}
	}
	ds, ino, err := w.readDir()
	if ds != dirPresent {
		return State{Verdict: Unreadable, Err: fmt.Errorf("the new scope's directory: %v", err)}
	}
	if info.CgroupID != ino || info.BootID != boot {
		return State{Verdict: Unreadable, Err: fmt.Errorf("the helper created scope %d, the directory is %d", info.CgroupID, ino)}
	}
	w.noteMountOrder(info)
	return w.verified(ctx, boot, ino, info)
}

// verified records a generation the journal does not hold and returns the
// verdict.
func (w *Watcher) verified(ctx context.Context, boot [16]byte, ino uint64, info client.ScopeInfo) State {
	id := Identity{BootID: boot, CgroupID: ino}
	latest, err := w.o.Store.Latest(ctx)
	if err != nil {
		return State{Verdict: Unreadable, Err: err}
	}
	if latest != nil && latest.Identity() == id {
		return State{Verdict: Verified, Identity: id}
	}
	dropped := info.Dropped
	if len(dropped) > maxDropped {
		dropped = dropped[:maxDropped]
	}
	rec := Record{BootID: boot, CgroupID: ino, CreatedUnix: w.o.Now().Unix(), Dropped: dropped, HelperVersion: truncate(w.o.HelperVersion, maxName)}
	if err := w.o.Store.Put(ctx, rec); err != nil {
		return State{Verdict: Unreadable, Err: err}
	}
	if latest != nil && latest.BootID == boot {
		w.o.Log.Info("VM scope replaced: every leaf of the old scope is gone", "old_cgroup_id", latest.CgroupID, "cgroup_id", ino)
	} else {
		w.o.Log.Info("VM scope generation recorded", "cgroup_id", ino)
	}
	return State{Verdict: Replaced, Identity: id}
}

// truncate bounds s to n bytes at a rune boundary.
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := n
	for cut > 0 && (s[cut]&0xc0) == 0x80 {
		cut--
	}
	return s[:cut]
}

// readBootID reads the boot id.
func readBootID() ([16]byte, error) {
	b, err := os.ReadFile(bootIDPath)
	if err != nil {
		return [16]byte{}, fmt.Errorf("read the boot id: %w", err)
	}
	return ParseBootID(string(b))
}

// ParseBootID parses a boot id in UUID form.
func ParseBootID(s string) ([16]byte, error) {
	var out [16]byte
	b, err := hex.DecodeString(strings.ReplaceAll(strings.TrimSpace(s), "-", ""))
	if err != nil || len(b) != 16 {
		return out, fmt.Errorf("malformed boot id %q", strings.TrimSpace(s))
	}
	copy(out[:], b)
	if bytes.Equal(out[:], make([]byte, 16)) {
		return out, errors.New("the boot id is all zeros")
	}
	return out, nil
}
