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
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/journal/journalpb"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/pool"
)

// heldByFault grows s with an EIO at the durability point g: the grow is
// held for fsync_error (retryable), the pool latched and not ready. It
// returns the grow's step reference.
func (x *bx) heldByFault(s *BindingSpec, g guard.Name) StepRef {
	x.t.Helper()
	x.h.failSync = map[guard.Name]error{g: errors.New("EIO")}
	x.open()
	ref, err := x.grow(s, growTarget)
	require.ErrorIs(x.t, err, ErrInDoubt)
	require.Equal(x.t, string(HoldFsyncError), ReasonOf(err))
	require.NotNil(x.t, x.mustBinding(s).GetOpenResize())
	return ref
}

// clearFault clears what held the grow while the manager keeps running: the
// injected fault no longer fires, and the pool is ready again with a fresh
// latch (as after an operator acknowledged it).
func (x *bx) clearFault() {
	x.t.Helper()
	for g := range x.h.failSync {
		delete(x.h.failSync, g) // the running manager shares the map
	}
	x.pools.Reopen()
	x.pools.SetState(true, false)
}

// putOp writes a storage operation record directly.
func (x *bx) putOp(ref StepRef, op *pb.StorageOp) {
	x.t.Helper()
	_, err := x.j.Update(context.Background(), func(tx *journal.Tx) error { return storage.PutOp(tx, ref.opRef(), ref.Step, op) })
	require.NoError(x.t, err)
}

// requireGrown asserts that the grow of s to growTarget is done and that
// the binding is free and verified.
func (x *bx) requireGrown(s *BindingSpec, ref StepRef) {
	x.t.Helper()
	op, _ := x.op(ref)
	require.Equal(x.t, pb.StorageSubStep_STORAGE_SUB_STEP_DONE, op.GetSubStep(), op.GetHoldReason())
	br := x.mustBinding(s)
	assert.Nil(x.t, br.GetOpenResize())
	assert.Equal(x.t, uint64(2), br.GetReadyGen())
	assert.Equal(x.t, uint64(2), x.readyOf(s).Gen)
	assert.Equal(x.t, uint64(growTarget), rootMin(x.readyOf(s)))
	x.requireVerified(s)
}

