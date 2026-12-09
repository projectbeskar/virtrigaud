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
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"sort"

	"golang.org/x/sys/unix"
	"google.golang.org/protobuf/proto"

	"github.com/projectbeskar/virtrigaud/internal/agent/executor"
	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/journal/journalpb"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/cache"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/fsx"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/label"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/pool"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/ready"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/seed"
)

// PrepareBinding is the Create plan's prepare-storage step: it creates the
// binding's disks, seed and READY record on spec.Pool and publishes them as
// vms/<vm-uid>/<binding>/.
//
// It returns nil when the binding is published (or was already, by this
// step), an error wrapping executor.ErrNotPerformed when nothing of it
// remains (a closed reason: the pool not ready, the owning operation no
// longer runnable, the binding tombstoned, no space, an image failure, the
// deadline before the publish), and an error wrapping ErrInDoubt when it
// holds.
//
// A re-run (spec may then be nil, after a restart) answers from the step's
// storage record: done is nil, not performed is definite, a hold or an
// unfinished record is in doubt. With no record and no spec it is not
// performed: nothing is ever created without an intent record.
//
// Nothing runs after it returns: a deadline before the publish removes the
// staging synchronously; once the publish is recorded it is finished, on a
// bounded detached context.
func (m *Manager) PrepareBinding(ctx context.Context, ref StepRef, spec *BindingSpec) error {
	done, err := m.begin()
	if err != nil {
		return inDoubt("closed", err)
	}
	defer done()
	if !ref.valid() || storage.IsCompensationSubKey(ref.Step) {
		return notPerformed(ReasonInvalidRequest, errors.New("step reference malformed"))
	}
	op, ok, err := getOp(ctx, m.o.Journal, ref)
	if err != nil {
		return inDoubt("store", err)
	}
	if ok {
		if op.GetKind() != pb.StorageOpKind_STORAGE_OP_KIND_CREATE && !guard.Off(guard.StorageStepKindMatch) {
			return inDoubt(string(HoldInconsistentStore), fmt.Errorf("the step's storage record is a %v", op.GetKind()))
		}
		return rerun(op)
	}
	if spec == nil {
		return notPerformed(ReasonNoRequest, nil)
	}
	if err := spec.validate(); err != nil {
		return notPerformed(ReasonInvalidRequest, err)
	}
	if int64(spec.VMUnixUID) == int64(m.o.AgentUID) && !guard.Off(guard.StorageVMUIDNotAgent) {
		// The agent owns every binding file; a VM uid must never own one
		// (a project quota does not bind an inode's owner).
		return notPerformed(ReasonVMUIDIsAgent, nil)
	}
	c := &createRun{m: m, ref: ref, spec: spec, name: stagingName(spec.VMUID, spec.BindingID, ref.OpID)}
	defer c.close()
	return c.run(ctx)
}

// ResolvePrepare answers Inspect for the prepare-storage step from the
// step's storage record: done is present, not performed and no record are
// absent (nothing is created without an intent record), a hold or an
// unfinished record is unknown, never absent. A store read error is unknown
// with the error.
func (m *Manager) ResolvePrepare(ctx context.Context, ref StepRef) (executor.Evidence, error) {
	op, ok, err := getOp(ctx, m.o.Journal, ref)
	if err != nil {
		return executor.EvidenceUnknown, err
	}
	if !ok {
		return executor.EvidenceAbsent, nil
	}
	switch op.GetSubStep() {
	case pb.StorageSubStep_STORAGE_SUB_STEP_DONE:
		return executor.EvidencePresent, nil
	case pb.StorageSubStep_STORAGE_SUB_STEP_NOT_PERFORMED:
		return executor.EvidenceAbsent, nil
	case pb.StorageSubStep_STORAGE_SUB_STEP_HOLD:
		if guard.Off(guard.StorageHoldUnknown) {
			return executor.EvidenceAbsent, nil
		}
	}
	return executor.EvidenceUnknown, nil
}

// stagedFile is one file of a binding being prepared, kept open from its
// creation until the publish.
type stagedFile struct {
	name, role string
	f          *fsx.File
	size       uint64
	sha        string
	id         *pb.StorageFileIdentity
}

// createRun is one run of PrepareBinding.
type createRun struct {
	m    *Manager
	ref  StepRef
	spec *BindingSpec
	name string

	held     *fsx.Held
	root     *fsx.Root
	poolUUID string
	poolPath string
	reflink  bool
	rec      *pb.StorageOp
	img      *cache.Image
	stagingD *fsx.File
	stg      *fsx.File
	files    []*stagedFile
	rd       *ready.Ready
	rootSize uint64
	clone    string

	publishing bool
	recheck    string

	// quota is set when the binding gets a per-binding project quota: its
	// project id (allocated with the intent) and hard limit.
	quota     bool
	projectID uint32
	hard      uint64
}

func (c *createRun) close() {
	for _, f := range c.files {
		_ = f.f.Close()
	}
	c.files = nil
	if c.stg != nil {
		_ = c.stg.Close()
		c.stg = nil
	}
	if c.stagingD != nil {
		_ = c.stagingD.Close()
		c.stagingD = nil
	}
	if c.img != nil {
		_ = c.img.Close()
		c.img = nil
	}
	if c.held != nil {
		c.held.Release()
		c.held = nil
	}
}

