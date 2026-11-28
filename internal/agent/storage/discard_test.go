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

package storage_test

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/journal/journalpb"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage"
)

// reenrol replaces the active enrolment, which freezes the old one, and
// returns the new enrolment's id.
func (f *fx) reenrol() []byte {
	f.t.Helper()
	next := rid()
	require.NoError(f.t, f.s.Reenrol(context.Background(), opstore.Enrolment{HostID: "host-1", ID: next, ProviderUID: f.provider, StartEpoch: f.start + 1}))
	return next
}

func (f *fx) opsOf(enrolment []byte) int {
	f.t.Helper()
	n := 0
	f.view(func(tx *journal.Tx) error {
		return tx.ForEach(storage.BucketOps, storage.EnrolmentPrefix(enrolment), func(_, _ []byte) error { n++; return nil })
	})
	return n
}

func stagedFiles() []*pb.StorageFileIdentity {
	return []*pb.StorageFileIdentity{
		{Name: storage.RootDiskName, Ino: 11, BtimeNs: 1000, Stamp: "s/1", Size: 4096},
		{Name: storage.SeedName, Ino: 12, BtimeNs: 1001, Stamp: "s/2", Size: 512},
		{Name: "data-1.raw", Ino: 13, BtimeNs: 1002, Stamp: "s/3", Size: 8192},
	}
}

// A retired enrolment's discard folds each held or unfinished storage
// operation into its binding record, creating a held record for a create held
// before it published, and removes the finished ones. The record that explains
// a remnant outlives its owner.
func TestDiscardHook_FoldsHoldsAndDiscardsTerminal(t *testing.T) {
	f := newFx(t)
	old := f.enrol
	ref := func() opstore.OpRef { return opstore.OpRef{EnrolmentID: old, OpID: rid()} }
	live := pb.StorageBindingState_STORAGE_BINDING_STATE_LIVE

	// A: a hold on a live binding.
	vmA, bA, opA := "vm-a", rid(), ref()
	f.putBinding(vmA, bA, live)
	holdA := bindingOp(opRes, vmA, bA, hold)
	holdA.HoldReason = "fsync_error"
	f.putOp(opA, 1, holdA)

	// B: a create held before its binding record exists.
	vmB, bB, opB := "vm-b", rid(), ref()
	holdB := bindingOp(opCr, vmB, bB, hold)
	holdB.HoldReason = "publish_unverifiable"
	holdB.StagedIdentity = stagedFiles()
	f.putOp(opB, 0, holdB)

	// C and D: finished.
	vmC, bC, opC := "vm-c", rid(), ref()
	f.putOp(opC, 0, bindingOp(opCr, vmC, bC, done))
	f.putBinding(vmC, bC, live)
	opD := ref()
	f.putOp(opD, 0, bindingOp(opCr, "vm-d", rid(), notPerf))

	// E: unfinished, never held (start-up recovery resolves these, so this is
	// a defence).
	vmE, bE, opE := "vm-e", rid(), ref()
	stagedE := bindingOp(opCr, vmE, bE, staged)
	stagedE.StagedIdentity = stagedFiles()[:1]
	f.putOp(opE, 0, stagedE)

	// F: a hold on a binding whose delete began.
	vmF, bF, opF := "vm-f", rid(), ref()
	f.update(func(tx *journal.Tx) error {
		return storage.PutBinding(tx, vmF, bF, &pb.StorageBinding{Pool: "pool-a", State: pb.StorageBindingState_STORAGE_BINDING_STATE_DELETING})
	})
	holdF := bindingOp(opDel, vmF, bF, hold)
	holdF.HoldReason = "vmm_evidence_unknown"
	f.putOp(opF, 4, holdF)

	// An agent-internal operation is not an enrolment's and stays.
	internal := rid()
	f.update(func(tx *journal.Tx) error {
		return storage.PutInternalOp(tx, internal, &pb.StorageOp{Kind: pb.StorageOpKind_STORAGE_OP_KIND_CACHE_PUBLISH, SubStep: done})
	})

	f.reenrol()
	require.NoError(t, f.s.ConfirmFreeze(context.Background(), old))

	assert.Zero(t, f.opsOf(old), "the retired enrolment's storage operations are gone")

	a, ok := f.binding(vmA, bA)
	require.True(t, ok)
	assert.Equal(t, pb.StorageBindingState_STORAGE_BINDING_STATE_HELD, a.GetState())
	assert.Equal(t, "fsync_error", a.GetHold().GetReason())
	assert.Equal(t, opA.OpID, a.GetHold().GetOpRef().GetOpId())
	assert.Equal(t, old, a.GetHold().GetOpRef().GetEnrolmentId())

	b, ok := f.binding(vmB, bB)
	require.True(t, ok, "a create held before its binding record exists gets a held record")
	assert.Equal(t, pb.StorageBindingState_STORAGE_BINDING_STATE_HELD, b.GetState())
	assert.Equal(t, "pool-a", b.GetPool())
	assert.Equal(t, "publish_unverifiable", b.GetHold().GetReason())
	assert.Equal(t, opB.OpID, b.GetCreateOp().GetOpId())
	require.Len(t, b.GetFiles(), 3)
	assert.Equal(t, pb.StorageFileRole_STORAGE_FILE_ROLE_ROOT, b.GetFiles()[0].GetRole())
	assert.Equal(t, pb.StorageFileRole_STORAGE_FILE_ROLE_SEED, b.GetFiles()[1].GetRole())
	assert.Equal(t, pb.StorageFileRole_STORAGE_FILE_ROLE_DATA, b.GetFiles()[2].GetRole())
	assert.EqualValues(t, 11, b.GetFiles()[0].GetIno())
	assert.EqualValues(t, 1000, b.GetFiles()[0].GetBtimeNs())
	assert.EqualValues(t, 4096, b.GetFiles()[0].GetSizeMin())

	c, ok := f.binding(vmC, bC)
	require.True(t, ok)
	assert.Equal(t, live, c.GetState(), "a finished operation leaves its binding alone")
	assert.Nil(t, c.GetHold())

	e, ok := f.binding(vmE, bE)
	require.True(t, ok)
	assert.Equal(t, storage.ReasonUnfinishedAtDiscard, e.GetHold().GetReason())
	assert.Equal(t, pb.StorageBindingState_STORAGE_BINDING_STATE_HELD, e.GetState())

	fb, ok := f.binding(vmF, bF)
	require.True(t, ok)
	assert.Equal(t, pb.StorageBindingState_STORAGE_BINDING_STATE_DELETING, fb.GetState(), "a delete that began keeps its state")
	assert.Equal(t, "vmm_evidence_unknown", fb.GetHold().GetReason())

	f.view(func(tx *journal.Tx) error {
		_, ok, err := storage.GetInternalOp(tx, internal)
		assert.True(t, ok)
		return err
	})
}

