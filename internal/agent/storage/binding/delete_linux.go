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
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"

	"golang.org/x/sys/unix"
	"google.golang.org/protobuf/proto"

	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/journal/journalpb"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/fsx"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/pool"
)

// DeleteBinding is the Delete plan's storage-delete step: a fenced delete.
// The storage tombstone is committed with the intent, in one transaction,
// before anything is destroyed, so that a create of the binding is refused
// from then on; it is always written. Then the VM's processes are killed and
// positive no-VMM evidence is required, every file is pinned (an OFD write
// lock on each inode) across the rename of the binding directory to the
// trash and both directory fsyncs, the staging entries of the binding and
// the trash entry are removed, and the terminal commits with the marker
// bump.
//
// It returns nil when the binding is gone (the goal), and an error wrapping
// ErrInDoubt when it holds (unknown evidence, a VMM present, an fsync
// fault). A hold is durable: a re-run with the same ref answers from it and
// never retries, even when the evidence failed only transiently (a deadline
// during the kill or the evidence); a new operation is needed. It is not performed only when nothing was recorded (the pool not
// ready, the owning operation no longer runnable).
func (m *Manager) DeleteBinding(ctx context.Context, ref StepRef, vm string, b []byte) error {
	done, err := m.begin()
	if err != nil {
		return inDoubt("closed", err)
	}
	defer done()
	if !ref.valid() || storage.IsCompensationSubKey(ref.Step) || !vmUIDRE.MatchString(vm) || len(b) != 16 {
		return notPerformed(ReasonInvalidRequest, errors.New("malformed step reference, vm uid or binding id"))
	}
	return m.deleteBinding(ctx, ref, vm, b, !guard.Off(guard.StorageDeleteTombstones))
}

// UndoCreate is the storage half of a compensation of the Create step that
// made the binding: ref names the compensation (its sub-key has
// storage.CompensationFlag set). It removes the binding through the fenced
// delete's evidence and pins but writes no storage tombstone, since the only
// later creator of the placement is a legitimate retry. It refuses (not
// performed) unless the binding's record names ref's operation as its
// creator and the binding never booted (Options.NeverBooted).
func (m *Manager) UndoCreate(ctx context.Context, ref StepRef, vm string, b []byte) error {
	done, err := m.begin()
	if err != nil {
		return inDoubt("closed", err)
	}
	defer done()
	if !ref.valid() || !storage.IsCompensationSubKey(ref.Step) || !vmUIDRE.MatchString(vm) || len(b) != 16 {
		return notPerformed(ReasonInvalidRequest, errors.New("malformed compensation reference, vm uid or binding id"))
	}
	return m.deleteBinding(ctx, ref, vm, b, false)
}

// undoAllowed is checked under the binding lock, before an undo records
// anything: the binding's record names ref's operation as its creator, the
// binding never booted, and no VMM of the VM runs (an undo never kills).
// Any doubt refuses the undo, definitely: nothing was changed.
func (m *Manager) undoAllowed(ctx context.Context, ref StepRef, vm string, b []byte, br *pb.StorageBinding, hasRec bool) error {
	switch {
	case !hasRec:
		return notPerformed(ReasonNotCreatedHere, errors.New("no binding"))
	case !bytes.Equal(br.GetCreateOp().GetOpId(), ref.OpID) || !bytes.Equal(br.GetCreateOp().GetEnrolmentId(), ref.EnrolmentID):
		if !guard.Off(guard.StorageUndoOwnBinding) {
			return notPerformed(ReasonNotCreatedHere, nil)
		}
	}
	if m.o.NeverBooted == nil {
		return notPerformed(ReasonNotCreatedHere, errors.New("the binding's boot history is unknown"))
	}
	never, err := m.o.NeverBooted(ctx, vm, b)
	if (err != nil || !never) && !guard.Off(guard.StorageUndoNeverBooted) {
		return notPerformed(ReasonNotCreatedHere, errors.Join(errors.New("the binding may have booted"), err))
	}
	absent, err := m.o.Fence.Absent(ctx, vm)
	if (err != nil || !absent) && !guard.Off(guard.StorageUndoNoVMM) {
		return notPerformed(ReasonNotCreatedHere, errors.Join(errors.New("a VMM of the VM may run"), err))
	}
	return nil
}

