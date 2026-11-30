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
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/projectbeskar/virtrigaud/internal/agent/executor"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/journal/journalpb"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage"
)

// crashCreate runs a create that stops at the crash point.
func (x *bx) crashCreate(s *BindingSpec, point string) StepRef {
	x.t.Helper()
	x.h.crash = func(p string) bool { return p == point }
	x.open()
	ref, err := x.create(s)
	require.ErrorIs(x.t, err, errCrashed, point)
	x.h.crash = nil
	return ref
}

// Every create crash point recovers to exactly one of: published and live
// (the publish was recorded) or nothing at all (it was not): the recovery
// rows of the create, with the step's inspection agreeing.
func TestCreateCrashRecovery(t *testing.T) {
	for _, c := range []struct {
		point     string
		published bool
	}{
		{"after-intent", false},
		{"after-staging-mkdir", false},
		{"after-staging-files", false},
		{"after-staged", false},
		{"after-publishing", true},
		{"after-publish-rename", true},
		{"after-publish-sync", true},
	} {
		t.Run(c.point, func(t *testing.T) {
			x := newBx(t)
			s := x.spec(8192)
			ref := x.crashCreate(s, c.point)
			x.restart()
			op, ok := x.op(ref)
			require.True(t, ok)
			ev, err := x.m.ResolvePrepare(context.Background(), ref)
			require.NoError(t, err)
			_, live := x.binding(s.VMUID, s.BindingID)
			if c.published {
				assert.Equal(t, pb.StorageSubStep_STORAGE_SUB_STEP_DONE, op.GetSubStep())
				assert.Equal(t, executor.EvidencePresent, ev)
				assert.True(t, live)
				v, err := x.m.Verify(context.Background(), s.VMUID, s.BindingID)
				require.NoError(t, err)
				assert.True(t, v.Verified, v.Detail)
			} else {
				assert.Equal(t, pb.StorageSubStep_STORAGE_SUB_STEP_NOT_PERFORMED, op.GetSubStep())
				assert.Equal(t, executor.EvidenceAbsent, ev)
				assert.False(t, live)
				assert.NoDirExists(t, x.bindingDir(s))
				assert.ErrorIs(t, x.m.PrepareBinding(context.Background(), ref, nil), executor.ErrNotPerformed, "a re-run reads not performed")
			}
			assert.Empty(t, x.names("staging"))
		})
	}
}

// A crash between the marker bump and the terminal: the pool names the
// operation for a forward repair, and its first recovery commit (the
// terminal) goes through the repair, absorbing the marker.
func TestCreateRepairForward(t *testing.T) {
	x := newBx(t)
	s := x.spec(4096)
	x.pools.smu.Lock()
	x.pools.bumpCrash = true
	x.pools.smu.Unlock()
	ref, err := x.create(s)
	require.ErrorIs(t, err, errCrashed)
	x.pools.smu.Lock()
	x.pools.bumpCrash = false
	x.pools.smu.Unlock()
	x.restart()
	assert.Equal(t, 1, x.pools.repairs)
	op, _ := x.op(ref)
	assert.Equal(t, pb.StorageSubStep_STORAGE_SUB_STEP_DONE, op.GetSubStep())
	_, live := x.binding(s.VMUID, s.BindingID)
	assert.True(t, live)
}

// A failed bump holds the create (written by the pool layer): in doubt.
func TestCreateBumpFaultHolds(t *testing.T) {
	x := newBx(t)
	x.pools.smu.Lock()
	x.pools.bumpFault = os.ErrInvalid
	x.pools.smu.Unlock()
	ref, err := x.create(x.spec(4096))
	require.ErrorIs(t, err, ErrInDoubt)
	assert.Equal(t, "fsync_error", ReasonOf(err))
	op, _ := x.op(ref)
	assert.Equal(t, pb.StorageSubStep_STORAGE_SUB_STEP_HOLD, op.GetSubStep())
}

