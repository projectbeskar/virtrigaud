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

package binding

import (
	"context"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/journal/journalpb"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/fsx"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/label"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/seed"
)

// quotaCall is one call of the recording quota hook.
type quotaCall struct {
	clear bool
	rel   string
	id    uint32
	hard  uint64
	// entries are the directory's entries when the call was made.
	entries []string
}

// recQuota records its calls; setErr fails every Set. readID, when
// non-zero, is what the project read-back reports instead of the last id
// set.
type recQuota struct {
	mu     sync.Mutex
	dir    string
	calls  []quotaCall
	setErr error
	lastID uint32
	readID uint32
}

// readProject stands for FS_IOC_FSGETXATTR on a filesystem the test cannot
// give project ids: the last id set, with inheritance.
func (q *recQuota) readProject(*fsx.File) (uint32, bool, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.readID != 0 {
		return q.readID, true, nil
	}
	return q.lastID, q.lastID != 0, nil
}

// sets returns the Set calls.
func (q *recQuota) sets() []quotaCall {
	var out []quotaCall
	for _, c := range q.all() {
		if !c.clear {
			out = append(out, c)
		}
	}
	return out
}

func (q *recQuota) entries(rel string) []string {
	es, _ := os.ReadDir(filepath.Join(q.dir, rel))
	var out []string
	for _, e := range es {
		out = append(out, e.Name())
	}
	return out
}

func (q *recQuota) Set(_ context.Context, _ *fsx.File, at fsx.Location, id uint32, hard uint64) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.setErr != nil {
		return q.setErr
	}
	q.calls = append(q.calls, quotaCall{rel: at.Rel, id: id, hard: hard, entries: q.entries(at.Rel)})
	q.lastID = id
	return nil
}

func (q *recQuota) Clear(_ context.Context, _ *fsx.File, at fsx.Location, id uint32) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.calls = append(q.calls, quotaCall{clear: true, rel: at.Rel, id: id, entries: q.entries(at.Rel)})
	return nil
}

func (q *recQuota) all() []quotaCall {
	q.mu.Lock()
	defer q.mu.Unlock()
	return append([]quotaCall(nil), q.calls...)
}

const testProjectBase = 7000

// withQuota reopens the harness's manager with a recording quota hook on a
// pool that reports quotas.
func (x *bx) withQuota(count uint32) *recQuota {
	x.t.Helper()
	q := &recQuota{dir: x.pools.Dir()}
	x.pools.SetQuota(true)
	x.o.Quota = q
	x.o.ProjectIDs = storage.ProjectRange{Base: testProjectBase, Count: count}
	x.h.readProject = q.readProject
	x.open()
	return q
}

// project reads the binding's project record.
func (x *bx) project(s *BindingSpec) (uint32, *pb.StorageProject, bool) {
	x.t.Helper()
	id, rec, ok, err := x.m.projectOf(context.Background(), s.VMUID, s.BindingID)
	require.NoError(x.t, err)
	return id, rec, ok
}

// specHard is the hard limit a create of s gets.
func specHard(t *testing.T, s *BindingSpec, rootSize uint64) uint64 {
	t.Helper()
	n, err := seed.Size(s.seedInput())
	require.NoError(t, err)
	seedSize := uint64(n) // #nosec G115 -- positive
	v := rootSize + seedSize
	for _, d := range s.DataDisks {
		v += d.Size
	}
	h, ok := quotaHard(v)
	require.True(t, ok)
	return h
}

