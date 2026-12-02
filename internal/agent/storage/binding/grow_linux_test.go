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
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
	"google.golang.org/protobuf/proto"

	"github.com/projectbeskar/virtrigaud/internal/agent/executor"
	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/journal/journalpb"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/binding/bindingtest"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/ready"
)

const growTarget = 1 << 20

// readyOf reads and decodes a binding's READY record from the pool.
func (x *bx) readyOf(s *BindingSpec) *ready.Ready {
	x.t.Helper()
	raw, err := os.ReadFile(x.bindingDir(s) + "/READY")
	require.NoError(x.t, err)
	rd, err := ready.Decode(raw)
	require.NoError(x.t, err)
	return rd
}

func rootMin(rd *ready.Ready) uint64 {
	for _, f := range rd.Files {
		if f.Role == ready.RoleRoot {
			return f.SizeMin
		}
	}
	return 0
}

func (x *bx) diskSize(s *BindingSpec) int64 {
	x.t.Helper()
	fi, err := os.Stat(x.bindingDir(s) + "/disk.raw")
	require.NoError(x.t, err)
	return fi.Size()
}

// setDisk sets the root disk's size from outside (the VMM growing it, or
// power loss taking an unsynced extension back).
func (x *bx) setDisk(s *BindingSpec, n int64) {
	x.t.Helper()
	require.NoError(x.t, os.Truncate(x.bindingDir(s)+"/disk.raw", n))
}

func (x *bx) grow(s *BindingSpec, target uint64) (StepRef, error) {
	ref, _ := x.runnable()
	return ref, x.m.GrowOffline(context.Background(), ref, s.VMUID, s.BindingID, target)
}

// crashGrow runs a grow that stops at the named crash point.
func (x *bx) crashGrow(s *BindingSpec, point string, target uint64, online bool) StepRef {
	x.t.Helper()
	x.h.crash = func(p string) bool { return p == point }
	x.open()
	ref, _ := x.runnable()
	var err error
	if online {
		err = x.m.RecordOnlineGrow(context.Background(), ref, s.VMUID, s.BindingID, target)
	} else {
		err = x.m.GrowOffline(context.Background(), ref, s.VMUID, s.BindingID, target)
	}
	require.ErrorIs(x.t, err, errCrashed, point)
	x.h.crash = nil
	return ref
}

func (x *bx) requireVerified(s *BindingSpec) {
	x.t.Helper()
	v, err := x.m.Verify(context.Background(), s.VMUID, s.BindingID)
	require.NoError(x.t, err)
	require.True(x.t, v.Verified, "%s %s", v.Hold, v.Detail)
	assert.NotContains(x.t, x.names("vms/"+s.VMUID+"/"+hexID(s.BindingID)), "READY.part")
}

func (x *bx) goal(ref StepRef, s *BindingSpec, target uint64) (bool, error) {
	return x.m.GrowGoal(context.Background(), ref, s.VMUID, s.BindingID, target)
}

// An offline grow commits its intent, requires evidence, pins the disk,
// extends it, fsyncs it, rewrites READY through READY.part (fsynced, renamed,
// the directory fsynced) and ends with the marker bump; every durability
// point in order (guards storage-sync-grow, storage-sync-ready-rewrite-part,
// storage-sync-ready-rewrite-dir, storage-ready-rewrite-gen, storage-pin).
// It never kills, and a re-run is done.
func TestGrowOfflineGrowsRootDisk(t *testing.T) {
	x := newBx(t)
	s := x.spec(4096)
	x.mustCreate(s)
	ref, _ := x.runnable()
	x.resetEvents()
	require.NoError(t, x.m.GrowOffline(context.Background(), ref, s.VMUID, s.BindingID, growTarget))
	requireOrder(t, x.trace(), []string{
		"commit:grow-intent", "pinned", "fs:ftruncate", "sync:storage-sync-grow",
		"fs:openat2:READY.part", "sync:storage-sync-ready-rewrite-part", "fs:renameat2:READY.part",
		"sync:storage-sync-ready-rewrite-dir", "bump", "commit:terminal",
	})
	assert.Equal(t, int64(growTarget), x.diskSize(s))
	rd := x.readyOf(s)
	assert.Equal(t, uint64(2), rd.Gen)
	assert.Equal(t, hexID(ref.OpID), rd.OpID)
	assert.Equal(t, hexID(x.mustBinding(s).GetCreateOp().GetOpId()), rd.CreateOp, "the creator is kept")
	assert.Equal(t, uint64(growTarget), rootMin(rd))
	br := x.mustBinding(s)
	assert.Equal(t, uint64(2), br.GetReadyGen())
	assert.Equal(t, uint64(growTarget), storeRootSizeMin(br))
	assert.Nil(t, br.GetPendingReadyRewrite())
	x.requireVerified(s)
	assert.Equal(t, 0, x.fence.kills, "an offline grow never kills")
	reached, err := x.goal(ref, s, growTarget)
	require.NoError(t, err)
	assert.True(t, reached)
	assert.NoError(t, x.m.GrowOffline(context.Background(), ref, s.VMUID, s.BindingID, growTarget), "a re-run of a done grow is done")
	op, _ := x.op(ref)
	assert.Equal(t, pb.StorageOpKind_STORAGE_OP_KIND_RESIZE, op.GetKind())
	assert.Equal(t, pb.StorageSubStep_STORAGE_SUB_STEP_DONE, op.GetSubStep())
	assert.Equal(t, uint64(growTarget), op.GetTarget().GetSizeBytes())
}

func (x *bx) mustBinding(s *BindingSpec) *pb.StorageBinding {
	x.t.Helper()
	br, ok := x.binding(s.VMUID, s.BindingID)
	require.True(x.t, ok)
	return br
}