// A grow held for a retryable reason is run again while the agent runs,
// once its cause has cleared and with no restart: by the maintenance pass,
// by a boot of the binding (which then succeeds), and by the resume-grow
// command. Until the pool is ready again, nothing is run and resume-grow is
// refused with the pool's reason (guard storage-live-root-ready-only).
func TestGrowRetryableHoldIsRetriedWhileRunning(t *testing.T) {
	for _, g := range []guard.Name{guard.StorageSyncGrow, guard.StorageSyncReadyRewritePart, guard.StorageSyncReadyRewriteDir} {
		t.Run(string(g)+"/maintenance", func(t *testing.T) {
			x := newBx(t)
			s := x.spec(4096)
			x.mustCreate(s)
			ref := x.heldByFault(s, g)

			res, err := x.m.RetryHeldGrows(context.Background(), testPool, DefaultGrowRetryBatch)
			require.NoError(t, err)
			assert.Equal(t, GrowRetryResult{}, res, "nothing runs on a pool that is not ready")
			op, _ := x.op(ref)
			assert.Equal(t, pb.StorageSubStep_STORAGE_SUB_STEP_HOLD, op.GetSubStep())
			_, _, err = x.m.ResumeGrow(context.Background(), s.VMUID, s.BindingID)
			var re *pool.RefusedError
			require.ErrorAs(t, err, &re)
			assert.Equal(t, pool.ReasonFsyncFault, re.Reason, "refused with the pool's reason")

			x.clearFault()
			res, err = x.m.RetryHeldGrows(context.Background(), testPool, DefaultGrowRetryBatch)
			require.NoError(t, err)
			assert.Equal(t, GrowRetryResult{Tried: 1, Resolved: 1}, res)
			x.requireGrown(s, ref)
			assert.True(t, x.hasAudit("binding_grow_retried", retryByMaintenance))
			assert.False(t, x.bootRefusedByGrow(s), "the VM boots")
		})
		t.Run(string(g)+"/boot", func(t *testing.T) {
			x := newBx(t)
			s := x.spec(4096)
			x.mustCreate(s)
			ref := x.heldByFault(s, g)
			assert.Equal(t, string(HoldPoolNotReady), x.bootRefusal(s), "the cause has not cleared yet: the pool is not ready")
			x.clearFault()
			assert.Equal(t, string(HoldUnverifiable), x.bootRefusalAs(s, testUID+1), "a boot for another VM uid runs nothing")
			op, _ := x.op(ref)
			require.Equal(t, pb.StorageSubStep_STORAGE_SUB_STEP_HOLD, op.GetSubStep())
			h, err := x.m.Boot(context.Background(), s.VMUID, s.BindingID, testUID)
			require.NoError(t, err, "the boot runs the held grow again under its lock")
			h.Abort()
			x.requireGrown(s, ref)
			assert.True(t, x.hasAudit("binding_grow_retried", retryByBoot))
		})
		t.Run(string(g)+"/resume-grow", func(t *testing.T) {
			x := newBx(t)
			s := x.spec(4096)
			x.mustCreate(s)
			ref := x.heldByFault(s, g)
			x.clearFault()
			p, detail, err := x.m.ResumeGrow(context.Background(), s.VMUID, s.BindingID)
			require.NoError(t, err)
			assert.Equal(t, testPool, p)
			assert.Equal(t, "the grow is done", detail)
			x.requireGrown(s, ref)
			assert.True(t, x.hasAudit("binding_grow_retried", retryByOperator))
			_, _, err = x.m.ResumeGrow(context.Background(), s.VMUID, s.BindingID)
			var re *pool.RefusedError
			require.ErrorAs(t, err, &re)
			assert.Equal(t, pool.ReasonGrowNotHeld, re.Reason, "nothing is held any more")
		})
	}
}

// A retry whose cause is still there holds the grow again, with no change
// to the disk or READY, and the maintenance pass reports it so that it backs
// off.
func TestGrowRetryHeldAgain(t *testing.T) {
	x := newBx(t)
	s := x.spec(4096)
	x.mustCreate(s)
	ref := x.heldByFault(s, guard.StorageSyncReadyRewritePart)
	x.pools.Reopen() // the pool is ready again, but the fault still fires
	x.pools.SetState(true, false)
	res, err := x.m.RetryHeldGrows(context.Background(), testPool, DefaultGrowRetryBatch)
	require.NoError(t, err)
	assert.Equal(t, GrowRetryResult{Tried: 1}, res)
	op, _ := x.op(ref)
	assert.Equal(t, pb.StorageSubStep_STORAGE_SUB_STEP_HOLD, op.GetSubStep())
	assert.Equal(t, string(HoldFsyncError), op.GetHoldReason())
	assert.Equal(t, uint64(1), x.readyOf(s).Gen)
	assert.NotNil(t, x.mustBinding(s).GetOpenResize())

	x.pools.Reopen()
	x.pools.SetState(true, false)
	_, _, err = x.m.ResumeGrow(context.Background(), s.VMUID, s.BindingID)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "held again")
	assert.Contains(t, err.Error(), "EIO", "the error the attempt ended with, not only the hold reason")
}