// A recorded publish whose staging and published binding are both gone
// holds, never declared not performed and never re-created (guard
// storage-positive-evidence).
func TestRecoveryHoldsUnverifiablePublish(t *testing.T) {
	x := newBx(t)
	s := x.spec(4096)
	ref := x.crashCreate(s, "after-publishing")
	require.NoError(t, os.RemoveAll(x.path("staging", stagingName(s.VMUID, s.BindingID, ref.OpID))))
	x.restart()
	op, _ := x.op(ref)
	assert.Equal(t, pb.StorageSubStep_STORAGE_SUB_STEP_HOLD, op.GetSubStep())
	assert.Equal(t, string(HoldPublishUnverifiable), op.GetHoldReason())
	ev, err := x.m.ResolvePrepare(context.Background(), ref)
	require.NoError(t, err)
	assert.Equal(t, executor.EvidenceUnknown, ev)
}

// A publish recorded over a tombstone (impossible with the atomic check;
// defensive) is discarded, not rolled forward.
func TestRecoveryDiscardsTombstonedPublish(t *testing.T) {
	x := newBx(t)
	s := x.spec(4096)
	ref := x.crashCreate(s, "after-publishing")
	x.tombstone(s.VMUID, s.BindingID)
	x.restart()
	op, _ := x.op(ref)
	assert.Equal(t, pb.StorageSubStep_STORAGE_SUB_STEP_NOT_PERFORMED, op.GetSubStep())
	assert.Equal(t, ReasonBindingTombstoned, op.GetHoldReason())
	assert.NoDirExists(t, x.bindingDir(s))
	assert.Empty(t, x.names("staging"))
}

// moveToFrozen re-keys a storage operation under an enrolment that is not
// the active one, as a re-enrolment leaves a predecessor's operation.
func (x *bx) moveToFrozen(ref StepRef) StepRef {
	x.t.Helper()
	frozen := StepRef{EnrolmentID: rid(), OpID: ref.OpID, Step: ref.Step}
	_, err := x.j.Update(context.Background(), func(tx *journal.Tx) error {
		op, _, err := storage.GetOp(tx, ref.opRef(), ref.Step)
		if err != nil {
			return err
		}
		op.EnrolmentId = frozen.EnrolmentID
		if err := storage.PutOp(tx, frozen.opRef(), frozen.Step, op); err != nil {
			return err
		}
		return storage.DeleteOp(tx, ref.opRef(), ref.Step)
	})
	require.NoError(x.t, err)
	return frozen
}

// An operation of a frozen enrolment never has its publish rolled forward:
// a staging-only publish holds (guard storage-frozen-no-roll-forward); a
// published one is only recorded.
func TestRecoveryFrozenEnrolment(t *testing.T) {
	x := newBx(t)
	s := x.spec(4096)
	ref := x.moveToFrozen(x.crashCreate(s, "after-publishing"))
	x.restart()
	op, _ := x.op(ref)
	assert.Equal(t, pb.StorageSubStep_STORAGE_SUB_STEP_HOLD, op.GetSubStep())
	assert.Equal(t, string(HoldFrozenPublish), op.GetHoldReason())
	assert.NoDirExists(t, x.bindingDir(s))

	s2 := x.spec(4096)
	ref2 := x.moveToFrozen(x.crashCreate(s2, "after-publish-sync"))
	x.restart()
	op2, _ := x.op(ref2)
	assert.Equal(t, pb.StorageSubStep_STORAGE_SUB_STEP_DONE, op2.GetSubStep())
}

// Every delete crash point recovers to the goal.
func TestDeleteCrashRecovery(t *testing.T) {
	for _, point := range []string{"after-delete-intent", "after-delete-rename", "before-delete-terminal"} {
		t.Run(point, func(t *testing.T) {
			x := newBx(t)
			s := x.spec(4096)
			x.mustCreate(s)
			x.h.crash = func(p string) bool { return p == point }
			x.open()
			ref, _ := x.runnable()
			require.ErrorIs(t, x.m.DeleteBinding(context.Background(), ref, s.VMUID, s.BindingID), errCrashed)
			x.restart()
			reached, err := x.m.DeleteGoal(context.Background(), ref, s.VMUID, s.BindingID)
			require.NoError(t, err)
			assert.True(t, reached)
			assert.NoDirExists(t, x.path("vms", s.VMUID))
			assert.Empty(t, x.names("trash"))
		})
	}
}