// deleteRun is one run (or recovery) of a fenced delete or undo.
type deleteRun struct {
	m         *Manager
	ref       StepRef
	vm        string
	b         []byte
	pool      string
	root      *fsx.Root
	rec       *pb.StorageOp
	tombstone bool
	frozen    bool
	// recovery is set when the bindings' recovery resumes the delete.
	recovery bool
}

func (m *Manager) deleteBinding(ctx context.Context, ref StepRef, vm string, b []byte, tombstone bool) error {
	if op, ok, err := getOp(ctx, m.o.Journal, ref); err != nil {
		return inDoubt("store", err)
	} else if ok {
		if op.GetKind() != pb.StorageOpKind_STORAGE_OP_KIND_DELETE && !guard.Off(guard.StorageStepKindMatch) {
			return inDoubt(string(HoldInconsistentStore), fmt.Errorf("the step's storage record is a %v", op.GetKind()))
		}
		return rerun(op)
	}
	held, err := m.lockBinding(ctx, vm, b)
	if err != nil {
		if ctx.Err() != nil {
			return notPerformed(ReasonDeadline, err)
		}
		return notPerformed(ReasonStorageNotReady, err)
	}
	defer held.Release()
	var br *pb.StorageBinding
	var hasRec, tomb, runnable bool
	err = m.o.Journal.View(ctx, func(tx *journal.Tx) error {
		var err error
		if runnable, err = opstore.OpRunnableTx(tx, ref.EnrolmentID, ref.OpID); err != nil {
			return err
		}
		if br, hasRec, err = storage.GetBinding(tx, vm, b); err != nil {
			return err
		}
		tomb, err = storage.Tombstoned(tx, vm, b)
		return err
	})
	switch {
	case err != nil:
		return inDoubt("store", err)
	case !runnable:
		return notPerformed(ReasonOpNotRunnable, nil)
	case !tombstone:
		if err := m.undoAllowed(ctx, ref, vm, b, br, hasRec); err != nil {
			return err
		}
	case !hasRec:
		return m.deleteWithoutRecord(ctx, ref, vm, b, tomb, tombstone)
	}
	d := &deleteRun{m: m, ref: ref, vm: vm, b: b, pool: br.GetPool(), tombstone: tombstone}
	if d.root, err = m.root(d.pool, false); err != nil {
		return notPerformed(ReasonStorageNotReady, err)
	}
	// The intent, the storage tombstone and the binding's deleting state,
	// in one transaction that first reads the owning operation again.
	op := &pb.StorageOp{Kind: pb.StorageOpKind_STORAGE_OP_KIND_DELETE, Pool: d.pool, VmUid: vm, BindingId: b,
		SubStep: pb.StorageSubStep_STORAGE_SUB_STEP_INTENT}
	notRunnable := false
	err = m.update(ctx, "delete-intent", func(tx *journal.Tx) error {
		ok, err := opstore.OpRunnableTx(tx, ref.EnrolmentID, ref.OpID)
		if err != nil {
			return err
		}
		if notRunnable = !ok; notRunnable {
			return nil
		}
		if err := putOpTx(tx, ref, op); err != nil {
			return err
		}
		if tombstone {
			if err := storage.PutTombstone(tx, vm, b, &pb.StorageTombstone{DeleteOpId: ref.OpID, EnrolmentId: ref.EnrolmentID, IntentSeq: tx.Seq()}); err != nil {
				return err
			}
		}
		if guard.Off(guard.StorageProjectReleaseAfterRemoval) {
			if err := releaseProjectTx(tx, vm, b, false, ref); err != nil {
				return err
			}
		}
		next, _ := proto.Clone(br).(*pb.StorageBinding)
		next.State = pb.StorageBindingState_STORAGE_BINDING_STATE_DELETING
		next.LastOp = &pb.StorageOpRef{EnrolmentId: ref.EnrolmentID, OpId: ref.OpID}
		return storage.PutBinding(tx, vm, b, next)
	})
	switch {
	case err != nil:
		return inDoubt("store", err)
	case notRunnable:
		return notPerformed(ReasonOpNotRunnable, nil)
	}
	d.rec = op
	if m.crashAt("after-delete-intent") {
		return errCrashed
	}
	return d.resume(ctx)
}