// A create on a pool with quotas allocates the lowest free project id with
// its intent and has the helper set the id and the hard limit (virtual
// sizes plus slack) on the staged directory before any file exists in it;
// the limit is recorded (guard storage-quota-before-files).
func TestQuotaCreateSetsBeforeAnyFile(t *testing.T) {
	x := newBx(t)
	q := x.withQuota(4)
	s := x.spec(64 << 10)
	ref := x.mustCreate(s)

	calls := q.all()
	require.Len(t, calls, 1)
	c := calls[0]
	assert.False(t, c.clear)
	assert.Equal(t, "staging/"+stagingName(s.VMUID, s.BindingID, ref.OpID), c.rel)
	assert.EqualValues(t, testProjectBase, c.id)
	assert.Empty(t, c.entries, "the limit is set before any file is created in the staged directory")
	assert.Equal(t, specHard(t, s, s.RootSize), c.hard)

	id, rec, ok := x.project(s)
	require.True(t, ok)
	assert.EqualValues(t, testProjectBase, id)
	assert.Equal(t, c.hard, rec.GetHardBytes())
	assert.Equal(t, ref.OpID, rec.GetCreateOp().GetOpId())

	// The next binding gets the next id.
	s2 := x.spec(4096)
	x.mustCreate(s2)
	id2, _, ok := x.project(s2)
	require.True(t, ok)
	assert.EqualValues(t, testProjectBase+1, id2)
}

// The hard limit is the virtual size plus one percent, at least 64 MiB of
// slack, and an overflow is reported.
func TestQuotaHardSizing(t *testing.T) {
	h, ok := quotaHard(1 << 20)
	require.True(t, ok)
	assert.EqualValues(t, 1<<20+QuotaSlackMinBytes, h)
	h, ok = quotaHard(100 << 30)
	require.True(t, ok)
	assert.EqualValues(t, 100<<30+1<<30, h)
	_, ok = quotaHard(^uint64(0) - 1)
	assert.False(t, ok)
}

// The regulated profile refuses a create, before any record, on a pool
// where no per-binding quota can be set: no hook, or a pool without quotas
// (guard storage-regulated-quota). The standard profile creates without one.
func TestQuotaRegulatedRefusesWithoutQuota(t *testing.T) {
	x := newBx(t)
	x.o.RequireQuota = true
	x.open()
	s := x.spec(4096)
	ref, err := x.create(s)
	assert.Equal(t, ReasonQuotaUnavailable, ReasonOf(err))
	_, ok := x.op(ref)
	assert.False(t, ok, "nothing is recorded")
	assert.Empty(t, x.names("staging"))

	q := x.withQuota(4)
	x.pools.SetQuota(false)
	ref, err = x.create(x.spec(4096))
	assert.Equal(t, ReasonQuotaUnavailable, ReasonOf(err))
	_, ok = x.op(ref)
	assert.False(t, ok)
	assert.Empty(t, q.all())

	x.pools.SetQuota(true)
	x.mustCreate(x.spec(4096))
	assert.Len(t, q.all(), 1)

	// The standard profile: no quota on the pool, the create goes on.
	x.o.RequireQuota = false
	x.open()
	x.pools.SetQuota(false)
	s3 := x.spec(4096)
	x.mustCreate(s3)
	_, _, has := x.project(s3)
	assert.False(t, has, "a binding without a quota holds no project id")
}

// A create refuses a VM uid equal to the agent's: a VM uid never owns a
// binding file (guard storage-vm-uid-not-agent).
func TestQuotaVMUIDIsAgentRefused(t *testing.T) {
	x := newBx(t)
	s := x.spec(4096)
	s.VMUnixUID = uint32(os.Geteuid()) // #nosec G115 -- a test uid
	if s.VMUnixUID == 0 {
		t.Skip("running as root")
	}
	ref, err := x.create(s)
	assert.Equal(t, ReasonVMUIDIsAgent, ReasonOf(err))
	_, ok := x.op(ref)
	assert.False(t, ok)
	assert.Empty(t, x.names("staging"))
}

