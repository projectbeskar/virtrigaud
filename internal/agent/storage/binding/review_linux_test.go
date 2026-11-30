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
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/projectbeskar/virtrigaud/internal/agent/executor"
	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/journal/journalpb"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/fsx"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/ready"
)

// Release refuses before ConfirmLocked succeeded: the binding lock is kept
// (a delete still waits) until Abort (guard storage-boot-release-confirmed).
func TestBootReleaseNeedsConfirmation(t *testing.T) {
	x := newBx(t)
	s := x.spec(4096)
	x.mustCreate(s)
	h, err := x.m.Boot(context.Background(), s.VMUID, s.BindingID, testUID)
	require.NoError(t, err)
	require.ErrorIs(t, h.Release(), ErrNotConfirmed)
	dref, _ := x.runnable()
	deleted := make(chan error, 1)
	go func() { deleted <- x.m.DeleteBinding(context.Background(), dref, s.VMUID, s.BindingID) }()
	select {
	case <-deleted:
		h.Abort()
		t.Fatal("the refused release dropped the binding lock")
	case <-time.After(100 * time.Millisecond):
	}
	h.Abort()
	require.NoError(t, <-deleted)
}

// Boot refuses a binding that is not live, and a malformed VM uid (guards
// storage-boot-live-only, storage-boot-input-check).
func TestBootRefusesNonLiveAndMalformed(t *testing.T) {
	x := newBx(t)
	s := x.spec(4096)
	x.mustCreate(s)
	x.fence.set(false, errors.New("unknown"))
	dref, _ := x.runnable()
	require.ErrorIs(t, x.m.DeleteBinding(context.Background(), dref, s.VMUID, s.BindingID), ErrInDoubt)
	x.fence.set(true, nil)
	h, err := x.m.Boot(context.Background(), s.VMUID, s.BindingID, testUID)
	if h != nil {
		h.Abort()
	}
	require.ErrorIs(t, err, executor.ErrNotPerformed)
	assert.Equal(t, string(HoldInconsistentStore), ReasonOf(err))

	h, err = x.m.Boot(context.Background(), "Not A UID", s.BindingID, testUID)
	if h != nil {
		h.Abort()
	}
	assert.Equal(t, ReasonInvalidRequest, ReasonOf(err))
}

// An undo refuses a binding that may have booted, whose boot history cannot
// be read, or whose VM may run, before recording anything and without
// killing (guards storage-undo-never-booted, storage-undo-no-vmm).
func TestUndoRefusals(t *testing.T) {
	for _, c := range []struct {
		name   string
		never  bool
		err    error
		absent bool
	}{
		{"booted", false, nil, true},
		{"history unreadable", true, errors.New("unreadable"), true},
		{"vmm present", true, nil, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			x := newBx(t)
			s := x.spec(4096)
			cref := x.mustCreate(s)
			x.o.NeverBooted = func(context.Context, string, []byte) (bool, error) { return c.never, c.err }
			x.open()
			x.fence.set(c.absent, nil)
			undo := StepRef{EnrolmentID: cref.EnrolmentID, OpID: cref.OpID, Step: storage.CompensationFlag | cref.Step}
			err := x.m.UndoCreate(context.Background(), undo, s.VMUID, s.BindingID)
			require.ErrorIs(t, err, executor.ErrNotPerformed)
			assert.Equal(t, ReasonNotCreatedHere, ReasonOf(err))
			assert.DirExists(t, x.bindingDir(s))
			assert.Equal(t, 0, x.fence.kills, "an undo never kills")
			_, ok := x.op(undo)
			assert.False(t, ok, "nothing recorded")
		})
	}
}

// rewriteStaged changes the staged record of a create stopped at its
// publish.
func (x *bx) rewriteStaged(ref StepRef, fn func(op *pb.StorageOp)) {
	x.t.Helper()
	_, err := x.j.Update(context.Background(), func(tx *journal.Tx) error {
		op, _, err := storage.GetOp(tx, ref.opRef(), ref.Step)
		if err != nil {
			return err
		}
		fn(op)
		return storage.PutOp(tx, ref.opRef(), ref.Step, op)
	})
	require.NoError(x.t, err)
}