// A target below the disk's recorded smallest size is refused definitely
// (guard storage-grow-shrink-refused); a target equal to it is done with
// nothing changed; a target above the cap or the pool's room is refused
// (guards storage-size-cap, storage-space-precheck).
func TestGrowRefusalsAndNoop(t *testing.T) {
	x := newBx(t)
	s := x.spec(4096)
	x.mustCreate(s)
	min := uint64(x.diskSize(s))

	ref, err := x.grow(s, min-1)
	require.ErrorIs(t, err, executor.ErrNotPerformed)
	assert.Equal(t, ReasonShrinkRefused, ReasonOf(err))
	assert.Equal(t, int64(min), x.diskSize(s))
	_, ok := x.op(ref)
	assert.False(t, ok, "a refusal before the intent records nothing")

	x.resetEvents()
	ref, err = x.grow(s, min)
	require.NoError(t, err)
	assert.Equal(t, -1, index(x.trace(), "fs:ftruncate"))
	assert.Equal(t, uint64(1), x.readyOf(s).Gen, "nothing was rewritten")
	op, _ := x.op(ref)
	assert.Equal(t, pb.StorageSubStep_STORAGE_SUB_STEP_DONE, op.GetSubStep())
	reached, err := x.goal(ref, s, min)
	require.NoError(t, err)
	assert.True(t, reached)

	_, err = x.grow(s, MaxSize+1)
	assert.Equal(t, ReasonInvalidRequest, ReasonOf(err))
	_, err = x.grow(s, 0)
	assert.Equal(t, ReasonInvalidRequest, ReasonOf(err))

	x.pools.SetFree(1 << 20)
	_, err = x.grow(s, 1<<30)
	require.ErrorIs(t, err, executor.ErrNotPerformed)
	assert.Equal(t, ReasonInsufficientSpace, ReasonOf(err))
	assert.Equal(t, int64(min), x.diskSize(s))
}

// A disk already above the target is never truncated down: READY just
// records the new smallest size (guard storage-grow-no-truncate-down).
func TestGrowNeverTruncatesDown(t *testing.T) {
	x := newBx(t)
	s := x.spec(4096)
	x.mustCreate(s)
	x.setDisk(s, 4*growTarget)
	x.resetEvents()
	ref, err := x.grow(s, growTarget)
	require.NoError(t, err)
	assert.Equal(t, int64(4*growTarget), x.diskSize(s))
	assert.Equal(t, -1, index(x.trace(), "fs:ftruncate"))
	assert.Equal(t, uint64(growTarget), rootMin(x.readyOf(s)))
	assert.Equal(t, uint64(2), x.mustBinding(s).GetReadyGen())
	reached, err := x.goal(ref, s, growTarget)
	require.NoError(t, err)
	assert.True(t, reached)
}

// Refusals before the intent: an operation that no longer runs (at the check
// and in the intent's own transaction, guard storage-grow-owner-check), a
// binding with no record, a deleting or held binding, a tombstone (guard
// storage-grow-binding-live), and another kind's record on the step (guard
// storage-step-kind-match).
func TestGrowRefusedBeforeIntent(t *testing.T) {
	x := newBx(t)
	s := x.spec(4096)
	cref := x.mustCreate(s)

	ref, finish := x.runnable()
	finish()
	err := x.m.GrowOffline(context.Background(), ref, s.VMUID, s.BindingID, growTarget)
	require.ErrorIs(t, err, executor.ErrNotPerformed)
	assert.Equal(t, ReasonOpNotRunnable, ReasonOf(err))

	ref2, finish2 := x.runnable()
	x.h.beforeGrowIntent = finish2
	x.open()
	err = x.m.GrowOffline(context.Background(), ref2, s.VMUID, s.BindingID, growTarget)
	require.ErrorIs(t, err, executor.ErrNotPerformed)
	assert.Equal(t, ReasonOpNotRunnable, ReasonOf(err), "the intent's transaction reads the operation again")
	_, ok := x.op(ref2)
	assert.False(t, ok)
	x.h.beforeGrowIntent = nil
	x.open()

	ref3, _ := x.runnable()
	err = x.m.GrowOffline(context.Background(), ref3, "vm-nobody", rid(), growTarget)
	assert.Equal(t, ReasonNoBinding, ReasonOf(err))

	br := x.mustBinding(s)
	for _, st := range []pb.StorageBindingState{pb.StorageBindingState_STORAGE_BINDING_STATE_DELETING, pb.StorageBindingState_STORAGE_BINDING_STATE_HELD} {
		next := proto2(br)
		next.State = st
		x.putBinding(s, next)
		_, err = x.grow(s, growTarget)
		require.ErrorIs(t, err, executor.ErrNotPerformed, st.String())
		assert.Equal(t, ReasonBindingNotLive, ReasonOf(err), st.String())
	}
	x.putBinding(s, br)
	x.tombstone(s.VMUID, s.BindingID)
	_, err = x.grow(s, growTarget)
	assert.Equal(t, ReasonBindingTombstoned, ReasonOf(err))
	assert.Equal(t, int64(8192), x.diskSize(s))

	err = x.m.GrowOffline(context.Background(), cref, s.VMUID, s.BindingID, growTarget)
	require.ErrorIs(t, err, ErrInDoubt)
	assert.Equal(t, string(HoldInconsistentStore), ReasonOf(err), "the create's record is not a grow's")
	_, err = x.goal(cref, s, growTarget)
	assert.ErrorIs(t, err, ErrInDoubt)
}

func proto2(br *pb.StorageBinding) *pb.StorageBinding {
	next, _ := proto.Clone(br).(*pb.StorageBinding)
	return next
}

func (x *bx) putBinding(s *BindingSpec, br *pb.StorageBinding) {
	x.t.Helper()
	_, err := x.j.Update(context.Background(), func(tx *journal.Tx) error { return storage.PutBinding(tx, s.VMUID, s.BindingID, br) })
	require.NoError(x.t, err)
}

// No-VMM evidence: unknown or present is a definite refusal after the
// intent (nothing changed, the record says not performed), a lock holder
// refuses the pin (guards storage-vmm-evidence, storage-pin); an online grow
// asks for neither.
func TestGrowEvidenceAndPin(t *testing.T) {
	for _, c := range []struct {
		name   string
		absent bool
		err    error
		reason string
	}{
		{"unknown", false, errors.New("scope unreadable"), ReasonVMMEvidenceUnknown},
		{"present", false, nil, ReasonVMMPresent},
	} {
		t.Run(c.name, func(t *testing.T) {
			x := newBx(t)
			s := x.spec(4096)
			x.mustCreate(s)
			x.fence.set(c.absent, c.err)
			ref, err := x.grow(s, growTarget)
			require.ErrorIs(t, err, executor.ErrNotPerformed)
			assert.Equal(t, c.reason, ReasonOf(err))
			assert.Equal(t, int64(8192), x.diskSize(s), "nothing reached the disk")
			assert.Equal(t, uint64(1), x.readyOf(s).Gen)
			op, _ := x.op(ref)
			assert.Equal(t, pb.StorageSubStep_STORAGE_SUB_STEP_NOT_PERFORMED, op.GetSubStep())
			reached, err := x.goal(ref, s, growTarget)
			require.NoError(t, err)
			assert.False(t, reached)
			assert.Equal(t, 0, x.fence.kills)
		})
	}
	t.Run("pin", func(t *testing.T) {
		x := newBx(t)
		s := x.spec(4096)
		x.mustCreate(s)
		f, err := os.OpenFile(x.bindingDir(s)+"/disk.raw", os.O_RDWR, 0)
		require.NoError(t, err)
		defer func() { _ = f.Close() }()
		require.NoError(t, unix.FcntlFlock(f.Fd(), unix.F_OFD_SETLK, &unix.Flock_t{Type: unix.F_WRLCK}))
		_, err = x.grow(s, growTarget)
		require.ErrorIs(t, err, executor.ErrNotPerformed)
		assert.Equal(t, ReasonVMMPresent, ReasonOf(err))
		assert.Equal(t, int64(8192), x.diskSize(s))
	})
}