// Recovery removes staging no open create explains, collects trash with no
// open delete, keeps the trash of a held delete (guard
// storage-trash-gc-open-kept), and reports (never removes) a binding
// directory without a record.
func TestRecoveryGarbage(t *testing.T) {
	x := newBx(t)
	garbage := "vm-g." + hex.EncodeToString(rid()) + "." + hex.EncodeToString(rid())
	require.NoError(t, os.Mkdir(x.path("staging", garbage), 0o700))
	stray := hex.EncodeToString(rid())
	require.NoError(t, os.MkdirAll(x.path("trash", stray, "x"), 0o700))
	orphan := x.path("vms", "vm-orphan", hex.EncodeToString(rid()))
	require.NoError(t, os.MkdirAll(orphan, 0o700))

	// A held delete keeps its trash entry.
	s := x.spec(4096)
	x.mustCreate(s)
	x.h.crash = func(p string) bool { return p == "after-delete-rename" }
	x.open()
	ref, _ := x.runnable()
	require.ErrorIs(t, x.m.DeleteBinding(context.Background(), ref, s.VMUID, s.BindingID), errCrashed)
	_, err := x.j.Update(context.Background(), func(tx *journal.Tx) error {
		op, _, err := storage.GetOp(tx, ref.opRef(), ref.Step)
		if err != nil {
			return err
		}
		op.SubStep, op.HoldReason = pb.StorageSubStep_STORAGE_SUB_STEP_HOLD, string(HoldVMMEvidenceUnknown)
		return storage.PutOp(tx, ref.opRef(), ref.Step, op)
	})
	require.NoError(t, err)

	x.resetEvents()
	x.restart()
	assert.Empty(t, x.names("staging"))
	assert.Equal(t, []string{hex.EncodeToString(ref.OpID)}, x.names("trash"), "only the held delete's trash remains")
	assert.DirExists(t, orphan)
	assert.True(t, x.hasAudit("unexplained_entry", ""))
	requireOrder(t, x.trace(), []string{"fs:rmtree:staging/" + garbage, "sync:storage-sync-discard", "fs:rmtree:trash/" + stray, "sync:storage-sync-gc-trash"})
}

// Referenced and Traces see the entries that carry an op id.
func TestReferencedAndTraces(t *testing.T) {
	x := newBx(t)
	s := x.spec(4096)
	ref := x.crashCreate(s, "after-staged")
	ok, err := x.m.Referenced(context.Background(), testPool, ref.OpID)
	require.NoError(t, err)
	assert.True(t, ok)
	tr, err := x.m.Traces(context.Background(), executor.Operation{OpID: ref.OpID, VMUID: s.VMUID, BindingID: s.BindingID, Kind: createKind})
	require.NoError(t, err)
	assert.True(t, tr.Op)
	assert.False(t, tr.Placement)

	x.restart()
	ok, err = x.m.Referenced(context.Background(), testPool, ref.OpID)
	require.NoError(t, err)
	assert.False(t, ok)

	s2 := x.spec(4096)
	ref2 := x.mustCreate(s2)
	tr, err = x.m.Traces(context.Background(), executor.Operation{OpID: ref2.OpID, VMUID: s2.VMUID, BindingID: s2.BindingID, Kind: createKind})
	require.NoError(t, err)
	assert.True(t, tr.Op && tr.Placement)
	tr, err = x.m.Traces(context.Background(), executor.Operation{OpID: rid(), VMUID: "vm-none", BindingID: rid(), Kind: createKind})
	require.NoError(t, err)
	assert.False(t, tr.Found())

	x.pools.setState(false, false)
	_, err = x.m.Traces(context.Background(), executor.Operation{OpID: rid()})
	assert.Error(t, err, "a pool that cannot be scanned gives no retirement")
}

// The grow methods are part of the frozen API but not implemented: they do
// nothing and say so definitely; their goal is unknown, never false.
func TestGrowNotImplemented(t *testing.T) {
	x := newBx(t)
	ref, _ := x.runnable()
	err := x.m.GrowOffline(context.Background(), ref, "vm-a", rid(), 1<<30)
	require.ErrorIs(t, err, executor.ErrNotPerformed)
	assert.Equal(t, ReasonNotImplemented, ReasonOf(err))
	assert.ErrorIs(t, x.m.RecordOnlineGrow(context.Background(), ref, "vm-a", rid(), 1<<30), executor.ErrNotPerformed)
	_, err = x.m.GrowGoal(context.Background(), ref, "vm-a", rid(), 1<<30)
	assert.ErrorIs(t, err, ErrInDoubt)
	_, ok := x.op(ref)
	assert.False(t, ok, "nothing recorded")
}
