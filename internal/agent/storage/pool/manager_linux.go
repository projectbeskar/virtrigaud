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

package pool

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/journal/journalpb"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/fsx"
)

// Pool layout: the subdirectories registration creates, in creation order,
// with their modes. The root itself is 0711.
var layout = []struct {
	name string
	mode uint32
}{
	{"cache", 0o700}, {"cache/tmp", 0o700}, {"cache/sha256", 0o700}, {"cache/trash", 0o700},
	{"staging", 0o700}, {"vms", 0o711}, {"trash", 0o700}, {"snaps", 0o700}, {probeDir, 0o700},
}

const (
	rootMode    = 0o711
	probeDir    = ".vrtg-probe"
	lostFound   = "lost+found"
	dirVMs      = "vms"
	dirTrash    = "trash"
	dirStaging  = "staging"
	cacheShare  = 5 // the cache quota is one fifth of the filesystem
	holdReregd  = "pool_reregistered"
	holdReverif = "reverify"
)

// Manager owns the configured pools of one agent.
type Manager struct {
	o        Options
	agentUID int

	mu        sync.Mutex // guards each pool's st, and recovered
	pools     map[string]*pool
	order     []string
	recovered bool
	// wake is signalled (never blocking) when a verification pass is
	// requested; the agent's storage loop runs it.
	wake chan struct{}
	// changed is signalled (never blocking) whenever a pool's status may
	// have changed; the storage report refreshes on it.
	changed chan struct{}
	// resumer serves resume-grow; nil until the disk bindings are open.
	resumer GrowResumer

	hooks hooks
}

// hooks are test hooks; zero in production.
type hooks struct {
	// trace receives the manager's own events ("sync:<guard>",
	// "commit:<what>") in order with the filesystem events.
	trace func(string)
	// fsTrace receives fsx events.
	fsTrace func(fsx.Event)
	// failSync makes the durability point named by the guard fail as an
	// fsync error would.
	failSync map[guard.Name]error
	// crash, when it returns true for a point, stops the operation there as
	// a crash would: nothing after it runs, nothing is committed.
	crash func(point string) bool
	// mountRoot replaces the STATX_ATTR_MOUNT_ROOT check (a test pool is a
	// directory, not a mount).
	mountRoot func(*fsx.File) (bool, error)
	// scanIdentity replaces the device and mount-root check of a directory
	// the scan opened (test mounts are directories of one filesystem).
	scanIdentity func(path string) (maj, min uint32, mountRoot bool, err error)
	// scan replaces the duplicate scan's walk; scanTimeout its bound.
	scan        func(poolUUID string) (int, error)
	scanTimeout time.Duration
}

// errCrashed is returned by a test crash point.
var errCrashed = errors.New("pool: simulated crash")

// pool is one configured pool. mu is the pool mutex: it spans every marker
// bump with its commit, every change of the pool record and every
// administration command on the pool.
type pool struct {
	cfg Config

	mu      sync.Mutex
	root    *fsx.Root
	part    *fsx.File
	repair  *RepairRef
	pending *Marker
	st      Status
	// needRecovery is set while the pool's storage recovery has failed and
	// not yet succeeded again (MarkRecoveryFailed, MarkRecovered): every
	// re-evaluation of the pool (an administration command, refused or
	// not) then reports RECOVERY_FAILED, never READY. Guarded by mu.
	needRecovery bool
	failDetail   string
	// verifyPass is the requested_seq of the verification pass the pool
	// record says the pool owes, 0 when none: the pool stays RECOVERING
	// (detail verify_pass) until FinishVerifyPass ends it. Guarded by mu,
	// and read under m.mu by RecoveryDone.
	verifyPass uint64
}

// Open opens the configured pools and runs the start-up checks on each one,
// in order, the first failure winning. A pool that fails a check is reported
// not ready with its reason; Open fails only when the configuration is
// invalid or the store cannot be read. Every pool that passes is RECOVERING
// until RecoveryDone.
func Open(ctx context.Context, o Options) (*Manager, error) { return openWith(ctx, o, hooks{}, -1) }