func (c *createRun) run(ctx context.Context) error {
	s := c.spec
	st, ok := c.m.o.Pools.PoolStatus(s.Pool)
	if !ok || !st.Ready {
		return notPerformed(ReasonStorageNotReady, nil)
	}
	root, err := c.m.o.Pools.Root(s.Pool, false)
	if err != nil {
		return notPerformed(ReasonStorageNotReady, err)
	}
	c.root, c.poolUUID, c.poolPath, c.reflink = root, st.PoolUUID, st.Path, st.Reflink
	c.quota = c.m.o.Quota != nil && st.Quota
	if c.quota && !guard.Off(guard.StorageQuotaCurrentMount) {
		// The mount's enforcement now, not only at registration or start:
		// a pool remounted without it gets no quota (and the regulated
		// profile refuses below).
		enforced, err := c.m.o.Pools.QuotaEnforced(s.Pool)
		c.quota = err == nil && enforced
	}
	if c.m.o.RequireQuota && !c.quota && !guard.Off(guard.StorageRegulatedQuota) {
		return notPerformed(ReasonQuotaUnavailable, errors.New("the regulated profile requires a per-binding project quota on the pool"))
	}
	if c.held, err = c.m.lockBinding(ctx, s.VMUID, s.BindingID); err != nil {
		if ctx.Err() != nil {
			return notPerformed(ReasonDeadline, err)
		}
		return notPerformed(ReasonStorageNotReady, err)
	}
	if err := c.preconditions(ctx); err != nil {
		if errors.Is(err, errAlreadyDone) {
			return nil
		}
		return err
	}
	intentFirst := !guard.Off(guard.StorageIntentFirst)
	if intentFirst {
		if err := c.intent(ctx); err != nil {
			var se *Error
			if errors.As(err, &se) {
				return se
			}
			return inDoubt("store", err)
		}
	}
	if c.m.h.afterIntent != nil {
		c.m.h.afterIntent()
	}
	steps := []func(context.Context) error{c.acquire, c.checkSpace, c.mkStaging}
	if !intentFirst {
		steps = append(steps, c.intent)
	}
	quotaFirst := !guard.Off(guard.StorageQuotaBeforeFiles)
	if quotaFirst {
		steps = append(steps, c.setQuota)
	}
	steps = append(steps, c.mkRoot, c.mkData, c.mkSeed)
	if !quotaFirst {
		steps = append(steps, c.setQuota)
	}
	steps = append(steps, c.syncStaging, c.identify, c.writeReady, c.staged, c.markPublishing)
	for _, step := range steps {
		if err := step(ctx); err != nil {
			return c.fail(ctx, err)
		}
	}
	// The publish is recorded: finish it whatever the step's context says,
	// on a bounded detached context. A roll-forward is the only direction.
	pctx, cancel := c.m.detached(ctx)
	defer cancel()
	p := &publish{m: c.m, pool: s.Pool, root: c.root, ref: c.ref, rec: c.rec, vm: s.VMUID, b: s.BindingID, name: c.name,
		files: bindingFiles(c.rd)}
	if err := p.run(pctx, c.stagingD); err != nil {
		return c.fail(pctx, err)
	}
	return nil
}

// preconditions run under the binding lock, before any record: the owning
// operation still runs, no tombstone, no binding record, no binding
// directory on the pool (an existing one is never overwritten).
func (c *createRun) preconditions(ctx context.Context) error {
	s := c.spec
	var runnable, tomb, hasRec bool
	var br *pb.StorageBinding
	err := c.m.o.Journal.View(ctx, func(tx *journal.Tx) error {
		var err error
		if runnable, err = opstore.OpRunnableTx(tx, c.ref.EnrolmentID, c.ref.OpID); err != nil {
			return err
		}
		if tomb, err = storage.Tombstoned(tx, s.VMUID, s.BindingID); err != nil {
			return err
		}
		br, hasRec, err = storage.GetBinding(tx, s.VMUID, s.BindingID)
		return err
	})
	switch {
	case err != nil:
		return inDoubt("store", err)
	case !runnable:
		return notPerformed(ReasonOpNotRunnable, nil)
	case tomb:
		return notPerformed(ReasonBindingTombstoned, nil)
	case hasRec:
		// The step's own record is gone (compacted) while its binding
		// stands, or another operation created the binding: never
		// overwrite, never guess.
		if br.GetCreateOp() != nil && bytes.Equal(br.GetCreateOp().GetOpId(), c.ref.OpID) &&
			bytes.Equal(br.GetCreateOp().GetEnrolmentId(), c.ref.EnrolmentID) {
			v := c.m.verifyLocked(ctx, s.VMUID, s.BindingID, br, false, false)
			if v.Verified || guard.Off(guard.StorageDoneShortcutVerified) {
				return errAlreadyDone
			}
		}
		return c.holdNoIntent(ctx, HoldInconsistentStore, errors.New("the binding already has a record"))
	}
	if !guard.Off(guard.StorageExistenceGuard) {
		ok, err := exists(c.root, bindingRel(s.VMUID, s.BindingID))
		if err != nil {
			return inDoubt("pool", err)
		}
		if ok {
			return c.holdNoIntent(ctx, HoldInconsistentStore, errors.New("the binding directory exists without a record"))
		}
	}
	return nil
}

// errAlreadyDone ends a create whose binding this very step already
// published (its own record compacted): the step is done.
var errAlreadyDone = errors.New("binding already published by this step")