// A helper that refuses the limit makes the create not performed: the
// staging is removed and the project id released with the record.
func TestQuotaSetRefusedNotPerformedReleases(t *testing.T) {
	x := newBx(t)
	q := x.withQuota(4)
	q.setErr = errors.New("refused: pool_identity")
	s := x.spec(4096)
	ref, err := x.create(s)
	assert.Equal(t, ReasonQuotaUnavailable, ReasonOf(err))
	op, ok := x.op(ref)
	require.True(t, ok)
	assert.Equal(t, pb.StorageSubStep_STORAGE_SUB_STEP_NOT_PERFORMED, op.GetSubStep())
	assert.Empty(t, x.names("staging"))
	_, _, has := x.project(s)
	assert.False(t, has, "the id is released once the staging is gone")
}

// failLabeler fails every Apply on a file.
type failLabeler struct{}

func (failLabeler) Apply(_ context.Context, f *fsx.File, _ fsx.Location, _ label.Key) error {
	if st, err := f.Stat(); err == nil && st.IsRegular() {
		return errors.New("label refused")
	}
	return nil
}

func (failLabeler) Verify(*fsx.File, label.Key) error { return nil }

// A create discarded after its limit was set clears the limit, removes the
// staging and only then releases the id; when the removal fails (an fsync
// fault) the create holds and the id stays allocated (guard
// storage-project-release-after-removal).
func TestQuotaReleaseOnlyAfterStagingRemoved(t *testing.T) {
	x := newBx(t)
	x.withQuota(4)
	x.o.Labeler = failLabeler{}
	x.o.LabelFor = func(string, uint32) (label.Key, bool) { return label.Key{C1: 1, C2: 2}, true }
	x.h.failSync = map[guard.Name]error{guard.StorageSyncDiscard: errors.New("EIO")}
	x.open()
	s := x.spec(4096)
	ref, err := x.create(s)
	require.Error(t, err)
	op, ok := x.op(ref)
	require.True(t, ok)
	assert.Equal(t, pb.StorageSubStep_STORAGE_SUB_STEP_HOLD, op.GetSubStep(), "the removal failed: the create holds")
	_, _, has := x.project(s)
	assert.True(t, has, "the id stays allocated while its files may exist")

	// Without the fault the discard removes the staging and releases the id
	// (a fresh pool: the fault above latched this one).
	x = newBx(t)
	q := x.withQuota(4)
	x.o.Labeler = failLabeler{}
	x.o.LabelFor = func(string, uint32) (label.Key, bool) { return label.Key{C1: 1, C2: 2}, true }
	x.open()
	s2 := x.spec(4096)
	ref2, err := x.create(s2)
	assert.Equal(t, ReasonStagingFailed, ReasonOf(err))
	op2, _ := x.op(ref2)
	assert.Equal(t, pb.StorageSubStep_STORAGE_SUB_STEP_NOT_PERFORMED, op2.GetSubStep())
	_, _, has = x.project(s2)
	assert.False(t, has)
	var cleared bool
	for _, c := range q.all() {
		if c.clear && c.rel == "staging/"+stagingName(s2.VMUID, s2.BindingID, ref2.OpID) {
			cleared = true
		}
	}
	assert.True(t, cleared, "the limit is cleared before the staging is removed")
}

// A delete clears the limit of the trashed directory and releases the id
// only in its terminal, after the trash entry is gone: a delete stopped
// after the rename to the trash keeps the id (guard
// storage-project-release-after-removal).
func TestQuotaDeleteReleasesAfterTrashRemoved(t *testing.T) {
	x := newBx(t)
	q := x.withQuota(4)
	s := x.spec(4096)
	x.mustCreate(s)
	id, _, ok := x.project(s)
	require.True(t, ok)

	x.h.crash = func(p string) bool { return p == "after-delete-rename" }
	x.open()
	ref, _ := x.runnable()
	require.ErrorIs(t, x.m.DeleteBinding(context.Background(), ref, s.VMUID, s.BindingID), errCrashed)
	assert.NotEmpty(t, x.names("trash"))
	_, _, ok = x.project(s)
	assert.True(t, ok, "the trash entry still holds the binding's files: the id is kept")

	x.restart()
	assert.Empty(t, x.names("trash"))
	_, _, ok = x.project(s)
	assert.False(t, ok, "the delete finished: the id is free")
	var cleared bool
	for _, c := range q.all() {
		if c.clear && c.rel == "trash/"+hex.EncodeToString(ref.OpID) && c.id == id {
			cleared = true
		}
	}
	assert.True(t, cleared, "the trashed directory's limit is cleared before its removal")

	// The released id is the lowest free one again.
	s2 := x.spec(4096)
	x.mustCreate(s2)
	id2, _, ok := x.project(s2)
	require.True(t, ok)
	assert.Equal(t, id, id2)
}