// Recovery rolls a publish forward only when the staging's READY names the
// operation and lists exactly the staged identities; otherwise it holds
// (guards storage-recover-ready-op, storage-recover-staged-count,
// storage-recover-staged-identity).
func TestRecoveryChecksTheStagedBinding(t *testing.T) {
	for _, c := range []struct {
		name   string
		tamper func(x *bx, s *BindingSpec, ref StepRef)
	}{
		{"staged identity", func(x *bx, _ *BindingSpec, ref StepRef) {
			x.rewriteStaged(ref, func(op *pb.StorageOp) { op.StagedIdentity[0].Ino++ })
		}},
		{"staged count", func(x *bx, _ *BindingSpec, ref StepRef) {
			x.rewriteStaged(ref, func(op *pb.StorageOp) {
				op.StagedIdentity = append(op.StagedIdentity, &pb.StorageFileIdentity{Name: "data-extra.raw", Ino: 1, BtimeNs: 1})
			})
		}},
		{"READY operation", func(x *bx, s *BindingSpec, ref StepRef) {
			p := x.path("staging", stagingName(s.VMUID, s.BindingID, ref.OpID), "READY")
			raw, err := os.ReadFile(p)
			require.NoError(x.t, err)
			rd, err := ready.Decode(raw)
			require.NoError(x.t, err)
			other := hex.EncodeToString(rid())
			rd.OpID, rd.CreateOp = other, other
			raw, err = ready.Encode(rd)
			require.NoError(x.t, err)
			require.NoError(x.t, os.WriteFile(p, raw, 0o600))
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			x := newBx(t)
			s := x.spec(4096)
			ref := x.crashCreate(s, "after-publishing")
			c.tamper(x, s, ref)
			x.restart()
			op, _ := x.op(ref)
			assert.Equal(t, pb.StorageSubStep_STORAGE_SUB_STEP_HOLD, op.GetSubStep())
			assert.Equal(t, string(HoldPublishUnverifiable), op.GetHoldReason())
			assert.NoDirExists(t, x.bindingDir(s))
		})
	}
}

// Staging collection keeps a held create's staging, explained by its record
// (guard storage-gc-held-staging-kept).
func TestRecoveryKeepsHeldStaging(t *testing.T) {
	x := newBx(t)
	x.h.failSync = map[guard.Name]error{guard.StorageSyncDisk: errors.New("EIO")}
	x.open()
	_, err := x.create(x.spec(4096))
	require.ErrorIs(t, err, ErrInDoubt)
	require.Len(t, x.names("staging"), 1)
	x.restart()
	assert.Len(t, x.names("staging"), 1)
}

// A create re-run over its own binding is done only when that binding
// verifies; otherwise it holds (guard storage-done-shortcut-verified).
func TestCreateDoneShortcutVerifies(t *testing.T) {
	x := newBx(t)
	s := x.spec(4096)
	ref := x.mustCreate(s)
	_, err := x.j.Update(context.Background(), func(tx *journal.Tx) error { return storage.DeleteOp(tx, ref.opRef(), ref.Step) })
	require.NoError(t, err)
	require.NoError(t, unix.Removexattr(x.bindingDir(s)+"/disk.raw", StampXattr))
	err = x.m.PrepareBinding(context.Background(), ref, s)
	require.ErrorIs(t, err, ErrInDoubt)
	assert.Equal(t, string(HoldInconsistentStore), ReasonOf(err))
}

// A publish into a vms/<vm-uid> that is not the agent's holds (guard
// storage-publish-vm-dir-owner).
func TestPublishRequiresAgentOwnedVMDir(t *testing.T) {
	x := newBx(t)
	x.o.AgentUID = os.Geteuid() + 1
	x.open()
	s := x.spec(4096)
	_, err := x.create(s)
	require.ErrorIs(t, err, ErrInDoubt)
	assert.Equal(t, string(HoldInconsistentStore), ReasonOf(err))
	assert.NoDirExists(t, x.bindingDir(s))
}

// A binding both published and in the trash holds the delete (guard
// storage-delete-both-places).
func TestDeleteBothPublishedAndTrashed(t *testing.T) {
	x := newBx(t)
	s := x.spec(4096)
	x.mustCreate(s)
	ref, _ := x.runnable()
	require.NoError(t, os.Mkdir(x.path("trash", hex.EncodeToString(ref.OpID)), 0o700))
	err := x.m.DeleteBinding(context.Background(), ref, s.VMUID, s.BindingID)
	require.ErrorIs(t, err, ErrInDoubt)
	assert.Equal(t, string(HoldInconsistentStore), ReasonOf(err))
	assert.DirExists(t, x.bindingDir(s))
	assert.Equal(t, 0, x.fence.kills, "held before the kill")
}

