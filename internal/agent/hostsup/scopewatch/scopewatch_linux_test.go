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

package scopewatch

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	"golang.org/x/sys/unix"

	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/cgroupfs"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/client"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/hostsup/hostsuppb"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/layout"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/role"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal/journaltest"
)

var boot1 = [16]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}

// TestRecordRoundTrip: a record encodes and decodes exactly; malformed
// encodings are refused.
func TestRecordRoundTrip(t *testing.T) {
	r := Record{BootID: boot1, CgroupID: 1<<40 | 7, CreatedUnix: 1_800_000_000, Dropped: []string{"WantsMountsFor"}, HelperVersion: "v0.5.0-dev"}
	b, err := r.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	got, err := UnmarshalRecord(b)
	if err != nil || got.BootID != r.BootID || got.CgroupID != r.CgroupID || got.CreatedUnix != r.CreatedUnix ||
		len(got.Dropped) != 1 || got.Dropped[0] != r.Dropped[0] || got.HelperVersion != r.HelperVersion {
		t.Fatalf("round trip %+v, %v", got, err)
	}
	for name, bad := range map[string][]byte{
		"empty": nil, "version": append([]byte{2}, b[1:]...), "trailing": append(append([]byte(nil), b...), 0),
		"truncated": b[:len(b)-2], "fixed part": b[:10],
	} {
		if _, err := UnmarshalRecord(bad); !errors.Is(err, errRecord) {
			t.Errorf("%s accepted: %v", name, err)
		}
	}
	if _, err := (Record{HelperVersion: strings.Repeat("x", 65)}).Marshal(); err == nil {
		t.Error("an over-long name encoded")
	}
	if _, err := (Record{Dropped: make([]string, 17)}).Marshal(); err == nil {
		t.Error("too many dropped names encoded")
	}
}