// openWith is Open with test hooks and, when agentUID is not negative, the
// agent uid a pool root must be owned by.
func openWith(ctx context.Context, o Options, h hooks, agentUID int) (*Manager, error) {
	if o.Journal == nil {
		return nil, errors.New("pool: no store")
	}
	if o.Profile == "" {
		o.Profile = ProfileStandard
	}
	if o.Profile != ProfileStandard && o.Profile != ProfileRegulated {
		return nil, fmt.Errorf("pool: unknown profile %q", o.Profile)
	}
	o.Paths = o.Paths.withDefaults()
	m := &Manager{o: o, agentUID: os.Geteuid(), pools: map[string]*pool{}, hooks: h, wake: make(chan struct{}, 1), changed: make(chan struct{}, 1)}
	if agentUID >= 0 {
		m.agentUID = agentUID
	}
	for _, c := range o.Pools {
		if err := c.validate(); err != nil {
			return nil, err
		}
		if _, dup := m.pools[c.Name]; dup {
			return nil, fmt.Errorf("pool: %q configured twice", c.Name)
		}
		m.pools[c.Name] = &pool{cfg: c, st: Status{Name: c.Name, Path: c.Path, Reason: ReasonNotRegistered}}
		m.order = append(m.order, c.Name)
	}
	for _, name := range m.order {
		p := m.pools[name]
		p.mu.Lock()
		err := m.refreshLocked(ctx, p)
		p.mu.Unlock()
		if err != nil {
			m.Close()
			return nil, err
		}
	}
	return m, nil
}

// Close closes every pool root.
func (m *Manager) Close() {
	for _, name := range m.order {
		p := m.pools[name]
		p.mu.Lock()
		p.closeLocked()
		p.mu.Unlock()
	}
}

func (p *pool) closeLocked() {
	if p.part != nil {
		_ = p.part.Close()
		p.part = nil
	}
	if p.root != nil {
		_ = p.root.Close()
		p.root = nil
	}
}

// Status returns the status of every configured pool, in configuration
// order.
func (m *Manager) Status() []Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Status, 0, len(m.order))
	for _, name := range m.order {
		out = append(out, m.pools[name].st)
	}
	return out
}

// PoolStatus returns the status of one pool.
func (m *Manager) PoolStatus(name string) (Status, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.pools[name]
	if !ok {
		return Status{}, false
	}
	return p.st, true
}

// RecoveryDone marks storage recovery as finished: every pool that passed
// its checks and has no forward repair pending becomes ready.
func (m *Manager) RecoveryDone() {
	m.mu.Lock()
	m.recovered = true
	m.mu.Unlock()
	for _, name := range m.order {
		p := m.pools[name]
		p.mu.Lock()
		m.mu.Lock()
		if p.st.Reason == ReasonRecovering && p.repair == nil && !p.owesPass() {
			p.st.Ready, p.st.Reason, p.st.Detail = true, ReasonReady, ""
		}
		m.mu.Unlock()
		p.mu.Unlock()
	}
	m.statusChanged()
}

// recoveryReason reports a pool whose storage recovery runs or must run
// again: storage work may use its root in recovery mode.
func recoveryReason(r Reason) bool { return r == ReasonRecovering || r == ReasonRecoveryFailed }