// Every durability point of a grow, crashed and recovered. Before the
// extension reached the disk the grow is not performed (the disk is below
// the target); from the extension on, recovery completes it: READY gets the
// next generation and the store its terminal (a stale READY.part is removed
// first, guard storage-ready-rewrite-stale-part).
func TestGrowCrashRecovery(t *testing.T) {
	for _, c := range []struct {
		point string
		done  bool
	}{
		{"after-grow-intent", false},
		{"after-grow-truncate", true},
		{"after-grow-sync", true},
		{"after-ready-part", true},
		{"after-ready-rename", true},
		{"after-grow-ready", true},
	} {
		t.Run(c.point, func(t *testing.T) {
			x := newBx(t)
			s := x.spec(4096)
			x.mustCreate(s)
			ref := x.crashGrow(s, c.point, growTarget, false)
			_, err := x.goal(ref, s, growTarget)
			assert.Error(t, err, "an unfinished grow is unknown, never false")
			x.restart()
			op, _ := x.op(ref)
			x.requireVerified(s)
			reached, err := x.goal(ref, s, growTarget)
			require.NoError(t, err)
			if !c.done {
				assert.Equal(t, pb.StorageSubStep_STORAGE_SUB_STEP_NOT_PERFORMED, op.GetSubStep())
				assert.Equal(t, ReasonGrowReverted, op.GetHoldReason())
				assert.False(t, reached)
				assert.Equal(t, uint64(1), x.mustBinding(s).GetReadyGen())
				return
			}
			assert.Equal(t, pb.StorageSubStep_STORAGE_SUB_STEP_DONE, op.GetSubStep())
			assert.True(t, reached)
			br := x.mustBinding(s)
			assert.Equal(t, uint64(2), br.GetReadyGen())
			assert.Equal(t, uint64(growTarget), storeRootSizeMin(br))
			rd := x.readyOf(s)
			assert.Equal(t, uint64(2), rd.Gen)
			assert.Equal(t, hexID(ref.OpID), rd.OpID)
			assert.Equal(t, int64(growTarget), x.diskSize(s))
			assert.NoError(t, x.m.GrowOffline(context.Background(), ref, s.VMUID, s.BindingID, growTarget), "the step re-runs as done")
		})
	}
	t.Run("bump", func(t *testing.T) {
		x := newBx(t)
		s := x.spec(4096)
		x.mustCreate(s)
		x.pools.SetBumpCrash(true)
		ref, err := x.grow(s, growTarget)
		require.ErrorIs(t, err, bindingtest.ErrCrashed)
		x.pools.SetBumpCrash(false)
		x.restart()
		assert.Equal(t, 1, x.pools.Repairs())
		op, _ := x.op(ref)
		assert.Equal(t, pb.StorageSubStep_STORAGE_SUB_STEP_DONE, op.GetSubStep())
		assert.Equal(t, uint64(2), x.mustBinding(s).GetReadyGen())
		x.requireVerified(s)
	})
}

// Power loss that took an unsynced extension back leaves the disk below the
// target with READY and the store at the old generation: the grow is not
// performed and its goal is a positive false (guard storage-grow-recover-size).
func TestGrowRevertedByPowerLoss(t *testing.T) {
	x := newBx(t)
	s := x.spec(4096)
	x.mustCreate(s)
	ref := x.crashGrow(s, "after-grow-truncate", growTarget, false)
	x.setDisk(s, 8192)
	x.restart()
	op, _ := x.op(ref)
	assert.Equal(t, pb.StorageSubStep_STORAGE_SUB_STEP_NOT_PERFORMED, op.GetSubStep())
	assert.Equal(t, ReasonGrowReverted, op.GetHoldReason())
	reached, err := x.goal(ref, s, growTarget)
	require.NoError(t, err)
	assert.False(t, reached)
	assert.Equal(t, uint64(1), x.readyOf(s).Gen)
	assert.Equal(t, uint64(8192), storeRootSizeMin(x.mustBinding(s)))
	x.requireVerified(s)
	err = x.m.GrowOffline(context.Background(), ref, s.VMUID, s.BindingID, growTarget)
	assert.ErrorIs(t, err, executor.ErrNotPerformed, "a re-run answers from the record")
}

// A READY generation that is neither the record's nor the next one holds the
// grow, and its goal is an error (guards storage-grow-recover-gen,
// storage-goal-hold-error).
func TestGrowRecoveryGenerationMismatch(t *testing.T) {
	x := newBx(t)
	s := x.spec(4096)
	x.mustCreate(s)
	ref := x.crashGrow(s, "after-grow-intent", growTarget, false)
	br := proto2(x.mustBinding(s))
	br.ReadyGen = 5
	x.putBinding(s, br)
	x.restart()
	op, _ := x.op(ref)
	assert.Equal(t, pb.StorageSubStep_STORAGE_SUB_STEP_HOLD, op.GetSubStep())
	assert.Equal(t, string(HoldReadyGenMismatch), op.GetHoldReason())
	_, err := x.goal(ref, s, growTarget)
	require.ErrorIs(t, err, ErrInDoubt)
	err = x.m.GrowOffline(context.Background(), ref, s.VMUID, s.BindingID, growTarget)
	assert.ErrorIs(t, err, ErrInDoubt, "a hold is sticky")
}

