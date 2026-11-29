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
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/projectbeskar/virtrigaud/internal/agent/executor"
	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/journal/journalpb"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal/journaltest"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/fsx"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

const (
	testPool   = "pool-a"
	testHost   = "host-1"
	testFSUUID = "0a1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3c4d"
	testDMUUID = "LVM-testvgtestlv"
)

// nopExec is an executor that plans nothing; the pool tests need only the
// store.
type nopExec struct{}

func (nopExec) Plan(providerv1.OperationKind) ([]executor.Step, error) {
	return nil, executor.ErrUnsupportedKind
}
func (nopExec) Run(context.Context, executor.Operation, executor.Step) error { return nil }
func (nopExec) Inspect(context.Context, executor.Operation, executor.Step) (executor.Evidence, error) {
	return executor.EvidenceAbsent, nil
}
func (nopExec) Goal(context.Context, executor.Operation, executor.Step) (bool, error) {
	return false, nil
}

func rid() []byte {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return b
}

// hx is a pool test harness: an enrolled store with the storage buckets, a
// pool directory on the runner's filesystem described by a synthetic mount
// table, sysfs tree and udev database, and a manager.
type hx struct {
	t      *testing.T
	sys    *sysFixture
	dir    string
	fstype string
	maj    uint32
	min    uint32
	s      *opstore.Store
	j      *journal.Store
	enrol  []byte
	m      *Manager
	o      Options
	h      hooks
	uid    int
	host   string
	extra  []string // extra mount table lines
	// scanOverride gives the duplicate scan another device (Major, Minor)
	// or a non-root (Root other than "/") for an opened directory.
	scanOverride map[string]Mount
	mntOpts      string

	mu     sync.Mutex
	events []string
	audits []AuditEvent
}

// newHx builds the harness. It skips when the runner's filesystem is not
// ext4 or XFS, or lacks a feature the pool probes need.
func newHx(t *testing.T) *hx {
	t.Helper()
	base := t.TempDir()
	dir := filepath.Join(base, "pool")
	require.NoError(t, os.Mkdir(dir, 0o700))
	var sfs unix.Statfs_t
	require.NoError(t, unix.Statfs(dir, &sfs))
	fstype := ""
	switch sfs.Type {
	case unix.EXT4_SUPER_MAGIC:
		fstype = fsExt4
	case unix.XFS_SUPER_MAGIC:
		fstype = fsXFS
	default:
		t.Skipf("the runner's temporary filesystem (magic %#x) is neither ext4 nor XFS; pool registration is covered by the testbed run", sfs.Type)
	}
	skipWithoutFeatures(t, dir)
	var st unix.Stat_t
	require.NoError(t, unix.Stat(dir, &st))
	h := &hx{t: t, sys: newSysFixture(t), dir: dir, fstype: fstype, maj: unix.Major(st.Dev), min: unix.Minor(st.Dev),
		uid: os.Geteuid(), host: testHost, mntOpts: "rw"}
	h.sys.dev("virtual/block/dm-7", fmt.Sprintf("%d:%d", h.maj, h.min), map[string]string{"dm/uuid": testDMUUID})
	h.sys.udev(fmt.Sprintf("%d:%d", h.maj, h.min), map[string]string{"ID_FS_UUID": testFSUUID})
	h.writeMounts()
	h.openStore()
	h.h = hooks{trace: h.record, fsTrace: func(e fsx.Event) { h.record("fs:" + e.Op + ":" + e.Rel) },
		mountRoot: func(*fsx.File) (bool, error) { return true, nil }, scanIdentity: h.scanIdentity}
	h.o = Options{Journal: h.j, Pools: []Config{{Name: testPool, Path: dir}}, Paths: h.sys.paths,
		HostID: func(context.Context) (string, error) { return h.host, nil },
		Audit:  func(ev AuditEvent) { h.mu.Lock(); h.audits = append(h.audits, ev); h.mu.Unlock() },
		Log:    logr.Discard()}
	h.open()
	return h
}