// A hard hold is never reopened while the agent runs, even when its cause
// went away: not by the maintenance pass, not by a boot, and resume-grow
// refuses it, saying that only a fenced Delete resolves it (guard
// storage-grow-retry-hard-refused).
func TestGrowHardHoldNotRetriedWhileRunning(t *testing.T) {
	x := newBx(t)
	s := x.spec(4096)
	x.mustCreate(s)
	ref := x.crashGrow(s, "after-grow-sync", growTarget, false)
	live := proto2(x.mustBinding(s))
	held := proto2(live)
	held.State = pb.StorageBindingState_STORAGE_BINDING_STATE_HELD
	x.putBinding(s, held)
	x.restart()
	op, _ := x.op(ref)
	require.Equal(t, string(HoldInconsistentStore), op.GetHoldReason())
	x.putBinding(s, live) // the cause went away; the hold is hard all the same

	res, err := x.m.RetryHeldGrows(context.Background(), testPool, DefaultGrowRetryBatch)
	require.NoError(t, err)
	assert.Equal(t, GrowRetryResult{}, res)
	assert.True(t, x.bootRefusedByGrow(s))
	_, _, err = x.m.ResumeGrow(context.Background(), s.VMUID, s.BindingID)
	var re *pool.RefusedError
	require.ErrorAs(t, err, &re)
	assert.Equal(t, pool.ReasonGrowHardHold, re.Reason)
	assert.Contains(t, re.Detail, string(HoldInconsistentStore))
	assert.Contains(t, re.Detail, "fenced Delete")

	op, _ = x.op(ref)
	assert.Equal(t, pb.StorageSubStep_STORAGE_SUB_STEP_HOLD, op.GetSubStep())
	assert.Equal(t, string(HoldInconsistentStore), op.GetHoldReason())
	assert.Equal(t, uint64(1), x.readyOf(s).Gen, "no READY rewrite")
	assert.NotNil(t, x.mustBinding(s).GetOpenResize())

	_, _, err = x.m.ResumeGrow(context.Background(), "vm-none", rid())
	require.ErrorAs(t, err, &re)
	assert.Equal(t, pool.ReasonGrowNotHeld, re.Reason)
	_, _, err = x.m.ResumeGrow(context.Background(), "VM/../x", rid())
	require.ErrorAs(t, err, &re)
	assert.Equal(t, pool.ReasonRefused, re.Reason)
}

// The maintenance pass reads each held grow's record again under its
// binding lock: a grow that became a hard hold between the list and the
// lock is left alone (guard storage-grow-retry-recheck).
func TestGrowRetryRechecksUnderTheLock(t *testing.T) {
	x := newBx(t)
	s := x.spec(4096)
	x.mustCreate(s)
	ref := x.heldByFault(s, guard.StorageSyncReadyRewritePart)
	x.clearFault()
	var once sync.Once
	x.m.h.beforeRetryLock = func(StepRef) {
		once.Do(func() {
			op, _ := x.op(ref)
			op.HoldReason = string(HoldInconsistentStore)
			x.putOp(ref, op)
		})
	}
	res, err := x.m.RetryHeldGrows(context.Background(), testPool, DefaultGrowRetryBatch)
	require.NoError(t, err)
	assert.Equal(t, 0, res.Tried)
	op, _ := x.op(ref)
	assert.Equal(t, pb.StorageSubStep_STORAGE_SUB_STEP_HOLD, op.GetSubStep())
	assert.Equal(t, string(HoldInconsistentStore), op.GetHoldReason())
	assert.Equal(t, uint64(1), x.readyOf(s).Gen)
}

// A retry never extends the disk: a held grow whose disk is below the
// target (an extension lost) is recorded not performed and the disk is left
// as it is (guard storage-grow-retry-no-extend).
func TestGrowRetryNeverExtends(t *testing.T) {
	x := newBx(t)
	s := x.spec(4096)
	x.mustCreate(s)
	ref := x.heldByFault(s, guard.StorageSyncGrow)
	x.clearFault()
	x.setDisk(s, 8192)
	res, err := x.m.RetryHeldGrows(context.Background(), testPool, DefaultGrowRetryBatch)
	require.NoError(t, err)
	assert.Equal(t, GrowRetryResult{Tried: 1, Resolved: 1}, res)
	op, _ := x.op(ref)
	assert.Equal(t, pb.StorageSubStep_STORAGE_SUB_STEP_NOT_PERFORMED, op.GetSubStep())
	assert.Equal(t, ReasonGrowReverted, op.GetHoldReason())
	assert.Equal(t, int64(8192), x.diskSize(s), "never extended by a retry")
	assert.Nil(t, x.mustBinding(s).GetOpenResize(), "the binding is free")
	assert.Equal(t, uint64(1), x.readyOf(s).Gen)
}