func openJournal(t *testing.T, dir string, mem *journaltest.MemFS, scope bool) *journal.Store {
	t.Helper()
	o := journal.Options{Dir: dir, FS: mem, OpenTimeout: 200 * time.Millisecond}
	if scope {
		o = JournalOptions(o)
	}
	s, err := journal.Open(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.EstablishContinuity(context.Background()); err != nil {
		t.Fatal(err)
	}
	return s
}

// TestJournalMinReaderRaisedOnFirstRecord: opening a store with the scope
// schema does not raise its minimum reader (an agent without the helpers
// can still roll back); the first scope record does, after which an older
// agent refuses the store.
func TestJournalMinReaderRaisedOnFirstRecord(t *testing.T) {
	dir, mem := journaltest.FastTempDir(t), journaltest.NewMemFS()
	s := openJournal(t, dir, mem, true)
	info, err := s.Schema(context.Background())
	if err != nil || info.SchemaVersion != journal.SchemaVMScope || info.MinReaderVersion != journal.MinReaderVersion {
		t.Fatalf("schema %+v %v", info, err)
	}
	if journal.SchemaVMScope != 5 {
		t.Errorf("the VM scope schema is %d", journal.SchemaVMScope)
	}
	_ = s.Close()
	// Rolled back before any record: still readable.
	old := openJournal(t, dir, mem, false)
	_ = old.Close()

	s = openJournal(t, dir, mem, true)
	js := JournalStore{J: s}
	if l, err := js.Latest(context.Background()); err != nil || l != nil {
		t.Fatalf("latest of an empty store %v %v", l, err)
	}
	rec := Record{BootID: boot1, CgroupID: 42, CreatedUnix: 1, HelperVersion: "test"}
	if err := js.Put(context.Background(), rec); err != nil {
		t.Fatal(err)
	}
	if l, err := js.Latest(context.Background()); err != nil || l == nil || l.CgroupID != 42 {
		t.Fatalf("latest %v %v", l, err)
	}
	info, _ = s.Schema(context.Background())
	if info.MinReaderVersion != journal.SchemaVMScope {
		t.Errorf("min reader %d after the first record", info.MinReaderVersion)
	}
	_ = s.Close()
	_, err = journal.Open(context.Background(), journal.Options{Dir: dir, FS: mem, OpenTimeout: 200 * time.Millisecond})
	if !errors.Is(err, journal.ErrSchemaTooNew) {
		t.Errorf("an older agent opened the store: %v", err)
	}
}

// TestJournalPrune: records of earlier boots are dropped, at most
// keepGenerations of this boot are kept.
func TestJournalPrune(t *testing.T) {
	s := openJournal(t, journaltest.FastTempDir(t), journaltest.NewMemFS(), true)
	defer func() { _ = s.Close() }()
	js := JournalStore{J: s}
	ctx := context.Background()
	other := boot1
	other[0] = 0xff
	if err := js.Put(ctx, Record{BootID: other, CgroupID: 1}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 12; i++ {
		if err := js.Put(ctx, Record{BootID: boot1, CgroupID: uint64(100 + i)}); err != nil {
			t.Fatal(err)
		}
	}
	var keys [][]byte
	_ = s.View(ctx, func(tx *journal.Tx) error {
		return tx.ForEach(BucketScope, nil, func(k, _ []byte) error {
			keys = append(keys, append([]byte(nil), k...))
			return nil
		})
	})
	gens := 0
	for _, k := range keys {
		if len(k) == 24 {
			gens++
			if k[0] == 0xff {
				t.Error("a record of an earlier boot was kept")
			}
		}
	}
	if gens != keepGenerations {
		t.Errorf("%d generation records kept", gens)
	}
	if l, _ := js.Latest(ctx); l == nil || l.CgroupID != 111 {
		t.Errorf("latest %v", l)
	}
}

// fakeHelper is the scope helper over a temporary slice directory.
type fakeHelper struct {
	mu         sync.Mutex
	slice      string
	statusErr  error
	ensureErr  error
	incomplete bool
	ensures    int
	// createOnEnsure creates the scope directory on ENSURE_SCOPE.
	createOnEnsure bool
	boot           [16]byte
	mountOrder     string
	onEnsure       func()
}

func (f *fakeHelper) info() (client.ScopeInfo, error) {
	var st unix.Stat_t
	if err := unix.Stat(filepath.Join(f.slice, layout.ScopeUnit), &st); err != nil {
		return client.ScopeInfo{}, err
	}
	return client.ScopeInfo{BootID: f.boot, CgroupID: st.Ino, LayoutComplete: !f.incomplete, Anchored: true, MountOrder: f.mountOrder}, nil
}

func (f *fakeHelper) ScopeStatus(context.Context) (client.ScopeInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.statusErr != nil {
		return client.ScopeInfo{}, f.statusErr
	}
	return f.info()
}

func (f *fakeHelper) EnsureScope(context.Context) (client.ScopeInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ensures++
	if f.onEnsure != nil {
		f.onEnsure()
	}
	if f.ensureErr != nil {
		return client.ScopeInfo{}, f.ensureErr
	}
	if f.createOnEnsure {
		_ = os.Mkdir(filepath.Join(f.slice, layout.ScopeUnit), 0o755)
		f.statusErr = nil
	}
	f.incomplete = false
	return f.info()
}

func (f *fakeHelper) ensureCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.ensures
}

// memStore is an in-memory Store.
type memStore struct {
	mu   sync.Mutex
	recs []Record
	err  error
}

func (m *memStore) Latest(context.Context) (*Record, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.err != nil || len(m.recs) == 0 {
		return nil, m.err
	}
	r := m.recs[len(m.recs)-1]
	return &r, nil
}

func (m *memStore) Put(_ context.Context, r Record) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.recs = append(m.recs, r)
	return nil
}

func fakeCgroup2(_ int, st *unix.Statfs_t) error {
	st.Type = unix.CGROUP2_SUPER_MAGIC
	return nil
}

type watchHarness struct {
	slice string
	h     *fakeHelper
	store *memStore
	now   time.Time
	w     *Watcher
}

