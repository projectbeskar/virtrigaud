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
	"errors"
	"fmt"
	"slices"

	"golang.org/x/sys/unix"
	"google.golang.org/protobuf/proto"

	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/journal/journalpb"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/fsx"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/ready"
)

// GrowOffline grows a stopped VM's root disk to target bytes: the Reconfigure
// plan's storage-grow step. It is never a shrink and never an offline
// ftruncate under a running VMM.
//
// Under the binding lock it verifies the binding, refuses a target below the
// disk's recorded smallest size (a definite failure), treats a target equal
// to it as done, commits a write-ahead intent, requires positive no-VMM
// evidence (it never kills: a VMM is a definite failure, nothing changed),
// pins the disk (an OFD write lock), extends it with ftruncate only when it
// is below the target, fsyncs it, rewrites READY (generation plus one, the
// new smallest size) through READY.part, and commits the terminal with the
// pool marker bump.
//
// It returns nil when the disk is at the target and READY says so (or the
// grow is done and only the READY rewrite is pending for lack of pool space),
// an error wrapping executor.ErrNotPerformed when nothing was changed, and an
// error wrapping ErrInDoubt when it holds or stopped at a durable sub-step
// that recovery finishes. A re-run with the same ref answers from the step's
// record.
func (m *Manager) GrowOffline(ctx context.Context, ref StepRef, vm string, b []byte, target uint64) error {
	return m.grow(ctx, ref, vm, b, target, false)
}

// RecordOnlineGrow records a grow the VMM made while the VM ran: the step
// that follows the VMM's own resize step. The disk is opened and verified
// (the VMM holds its lock by design, so there is no evidence and no pin), its
// size must already be at the target (else the step holds: the VMM reported
// success), the size is made durable with fsync, READY is rewritten and the
// terminal commits with the pool marker bump. Results are those of
// GrowOffline.
func (m *Manager) RecordOnlineGrow(ctx context.Context, ref StepRef, vm string, b []byte, target uint64) error {
	return m.grow(ctx, ref, vm, b, target, true)
}

// GrowGoal answers Goal for a grow step from the step's storage record: done
// (including a done grow whose READY rewrite is pending) is true; not
// performed is false, a positive observation (nothing reached the disk or
// power loss took it back); a hold, an unfinished record or a read error is an
// error, never false. With no record nothing was done (write-ahead), and the
// goal holds only when the binding's recorded smallest size already is at
// the target.
func (m *Manager) GrowGoal(ctx context.Context, ref StepRef, vm string, b []byte, target uint64) (bool, error) {
	op, ok, err := getOp(ctx, m.o.Journal, ref)
	if err != nil {
		return false, fmt.Errorf("read the grow record: %w", err)
	}
	if !ok {
		br, has, err := m.readBinding(ctx, vm, b)
		if err != nil {
			return false, fmt.Errorf("read the binding: %w", err)
		}
		if !has || target == 0 {
			return false, nil
		}
		min := storeRootSizeMin(br)
		if guard.Off(guard.StorageGrowGoalShrink) {
			return min >= target, nil
		}
		return min == target, nil
	}
	if op.GetKind() != pb.StorageOpKind_STORAGE_OP_KIND_RESIZE && !guard.Off(guard.StorageStepKindMatch) {
		return false, inDoubt(string(HoldInconsistentStore), fmt.Errorf("the step's storage record is a %v", op.GetKind()))
	}
	switch op.GetSubStep() {
	case pb.StorageSubStep_STORAGE_SUB_STEP_DONE:
		return true, nil
	case pb.StorageSubStep_STORAGE_SUB_STEP_NOT_PERFORMED:
		return false, nil
	case pb.StorageSubStep_STORAGE_SUB_STEP_HOLD:
		if guard.Off(guard.StorageGoalHoldError) {
			return false, nil
		}
		return false, inDoubt(op.GetHoldReason(), nil)
	}
	return false, inDoubt("unfinished", fmt.Errorf("grow at sub-step %v", op.GetSubStep()))
}

// storeRootSizeMin is the root disk's recorded smallest size.
func storeRootSizeMin(br *pb.StorageBinding) uint64 {
	for _, f := range br.GetFiles() {
		if f.GetRole() == pb.StorageFileRole_STORAGE_FILE_ROLE_ROOT {
			return f.GetSizeMin()
		}
	}
	return 0
}

// The grow's mode, kept in the intent record's target so that recovery
// resolves an online grow (never extended by the agent) differently from an
// offline one.
const (
	growOffline = "offline"
	growOnline  = "online"
)

// resizeRun is one run (or recovery) of a grow.
type resizeRun struct {
	m      *Manager
	ref    StepRef
	vm     string
	b      []byte
	pool   string
	root   *fsx.Root
	rec    *pb.StorageOp
	target uint64
	online bool
	// frozen is set when recovery resumes the grow of a frozen or retired
	// enrolment: it performs no new pool effect.
	frozen bool
	// recovery is set when the bindings' recovery resumes the grow.
	recovery bool
	// pending is set when the READY rewrite did not fit on the pool.
	pending bool
	// retry is set when a held grow is run again while the agent runs (the
	// maintenance loop, a boot, the resume-grow command): like recovery it
	// never extends the disk, on a ready pool.
	retry bool
}