// A pass runs at most its batch, oldest record first; a grow held again goes
// to the back, so the next pass reaches the others.
func TestGrowRetryBatchIsBounded(t *testing.T) {
	x := newBx(t)
	a, b := x.spec(4096), x.spec(4096)
	x.mustCreate(a)
	x.mustCreate(b)
	x.h.failSync = map[guard.Name]error{guard.StorageSyncReadyRewritePart: errors.New("EIO")}
	x.open()
	refA, err := x.grow(a, growTarget)
	require.ErrorIs(t, err, ErrInDoubt)
	x.pools.Reopen()
	x.pools.SetState(true, false)
	refB, err := x.grow(b, growTarget)
	require.ErrorIs(t, err, ErrInDoubt)

	x.pools.Reopen() // the fault still fires: the first pass holds a again
	x.pools.SetState(true, false)
	res, err := x.m.RetryHeldGrows(context.Background(), testPool, 1)
	require.NoError(t, err)
	assert.Equal(t, GrowRetryResult{Tried: 1, More: true}, res)
	x.clearFault()
	res, err = x.m.RetryHeldGrows(context.Background(), testPool, 1)
	require.NoError(t, err)
	assert.Equal(t, GrowRetryResult{Tried: 1, Resolved: 1, More: true}, res)
	x.requireGrown(b, refB)
	opA, _ := x.op(refA)
	assert.Equal(t, pb.StorageSubStep_STORAGE_SUB_STEP_HOLD, opA.GetSubStep(), "a went to the back")
	res, err = x.m.RetryHeldGrows(context.Background(), testPool, 1)
	require.NoError(t, err)
	assert.Equal(t, GrowRetryResult{Tried: 1, Resolved: 1}, res)
	x.requireGrown(a, refA)
}

// The open-resize mark repair derives the mark again under the binding
// lock: a held record that a retry finished between the scan and the fix
// does not leave a stale mark behind (guard storage-grow-marker-rederive).
func TestGrowMarkerRepairRederivesUnderTheLock(t *testing.T) {
	x := newBx(t)
	s := x.spec(4096)
	x.mustCreate(s)
	href := x.crashGrow(s, "after-grow-intent", growTarget, false)
	br := proto2(x.mustBinding(s))
	br.ReadyGen = 5
	x.putBinding(s, br)
	x.restart() // held, hard
	br = proto2(x.mustBinding(s))
	br.OpenResize = nil
	x.putBinding(s, br)
	x.resetEvents()

	var once sync.Once
	x.h.beforeMarkerFix = func() {
		once.Do(func() {
			// Between the scan (which saw the held record) and the fix, the
			// record is finished.
			op, _ := x.op(href)
			op.SubStep, op.HoldReason = pb.StorageSubStep_STORAGE_SUB_STEP_NOT_PERFORMED, ReasonGrowReverted
			x.putOp(href, op)
		})
	}
	x.restart()
	assert.Nil(t, x.mustBinding(s).GetOpenResize(), "no mark for a finished record")
	assert.False(t, x.hasAudit("binding_resize_marker_repaired", ""), "nothing to repair once derived again")
}

// A maintenance pass does not wait for a busy binding beyond its bound: the
// grow is left for a later pass, and the others still run.
func TestGrowRetrySkipsABusyBinding(t *testing.T) {
	x := newBx(t)
	s := x.spec(4096)
	x.mustCreate(s)
	ref := x.heldByFault(s, guard.StorageSyncReadyRewritePart)
	x.clearFault()
	x.m.h.retryLockWait = 50 * time.Millisecond
	held, err := x.m.lockBinding(context.Background(), s.VMUID, s.BindingID)
	require.NoError(t, err)
	res, err := x.m.RetryHeldGrows(context.Background(), testPool, DefaultGrowRetryBatch)
	require.NoError(t, err)
	assert.Equal(t, GrowRetryResult{More: true}, res)
	held.Release()
	res, err = x.m.RetryHeldGrows(context.Background(), testPool, DefaultGrowRetryBatch)
	require.NoError(t, err)
	assert.Equal(t, GrowRetryResult{Tried: 1, Resolved: 1}, res)
	x.requireGrown(s, ref)
}

