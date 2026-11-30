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
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/journal/journalpb"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/fsx"
)

// A bump writes the next epoch's marker, naming the operation, its step and
// its last record, and commits the terminal with the epoch; a restart finds
// the pool consistent.
func TestBumpCommitsTerminalWithEpoch(t *testing.T) {
	h := newHx(t)
	h.register()
	h.resetEvents()
	ref, e, err := h.bump()
	require.NoError(t, err)
	assert.Equal(t, uint64(2), e)
	mk := h.markerOnDisk()
	assert.Equal(t, uint64(2), mk.Epoch)
	assert.Equal(t, ref.OpID, mk.OpID)
	assert.Equal(t, uint16(1), mk.Step)
	assert.Equal(t, h.op(ref, 1).GetLastSeq(), mk.JournalSeq)
	assert.Equal(t, pb.StorageSubStep_STORAGE_SUB_STEP_DONE, h.op(ref, 1).GetSubStep())
	rec := h.rec()
	assert.Equal(t, uint64(2), rec.GetEpochHw())
	assert.True(t, mk.sameWriter(rec.GetLastMarker()))
	assert.Equal(t, uint64(2), h.status().EpochHW)

	evs := h.trace()
	requireSyncPoints(t, evs, guard.PoolSyncMarker, 1)
	requireSyncPoints(t, evs, guard.PoolSyncMarkerRoot, 1)
	requireSyncPoints(t, evs, guard.PoolSyncMarkerPrealloc, 1)
	rootSync := indexAfter(evs, "sync:"+string(guard.PoolSyncMarkerRoot), 0)
	assert.Greater(t, indexAfter(evs, "commit:bump", 0), rootSync, "the terminal commits after the pool root fsync")

	h.open()
	h.m.RecoveryDone()
	assert.Equal(t, ReasonReady, h.status().Reason, h.status().Detail)
	_, e, err = h.bump()
	require.NoError(t, err)
	assert.Equal(t, uint64(3), e)
}

// A pool that is not ready refuses a bump and writes nothing (guard
// pool-bump-ready).
func TestBumpRefusedWhenNotReady(t *testing.T) {
	h := newHx(t)
	h.register()
	h.open() // recovering again
	before, err := os.ReadFile(filepath.Join(h.dir, MarkerName))
	require.NoError(t, err)
	_, _, err = h.bump()
	assert.Equal(t, ReasonRecovering, ReasonOf(err))
	after, err := os.ReadFile(filepath.Join(h.dir, MarkerName))
	require.NoError(t, err)
	assert.Equal(t, before, after)
	assert.Equal(t, uint64(1), h.rec().GetEpochHw())
}

// A recovery bump (BumpRequest.Recovery) is admitted while the pool's
// start-up recovery runs, so that recovery can complete an operation it
// rolls forward; it is refused while a forward repair is pending (that
// operation must absorb the marker first) and on a pool that is not
// recovering (guard pool-bump-ready).
func TestRecoveryBump(t *testing.T) {
	h := newHx(t)
	h.register()
	h.h.crash = func(p string) bool { return p == "before-terminal-commit" }
	h.open()
	h.m.RecoveryDone()
	ref, _, err := h.bump()
	require.ErrorIs(t, err, errCrashed)
	h.h.crash = nil
	h.open() // recovering, with a forward repair pending

	recoveryBump := func() error {
		r, sub := h.putOp(testPool, pb.StorageSubStep_STORAGE_SUB_STEP_PUBLISHED)
		done := h.setOpStep(r, sub, pb.StorageSubStep_STORAGE_SUB_STEP_DONE, nil)
		_, err := h.m.Bump(context.Background(), testPool, BumpRequest{Ref: r, Step: sub, Recovery: true,
			Terminal: func(tx *journal.Tx) error { return done(tx, "") }})
		return err
	}
	assert.Equal(t, ReasonRecovering, ReasonOf(recoveryBump()), "refused while a repair is pending")
	hold := h.setOpStep(ref, 1, pb.StorageSubStep_STORAGE_SUB_STEP_DONE, nil)
	require.NoError(t, h.m.CommitRepair(context.Background(), testPool, ref, 1, func(tx *journal.Tx) error { return hold(tx, "") }))

	h.open() // recovering, no repair
	_, _, err = h.bump()
	assert.Equal(t, ReasonRecovering, ReasonOf(err), "an ordinary bump waits for the end of recovery")
	require.NoError(t, recoveryBump())
	assert.Equal(t, uint64(3), h.rec().GetEpochHw())
}