func (m *Manager) grow(ctx context.Context, ref StepRef, vm string, b []byte, target uint64, online bool) error {
	done, err := m.begin()
	if err != nil {
		return inDoubt("closed", err)
	}
	defer done()
	if !ref.valid() || storage.IsCompensationSubKey(ref.Step) || !vmUIDRE.MatchString(vm) || len(b) != 16 {
		return notPerformed(ReasonInvalidRequest, errors.New("malformed step reference, vm uid or binding id"))
	}
	// A re-run (after a restart the target may be unknown) answers from the
	// step's record first.
	if op, ok, err := getOp(ctx, m.o.Journal, ref); err != nil {
		return inDoubt("store", err)
	} else if ok {
		if op.GetKind() != pb.StorageOpKind_STORAGE_OP_KIND_RESIZE && !guard.Off(guard.StorageStepKindMatch) {
			return inDoubt(string(HoldInconsistentStore), fmt.Errorf("the step's storage record is a %v", op.GetKind()))
		}
		return rerun(op)
	}
	if target == 0 || (target > MaxSize && !guard.Off(guard.StorageSizeCap)) {
		return notPerformed(ReasonInvalidRequest, fmt.Errorf("the grow target is zero or above %d", MaxSize))
	}
	held, err := m.lockBinding(ctx, vm, b)
	if err != nil {
		if ctx.Err() != nil {
			return notPerformed(ReasonDeadline, err)
		}
		return notPerformed(ReasonStorageNotReady, err)
	}
	defer held.Release()
	br, tomb, runnable, err := m.growState(ctx, ref, vm, b)
	switch {
	case err != nil:
		return inDoubt("store", err)
	case !runnable:
		return notPerformed(ReasonOpNotRunnable, nil)
	case br == nil:
		if tomb {
			return notPerformed(ReasonBindingTombstoned, nil)
		}
		return notPerformed(ReasonNoBinding, nil)
	case (br.GetState() != pb.StorageBindingState_STORAGE_BINDING_STATE_LIVE || tomb) && !guard.Off(guard.StorageGrowBindingLive):
		if tomb {
			return notPerformed(ReasonBindingTombstoned, nil)
		}
		return notPerformed(ReasonBindingNotLive, errors.New("binding "+br.GetState().String()))
	}
	if openResize(br, ref) && !guard.Off(guard.StorageGrowOpenResize) {
		return notPerformed(ReasonGrowInDoubt, errors.New("another grow of the binding is unfinished or held"))
	}
	if br.GetPendingReadyRewrite() != nil && !guard.Off(guard.StorageGrowPendingFirst) {
		if br, err = m.completePending(ctx, vm, b, false); err != nil {
			return notPerformed(ReasonPendingReady, err)
		}
		if br == nil || br.GetPendingReadyRewrite() != nil {
			return notPerformed(ReasonPendingReady, errors.New("the earlier READY rewrite is still pending"))
		}
	}
	r := &resizeRun{m: m, ref: ref, vm: vm, b: b, pool: br.GetPool(), target: target, online: online}
	st, ok := m.o.Pools.PoolStatus(r.pool)
	if !ok {
		return notPerformed(ReasonStorageNotReady, nil)
	}
	if r.root, err = m.root(r.pool, false); err != nil {
		return notPerformed(ReasonStorageNotReady, err)
	}
	flags := unix.O_RDWR
	if online {
		flags = unix.O_RDONLY
	}
	in, v := m.inspect(r.root, bindingRel(vm, b), st.PoolUUID, vm, b, br, false, flags)
	defer in.close()
	if !v.Verified {
		return notPerformed(string(v.Hold), errors.New(v.Detail))
	}
	disk := rootOf(in)
	if disk == nil {
		return notPerformed(string(HoldUnverifiable), errors.New("no root disk"))
	}
	sizeMin := storeRootSizeMin(br)
	if target < sizeMin && !guard.Off(guard.StorageGrowShrinkRefused) {
		return notPerformed(ReasonShrinkRefused, nil)
	}
	if !online && target > disk.size {
		if err := r.checkSpace(target - disk.size); err != nil {
			return err
		}
	}
	mode := growOffline
	if online {
		mode = growOnline
	}
	op := &pb.StorageOp{Kind: pb.StorageOpKind_STORAGE_OP_KIND_RESIZE, Pool: r.pool, VmUid: vm, BindingId: b,
		SubStep: pb.StorageSubStep_STORAGE_SUB_STEP_INTENT, Target: &pb.StorageTarget{SizeBytes: target, Format: mode},
		ReadyGenBefore: br.GetReadyGen()}
	if target == sizeMin && disk.size >= target {
		// Already at the target: done, with nothing to change.
		op.SubStep = pb.StorageSubStep_STORAGE_SUB_STEP_DONE
		return r.commitNoop(ctx, in, op)
	}
	in.close()
	if m.h.beforeGrowIntent != nil {
		m.h.beforeGrowIntent()
	}
	notRunnable := false
	err = m.update(ctx, "grow-intent", func(tx *journal.Tx) error {
		if !guard.Off(guard.StorageGrowOwnerCheck) {
			ok, err := opstore.OpRunnableTx(tx, ref.EnrolmentID, ref.OpID)
			if err != nil {
				return err
			}
			if notRunnable = !ok; notRunnable {
				return nil
			}
		}
		if err := putOpTx(tx, ref, op); err != nil {
			return err
		}
		return setOpenResize(tx, vm, b, ref)
	})
	switch {
	case err != nil:
		return inDoubt("store", err)
	case notRunnable:
		return notPerformed(ReasonOpNotRunnable, nil)
	}
	r.rec = op
	if m.crashAt("after-grow-intent") {
		return errCrashed
	}
	return r.resume(ctx)
}