// deleteWithoutRecord is a delete of a binding the store has no record of:
// with a tombstone the goal holds; otherwise every pool is checked for the
// binding's directory (which would be a store inconsistency, never removed
// on a guess), and when none has it the storage tombstone is committed with
// the done record, so that a late create is refused.
func (m *Manager) deleteWithoutRecord(ctx context.Context, ref StepRef, vm string, b []byte, tomb, tombstone bool) error {
	poolName := poolNone
	if !tomb {
		for _, st := range m.o.Pools.Status() {
			if st.Reason == pool.ReasonNotRegistered {
				continue
			}
			if poolName == poolNone {
				poolName = st.Name
			}
			root, err := m.root(st.Name, false)
			if err != nil {
				return inDoubt(string(HoldPoolNotReady), err)
			}
			found, err := exists(root, bindingRel(vm, b))
			if err != nil {
				return inDoubt(string(HoldUnverifiable), err)
			}
			if found {
				op := &pb.StorageOp{Kind: pb.StorageOpKind_STORAGE_OP_KIND_DELETE, Pool: st.Name, VmUid: vm, BindingId: b,
					SubStep: pb.StorageSubStep_STORAGE_SUB_STEP_HOLD, HoldReason: string(HoldInconsistentStore)}
				if err := m.update(ctx, "hold", func(tx *journal.Tx) error { return putOpTx(tx, ref, op) }); err != nil {
					return inDoubt("store", err)
				}
				return inDoubt(string(HoldInconsistentStore), errors.New("a binding directory without a record"))
			}
		}
	}
	op := &pb.StorageOp{Kind: pb.StorageOpKind_STORAGE_OP_KIND_DELETE, Pool: poolName, VmUid: vm, BindingId: b,
		SubStep: pb.StorageSubStep_STORAGE_SUB_STEP_DONE}
	err := m.update(ctx, "delete-done", func(tx *journal.Tx) error {
		if err := putOpTx(tx, ref, op); err != nil {
			return err
		}
		if tomb || !tombstone {
			return nil
		}
		return storage.PutTombstone(tx, vm, b, &pb.StorageTombstone{DeleteOpId: ref.OpID, EnrolmentId: ref.EnrolmentID, IntentSeq: tx.Seq()})
	})
	if err != nil {
		return inDoubt("store", err)
	}
	return nil
}

func (d *deleteRun) event(name, reason string) AuditEvent {
	return AuditEvent{Event: name, Pool: d.pool, VM: d.vm, Binding: hexID(d.b), Op: hexID(d.ref.OpID), Reason: reason}
}

// hold records the delete's hold and returns the in-doubt error.
func (d *deleteRun) hold(ctx context.Context, reason HoldReason, cause error) error {
	dctx, cancel := d.m.detached(ctx)
	defer cancel()
	op, _ := proto.Clone(d.rec).(*pb.StorageOp)
	op.SubStep, op.HoldReason = pb.StorageSubStep_STORAGE_SUB_STEP_HOLD, string(reason)
	if err := d.m.opCommit(dctx, d.pool, d.ref, "hold", func(tx *journal.Tx) error { return putOpTx(tx, d.ref, op) }); err != nil {
		return inDoubt(string(reason), errors.Join(cause, err))
	}
	d.rec = op
	d.m.audit(d.event("binding_held", string(reason)))
	return inDoubt(string(reason), cause)
}