// A marker changed under the running agent latches MARKER_CHANGED: nothing
// is written to the pool, the operation holds, the fault is committed and
// stays recorded across a restart; ack-fault refuses it and reregister
// clears it (guards pool-marker-reread, pool-fault-committed).
func TestMarkerChangedUnderAgent(t *testing.T) {
	h := newHx(t)
	h.register()
	mk := h.markerOnDisk()
	mk.EnrolmentID, mk.OpID, mk.Step = rid(), rid(), 9 // same epoch, another writer
	h.writeMarkerFile(mk)
	tampered, err := os.ReadFile(filepath.Join(h.dir, MarkerName))
	require.NoError(t, err)

	ref, sub := h.putOp(testPool, pb.StorageSubStep_STORAGE_SUB_STEP_PUBLISHED)
	var holds []string
	_, err = h.m.Bump(context.Background(), testPool, BumpRequest{Ref: ref, Step: sub,
		Terminal: func(*journal.Tx) error { t.Fatal("no terminal after a changed marker"); return nil },
		Hold:     h.setOpStep(ref, sub, pb.StorageSubStep_STORAGE_SUB_STEP_HOLD, &holds)})
	require.ErrorIs(t, err, ErrInDoubt)
	assert.Equal(t, ReasonMarkerChanged, ReasonOf(err))
	assert.Equal(t, ReasonMarkerChanged, h.status().Reason)
	assert.Equal(t, []string{HoldMarkerChanged}, holds)
	now, err := os.ReadFile(filepath.Join(h.dir, MarkerName))
	require.NoError(t, err)
	assert.Equal(t, tampered, now, "nothing is written to the pool")
	assert.Equal(t, uint64(1), h.rec().GetEpochHw())
	assert.Equal(t, pb.StorageFaultKind_STORAGE_FAULT_KIND_MARKER_CHANGED, h.rec().GetFault().GetKind())

	_, _, err = h.bump()
	assert.Error(t, err, "the latched pool refuses the next bump")

	h.open()
	h.m.RecoveryDone()
	// At start the epoch rule comes before the latched fault: a marker of
	// another writer at the store's epoch is MARKER_INVALID.
	assert.Equal(t, ReasonMarkerInvalid, h.status().Reason)
	assert.Equal(t, pb.StorageFaultKind_STORAGE_FAULT_KIND_MARKER_CHANGED, h.rec().GetFault().GetKind(), "the fault stays recorded")

	err = h.m.AckFault(context.Background(), testPeer, testPool)
	assert.Equal(t, ReasonMarkerChanged, ReasonOf(err), "a changed marker is not acknowledged away")
	require.NoError(t, h.m.Reregister(context.Background(), testPeer, testPool, ReregisterOptions{ConfirmOpsLost: true, TakeOver: TakeOver{}}))
	h.m.RecoveryDone()
	assert.Equal(t, ReasonReady, h.status().Reason, h.status().Detail)
}