// holdNoIntent records a hold of the step before any intent: nothing was
// created, and the binding's state is in doubt.
func (c *createRun) holdNoIntent(ctx context.Context, reason HoldReason, cause error) error {
	s := c.spec
	op := &pb.StorageOp{Kind: pb.StorageOpKind_STORAGE_OP_KIND_CREATE, Pool: s.Pool, VmUid: s.VMUID, BindingId: s.BindingID,
		SubStep: pb.StorageSubStep_STORAGE_SUB_STEP_HOLD, HoldReason: string(reason), StagingName: c.name}
	if err := c.m.opCommit(ctx, s.Pool, c.ref, "hold", func(tx *journal.Tx) error { return putOpTx(tx, c.ref, op) }); err != nil {
		return inDoubt(string(reason), errors.Join(cause, err))
	}
	c.m.audit(c.event("binding_held", string(reason)))
	return inDoubt(string(reason), cause)
}

func (c *createRun) event(name, reason string) AuditEvent {
	return AuditEvent{Event: name, Pool: c.spec.Pool, VM: c.spec.VMUID, Binding: hexID(c.spec.BindingID), Op: hexID(c.ref.OpID), Reason: reason}
}

// intent commits the write-ahead record: no pool entry is created before
// it.
func (c *createRun) intent(ctx context.Context) error {
	s := c.spec
	op := &pb.StorageOp{Kind: pb.StorageOpKind_STORAGE_OP_KIND_CREATE, Pool: s.Pool, VmUid: s.VMUID, BindingId: s.BindingID,
		SubStep: pb.StorageSubStep_STORAGE_SUB_STEP_INTENT, StagingName: c.name,
		Target: &pb.StorageTarget{Digest: append([]byte(nil), s.Image.Digest[:]...), Format: string(s.Image.Format), SizeBytes: s.RootSize}}
	var extra func(tx *journal.Tx) error
	if c.quota {
		extra = c.allocateProjectTx
	}
	if err := c.commitWith(ctx, "intent", op, extra); err != nil {
		var np *noProjectID
		if errors.As(err, &np) {
			return notPerformed(ReasonNoProjectID, np.err)
		}
		return err
	}
	if c.m.crashAt("after-intent") {
		return errCrashed
	}
	return nil
}

// commit writes op as the step's record and keeps it as the current one.
func (c *createRun) commit(ctx context.Context, what string, op *pb.StorageOp) error {
	return c.commitWith(ctx, what, op, nil)
}

// commitWith is commit with extra, when set, run first in the same
// transaction (its error aborts it).
func (c *createRun) commitWith(ctx context.Context, what string, op *pb.StorageOp, extra func(tx *journal.Tx) error) error {
	next, ok := proto.Clone(op).(*pb.StorageOp)
	if !ok {
		return errors.New("storage record does not clone")
	}
	if err := c.m.opCommit(ctx, c.spec.Pool, c.ref, what, func(tx *journal.Tx) error {
		if extra != nil {
			if err := extra(tx); err != nil {
				return err
			}
		}
		return putOpTx(tx, c.ref, next)
	}); err != nil {
		return err
	}
	c.rec = next
	return nil
}

// waiter gives up the step's slot and binding lock while it waits for the
// image cache, and takes them back afterwards, then checks again that the
// owning operation still runs and the binding is not tombstoned.
type waiter struct{ c *createRun }

func (w waiter) Release() {
	if w.c.held != nil {
		w.c.held.Release()
		w.c.held = nil
	}
	w.c.m.trace("wait:release")
}

func (w waiter) Reacquire(ctx context.Context) error {
	c := w.c
	h, err := c.m.lockBinding(ctx, c.spec.VMUID, c.spec.BindingID)
	if err != nil {
		return err
	}
	c.m.trace("wait:reacquire")
	if !guard.Off(guard.StorageRecheckAfterWait) {
		reason, err := c.recheckOwner(ctx)
		if err != nil || reason != "" {
			h.Release()
			if reason != "" {
				c.recheck = reason
				return errors.New("the step can no longer run: " + reason)
			}
			return err
		}
	}
	c.held = h
	return nil
}

// recheckOwner returns the not-performed reason when the owning operation
// no longer runs or the binding is tombstoned, "" otherwise.
func (c *createRun) recheckOwner(ctx context.Context) (string, error) {
	var reason string
	err := c.m.o.Journal.View(ctx, func(tx *journal.Tx) error {
		ok, err := opstore.OpRunnableTx(tx, c.ref.EnrolmentID, c.ref.OpID)
		if err != nil {
			return err
		}
		if !ok {
			reason = ReasonOpNotRunnable
			return nil
		}
		tomb, err := storage.Tombstoned(tx, c.spec.VMUID, c.spec.BindingID)
		if tomb {
			reason = ReasonBindingTombstoned
		}
		return err
	})
	return reason, err
}

// acquire gets the verified image from the cache (publishing it first when
// needed); the step's intent record pins the entry against eviction.
func (c *createRun) acquire(ctx context.Context) error {
	s := c.spec
	img, err := c.m.o.Images.Acquire(ctx, cache.Request{Pool: s.Pool, URL: s.Image.URL, Digest: s.Image.Digest, Format: s.Image.Format}, waiter{c: c})
	if err != nil {
		if c.recheck != "" {
			return notPerformed(c.recheck, nil)
		}
		if ctx.Err() != nil {
			return notPerformed(ReasonDeadline, nil)
		}
		if r, sub := cache.ReasonOf(err); r != "" {
			reason := string(r)
			if sub != "" {
				reason += "{" + sub + "}"
			}
			return notPerformed(reason, nil)
		}
		return notPerformed(ReasonStagingFailed, err)
	}
	c.img = img
	if c.held == nil {
		return notPerformed(ReasonDeadline, errors.New("the binding lock was not taken back"))
	}
	return nil
}