// A frozen enrolment's grow performs no new pool effect: with the disk at the
// target and READY not rewritten it holds (guard storage-grow-frozen-hold);
// with READY already rewritten the terminal is only recorded.
func TestGrowRecoveryFrozenEnrolment(t *testing.T) {
	x := newBx(t)
	s := x.spec(4096)
	x.mustCreate(s)
	ref := x.moveToFrozen(x.crashGrow(s, "after-grow-sync", growTarget, false))
	x.restart()
	op, _ := x.op(ref)
	assert.Equal(t, pb.StorageSubStep_STORAGE_SUB_STEP_HOLD, op.GetSubStep())
	assert.Equal(t, string(HoldFrozenResize), op.GetHoldReason())
	assert.Equal(t, uint64(1), x.readyOf(s).Gen, "READY was not rewritten")

	x2 := newBx(t)
	s2 := x2.spec(4096)
	x2.mustCreate(s2)
	ref2 := x2.moveToFrozen(x2.crashGrow(s2, "after-ready-rename", growTarget, false))
	x2.restart()
	op2, _ := x2.op(ref2)
	assert.Equal(t, pb.StorageSubStep_STORAGE_SUB_STEP_DONE, op2.GetSubStep())
	assert.Equal(t, uint64(2), x2.mustBinding(s2).GetReadyGen())
}

// An fsync fault at each of the grow's three durability points holds the
// grow (the pool is latched, the fault recorded), never fails it cleanly.
func TestGrowFsyncFaultHolds(t *testing.T) {
	for _, g := range []guard.Name{guard.StorageSyncGrow, guard.StorageSyncReadyRewritePart, guard.StorageSyncReadyRewriteDir} {
		t.Run(string(g), func(t *testing.T) {
			x := newBx(t)
			s := x.spec(4096)
			x.mustCreate(s)
			x.h.failSync = map[guard.Name]error{g: errors.New("EIO")}
			x.open()
			ref, err := x.grow(s, growTarget)
			require.ErrorIs(t, err, ErrInDoubt)
			require.NotErrorIs(t, err, executor.ErrNotPerformed)
			assert.Equal(t, string(HoldFsyncError), ReasonOf(err))
			assert.Equal(t, 1, x.pools.Faults())
			op, _ := x.op(ref)
			assert.Equal(t, pb.StorageSubStep_STORAGE_SUB_STEP_HOLD, op.GetSubStep())
			_, err = x.goal(ref, s, growTarget)
			assert.ErrorIs(t, err, ErrInDoubt)
		})
	}
}

// A READY rewrite that does not fit on the pool leaves the grow done and the
// rewrite pending (guard storage-grow-pending-recorded); the start-up pass
// completes it (guard storage-grow-pending-completes); a crash inside that
// completion rolls forward from READY; a new grow completes the pending one
// first (guard storage-grow-pending-first).
func TestGrowPendingReadyRewrite(t *testing.T) {
	enospc := func() error { return unix.ENOSPC }
	t.Run("recovery completes", func(t *testing.T) {
		x := newBx(t)
		s := x.spec(4096)
		x.mustCreate(s)
		x.h.readyWriteErr = enospc
		x.open()
		ref, err := x.grow(s, growTarget)
		require.NoError(t, err, "the grow is done; only READY is pending")
		br := x.mustBinding(s)
		require.NotNil(t, br.GetPendingReadyRewrite())
		assert.Equal(t, uint64(2), br.GetPendingReadyRewrite().GetGen())
		assert.Equal(t, uint64(1), br.GetReadyGen())
		assert.Equal(t, uint64(growTarget), storeRootSizeMin(br))
		assert.Equal(t, uint64(1), x.readyOf(s).Gen)
		x.requireVerified(s)
		reached, err := x.goal(ref, s, growTarget)
		require.NoError(t, err)
		assert.True(t, reached)

		x.h.readyWriteErr = nil
		x.restart()
		br = x.mustBinding(s)
		assert.Nil(t, br.GetPendingReadyRewrite())
		assert.Equal(t, uint64(2), br.GetReadyGen())
		assert.Equal(t, uint64(2), x.readyOf(s).Gen)
		assert.Equal(t, uint64(growTarget), rootMin(x.readyOf(s)))
		assert.Equal(t, hexID(ref.OpID), x.readyOf(s).OpID)
		x.requireVerified(s)
	})
	t.Run("still no space", func(t *testing.T) {
		x := newBx(t)
		s := x.spec(4096)
		x.mustCreate(s)
		x.h.readyWriteErr = enospc
		x.open()
		_, err := x.grow(s, growTarget)
		require.NoError(t, err)
		x.restart()
		x.h.readyWriteErr = enospc
		x.open()
		require.NoError(t, x.m.Recover(context.Background(), testPool), "a rewrite that still does not fit stays pending")
		assert.NotNil(t, x.mustBinding(s).GetPendingReadyRewrite())
		x.requireVerified(s)
	})
	t.Run("crash in completion", func(t *testing.T) {
		x := newBx(t)
		s := x.spec(4096)
		x.mustCreate(s)
		x.h.readyWriteErr = enospc
		x.open()
		_, err := x.grow(s, growTarget)
		require.NoError(t, err)
		x.h.readyWriteErr = nil
		x.h.crash = func(p string) bool { return p == "after-ready-rename" }
		x.open()
		x.pools.Reopen()
		x.pools.SetState(false, true)
		err = x.m.Recover(context.Background(), testPool)
		require.NoError(t, err, "the crash point stops the completion; the pass reports it as a retry")
		require.NotNil(t, x.mustBinding(s).GetPendingReadyRewrite())
		assert.Equal(t, uint64(2), x.readyOf(s).Gen, "READY was renamed before the crash")
		x.restart()
		br := x.mustBinding(s)
		assert.Nil(t, br.GetPendingReadyRewrite())
		assert.Equal(t, uint64(2), br.GetReadyGen())
		x.requireVerified(s)
	})
	t.Run("a new grow completes it first", func(t *testing.T) {
		x := newBx(t)
		s := x.spec(4096)
		x.mustCreate(s)
		x.h.readyWriteErr = enospc
		x.open()
		_, err := x.grow(s, growTarget)
		require.NoError(t, err)
		x.h.readyWriteErr = nil
		x.open()
		_, err = x.grow(s, 2*growTarget)
		require.NoError(t, err)
		br := x.mustBinding(s)
		assert.Nil(t, br.GetPendingReadyRewrite())
		assert.Equal(t, uint64(3), br.GetReadyGen())
		assert.Equal(t, uint64(3), x.readyOf(s).Gen)
		assert.Equal(t, uint64(2*growTarget), rootMin(x.readyOf(s)))
		x.requireVerified(s)
	})
	t.Run("a mismatch holds the binding", func(t *testing.T) {
		x := newBx(t)
		s := x.spec(4096)
		x.mustCreate(s)
		x.h.readyWriteErr = enospc
		x.open()
		_, err := x.grow(s, growTarget)
		require.NoError(t, err)
		br := proto2(x.mustBinding(s))
		br.ReadyGen = 7
		br.PendingReadyRewrite.Gen = 8
		x.putBinding(s, br)
		x.h.readyWriteErr = nil
		x.restart()
		got := x.mustBinding(s)
		assert.Equal(t, pb.StorageBindingState_STORAGE_BINDING_STATE_HELD, got.GetState())
		assert.Equal(t, string(HoldReadyGenMismatch), got.GetHold().GetReason())
		_, err = x.grow(s, 2*growTarget)
		assert.Equal(t, ReasonBindingNotLive, ReasonOf(err))
	})
}