// growState reads, in one transaction, whether the owning operation still
// runs, the binding's record (nil when it has none) and its tombstone.
func (m *Manager) growState(ctx context.Context, ref StepRef, vm string, b []byte) (br *pb.StorageBinding, tomb, runnable bool, err error) {
	err = m.o.Journal.View(ctx, func(tx *journal.Tx) error {
		var err error
		if runnable, err = opstore.OpRunnableTx(tx, ref.EnrolmentID, ref.OpID); err != nil {
			return err
		}
		rec, has, err := storage.GetBinding(tx, vm, b)
		if err != nil {
			return err
		}
		if has {
			br = rec
		}
		tomb, err = storage.Tombstoned(tx, vm, b)
		return err
	})
	return br, tomb, runnable, err
}

// rootOf is the verified root disk of an inspected binding.
func rootOf(in *inspected) *openFile {
	for _, f := range in.files {
		if f.role == ready.RoleRoot {
			return f
		}
	}
	return nil
}

// checkSpace refuses a grow the pool has no room for: the growth plus the
// headroom (a fixed amount and a share of the growth).
func (r *resizeRun) checkSpace(growth uint64) error {
	m := r.m
	need, ok := sumSizes(growth, m.o.HeadroomBytes, growth/100*uint64(m.o.HeadroomPercent)) // #nosec G115 -- a small positive percentage
	if !ok && !guard.Off(guard.StorageSizeOverflow) {
		return notPerformed(ReasonInvalidRequest, errors.New("the grow's space need overflows"))
	}
	avail, err := m.o.Images.Available(r.pool)
	if err != nil {
		return notPerformed(ReasonStorageNotReady, err)
	}
	if avail < need && !guard.Off(guard.StorageSpacePrecheck) {
		return notPerformed(ReasonInsufficientSpace, nil)
	}
	return nil
}

// commitNoop records a grow that has nothing to do (the disk already is at
// the target and READY says so) as done, in one transaction that first reads
// the owning operation again. It changes nothing on the pool, so there is no
// marker bump.
func (r *resizeRun) commitNoop(ctx context.Context, in *inspected, op *pb.StorageOp) error {
	in.close()
	notRunnable := false
	err := r.m.update(ctx, "grow-done", func(tx *journal.Tx) error {
		if !guard.Off(guard.StorageGrowOwnerCheck) {
			ok, err := opstore.OpRunnableTx(tx, r.ref.EnrolmentID, r.ref.OpID)
			if err != nil {
				return err
			}
			if notRunnable = !ok; notRunnable {
				return nil
			}
		}
		return putOpTx(tx, r.ref, op)
	})
	switch {
	case err != nil:
		return inDoubt("store", err)
	case notRunnable:
		return notPerformed(ReasonOpNotRunnable, nil)
	}
	return nil
}

// errRetrySuperseded is the error of a retry's commit whose grow record was
// removed (folded into its binding by the re-enrolment discard), is no
// longer held, or whose enrolment is no longer current: nothing is written.
var errRetrySuperseded = errors.New("binding: the held grow changed under the retry; nothing is written")

// stillHeldTx is the check every commit of a retry runs in its transaction
// (a no-op outside a retry): the grow's record must still exist and be held,
// and its enrolment must still be current. The discard of a frozen
// enrolment removes the record without the binding lock, so a retry must
// never write it back nor change the binding the discard held.
func (r *resizeRun) stillHeldTx(tx *journal.Tx) error {
	if !r.retry || guard.Off(guard.StorageGrowRetryCommitRecheck) {
		return nil
	}
	cur, ok, err := storage.GetOp(tx, r.ref.opRef(), r.ref.Step)
	if err != nil {
		return err
	}
	if !ok || cur.GetSubStep() != pb.StorageSubStep_STORAGE_SUB_STEP_HOLD {
		return errRetrySuperseded
	}
	act, _, ok, err := opstore.ActiveEnrolmentTx(tx)
	if err != nil {
		return err
	}
	if !ok || !bytes.Equal(act, r.ref.EnrolmentID) {
		return errRetrySuperseded
	}
	retired, err := opstore.EnrolmentRetiredTx(tx, r.ref.EnrolmentID)
	if err != nil {
		return err
	}
	if retired {
		return errRetrySuperseded
	}
	return nil
}

func (r *resizeRun) event(name, reason string) AuditEvent {
	return AuditEvent{Event: name, Pool: r.pool, VM: r.vm, Binding: hexID(r.b), Op: hexID(r.ref.OpID), Reason: reason}
}

// hold records the grow's hold and returns the in-doubt error.
func (r *resizeRun) hold(ctx context.Context, reason HoldReason, cause error) error {
	dctx, cancel := r.m.detached(ctx)
	defer cancel()
	op, _ := proto.Clone(r.rec).(*pb.StorageOp)
	op.SubStep, op.HoldReason = pb.StorageSubStep_STORAGE_SUB_STEP_HOLD, string(reason)
	if err := r.m.opCommit(dctx, r.pool, r.ref, "hold", func(tx *journal.Tx) error {
		if err := r.stillHeldTx(tx); err != nil {
			return err
		}
		return putOpTx(tx, r.ref, op)
	}); err != nil {
		return inDoubt(string(reason), errors.Join(cause, err))
	}
	r.rec = op
	r.m.noteHold(r.pool)
	r.m.audit(r.event("binding_held", string(reason)))
	return inDoubt(string(reason), cause)
}

// refuse records the grow as not performed (nothing reached the disk) and
// returns the definite error. A commit that fails leaves the grow at its
// intent for recovery, in doubt.
func (r *resizeRun) refuse(ctx context.Context, reason string, cause error) error {
	dctx, cancel := r.m.detached(ctx)
	defer cancel()
	op, _ := proto.Clone(r.rec).(*pb.StorageOp)
	op.SubStep, op.HoldReason = pb.StorageSubStep_STORAGE_SUB_STEP_NOT_PERFORMED, reason
	if err := r.m.opCommit(dctx, r.pool, r.ref, "grow-not-performed", func(tx *journal.Tx) error {
		if err := r.stillHeldTx(tx); err != nil {
			return err
		}
		if err := putOpTx(tx, r.ref, op); err != nil {
			return err
		}
		return clearOpenResize(tx, r.vm, r.b, r.ref)
	}); err != nil {
		return inDoubt("grow", errors.Join(cause, err))
	}
	r.rec = op
	r.m.audit(r.event("binding_not_performed", reason))
	return notPerformed(reason, cause)
}