// Scenario: the pool-root fsync fails after the marker rename. The fault
// commit absorbs the new epoch (the marker may be durable); the pool stays
// latched across a restart; ack-fault releases it and the next start is
// consistent, never JOURNAL_LOST (guards pool-epoch-absorb,
// pool-fault-sticky, pool-sync-ack-root).
func TestRootFsyncFaultAfterRenameIsAbsorbed(t *testing.T) {
	h := newHx(t)
	h.register()
	h.h.failSync = map[guard.Name]error{guard.PoolSyncMarkerRoot: syscall.EIO}
	h.open()
	h.m.RecoveryDone()
	ref, sub := h.putOp(testPool, pb.StorageSubStep_STORAGE_SUB_STEP_PUBLISHED)
	var holds []string
	_, err := h.m.Bump(context.Background(), testPool, BumpRequest{Ref: ref, Step: sub,
		Hold: h.setOpStep(ref, sub, pb.StorageSubStep_STORAGE_SUB_STEP_HOLD, &holds)})
	require.ErrorIs(t, err, ErrInDoubt)
	assert.Equal(t, []string{HoldFsyncError}, holds)
	assert.Equal(t, ReasonFsyncFault, h.status().Reason)
	rec := h.rec()
	assert.Equal(t, uint64(2), rec.GetEpochHw(), "the new epoch is absorbed with the fault")
	assert.True(t, rec.GetLastMarker().GetRenameUnconfirmed())
	assert.Equal(t, uint64(1), rec.GetLastMarker().GetPrevious().GetEpoch())
	assert.Equal(t, pb.StorageFaultKind_STORAGE_FAULT_KIND_FSYNC_ERROR, rec.GetFault().GetKind())
	assert.Equal(t, uint64(2), h.markerOnDisk().Epoch)

	h.h.failSync = nil
	h.open()
	h.m.RecoveryDone()
	assert.Equal(t, ReasonFsyncFault, h.status().Reason, "the fault is sticky across a restart")

	h.resetEvents()
	require.NoError(t, h.m.AckFault(context.Background(), testPeer, testPool))
	evs := h.trace()
	requireSyncPoints(t, evs, guard.PoolSyncAckRoot, 1)
	assert.Greater(t, indexAfter(evs, "commit:ack", 0), indexAfter(evs, "sync:"+string(guard.PoolSyncAckRoot), 0))
	assert.Equal(t, ReasonReady, h.status().Reason, h.status().Detail)
	rec = h.rec()
	assert.Nil(t, rec.GetFault())
	assert.False(t, rec.GetLastMarker().GetRenameUnconfirmed())

	h.open()
	h.m.RecoveryDone()
	assert.Equal(t, ReasonReady, h.status().Reason, "no JOURNAL_LOST after the acknowledgement")
	_, e, err := h.bump()
	require.NoError(t, err)
	assert.Equal(t, uint64(3), e)
}

// Scenario: the rename itself was not durable (the pool shows the previous
// marker after power loss). The pool stays latched; ack-fault reconciles the
// store to the marker on the pool, keeping the high-water mark, and the next
// bump succeeds without MARKER_CHANGED (guard pool-ack-reconcile).
func TestAckReconcilesLostRename(t *testing.T) {
	h := newHx(t)
	h.register()
	old, err := os.ReadFile(filepath.Join(h.dir, MarkerName))
	require.NoError(t, err)
	h.h.failSync = map[guard.Name]error{guard.PoolSyncMarkerRoot: syscall.EIO}
	h.open()
	h.m.RecoveryDone()
	_, _, err = h.bump()
	require.ErrorIs(t, err, ErrInDoubt)
	require.NoError(t, os.WriteFile(filepath.Join(h.dir, MarkerName), old, 0o644)) // the rename is lost

	h.h.failSync = nil
	h.open()
	h.m.RecoveryDone()
	assert.Equal(t, ReasonFsyncFault, h.status().Reason)
	require.NoError(t, h.m.AckFault(context.Background(), testPeer, testPool))
	rec := h.rec()
	assert.Equal(t, uint64(2), rec.GetEpochHw(), "the high-water mark is kept")
	assert.Equal(t, uint64(1), rec.GetLastMarker().GetEpoch(), "the store follows the marker on the pool")
	assert.Nil(t, rec.GetFault())
	assert.Equal(t, ReasonReady, h.status().Reason, h.status().Detail)
	_, e, err := h.bump()
	require.NoError(t, err, "no MARKER_CHANGED after the reconciliation")
	assert.Equal(t, uint64(3), e, "epochs may skip, never repeat")
	var reconciled bool
	for _, ev := range h.auditEvents() {
		reconciled = reconciled || (ev.Event == "reconcile" && ev.Peer != nil)
	}
	assert.True(t, reconciled, "the reconciliation is audited with the operator")
}