// fail turns a failure after the intent into the step's result. A delete
// never ends not performed once its tombstone is durable: a fault or a hold
// reason holds, any other error leaves the delete at its durable sub-step
// for recovery to resume.
func (d *deleteRun) fail(ctx context.Context, err error) error {
	var done *settled
	var se *Error
	switch {
	case errors.Is(err, errCrashed):
		return err
	case errors.As(err, &done):
		return done.err
	case isFault(err):
		d.m.recordFault(ctx, d.pool, d.ref, err)
		return d.hold(ctx, HoldFsyncError, err)
	case errors.As(err, &se) && !se.Definite:
		return d.hold(ctx, HoldReason(se.Reason), se.Err)
	}
	return inDoubt("delete", err)
}

// resume runs the delete from its durable state: the binding directory in
// vms/ (evidence, pins, rename), or already in the trash, or gone.
func (d *deleteRun) resume(ctx context.Context) error {
	if err := d.steps(ctx); err != nil {
		return d.fail(ctx, err)
	}
	return nil
}

func (d *deleteRun) steps(ctx context.Context) error {
	m := d.m
	rel := bindingRel(d.vm, d.b)
	inVMs, err := exists(d.root, rel)
	if err != nil {
		return err
	}
	inTrash, err := exists(d.root, dirTrash+"/"+trashName(d.ref.OpID))
	if err != nil {
		return err
	}
	if inVMs && inTrash && !guard.Off(guard.StorageDeleteBothPlaces) {
		return inDoubt(string(HoldInconsistentStore), errors.New("the binding is both published and in the trash"))
	}
	if inVMs {
		if d.frozen {
			return inDoubt(string(HoldFrozenDelete), nil)
		}
		if err := d.trash(ctx, rel); err != nil {
			return err
		}
	}
	if err := d.removeStagings(ctx); err != nil {
		return err
	}
	// The binding's project id is cleared on the trashed directory and
	// released only in the terminal below, after the directory is removed.
	if pid, _, ok, err := m.projectOf(ctx, d.vm, d.b); err != nil {
		return err
	} else if ok {
		m.clearQuota(ctx, d.root, d.pool, dirTrash+"/"+trashName(d.ref.OpID), pid, d.event("", ""))
	}
	trashD, err := d.root.OpenDir(dirTrash)
	if err != nil {
		return err
	}
	defer func() { _ = trashD.Close() }()
	if err := rmtree(trashD, trashName(d.ref.OpID), 0); err != nil {
		return err
	}
	m.trace("fs:rmtree:" + dirTrash + "/" + trashName(d.ref.OpID))
	if err := m.syncPoint(trashD, guard.StorageSyncDeleteRmtree); err != nil {
		return err
	}
	if err := m.o.Pools.Locked(d.pool, d.removeVMDir); err != nil {
		return err
	}
	if m.crashAt("before-delete-terminal") {
		return errCrashed
	}
	tombstone := d.tombstone
	createOp := d.ref.opRef()
	if err := m.finishDone(ctx, d.pool, d.ref, d.rec, d.recovery, func(tx *journal.Tx) error {
		// Every directory of the binding (published, trashed, staged) is
		// gone: its project id is free again.
		if err := releaseProjectTx(tx, d.vm, d.b, false, d.ref); err != nil {
			return err
		}
		if tombstone {
			return storage.RemoveBinding(tx, d.vm, d.b)
		}
		return storage.RemoveCreatedBinding(tx, d.vm, d.b, createOp)
	}); err != nil {
		return err
	}
	m.audit(d.event("binding_deleted", ""))
	return nil
}

// removeVMDir removes vms/<vm-uid> when it is empty and fsyncs vms/. It runs
// under the pool mutex, which a publish into vms/<vm-uid> also takes.
func (d *deleteRun) removeVMDir() error {
	vms, err := d.root.OpenDir(dirVMs)
	if err != nil {
		return err
	}
	defer func() { _ = vms.Close() }()
	if err := vms.Unlink(d.vm, true); err != nil && !notExist(err) && !errors.Is(err, unix.ENOTEMPTY) && !errors.Is(err, unix.EEXIST) {
		return err
	}
	return d.m.syncPoint(vms, guard.StorageSyncDeleteVMs)
}