// fail turns a failure after the intent into the step's result. A definite
// failure (raised only before anything reached the disk) is recorded; a fault
// or a hold reason holds; any other error leaves the grow at its intent for
// recovery to resolve.
func (r *resizeRun) fail(ctx context.Context, err error) error {
	var done *settled
	var se *Error
	switch {
	case errors.Is(err, errCrashed):
		return err
	case errors.As(err, &done):
		return done.err
	case errors.As(err, &se) && se.Definite:
		return r.refuse(ctx, se.Reason, se.Err)
	case isFault(err) && !guard.Off(guard.StorageFsyncLatch):
		r.m.recordFault(ctx, r.pool, r.ref, err)
		return r.hold(ctx, HoldFsyncError, err)
	case errors.As(err, &se):
		return r.hold(ctx, HoldReason(se.Reason), se.Err)
	}
	return inDoubt("grow", err)
}

// resume runs the grow from its durable state.
func (r *resizeRun) resume(ctx context.Context) error {
	if err := r.steps(ctx); err != nil {
		return r.fail(ctx, err)
	}
	return nil
}

// resumeMode resumes a grow (in recovery or a retry) in the mode its record
// names: offline or online; a record that names neither holds.
func (r *resizeRun) resumeMode(ctx context.Context) error {
	switch mode := r.rec.GetTarget().GetFormat(); {
	case mode == growOnline:
		r.online = true
		return r.resume(ctx)
	case mode == growOffline || guard.Off(guard.StorageGrowModeStrict):
		return r.resume(ctx)
	}
	return r.hold(ctx, HoldInconsistentStore, errors.New("the grow record names no known mode"))
}

// steps is the grow after its intent, live or in recovery. It decides from
// the pool and the store what is left to do: READY already rewritten for
// this operation (roll the terminal forward), the disk at the target (make it
// durable, rewrite READY), or the disk below it (live offline: extend it
// under evidence and a pin; recovery and an online grow never extend it).
func (r *resizeRun) steps(ctx context.Context) error {
	m := r.m
	br, ok, err := m.readBinding(ctx, r.vm, r.b)
	if err != nil {
		return err
	}
	if !ok {
		return r.noBinding(ctx)
	}
	if !guard.Off(guard.StorageGrowRecoverBindingState) {
		var tomb bool
		if err := m.o.Journal.View(ctx, func(tx *journal.Tx) error {
			var err error
			tomb, err = storage.Tombstoned(tx, r.vm, r.b)
			return err
		}); err != nil {
			return err
		}
		switch {
		case tomb:
			// The binding is being deleted: its disk goes with it.
			return notPerformed(ReasonBindingTombstoned, nil)
		case br.GetState() != pb.StorageBindingState_STORAGE_BINDING_STATE_LIVE && (!r.recovery || !onlyReverifyHeld(br)):
			// A binding held only for reverification (its pool's fault was
			// acknowledged) is not in doubt: recovery resolves the grow from
			// READY and the store and never extends the disk; the
			// verification pass then releases the binding.
			return inDoubt(string(HoldInconsistentStore), errors.New("binding "+br.GetState().String()))
		}
	}
	st, ok := m.o.Pools.PoolStatus(r.pool)
	if !ok {
		return inDoubt(string(HoldPoolNotReady), nil)
	}
	rel := bindingRel(r.vm, r.b)
	dir, err := r.root.OpenDir(rel)
	if notExist(err) {
		return inDoubt(string(HoldBindingMissing), nil)
	}
	if err != nil {
		return err
	}
	if err := removeStaleReady(dir); err != nil {
		_ = dir.Close()
		return err
	}
	rd, err := m.readReady(dir)
	_ = dir.Close()
	if err != nil {
		return inDoubt(string(HoldUnverifiable), fmt.Errorf("READY: %w", err))
	}
	before := r.rec.GetReadyGenBefore()
	rewritten := false
	check := br
	switch {
	case br.GetReadyGen() == before && rd.Gen == before+1 && rd.OpID == hexID(r.ref.OpID):
		rewritten = true
		check, _ = proto.Clone(br).(*pb.StorageBinding)
		check.ReadyGen = rd.Gen
	case br.GetReadyGen() == before && rd.Gen == before:
	case !guard.Off(guard.StorageGrowRecoverGen):
		return inDoubt(string(HoldReadyGenMismatch), fmt.Errorf("READY generation %d, store %d, grow from %d", rd.Gen, br.GetReadyGen(), before))
	}
	// Recovery and a retry only finish a grow whose disk reached the target:
	// they never extend it.
	noExtend := r.recovery || (r.retry && !guard.Off(guard.StorageGrowRetryNoExtend))
	flags := unix.O_RDONLY
	if !r.online && !noExtend && !rewritten {
		flags = unix.O_RDWR
	}
	in, v := m.inspect(r.root, rel, st.PoolUUID, r.vm, r.b, check, false, flags)
	defer in.close()
	if !v.Verified {
		return inDoubt(string(v.Hold), errors.New(v.Detail))
	}
	disk := rootOf(in)
	if disk == nil {
		return inDoubt(string(HoldUnverifiable), errors.New("no root disk"))
	}
	if rewritten {
		return r.finish(ctx)
	}
	truncate := !r.online && !noExtend && (disk.size < r.target || guard.Off(guard.StorageGrowNoTruncateDown))
	if disk.size < r.target && !truncate && !guard.Off(guard.StorageGrowRecoverSize) {
		if r.online {
			if !guard.Off(guard.StorageGrowSizeBelowTarget) {
				return inDoubt(string(HoldGrowSizeBelowTarget), fmt.Errorf("the disk is %d bytes, the target %d", disk.size, r.target))
			}
		} else {
			return notPerformed(ReasonGrowReverted, nil)
		}
	}
	// A live offline grow raises the binding's quota before the disk
	// grows. An online grow's limit was raised before the VMM grew the disk
	// (PrepareOnlineGrow); when it still needs raising, the disk is already
	// larger, so a failed raise holds the grow for a retry (the retry and
	// recovery raise it too) instead of ending it not performed.
	quotaFirst := !guard.Off(guard.StorageGrowQuotaFirst)
	onlineHold := r.online && !guard.Off(guard.StorageOnlineGrowQuotaFirst)
	doRaise := !r.frozen && (!noExtend || onlineHold)
	raise := func() error {
		err := r.raiseQuota(ctx, br)
		var se *Error
		if err != nil && onlineHold && errors.As(err, &se) && se.Definite {
			// A refusal no retry clears holds for an operator; any other
			// is retried.
			if permanentQuotaRefusal(se) && !guard.Off(guard.StorageOnlineGrowPermanentHold) {
				return inDoubt(string(HoldQuotaRefused), err)
			}
			return inDoubt(string(HoldQuotaUnavailable), err)
		}
		return err
	}
	if doRaise && quotaFirst {
		if err := raise(); err != nil {
			return err
		}
	}
	if truncate {
		if err := r.extend(ctx, disk); err != nil {
			return err
		}
	}
	if doRaise && !quotaFirst {
		if err := raise(); err != nil {
			return err
		}
	}
	if r.frozen && !guard.Off(guard.StorageGrowFrozenHold) {
		return inDoubt(string(HoldFrozenResize), nil)
	}
	// From here on the disk is at the target: finish on a bounded detached
	// context, since only a roll-forward is safe.
	fctx, cancel := m.detached(ctx)
	defer cancel()
	if err := m.syncPoint(disk.f, guard.StorageSyncGrow); err != nil {
		return err
	}
	if m.crashAt("after-grow-sync") {
		return errCrashed
	}
	if truncate {
		_ = disk.f.Unpin() // released after the fsync of the grown disk; closing it would also release it
	}
	if err := m.rewriteReady(in.dir, in.rd, r.ref.OpID, r.target); err != nil {
		if !noSpaceForReady(err) {
			return err
		}
		r.pending = true
		_ = in.dir.Unlink(ready.PartName, false)
		m.audit(r.event("binding_ready_pending", "no_space"))
	}
	return r.finish(fctx)
}