// A reconciliation whose fault was already acknowledged (a crash in the
// middle of an acknowledgement) is done at start-up.
func TestStartupReconcilesAcknowledgedLostRename(t *testing.T) {
	h := newHx(t)
	h.register()
	rec := h.rec()
	prev := rec.GetLastMarker()
	next := clonePool(rec)
	mk := h.markerOnDisk()
	mk.Epoch, mk.EnrolmentID, mk.OpID, mk.Step = 2, h.enrol, rid(), 1
	next.EpochHw, next.LastMarker = 2, unconfirmed(mk, prev)
	h.update(func(tx *journal.Tx) error { return storage.PutPool(tx, testPool, next) })
	h.open()
	h.m.RecoveryDone()
	assert.Equal(t, ReasonReady, h.status().Reason, h.status().Detail)
	assert.Equal(t, uint64(1), h.rec().GetLastMarker().GetEpoch())
	_, e, err := h.bump()
	require.NoError(t, err)
	assert.Equal(t, uint64(3), e)
}

// An fsync failure before the rename leaves the epoch unchanged and latches
// the fault.
func TestMarkerFsyncFaultBeforeRename(t *testing.T) {
	h := newHx(t)
	h.register()
	h.h.failSync = map[guard.Name]error{guard.PoolSyncMarker: syscall.EIO}
	h.open()
	h.m.RecoveryDone()
	_, _, err := h.bump()
	require.ErrorIs(t, err, ErrInDoubt)
	rec := h.rec()
	assert.Equal(t, uint64(1), rec.GetEpochHw())
	assert.False(t, rec.GetLastMarker().GetRenameUnconfirmed())
	assert.NotNil(t, rec.GetFault())
	assert.Equal(t, uint64(1), h.markerOnDisk().Epoch)
	h.h.failSync = nil
	h.open()
	h.m.RecoveryDone()
	assert.Equal(t, ReasonFsyncFault, h.status().Reason)
}

// Scenario: a crash between the marker bump and the terminal commit, then a
// transient error during the repair. The start-up table repairs forward; the
// repair's first commit, a hold, absorbs the marker; the next start is
// consistent (guards pool-epoch-repair-check, pool-epoch-absorb-repair).
func TestCrashBetweenBumpAndTerminalRepairsForward(t *testing.T) {
	h := newHx(t)
	h.register()
	h.h.crash = func(p string) bool { return p == "before-terminal-commit" }
	h.open()
	h.m.RecoveryDone()
	ref, _, err := h.bump()
	require.ErrorIs(t, err, errCrashed)
	h.h.crash = nil
	h.open()
	h.m.RecoveryDone()
	st := h.status()
	assert.Equal(t, ReasonRecovering, st.Reason, "the repair keeps the pool recovering")
	rr, ok := h.m.RepairPending(testPool)
	require.True(t, ok)
	assert.Equal(t, ref.OpID, rr.Ref.OpID)
	assert.Equal(t, uint16(1), rr.Step)

	require.ErrorIs(t, h.m.CommitRepair(context.Background(), testPool, opstore.OpRef{EnrolmentID: h.enrol, OpID: rid()}, 1, nil), ErrNoRepair)
	hold := h.setOpStep(ref, 1, pb.StorageSubStep_STORAGE_SUB_STEP_HOLD, nil)
	require.NoError(t, h.m.CommitRepair(context.Background(), testPool, ref, 1, func(tx *journal.Tx) error { return hold(tx, "vmm_evidence_unknown") }))
	assert.Equal(t, ReasonReady, h.status().Reason)
	assert.Equal(t, uint64(2), h.rec().GetEpochHw())

	h.open()
	h.m.RecoveryDone()
	assert.Equal(t, ReasonReady, h.status().Reason, "the next start is consistent")
}