// An online grow: the VMM made the disk larger; the agent makes the size
// durable, rewrites READY and records the terminal, without evidence, pin or
// extension. A disk below the target holds (guard storage-grow-size-below-target).
func TestRecordOnlineGrow(t *testing.T) {
	x := newBx(t)
	s := x.spec(4096)
	x.mustCreate(s)
	x.fence.set(false, errors.New("a VMM runs; its evidence is not asked for"))
	x.setDisk(s, growTarget)
	ref, _ := x.runnable()
	x.resetEvents()
	require.NoError(t, x.m.RecordOnlineGrow(context.Background(), ref, s.VMUID, s.BindingID, growTarget))
	requireOrder(t, x.trace(), []string{"commit:grow-intent", "sync:storage-sync-grow", "sync:storage-sync-ready-rewrite-part",
		"sync:storage-sync-ready-rewrite-dir", "bump", "commit:terminal"})
	assert.Equal(t, -1, index(x.trace(), "pinned"))
	assert.Equal(t, -1, index(x.trace(), "fs:ftruncate"))
	assert.Equal(t, uint64(2), x.readyOf(s).Gen)
	assert.Equal(t, uint64(growTarget), rootMin(x.readyOf(s)))
	x.requireVerified(s)
	reached, err := x.goal(ref, s, growTarget)
	require.NoError(t, err)
	assert.True(t, reached)
	assert.Equal(t, int64(growTarget), x.diskSize(s))

	t.Run("below the target", func(t *testing.T) {
		x := newBx(t)
		s := x.spec(4096)
		x.mustCreate(s)
		ref, _ := x.runnable()
		err := x.m.RecordOnlineGrow(context.Background(), ref, s.VMUID, s.BindingID, growTarget)
		require.ErrorIs(t, err, ErrInDoubt)
		require.NotErrorIs(t, err, executor.ErrNotPerformed)
		assert.Equal(t, string(HoldGrowSizeBelowTarget), ReasonOf(err))
		assert.Equal(t, int64(8192), x.diskSize(s), "the agent never extends an online grow")
		op, _ := x.op(ref)
		assert.Equal(t, pb.StorageSubStep_STORAGE_SUB_STEP_HOLD, op.GetSubStep())
		_, err = x.goal(ref, s, growTarget)
		assert.ErrorIs(t, err, ErrInDoubt)
	})
	t.Run("crash recovery", func(t *testing.T) {
		for _, point := range []string{"after-grow-intent", "after-grow-sync", "after-ready-part", "after-ready-rename"} {
			x := newBx(t)
			s := x.spec(4096)
			x.mustCreate(s)
			x.setDisk(s, growTarget)
			ref := x.crashGrow(s, point, growTarget, true)
			x.restart()
			op, _ := x.op(ref)
			assert.Equal(t, pb.StorageSubStep_STORAGE_SUB_STEP_DONE, op.GetSubStep(), point)
			assert.Equal(t, uint64(2), x.mustBinding(s).GetReadyGen(), point)
			x.requireVerified(s)
		}
		x := newBx(t)
		s := x.spec(4096)
		x.mustCreate(s)
		ref := x.crashGrow(s, "after-grow-intent", growTarget, true)
		x.restart()
		op, _ := x.op(ref)
		assert.Equal(t, pb.StorageSubStep_STORAGE_SUB_STEP_HOLD, op.GetSubStep())
		assert.Equal(t, string(HoldGrowSizeBelowTarget), op.GetHoldReason(), "an online grow below its target is held, not reverted")
	})
}

// With no record the goal holds only when the binding's recorded smallest
// size is already at the target; the compensation sub-key and malformed
// references are refused.
func TestGrowGoalWithoutRecordAndInputs(t *testing.T) {
	x := newBx(t)
	s := x.spec(4096)
	x.mustCreate(s)
	ref, _ := x.runnable()
	reached, err := x.goal(ref, s, growTarget)
	require.NoError(t, err)
	assert.False(t, reached)
	reached, err = x.goal(ref, s, 8192)
	require.NoError(t, err)
	assert.True(t, reached)
	reached, err = x.goal(ref, s, 4096)
	require.NoError(t, err)
	assert.False(t, reached, "a target below the recorded size is a refused shrink, never reached (guard storage-grow-goal-shrink)")
	reached, err = x.m.GrowGoal(context.Background(), ref, "vm-nobody", rid(), 1)
	require.NoError(t, err)
	assert.False(t, reached)

	comp := StepRef{EnrolmentID: ref.EnrolmentID, OpID: ref.OpID, Step: storage.CompensationFlag}
	assert.Equal(t, ReasonInvalidRequest, ReasonOf(x.m.GrowOffline(context.Background(), comp, s.VMUID, s.BindingID, growTarget)))
	assert.Equal(t, ReasonInvalidRequest, ReasonOf(x.m.RecordOnlineGrow(context.Background(), ref, "Bad_VM", s.BindingID, growTarget)))
	assert.Equal(t, ReasonInvalidRequest, ReasonOf(x.m.GrowOffline(context.Background(), ref, s.VMUID, []byte{1}, growTarget)))
}