// extend extends the root disk to the target under no-VMM evidence and a
// pin, taken on the very descriptor that was verified. Every refusal here is
// definite: nothing has changed yet. The truncate and its fsync follow.
func (r *resizeRun) extend(ctx context.Context, disk *openFile) error {
	m := r.m
	evidence := func() error {
		absent, err := m.o.Fence.Absent(ctx, r.vm)
		switch {
		case err != nil && ctx.Err() != nil:
			return notPerformed(ReasonDeadline, err)
		case err != nil:
			return notPerformed(ReasonVMMEvidenceUnknown, err)
		case !absent:
			return notPerformed(ReasonVMMPresent, nil)
		}
		return nil
	}
	if !guard.Off(guard.StorageVMMEvidence) {
		if err := evidence(); err != nil {
			return err
		}
	}
	if !guard.Off(guard.StoragePin) {
		if err := disk.f.Pin(); err != nil {
			if errors.Is(err, fsx.ErrLockBusy) {
				return notPerformed(ReasonVMMPresent, errors.New("the disk is locked"))
			}
			return err
		}
		m.trace("pinned")
	}
	if !guard.Off(guard.StorageVMMEvidence) {
		if err := evidence(); err != nil {
			return err
		}
	}
	if err := disk.f.Truncate(int64(r.target)); err != nil { // #nosec G115 -- the target is at most MaxSize
		if isNoSpace(err) {
			return notPerformed(ReasonInsufficientSpace, err)
		}
		return err
	}
	m.trace("fs:ftruncate:" + ready.RootName)
	if m.crashAt("after-grow-truncate") {
		return errCrashed
	}
	// The pin is released (the file closed) only after the fsync of the
	// grown disk, which steps performs next.
	return nil
}

// noBinding resolves a grow whose binding record is gone (a delete finished
// since): nothing of it remains to grow.
func (r *resizeRun) noBinding(ctx context.Context) error {
	var tomb bool
	if err := r.m.o.Journal.View(ctx, func(tx *journal.Tx) error {
		var err error
		tomb, err = storage.Tombstoned(tx, r.vm, r.b)
		return err
	}); err != nil {
		return err
	}
	if tomb {
		return r.refuse(ctx, ReasonBindingTombstoned, nil)
	}
	return r.refuse(ctx, ReasonNoBinding, nil)
}