// MarkRecoveryFailed keeps a pool whose storage recovery failed (or left an
// operation it could not resolve) not ready, with ReasonRecoveryFailed and
// the detail (closed words, never a secret). It applies to a pool that is
// recovering, or whose recovery already failed; RecoveryDone then leaves it
// not ready. Recovery can run again on it (Root and Bump in recovery mode);
// MarkRecovered ends it.
func (m *Manager) MarkRecoveryFailed(name, detail string) {
	p, ok := m.pools[name]
	if !ok {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	m.mu.Lock()
	defer m.mu.Unlock()
	if recoveryReason(p.st.Reason) && !guard.Off(guard.PoolRecoveryFailedKept) {
		p.st.Ready, p.st.Reason, p.st.Detail = false, ReasonRecoveryFailed, detail
		p.needRecovery, p.failDetail = true, detail
	}
	m.statusChanged()
}

// MarkRecovered ends a failed recovery that ran again successfully: the pool
// is recovering again, and ready once RecoveryDone has run (at once when it
// already has) and no forward repair is pending.
func (m *Manager) MarkRecovered(name string) {
	p, ok := m.pools[name]
	if !ok {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	m.mu.Lock()
	defer m.mu.Unlock()
	p.needRecovery, p.failDetail = false, ""
	defer m.statusChanged()
	if p.st.Reason != ReasonRecoveryFailed {
		return
	}
	p.st.Reason, p.st.Detail = ReasonRecovering, ""
	if p.owesPass() {
		p.st.Detail = detailVerifyPass
		return
	}
	if m.recovered && p.repair == nil {
		p.st.Ready, p.st.Reason = true, ReasonReady
	}
}

// RepairPending returns the storage operation whose first commit must absorb
// an interrupted marker bump on the pool, if any (the forward repair row of
// the start-up table). Recovery commits it with CommitRepair.
func (m *Manager) RepairPending(name string) (RepairRef, bool) {
	p, ok := m.pools[name]
	if !ok {
		return RepairRef{}, false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.repair == nil {
		return RepairRef{}, false
	}
	return *p.repair, true
}

func (m *Manager) pool(name string) (*pool, error) {
	p, ok := m.pools[name]
	if !ok {
		return nil, refused(name, ReasonRefused, "pool not configured")
	}
	return p, nil
}

func (m *Manager) setStatus(p *pool, st Status) {
	st.Name, st.Path = p.cfg.Name, p.cfg.Path
	st.Ready = st.Reason == ReasonReady
	st.VerifyPass = p.verifyPass != 0
	m.mu.Lock()
	p.st = st
	m.mu.Unlock()
	m.statusChanged()
}

// StatusChanges is signalled whenever a pool's status may have changed (a
// fault latched, a marker change, low space, a start-up check, the end of a
// recovery or verification pass). Several changes may be signalled once.
func (m *Manager) StatusChanges() <-chan struct{} { return m.changed }

// statusChanged signals StatusChanges without ever waiting: pool code never
// waits on a reader of the status.
func (m *Manager) statusChanged() {
	if guard.Off(guard.PoolStatusChangeSignalled) {
		return
	}
	select {
	case m.changed <- struct{}{}:
	default:
	}
}

func (m *Manager) trace(ev string) {
	if m.hooks.trace != nil {
		m.hooks.trace(ev)
	}
}

func (m *Manager) crashAt(point string) bool {
	return m.hooks.crash != nil && m.hooks.crash(point)
}

func (m *Manager) audit(ev AuditEvent) {
	kv := []any{"event", ev.Event, "pool", ev.Pool, "result", ev.Result}
	if ev.Reason != "" {
		kv = append(kv, "reason", string(ev.Reason))
	}
	if ev.Detail != "" {
		kv = append(kv, "detail", ev.Detail)
	}
	if ev.Peer != nil {
		kv = append(kv, "peerUID", ev.Peer.UID, "peerPID", ev.Peer.PID, "advisoryLoginUID", ev.Peer.AdvisoryLoginUID,
			"advisorySessionID", ev.Peer.AdvisorySessionID, "pidVerified", ev.Peer.PIDVerified)
	}
	m.o.Log.Info("pool audit", kv...)
	if m.o.Audit != nil {
		m.o.Audit(ev)
	}
}

// syncPoint is the only place the package fsyncs: each call names its
// durability point by its guard, so that the mutation build can remove each
// one alone and a test must notice.
func (m *Manager) syncPoint(f *fsx.File, g guard.Name) error {
	if guard.Off(g) {
		return nil
	}
	m.trace("sync:" + string(g))
	if err, ok := m.hooks.failSync[g]; ok && err != nil {
		fault := f.Latch().Record("fsync", string(g), err)
		return fmt.Errorf("%w: %w", fsx.ErrFaulted, fault)
	}
	if err := f.Sync(); err != nil {
		return fmt.Errorf("fsync at %s: %w", g, err)
	}
	return nil
}

// update commits fn and traces it as "commit:<what>".
func (m *Manager) update(ctx context.Context, what string, fn func(tx *journal.Tx) error) (journal.Position, error) {
	pos, err := m.o.Journal.Update(ctx, fn)
	if err != nil {
		return pos, fmt.Errorf("commit %s: %w", what, err)
	}
	m.trace("commit:" + what)
	return pos, nil
}

// hostID returns the enrolled host identity, "" when not enrolled.
func (m *Manager) hostID(ctx context.Context) (string, error) {
	if m.o.HostID != nil {
		return m.o.HostID(ctx)
	}
	var host string
	err := m.o.Journal.View(ctx, func(tx *journal.Tx) error {
		_, h, ok, err := opstore.ActiveEnrolmentTx(tx)
		if ok {
			host = h
		}
		return err
	})
	if err != nil {
		return "", fmt.Errorf("read the enrolled host identity: %w", err)
	}
	return host, nil
}

// readRecord reads the pool record.
func (m *Manager) readRecord(ctx context.Context, name string) (*pb.StoragePool, bool, error) {
	var rec *pb.StoragePool
	var ok bool
	err := m.o.Journal.View(ctx, func(tx *journal.Tx) error {
		var err error
		rec, ok, err = storage.GetPool(tx, name)
		return err
	})
	if err != nil {
		return nil, false, fmt.Errorf("read pool record %q: %w", name, err)
	}
	return rec, ok, nil
}

// site is what the checks found on the pool path.
type site struct {
	mount  Mount
	root   *fsx.Root
	dir    *fsx.File
	marker *Marker
	// markerErr is set when the marker is absent or does not verify.
	markerErr error
}

func (s *site) close() {
	if s.dir != nil {
		_ = s.dir.Close()
	}
	if s.root != nil {
		_ = s.root.Close()
	}
}

// openSite finds the mount of the pool path, opens its root with latch and
// reads the marker. A Reason is returned for a path that cannot be a pool.
func (m *Manager) openSite(p *pool, latch *fsx.Latch) (*site, Reason, string, error) {
	mounts, err := m.o.Paths.readMounts()
	if err != nil {
		return nil, "", "", err
	}
	mt, found := FindMount(mounts, p.cfg.Path)
	if !guard.Off(guard.PoolMountRoot) {
		if !found {
			return nil, ReasonNotMounted, "not a mount point", nil
		}
		if mt.Root != "/" {
			return nil, ReasonNotMounted, "the mount is not the root of its filesystem", nil
		}
	}
	root, err := fsx.OpenRoot(p.cfg.Path, fsx.Options{Latch: latch, Trace: m.hooks.fsTrace, StrictPath: !guard.Off(guard.PoolPathNoSymlinks)})
	if err != nil {
		if errors.Is(err, fsx.ErrNoOpenat2) {
			return nil, ReasonUnsupportedFS, "openat2", nil
		}
		if errors.Is(err, fsx.ErrEscape) {
			return nil, ReasonNotMounted, "a component of the pool path is a symbolic link", nil
		}
		return nil, ReasonNotMounted, "cannot open the pool path", nil
	}
	s := &site{mount: mt, root: root}
	if s.dir, err = root.Dir(); err != nil {
		s.close()
		return nil, "", "", fmt.Errorf("open pool root %q: %w", p.cfg.Path, err)
	}
	st, err := s.dir.Stat()
	if err != nil {
		s.close()
		return nil, "", "", fmt.Errorf("stat pool root %q: %w", p.cfg.Path, err)
	}
	if !found {
		s.mount = Mount{Major: st.DevMajor, Minor: st.DevMinor, Root: "/", MountPoint: p.cfg.Path}
	}
	if (st.DevMajor != s.mount.Major || st.DevMinor != s.mount.Minor) && !guard.Off(guard.PoolMountDevMatch) {
		s.close()
		return nil, ReasonNotMounted, "the opened root is not on the mounted device", nil
	}
	if !guard.Off(guard.PoolMountRootAttr) {
		isRoot, err := m.mountRoot(s.dir)
		if err != nil || !isRoot {
			s.close()
			return nil, ReasonNotMounted, "the opened root is not the root of a mount", nil
		}
	}
	s.marker, s.markerErr = readMarker(s.dir, m.ownMarker)
	return s, "", "", nil
}

// mountRoot reports whether dir is the root of a mount.
func (m *Manager) mountRoot(dir *fsx.File) (bool, error) {
	if m.hooks.mountRoot != nil {
		return m.hooks.mountRoot(dir)
	}
	return dir.MountRoot()
}

// errNoMarker reports a pool root without a marker.
var errNoMarker = errors.New("pool: no marker")

// readMarker reads and verifies the marker through the root directory handle
// (openat2, no symlinks). The open does not block (O_NONBLOCK, O_NOCTTY), so
// a FIFO or a device node in the marker's place cannot stall the agent; the
// opened inode must be a regular file with one link, at most 4 KiB, owned by
// a uid that trusted accepts.
func readMarker(dir *fsx.File, trusted func(uid uint32) bool) (*Marker, error) {
	flags := unix.O_RDONLY | unix.O_NOFOLLOW | unix.O_NOCTTY
	if !guard.Off(guard.PoolMarkerNonBlocking) {
		flags |= unix.O_NONBLOCK
	}
	f, err := dir.OpenFile(MarkerName, flags)
	if err != nil {
		if errors.Is(err, unix.ENOENT) || errors.Is(err, fs.ErrNotExist) {
			return nil, errNoMarker
		}
		return nil, fmt.Errorf("%w: open: %w", ErrMarker, err)
	}
	defer func() { _ = f.Close() }()
	st, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrMarker, err)
	}
	if !st.IsRegular() || st.Nlink != 1 || st.Size <= 0 || st.Size > MaxMarkerSize {
		return nil, fmt.Errorf("%w: not a regular file of at most %d bytes", ErrMarker, MaxMarkerSize)
	}
	if !trusted(st.UID) {
		return nil, fmt.Errorf("%w: owned by uid %d", ErrMarker, st.UID)
	}
	buf := make([]byte, st.Size)
	n, err := f.ReadAt(buf, 0)
	if err != nil && n != len(buf) {
		return nil, fmt.Errorf("%w: read: %w", ErrMarker, err)
	}
	return DecodeMarker(buf[:n])
}

// ownMarker accepts only the agent's own user as the owner of a pool's
// marker: the agent writes it, with mode 0600.
func (m *Manager) ownMarker(uid uint32) bool {
	return int(uid) == m.agentUID || guard.Off(guard.PoolMarkerOwner)
}

// probeIdentity runs the identity probe on the site.
func (m *Manager) probeIdentity(s *site) (Identity, string, error) {
	ip := identityProbe{paths: m.o.Paths, allowUnstable: m.o.AllowUnstableDevice, ioctl: func() (string, error) {
		u, err := s.dir.FSUUID()
		if err != nil {
			return "", err
		}
		return formatUUID(u), nil
	}}
	if d := checkFSType(s.mount.FSType); d != "" {
		return Identity{}, d, nil
	}
	return ip.probe(s.mount)
}

func formatUUID(u [16]byte) string {
	h := hex.EncodeToString(u[:])
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

// encryptedOK applies the regulated profile's encryption rule.
func (m *Manager) encryptedOK(id Identity) bool {
	return m.o.Profile != ProfileRegulated || id.Encrypted || guard.Off(guard.PoolRegulatedEncrypted)
}

// identityMismatch compares the probed identity and the marker with the
// record and returns the first differing field, or "".
func identityMismatch(rec *pb.StoragePool, id Identity, mk *Marker) string {
	if guard.Off(guard.PoolStartIdentityMatch) {
		return ""
	}
	switch {
	case mk.PoolUUID != rec.GetPoolUuid():
		return "pool_uuid"
	case id.FSType != rec.GetFsType() || mk.FSType != rec.GetFsType():
		return "fs_type"
	case id.FSUUID != rec.GetFsUuid() || mk.FSUUID != rec.GetFsUuid():
		return "fs_uuid"
	case id.Device.Kind != rec.GetDevice().GetKind() || id.Device.ID != rec.GetDevice().GetId() ||
		mk.Device.Kind != rec.GetDevice().GetKind() || mk.Device.ID != rec.GetDevice().GetId():
		return "device"
	}
	return ""
}

// statusFromRecord fills the registered facts of a status.
func (m *Manager) statusFromRecord(rec *pb.StoragePool) Status {
	return Status{PoolUUID: rec.GetPoolUuid(), FSType: rec.GetFsType(), EpochHW: rec.GetEpochHw(),
		Reflink: rec.GetProbes()[probeReflink], Quota: m.o.QuotasApplied && rec.GetProbes()[probePrjquota],
		SELinux: rec.GetProbes()[probeSELinux]}
}

// QuotaEnforced reports whether the pool's mount enforces project quotas
// now, read from the mount table at the call: a pool remounted without them
// (or with pqnoenforce) since it was registered or started reports false.
//
// It reads mount options only, which do not show every way enforcement is
// switched off: on ext4, quotaoff -P turns it off while the options still
// say prjquota (XFS shows pqnoenforce). The host helper asks the filesystem
// for its live quota state before it sets any limit and refuses then, so no
// limit is reported set that would bound nothing; switching quotas off takes
// host root.
func (m *Manager) QuotaEnforced(name string) (bool, error) {
	m.mu.Lock()
	p, ok := m.pools[name]
	m.mu.Unlock()
	if !ok {
		return false, fmt.Errorf("pool %q is not configured", name)
	}
	mounts, err := m.o.Paths.readMounts()
	if err != nil {
		return false, err
	}
	mt, found := FindMount(mounts, p.cfg.Path)
	return found && quotaEnforced(mt), nil
}

// quotaOK applies the regulated profile's quota rule at start: the pool was
// registered with project quotas and its mount still enforces them. A pool
// remounted without them stays not ready (no binding work runs on it).
func (m *Manager) quotaOK(rec *pb.StoragePool, mt Mount) bool {
	if m.o.Profile != ProfileRegulated || guard.Off(guard.PoolRegulatedPrjquotaStart) {
		return true
	}
	return rec.GetProbes()[probePrjquota] && quotaEnforced(mt)
}

// latchFor returns a latch restored from the record's fsync fault, if any.
func latchFor(rec *pb.StoragePool) *fsx.Latch {
	if f := rec.GetFault(); f != nil && f.GetKind() == pb.StorageFaultKind_STORAGE_FAULT_KIND_FSYNC_ERROR {
		return fsx.NewLatch(&fsx.Fault{Op: "fsync", Ref: "recorded", Err: syscall.EIO})
	}
	return nil
}

// refreshLocked runs the start-up checks on p (p.mu held) and records its
// status. On success p.root stays open.
func (m *Manager) refreshLocked(ctx context.Context, p *pool) error {
	p.closeLocked()
	p.repair, p.pending = nil, nil
	// evaluate sets verifyPass as soon as it has read the pool record and
	// keeps it when a later check fails; when the record cannot be read,
	// verifyPass keeps the last value read.
	st, err := m.evaluate(ctx, p)
	if err != nil {
		return err
	}
	m.setStatus(p, st)
	return nil
}

// evaluate is the start-up table: the first failing check wins.
func (m *Manager) evaluate(ctx context.Context, p *pool) (Status, error) {
	name := p.cfg.Name
	rec, ok, err := m.readRecord(ctx, name)
	if err != nil {
		return Status{}, err
	}
	if !ok {
		p.verifyPass = 0
		st := Status{Reason: ReasonNotRegistered}
		if s, _, _, err := m.openSite(p, nil); err == nil && s != nil {
			if s.marker != nil {
				st.Detail = detailForeignStore
			}
			s.close()
		}
		return st, nil
	}
	st := m.statusFromRecord(rec)
	p.verifyPass = rec.GetVerifyPass().GetRequestedSeq()
	notReady := func(r Reason, d string) (Status, error) {
		st.Reason, st.Detail = r, d
		return st, nil
	}
	if rec.GetState() == pb.StoragePoolState_STORAGE_POOL_STATE_REGISTERING {
		return notReady(ReasonNotRegistered, detailIncomplete)
	}
	s, reason, detail, err := m.openSite(p, latchFor(rec))
	if err != nil {
		return Status{}, err
	}
	if reason != "" {
		return notReady(reason, detail)
	}
	keep := false
	defer func() {
		if !keep {
			s.close()
		}
	}()
	if s.marker == nil {
		return notReady(ReasonMarkerInvalid, errText(s.markerErr))
	}
	host, err := m.hostID(ctx)
	if err != nil {
		return Status{}, err
	}
	if s.marker.HostID != host && !guard.Off(guard.PoolStartHostMatch) {
		if host == "" {
			return notReady(ReasonForeignHost, detailNotEnrolled)
		}
		return notReady(ReasonForeignHost, "the marker names another host")
	}
	id, d, err := m.probeIdentity(s)
	switch {
	case err != nil:
		return notReady(ReasonIdentityMismatch, "device")
	case d != "":
		return notReady(ReasonIdentityMismatch, d)
	}
	if f := identityMismatch(rec, id, s.marker); f != "" {
		return notReady(ReasonIdentityMismatch, f)
	}
	if !m.encryptedOK(id) {
		return notReady(ReasonUnsupportedFS, detailNotEncrypted)
	}
	if !m.quotaOK(rec, s.mount) {
		return notReady(ReasonUnsupportedFS, detailNoPrjquota)
	}
	// Quotas are reported only while the mount enforces them now, not only
	// when the pool was registered.
	st.Quota = st.Quota && quotaEnforced(s.mount)
	if err := m.checkDuplicates(name, rec.GetPoolUuid()); err != nil {
		if r := ReasonOf(err); r != "" {
			var re *RefusedError
			_ = errors.As(err, &re)
			return notReady(r, re.Detail)
		}
		return Status{}, err
	}
	dec, err := m.decide(ctx, name, s.marker, rec)
	if err != nil {
		return Status{}, err
	}
	if dec.Reconcile {
		if err := m.reconcile(ctx, p, rec, nil, nil); err != nil {
			return Status{}, err
		}
		if rec, _, err = m.readRecord(ctx, name); err != nil {
			return Status{}, err
		}
		st = m.statusFromRecord(rec)
		st.Quota = st.Quota && quotaEnforced(s.mount)
		dec = Decision{Row: RowConsistent, Reason: ReasonReady}
		if rec.GetFault() != nil {
			dec.Reason = ReasonFsyncFault
		}
	}
	if dec.Reason != ReasonReady && dec.Row != RowRepairForward {
		return notReady(dec.Reason, "")
	}
	if f := rec.GetFault(); f != nil && !guard.Off(guard.PoolFaultSticky) {
		if f.GetKind() == pb.StorageFaultKind_STORAGE_FAULT_KIND_MARKER_CHANGED {
			return notReady(ReasonMarkerChanged, "")
		}
		return notReady(ReasonFsyncFault, "")
	}
	if err := s.root.Latch().Check(); err != nil {
		return notReady(ReasonFsyncFault, "")
	}
	keep = true
	_ = s.dir.Close()
	s.dir = nil
	p.root = s.root
	if dec.Row == RowRepairForward {
		p.repair, p.pending = dec.Repair, s.marker
		// A pool whose storage recovery failed stays RECOVERY_FAILED, so the
		// retry still finds it, even while its forward repair is pending.
		if p.needRecovery && !guard.Off(guard.PoolRecoveryNeededSticky) {
			return notReady(ReasonRecoveryFailed, p.failDetail)
		}
		return notReady(ReasonRecovering, "repair forward pending")
	}
	if r, d := m.preparePart(p); r != "" {
		return notReady(r, d)
	}
	if p.needRecovery && !guard.Off(guard.PoolRecoveryNeededSticky) {
		return notReady(ReasonRecoveryFailed, p.failDetail)
	}
	if p.verifyPass != 0 && !guard.Off(guard.PoolVerifyPassNotReady) {
		// Storage work waits for the verification pass; recovery (which
		// runs it) may use the root.
		return notReady(ReasonRecovering, detailVerifyPass)
	}
	m.mu.Lock()
	rec2 := m.recovered
	m.mu.Unlock()
	if !rec2 {
		return notReady(ReasonRecovering, "")
	}
	st.Reason = ReasonReady
	return st, nil
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, errNoMarker) {
		return "no marker"
	}
	return "the marker does not verify"
}

// decide runs the epoch table with the store's storage operations.
func (m *Manager) decide(ctx context.Context, name string, mk *Marker, rec *pb.StoragePool) (Decision, error) {
	var dec Decision
	err := m.o.Journal.View(ctx, func(tx *journal.Tx) error {
		var err error
		dec, err = Decide(name, mk, rec, func(ref opstore.OpRef, step uint16) (*pb.StorageOp, bool, error) {
			return storage.GetOp(tx, ref, step)
		})
		return err
	})
	if err != nil {
		return Decision{}, fmt.Errorf("pool %q: epoch decision: %w", name, err)
	}
	return dec, nil
}

// reconcile sets the store's last marker back to the previous one after a
// marker rename that was not durable (the marker on the pool is the
// previous one), clears the unconfirmed flag and, when clearFault is not
// nil, commits through it instead (it clears the fault and writes the
// record). The epoch high-water mark is unchanged, so the next bump skips an
// epoch and never repeats one.
func (m *Manager) reconcile(ctx context.Context, p *pool, rec *pb.StoragePool, peer *Peer, clearFault func(*journal.Tx, *pb.StoragePool) error) error {
	next := clonePool(rec)
	if !guard.Off(guard.PoolAckReconcile) {
		next.LastMarker = cloneMarker(rec.GetLastMarker().GetPrevious())
	}
	if _, err := m.update(ctx, "reconcile", func(tx *journal.Tx) error {
		if clearFault != nil {
			return clearFault(tx, next)
		}
		return storage.PutPool(tx, p.cfg.Name, next)
	}); err != nil {
		return err
	}
	m.audit(AuditEvent{Event: "reconcile", Pool: p.cfg.Name, Peer: peer, Result: resultOK,
		Detail: fmt.Sprintf("the marker rename to epoch %d was not durable; the store follows the marker at epoch %d", rec.GetEpochHw(), next.GetLastMarker().GetEpoch())})
	return nil
}

// preparePart makes sure the next marker is pre-allocated: a stale one left
// by a crash is removed first. It returns LOW_SPACE when the space cannot be
// reserved, FSYNC_FAULT on an fsync error.
func (m *Manager) preparePart(p *pool) (Reason, string) {
	if p.part != nil {
		return "", ""
	}
	dir, err := p.root.Dir()
	if err != nil {
		return ReasonLowSpace, "cannot open the pool root"
	}
	defer func() { _ = dir.Close() }()
	if err := dir.Unlink(MarkerPartName, false); err != nil && !errors.Is(err, unix.ENOENT) {
		return ReasonLowSpace, "cannot remove a stale pre-allocated marker"
	}
	f, err := fsx.ReserveMarker(dir, MarkerPartName, MaxMarkerSize)
	if err != nil {
		return ReasonLowSpace, "cannot pre-allocate the next marker"
	}
	if err := m.syncPoint(f, guard.PoolSyncMarkerPrealloc); err != nil {
		_ = f.Close()
		return ReasonFsyncFault, ""
	}
	p.part = f
	return "", ""
}

// newPoolUUID returns a random 16-byte identifier in hex.
func newPoolUUID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("pool uuid: %w", err)
	}
	return hex.EncodeToString(b), nil
}