// A failing hook postpones the discard: nothing of the enrolment is removed
// and the confirmation may be retried.
func TestDiscardHook_ErrorPostponesTheDiscard(t *testing.T) {
	f := newFx(t)
	old := f.enrol
	vm, b := "vm-a", rid()
	f.putOp(opstore.OpRef{EnrolmentID: old, OpID: rid()}, 0, bindingOp(opCr, vm, b, hold))
	f.reenrol()

	boom := errors.New("storage unavailable")
	real := f.hook
	f.hook = func(context.Context, []byte) error { return boom }
	err := f.s.ConfirmFreeze(context.Background(), old)
	require.ErrorIs(t, err, boom)
	assert.Equal(t, 1, f.opsOf(old), "nothing was removed")
	_, folded := f.binding(vm, b)
	assert.False(t, folded)

	f.hook = real
	require.NoError(t, f.s.ConfirmFreeze(context.Background(), old))
	assert.Zero(t, f.opsOf(old))
	h, folded := f.binding(vm, b)
	require.True(t, folded)
	assert.Equal(t, pb.StorageBindingState_STORAGE_BINDING_STATE_HELD, h.GetState())
}

// The hook runs only for a frozen enrolment: confirming the active one is
// refused and folds nothing.
func TestDiscardHook_NeverRunsForTheActiveEnrolment(t *testing.T) {
	f := newFx(t)
	calls := 0
	real := f.hook
	f.hook = func(ctx context.Context, id []byte) error { calls++; return real(ctx, id) }
	vm, b := "vm-a", rid()
	f.putOp(opstore.OpRef{EnrolmentID: f.enrol, OpID: rid()}, 0, bindingOp(opCr, vm, b, hold))

	err := f.s.ConfirmFreeze(context.Background(), f.enrol)
	require.ErrorIs(t, err, opstore.ErrEnrolment)
	assert.Zero(t, calls, "the hook ran for the active enrolment")
	assert.Equal(t, 1, f.opsOf(f.enrol))
	_, folded := f.binding(vm, b)
	assert.False(t, folded)

	// An enrolment the store does not know is refused and folds nothing.
	err = f.s.ConfirmFreeze(context.Background(), rid())
	require.Error(t, err)
	assert.Zero(t, calls)
}