// A step whose storage record is of another kind is in doubt, never
// answered from that record (guard storage-step-kind-match).
func TestStepRecordKindMismatch(t *testing.T) {
	x := newBx(t)
	ref, _ := x.runnable()
	put := func(kind pb.StorageOpKind) {
		_, err := x.j.Update(context.Background(), func(tx *journal.Tx) error {
			return storage.PutOp(tx, ref.opRef(), ref.Step, &pb.StorageOp{Kind: kind, Pool: testPool, VmUid: "vm-k", BindingId: make([]byte, 16),
				SubStep: pb.StorageSubStep_STORAGE_SUB_STEP_DONE})
		})
		require.NoError(t, err)
	}
	put(pb.StorageOpKind_STORAGE_OP_KIND_DELETE)
	err := x.m.PrepareBinding(context.Background(), ref, nil)
	require.ErrorIs(t, err, ErrInDoubt)
	put(pb.StorageOpKind_STORAGE_OP_KIND_CREATE)
	err = x.m.DeleteBinding(context.Background(), ref, "vm-k", make([]byte, 16))
	require.ErrorIs(t, err, ErrInDoubt)
}

// Sizes above the cap are refused, and sums that would overflow are
// refused before anything is created (guards storage-size-cap,
// storage-size-overflow).
func TestSizeCapAndOverflow(t *testing.T) {
	x := newBx(t)
	s := x.spec(4096)
	s.RootSize = MaxSize + 1
	_, err := x.create(s)
	assert.Equal(t, ReasonInvalidRequest, ReasonOf(err))

	s = x.spec(4096)
	s.RootSize = MaxSize
	s.DataDisks = nil
	for i := 0; i < MaxDataDisks; i++ {
		s.DataDisks = append(s.DataDisks, DataDisk{Name: "d" + hex.EncodeToString([]byte{byte(i)}), Size: MaxSize})
	}
	x.resetEvents()
	_, err = x.create(s)
	assert.Equal(t, ReasonInvalidRequest, ReasonOf(err))
	assert.Equal(t, -1, index(x.trace(), "fs:mkdirat:"), "nothing was created")
}

// READY must be agent-only, without an extended ACL (guard
// storage-verify-ready-private).
func TestVerifyReadyPrivate(t *testing.T) {
	x := newBx(t)
	s := x.spec(4096)
	x.mustCreate(s)
	p := x.bindingDir(s) + "/READY"
	require.NoError(t, os.Chmod(p, 0o644))
	v, err := x.m.Verify(context.Background(), s.VMUID, s.BindingID)
	require.NoError(t, err)
	assert.False(t, v.Verified)
	require.NoError(t, os.Chmod(p, 0o600))
	require.NoError(t, unix.Setxattr(p, fsx.XattrACLAccess, fsx.EncodeACL(fsx.ModelAFileACL(testUID, fsx.PermR)), 0))
	v, err = x.m.Verify(context.Background(), s.VMUID, s.BindingID)
	require.NoError(t, err)
	assert.False(t, v.Verified)
	assert.Contains(t, v.Detail, "READY")
}

// A binding file without a role in the store is unverifiable (guard
// storage-verify-role).
func TestVerifyRefusesUnknownRole(t *testing.T) {
	x := newBx(t)
	s := x.spec(4096)
	x.mustCreate(s)
	_, err := x.j.Update(context.Background(), func(tx *journal.Tx) error {
		br, _, err := storage.GetBinding(tx, s.VMUID, s.BindingID)
		if err != nil {
			return err
		}
		br.Files[0].Role = pb.StorageFileRole_STORAGE_FILE_ROLE_UNSPECIFIED
		return storage.PutBinding(tx, s.VMUID, s.BindingID, br)
	})
	require.NoError(t, err)
	v, err := x.m.Verify(context.Background(), s.VMUID, s.BindingID)
	require.NoError(t, err)
	assert.False(t, v.Verified)
	assert.Contains(t, v.Detail, "no role")
}