// checkSpace refuses a root disk below the image's size and a pool without
// the space the binding needs (nothing exists on the pool yet).
func (c *createRun) checkSpace(context.Context) error {
	s := c.spec
	c.rootSize = s.RootSize
	if c.rootSize == 0 {
		c.rootSize = c.img.Size
	}
	if c.rootSize < c.img.Size && !guard.Off(guard.StorageSizeBelowImage) {
		return notPerformed(ReasonSizeBelowImage, nil)
	}
	seedSize, err := seed.Size(s.seedInput())
	if err != nil {
		return notPerformed(ReasonInvalidRequest, err)
	}
	terms := []uint64{c.rootSize}
	for _, d := range s.DataDisks {
		terms = append(terms, d.Size)
	}
	virtual, ok := sumSizes(terms...)
	if !ok && !guard.Off(guard.StorageSizeOverflow) {
		return notPerformed(ReasonInvalidRequest, errors.New("the binding's sizes overflow"))
	}
	var alloc uint64
	if !c.reflink {
		st, err := c.img.File.Stat()
		if err != nil {
			return notPerformed(ReasonStagingFailed, err)
		}
		alloc = uint64(st.Blocks) * 512 // #nosec G115 -- st_blocks is never negative
	}
	need, ok := sumSizes(c.m.o.HeadroomBytes, virtual/100*uint64(c.m.o.HeadroomPercent), uint64(seedSize), alloc) // #nosec G115 -- bounded, positive
	if !ok && !guard.Off(guard.StorageSizeOverflow) {
		return notPerformed(ReasonInvalidRequest, errors.New("the binding's space need overflows"))
	}
	if c.quota {
		withSeed, ok := sumSizes(virtual, uint64(seedSize)) // #nosec G115 -- positive
		if ok {
			c.hard, ok = quotaHard(withSeed)
		}
		if !ok {
			return notPerformed(ReasonInvalidRequest, errors.New("the binding's quota overflows"))
		}
		if c.m.o.QuotaMaxBytes > 0 && c.hard > c.m.o.QuotaMaxBytes {
			return notPerformed(ReasonInvalidRequest, fmt.Errorf("the binding's quota %d is above the per-binding maximum %d", c.hard, c.m.o.QuotaMaxBytes))
		}
	}
	avail, err := c.m.o.Images.Available(s.Pool)
	if err != nil {
		return notPerformed(ReasonStorageNotReady, err)
	}
	if avail < need && !guard.Off(guard.StorageSpacePrecheck) {
		return notPerformed(ReasonInsufficientSpace, nil)
	}
	return nil
}

// mkStaging creates staging/<vm>.<binding>.<op>, agent-owned, with the
// binding directory's ACL (the VM uid may only search it).
func (c *createRun) mkStaging(ctx context.Context) error {
	sd, err := c.root.OpenDir(dirStaging)
	if err != nil {
		return err
	}
	c.stagingD = sd
	stg, err := sd.Mkdir(c.name, dirMode)
	if err != nil {
		return err
	}
	c.stg = stg
	if err := stg.ApplyACL(fsx.ModelADirACL(c.spec.VMUnixUID)); err != nil {
		return err
	}
	if err := c.m.label(ctx, stg, c.at(""), label.TypeVMDir, c.spec.VMUID, c.spec.VMUnixUID); err != nil {
		return err
	}
	if err := c.m.syncPoint(sd, guard.StorageSyncStagingMkdir); err != nil {
		return err
	}
	if c.m.crashAt("after-staging-mkdir") {
		return errCrashed
	}
	return nil
}

// newFile creates <name>.part in the staging directory: exclusive, base
// mode first (CreateFile).
func (c *createRun) newFile(name, role string) (*stagedFile, error) {
	f, err := c.stg.CreateFile(name+partSuffix, fileMode)
	if err != nil {
		return nil, err
	}
	sf := &stagedFile{name: name, role: role, f: f}
	c.files = append(c.files, sf)
	return sf, nil
}

// at is the location of name in the staging directory ("" for the staging
// directory itself).
func (c *createRun) at(name string) fsx.Location {
	rel := dirStaging + "/" + c.name
	if name != "" {
		rel += "/" + name
	}
	return fsx.Location{Pool: c.spec.Pool, Rel: rel}
}

// seal stamps the file, sets its complete ACL (never fchmod after it) and
// label, fsyncs it at the named durability point and renames it into place.
func (c *createRun) seal(ctx context.Context, sf *stagedFile, g guard.Name) error {
	if err := sf.f.SetXattr(StampXattr, []byte(stampOf(c.spec.BindingID, c.ref.OpID))); err != nil {
		return err
	}
	if err := sf.f.ApplyACL(fileACL(sf.role, c.spec.VMUnixUID)); err != nil {
		return err
	}
	if err := c.m.label(ctx, sf.f, c.at(sf.name+partSuffix), label.TypeVMImage, c.spec.VMUID, c.spec.VMUnixUID); err != nil {
		return err
	}
	if err := c.m.syncPoint(sf.f, g); err != nil {
		return err
	}
	return fsx.Rename(c.stg, sf.name+partSuffix, c.stg, sf.name, fsx.RenameNoReplace)
}