// finish commits the grow's terminal: the done record, the binding with the
// grown disk's smallest size and (unless the READY rewrite is pending) the
// new generation, in one transaction with the marker bump.
func (r *resizeRun) finish(ctx context.Context) error {
	m := r.m
	if m.crashAt("after-grow-ready") {
		return errCrashed
	}
	gen := r.rec.GetReadyGenBefore() + 1
	if guard.Off(guard.StorageReadyRewriteGen) {
		gen = r.rec.GetReadyGenBefore()
	}
	target, ref, pending := r.target, r.ref, r.pending
	err := m.finishDoneChecked(ctx, r.pool, ref, r.rec, r.recovery, r.stillHeldTx, func(tx *journal.Tx) error {
		cur, ok, err := storage.GetBinding(tx, r.vm, r.b)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("%w: the binding vanished", storage.ErrInvalidRecord)
		}
		next, _ := proto.Clone(cur).(*pb.StorageBinding)
		for _, f := range next.GetFiles() {
			if f.GetRole() == pb.StorageFileRole_STORAGE_FILE_ROLE_ROOT {
				f.SizeMin = target
			}
		}
		next.LastOp = &pb.StorageOpRef{EnrolmentId: ref.EnrolmentID, OpId: ref.OpID}
		if !guard.Off(guard.StorageGrowMarkerCleared) && sameOpRef(next.GetOpenResize(), ref) {
			next.OpenResize = nil
		}
		if pending && !guard.Off(guard.StorageGrowPendingRecorded) {
			next.PendingReadyRewrite = &pb.StoragePendingReady{Op: next.LastOp, File: ready.RootName, SizeMin: target, Gen: gen}
		} else {
			next.ReadyGen = gen
			next.PendingReadyRewrite = nil
		}
		return storage.PutBinding(tx, r.vm, r.b, next)
	})
	if err != nil {
		return err
	}
	m.audit(r.event("binding_resized", ""))
	return nil
}

// noSpaceForReady reports whether a READY rewrite failed for lack of space:
// ENOSPC or EDQUOT that is not an fsync or I/O fault. A fault (the pool is
// latched) is never a reason to leave the rewrite pending.
func noSpaceForReady(err error) bool {
	if guard.Off(guard.StorageGrowFaultNotPending) {
		return isNoSpace(err)
	}
	return isNoSpace(err) && !isFault(err)
}

// sameOpRef reports whether r names ref's operation.
func sameOpRef(r *pb.StorageOpRef, ref StepRef) bool {
	return r != nil && bytes.Equal(r.GetOpId(), ref.OpID) && bytes.Equal(r.GetEnrolmentId(), ref.EnrolmentID)
}

// openResize reports whether the binding is marked as having a grow, other
// than ref's own, that is unfinished or held: such a grow left the disk and
// READY undecided, so nothing else runs on the binding until recovery
// resolves it (a retryable hold) or an operator does (a hard hold; today a
// fenced Delete). A boot and another grow read the mark; recovery keeps it in
// step with the resize records.
func openResize(br *pb.StorageBinding, ref StepRef) bool {
	m := br.GetOpenResize()
	return m != nil && !sameOpRef(m, ref)
}

// setOpenResize marks the binding as having ref's grow open, in the grow's
// intent transaction.
func setOpenResize(tx *journal.Tx, vm string, b []byte, ref StepRef) error {
	if guard.Off(guard.StorageGrowMarkerSet) {
		return nil
	}
	cur, ok, err := storage.GetBinding(tx, vm, b)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%w: the binding vanished", storage.ErrInvalidRecord)
	}
	next, _ := proto.Clone(cur).(*pb.StorageBinding)
	next.OpenResize = &pb.StorageOpRef{EnrolmentId: ref.EnrolmentID, OpId: ref.OpID}
	return storage.PutBinding(tx, vm, b, next)
}

// clearOpenResize clears the binding's mark when it names ref's grow (a
// binding with no record has none to clear).
func clearOpenResize(tx *journal.Tx, vm string, b []byte, ref StepRef) error {
	if guard.Off(guard.StorageGrowMarkerCleared) {
		return nil
	}
	cur, ok, err := storage.GetBinding(tx, vm, b)
	if err != nil || !ok || !sameOpRef(cur.GetOpenResize(), ref) {
		return err
	}
	next, _ := proto.Clone(cur).(*pb.StorageBinding)
	next.OpenResize = nil
	return storage.PutBinding(tx, vm, b, next)
}

// retryableHold reports whether a held grow's reason is one recovery may
// try again: the hold came from a fault, a pool or a read that may have
// recovered. The other reasons (a generation that fits no case, an
// inconsistent store, a frozen enrolment, an online disk below its target)
// need an operator.
func retryableHold(reason string) bool {
	switch HoldReason(reason) {
	case HoldFsyncError, HoldPoolNotReady, HoldUnverifiable, HoldBindingMissing, HoldQuotaUnavailable:
		return true
	}
	return false
}