func newWatch(t *testing.T) *watchHarness {
	t.Helper()
	wh := &watchHarness{slice: t.TempDir(), store: &memStore{}, now: time.Unix(1_800_000_000, 0)}
	wh.h = &fakeHelper{slice: wh.slice, boot: boot1}
	w, err := New(Options{
		Helper: wh.h, Store: wh.store, HelperVersion: "test",
		OpenSlice: func() (cgroupfs.Dir, error) { return cgroupfs.Open(wh.slice, cgroupfs.Options{Statfs: fakeCgroup2}) },
		BootID:    func() ([16]byte, error) { return boot1, nil },
		Now:       func() time.Time { return wh.now },
		Log:       logr.Discard(),
	})
	if err != nil {
		t.Fatal(err)
	}
	wh.w = w
	return wh
}

var missingErr = &client.StatusError{Status: pb.Status_SCOPE_UNKNOWN, Reason: role.ReasonScopeMissing}

func (wh *watchHarness) mkScope(t *testing.T) uint64 {
	t.Helper()
	p := filepath.Join(wh.slice, layout.ScopeUnit)
	if err := os.Mkdir(p, 0o755); err != nil {
		t.Fatal(err)
	}
	var st unix.Stat_t
	if err := unix.Stat(p, &st); err != nil {
		t.Fatal(err)
	}
	return st.Ino
}

// TestWatcherVerified: a scope both signals agree on is recorded once and
// verified from then on.
func TestWatcherVerified(t *testing.T) {
	wh := newWatch(t)
	ino := wh.mkScope(t)
	s := wh.w.Check(context.Background())
	if s.Verdict != Replaced || s.Identity.CgroupID != ino || len(wh.store.recs) != 1 || wh.store.recs[0].HelperVersion != "test" {
		t.Fatalf("first pass %+v, records %d", s, len(wh.store.recs))
	}
	s = wh.w.Check(context.Background())
	if s.Verdict != Verified || len(wh.store.recs) != 1 || wh.h.ensureCount() != 0 {
		t.Errorf("second pass %+v, records %d, ensures %d", s, len(wh.store.recs), wh.h.ensureCount())
	}
	if gen, ok := wh.w.VerifiedScope(); !ok || gen != ino {
		t.Errorf("VerifiedScope = %d, %v", gen, ok)
	}
	wh.now = wh.now.Add(time.Minute)
	if _, ok := wh.w.VerifiedScope(); ok {
		t.Error("a stale verification still counts")
	}
}

// TestWatcherReplaced: a new generation in the same boot is recorded.
func TestWatcherReplaced(t *testing.T) {
	wh := newWatch(t)
	wh.store.recs = []Record{{BootID: boot1, CgroupID: 1}}
	ino := wh.mkScope(t)
	if s := wh.w.Check(context.Background()); s.Verdict != Replaced || len(wh.store.recs) != 2 || wh.store.recs[1].CgroupID != ino {
		t.Errorf("pass %+v, records %v", s, wh.store.recs)
	}
}

// TestWatcherMissingOnBothSignals: the scope is asked for only when the
// directory is absent and the helper reports the unit missing.
func TestWatcherMissingOnBothSignals(t *testing.T) {
	wh := newWatch(t)
	wh.h.statusErr = missingErr
	wh.h.createOnEnsure = true
	s := wh.w.Check(context.Background())
	if s.Verdict != Replaced || wh.h.ensureCount() != 1 || len(wh.store.recs) != 1 {
		t.Fatalf("pass %+v, ensures %d", s, wh.h.ensureCount())
	}
}

