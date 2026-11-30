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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/projectbeskar/virtrigaud/internal/agent/executor"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/journal/journalpb"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage"
)

// A fenced delete commits its tombstone with the intent, kills, requires
// the evidence, pins every file across the rename to the trash, removes the
// trash entry and the empty vms/<vm-uid>, and ends with the marker bump;
// every durability point in order (guards storage-delete-tombstones and
// every storage-sync-* of a delete). A create of the binding is refused
// from then on.
func TestDeleteRemovesBinding(t *testing.T) {
	x := newBx(t)
	s := x.spec(4096)
	x.mustCreate(s)
	// A stray staging of the binding (another operation) goes too.
	stray := x.path("staging", s.VMUID+"."+hex.EncodeToString(s.BindingID)+"."+hex.EncodeToString(rid()))
	require.NoError(t, os.Mkdir(stray, 0o700))
	ref, _ := x.runnable()
	x.resetEvents()
	require.NoError(t, x.m.DeleteBinding(context.Background(), ref, s.VMUID, s.BindingID))
	op32 := hex.EncodeToString(ref.OpID)
	requireOrder(t, x.trace(), []string{
		"commit:delete-intent", "pinned", "fs:renameat2:" + hex.EncodeToString(s.BindingID),
		"sync:storage-sync-delete-vm", "sync:storage-sync-delete-trash", "commit:trashed",
		"fs:rmtree:staging/", "sync:storage-sync-delete-staging",
		"fs:rmtree:trash/" + op32, "sync:storage-sync-delete-rmtree", "sync:storage-sync-delete-vms",
		"bump", "commit:terminal",
	})
	assert.NoDirExists(t, x.path("vms", s.VMUID))
	assert.Empty(t, x.names("trash"))
	assert.Empty(t, x.names("staging"))
	_, ok := x.binding(s.VMUID, s.BindingID)
	assert.False(t, ok)
	assert.True(t, x.tombstoned(s.VMUID, s.BindingID))
	assert.Equal(t, 1, x.fence.kills)
	reached, err := x.m.DeleteGoal(context.Background(), ref, s.VMUID, s.BindingID)
	require.NoError(t, err)
	assert.True(t, reached)
	assert.NoError(t, x.m.DeleteBinding(context.Background(), ref, s.VMUID, s.BindingID), "a re-run of a done delete is done")

	_, err = x.create(&BindingSpec{Pool: s.Pool, VMUID: s.VMUID, BindingID: s.BindingID, VMUnixUID: testUID, Image: s.Image, Seed: s.Seed})
	assert.Equal(t, ReasonBindingTombstoned, ReasonOf(err), "the tombstone refuses a re-create")
}

// Unknown no-VMM evidence holds the delete before anything is renamed; its
// goal is an error, never false (guards storage-vmm-evidence,
// storage-goal-hold-error).
func TestDeleteHoldsWithoutEvidence(t *testing.T) {
	for _, c := range []struct {
		name   string
		absent bool
		err    error
		hold   HoldReason
	}{
		{"unknown", false, errors.New("scope unreadable"), HoldVMMEvidenceUnknown},
		{"present", false, nil, HoldVMMPresent},
	} {
		t.Run(c.name, func(t *testing.T) {
			x := newBx(t)
			s := x.spec(4096)
			x.mustCreate(s)
			if c.err == nil {
				x.fence.set(true, nil)
			}
			x.fence.set(c.absent, c.err)
			ref, _ := x.runnable()
			err := x.m.DeleteBinding(context.Background(), ref, s.VMUID, s.BindingID)
			require.ErrorIs(t, err, ErrInDoubt)
			assert.Equal(t, string(c.hold), ReasonOf(err))
			assert.DirExists(t, x.bindingDir(s))
			assert.True(t, x.tombstoned(s.VMUID, s.BindingID), "the tombstone was committed at the intent")
			_, err = x.m.DeleteGoal(context.Background(), ref, s.VMUID, s.BindingID)
			assert.Error(t, err)
		})
	}
}

// A file locked by another open file description (a VMM outside the VM's
// leaf) refuses the pin: the delete holds and nothing is renamed (guard
// storage-pin).
func TestDeletePinRefusedByALockHolder(t *testing.T) {
	x := newBx(t)
	s := x.spec(4096)
	x.mustCreate(s)
	f, err := os.OpenFile(x.bindingDir(s)+"/disk.raw", os.O_RDWR, 0)
	require.NoError(t, err)
	defer func() { _ = f.Close() }()
	require.NoError(t, unix.FcntlFlock(f.Fd(), unix.F_OFD_SETLK, &unix.Flock_t{Type: unix.F_WRLCK}))
	ref, _ := x.runnable()
	err = x.m.DeleteBinding(context.Background(), ref, s.VMUID, s.BindingID)
	require.ErrorIs(t, err, ErrInDoubt)
	assert.Equal(t, string(HoldVMMPresent), ReasonOf(err))
	assert.DirExists(t, x.bindingDir(s))
}