// reconcileResizeMarkers repairs the bindings' open-resize marks of the pool
// from its resize records, which win: a binding with an unfinished or held
// resize record is marked with it, one marked for a record that is finished
// or missing is cleared. It runs after recovery resolved the open records.
//
// The scan only finds the bindings whose mark disagrees; the mark each one
// gets is derived again from the resize records under its binding lock, in
// the transaction that writes it, since a grow, a retry or a delete may have
// changed the records since the scan.
func (m *Manager) reconcileResizeMarkers(ctx context.Context, poolName string) error {
	if guard.Off(guard.StorageGrowMarkerReconcile) {
		return nil
	}
	ops, err := m.poolOps(ctx, poolName)
	if err != nil {
		return err
	}
	type key struct{ vm, b string }
	want := map[key]StepRef{}
	for _, o := range ops {
		if o.op.GetKind() == pb.StorageOpKind_STORAGE_OP_KIND_RESIZE && !storage.Terminal(o.op.GetSubStep()) {
			want[key{o.op.GetVmUid(), string(o.op.GetBindingId())}] = o.ref
		}
	}
	type fix struct {
		vm string
		b  []byte
	}
	var fixes []fix
	err = m.o.Journal.View(ctx, func(tx *journal.Tx) error {
		return tx.ForEach(storage.BucketBindings, nil, func(k, v []byte) error {
			br := &pb.StorageBinding{}
			if err := proto.Unmarshal(v, br); err != nil {
				return fmt.Errorf("%w: %w", storage.ErrCorruptRecord, err)
			}
			vm, b, err := storage.ParseBindingKey(k)
			if err != nil || br.GetPool() != poolName {
				return nil //nolint:nilerr // a malformed key is skipped
			}
			if w, ok := want[key{vm, string(b)}]; ok != (br.GetOpenResize() != nil) || (ok && !sameOpRef(br.GetOpenResize(), w)) {
				fixes = append(fixes, fix{vm, b})
			}
			return nil
		})
	})
	if err != nil {
		return fmt.Errorf("read the bindings of pool %q: %w", poolName, err)
	}
	if m.h.beforeMarkerFix != nil {
		m.h.beforeMarkerFix()
	}
	var errs []error
	for _, f := range fixes {
		held, err := m.lockBinding(ctx, f.vm, f.b)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		changed := false
		err = m.update(ctx, "resize-marker", func(tx *journal.Tx) error {
			cur, has, err := storage.GetBinding(tx, f.vm, f.b)
			if err != nil || !has {
				return err
			}
			w, ok := want[key{f.vm, string(f.b)}]
			if !guard.Off(guard.StorageGrowMarkerRederive) {
				if w, ok, err = openResizeTx(tx, poolName, f.vm, f.b, cur.GetOpenResize()); err != nil {
					return err
				}
			}
			if ok == (cur.GetOpenResize() != nil) && (!ok || sameOpRef(cur.GetOpenResize(), w)) {
				return nil // already in step with the records
			}
			next, _ := proto.Clone(cur).(*pb.StorageBinding)
			next.OpenResize = nil
			if ok {
				next.OpenResize = &pb.StorageOpRef{EnrolmentId: w.EnrolmentID, OpId: w.OpID}
			}
			changed = true
			return storage.PutBinding(tx, f.vm, f.b, next)
		})
		held.Release()
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if changed {
			m.audit(AuditEvent{Event: "binding_resize_marker_repaired", Pool: poolName, VM: f.vm, Binding: hexID(f.b)})
		}
	}
	return errors.Join(errs...)
}

// openResizeTx returns, in tx, the unfinished or held resize record of the
// binding on the pool: the one the binding's mark names when it is one of
// them, else the last found.
func openResizeTx(tx *journal.Tx, poolName, vm string, b []byte, mark *pb.StorageOpRef) (StepRef, bool, error) {
	var out StepRef
	found := false
	err := tx.ForEach(storage.BucketOps, nil, func(k, v []byte) error {
		op := &pb.StorageOp{}
		if err := proto.Unmarshal(v, op); err != nil {
			return fmt.Errorf("%w: %w", storage.ErrCorruptRecord, err)
		}
		if op.GetKind() != pb.StorageOpKind_STORAGE_OP_KIND_RESIZE || storage.Terminal(op.GetSubStep()) ||
			op.GetPool() != poolName || op.GetVmUid() != vm || !bytes.Equal(op.GetBindingId(), b) {
			return nil
		}
		ref, sub, err := storage.ParseOpKey(k)
		if err != nil {
			return nil //nolint:nilerr // a malformed key is skipped; compaction reports it
		}
		r := StepRef{EnrolmentID: ref.EnrolmentID, OpID: ref.OpID, Step: sub}
		if found && sameOpRef(mark, out) {
			return nil
		}
		out, found = r, true
		return nil
	})
	return out, found, err
}

// removeStaleReady removes a READY.part a crashed rewrite left in the
// binding directory (garbage: READY itself is only ever replaced by rename).
func removeStaleReady(dir *fsx.File) error {
	if guard.Off(guard.StorageReadyRewriteStalePart) {
		return nil
	}
	if err := dir.Unlink(ready.PartName, false); err != nil && !notExist(err) {
		return fmt.Errorf("remove a stale %s: %w", ready.PartName, err)
	}
	return nil
}

// rewriteReady is the READY rewrite sub-protocol: READY.part exclusively
// (created fresh; a stale one was removed first), written and fsynced, renamed
// over READY, the binding directory fsynced. The new record is rd (the
// record READY holds now) with its generation plus one, op as writer and the
// root disk's smallest size at target. The caller holds the binding lock; the
// terminal commit (or the pending completion) stores the same generation.
func (m *Manager) rewriteReady(dir *fsx.File, rd *ready.Ready, op []byte, target uint64) error {
	next := *rd
	next.Gen = rd.Gen + 1
	if guard.Off(guard.StorageReadyRewriteGen) {
		next.Gen = rd.Gen
	}
	next.OpID = hexID(op)
	next.Files = slices.Clone(rd.Files)
	for i := range next.Files {
		if next.Files[i].Role == ready.RoleRoot {
			next.Files[i].SizeMin = max(next.Files[i].SizeMin, target)
		}
	}
	raw, err := ready.Encode(&next)
	if err != nil {
		return fmt.Errorf("encode READY: %w", err)
	}
	part, err := dir.CreateFile(ready.PartName, fileMode)
	if err != nil {
		return err
	}
	defer func() { _ = part.Close() }()
	if m.h.readyWriteErr != nil {
		if err := m.h.readyWriteErr(); err != nil {
			return err
		}
	}
	if _, err := part.WriteAt(raw, 0); err != nil {
		return err
	}
	if err := m.syncPoint(part, guard.StorageSyncReadyRewritePart); err != nil {
		return err
	}
	if m.crashAt("after-ready-part") {
		return errCrashed
	}
	if err := fsx.Rename(dir, ready.PartName, dir, ready.FileName, fsx.RenameReplace); err != nil {
		return err
	}
	if m.crashAt("after-ready-rename") {
		return errCrashed
	}
	return m.syncPoint(dir, guard.StorageSyncReadyRewriteDir)
}