// A full range refuses the create before anything exists on the pool; a
// delete frees an id for it.
func TestQuotaNoProjectID(t *testing.T) {
	x := newBx(t)
	x.withQuota(1)
	s1 := x.spec(4096)
	x.mustCreate(s1)
	s2 := x.spec(4096)
	ref, err := x.create(s2)
	assert.Equal(t, ReasonNoProjectID, ReasonOf(err))
	_, ok := x.op(ref)
	assert.False(t, ok, "the intent is not recorded")
	assert.Empty(t, x.names("staging"))

	del, _ := x.runnable()
	require.NoError(t, x.m.DeleteBinding(context.Background(), del, s1.VMUID, s1.BindingID))
	x.mustCreate(s2)
}

// An offline grow raises the limit on the published directory before it
// extends the disk, and records it (guard storage-grow-quota-first).
func TestQuotaGrowRaisesBeforeTruncate(t *testing.T) {
	x := newBx(t)
	q := x.withQuota(4)
	s := x.spec(4096)
	x.mustCreate(s)
	before := q.all()
	x.resetEvents()
	target := s.RootSize + 8<<20
	_, err := x.grow(s, target)
	require.NoError(t, err)
	tr := x.trace()
	iSet, iTrunc := index(tr, "quota:set"), index(tr, "fs:ftruncate")
	require.GreaterOrEqual(t, iSet, 0)
	require.GreaterOrEqual(t, iTrunc, 0)
	assert.Less(t, iSet, iTrunc, "the limit is raised before the disk grows")
	calls := q.all()[len(before):]
	require.Len(t, calls, 1)
	assert.Equal(t, "vms/"+s.VMUID+"/"+hex.EncodeToString(s.BindingID), calls[0].rel)
	want := specHard(t, s, target)
	assert.Equal(t, want, calls[0].hard)
	_, rec, _ := x.project(s)
	assert.Equal(t, want, rec.GetHardBytes())
}

// A grow never lowers a limit: one already above what the grow needs is
// left alone (guard storage-quota-never-lowered).
func TestQuotaGrowNeverLowers(t *testing.T) {
	x := newBx(t)
	q := x.withQuota(4)
	s := x.spec(4096)
	x.mustCreate(s)
	id, rec, _ := x.project(s)
	rec.HardBytes = 1 << 50
	_, err := x.j.Update(context.Background(), func(tx *journal.Tx) error { return storage.PutProject(tx, id, rec) })
	require.NoError(t, err)
	n := len(q.all())
	_, err = x.grow(s, s.RootSize+8<<20)
	require.NoError(t, err)
	assert.Len(t, q.all(), n, "no lower limit is set")
	_, rec, _ = x.project(s)
	assert.EqualValues(t, uint64(1<<50), rec.GetHardBytes())
}

// A refused raise ends the grow not performed with the disk unchanged.
func TestQuotaGrowRefusedNotPerformed(t *testing.T) {
	x := newBx(t)
	q := x.withQuota(4)
	s := x.spec(4096)
	x.mustCreate(s)
	size := x.diskSize(s)
	q.setErr = errors.New("refused: below_usage")
	_, err := x.grow(s, s.RootSize+8<<20)
	assert.Equal(t, ReasonQuotaUnavailable, ReasonOf(err))
	assert.Equal(t, size, x.diskSize(s))
}