// The discard hook is called before the discard is confirmed, once per
// confirmation.
func TestDiscardHook_RunsBeforeTheDiscard(t *testing.T) {
	f := newFx(t)
	old := f.enrol
	f.reenrol()
	var sawRetired *bool
	real := f.hook
	f.hook = func(ctx context.Context, id []byte) error {
		var retired bool
		f.view(func(tx *journal.Tx) error {
			var err error
			retired, err = opstore.EnrolmentRetiredTx(tx, id)
			return err
		})
		sawRetired = &retired
		return real(ctx, id)
	}
	require.NoError(t, f.s.ConfirmFreeze(context.Background(), old))
	require.NotNil(t, sawRetired, "the hook did not run")
	assert.False(t, *sawRetired, "the enrolment was already retired when the hook ran")
	f.view(func(tx *journal.Tx) error {
		retired, err := opstore.EnrolmentRetiredTx(tx, old)
		assert.True(t, retired)
		return err
	})
}

// Compaction repeats the discard for every retired enrolment: a storage
// operation that appears under one later is folded and removed too, and a
// held operation of a retired enrolment is never answered by dropping it.
func TestCompact_FinishesTheDiscardOfARetiredEnrolment(t *testing.T) {
	f := newFx(t)
	old := f.enrol
	f.reenrol()
	require.NoError(t, f.s.ConfirmFreeze(context.Background(), old))

	vmH, bH := "vm-h", rid()
	holdOp := bindingOp(opCr, vmH, bH, hold)
	holdOp.HoldReason = "frozen_publish"
	holdOp.StagedIdentity = stagedFiles()[:2]
	f.putOp(opstore.OpRef{EnrolmentID: old, OpID: rid()}, 0, holdOp)
	f.putOp(opstore.OpRef{EnrolmentID: old, OpID: rid()}, 0, bindingOp(opRes, "vm-r", rid(), done))

	res := f.compact(storage.CompactOptions{Batch: 1})
	assert.Equal(t, 2, res.Discarded)
	assert.Zero(t, f.opsOf(old))
	h, ok := f.binding(vmH, bH)
	require.True(t, ok, "the held create is explained by a held binding record")
	assert.Equal(t, "frozen_publish", h.GetHold().GetReason())
	assert.Len(t, h.GetFiles(), 2)

	// Nothing is left to do.
	before := f.j.Position()
	assert.Equal(t, storage.CompactResult{}, f.compact(storage.CompactOptions{}))
	assert.Equal(t, before, f.j.Position())
}

// A hold already folded into a binding is not overwritten by a later one.
func TestDiscardHook_FirstHoldWins(t *testing.T) {
	f := newFx(t)
	old := f.enrol
	vm, b := "vm-a", rid()
	first := opstore.OpRef{EnrolmentID: old, OpID: bytes.Repeat([]byte{1}, 16)}
	second := opstore.OpRef{EnrolmentID: old, OpID: bytes.Repeat([]byte{2}, 16)}
	f.putBinding(vm, b, pb.StorageBindingState_STORAGE_BINDING_STATE_LIVE)
	h1 := bindingOp(opRes, vm, b, hold)
	h1.HoldReason = "one"
	h2 := bindingOp(opRes, vm, b, hold)
	h2.HoldReason = "two"
	f.putOp(first, 1, h1)
	f.putOp(second, 2, h2)
	f.reenrol()
	require.NoError(t, f.s.ConfirmFreeze(context.Background(), old))
	got, ok := f.binding(vm, b)
	require.True(t, ok)
	assert.Equal(t, "one", got.GetHold().GetReason(), "the first hold, in key order, stays")
	assert.Equal(t, first.OpID, got.GetHold().GetOpRef().GetOpId())
	assert.Zero(t, f.opsOf(old))
	// The second hold is kept beside it, never dropped.
	require.Len(t, got.GetExtraHolds(), 1)
	assert.Equal(t, "two", got.GetExtraHolds()[0].GetReason())
	assert.Equal(t, second.OpID, got.GetExtraHolds()[0].GetOpRef().GetOpId())
}
