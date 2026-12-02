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
	"strings"

	"golang.org/x/sys/unix"
	"google.golang.org/protobuf/proto"

	"github.com/projectbeskar/virtrigaud/internal/agent/executor"
	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/journal/journalpb"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/fsx"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/pool"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/ready"
)

// ReasonInterrupted is the not-performed reason of a create that a crash or
// a stop interrupted before its publish was recorded: recovery removed its
// staging.
const ReasonInterrupted = "INTERRUPTED"

// storedOp is a storage operation record with its key.
type storedOp struct {
	ref StepRef
	op  *pb.StorageOp
}

// open reports a storage operation that is neither terminal nor held.
func open(op *pb.StorageOp) bool {
	return !storage.Terminal(op.GetSubStep()) && op.GetSubStep() != pb.StorageSubStep_STORAGE_SUB_STEP_HOLD
}

// resumable reports whether recovery resumes op: it is open, or it is a
// held grow whose reason is retryable (a fault, a pool not ready, a read
// that failed). Other holds stay held for an operator.
func resumable(op *pb.StorageOp) bool {
	if open(op) {
		return true
	}
	if op.GetKind() != pb.StorageOpKind_STORAGE_OP_KIND_RESIZE || op.GetSubStep() != pb.StorageSubStep_STORAGE_SUB_STEP_HOLD {
		return false
	}
	if guard.Off(guard.StorageGrowHoldHard) {
		return !guard.Off(guard.StorageGrowHoldRetryable)
	}
	return retryableHold(op.GetHoldReason()) && !guard.Off(guard.StorageGrowHoldRetryable)
}

// poolOps returns the binding operations recorded on the pool.
func (m *Manager) poolOps(ctx context.Context, poolName string) ([]storedOp, error) {
	var out []storedOp
	err := m.o.Journal.View(ctx, func(tx *journal.Tx) error {
		return tx.ForEach(storage.BucketOps, nil, func(k, v []byte) error {
			op := &pb.StorageOp{}
			if err := proto.Unmarshal(v, op); err != nil {
				return fmt.Errorf("%w: %w", storage.ErrCorruptRecord, err)
			}
			if op.GetPool() != poolName {
				return nil
			}
			ref, sub, err := storage.ParseOpKey(k)
			if err != nil {
				return nil //nolint:nilerr // a malformed key is skipped; compaction reports it
			}
			out = append(out, storedOp{ref: StepRef{EnrolmentID: ref.EnrolmentID, OpID: ref.OpID, Step: sub}, op: op})
			return nil
		})
	})
	if err != nil {
		return nil, fmt.Errorf("read the storage operations of pool %q: %w", poolName, err)
	}
	return out, nil
}

// Recover runs the bindings' start-up recovery of one pool, after the pool's
// own checks and the image cache's recovery, before the operation store's
// recovery asks the executor anything and before the pool becomes ready:
//
//   - the helper leaves of every operation are killed first;
//   - every unfinished create or delete on the pool is finished or
//     discarded from its records and the pool's state, under its binding
//     lock (the operation the pool marker names first, so that its first
//     commit absorbs the marker); an operation of a frozen or retired
//     enrolment never has an effect rolled forward;
//   - staging entries no open operation explains are removed, trash entries
//     whose delete is finished (or that have no record) are collected, and a
//     binding directory without a record is reported, never removed;
//   - every live binding is verified (read-only).
//
// A failure of one operation does not stop the others; the errors are
// returned joined.
func (m *Manager) Recover(ctx context.Context, poolName string) error {
	return m.recoverPool(ctx, poolName, true)
}

// RecoverAgain runs the same recovery on a pool whose earlier recovery
// failed, while the agent runs (other pools serve operations). It kills only
// the helpers of this pool's operations (those its records and staging
// entries name), never every helper on the host.
func (m *Manager) RecoverAgain(ctx context.Context, poolName string) error {
	return m.recoverPool(ctx, poolName, false)
}