// A quota hook without a valid project id range is refused.
func TestQuotaOpenNeedsRange(t *testing.T) {
	x := newBx(t)
	o := x.o
	o.Quota = &recQuota{}
	_, err := openWith(o, x.h)
	assert.Error(t, err)
}

// A regulated agent refuses to grow or boot a binding created without a
// project id (on a pool quotas were not applied to then) and reports it at
// recovery (guard storage-regulated-grow-needs-project).
func TestQuotaRegulatedGrowAndBootNeedProject(t *testing.T) {
	x := newBx(t)
	s := x.spec(4096)
	x.mustCreate(s)
	x.withQuota(4)
	x.o.RequireQuota = true
	x.open()
	size := x.diskSize(s)
	_, err := x.grow(s, s.RootSize+8<<20)
	assert.Equal(t, ReasonQuotaUnavailable, ReasonOf(err))
	assert.Equal(t, size, x.diskSize(s))
	h, err := x.m.Boot(context.Background(), s.VMUID, s.BindingID, testUID)
	if h != nil {
		h.Abort()
	}
	assert.Equal(t, ReasonQuotaUnavailable, ReasonOf(err))
	x.restart()
	assert.True(t, x.hasAudit("binding_without_quota", ReasonQuotaUnavailable))

	// The standard profile grows it without a quota.
	x.o.RequireQuota = false
	x.open()
	_, err = x.grow(s, s.RootSize+8<<20)
	require.NoError(t, err)
}

// A pool remounted without enforced project quotas since start gets no
// quota: the standard profile creates and grows without one, the regulated
// profile refuses (guard storage-quota-current-mount).
func TestQuotaUnenforcedMountNow(t *testing.T) {
	x := newBx(t)
	q := x.withQuota(4)
	x.pools.SetUnenforced(true)
	s := x.spec(4096)
	x.mustCreate(s)
	assert.Empty(t, q.all())
	_, _, has := x.project(s)
	assert.False(t, has)

	x.pools.SetUnenforced(false)
	s2 := x.spec(4096)
	x.mustCreate(s2)
	x.pools.SetUnenforced(true)
	n := len(q.all())
	size := x.diskSize(s2)
	_, err := x.grow(s2, s2.RootSize+8<<20)
	assert.Equal(t, ReasonQuotaUnavailable, ReasonOf(err), "a binding with a project id is not grown past a limit it cannot raise")
	assert.Equal(t, size, x.diskSize(s2))
	assert.Len(t, q.all(), n)
	_, err = x.grow(s, s.RootSize+8<<20)
	require.NoError(t, err, "a binding without a quota grows without one")
	x.pools.SetUnenforced(false)
	_, err = x.grow(s2, s2.RootSize+8<<20)
	require.NoError(t, err, "once enforcement is back the grow raises and goes on")
	x.pools.SetUnenforced(true)

	x.o.RequireQuota = true
	x.open()
	_, err = x.create(x.spec(4096))
	assert.Equal(t, ReasonQuotaUnavailable, ReasonOf(err))
	_, err = x.grow(s2, s2.RootSize+16<<20)
	assert.Equal(t, ReasonQuotaUnavailable, ReasonOf(err))
}