// TestWatcherNeverCreatesOnOneSignal: a directory without a unit, or a
// unit without a directory, is a conflict; an unreadable helper or slice
// is unreadable; nothing is asked for in any of them.
func TestWatcherNeverCreatesOnOneSignal(t *testing.T) {
	wh := newWatch(t)
	wh.mkScope(t)
	wh.h.statusErr = missingErr
	if s := wh.w.Check(context.Background()); s.Verdict != Conflict {
		t.Errorf("directory without unit: %s", s.Verdict)
	}
	wh2 := newWatch(t)
	wh2.h.statusErr = nil
	// The helper sees a scope the agent's directory read does not.
	wh2.h.statusErr = nil
	wh2.h.slice = t.TempDir()
	if err := os.Mkdir(filepath.Join(wh2.h.slice, layout.ScopeUnit), 0o755); err != nil {
		t.Fatal(err)
	}
	if s := wh2.w.Check(context.Background()); s.Verdict != Conflict {
		t.Errorf("unit without directory: %s", s.Verdict)
	}
	wh3 := newWatch(t)
	wh3.h.statusErr = &client.StatusError{Status: pb.Status_SCOPE_UNKNOWN, Reason: role.ReasonUnreadable}
	if s := wh3.w.Check(context.Background()); s.Verdict != Unreadable {
		t.Errorf("unreadable helper: %s", s.Verdict)
	}
	wh3.h.statusErr = errors.New("connection refused")
	if s := wh3.w.Check(context.Background()); s.Verdict != Unreadable {
		t.Errorf("unreachable helper: %s", s.Verdict)
	}
	wh4 := newWatch(t)
	wh4.h.statusErr = missingErr
	wh4.w.o.OpenSlice = func() (cgroupfs.Dir, error) { return nil, unix.EACCES }
	if s := wh4.w.Check(context.Background()); s.Verdict != Unreadable {
		t.Errorf("unreadable slice: %s", s.Verdict)
	}
	for i, w := range []*watchHarness{wh, wh2, wh3, wh4} {
		if w.h.ensureCount() != 0 {
			t.Errorf("harness %d asked for a scope", i)
		}
	}
}

// TestWatcherBackoff: a failed ENSURE_SCOPE is retried after 5 s, then
// 10 s, up to 60 s; a success resets the backoff.
func TestWatcherBackoff(t *testing.T) {
	wh := newWatch(t)
	wh.h.statusErr = missingErr
	wh.h.ensureErr = errors.New("unsupported host")
	ctx := context.Background()
	if s := wh.w.Check(ctx); s.Verdict != Missing || wh.h.ensureCount() != 1 {
		t.Fatalf("first: %+v %d", s, wh.h.ensureCount())
	}
	wh.now = wh.now.Add(4 * time.Second)
	wh.w.Check(ctx)
	if wh.h.ensureCount() != 1 {
		t.Error("retried within 5 s")
	}
	wh.now = wh.now.Add(time.Second)
	wh.w.Check(ctx)
	if wh.h.ensureCount() != 2 {
		t.Error("not retried after 5 s")
	}
	wh.now = wh.now.Add(9 * time.Second)
	wh.w.Check(ctx)
	if wh.h.ensureCount() != 2 {
		t.Error("retried within 10 s")
	}
	for i := 0; i < 10; i++ {
		wh.now = wh.now.Add(61 * time.Second)
		wh.w.Check(ctx)
	}
	if wh.w.backoff != DefaultMaxBackoff {
		t.Errorf("backoff %v", wh.w.backoff)
	}
	wh.h.ensureErr = nil
	wh.h.createOnEnsure = true
	wh.now = wh.now.Add(61 * time.Second)
	if s := wh.w.Check(ctx); s.Verdict != Replaced || wh.w.backoff != 0 {
		t.Errorf("after success %+v, backoff %v", s, wh.w.backoff)
	}
}

// TestWatcherRepairsLayout: a verified scope with an incomplete layout is
// repaired through ENSURE_SCOPE.
func TestWatcherRepairsLayout(t *testing.T) {
	wh := newWatch(t)
	wh.mkScope(t)
	wh.h.incomplete = true
	if s := wh.w.Check(context.Background()); s.Verdict != Replaced || wh.h.ensureCount() != 1 {
		t.Errorf("pass %+v, ensures %d", s, wh.h.ensureCount())
	}
}