// mkRoot clones (or, without reflinks, sparse-copies) the image into the
// root disk and sizes it.
func (c *createRun) mkRoot(ctx context.Context) error {
	sf, err := c.newFile(ready.RootName, ready.RoleRoot)
	if err != nil {
		return err
	}
	c.clone = ready.CloneReflink
	if err := fsx.Clone(sf.f, c.img.File); err != nil {
		if !errors.Is(err, fsx.ErrCloneUnsupported) {
			return err
		}
		c.clone = ready.CloneCopy
		if _, err := fsx.CopySparse(ctx, sf.f, c.img.File); err != nil {
			return err
		}
	}
	if err := sf.f.Truncate(int64(c.rootSize)); err != nil { // #nosec G115 -- bounded by the pool's size
		return err
	}
	sf.size = c.rootSize
	return c.seal(ctx, sf, guard.StorageSyncDisk)
}

// mkData creates the empty, sparse data disks.
func (c *createRun) mkData(ctx context.Context) error {
	disks := append([]DataDisk(nil), c.spec.DataDisks...)
	sort.Slice(disks, func(i, j int) bool { return disks[i].Name < disks[j].Name })
	for _, d := range disks {
		if err := ctx.Err(); err != nil {
			return err
		}
		sf, err := c.newFile(dataFileName(d.Name), ready.RoleData)
		if err != nil {
			return err
		}
		if err := sf.f.Truncate(int64(d.Size)); err != nil { // #nosec G115 -- bounded by the pool's size
			return err
		}
		sf.size = d.Size
		if err := c.seal(ctx, sf, guard.StorageSyncDataDisk); err != nil {
			return err
		}
	}
	return nil
}

// fileWriter streams into a file at increasing offsets.
type fileWriter struct {
	f   *fsx.File
	off int64
}

func (w *fileWriter) Write(p []byte) (int, error) {
	n, err := w.f.WriteAt(p, w.off)
	w.off += int64(n)
	return n, err
}

// mkSeed streams the seed image from memory into seed.iso, hashing it on the
// way: no plaintext copy of the request exists anywhere else.
func (c *createRun) mkSeed(ctx context.Context) error {
	sf, err := c.newFile(ready.SeedName, ready.RoleSeed)
	if err != nil {
		return err
	}
	h := sha256.New()
	n, err := seed.Write(io.MultiWriter(&fileWriter{f: sf.f}, h), c.spec.seedInput())
	if err != nil {
		return err
	}
	sf.size, sf.sha = uint64(n), hex.EncodeToString(h.Sum(nil)) // #nosec G115 -- n is positive
	return c.seal(ctx, sf, guard.StorageSyncSeed)
}

// syncStaging makes the renames of the files durable.
func (c *createRun) syncStaging(context.Context) error {
	if err := c.m.syncPoint(c.stg, guard.StorageSyncStagingFiles); err != nil {
		return err
	}
	if c.m.crashAt("after-staging-files") {
		return errCrashed
	}
	return nil
}

// identify reads each file's identity on its own fd; a birth time is
// mandatory.
func (c *createRun) identify(context.Context) error {
	stamp := stampOf(c.spec.BindingID, c.ref.OpID)
	for _, sf := range c.files {
		st, err := sf.f.Statx()
		if errors.Is(err, fsx.ErrNoBtime) {
			// Before the publish nothing is visible: the staging is removed.
			return notPerformed(ReasonNoBirthTime, nil)
		}
		if err != nil {
			return err
		}
		sf.id = &pb.StorageFileIdentity{Name: sf.name, Ino: st.Ino, BtimeNs: uint64(st.Btime.UnixNano()), Stamp: stamp, Size: uint64(st.Size)} // #nosec G115 -- positive
	}
	return nil
}

// writeReady writes READY generation 1 as READY.part, fsyncs it, renames it
// and fsyncs the staging directory.
func (c *createRun) writeReady(context.Context) error {
	s := c.spec
	r := &ready.Ready{PoolUUID: c.poolUUID, VM: s.VMUID, Binding: hexID(s.BindingID), VMUnixUID: s.VMUnixUID, Gen: 1,
		OpID: hexID(c.ref.OpID), CreateOp: hexID(c.ref.OpID), Clone: c.clone,
		Image: ready.Image{Digest: "sha256:" + hex.EncodeToString(s.Image.Digest[:]), Format: string(s.Image.Format)}}
	for _, sf := range c.files {
		f := ready.File{Name: sf.name, Role: sf.role, Ino: sf.id.GetIno(), BtimeNS: int64(sf.id.GetBtimeNs()), Stamp: sf.id.GetStamp()} // #nosec G115 -- a birth time fits
		if sf.role == ready.RoleSeed {
			f.Size, f.SHA256 = sf.size, sf.sha
		} else {
			f.SizeMin = sf.size
		}
		r.Files = append(r.Files, f)
	}
	raw, err := ready.Encode(r)
	if err != nil {
		return err
	}
	rd, err := ready.Decode(raw) // the canonical form, files in canonical order
	if err != nil {
		return err
	}
	c.rd = rd
	part, err := c.stg.CreateFile(ready.PartName, fileMode)
	if err != nil {
		return err
	}
	defer func() { _ = part.Close() }()
	if _, err := part.WriteAt(raw, 0); err != nil {
		return err
	}
	if err := c.m.syncPoint(part, guard.StorageSyncReady); err != nil {
		return err
	}
	if err := fsx.Rename(c.stg, ready.PartName, c.stg, ready.FileName, fsx.RenameNoReplace); err != nil {
		return err
	}
	return c.m.syncPoint(c.stg, guard.StorageSyncStagingReady)
}