// A delete of a binding with no record: with no directory anywhere the
// tombstone is committed with the done record; with a directory the delete
// holds (never a removal on a guess).
func TestDeleteWithoutRecord(t *testing.T) {
	x := newBx(t)
	ref, _ := x.runnable()
	vm, b := "vm-norecord", rid()
	require.NoError(t, x.m.DeleteBinding(context.Background(), ref, vm, b))
	assert.True(t, x.tombstoned(vm, b))
	reached, err := x.m.DeleteGoal(context.Background(), ref, vm, b)
	require.NoError(t, err)
	assert.True(t, reached)

	vm2 := "vm-orphan"
	dir := x.path("vms", vm2, hex.EncodeToString(b))
	require.NoError(t, os.MkdirAll(dir, 0o700))
	ref2, _ := x.runnable()
	err = x.m.DeleteBinding(context.Background(), ref2, vm2, b)
	assert.Equal(t, string(HoldInconsistentStore), ReasonOf(err))
	assert.DirExists(t, dir)
}

// A delete refused before its intent (the operation no longer runs) is not
// performed and leaves the binding.
func TestDeleteRefusedBeforeIntent(t *testing.T) {
	x := newBx(t)
	s := x.spec(4096)
	x.mustCreate(s)
	ref, finish := x.runnable()
	finish()
	err := x.m.DeleteBinding(context.Background(), ref, s.VMUID, s.BindingID)
	require.ErrorIs(t, err, executor.ErrNotPerformed)
	assert.Equal(t, ReasonOpNotRunnable, ReasonOf(err))
	assert.False(t, x.tombstoned(s.VMUID, s.BindingID))
	reached, err := x.m.DeleteGoal(context.Background(), ref, s.VMUID, s.BindingID)
	require.NoError(t, err)
	assert.False(t, reached, "no delete intent was recorded and the binding remains")
}

// UndoCreate removes a binding its own create made, through the delete's
// evidence and pins, without a tombstone, so that a retry may create it
// again; it refuses another operation's binding and an unknown boot history
// (guard storage-undo-own-binding).
func TestUndoCreate(t *testing.T) {
	x := newBx(t)
	s := x.spec(4096)
	cref := x.mustCreate(s)
	undo := StepRef{EnrolmentID: cref.EnrolmentID, OpID: cref.OpID, Step: storage.CompensationFlag | cref.Step}

	err := x.m.UndoCreate(context.Background(), undo, s.VMUID, s.BindingID)
	assert.Equal(t, ReasonNotCreatedHere, ReasonOf(err), "no boot history: refused")

	x.o.NeverBooted = func(context.Context, string, []byte) (bool, error) { return true, nil }
	x.open()
	other, _ := x.runnable()
	err = x.m.UndoCreate(context.Background(), StepRef{EnrolmentID: other.EnrolmentID, OpID: other.OpID, Step: storage.CompensationFlag}, s.VMUID, s.BindingID)
	require.ErrorIs(t, err, executor.ErrNotPerformed)
	assert.Equal(t, ReasonNotCreatedHere, ReasonOf(err))
	assert.DirExists(t, x.bindingDir(s))

	require.NoError(t, x.m.UndoCreate(context.Background(), undo, s.VMUID, s.BindingID))
	assert.Equal(t, 0, x.fence.kills, "an undo never kills (guard storage-undo-no-kill)")
	assert.NoDirExists(t, x.bindingDir(s))
	_, ok := x.binding(s.VMUID, s.BindingID)
	assert.False(t, ok)
	assert.False(t, x.tombstoned(s.VMUID, s.BindingID), "an undo writes no tombstone")
	x.mustCreate(&BindingSpec{Pool: s.Pool, VMUID: s.VMUID, BindingID: s.BindingID, VMUnixUID: testUID, Image: s.Image, Seed: s.Seed})

	// The records refuse to remove a binding without its tombstone for an
	// operation that did not create it.
	_, err = x.j.Update(context.Background(), func(tx *journal.Tx) error {
		return storage.RemoveCreatedBinding(tx, s.VMUID, s.BindingID, cref.opRef())
	})
	assert.ErrorIs(t, err, storage.ErrNotCreatedBy)
}

// DeleteBinding refuses a compensation sub-key and UndoCreate refuses an
// ordinary one.
func TestDeleteAndUndoSubKeys(t *testing.T) {
	x := newBx(t)
	ref, _ := x.runnable()
	err := x.m.DeleteBinding(context.Background(), StepRef{EnrolmentID: ref.EnrolmentID, OpID: ref.OpID, Step: storage.CompensationFlag}, "vm-a", rid())
	assert.Equal(t, ReasonInvalidRequest, ReasonOf(err))
	err = x.m.UndoCreate(context.Background(), ref, "vm-a", rid())
	assert.Equal(t, ReasonInvalidRequest, ReasonOf(err))
}

// A held delete's goal is an error; once trashed (crash after the rename) it
// is an error until recovery finishes it.
func TestDeleteGoalOfUnfinished(t *testing.T) {
	x := newBx(t)
	s := x.spec(4096)
	x.mustCreate(s)
	x.h.crash = func(p string) bool { return p == "after-delete-rename" }
	x.open()
	ref, _ := x.runnable()
	err := x.m.DeleteBinding(context.Background(), ref, s.VMUID, s.BindingID)
	require.ErrorIs(t, err, errCrashed)
	_, err = x.m.DeleteGoal(context.Background(), ref, s.VMUID, s.BindingID)
	assert.Error(t, err)
	op, _ := x.op(ref)
	assert.Equal(t, pb.StorageSubStep_STORAGE_SUB_STEP_INTENT, op.GetSubStep())
	x.restart()
	reached, err := x.m.DeleteGoal(context.Background(), ref, s.VMUID, s.BindingID)
	require.NoError(t, err)
	assert.True(t, reached)
	assert.Empty(t, x.names("trash"))
}