// frozenHeld returns a grow of s held for a retryable reason whose cause has
// cleared, moved to an enrolment that is not current (frozen), with the
// binding's mark naming it.
func (x *bx) frozenHeld(s *BindingSpec) StepRef {
	x.t.Helper()
	ref := x.moveToFrozen(x.heldByFault(s, guard.StorageSyncGrow))
	x.clearFault()
	br := proto2(x.mustBinding(s))
	br.OpenResize = &pb.StorageOpRef{EnrolmentId: ref.EnrolmentID, OpId: ref.OpID}
	x.putBinding(s, br)
	return ref
}

// A grow of a frozen or retired enrolment is never run again while the agent
// runs: the maintenance pass skips it, a boot stays refused and resume-grow
// refuses it (GROW_ENROLMENT_FROZEN); it is left to the re-enrolment discard
// and a fenced Delete (guard storage-grow-retry-current-enrolment).
func TestGrowRetrySkipsAFrozenEnrolment(t *testing.T) {
	x := newBx(t)
	s := x.spec(4096)
	x.mustCreate(s)
	ref := x.frozenHeld(s)
	x.resetEvents()

	res, err := x.m.RetryHeldGrows(context.Background(), testPool, DefaultGrowRetryBatch)
	require.NoError(t, err)
	assert.Equal(t, GrowRetryResult{}, res)
	assert.Equal(t, ReasonGrowInDoubt, x.bootRefusal(s))
	_, _, err = x.m.ResumeGrow(context.Background(), s.VMUID, s.BindingID)
	var re *pool.RefusedError
	require.ErrorAs(t, err, &re)
	assert.Equal(t, pool.ReasonGrowEnrolmentFrozen, re.Reason)
	assert.Contains(t, re.Detail, "fenced Delete")

	op, _ := x.op(ref)
	assert.Equal(t, pb.StorageSubStep_STORAGE_SUB_STEP_HOLD, op.GetSubStep())
	assert.Equal(t, string(HoldFsyncError), op.GetHoldReason())
	assert.False(t, x.hasAudit("binding_grow_retried", ""), "nothing was run")
	assert.Equal(t, uint64(1), x.readyOf(s).Gen)
}

// fold runs the re-enrolment discard's fold of the harness's enrolment, as
// a ConfirmFreeze would at runtime: it takes no binding lock.
func (x *bx) fold() {
	x.t.Helper()
	require.NoError(x.t, storage.BeforeDiscard(func() *journal.Store { return x.j }, storage.FoldOptions{})(context.Background(), x.enrol))
}

// A discard fold that removes a held grow's record while a retry runs it
// wins: the retry writes nothing back, neither the record nor a change to
// the binding the fold held (guard storage-grow-retry-commit-recheck).
func TestGrowRetryLosesToAFold(t *testing.T) {
	for _, via := range []string{retryByMaintenance, retryByOperator} {
		t.Run(via, func(t *testing.T) {
			x := newBx(t)
			s := x.spec(4096)
			x.mustCreate(s)
			ref := x.heldByFault(s, guard.StorageSyncReadyRewritePart)
			x.clearFault()
			var once sync.Once
			x.m.h.afterRetryChecks = func(StepRef) { once.Do(x.fold) }
			if via == retryByMaintenance {
				res, err := x.m.RetryHeldGrows(context.Background(), testPool, DefaultGrowRetryBatch)
				require.NoError(t, err)
				assert.Equal(t, 0, res.Tried)
			} else {
				_, _, err := x.m.ResumeGrow(context.Background(), s.VMUID, s.BindingID)
				var re *pool.RefusedError
				require.ErrorAs(t, err, &re)
				assert.Equal(t, pool.ReasonGrowEnrolmentFrozen, re.Reason)
			}
			_, ok := x.op(ref)
			assert.False(t, ok, "the folded record is not written back")
			br := x.mustBinding(s)
			assert.Equal(t, pb.StorageBindingState_STORAGE_BINDING_STATE_HELD, br.GetState(), "the fold's hold stands")
			assert.Equal(t, string(HoldFsyncError), br.GetHold().GetReason())
			assert.Equal(t, uint64(1), br.GetReadyGen())
		})
	}
}