// RecordFault latches and commits a fault met by another storage operation.
func TestRecordFault(t *testing.T) {
	h := newHx(t)
	h.register()
	require.NoError(t, h.m.RecordFault(context.Background(), testPool, opstore.OpRef{EnrolmentID: h.enrol, OpID: rid()}, errors.New("EIO")))
	assert.Equal(t, ReasonFsyncFault, h.status().Reason)
	h.open()
	assert.Equal(t, ReasonFsyncFault, h.status().Reason)
	require.NoError(t, h.m.AckFault(context.Background(), testPeer, testPool))
	h.m.RecoveryDone()
	assert.Equal(t, ReasonReady, h.status().Reason)
}

// ack-fault refusals.
func TestAckFaultRefusals(t *testing.T) {
	h := newHx(t)
	h.register()
	err := h.m.AckFault(context.Background(), testPeer, testPool)
	assert.Equal(t, ReasonRefused, ReasonOf(err), "no fault")

	require.NoError(t, h.m.RecordFault(context.Background(), testPool, opstore.OpRef{}, errors.New("EIO")))
	h.update(func(tx *journal.Tx) error {
		return storage.PutBinding(tx, "vm-a", rid(), &pb.StorageBinding{Pool: testPool, State: pb.StorageBindingState_STORAGE_BINDING_STATE_LIVE})
	})
	err = h.m.AckFault(context.Background(), testPeer, testPool)
	assert.Equal(t, ReasonRefused, ReasonOf(err), "bindings need their verification pass")
	assert.NotNil(t, h.rec().GetFault())

	h2 := newHx(t)
	h2.register()
	require.NoError(t, h2.m.RecordFault(context.Background(), testPool, opstore.OpRef{}, errors.New("EIO")))
	h2.h.failSync = map[guard.Name]error{guard.PoolSyncAckRoot: syscall.EIO}
	h2.open()
	require.Error(t, h2.m.AckFault(context.Background(), testPeer, testPool))
	assert.NotNil(t, h2.rec().GetFault(), "a failed acknowledgement keeps the fault")
	assert.True(t, bytes.Equal(h2.rec().GetLastMarker().GetOpId(), nil))
}

// A recorded MARKER_CHANGED fault keeps the pool down at every start, even
// when the marker on the pool matches the store again (guard
// pool-fault-sticky).
func TestMarkerChangedFaultIsSticky(t *testing.T) {
	h := newHx(t)
	h.register()
	orig, err := os.ReadFile(filepath.Join(h.dir, MarkerName))
	require.NoError(t, err)
	mk := h.markerOnDisk()
	mk.HostID = "host-9"
	h.writeMarkerFile(mk)
	_, _, err = h.bump()
	require.ErrorIs(t, err, ErrInDoubt)
	require.NoError(t, os.WriteFile(filepath.Join(h.dir, MarkerName), orig, 0o644))
	h.open()
	h.m.RecoveryDone()
	assert.Equal(t, ReasonMarkerChanged, h.status().Reason)
}