// trash moves the published binding to the trash: the kill (not for an
// undo) and the evidence, the pins on every file, the evidence again, the
// rename to the trash with both directory fsyncs under the pins, and the
// trashed record.
func (d *deleteRun) trash(ctx context.Context, rel string) error {
	m := d.m
	if !guard.Off(guard.StorageVMMEvidence) {
		if d.tombstone || guard.Off(guard.StorageUndoNoKill) {
			if err := m.o.Fence.KillAndWait(ctx, d.vm); err != nil {
				return inDoubt(string(HoldVMMEvidenceUnknown), err)
			}
		}
		if err := d.evidence(ctx); err != nil {
			return err
		}
	}
	dir, err := d.root.OpenDir(rel)
	if err != nil {
		return err
	}
	pinned, err := d.pinAll(dir)
	defer func() {
		for _, f := range pinned {
			_ = f.Close()
		}
	}()
	_ = dir.Close()
	if err != nil {
		return err
	}
	if !guard.Off(guard.StorageVMMEvidence) {
		if err := d.evidence(ctx); err != nil {
			return err
		}
	}
	vmd, err := d.root.OpenDir(vmDirRel(d.vm))
	if err != nil {
		return err
	}
	defer func() { _ = vmd.Close() }()
	trashD, err := d.root.OpenDir(dirTrash)
	if err != nil {
		return err
	}
	defer func() { _ = trashD.Close() }()
	if err := fsx.Rename(vmd, hexID(d.b), trashD, trashName(d.ref.OpID), fsx.RenameNoReplace); err != nil {
		if errors.Is(err, unix.EEXIST) || errors.Is(err, unix.ENOTEMPTY) {
			return inDoubt(string(HoldInconsistentStore), errors.New("the trash entry exists"))
		}
		return err
	}
	if m.crashAt("after-delete-rename") {
		return errCrashed
	}
	if err := m.syncPoint(vmd, guard.StorageSyncDeleteVM); err != nil {
		return err
	}
	if err := m.syncPoint(trashD, guard.StorageSyncDeleteTrash); err != nil {
		return err
	}
	op, _ := proto.Clone(d.rec).(*pb.StorageOp)
	op.SubStep = pb.StorageSubStep_STORAGE_SUB_STEP_TRASHED
	if err := m.opCommit(ctx, d.pool, d.ref, "trashed", func(tx *journal.Tx) error { return putOpTx(tx, d.ref, op) }); err != nil {
		return err
	}
	d.rec = op
	// The pins are released (the files closed) by the deferred close.
	return nil
}

// evidence requires positive no-VMM evidence for the VM.
func (d *deleteRun) evidence(ctx context.Context) error {
	absent, err := d.m.o.Fence.Absent(ctx, d.vm)
	if err != nil {
		return inDoubt(string(HoldVMMEvidenceUnknown), err)
	}
	if !absent {
		return inDoubt(string(HoldVMMPresent), nil)
	}
	return nil
}

// pinAll opens every regular file of the binding directory for writing and
// takes the whole-file OFD write pin on each, in ascending inode order. A
// pin refused means a VMM holds that inode: the delete holds. It returns the
// open (pinned) files, which the caller closes after the rename and its
// fsyncs.
func (d *deleteRun) pinAll(dir *fsx.File) ([]*fsx.File, error) {
	names, err := dir.ReadDirNames()
	if err != nil {
		return nil, err
	}
	type pinned struct {
		f   *fsx.File
		ino uint64
	}
	var files []pinned
	var out []*fsx.File
	for _, n := range names {
		f, err := dir.OpenFile(n, unix.O_RDWR|unix.O_NONBLOCK)
		if errors.Is(err, unix.EISDIR) || notExist(err) {
			continue
		}
		if err != nil {
			return out, err
		}
		out = append(out, f)
		st, err := f.Stat()
		if err != nil {
			return out, err
		}
		if !st.IsRegular() {
			continue
		}
		files = append(files, pinned{f: f, ino: st.Ino})
	}
	sort.Slice(files, func(i, j int) bool { return files[i].ino < files[j].ino })
	if guard.Off(guard.StoragePin) {
		return out, nil
	}
	for _, p := range files {
		if err := p.f.Pin(); err != nil {
			if errors.Is(err, fsx.ErrLockBusy) {
				return out, inDoubt(string(HoldVMMPresent), errors.New("a file of the binding is locked"))
			}
			return out, err
		}
	}
	d.m.trace("pinned")
	return out, nil
}