// skipWithoutFeatures skips when dir's filesystem lacks birth times, user
// xattrs, POSIX ACLs or O_DIRECT.
func skipWithoutFeatures(t *testing.T, dir string) {
	t.Helper()
	f := filepath.Join(dir, ".feature-probe")
	require.NoError(t, os.WriteFile(f, []byte("x"), 0o600))
	defer func() { _ = os.Remove(f) }()
	var stx unix.Statx_t
	if err := unix.Statx(unix.AT_FDCWD, f, 0, unix.STATX_BTIME, &stx); err != nil || stx.Mask&unix.STATX_BTIME == 0 {
		t.Skip("the runner's filesystem reports no birth time; covered by the testbed run")
	}
	if err := unix.Setxattr(f, "user.vrtg.t", []byte("1"), 0); err != nil {
		t.Skipf("the runner's filesystem has no user xattrs (%v); covered by the testbed run", err)
	}
	acl := fsx.EncodeACL(fsx.ModelAFileACL(65534, fsx.PermR))
	if err := unix.Setxattr(f, fsx.XattrACLAccess, acl, 0); err != nil {
		t.Skipf("the runner's filesystem has no POSIX ACLs (%v); covered by the testbed run", err)
	}
	fd, err := unix.Open(f, unix.O_RDONLY|unix.O_DIRECT, 0)
	if err != nil {
		t.Skipf("the runner's filesystem has no O_DIRECT (%v); covered by the testbed run", err)
	}
	_ = unix.Close(fd)
}

// scanIdentity stands in for the device and mount-root attribute of a
// directory the duplicate scan opened: the synthetic mount table's entry for
// it (as a real mount would show), unless the test set an override.
func (h *hx) scanIdentity(path string) (uint32, uint32, bool, error) {
	h.mu.Lock()
	o, ok := h.scanOverride[path]
	h.mu.Unlock()
	if ok {
		return o.Major, o.Minor, o.Root == "/", nil
	}
	ms, err := h.sys.paths.readMounts()
	if err != nil {
		return 0, 0, false, err
	}
	mt, found := FindMount(ms, path)
	if !found {
		return 0, 0, false, fmt.Errorf("%s is not in the mount table", path)
	}
	return mt.Major, mt.Minor, true, nil
}

func (h *hx) writeMounts() {
	lines := []string{"30 1 1:1 / / rw - ext4 /dev/root rw",
		fmt.Sprintf("40 30 %d:%d / %s rw,relatime - %s /dev/mapper/test %s", h.maj, h.min, h.dir, h.fstype, h.mntOpts)}
	h.sys.mountinfo(append(lines, h.extra...)...)
}

func (h *hx) openStore() {
	t := h.t
	h.enrol = rid()
	o := opstore.Options{Journal: storage.JournalOptions(journal.Options{Dir: journaltest.FastTempDir(t), FS: journaltest.NewMemFS(), OpenTimeout: 200 * time.Millisecond}),
		Executor: nopExec{}}
	s, err := opstore.Open(context.Background(), o)
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	require.NoError(t, s.EstablishContinuity(context.Background()))
	_, err = s.Recover(context.Background())
	require.NoError(t, err)
	require.NoError(t, s.Enrol(context.Background(), opstore.Enrolment{HostID: testHost, ID: h.enrol, ProviderUID: "p", InstallID: rid(), StartEpoch: 2}))
	h.s, h.j = s, s.Journal()
}

func (h *hx) record(ev string) {
	h.mu.Lock()
	h.events = append(h.events, ev)
	h.mu.Unlock()
}

func (h *hx) resetEvents() {
	h.mu.Lock()
	h.events = nil
	h.mu.Unlock()
}

func (h *hx) trace() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.events...)
}

func (h *hx) auditEvents() []AuditEvent {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]AuditEvent(nil), h.audits...)
}

// open (re)opens the manager: a restart of the agent's pool layer.
func (h *hx) open() {
	h.t.Helper()
	if h.m != nil {
		h.m.Close()
	}
	h.o.Journal = h.j
	m, err := openWith(context.Background(), h.o, h.h, h.uid)
	require.NoError(h.t, err)
	h.m = m
	h.t.Cleanup(m.Close)
}

func (h *hx) status() Status {
	h.t.Helper()
	st, ok := h.m.PoolStatus(testPool)
	require.True(h.t, ok)
	return st
}

var testPeer = &Peer{UID: 0, PID: 1, AdvisoryLoginUID: "1000", AdvisorySessionID: "7"}

// register registers the pool and finishes recovery; the pool is ready.
func (h *hx) register() {
	h.t.Helper()
	require.NoError(h.t, h.m.Register(context.Background(), testPeer, testPool, h.dir))
	h.m.RecoveryDone()
	require.Equal(h.t, ReasonReady, h.status().Reason, h.status().Detail)
}