// Deleting one binding never removes vms/<vm-uid> under another binding's
// publish: the removal waits for the publish's rename (both under the pool
// mutex), and the second binding is published.
func TestDeleteDoesNotRemoveVMDirUnderAPublish(t *testing.T) {
	x := newBx(t)
	a := x.spec(4096)
	x.mustCreate(a)
	b := x.spec(4096)
	b.VMUID = a.VMUID
	entered, release := make(chan struct{}), make(chan struct{})
	var once bool
	x.h.beforePublishRename = func() {
		if !once {
			once = true
			close(entered)
			<-release
		}
	}
	x.open()
	bref, _ := x.runnable()
	created := make(chan error, 1)
	go func() { created <- x.m.PrepareBinding(context.Background(), bref, b) }()
	<-entered
	dref, _ := x.runnable()
	deleted := make(chan error, 1)
	go func() { deleted <- x.m.DeleteBinding(context.Background(), dref, a.VMUID, a.BindingID) }()
	select {
	case <-deleted:
		close(release)
		t.Fatal("the delete finished while the publish held the pool mutex")
	case <-time.After(200 * time.Millisecond):
	}
	close(release)
	require.NoError(t, <-created)
	require.NoError(t, <-deleted)
	assert.DirExists(t, x.bindingDir(b))
	v, err := x.m.Verify(context.Background(), b.VMUID, b.BindingID)
	require.NoError(t, err)
	assert.True(t, v.Verified, v.Detail)
}

// A live delete never uses the recovery-mode root of a pool that is not
// ready (recovering, or whose recovery failed): it is not performed, even
// while that pool's recovery runs (guard storage-live-root-ready-only).
func TestLiveDeleteNeedsAReadyPool(t *testing.T) {
	x := newBx(t)
	s := x.spec(4096)
	x.mustCreate(s)
	x.pools.SetState(false, true)
	ref, _ := x.runnable()
	err := x.m.DeleteBinding(context.Background(), ref, s.VMUID, s.BindingID)
	require.ErrorIs(t, err, executor.ErrNotPerformed)
	assert.Equal(t, ReasonStorageNotReady, ReasonOf(err))
	assert.DirExists(t, x.bindingDir(s))
	assert.False(t, x.tombstoned(s.VMUID, s.BindingID))
}

// Recovery reads an operation's record again under its binding lock: one
// that a live operation held after recovery listed it is not resumed, and
// its hold is not overwritten (guard storage-recover-reread).
func TestRecoveryRereadsUnderTheLock(t *testing.T) {
	x := newBx(t)
	s := x.spec(4096)
	x.mustCreate(s)
	x.h.crash = func(p string) bool { return p == "after-delete-intent" }
	x.open()
	ref, _ := x.runnable()
	require.ErrorIs(t, x.m.DeleteBinding(context.Background(), ref, s.VMUID, s.BindingID), errCrashed)
	x.h.crash = nil
	x.h.afterRecoverSnapshot = func() {
		_, err := x.j.Update(context.Background(), func(tx *journal.Tx) error {
			op, _, err := storage.GetOp(tx, ref.opRef(), ref.Step)
			if err != nil {
				return err
			}
			op.SubStep, op.HoldReason = pb.StorageSubStep_STORAGE_SUB_STEP_HOLD, string(HoldVMMEvidenceUnknown)
			return storage.PutOp(tx, ref.opRef(), ref.Step, op)
		})
		require.NoError(t, err)
	}
	x.restart()
	op, _ := x.op(ref)
	assert.Equal(t, pb.StorageSubStep_STORAGE_SUB_STEP_HOLD, op.GetSubStep())
	assert.Equal(t, string(HoldVMMEvidenceUnknown), op.GetHoldReason())
	assert.DirExists(t, x.bindingDir(s))
	assert.Equal(t, 0, x.fence.kills)
}

// A runtime recovery kills only the helpers of the pool's own operations
// (named by its records and staging entries), never every helper; the
// start-up recovery kills them all (guard storage-retry-helpers-scoped).
func TestRuntimeRecoveryKillsOnlyThePoolsHelpers(t *testing.T) {
	x := newBx(t)
	s := x.spec(4096)
	ref := x.crashCreate(s, "after-staged")
	x.pools.Reopen()
	x.pools.SetState(false, true)
	x.open()
	x.fence.mu.Lock()
	x.fence.helperOps = nil
	x.fence.mu.Unlock()
	require.NoError(t, x.m.RecoverAgain(context.Background(), testPool))
	x.fence.mu.Lock()
	ops := x.fence.helperOps
	x.fence.mu.Unlock()
	require.NotEmpty(t, ops)
	for _, op := range ops {
		assert.Equal(t, ref.OpID, op, "only the pool's operation's helpers")
	}
	x.fence.mu.Lock()
	x.fence.helperOps = nil
	x.fence.mu.Unlock()
	require.NoError(t, x.m.Recover(context.Background(), testPool))
	x.fence.mu.Lock()
	assert.Contains(t, x.fence.helperOps, []byte(nil), "start-up kills every helper")
	x.fence.mu.Unlock()
}