// staged records the staged identities.
func (c *createRun) staged(ctx context.Context) error {
	op, _ := proto.Clone(c.rec).(*pb.StorageOp)
	op.SubStep = pb.StorageSubStep_STORAGE_SUB_STEP_STAGED
	op.StagedIdentity = nil
	for _, sf := range c.files {
		op.StagedIdentity = append(op.StagedIdentity, sf.id)
	}
	op.Target.SizeBytes = c.rootSize
	var extra func(tx *journal.Tx) error
	if c.quota {
		extra = func(tx *journal.Tx) error { return recordHardTx(tx, c.projectID, c.hard) }
	}
	if err := c.commitWith(ctx, "staged", op, extra); err != nil {
		return err
	}
	if c.m.crashAt("after-staged") {
		return errCrashed
	}
	return nil
}

// markPublishing records the publish in one transaction that first reads
// the owning operation (still executing in a current enrolment) and both
// tombstones; otherwise the staging is discarded.
func (c *createRun) markPublishing(ctx context.Context) error {
	op, _ := proto.Clone(c.rec).(*pb.StorageOp)
	op.SubStep = pb.StorageSubStep_STORAGE_SUB_STEP_PUBLISHING
	if c.m.h.beforePublishing != nil {
		c.m.h.beforePublishing()
	}
	var abort string
	err := c.m.update(ctx, "publishing", func(tx *journal.Tx) error {
		abort = ""
		if !guard.Off(guard.StoragePublishOwnerCheck) {
			ok, err := opstore.OpRunnableTx(tx, c.ref.EnrolmentID, c.ref.OpID)
			if err != nil {
				return err
			}
			if !ok {
				abort = ReasonOpNotRunnable
				return nil
			}
		}
		if !guard.Off(guard.StorageTombstoneRecheck) {
			tomb, err := storage.Tombstoned(tx, c.spec.VMUID, c.spec.BindingID)
			if err != nil {
				return err
			}
			if tomb {
				abort = ReasonBindingTombstoned
				return nil
			}
		}
		return putOpTx(tx, c.ref, op)
	})
	if err != nil {
		return err
	}
	if abort != "" {
		return notPerformed(abort, nil)
	}
	c.rec, c.publishing = op, true
	if c.m.crashAt("after-publishing") {
		return errCrashed
	}
	return nil
}

// fail turns a step failure into the step's result: a fault holds (the pool
// is latched), a failure at or after the publish holds, a failure before it
// discards the staging and is not performed.
func (c *createRun) fail(ctx context.Context, err error) error {
	if errors.Is(err, errCrashed) {
		return err
	}
	var done *settled
	if errors.As(err, &done) {
		return done.err
	}
	var se *Error
	isStep := errors.As(err, &se)
	switch {
	case isFault(err) && !guard.Off(guard.StorageFsyncLatch):
		c.m.recordFault(ctx, c.spec.Pool, c.ref, err)
		return c.hold(ctx, HoldFsyncError, err)
	case isStep && !se.Definite:
		return c.hold(ctx, HoldReason(se.Reason), se.Err)
	case c.publishing:
		return c.hold(ctx, HoldPublishUnverifiable, err)
	}
	reason := ReasonStagingFailed
	switch {
	case isStep:
		reason, err = se.Reason, se.Err
	case ctx.Err() != nil:
		reason = ReasonDeadline
	case isNoSpace(err):
		reason = ReasonInsufficientSpace
	}
	return c.discard(ctx, reason, err)
}

// hold records the step's hold (on a detached context when the step's own
// ended) and returns the in-doubt error.
func (c *createRun) hold(ctx context.Context, reason HoldReason, cause error) error {
	if c.rec == nil {
		return c.holdNoIntent(ctx, reason, cause)
	}
	dctx, cancel := c.m.detached(ctx)
	defer cancel()
	op, _ := proto.Clone(c.rec).(*pb.StorageOp)
	op.SubStep, op.HoldReason = pb.StorageSubStep_STORAGE_SUB_STEP_HOLD, string(reason)
	if err := c.commit(dctx, "hold", op); err != nil {
		return inDoubt(string(reason), errors.Join(cause, err))
	}
	c.m.audit(c.event("binding_held", string(reason)))
	return inDoubt(string(reason), cause)
}

// discard removes the step's staging synchronously and records the step not
// performed. When the removal cannot finish, the step stays at its durable
// sub-step for recovery and the result is in doubt.
func (c *createRun) discard(ctx context.Context, reason string, cause error) error {
	if c.rec == nil {
		return notPerformed(reason, cause)
	}
	dctx, cancel := c.m.detached(ctx)
	defer cancel()
	for _, f := range c.files {
		_ = f.f.Close()
	}
	c.files = nil
	if c.stg != nil {
		_ = c.stg.Close()
		c.stg = nil
	}
	// The create's project id (allocated with its intent) is cleared here
	// and released only in the commit below, after the staging holding its
	// files is removed.
	pid, prec, hasProject, err := c.m.projectOf(dctx, c.spec.VMUID, c.spec.BindingID)
	if err != nil {
		return inDoubt("store", err)
	}
	hasProject = hasProject && ownProject(prec, c.ref)
	if hasProject {
		c.m.clearQuota(dctx, c.root, c.spec.Pool, dirStaging+"/"+c.name, pid, c.event("", ""))
		if guard.Off(guard.StorageProjectReleaseAfterRemoval) {
			if err := c.m.update(dctx, "project-released", func(tx *journal.Tx) error { return storage.ReleaseProject(tx, pid) }); err != nil {
				return inDoubt("store", err)
			}
		}
	}
	if err := c.m.removeStaging(dctx, c.root, c.ref.OpID, []string{c.name}, guard.StorageSyncDiscard); err != nil {
		if isFault(err) {
			c.m.recordFault(dctx, c.spec.Pool, c.ref, err)
			return c.hold(dctx, HoldFsyncError, err)
		}
		return inDoubt("discard", err)
	}
	if c.m.crashAt("before-not-performed") {
		return errCrashed
	}
	op, _ := proto.Clone(c.rec).(*pb.StorageOp)
	op.SubStep, op.HoldReason = pb.StorageSubStep_STORAGE_SUB_STEP_NOT_PERFORMED, reason
	var release func(tx *journal.Tx) error
	if hasProject {
		release = func(tx *journal.Tx) error { return releaseProjectTx(tx, c.spec.VMUID, c.spec.BindingID, true, c.ref) }
	}
	if err := c.commitWith(dctx, "not-performed", op, release); err != nil {
		return inDoubt("store", err)
	}
	c.m.audit(c.event("binding_not_performed", reason))
	return notPerformed(reason, cause)
}