// An fsync fault that reports ENOSPC or EDQUOT at any durability point of a
// grow is a fault, not a lack of space: the grow holds, the pool is latched
// and the fault recorded, and nothing is left pending (guard
// storage-grow-fault-not-pending). The same in a pending rewrite's
// completion.
func TestGrowFsyncFaultWithNoSpaceErrnoHolds(t *testing.T) {
	for _, errno := range []error{unix.ENOSPC, unix.EDQUOT} {
		for _, g := range []guard.Name{guard.StorageSyncGrow, guard.StorageSyncReadyRewritePart, guard.StorageSyncReadyRewriteDir} {
			t.Run(errno.Error()+"/"+string(g), func(t *testing.T) {
				x := newBx(t)
				s := x.spec(4096)
				x.mustCreate(s)
				x.h.failSync = map[guard.Name]error{g: errno}
				x.open()
				ref, err := x.grow(s, growTarget)
				require.ErrorIs(t, err, ErrInDoubt)
				assert.Equal(t, string(HoldFsyncError), ReasonOf(err))
				assert.Equal(t, 1, x.pools.Faults())
				assert.Nil(t, x.mustBinding(s).GetPendingReadyRewrite())
				op, _ := x.op(ref)
				assert.Equal(t, pb.StorageSubStep_STORAGE_SUB_STEP_HOLD, op.GetSubStep())
			})
		}
	}
	t.Run("completion", func(t *testing.T) {
		x := newBx(t)
		s := x.spec(4096)
		x.mustCreate(s)
		x.h.readyWriteErr = func() error { return unix.ENOSPC }
		x.open()
		_, err := x.grow(s, growTarget)
		require.NoError(t, err)
		x.h.readyWriteErr = nil
		x.h.failSync = map[guard.Name]error{guard.StorageSyncReadyRewritePart: unix.ENOSPC}
		x.open()
		_, err = x.m.completePending(context.Background(), s.VMUID, s.BindingID, false)
		require.Error(t, err)
		assert.Equal(t, 1, x.pools.Faults(), "the fault is recorded")
		assert.NotNil(t, x.mustBinding(s).GetPendingReadyRewrite())
	})
}

// Completing a pending rewrite holds the binding only on definite evidence:
// a disk below the recorded size (guard storage-grow-pending-size). A binding
// that merely fails to verify stays pending and is retried (guard
// storage-grow-pending-hold-definite).
func TestGrowPendingCompletionEvidence(t *testing.T) {
	pend := func(t *testing.T) (*bx, *BindingSpec) {
		x := newBx(t)
		s := x.spec(4096)
		x.mustCreate(s)
		x.h.readyWriteErr = func() error { return unix.ENOSPC }
		x.open()
		_, err := x.grow(s, growTarget)
		require.NoError(t, err)
		x.h.readyWriteErr = nil
		x.open()
		return x, s
	}
	t.Run("below the recorded size", func(t *testing.T) {
		x, s := pend(t)
		x.setDisk(s, 100000)
		br, err := x.m.completePending(context.Background(), s.VMUID, s.BindingID, false)
		require.NoError(t, err)
		assert.Equal(t, pb.StorageBindingState_STORAGE_BINDING_STATE_HELD, br.GetState())
		assert.Equal(t, uint64(1), x.readyOf(s).Gen, "READY was not rewritten over a short disk")
	})
	t.Run("does not verify", func(t *testing.T) {
		x, s := pend(t)
		require.NoError(t, os.Remove(x.bindingDir(s)+"/seed.iso"))
		br, err := x.m.completePending(context.Background(), s.VMUID, s.BindingID, false)
		require.Error(t, err)
		assert.Equal(t, pb.StorageBindingState_STORAGE_BINDING_STATE_LIVE, br.GetState())
		assert.NotNil(t, br.GetPendingReadyRewrite(), "still pending, to be retried")
		x.restart()
		assert.True(t, x.hasAudit("binding_ready_pending", "retry") || x.hasAudit("binding_unverified", ""))
		assert.NotNil(t, x.mustBinding(s).GetPendingReadyRewrite())
	})
}

// A grow that failed after its extension without a hold leaves its record
// open: another grow and a boot are refused until a fenced delete resolves it
// (guards storage-grow-open-resize, storage-boot-grow-open). Recovery of a
// grow refuses a tombstoned binding and holds one that is not live (guard
// storage-grow-recover-binding-state).
func TestGrowOpenRecordBlocksBindingAndRecoveryChecksState(t *testing.T) {
	x := newBx(t)
	s := x.spec(4096)
	x.mustCreate(s)
	x.crashGrow(s, "after-grow-sync", growTarget, false)
	_, err := x.grow(s, 2*growTarget)
	require.ErrorIs(t, err, executor.ErrNotPerformed)
	assert.Equal(t, ReasonGrowInDoubt, ReasonOf(err))
	_, err = x.m.Boot(context.Background(), s.VMUID, s.BindingID, testUID)
	require.ErrorIs(t, err, executor.ErrNotPerformed)
	assert.Equal(t, ReasonGrowInDoubt, ReasonOf(err))

	t.Run("tombstoned", func(t *testing.T) {
		x := newBx(t)
		s := x.spec(4096)
		x.mustCreate(s)
		ref := x.crashGrow(s, "after-grow-truncate", growTarget, false)
		x.tombstone(s.VMUID, s.BindingID)
		x.restart()
		op, _ := x.op(ref)
		assert.Equal(t, pb.StorageSubStep_STORAGE_SUB_STEP_NOT_PERFORMED, op.GetSubStep())
		assert.Equal(t, ReasonBindingTombstoned, op.GetHoldReason())
		assert.Equal(t, uint64(1), x.readyOf(s).Gen, "no READY rewrite for a deleting binding")
	})
	t.Run("not live", func(t *testing.T) {
		x := newBx(t)
		s := x.spec(4096)
		x.mustCreate(s)
		ref := x.crashGrow(s, "after-grow-truncate", growTarget, false)
		br := proto2(x.mustBinding(s))
		br.State = pb.StorageBindingState_STORAGE_BINDING_STATE_HELD
		x.putBinding(s, br)
		x.restart()
		op, _ := x.op(ref)
		assert.Equal(t, pb.StorageSubStep_STORAGE_SUB_STEP_HOLD, op.GetSubStep())
		assert.Equal(t, string(HoldInconsistentStore), op.GetHoldReason())
		assert.Equal(t, uint64(1), x.readyOf(s).Gen)
	})
}