func (m *Manager) recoverPool(ctx context.Context, poolName string, startup bool) error {
	done, err := m.begin()
	if err != nil {
		return err
	}
	defer done()
	root, err := m.o.Pools.Root(poolName, true)
	if err != nil {
		return fmt.Errorf("recover bindings of pool %q: %w", poolName, err)
	}
	ops, err := m.poolOps(ctx, poolName)
	if err != nil {
		return err
	}
	if !guard.Off(guard.StorageHelperKillFirst) {
		if err := m.killPoolHelpers(ctx, root, ops, startup); err != nil {
			return fmt.Errorf("recover bindings of pool %q: kill helpers: %w", poolName, err)
		}
		m.trace("helpers-killed")
	}
	var todo []storedOp
	if rr, ok := m.o.Pools.RepairPending(poolName); ok {
		for _, o := range ops {
			if bytes.Equal(o.ref.OpID, rr.Ref.OpID) && bytes.Equal(o.ref.EnrolmentID, rr.Ref.EnrolmentID) && o.ref.Step == rr.Step {
				todo = append(todo, o)
			}
		}
	}
	for _, o := range ops {
		if resumable(o.op) && (len(todo) == 0 || !bytes.Equal(todo[0].ref.OpID, o.ref.OpID) || todo[0].ref.Step != o.ref.Step) {
			todo = append(todo, o)
		}
	}
	if m.h.afterRecoverSnapshot != nil {
		m.h.afterRecoverSnapshot()
	}
	var errs []error
	for _, o := range todo {
		if !resumable(o.op) {
			continue
		}
		if err := m.recoverOp(ctx, root, o); err != nil {
			errs = append(errs, fmt.Errorf("storage operation %s: %w", hexID(o.ref.OpID), err))
		}
	}
	if err := m.reconcileResizeMarkers(ctx, poolName); err != nil {
		errs = append(errs, err)
	}
	if err := m.collectStaging(ctx, root, poolName); err != nil {
		errs = append(errs, err)
	}
	if _, err := m.collectTrash(ctx, root, poolName); err != nil {
		errs = append(errs, err)
	}
	if err := m.reportUnexplained(ctx, root, poolName); err != nil {
		errs = append(errs, err)
	}
	if err := m.verifyAll(ctx, poolName); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// killPoolHelpers kills the helpers recovery must stop first: at start-up
// every helper leaf (nothing runs yet), at runtime only those of the pool's
// operations, named by its records and its staging entries.
func (m *Manager) killPoolHelpers(ctx context.Context, root *fsx.Root, ops []storedOp, startup bool) error {
	if startup || guard.Off(guard.StorageRetryHelpersScoped) {
		return m.o.Fence.KillHelpers(ctx, nil)
	}
	ids := map[string][]byte{}
	for _, o := range ops {
		ids[hexID(o.ref.OpID)] = o.ref.OpID
	}
	if sd, err := root.OpenDir(dirStaging); err == nil {
		names, err := sd.ReadDirNames()
		_ = sd.Close()
		if err != nil {
			return err
		}
		for _, n := range names {
			if op, ok := opOfStaging(n); ok {
				if b, err := hex.DecodeString(op); err == nil {
					ids[op] = b
				}
			}
		}
	}
	for _, id := range ids {
		if err := m.o.Fence.KillHelpers(ctx, id); err != nil {
			return err
		}
	}
	return nil
}

// enrolmentCurrent reports whether enrolmentID is the active enrolment and
// not retired.
func (m *Manager) enrolmentCurrent(ctx context.Context, enrolmentID []byte) (bool, error) {
	var cur bool
	err := m.o.Journal.View(ctx, func(tx *journal.Tx) error {
		act, _, ok, err := opstore.ActiveEnrolmentTx(tx)
		if err != nil || !ok || !bytes.Equal(act, enrolmentID) {
			return err
		}
		retired, err := opstore.EnrolmentRetiredTx(tx, enrolmentID)
		cur = !retired
		return err
	})
	return cur, err
}

// recoverOp resolves one unfinished storage operation under its binding
// lock. A result in doubt is already recorded as a hold.
func (m *Manager) recoverOp(ctx context.Context, root *fsx.Root, o storedOp) error {
	held, err := m.lockBinding(ctx, o.op.GetVmUid(), o.op.GetBindingId())
	if err != nil {
		return err
	}
	defer held.Release()
	if !guard.Off(guard.StorageRecoverReread) {
		// The list was read before the lock: a live operation may have
		// changed the record since (held it, finished it). Only a record
		// that is still open, read again under the lock, is resumed.
		cur, ok, err := getOp(ctx, m.o.Journal, o.ref)
		if err != nil {
			return err
		}
		if !ok || !resumable(cur) {
			return nil
		}
		o.op = cur
	}
	cur, err := m.enrolmentCurrent(ctx, o.ref.EnrolmentID)
	if err != nil {
		return err
	}
	frozen := !cur && !guard.Off(guard.StorageFrozenNoRollForward)
	switch o.op.GetKind() {
	case pb.StorageOpKind_STORAGE_OP_KIND_CREATE:
		err = m.recoverCreate(ctx, root, o, frozen)
	case pb.StorageOpKind_STORAGE_OP_KIND_DELETE:
		d := &deleteRun{m: m, ref: o.ref, vm: o.op.GetVmUid(), b: o.op.GetBindingId(), pool: o.op.GetPool(), root: root,
			rec: o.op, tombstone: !storage.IsCompensationSubKey(o.ref.Step), frozen: frozen, recovery: true}
		err = d.resume(ctx)
	case pb.StorageOpKind_STORAGE_OP_KIND_RESIZE:
		r := &resizeRun{m: m, ref: o.ref, vm: o.op.GetVmUid(), b: o.op.GetBindingId(), pool: o.op.GetPool(), root: root, rec: o.op,
			target: o.op.GetTarget().GetSizeBytes(), frozen: frozen, recovery: true}
		switch mode := o.op.GetTarget().GetFormat(); {
		case mode == growOnline:
			r.online = true
			err = r.resume(ctx)
		case mode == growOffline || guard.Off(guard.StorageGrowModeStrict):
			err = r.resume(ctx)
		default:
			err = r.hold(ctx, HoldInconsistentStore, errors.New("the grow record names no known mode"))
		}
	default:
		return nil
	}
	var se *Error
	if errors.As(err, &se) && !se.Definite && se.Reason != "delete" && se.Reason != "grow" && se.Reason != "store" && se.Reason != "discard" {
		m.audit(AuditEvent{Event: "binding_recovered", Pool: o.op.GetPool(), VM: o.op.GetVmUid(), Binding: hexID(o.op.GetBindingId()),
			Op: hexID(o.ref.OpID), Reason: se.Reason})
		return nil
	}
	if err != nil && errors.As(err, &se) && se.Definite {
		return nil
	}
	return err
}

// candidate reads the binding directory rel as the create op's output: its
// READY record must name the operation as writer and creator and list
// exactly the staged identities, and the binding must verify against it
// (with the seed's hash). It returns the READY record when it does.
func (m *Manager) candidate(root *fsx.Root, rel, poolUUID string, o storedOp) (*ready.Ready, bool) {
	dir, err := root.OpenDir(rel)
	if err != nil {
		return nil, false
	}
	rd, err := m.readReady(dir)
	_ = dir.Close()
	if err != nil {
		return nil, false
	}
	if (rd.OpID != hexID(o.ref.OpID) || rd.CreateOp != hexID(o.ref.OpID) || rd.Gen != 1) && !guard.Off(guard.StorageRecoverReadyOp) {
		return nil, false
	}
	staged := map[string]*pb.StorageFileIdentity{}
	for _, id := range o.op.GetStagedIdentity() {
		staged[id.GetName()] = id
	}
	if len(staged) != len(rd.Files) && !guard.Off(guard.StorageRecoverStagedCount) {
		return nil, false
	}
	for _, f := range rd.Files {
		id, ok := staged[f.Name]
		if (!ok || id.GetIno() != f.Ino || int64(id.GetBtimeNs()) != f.BtimeNS || id.GetStamp() != f.Stamp) && // #nosec G115 -- a birth time fits
			!guard.Off(guard.StorageRecoverStagedIdentity) {
			return nil, false
		}
	}
	br := &pb.StorageBinding{Pool: o.op.GetPool(), ReadyGen: 1, Files: bindingFiles(rd)}
	in, v := m.inspect(root, rel, poolUUID, o.op.GetVmUid(), o.op.GetBindingId(), br, true, unix.O_RDONLY)
	in.close()
	return rd, v.Verified
}

// recoverCreate applies the create recovery rules:
//
//   - not yet publishing: the staging is removed (helpers killed first) and
//     the create is not performed;
//   - publishing, the published binding verifies as this operation's: the
//     terminal is rolled forward;
//   - publishing, only the staging verifies: the publish is rolled forward
//     (never for a frozen enrolment: held; never over a tombstone: discarded);
//   - publishing, nothing verifies: held, never re-created.
func (m *Manager) recoverCreate(ctx context.Context, root *fsx.Root, o storedOp, frozen bool) error {
	op := o.op
	c := &createRun{m: m, ref: o.ref, rec: op, root: root, name: op.GetStagingName(),
		spec: &BindingSpec{Pool: op.GetPool(), VMUID: op.GetVmUid(), BindingID: op.GetBindingId()}}
	defer c.close()
	if op.GetSubStep() != pb.StorageSubStep_STORAGE_SUB_STEP_PUBLISHING && op.GetSubStep() != pb.StorageSubStep_STORAGE_SUB_STEP_PUBLISHED {
		return c.discard(ctx, ReasonInterrupted, nil)
	}
	c.publishing = true
	st, _ := m.o.Pools.PoolStatus(op.GetPool())
	vm, b := op.GetVmUid(), op.GetBindingId()
	if rd, ok := m.candidate(root, bindingRel(vm, b), st.PoolUUID, o); ok {
		p := &publish{m: m, pool: op.GetPool(), root: root, ref: o.ref, rec: op, vm: vm, b: b, files: bindingFiles(rd), recovery: true}
		if err := p.terminal(ctx); err != nil {
			return c.fail(ctx, err)
		}
		return nil
	}
	final, err := exists(root, bindingRel(vm, b))
	if err != nil {
		return err
	}
	if rd, ok := m.candidate(root, dirStaging+"/"+c.name, st.PoolUUID, o); ok && !final {
		if frozen {
			return c.hold(ctx, HoldFrozenPublish, nil)
		}
		var tomb bool
		if err := m.o.Journal.View(ctx, func(tx *journal.Tx) error {
			var err error
			tomb, err = storage.Tombstoned(tx, vm, b)
			return err
		}); err != nil {
			return err
		}
		if tomb {
			c.publishing = false
			return c.discard(ctx, ReasonBindingTombstoned, nil)
		}
		sd, err := root.OpenDir(dirStaging)
		if err != nil {
			return err
		}
		c.stagingD = sd
		p := &publish{m: m, pool: op.GetPool(), root: root, ref: o.ref, rec: op, vm: vm, b: b, name: c.name, files: bindingFiles(rd), recovery: true}
		if err := p.run(ctx, sd); err != nil {
			return c.fail(ctx, err)
		}
		return nil
	}
	if guard.Off(guard.StoragePositiveEvidence) {
		c.publishing = false
		return c.discard(ctx, ReasonInterrupted, nil)
	}
	return c.hold(ctx, HoldPublishUnverifiable, nil)
}

// entryOps maps an op id (hex) to the storage operations of the pool that
// carry it.
func entryOps(ops []storedOp) map[string][]*pb.StorageOp {
	out := map[string][]*pb.StorageOp{}
	for _, o := range ops {
		k := hexID(o.ref.OpID)
		out[k] = append(out[k], o.op)
	}
	return out
}

// explained reports whether an open or held operation of the list explains
// an entry.
func explained(ops []*pb.StorageOp, kind pb.StorageOpKind) bool {
	for _, op := range ops {
		if op.GetKind() == kind && !storage.Terminal(op.GetSubStep()) {
			return true
		}
	}
	return false
}

// opOfStaging returns the op id (hex) a staging entry's name carries.
func opOfStaging(name string) (string, bool) {
	i := strings.LastIndexByte(name, '.')
	if i < 0 {
		return "", false
	}
	op := name[i+1:]
	if b, err := hex.DecodeString(op); err != nil || len(b) != 16 || hexID(b) != op {
		return "", false
	}
	return op, true
}

// collectStaging removes the staging entries no open or held create
// explains (an entry can never be published without a durable publishing
// record). Entries are listed before the records are read: an entry exists
// only after its intent was committed.
func (m *Manager) collectStaging(ctx context.Context, root *fsx.Root, poolName string) error {
	sd, err := root.OpenDir(dirStaging)
	if err != nil {
		return err
	}
	names, err := sd.ReadDirNames()
	_ = sd.Close()
	if err != nil || len(names) == 0 {
		return err
	}
	ops, err := m.poolOps(ctx, poolName)
	if err != nil {
		return err
	}
	byOp := entryOps(ops)
	var garbage []string
	for _, n := range names {
		op, ok := opOfStaging(n)
		if !ok {
			m.audit(AuditEvent{Event: "unexplained_entry", Pool: poolName, Detail: "staging entry with a malformed name"})
			continue
		}
		if !explained(byOp[op], pb.StorageOpKind_STORAGE_OP_KIND_CREATE) || guard.Off(guard.StorageGCHeldStagingKept) {
			garbage = append(garbage, n)
		}
	}
	if len(garbage) == 0 {
		return nil
	}
	return m.removeStaging(ctx, root, nil, garbage, guard.StorageSyncDiscard)
}

// CollectTrash removes the trash entries of finished deletes (or with no
// record at all: the trash only ever receives deleted bindings), with an
// fsync of trash/ after each. It returns the number removed.
func (m *Manager) CollectTrash(ctx context.Context, poolName string) (int, error) {
	done, err := m.begin()
	if err != nil {
		return 0, err
	}
	defer done()
	root, err := m.root(poolName, false)
	if err != nil {
		return 0, err
	}
	return m.collectTrash(ctx, root, poolName)
}

func (m *Manager) collectTrash(ctx context.Context, root *fsx.Root, poolName string) (int, error) {
	n := 0
	err := m.o.Pools.Locked(poolName, func() error {
		trashD, err := root.OpenDir(dirTrash)
		if err != nil {
			return err
		}
		defer func() { _ = trashD.Close() }()
		names, err := trashD.ReadDirNames()
		if err != nil || len(names) == 0 {
			return err
		}
		ops, err := m.poolOps(ctx, poolName)
		if err != nil {
			return err
		}
		byOp := entryOps(ops)
		for _, name := range names {
			if explained(byOp[name], pb.StorageOpKind_STORAGE_OP_KIND_DELETE) && !guard.Off(guard.StorageTrashGCOpenKept) {
				continue
			}
			if err := rmtree(trashD, name, 0); err != nil {
				return err
			}
			m.trace("fs:rmtree:" + dirTrash + "/" + name)
			if err := m.syncPoint(trashD, guard.StorageSyncGCTrash); err != nil {
				return err
			}
			n++
		}
		return nil
	})
	if err != nil && isFault(err) {
		m.recordFault(ctx, poolName, StepRef{}, err)
	}
	return n, err
}

// reportUnexplained audits every binding directory that has no record. It is
// never removed: only a fenced Delete removes a binding.
func (m *Manager) reportUnexplained(ctx context.Context, root *fsx.Root, poolName string) error {
	vms, err := root.OpenDir(dirVMs)
	if err != nil {
		return err
	}
	defer func() { _ = vms.Close() }()
	vmNames, err := vms.ReadDirNames()
	if err != nil {
		return err
	}
	for _, vm := range vmNames {
		d, err := vms.OpenDir(vm)
		if err != nil {
			continue
		}
		bs, err := d.ReadDirNames()
		_ = d.Close()
		if err != nil {
			continue
		}
		for _, bh := range bs {
			b, err := hex.DecodeString(bh)
			ok := false
			if err == nil && len(b) == 16 && vmUIDRE.MatchString(vm) {
				_, ok, err = m.readBinding(ctx, vm, b)
				if err != nil {
					return err
				}
			}
			if !ok {
				m.audit(AuditEvent{Event: "unexplained_entry", Pool: poolName, VM: vm, Binding: bh, Detail: "binding directory without a record"})
			}
		}
	}
	return nil
}

// verifyAll is the verification pass of the pool: every live binding is
// verified (read-only) and audited when it does not verify, and every
// binding held for reverification (an acknowledged fsync fault, a
// re-registration) is verified again and released when it verifies
// (reverifyLocked). Each binding is handled under its binding lock. A
// pending completion-marker rewrite of a live binding (or of one the pass
// just released) is completed first. An error (the store, a lock) does not
// stop the others; the errors are returned joined, and the pool's recovery
// is then run again.
func (m *Manager) verifyAll(ctx context.Context, poolName string) error {
	type key struct {
		vm string
		b  []byte
	}
	var live []key
	var brs []*pb.StorageBinding
	err := m.o.Journal.View(ctx, func(tx *journal.Tx) error {
		return tx.ForEach(storage.BucketBindings, nil, func(k, v []byte) error {
			br := &pb.StorageBinding{}
			if err := proto.Unmarshal(v, br); err != nil {
				return fmt.Errorf("%w: %w", storage.ErrCorruptRecord, err)
			}
			if br.GetPool() != poolName || (br.GetState() != pb.StorageBindingState_STORAGE_BINDING_STATE_LIVE && !reverifyHeld(br)) {
				return nil
			}
			vm, b, err := storage.ParseBindingKey(k)
			if err != nil {
				return nil //nolint:nilerr // a malformed key is skipped
			}
			live = append(live, key{vm, b})
			brs = append(brs, br)
			return nil
		})
	})
	if err != nil {
		return fmt.Errorf("read the bindings of pool %q: %w", poolName, err)
	}
	var errs []error
	for i, k := range live {
		br := brs[i]
		held := &fsx.Held{}
		if br.GetState() == pb.StorageBindingState_STORAGE_BINDING_STATE_LIVE || !guard.Off(guard.StorageReverifyLock) {
			if held, err = m.lockBinding(ctx, k.vm, k.b); err != nil {
				return errors.Join(append(errs, err)...)
			}
		}
		if reverifyHeld(br) {
			nb, err := m.reverifyLocked(ctx, poolName, k.vm, k.b)
			if err != nil {
				errs = append(errs, fmt.Errorf("verification pass of binding %s/%s: %w", k.vm, hexID(k.b), err))
			}
			if err != nil || nb == nil || nb.GetState() != pb.StorageBindingState_STORAGE_BINDING_STATE_LIVE ||
				guard.Off(guard.StorageReverifyCompletesPending) {
				held.Release()
				continue
			}
			br = nb
		}
		if br.GetPendingReadyRewrite() != nil && !guard.Off(guard.StorageGrowPendingCompletes) {
			// A grow whose READY rewrite did not fit is completed now, so
			// that the verification below sees the rewritten record.
			switch nb, err := m.completePending(ctx, k.vm, k.b, true); {
			case err != nil:
				m.audit(AuditEvent{Event: "binding_ready_pending", Pool: poolName, VM: k.vm, Binding: hexID(k.b), Reason: "retry", Detail: err.Error()})
			case nb == nil || nb.GetState() != pb.StorageBindingState_STORAGE_BINDING_STATE_LIVE:
				held.Release()
				continue
			default:
				br = nb
			}
		}
		v := m.verifyLocked(ctx, k.vm, k.b, br, false, true)
		held.Release()
		if !v.Verified {
			m.audit(AuditEvent{Event: "binding_unverified", Pool: poolName, VM: k.vm, Binding: hexID(k.b), Reason: string(v.Hold), Detail: v.Detail})
		}
	}
	return errors.Join(errs...)
}

// Referenced reports whether a staging or trash entry on the pool still
// carries the operation id: compaction keeps a finished operation's record
// until then. A pool that cannot be read keeps every record.
func (m *Manager) Referenced(_ context.Context, poolName string, opID []byte) (bool, error) {
	if poolName == poolNone {
		return false, nil
	}
	root, err := m.o.Pools.Root(poolName, true)
	if err != nil {
		return true, nil //nolint:nilerr // keeping the record is the safe answer
	}
	op := hexID(opID)
	if ok, err := exists(root, dirTrash+"/"+op); err != nil || ok {
		return true, nil //nolint:nilerr // an unreadable entry keeps the record
	}
	sd, err := root.OpenDir(dirStaging)
	if err != nil {
		return true, nil //nolint:nilerr // keeping the record is the safe answer
	}
	names, err := sd.ReadDirNames()
	_ = sd.Close()
	if err != nil {
		return true, nil //nolint:nilerr // keeping the record is the safe answer
	}
	for _, n := range names {
		if o, ok := opOfStaging(n); ok && o == op {
			return true, nil
		}
	}
	return false, nil
}

// Traces scans every pool for objects of op: a staging or trash entry named
// with its op id, a published binding whose READY names it, and, for a
// Create, the binding directory of its VM and binding. It reads without
// taking a binding lock. A pool that cannot be scanned (other than one never
// registered, which holds nothing of this store) fails the scan: nothing is
// retired that cannot be scanned for.
func (m *Manager) Traces(_ context.Context, op executor.Operation) (executor.Trace, error) {
	var t executor.Trace
	if len(op.OpID) != 16 {
		return t, errors.New("trace scan: malformed op id")
	}
	op32 := hexID(op.OpID)
	for _, st := range m.o.Pools.Status() {
		if st.Reason == pool.ReasonNotRegistered {
			continue
		}
		root, err := m.o.Pools.Root(st.Name, true)
		if err != nil {
			return t, fmt.Errorf("trace scan of pool %q: %w", st.Name, err)
		}
		if ok, err := exists(root, dirTrash+"/"+op32); err != nil {
			return t, err
		} else if ok {
			t.Op = true
		}
		sd, err := root.OpenDir(dirStaging)
		if err != nil {
			return t, err
		}
		names, err := sd.ReadDirNames()
		_ = sd.Close()
		if err != nil {
			return t, err
		}
		for _, n := range names {
			if o, ok := opOfStaging(n); ok && o == op32 {
				t.Op = true
			}
		}
		if !vmUIDRE.MatchString(op.VMUID) || len(op.BindingID) != 16 {
			continue
		}
		rel := bindingRel(op.VMUID, op.BindingID)
		dir, err := root.OpenDir(rel)
		if notExist(err) {
			continue
		}
		if err != nil {
			return t, err
		}
		if op.Kind == createKind {
			t.Placement = true
		}
		if rd, err := m.readReady(dir); err == nil && (rd.OpID == op32 || rd.CreateOp == op32) {
			t.Op = true
		}
		_ = dir.Close()
	}
	return t, nil
}