// removeStagings removes every staging entry of the binding (any operation;
// all are refused by the tombstone now) is removed after its operation's
// helpers are killed, and staging/ is fsynced.
func (d *deleteRun) removeStagings(ctx context.Context) error {
	sd, err := d.root.OpenDir(dirStaging)
	if err != nil {
		return err
	}
	names, err := sd.ReadDirNames()
	_ = sd.Close()
	if err != nil {
		return err
	}
	prefix := d.vm + "." + hexID(d.b) + "."
	var mine []string
	for _, n := range names {
		if strings.HasPrefix(n, prefix) {
			mine = append(mine, n)
		}
	}
	for _, n := range mine {
		op, err := hex.DecodeString(strings.TrimPrefix(n, prefix))
		if err != nil || len(op) != 16 {
			op = nil // a malformed name: every helper is killed
		}
		if err := d.m.o.Fence.KillHelpers(ctx, op); err != nil {
			return fmt.Errorf("kill the helpers of a staging of the binding: %w", err)
		}
	}
	return d.m.removeStaging(ctx, d.root, nil, mine, guard.StorageSyncDeleteStaging)
}

// DeleteGoal answers Goal for the storage-delete step from the step's
// storage record: done (tombstone present, the binding neither published
// nor in the trash) is true; an unfinished record or a hold is an error
// (unknown, never false); with no record, the goal holds only when the
// binding has no record and a tombstone exists.
func (m *Manager) DeleteGoal(ctx context.Context, ref StepRef, vm string, b []byte) (bool, error) {
	op, ok, err := getOp(ctx, m.o.Journal, ref)
	if err != nil {
		return false, err
	}
	var hasRec, tomb bool
	if err := m.o.Journal.View(ctx, func(tx *journal.Tx) error {
		var err error
		if _, hasRec, err = storage.GetBinding(tx, vm, b); err != nil {
			return err
		}
		tomb, err = storage.Tombstoned(tx, vm, b)
		return err
	}); err != nil {
		return false, err
	}
	if !ok {
		return !hasRec && tomb, nil
	}
	switch op.GetSubStep() {
	case pb.StorageSubStep_STORAGE_SUB_STEP_DONE:
		if hasRec || (!tomb && !storage.IsCompensationSubKey(ref.Step)) {
			return false, inDoubt(string(HoldInconsistentStore), errors.New("delete done but the binding remains"))
		}
		if op.GetPool() == poolNone {
			return true, nil
		}
		root, err := m.o.Pools.Root(op.GetPool(), true)
		if err != nil {
			return false, err
		}
		for _, rel := range []string{bindingRel(vm, b), dirTrash + "/" + trashName(ref.OpID)} {
			found, err := exists(root, rel)
			if err != nil {
				return false, err
			}
			if found {
				return false, inDoubt(string(HoldInconsistentStore), errors.New("delete done but an entry remains"))
			}
		}
		return true, nil
	case pb.StorageSubStep_STORAGE_SUB_STEP_NOT_PERFORMED:
		return false, nil
	case pb.StorageSubStep_STORAGE_SUB_STEP_HOLD:
		if guard.Off(guard.StorageGoalHoldError) {
			return false, nil
		}
		return false, inDoubt(op.GetHoldReason(), nil)
	}
	return false, inDoubt("unfinished", fmt.Errorf("delete at sub-step %v", op.GetSubStep()))
}