// Recovery reads the grow's mode strictly: offline, online, or a hold (guard
// storage-grow-mode-strict).
func TestGrowRecoveryModeIsStrict(t *testing.T) {
	x := newBx(t)
	s := x.spec(4096)
	x.mustCreate(s)
	ref := x.crashGrow(s, "after-grow-intent", growTarget, false)
	op, _ := x.op(ref)
	op = proto3(op)
	op.Target.Format = "sideways"
	_, err := x.j.Update(context.Background(), func(tx *journal.Tx) error { return storage.PutOp(tx, ref.opRef(), ref.Step, op) })
	require.NoError(t, err)
	x.restart()
	got, _ := x.op(ref)
	assert.Equal(t, pb.StorageSubStep_STORAGE_SUB_STEP_HOLD, got.GetSubStep())
	assert.Equal(t, string(HoldInconsistentStore), got.GetHoldReason())
}

func proto3(op *pb.StorageOp) *pb.StorageOp {
	next, _ := proto.Clone(op).(*pb.StorageOp)
	return next
}

// A VMM that appears after the first evidence call is caught by the second,
// taken after the pin: nothing is extended.
func TestGrowEvidenceRechecked(t *testing.T) {
	x := newBx(t)
	s := x.spec(4096)
	x.mustCreate(s)
	x.fence.flipAt = 2
	_, err := x.grow(s, growTarget)
	require.ErrorIs(t, err, executor.ErrNotPerformed)
	assert.Equal(t, ReasonVMMPresent, ReasonOf(err))
	assert.Equal(t, int64(8192), x.diskSize(s))
	assert.GreaterOrEqual(t, x.fence.calls, 2)
}

// The space need's sum is overflow-checked (guard storage-size-overflow).
func TestGrowSpaceNeedOverflow(t *testing.T) {
	x := newBx(t)
	s := x.spec(4096)
	x.mustCreate(s)
	x.o.HeadroomBytes = ^uint64(0)
	x.open()
	_, err := x.grow(s, growTarget)
	require.ErrorIs(t, err, executor.ErrNotPerformed)
	assert.Equal(t, ReasonInvalidRequest, ReasonOf(err))
	assert.Equal(t, int64(8192), x.diskSize(s))
}

// A grow waits for the binding lock a boot or a delete holds (guard
// storage-binding-lock) and does not run on a pool that is not ready (guard
// storage-live-root-ready-only).
func TestGrowLockAndPoolState(t *testing.T) {
	x := newBx(t)
	s := x.spec(4096)
	x.mustCreate(s)
	short := func() (context.Context, context.CancelFunc) {
		return context.WithTimeout(context.Background(), 300*time.Millisecond)
	}
	h, err := x.m.Boot(context.Background(), s.VMUID, s.BindingID, testUID)
	require.NoError(t, err)
	ref, _ := x.runnable()
	ctx, cancel := short()
	err = x.m.GrowOffline(ctx, ref, s.VMUID, s.BindingID, growTarget)
	cancel()
	require.ErrorIs(t, err, executor.ErrNotPerformed)
	assert.Equal(t, ReasonDeadline, ReasonOf(err), "the boot holds the binding lock")
	assert.Equal(t, int64(8192), x.diskSize(s))
	h.Abort()

	held, err := x.m.lockBinding(context.Background(), s.VMUID, s.BindingID)
	require.NoError(t, err)
	ref2, _ := x.runnable()
	ctx, cancel = short()
	err = x.m.GrowOffline(ctx, ref2, s.VMUID, s.BindingID, growTarget)
	cancel()
	assert.Equal(t, ReasonDeadline, ReasonOf(err), "a delete in progress holds the binding lock")
	held.Release()

	x.pools.SetState(false, true)
	_, err = x.grow(s, growTarget)
	require.ErrorIs(t, err, executor.ErrNotPerformed)
	assert.Equal(t, ReasonStorageNotReady, ReasonOf(err))
	assert.Equal(t, int64(8192), x.diskSize(s))
}

// bootRefusedByGrow and bootable assert whether Boot of the binding is
// refused because of an unfinished or held grow.
func (x *bx) bootRefusedByGrow(s *BindingSpec) bool {
	x.t.Helper()
	h, err := x.m.Boot(context.Background(), s.VMUID, s.BindingID, testUID)
	if err == nil {
		h.Abort()
		return false
	}
	return ReasonOf(err) == ReasonGrowInDoubt
}

// bootRefusal returns the reason a boot of the binding is refused with, ""
// when it is not.
func (x *bx) bootRefusal(s *BindingSpec) string {
	x.t.Helper()
	return x.bootRefusalAs(s, testUID)
}

// bootRefusalAs is bootRefusal for a boot naming the VM unix uid uid.
func (x *bx) bootRefusalAs(s *BindingSpec, uid uint32) string {
	x.t.Helper()
	h, err := x.m.Boot(context.Background(), s.VMUID, s.BindingID, uid)
	if err == nil {
		h.Abort()
		return ""
	}
	return ReasonOf(err)
}

// A grow held for a fault (an EIO on the disk's fsync, the READY.part fsync
// or the directory fsync after the rename) blocks the binding until recovery
// reopens it: after the pool is acknowledged and the agent restarts, the grow
// is done, READY and the store agree, and the VM boots (guards
// storage-grow-hold-retryable, storage-grow-marker-set).
func TestGrowRetryableHoldIsReopenedByRecovery(t *testing.T) {
	for _, g := range []guard.Name{guard.StorageSyncGrow, guard.StorageSyncReadyRewritePart, guard.StorageSyncReadyRewriteDir} {
		t.Run(string(g), func(t *testing.T) {
			x := newBx(t)
			s := x.spec(4096)
			x.mustCreate(s)
			x.h.failSync = map[guard.Name]error{g: errors.New("EIO")}
			x.open()
			ref, err := x.grow(s, growTarget)
			require.ErrorIs(t, err, ErrInDoubt)
			assert.Equal(t, string(HoldFsyncError), ReasonOf(err))
			assert.NotNil(t, x.mustBinding(s).GetOpenResize())
			x.pools.SetState(true, false)
			assert.Equal(t, string(HoldPoolNotReady), x.bootRefusal(s), "the latched pool refuses the boot")
			_, err = x.grow(s, 2*growTarget)
			assert.Equal(t, ReasonGrowInDoubt, ReasonOf(err))

			x.restart()
			op, _ := x.op(ref)
			assert.Equal(t, pb.StorageSubStep_STORAGE_SUB_STEP_DONE, op.GetSubStep())
			br := x.mustBinding(s)
			assert.Nil(t, br.GetOpenResize())
			assert.Equal(t, uint64(2), br.GetReadyGen())
			assert.Equal(t, uint64(2), x.readyOf(s).Gen)
			assert.Equal(t, uint64(growTarget), rootMin(x.readyOf(s)))
			x.requireVerified(s)
			assert.False(t, x.bootRefusedByGrow(s), "the VM boots")
			reached, err := x.goal(ref, s, growTarget)
			require.NoError(t, err)
			assert.True(t, reached)
		})
	}
}