// TestParseBootID parses the boot id file.
func TestParseBootID(t *testing.T) {
	b, err := ParseBootID("01020304-0506-0708-090a-0b0c0d0e0f10\n")
	if err != nil || b != boot1 {
		t.Errorf("ParseBootID = %x %v", b, err)
	}
	for _, bad := range []string{"", "xyz", "00000000-0000-0000-0000-000000000000", "0102"} {
		if _, err := ParseBootID(bad); err == nil {
			t.Errorf("ParseBootID(%q) accepted", bad)
		}
	}
}

// TestWatcherMountOrderReportedNotActed: a scope not ordered after a pool
// added later stays verified; the watcher asks for nothing.
func TestWatcherMountOrderReportedNotActed(t *testing.T) {
	wh := newWatch(t)
	wh.mkScope(t)
	wh.h.mountOrder = "uncovered srv-vrtg-second.mount"
	for i := 0; i < 2; i++ {
		if s := wh.w.Check(context.Background()); s.Verdict != Replaced && s.Verdict != Verified {
			t.Fatalf("pass %d: %s", i, s.Verdict)
		}
	}
	if wh.h.ensureCount() != 0 {
		t.Errorf("the watcher asked for %d scopes", wh.h.ensureCount())
	}
	if wh.w.mountOrder != wh.h.mountOrder {
		t.Errorf("mount order %q not noted", wh.w.mountOrder)
	}
}

// TestWatcherRepairChangesScope: when the scope is re-created during a
// repair, the watcher records the inode the directory shows afterwards.
func TestWatcherRepairChangesScope(t *testing.T) {
	wh := newWatch(t)
	wh.mkScope(t)
	wh.h.incomplete = true
	wh.h.onEnsure = func() {
		p := filepath.Join(wh.slice, layout.ScopeUnit)
		_ = os.Remove(p)
		_ = os.Mkdir(p, 0o755)
	}
	s := wh.w.Check(context.Background())
	var st unix.Stat_t
	if err := unix.Stat(filepath.Join(wh.slice, layout.ScopeUnit), &st); err != nil {
		t.Fatal(err)
	}
	if s.Identity.CgroupID != st.Ino || wh.store.recs[len(wh.store.recs)-1].CgroupID != st.Ino {
		t.Errorf("recorded %d, the directory is %d (%+v)", s.Identity.CgroupID, st.Ino, s)
	}
}

// TestWatcherLogsOnChange: an unverified verdict is logged when it changes,
// not at every pass.
func TestWatcherLogsOnChange(t *testing.T) {
	wh := newWatch(t)
	l := &countLog{}
	wh.w.o.Log = funcr.New(l.add, funcr.Options{})
	wh.h.statusErr = errors.New("connection refused")
	for i := 0; i < 10; i++ {
		wh.w.Check(context.Background())
	}
	if l.n("VM scope not verified") != 1 {
		t.Errorf("logged %d times over 10 identical passes", l.n("VM scope not verified"))
	}
	wh.h.statusErr = errors.New("another cause")
	wh.w.Check(context.Background())
	if l.n("VM scope not verified") != 2 {
		t.Error("a changed cause was not logged")
	}
	for i := 0; i < unverifiedSummaryEvery; i++ {
		wh.w.Check(context.Background())
	}
	if l.n("VM scope still not verified") != 1 {
		t.Errorf("summaries %d", l.n("VM scope still not verified"))
	}
}

// countLog counts log messages.
type countLog struct {
	mu   sync.Mutex
	msgs []string
}

func (c *countLog) add(prefix, args string) {
	c.mu.Lock()
	c.msgs = append(c.msgs, args)
	c.mu.Unlock()
}

func (c *countLog) n(msg string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	k := 0
	for _, m := range c.msgs {
		if strings.Contains(m, `"`+msg+`"`) {
			k++
		}
	}
	return k
}