// An online grow raises the limit before the VMM grows the disk
// (PrepareOnlineGrow); the record afterwards needs no raise (guard
// storage-online-grow-quota-first).
func TestQuotaPrepareOnlineGrow(t *testing.T) {
	x := newBx(t)
	q := x.withQuota(4)
	s := x.spec(4096)
	x.mustCreate(s)
	target := s.RootSize + 8<<20
	require.NoError(t, x.m.PrepareOnlineGrow(context.Background(), s.VMUID, s.BindingID, target))
	sets := q.sets()
	require.Len(t, sets, 2)
	assert.Equal(t, specHard(t, s, target), sets[1].hard)
	x.setDisk(s, int64(target)) // #nosec G115 -- a test size
	ref, _ := x.runnable()
	require.NoError(t, x.m.RecordOnlineGrow(context.Background(), ref, s.VMUID, s.BindingID, target))
	assert.Len(t, q.sets(), 2, "the record needs no raise")

	assert.Equal(t, ReasonNoBinding, ReasonOf(x.m.PrepareOnlineGrow(context.Background(), "vm-nobody", rid(), target)))
	assert.Equal(t, ReasonShrinkRefused, ReasonOf(x.m.PrepareOnlineGrow(context.Background(), s.VMUID, s.BindingID, 1)))
	q.setErr = errors.New("refused")
	assert.Equal(t, ReasonQuotaUnavailable, ReasonOf(x.m.PrepareOnlineGrow(context.Background(), s.VMUID, s.BindingID, target+8<<20)))
}

// A grow the recorded limit already covers raises nothing, so a mount that
// stopped enforcing project quotas in between does not refuse it: the
// record of an online grow whose limit was raised before the VMM's resize
// succeeds on an unenforced mount, while a grow that needs a raise there is
// still refused.
func TestQuotaCoveredGrowOnUnenforcedMount(t *testing.T) {
	x := newBx(t)
	q := x.withQuota(4)
	s := x.spec(4096)
	x.mustCreate(s)
	target := s.RootSize + 8<<20
	require.NoError(t, x.m.PrepareOnlineGrow(context.Background(), s.VMUID, s.BindingID, target))
	n := len(q.sets())
	x.pools.SetUnenforced(true)
	x.setDisk(s, int64(target)) // #nosec G115 -- a test size
	ref, _ := x.runnable()
	require.NoError(t, x.m.RecordOnlineGrow(context.Background(), ref, s.VMUID, s.BindingID, target),
		"a grow the recorded limit covers is not refused on an unenforced mount")
	assert.Len(t, q.sets(), n, "nothing was raised")
	assert.Equal(t, ReasonQuotaUnavailable, ReasonOf(x.m.PrepareOnlineGrow(context.Background(), s.VMUID, s.BindingID, target+8<<20)),
		"a grow that needs a raise is still refused on an unenforced mount")
}

// When the VMM grew the disk and the limit still cannot be raised, the
// record holds (retryable) rather than ending not performed while the disk
// is larger; the retry raises it and finishes (guard
// storage-online-grow-quota-first).
func TestQuotaOnlineGrowRaiseFailureHolds(t *testing.T) {
	x := newBx(t)
	q := x.withQuota(4)
	s := x.spec(4096)
	x.mustCreate(s)
	target := s.RootSize + 8<<20
	x.setDisk(s, int64(target)) // #nosec G115 -- a test size
	q.mu.Lock()
	q.setErr = errors.New("helper unavailable")
	q.mu.Unlock()
	ref, _ := x.runnable()
	err := x.m.RecordOnlineGrow(context.Background(), ref, s.VMUID, s.BindingID, target)
	require.ErrorIs(t, err, ErrInDoubt)
	assert.Equal(t, string(HoldQuotaUnavailable), ReasonOf(err))
	op, _ := x.op(ref)
	assert.Equal(t, pb.StorageSubStep_STORAGE_SUB_STEP_HOLD, op.GetSubStep())

	q.mu.Lock()
	q.setErr = nil
	q.mu.Unlock()
	res, err := x.m.RetryHeldGrows(context.Background(), testPool, DefaultGrowRetryBatch)
	require.NoError(t, err)
	assert.Equal(t, 1, res.Resolved)
	op, _ = x.op(ref)
	assert.Equal(t, pb.StorageSubStep_STORAGE_SUB_STEP_DONE, op.GetSubStep())
	_, rec, _ := x.project(s)
	assert.Equal(t, specHard(t, s, target), rec.GetHardBytes())
}