// A hard hold (a generation that fits no case, a frozen enrolment, an online
// disk below its target) stays held through recovery and blocks the grow and
// the boot; only a fenced delete resolves it (guards storage-grow-hold-hard,
// storage-grow-open-resize, storage-boot-grow-open).
func TestGrowHardHoldStaysHeld(t *testing.T) {
	x := newBx(t)
	s := x.spec(4096)
	x.mustCreate(s)
	ref := x.crashGrow(s, "after-grow-intent", growTarget, false)
	br := proto2(x.mustBinding(s))
	br.ReadyGen = 5
	x.putBinding(s, br)
	x.restart()
	op, _ := x.op(ref)
	require.Equal(t, pb.StorageSubStep_STORAGE_SUB_STEP_HOLD, op.GetSubStep())
	require.Equal(t, string(HoldReadyGenMismatch), op.GetHoldReason())
	x.restart()
	op, _ = x.op(ref)
	assert.Equal(t, pb.StorageSubStep_STORAGE_SUB_STEP_HOLD, op.GetSubStep(), "still held after another recovery")
	assert.Equal(t, string(HoldReadyGenMismatch), op.GetHoldReason())
	assert.NotNil(t, x.mustBinding(s).GetOpenResize())
	assert.True(t, x.bootRefusedByGrow(s))
	_, err := x.grow(s, 2*growTarget)
	assert.Equal(t, ReasonGrowInDoubt, ReasonOf(err))

	t.Run("never reopened even when the cause went away", func(t *testing.T) {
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
		x.putBinding(s, live) // the binding is live again; the hold is hard all the same
		x.restart()
		op, _ = x.op(ref)
		assert.Equal(t, pb.StorageSubStep_STORAGE_SUB_STEP_HOLD, op.GetSubStep(), "a hard hold needs an operator, not a recovery")
		assert.Equal(t, uint64(1), x.readyOf(s).Gen)
	})
	t.Run("frozen and online", func(t *testing.T) {
		x := newBx(t)
		s := x.spec(4096)
		x.mustCreate(s)
		fref := x.moveToFrozen(x.crashGrow(s, "after-grow-sync", growTarget, false))
		x.restart()
		x.restart()
		fop, _ := x.op(fref)
		assert.Equal(t, string(HoldFrozenResize), fop.GetHoldReason())
		assert.Equal(t, pb.StorageSubStep_STORAGE_SUB_STEP_HOLD, fop.GetSubStep())
		assert.True(t, x.bootRefusedByGrow(s))

		y := newBx(t)
		s2 := y.spec(4096)
		y.mustCreate(s2)
		oref, _ := y.runnable()
		require.ErrorIs(t, y.m.RecordOnlineGrow(context.Background(), oref, s2.VMUID, s2.BindingID, growTarget), ErrInDoubt)
		y.restart()
		oop, _ := y.op(oref)
		assert.Equal(t, string(HoldGrowSizeBelowTarget), oop.GetHoldReason())
		assert.Equal(t, pb.StorageSubStep_STORAGE_SUB_STEP_HOLD, oop.GetSubStep())
		assert.True(t, y.bootRefusedByGrow(s2))
	})
}

// The open-resize mark is set in the intent's transaction and cleared in the
// terminal's, whether done or not performed (guards storage-grow-marker-set,
// storage-grow-marker-cleared).
func TestGrowMarkerLifecycle(t *testing.T) {
	x := newBx(t)
	s := x.spec(4096)
	x.mustCreate(s)
	ref := x.crashGrow(s, "after-grow-intent", growTarget, false)
	br := x.mustBinding(s)
	require.NotNil(t, br.GetOpenResize())
	assert.Equal(t, ref.OpID, br.GetOpenResize().GetOpId())
	x.restart()
	assert.Nil(t, x.mustBinding(s).GetOpenResize(), "cleared by the not-performed terminal")
	assert.False(t, x.bootRefusedByGrow(s))

	_, err := x.grow(s, growTarget)
	require.NoError(t, err)
	assert.Nil(t, x.mustBinding(s).GetOpenResize(), "cleared by the done terminal")
	assert.False(t, x.bootRefusedByGrow(s))

	x.fence.set(false, errors.New("unknown"))
	_, err = x.grow(s, 2*growTarget)
	require.ErrorIs(t, err, executor.ErrNotPerformed)
	assert.Nil(t, x.mustBinding(s).GetOpenResize(), "cleared by a refusal after the intent")
}

// Recovery repairs a mark that disagrees with the resize records, which win
// (guard storage-grow-marker-reconcile).
func TestGrowMarkerReconciledFromRecords(t *testing.T) {
	x := newBx(t)
	s := x.spec(4096)
	x.mustCreate(s)
	ref, err := x.grow(s, growTarget)
	require.NoError(t, err)
	br := proto2(x.mustBinding(s))
	br.OpenResize = &pb.StorageOpRef{EnrolmentId: ref.EnrolmentID, OpId: ref.OpID}
	x.putBinding(s, br)
	assert.True(t, x.bootRefusedByGrow(s), "a stale mark blocks")
	x.restart()
	assert.Nil(t, x.mustBinding(s).GetOpenResize(), "the finished record wins")
	assert.False(t, x.bootRefusedByGrow(s))

	y := newBx(t)
	s2 := y.spec(4096)
	y.mustCreate(s2)
	href := y.crashGrow(s2, "after-grow-intent", growTarget, false)
	br2 := proto2(y.mustBinding(s2))
	br2.ReadyGen = 5
	y.putBinding(s2, br2)
	y.restart() // held, hard
	br2 = proto2(y.mustBinding(s2))
	br2.OpenResize = nil
	y.putBinding(s2, br2)
	y.restart()
	got := y.mustBinding(s2).GetOpenResize()
	require.NotNil(t, got, "the held record wins: the mark is set again")
	assert.Equal(t, href.OpID, got.GetOpId())
}