// resume-grow waits for the binding's lock only for a bounded time and then
// refuses (GROW_BINDING_BUSY), so that the operator can try again.
func TestResumeGrowBusyBinding(t *testing.T) {
	x := newBx(t)
	s := x.spec(4096)
	x.mustCreate(s)
	ref := x.heldByFault(s, guard.StorageSyncReadyRewritePart)
	x.clearFault()
	x.m.h.retryLockWait = 50 * time.Millisecond
	held, err := x.m.lockBinding(context.Background(), s.VMUID, s.BindingID)
	require.NoError(t, err)
	_, _, err = x.m.ResumeGrow(context.Background(), s.VMUID, s.BindingID)
	held.Release()
	var re *pool.RefusedError
	require.ErrorAs(t, err, &re)
	assert.Equal(t, pool.ReasonGrowBindingBusy, re.Reason)
	assert.Contains(t, re.Detail, "try again")
	op, _ := x.op(ref)
	assert.Equal(t, pb.StorageSubStep_STORAGE_SUB_STEP_HOLD, op.GetSubStep())
}

// Every held grow gets a turn: an attempt that leaves the record unchanged
// (a busy binding) sends the grow to the back all the same.
func TestGrowRetryEveryGrowGetsATurn(t *testing.T) {
	x := newBx(t)
	a, b := x.spec(4096), x.spec(4096)
	x.mustCreate(a)
	x.mustCreate(b)
	x.h.failSync = map[guard.Name]error{guard.StorageSyncReadyRewritePart: errors.New("EIO")}
	x.open()
	refA, err := x.grow(a, growTarget)
	require.ErrorIs(t, err, ErrInDoubt)
	x.pools.Reopen()
	x.pools.SetState(true, false)
	refB, err := x.grow(b, growTarget)
	require.ErrorIs(t, err, ErrInDoubt)
	x.clearFault()
	x.m.h.retryLockWait = 50 * time.Millisecond

	held, err := x.m.lockBinding(context.Background(), a.VMUID, a.BindingID)
	require.NoError(t, err)
	res, err := x.m.RetryHeldGrows(context.Background(), testPool, 1)
	held.Release()
	require.NoError(t, err)
	assert.Equal(t, GrowRetryResult{More: true}, res, "a is busy")
	res, err = x.m.RetryHeldGrows(context.Background(), testPool, 1)
	require.NoError(t, err)
	assert.Equal(t, GrowRetryResult{Tried: 1, Resolved: 1, More: true}, res)
	x.requireGrown(b, refB)
	opA, _ := x.op(refA)
	assert.Equal(t, pb.StorageSubStep_STORAGE_SUB_STEP_HOLD, opA.GetSubStep(), "b had its turn before a again")
}

// A pass that found no retryable held grow skips the scan until a grow hold
// is written on the pool; the hold makes the next pass scan again.
func TestGrowRetryScansAgainAfterAHold(t *testing.T) {
	x := newBx(t)
	s := x.spec(4096)
	x.mustCreate(s)
	res, err := x.m.RetryHeldGrows(context.Background(), testPool, DefaultGrowRetryBatch)
	require.NoError(t, err)
	assert.Equal(t, GrowRetryResult{}, res)
	q, _ := x.m.quiet(testPool)
	assert.True(t, q, "nothing held: the next pass skips the scan")
	ref := x.heldByFault(s, guard.StorageSyncReadyRewritePart)
	x.clearFault()
	res, err = x.m.RetryHeldGrows(context.Background(), testPool, DefaultGrowRetryBatch)
	require.NoError(t, err)
	assert.Equal(t, GrowRetryResult{Tried: 1, Resolved: 1}, res)
	x.requireGrown(s, ref)
}