// A raise records the limit it is about to set before it sets it; a later
// grow sets at least that much, so a limit left on the filesystem by a raise
// whose grow then reverted is never lowered (guard
// storage-grow-intended-hard).
func TestQuotaGrowIntendedHard(t *testing.T) {
	x := newBx(t)
	q := x.withQuota(4)
	s := x.spec(4096)
	x.mustCreate(s)
	id, rec, _ := x.project(s)
	high := specHard(t, s, s.RootSize+64<<20)
	rec.IntendedHardBytes = high // a raise set this, then its grow reverted
	_, err := x.j.Update(context.Background(), func(tx *journal.Tx) error { return storage.PutProject(tx, id, rec) })
	require.NoError(t, err)
	_, err = x.grow(s, s.RootSize+8<<20)
	require.NoError(t, err)
	sets := q.sets()
	assert.Equal(t, high, sets[len(sets)-1].hard, "the limit set is never below one set before")
	_, rec, _ = x.project(s)
	assert.Equal(t, high, rec.GetHardBytes())
	assert.Equal(t, high, rec.GetIntendedHardBytes())

	// The intended limit is recorded before the helper is asked.
	q.mu.Lock()
	q.setErr = errors.New("crash stand-in")
	q.mu.Unlock()
	target := s.RootSize + 128<<20
	_, err = x.grow(s, target)
	assert.Equal(t, ReasonQuotaUnavailable, ReasonOf(err))
	_, rec, _ = x.project(s)
	assert.Equal(t, specHard(t, s, target), rec.GetIntendedHardBytes())
	assert.Equal(t, high, rec.GetHardBytes())
}

// Under the regulated profile the staged directory's project id and
// inheritance are read back after the limit is set; a mismatch refuses the
// create (guard storage-quota-readback).
func TestQuotaReadbackRegulated(t *testing.T) {
	x := newBx(t)
	q := x.withQuota(4)
	x.o.RequireQuota = true
	x.open()
	q.readID = 1
	ref, err := x.create(x.spec(4096))
	assert.Equal(t, ReasonQuotaUnavailable, ReasonOf(err))
	op, _ := x.op(ref)
	assert.Equal(t, pb.StorageSubStep_STORAGE_SUB_STEP_NOT_PERFORMED, op.GetSubStep())
	assert.Empty(t, x.names("staging"))
	q.readID = 0
	x.mustCreate(x.spec(4096))
}

// A binding that would need a limit above the helper's per-binding maximum
// is an invalid request, not an outage.
func TestQuotaAboveMaxIsInvalid(t *testing.T) {
	x := newBx(t)
	q := x.withQuota(4)
	x.o.QuotaMaxBytes = 1 << 20
	x.open()
	_, err := x.create(x.spec(4096))
	assert.Equal(t, ReasonInvalidRequest, ReasonOf(err))
	assert.Empty(t, q.sets())
}

// A crash after the staging was removed and before the not-performed
// commit keeps the id; recovery finishes the discard and releases it.
func TestQuotaCrashBeforeNotPerformedCommit(t *testing.T) {
	x := newBx(t)
	x.withQuota(4)
	x.o.Labeler = failLabeler{}
	x.o.LabelFor = func(string, uint32) (label.Key, bool) { return label.Key{C1: 1, C2: 2}, true }
	x.h.crash = func(p string) bool { return p == "before-not-performed" }
	x.open()
	s := x.spec(4096)
	_, err := x.create(s)
	require.ErrorIs(t, err, errCrashed)
	assert.Empty(t, x.names("staging"))
	_, _, has := x.project(s)
	assert.True(t, has, "the id is kept until the commit")
	x.restart()
	_, _, has = x.project(s)
	assert.False(t, has, "recovery released it")
}