// removeStaging kills the helper leaves of opID (nil: of every operation),
// removes the named staging entries and fsyncs staging/ at the durability
// point g.
func (m *Manager) removeStaging(ctx context.Context, root *fsx.Root, opID []byte, names []string, g guard.Name) error {
	if !guard.Off(guard.StorageHelperKillFirst) {
		if err := m.o.Fence.KillHelpers(ctx, opID); err != nil {
			return fmt.Errorf("kill the operation's helpers: %w", err)
		}
		m.trace("helpers-killed")
	}
	sd, err := root.OpenDir(dirStaging)
	if err != nil {
		return err
	}
	defer func() { _ = sd.Close() }()
	for _, n := range names {
		if err := rmtree(sd, n, 0); err != nil {
			return err
		}
		m.trace("fs:rmtree:" + dirStaging + "/" + n)
	}
	return m.syncPoint(sd, g)
}

// recordFault latches and records an fsync or I/O fault on the pool.
func (m *Manager) recordFault(ctx context.Context, poolName string, ref StepRef, err error) {
	dctx, cancel := m.detached(ctx)
	defer cancel()
	if rerr := m.o.Pools.RecordFault(dctx, poolName, ref.opRef(), err); rerr != nil {
		m.o.Log.Error(rerr, "the pool fault could not be recorded", "pool", poolName)
	}
}

// label sets the VM's MAC label of type t on f, which is at at, when the
// host labels files.
func (m *Manager) label(ctx context.Context, f *fsx.File, at fsx.Location, t label.Type, vm string, uid uint32) error {
	if m.o.LabelFor == nil {
		return nil
	}
	if k, ok := m.o.LabelFor(vm, uid); ok {
		k.Type = t
		return m.o.Labeler.Apply(ctx, f, at, k)
	}
	return nil
}

// bindingFiles is the binding record's file list for a READY record.
func bindingFiles(r *ready.Ready) []*pb.StorageBindingFile {
	out := make([]*pb.StorageBindingFile, 0, len(r.Files))
	for _, f := range r.Files {
		bf := &pb.StorageBindingFile{Name: f.Name, Ino: f.Ino, BtimeNs: uint64(f.BtimeNS), Stamp: f.Stamp, SizeMin: f.SizeMin} // #nosec G115 -- validated positive
		switch f.Role {
		case ready.RoleRoot:
			bf.Role = pb.StorageFileRole_STORAGE_FILE_ROLE_ROOT
		case ready.RoleData:
			bf.Role = pb.StorageFileRole_STORAGE_FILE_ROLE_DATA
		case ready.RoleSeed:
			bf.Role = pb.StorageFileRole_STORAGE_FILE_ROLE_SEED
			bf.SizeMin = f.Size
			bf.SeedSha256, _ = hex.DecodeString(f.SHA256)
		}
		out = append(out, bf)
	}
	return out
}

// publish is the end of a create: the binding directory moves from staging
// to vms/<vm-uid>/<binding> (never replacing anything), both directories are
// fsynced, and the terminal commits with the pool marker bump. The live run
// and recovery's roll-forward share it. The creation of vms/<vm-uid> and the
// rename run under the pool mutex, which a delete's removal of an empty
// vms/<vm-uid> also takes, so that one binding's delete never removes the
// directory under another binding's publish.
type publish struct {
	m    *Manager
	pool string
	root *fsx.Root
	ref  StepRef
	rec  *pb.StorageOp
	vm   string
	b    []byte
	name string
	// recovery is set when the bindings' recovery rolls the publish
	// forward: its terminal bump is then admitted on a recovering pool.
	recovery bool

	files []*pb.StorageBindingFile
}

func (p *publish) run(ctx context.Context, stagingD *fsx.File) error {
	if err := p.m.o.Pools.Locked(p.pool, func() error { return p.place(stagingD) }); err != nil {
		return err
	}
	if p.m.crashAt("after-publish-sync") {
		return errCrashed
	}
	return p.terminal(ctx)
}