// An fsync error during registration, re-registration or adoption is
// committed as a pool fault: the command is refused until the fault is
// acknowledged, then finishes (guard pool-admin-fault-committed).
func TestAdminCommandFsyncFaultIsRecorded(t *testing.T) {
	ctx := context.Background()
	t.Run("register", func(t *testing.T) {
		h := newHx(t)
		h.h.failSync = map[guard.Name]error{guard.PoolSyncRegisterSubdirs: syscall.EIO}
		h.open()
		require.ErrorIs(t, h.m.Register(ctx, testPeer, testPool, h.dir), fsx.ErrFaulted)
		assert.Equal(t, pb.StorageFaultKind_STORAGE_FAULT_KIND_FSYNC_ERROR, h.rec().GetFault().GetKind())
		h.h.failSync = nil
		h.open()
		assert.Equal(t, ReasonFsyncFault, ReasonOf(h.m.Register(ctx, testPeer, testPool, h.dir)))
		require.NoError(t, h.m.AckFault(ctx, testPeer, testPool))
		h.register()
	})
	t.Run("reregister", func(t *testing.T) {
		h := newHx(t)
		h.register()
		h.h.failSync = map[guard.Name]error{guard.PoolSyncMarker: syscall.EIO}
		h.open()
		require.ErrorIs(t, h.m.Reregister(ctx, testPeer, testPool, ReregisterOptions{ConfirmOpsLost: true}), fsx.ErrFaulted)
		assert.NotNil(t, h.rec().GetFault())
		h.h.failSync = nil
		h.open()
		assert.Equal(t, ReasonFsyncFault, ReasonOf(h.m.Reregister(ctx, testPeer, testPool, ReregisterOptions{ConfirmOpsLost: true})))
		require.NoError(t, h.m.AckFault(ctx, testPeer, testPool))
		require.NoError(t, h.m.Reregister(ctx, testPeer, testPool, ReregisterOptions{ConfirmOpsLost: true}))
		h.m.RecoveryDone()
		assert.Equal(t, ReasonReady, h.status().Reason, h.status().Detail)
	})
	t.Run("adopt", func(t *testing.T) {
		h, _ := adoptFx(t, map[string][]string{"vm-a": {bindA}})
		h.h.failSync = map[guard.Name]error{guard.PoolSyncPurgeTrash: syscall.EIO}
		h.open()
		_, err := h.m.Adopt(ctx, testPeer, testPool, true, TakeOver{})
		require.ErrorIs(t, err, fsx.ErrFaulted)
		assert.NotNil(t, h.rec().GetFault())
		h.h.failSync = nil
		h.open()
		_, err = h.m.Adopt(ctx, testPeer, testPool, true, TakeOver{})
		assert.Equal(t, ReasonFsyncFault, ReasonOf(err))
		require.NoError(t, h.m.AckFault(ctx, testPeer, testPool))
		_, err = h.m.Adopt(ctx, testPeer, testPool, true, TakeOver{})
		require.NoError(t, err)
		h.m.RecoveryDone()
		assert.Equal(t, ReasonReady, h.status().Reason, h.status().Detail)
	})
	t.Run("adopt before its intent", func(t *testing.T) {
		h, _ := adoptFx(t, map[string][]string{"vm-a": {bindA}})
		require.NoError(t, os.RemoveAll(filepath.Join(h.dir, "snaps")))
		h.h.failSync = map[guard.Name]error{guard.PoolSyncRegisterSubdirs: syscall.EIO}
		h.open()
		_, err := h.m.Adopt(ctx, testPeer, testPool, true, TakeOver{})
		require.ErrorIs(t, err, fsx.ErrFaulted)
		assert.NotNil(t, h.rec().GetFault(), "a placeholder record carries the fault")
		h.h.failSync = nil
		h.open()
		err = h.m.Register(ctx, testPeer, testPool, h.dir)
		assert.Equal(t, ReasonFsyncFault, ReasonOf(err))
		require.NoError(t, h.m.AckFault(ctx, testPeer, testPool))
		err = h.m.Register(ctx, testPeer, testPool, h.dir)
		assert.Equal(t, ReasonRefused, ReasonOf(err), "a registration does not overwrite another store's marker")
		_, err = h.m.Adopt(ctx, testPeer, testPool, true, TakeOver{})
		require.NoError(t, err)
	})
}