func (h *hx) rec() *pb.StoragePool {
	h.t.Helper()
	rec, ok, err := h.m.readRecord(context.Background(), testPool)
	require.NoError(h.t, err)
	require.True(h.t, ok)
	return rec
}

func (h *hx) update(fn func(tx *journal.Tx) error) {
	h.t.Helper()
	_, err := h.j.Update(context.Background(), fn)
	require.NoError(h.t, err)
}

func (h *hx) markerOnDisk() *Marker {
	h.t.Helper()
	b, err := os.ReadFile(filepath.Join(h.dir, MarkerName))
	require.NoError(h.t, err)
	mk, err := DecodeMarker(b)
	require.NoError(h.t, err)
	return mk
}

func (h *hx) writeMarkerFile(mk *Marker) {
	h.t.Helper()
	b, err := EncodeMarker(mk)
	require.NoError(h.t, err)
	require.NoError(h.t, os.WriteFile(filepath.Join(h.dir, MarkerName), b, 0o644))
}

// putOp writes an unfinished binding operation on the pool and returns its
// reference and sub-key.
func (h *hx) putOp(pool string, step pb.StorageSubStep) (opstore.OpRef, uint16) {
	h.t.Helper()
	ref := opstore.OpRef{EnrolmentID: h.enrol, OpID: rid()}
	h.update(func(tx *journal.Tx) error {
		return storage.PutOp(tx, ref, 1, &pb.StorageOp{Kind: pb.StorageOpKind_STORAGE_OP_KIND_CREATE, Pool: pool, VmUid: "vm-a",
			BindingId: rid(), SubStep: step, LastSeq: tx.Seq()})
	})
	return ref, 1
}

func (h *hx) op(ref opstore.OpRef, sub uint16) *pb.StorageOp {
	h.t.Helper()
	var op *pb.StorageOp
	require.NoError(h.t, h.j.View(context.Background(), func(tx *journal.Tx) error {
		var err error
		var ok bool
		op, ok, err = storage.GetOp(tx, ref, sub)
		require.True(h.t, ok)
		return err
	}))
	return op
}

// setOpStep returns a Terminal or Hold callback that sets the operation's
// sub-step (and hold reason), keeping its last record position.
func (h *hx) setOpStep(ref opstore.OpRef, sub uint16, step pb.StorageSubStep, holds *[]string) func(tx *journal.Tx, reason string) error {
	return func(tx *journal.Tx, reason string) error {
		op, _, err := storage.GetOp(tx, ref, sub)
		if err != nil {
			return err
		}
		op.SubStep, op.HoldReason = step, reason
		if holds != nil {
			*holds = append(*holds, reason)
		}
		return storage.PutOp(tx, ref, sub, op)
	}
}

// bump bumps the marker for an unfinished operation that then completes.
func (h *hx) bump() (opstore.OpRef, uint64, error) {
	h.t.Helper()
	ref, sub := h.putOp(testPool, pb.StorageSubStep_STORAGE_SUB_STEP_PUBLISHED)
	done := h.setOpStep(ref, sub, pb.StorageSubStep_STORAGE_SUB_STEP_DONE, nil)
	e, err := h.m.Bump(context.Background(), testPool, BumpRequest{Ref: ref, Step: sub,
		Terminal: func(tx *journal.Tx) error { return done(tx, "") },
		Hold:     h.setOpStep(ref, sub, pb.StorageSubStep_STORAGE_SUB_STEP_HOLD, nil)})
	return ref, e, err
}

// indexAfter returns the index of the first event at or after from that
// has the prefix, or -1.
func indexAfter(evs []string, prefix string, from int) int {
	for i := from; i < len(evs); i++ {
		if strings.HasPrefix(evs[i], prefix) {
			return i
		}
	}
	return -1
}

// requireSyncPoints asserts that the durability point g appears n times in
// evs, each one immediately followed by the fsync it names.
func requireSyncPoints(t *testing.T, evs []string, g guard.Name, n int) {
	t.Helper()
	count := 0
	for i, e := range evs {
		if e != "sync:"+string(g) {
			continue
		}
		count++
		require.Less(t, i+1, len(evs), "%s is the last event", g)
		require.Equal(t, "fs:fsync:", evs[i+1], "%s is followed by its fsync", g)
	}
	require.Equal(t, n, count, "durability point %s", g)
}