// place creates vms/<vm-uid> when needed and renames the staging into it,
// with the directory fsyncs. It runs under the pool mutex and calls nothing
// of the pool layer.
func (p *publish) place(stagingD *fsx.File) error {
	m := p.m
	vms, err := p.root.OpenDir(dirVMs)
	if err != nil {
		return err
	}
	defer func() { _ = vms.Close() }()
	vmd, err := vms.OpenDir(p.vm)
	if notExist(err) {
		vmd, err = vms.Mkdir(p.vm, vmDirMode)
		if errors.Is(err, unix.EEXIST) {
			vmd, err = vms.OpenDir(p.vm)
		} else if err == nil {
			if err := m.syncPoint(vms, guard.StorageSyncVMsMkdir); err != nil {
				_ = vmd.Close()
				return err
			}
		}
	}
	if err != nil {
		return err
	}
	defer func() { _ = vmd.Close() }()
	st, err := vmd.Stat()
	if err != nil {
		return err
	}
	if !st.IsDir() || (int(st.UID) != m.o.AgentUID && !guard.Off(guard.StoragePublishVMDirOwner)) {
		return inDoubt(string(HoldInconsistentStore), errors.New("vms/<vm-uid> is not an agent-owned directory"))
	}
	if m.h.beforePublishRename != nil {
		m.h.beforePublishRename()
	}
	if err := fsx.Rename(stagingD, p.name, vmd, hexID(p.b), fsx.RenameNoReplace); err != nil {
		if errors.Is(err, unix.EEXIST) || errors.Is(err, unix.ENOTEMPTY) {
			return inDoubt(string(HoldInconsistentStore), errors.New("the binding directory exists"))
		}
		return err
	}
	if m.crashAt("after-publish-rename") {
		return errCrashed
	}
	if err := m.syncPoint(vmd, guard.StorageSyncVMPublish); err != nil {
		return err
	}
	return m.syncPoint(stagingD, guard.StorageSyncStagingPublish)
}

// terminal commits the create's done record and the live binding record
// with the marker bump.
func (p *publish) terminal(ctx context.Context) error {
	ref := p.ref
	br := &pb.StorageBinding{Pool: p.pool, CreateOp: &pb.StorageOpRef{EnrolmentId: ref.EnrolmentID, OpId: ref.OpID},
		CreateEnrolment: ref.EnrolmentID, ReadyGen: 1, Files: p.files, State: pb.StorageBindingState_STORAGE_BINDING_STATE_LIVE,
		LastOp: &pb.StorageOpRef{EnrolmentId: ref.EnrolmentID, OpId: ref.OpID}}
	if err := p.m.finishDone(ctx, p.pool, ref, p.rec, p.recovery, func(tx *journal.Tx) error {
		return storage.PutBinding(tx, p.vm, p.b, br)
	}); err != nil {
		return err
	}
	p.m.audit(AuditEvent{Event: "binding_published", Pool: p.pool, VM: p.vm, Binding: hexID(p.b), Op: hexID(ref.OpID)})
	return nil
}

// finishDone commits a binding operation's done terminal with extra records:
// through the pending forward repair when this operation is the one the pool
// marker names, else with a marker bump. A bump that fails holds the
// operation (written by the pool layer) and is in doubt; a pool that refuses
// the bump leaves the operation at its durable sub-step for recovery.
func (m *Manager) finishDone(ctx context.Context, poolName string, ref StepRef, rec *pb.StorageOp, recovery bool, extra func(tx *journal.Tx) error) error {
	return m.finishDoneChecked(ctx, poolName, ref, rec, recovery, nil, extra)
}

// finishDoneChecked is finishDone with check, when set, run first in the
// terminal's transaction (its error aborts it) and before the hold a failed
// bump writes (its error writes no hold; the fault is still recorded).
func (m *Manager) finishDoneChecked(ctx context.Context, poolName string, ref StepRef, rec *pb.StorageOp, recovery bool,
	check, extra func(tx *journal.Tx) error) error {
	op, _ := proto.Clone(rec).(*pb.StorageOp)
	op.SubStep, op.HoldReason = pb.StorageSubStep_STORAGE_SUB_STEP_DONE, ""
	terminal := func(tx *journal.Tx) error {
		if check != nil {
			if err := check(tx); err != nil {
				return err
			}
		}
		if err := putOpTx(tx, ref, op); err != nil {
			return err
		}
		return extra(tx)
	}
	if rr, ok := m.o.Pools.RepairPending(poolName); ok && bytes.Equal(rr.Ref.OpID, ref.OpID) &&
		bytes.Equal(rr.Ref.EnrolmentID, ref.EnrolmentID) && rr.Step == ref.Step {
		if err := m.o.Pools.CommitRepair(ctx, poolName, ref.opRef(), ref.Step, terminal); err != nil {
			return &settled{err: inDoubt("repair", err)}
		}
		m.trace("commit:terminal")
		return nil
	}
	var held string
	hold := func(tx *journal.Tx, reason string) error {
		if check != nil && check(tx) != nil {
			return nil
		}
		h, _ := proto.Clone(rec).(*pb.StorageOp)
		h.SubStep, h.HoldReason = pb.StorageSubStep_STORAGE_SUB_STEP_HOLD, reason
		held = reason
		return putOpTx(tx, ref, h)
	}
	_, err := m.o.Pools.Bump(ctx, poolName, pool.BumpRequest{Ref: ref.opRef(), Step: ref.Step, Terminal: terminal, Hold: hold,
		Recovery: recovery})
	if err != nil {
		if held != "" {
			m.noteHold(poolName)
			return &settled{err: inDoubt(held, err)}
		}
		return &settled{err: inDoubt("terminal", err)}
	}
	m.trace("commit:terminal")
	return nil
}

// settled is a step result that is final: its records are written (or
// deliberately left at a durable sub-step), and nothing more is recorded.
type settled struct{ err error }

func (s *settled) Error() string { return s.err.Error() }

func (s *settled) Unwrap() error { return s.err }