// A pool whose storage recovery failed stays not ready through
// RecoveryDone (RECOVERY_FAILED), still admits recovery work (its root and a
// recovery bump) so that the recovery can run again, and becomes ready once
// that succeeds (guard pool-recovery-failed-kept).
func TestRecoveryFailedKeepsPoolNotReady(t *testing.T) {
	h := newHx(t)
	h.register()
	h.open() // recovering
	h.m.MarkRecoveryFailed(testPool, "bindings")
	h.m.RecoveryDone()
	st := h.status()
	assert.False(t, st.Ready)
	assert.Equal(t, ReasonRecoveryFailed, st.Reason)
	_, err := h.m.Root(testPool, false)
	assert.Equal(t, ReasonRecoveryFailed, ReasonOf(err))
	_, err = h.m.Root(testPool, true)
	require.NoError(t, err, "recovery may run again")
	r, sub := h.putOp(testPool, pb.StorageSubStep_STORAGE_SUB_STEP_PUBLISHED)
	done := h.setOpStep(r, sub, pb.StorageSubStep_STORAGE_SUB_STEP_DONE, nil)
	_, err = h.m.Bump(context.Background(), testPool, BumpRequest{Ref: r, Step: sub, Recovery: true,
		Terminal: func(tx *journal.Tx) error { return done(tx, "") }})
	require.NoError(t, err)
	h.m.MarkRecovered(testPool)
	assert.True(t, h.status().Ready)
	h.m.MarkRecoveryFailed(testPool, "late")
	assert.True(t, h.status().Ready, "a ready pool is not marked failed")
}

// An administration command (here a refused ack-fault) re-evaluates the
// pool; a pool whose storage recovery failed stays RECOVERY_FAILED through
// it, never READY, until the recovery succeeds (guard
// pool-recovery-needed-sticky).
func TestAdminCommandKeepsRecoveryFailed(t *testing.T) {
	h := newHx(t)
	h.register()
	h.open()
	h.m.MarkRecoveryFailed(testPool, "bindings")
	h.m.RecoveryDone()
	err := h.m.AckFault(context.Background(), testPeer, testPool)
	require.Error(t, err)
	st := h.status()
	assert.False(t, st.Ready)
	assert.Equal(t, ReasonRecoveryFailed, st.Reason)
	assert.Equal(t, "bindings", st.Detail)
	h.m.MarkRecovered(testPool)
	assert.True(t, h.status().Ready)
	_ = h.m.AckFault(context.Background(), testPeer, testPool)
	assert.True(t, h.status().Ready, "a recovered pool re-evaluates to READY")
}

// A pool whose storage recovery failed while its forward repair is pending
// stays RECOVERY_FAILED through an administration command (so the retry still
// finds it), and committing the repair keeps it failed until MarkRecovered.
func TestRecoveryFailedWithPendingRepair(t *testing.T) {
	h := newHx(t)
	h.register()
	h.h.crash = func(p string) bool { return p == "before-terminal-commit" }
	h.open()
	h.m.RecoveryDone()
	ref, _, err := h.bump()
	require.ErrorIs(t, err, errCrashed)
	h.h.crash = nil
	h.open()
	h.m.MarkRecoveryFailed(testPool, "bindings")
	h.m.RecoveryDone()
	require.Equal(t, ReasonRecoveryFailed, h.status().Reason)
	_ = h.m.AckFault(context.Background(), testPeer, testPool)
	st := h.status()
	assert.False(t, st.Ready)
	assert.Equal(t, ReasonRecoveryFailed, st.Reason, "an administration command keeps the failure while the repair is pending")
	_, ok := h.m.RepairPending(testPool)
	require.True(t, ok)

	hold := h.setOpStep(ref, 1, pb.StorageSubStep_STORAGE_SUB_STEP_HOLD, nil)
	require.NoError(t, h.m.CommitRepair(context.Background(), testPool, ref, 1, func(tx *journal.Tx) error { return hold(tx, "vmm_evidence_unknown") }))
	assert.Equal(t, ReasonRecoveryFailed, h.status().Reason, "committing the repair does not make a failed pool ready")
	h.m.MarkRecovered(testPool)
	assert.True(t, h.status().Ready)
}