// completePending completes the binding's pending READY rewrite, under the
// binding lock the caller holds, and returns the binding's record as it is
// afterwards (nil when it has none). The rewrite is bookkeeping for a grow
// whose size is already durable and recorded: READY (generation plus one,
// the grown size) is rewritten through READY.part, or found already
// rewritten by an interrupted completion, and one commit stores the new
// generation and clears the mark. It makes no marker bump (the grow's own
// terminal did). A READY whose generation fits neither case, or a disk
// below the recorded size, holds the binding (state held). A rewrite that
// does not fit on the pool again leaves the mark for the next attempt.
func (m *Manager) completePending(ctx context.Context, vm string, b []byte, recovery bool) (*pb.StorageBinding, error) {
	br, ok, err := m.readBinding(ctx, vm, b)
	if err != nil || !ok {
		return nil, err
	}
	p := br.GetPendingReadyRewrite()
	if p == nil || br.GetState() != pb.StorageBindingState_STORAGE_BINDING_STATE_LIVE {
		return br, nil
	}
	st, ok := m.o.Pools.PoolStatus(br.GetPool())
	if !ok {
		return br, errors.New("the binding's pool is unknown")
	}
	root, err := m.root(br.GetPool(), recovery)
	if err != nil {
		return br, err
	}
	rel := bindingRel(vm, b)
	dir, err := root.OpenDir(rel)
	if err != nil {
		return br, err
	}
	if err := removeStaleReady(dir); err != nil {
		_ = dir.Close()
		return br, err
	}
	rd, err := m.readReady(dir)
	_ = dir.Close()
	if err != nil {
		return br, fmt.Errorf("READY: %w", err)
	}
	writer := hexID(p.GetOp().GetOpId())
	rewritten := false
	check := br
	switch {
	case p.GetGen() == br.GetReadyGen()+1 && rd.Gen == p.GetGen() && rd.OpID == writer:
		rewritten = true
		check, _ = proto.Clone(br).(*pb.StorageBinding)
		check.ReadyGen = rd.Gen
	case p.GetGen() == br.GetReadyGen()+1 && rd.Gen == br.GetReadyGen():
	default:
		return m.holdBinding(ctx, vm, b, br, HoldReadyGenMismatch)
	}
	in, v := m.inspect(root, rel, st.PoolUUID, vm, b, check, false, unix.O_RDONLY)
	defer in.close()
	// Only definite evidence holds the binding for good: a disk below the
	// size the grow recorded, on a file whose identity verified. Any other
	// failure to verify (a transient read, say) leaves the rewrite pending
	// to be retried.
	if !v.Verified && !guard.Off(guard.StorageGrowPendingHoldDefinite) {
		return br, fmt.Errorf("the binding does not verify: %s: %s", v.Hold, v.Detail)
	}
	disk := rootOf(in)
	if disk == nil {
		return br, errors.New("the binding has no root disk")
	}
	if disk.size < p.GetSizeMin() && !guard.Off(guard.StorageGrowPendingSize) {
		return m.holdBinding(ctx, vm, b, br, HoldUnverifiable)
	}
	if !rewritten {
		if err := m.rewriteReady(in.dir, in.rd, p.GetOp().GetOpId(), p.GetSizeMin()); err != nil {
			_ = in.dir.Unlink(ready.PartName, false)
			if !noSpaceForReady(err) && isFault(err) {
				m.recordFault(ctx, br.GetPool(), StepRef{EnrolmentID: p.GetOp().GetEnrolmentId(), OpID: p.GetOp().GetOpId()}, err)
			}
			return br, err
		}
	}
	var out *pb.StorageBinding
	err = m.update(ctx, "ready-pending-done", func(tx *journal.Tx) error {
		cur, ok, err := storage.GetBinding(tx, vm, b)
		if err != nil || !ok {
			return err
		}
		if !bytes.Equal(cur.GetPendingReadyRewrite().GetOp().GetOpId(), p.GetOp().GetOpId()) {
			out = cur
			return nil
		}
		next, _ := proto.Clone(cur).(*pb.StorageBinding)
		next.ReadyGen, next.PendingReadyRewrite = p.GetGen(), nil
		out = next
		return storage.PutBinding(tx, vm, b, next)
	})
	if err != nil {
		return br, err
	}
	m.audit(AuditEvent{Event: "binding_ready_completed", Pool: br.GetPool(), VM: vm, Binding: hexID(b), Op: hexID(p.GetOp().GetOpId())})
	return out, nil
}

// holdBinding marks the binding held (an operation in doubt) with the
// reason, and returns the held record. Nothing on the pool is changed.
func (m *Manager) holdBinding(ctx context.Context, vm string, b []byte, br *pb.StorageBinding, reason HoldReason) (*pb.StorageBinding, error) {
	next, _ := proto.Clone(br).(*pb.StorageBinding)
	next.State = pb.StorageBindingState_STORAGE_BINDING_STATE_HELD
	next.Hold = &pb.StorageHold{OpRef: br.GetPendingReadyRewrite().GetOp(), Reason: string(reason)}
	if err := m.update(ctx, "binding-hold", func(tx *journal.Tx) error { return storage.PutBinding(tx, vm, b, next) }); err != nil {
		return br, err
	}
	m.audit(AuditEvent{Event: "binding_held", Pool: br.GetPool(), VM: vm, Binding: hexID(b), Reason: string(reason)})
	return next, nil
}