// A crash after the trash entry was removed and before the delete's
// terminal keeps the id; recovery finishes the delete and releases it.
func TestQuotaCrashBeforeDeleteTerminal(t *testing.T) {
	x := newBx(t)
	x.withQuota(4)
	s := x.spec(4096)
	x.mustCreate(s)
	x.h.crash = func(p string) bool { return p == "before-delete-terminal" }
	x.open()
	ref, _ := x.runnable()
	require.ErrorIs(t, x.m.DeleteBinding(context.Background(), ref, s.VMUID, s.BindingID), errCrashed)
	assert.Empty(t, x.names("trash"))
	_, _, has := x.project(s)
	assert.True(t, has)
	x.restart()
	_, _, has = x.project(s)
	assert.False(t, has)
}

// A binding whose project id is still held by another create (its files may
// exist) is refused another id with nothing recorded.
func TestQuotaProjectHeldByAnotherCreate(t *testing.T) {
	x := newBx(t)
	q := x.withQuota(4)
	s := x.spec(4096)
	_, err := x.j.Update(context.Background(), func(tx *journal.Tx) error {
		return storage.PutProject(tx, testProjectBase, &pb.StorageProject{Pool: s.Pool, VmUid: s.VMUID, BindingId: s.BindingID,
			CreateOp: &pb.StorageOpRef{EnrolmentId: rid(), OpId: rid()}})
	})
	require.NoError(t, err)
	ref, err := x.create(s)
	assert.Equal(t, ReasonNoProjectID, ReasonOf(err))
	_, ok := x.op(ref)
	assert.False(t, ok)
	assert.Empty(t, q.all())
}

// An online grow whose limit can never be raised (above the helper's
// per-binding maximum) holds for an operator, not retried; one that may
// clear (the helper unavailable) holds retryably (guard
// storage-online-grow-permanent-hold).
func TestQuotaOnlineGrowPermanentRefusalHolds(t *testing.T) {
	x := newBx(t)
	x.withQuota(4)
	s := x.spec(4096)
	x.mustCreate(s)
	target := s.RootSize + 64<<20
	x.o.QuotaMaxBytes = specHard(t, s, s.RootSize)
	x.open()
	x.setDisk(s, int64(target)) // #nosec G115 -- a test size
	ref, _ := x.runnable()
	err := x.m.RecordOnlineGrow(context.Background(), ref, s.VMUID, s.BindingID, target)
	require.ErrorIs(t, err, ErrInDoubt)
	assert.Equal(t, string(HoldQuotaRefused), ReasonOf(err))
	assert.False(t, retryableHold(string(HoldQuotaRefused)))
	assert.True(t, retryableHold(string(HoldQuotaUnavailable)))
	res, err := x.m.RetryHeldGrows(context.Background(), testPool, DefaultGrowRetryBatch)
	require.NoError(t, err)
	assert.Equal(t, 0, res.Tried, "a permanent refusal is not retried")

	// A regulated binding without a project id: permanent too.
	y := newBx(t)
	s2 := y.spec(4096)
	y.mustCreate(s2)
	y.withQuota(4)
	y.o.RequireQuota = true
	y.open()
	y.setDisk(s2, int64(s2.RootSize+8<<20)) // #nosec G115 -- a test size
	ref2, _ := y.runnable()
	err = y.m.RecordOnlineGrow(context.Background(), ref2, s2.VMUID, s2.BindingID, s2.RootSize+8<<20)
	assert.Equal(t, string(HoldQuotaRefused), ReasonOf(err))

	// An unenforced mount may come back: retryable.
	z := newBx(t)
	z.withQuota(4)
	s3 := z.spec(4096)
	z.mustCreate(s3)
	z.pools.SetUnenforced(true)
	z.setDisk(s3, int64(s3.RootSize+8<<20)) // #nosec G115 -- a test size
	ref3, _ := z.runnable()
	err = z.m.RecordOnlineGrow(context.Background(), ref3, s3.VMUID, s3.BindingID, s3.RootSize+8<<20)
	assert.Equal(t, string(HoldQuotaUnavailable), ReasonOf(err))
}