// A held grow whose binding record is gone is resolved by resume-grow: there
// is nothing to grow, so it is not performed (NO_BINDING).
func TestResumeGrowWithoutABindingRecord(t *testing.T) {
	x := newBx(t)
	s := x.spec(4096)
	x.mustCreate(s)
	ref := x.heldByFault(s, guard.StorageSyncReadyRewritePart)
	x.clearFault()
	k, err := storage.BindingKey(s.VMUID, s.BindingID)
	require.NoError(t, err)
	_, err = x.j.Update(context.Background(), func(tx *journal.Tx) error { return tx.Delete(storage.BucketBindings, k) })
	require.NoError(t, err)
	p, detail, err := x.m.ResumeGrow(context.Background(), s.VMUID, s.BindingID)
	require.NoError(t, err)
	assert.Equal(t, testPool, p)
	assert.Contains(t, detail, ReasonNoBinding)
	op, _ := x.op(ref)
	assert.Equal(t, pb.StorageSubStep_STORAGE_SUB_STEP_NOT_PERFORMED, op.GetSubStep())
}

// A boot that ran a held grow again checks the pool again before it hands
// the binding out: a pool the retry latched refuses the boot
// (pool_not_ready), even though the grow itself is done (guard
// storage-boot-retry-pool-recheck).
func TestBootRechecksThePoolAfterARetry(t *testing.T) {
	x := newBx(t)
	s := x.spec(4096)
	x.mustCreate(s)
	ref := x.heldByFault(s, guard.StorageSyncReadyRewritePart)
	x.clearFault()
	x.m.h.afterBootRetry = func() { x.pools.SetState(false, false) } // latched after the roll-forward committed
	assert.Equal(t, string(HoldPoolNotReady), x.bootRefusal(s))
	op, _ := x.op(ref)
	assert.Equal(t, pb.StorageSubStep_STORAGE_SUB_STEP_DONE, op.GetSubStep(), "the grow's own outcome stands")
}

// The read-back and the audit of a retry run on a detached context: a
// caller whose context ends after the roll-forward committed still gets the
// outcome, and the audit records who ran it.
func TestGrowRetryAuditsAfterTheDeadline(t *testing.T) {
	x := newBx(t)
	s := x.spec(4096)
	x.mustCreate(s)
	ref := x.heldByFault(s, guard.StorageSyncReadyRewritePart)
	x.clearFault()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	x.m.h.trace = func(ev string) {
		x.record(ev)
		if ev == "commit:terminal" {
			cancel()
		}
	}
	x.resetEvents()
	_, detail, err := x.m.ResumeGrow(ctx, s.VMUID, s.BindingID)
	require.NoError(t, err)
	assert.Equal(t, "the grow is done", detail)
	assert.True(t, x.hasAudit("binding_grow_retried", retryByOperator))
	op, _ := x.op(ref)
	assert.Equal(t, pb.StorageSubStep_STORAGE_SUB_STEP_DONE, op.GetSubStep())
}

// Grows of an enrolment that is not current take no batch slot: a frozen
// grow does not keep a current one waiting, and a pool whose only held grows
// are frozen goes quiet.
func TestGrowRetryBatchSkipsFrozenGrows(t *testing.T) {
	x := newBx(t)
	a, b := x.spec(4096), x.spec(4096)
	x.mustCreate(a)
	x.mustCreate(b)
	x.frozenHeld(a)
	refB := x.heldByFault(b, guard.StorageSyncReadyRewritePart)
	x.clearFault()
	res, err := x.m.RetryHeldGrows(context.Background(), testPool, 1)
	require.NoError(t, err)
	assert.Equal(t, GrowRetryResult{Tried: 1, Resolved: 1}, res, "the frozen grow took no slot")
	x.requireGrown(b, refB)
	res, err = x.m.RetryHeldGrows(context.Background(), testPool, 1)
	require.NoError(t, err)
	assert.Equal(t, GrowRetryResult{}, res)
	q, _ := x.m.quiet(testPool)
	assert.True(t, q, "only a frozen grow is held: the pool is quiet")
}
