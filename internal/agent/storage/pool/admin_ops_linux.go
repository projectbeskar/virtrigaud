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
	"context"
	"fmt"

	"google.golang.org/protobuf/proto"

	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/journal/journalpb"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage"
)

// TakeOver names the foreign-host take-over of a re-registration or an
// adoption.
type TakeOver struct {
	// FromHost must name the host the marker names.
	FromHost string
	// ConfirmHostDown is the operator's confirmation that that host is down
	// (audited); without it, the host must be known to be revoked.
	ConfirmHostDown bool
}

// ReregisterOptions are the operator's acknowledgements for Reregister.
type ReregisterOptions struct {
	// ConfirmOpsLost acknowledges that the pool's open storage operations
	// become lost.
	ConfirmOpsLost bool
	// TakeOver is the foreign-host take-over; with NoMarker its
	// ConfirmHostDown confirms that any other host is down.
	TakeOver TakeOver
	// NoMarker acknowledges a missing or invalid marker. It needs
	// TakeOver.ConfirmHostDown: with no marker, no host can be read from the
	// pool, and another host may be using it.
	NoMarker bool
	// ReplacedDevice acknowledges that the filesystem UUID differs from the
	// record (the device or filesystem was replaced).
	ReplacedDevice bool
}

// Reregister registers a pool again after its identity changed (a device
// replaced, a filesystem restored) or its marker became invalid, keeping its
// pool UUID: every unfinished storage operation of the pool is held
// (pool_reregistered) and every binding on it is held until it is verified
// again (reverify), and the pool owes a verification pass (it serves no
// storage work until the pass ends). confirm is the operator's
// acknowledgement that those operations become lost. A marker of another host needs the take-over rule;
// a missing or invalid marker needs NoMarker with the confirmation that any
// other host is down; another filesystem UUID needs ReplacedDevice. An fsync
// fault must be acknowledged first.
func (m *Manager) Reregister(ctx context.Context, peer *Peer, name string, o ReregisterOptions) error {
	wake := false
	defer func() {
		// After the pool lock is released and the pool checked again, so
		// that the storage loop finds the pool owing its pass.
		if wake {
			m.wakeVerify()
		}
	}()
	return m.admin("reregister", name, peer, func() (detail string, err error) {
		if !o.ConfirmOpsLost {
			return "", refused(name, ReasonRefused, "--i-understand-ops-become-lost is required")
		}
		to := o.TakeOver
		p, err := m.pool(name)
		if err != nil {
			return "", err
		}
		p.mu.Lock()
		defer p.mu.Unlock()
		defer func() { _ = m.refreshLocked(ctx, p) }()
		defer func() { m.faultOnSyncError(ctx, p, "", err) }()
		rec, ok, err := m.readRecord(ctx, name)
		if err != nil {
			return "", err
		}
		if !ok {
			return "", refused(name, ReasonNotRegistered, "use register, or adopt for a pool of a lost store")
		}
		if rec.GetState() == pb.StoragePoolState_STORAGE_POOL_STATE_REGISTERING {
			if rec.GetLastMarker() == nil {
				return "", refused(name, ReasonRefused, "the registration is incomplete (run register again)")
			}
			if id, err := pendingAdopt(ctx, m.o.Journal, name); err != nil {
				return "", err
			} else if id != nil {
				return "", refused(name, ReasonRefused, "an adoption is incomplete (run adopt again)")
			}
		}
		if f := rec.GetFault(); f != nil && f.GetKind() == pb.StorageFaultKind_STORAGE_FAULT_KIND_FSYNC_ERROR {
			return "", refused(name, ReasonFsyncFault, "acknowledge the fault first (ack-fault)")
		}
		host, err := m.requireHost(ctx, name)
		if err != nil {
			return "", err
		}
		p.closeLocked()
		s, err := m.checkSite(p)
		if err != nil {
			return "", err
		}
		defer s.close()
		if s.marker != nil && s.marker.PoolUUID != rec.GetPoolUuid() {
			return "", refused(name, ReasonIdentityMismatch, "the marker names another pool (adopt it, or reformat)")
		}
		if err := m.checkTakeover(ctx, name, host, s.marker, to.FromHost, to.ConfirmHostDown); err != nil {
			return "", err
		}
		if s.marker == nil && (!o.NoMarker || !to.ConfirmHostDown) && !guard.Off(guard.PoolReregisterNoMarker) {
			return "", refused(name, ReasonMarkerInvalid, "the marker is missing or invalid: pass --no-marker and --confirm-host-down")
		}
		id, err := m.identify(name, s)
		if err != nil {
			return "", err
		}
		if id.FSUUID != rec.GetFsUuid() && !o.ReplacedDevice && !guard.Off(guard.PoolReregisterReplacedDevice) {
			return "", refused(name, ReasonIdentityMismatch, "the filesystem UUID differs from the record: pass --replaced-device")
		}
		if err := m.ensureLayout(s); err != nil {
			return "", err
		}
		probes, err := m.probe(name, s)
		if err != nil {
			return "", err
		}
		if err := m.checkDuplicates(name, rec.GetPoolUuid()); err != nil {
			return "", err
		}
		e := rec.GetEpochHw()
		prev := rec.GetLastMarker()
		if s.marker != nil {
			e = max(e, s.marker.Epoch)
			prev = s.marker.record()
		}
		e++
		next := clonePool(rec)
		next.State, next.Fault = pb.StoragePoolState_STORAGE_POOL_STATE_REGISTERING, nil
		m.identityRecord(next, p, s, id, probes)
		mk := markerFor(next, name, host, e, opstore.OpRef{}, 0, 0)
		// Write-ahead: the new epoch is recorded before the marker is
		// written, so whichever marker survives a crash is explained.
		next.EpochHw, next.LastMarker = e, unconfirmed(mk, prev)
		var held, reverify, entries int
		if _, err := m.update(ctx, "reregister-intent", func(tx *journal.Tx) error {
			var err error
			if held, err = holdOpenOps(tx, name); err != nil {
				return err
			}
			if reverify, err = holdBindings(tx, name, guard.PoolReregisterReverify); err != nil {
				return err
			}
			if entries, err = countCacheTx(tx, name); err != nil {
				return err
			}
			if !guard.Off(guard.PoolReregisterRequestsPass) {
				requestPass(tx, next, reverify+entries)
			}
			return storage.PutPool(tx, name, next)
		}); err != nil {
			return "", err
		}
		if _, err := m.writeMarker(p, s.dir, mk); err != nil {
			return "", err
		}
		next.State, next.LastMarker = pb.StoragePoolState_STORAGE_POOL_STATE_REREGISTERED, mk.record()
		if _, err := m.update(ctx, "reregistered", func(tx *journal.Tx) error { return storage.PutPool(tx, name, next) }); err != nil {
			return "", err
		}
		wake = next.GetVerifyPass() != nil
		return fmt.Sprintf("epoch=%d held_ops=%d reverify_bindings=%d scrub_entries=%d verify_pass=%t take_over=%t",
			e, held, reverify, entries, next.GetVerifyPass() != nil, s.marker != nil && s.marker.HostID != host), nil
	})
}

// holdOpenOps marks every unfinished storage operation of the pool held
// (pool_reregistered) and returns their number.
func holdOpenOps(tx *journal.Tx, name string) (int, error) {
	if guard.Off(guard.PoolReregisterHoldsOps) {
		return 0, nil
	}
	type opRec struct {
		key []byte
		op  *pb.StorageOp
	}
	var ops, internal []opRec
	collect := func(bucket string, into *[]opRec) error {
		return tx.ForEach(bucket, nil, func(k, v []byte) error {
			op := &pb.StorageOp{}
			if err := proto.Unmarshal(v, op); err != nil {
				return fmt.Errorf("decode %s record: %w", bucket, err)
			}
			if op.GetPool() == name && !storage.Terminal(op.GetSubStep()) && op.GetSubStep() != pb.StorageSubStep_STORAGE_SUB_STEP_HOLD {
				*into = append(*into, opRec{key: append([]byte(nil), k...), op: op})
			}
			return nil
		})
	}
	if err := collect(storage.BucketOps, &ops); err != nil {
		return 0, err
	}
	if err := collect(storage.BucketInternal, &internal); err != nil {
		return 0, err
	}
	for _, r := range ops {
		ref, sub, err := storage.ParseOpKey(r.key)
		if err != nil {
			return 0, err
		}
		r.op.SubStep, r.op.HoldReason = pb.StorageSubStep_STORAGE_SUB_STEP_HOLD, holdReregd
		if err := storage.PutOp(tx, ref, sub, r.op); err != nil {
			return 0, err
		}
	}
	for _, r := range internal {
		r.op.SubStep, r.op.HoldReason = pb.StorageSubStep_STORAGE_SUB_STEP_HOLD, holdReregd
		if err := storage.PutInternalOp(tx, r.key, r.op); err != nil {
			return 0, err
		}
	}
	return len(ops) + len(internal), nil
}

// holdBindings holds every binding of the pool until a verification pass
// releases it (reverify) and returns their number. g is the caller's guard.
// A binding whose Delete began keeps its deleting state: the reverify hold
// is added beside it, and the pass never makes it live.
func holdBindings(tx *journal.Tx, name string, g guard.Name) (int, error) {
	if guard.Off(g) {
		return 0, nil
	}
	type bRec struct {
		vm string
		id []byte
		b  *pb.StorageBinding
	}
	var bs []bRec
	if err := tx.ForEach(storage.BucketBindings, nil, func(k, v []byte) error {
		b := &pb.StorageBinding{}
		if err := proto.Unmarshal(v, b); err != nil {
			return fmt.Errorf("decode binding record: %w", err)
		}
		if b.GetPool() != name {
			return nil
		}
		vm, id, err := storage.ParseBindingKey(k)
		if err != nil {
			return err
		}
		bs = append(bs, bRec{vm: vm, id: id, b: b})
		return nil
	}); err != nil {
		return 0, err
	}
	for _, r := range bs {
		setReverifyHold(r.b, passSeq(tx))
		if r.b.GetState() != pb.StorageBindingState_STORAGE_BINDING_STATE_DELETING || guard.Off(guard.PoolReverifyKeepsDeleting) {
			r.b.State = pb.StorageBindingState_STORAGE_BINDING_STATE_HELD
		}
		if err := storage.PutBinding(tx, r.vm, r.id, r.b); err != nil {
			return 0, err
		}
	}
	return len(bs), nil
}

// AckFault clears a latched fsync fault of the pool: a local, root-only,
// audited acknowledgement. The pool's identity is checked again, the pool
// root is fsynced, and the marker is compared with the store's: when the
// marker rename that failed was not durable, the store follows the marker on
// the pool. It cannot vouch for guest data lost to the writeback error.
//
// When bindings or cache entries live on the pool, the commit that clears
// the fault also holds every binding for reverification (reverify) and
// records the verification pass the pool owes: the pool stays not ready
// (RECOVERING, detail verify_pass) until the pass has verified every
// binding again (releasing those that verify, keeping the others held with
// the reason found) and deep-scrubbed every cache entry. The pass runs in
// the agent's storage loop, at once and at every start until it ends.
// Bindings the faulted operation itself held (fsync_error) stay held: the
// pass releases only the reverify hold.
func (m *Manager) AckFault(ctx context.Context, peer *Peer, name string) error {
	wake := false
	defer func() {
		// After the pool lock is released and the pool checked again, so
		// that the storage loop finds the pool owing its pass.
		if wake {
			m.wakeVerify()
		}
	}()
	return m.admin("ack-fault", name, peer, func() (detail string, err error) {
		p, err := m.pool(name)
		if err != nil {
			return "", err
		}
		p.mu.Lock()
		defer p.mu.Unlock()
		defer func() { _ = m.refreshLocked(ctx, p) }()
		rec, ok, err := m.readRecord(ctx, name)
		if err != nil {
			return "", err
		}
		if !ok {
			return "", refused(name, ReasonNotRegistered, "")
		}
		f := rec.GetFault()
		if f == nil || f.GetKind() != pb.StorageFaultKind_STORAGE_FAULT_KIND_FSYNC_ERROR {
			if f != nil {
				return "", refused(name, ReasonMarkerChanged, "a changed marker is cleared by reregister")
			}
			return "", refused(name, ReasonRefused, "no fsync fault is latched")
		}
		// clearFault is every commit below that clears the fault: in the same
		// transaction it holds the pool's bindings for reverification and
		// records the verification pass the pool then owes.
		var reverify, entries int
		clearFault := func(tx *journal.Tx, next *pb.StoragePool) error {
			next.Fault = nil
			var err error
			if reverify, err = holdBindings(tx, name, guard.PoolAckReverify); err != nil {
				return err
			}
			if entries, err = countCacheTx(tx, name); err != nil {
				return err
			}
			if !guard.Off(guard.PoolAckRequestsPass) {
				requestPass(tx, next, reverify+entries)
			}
			return storage.PutPool(tx, name, next)
		}
		defer func() {
			if err != nil || (reverify == 0 && entries == 0) {
				return
			}
			wake = true
			pass := fmt.Sprintf("verification pass owed: reverify_bindings=%d scrub_entries=%d", reverify, entries)
			if detail == "" {
				detail = pass
			} else {
				detail += "; " + pass
			}
		}()
		host, err := m.requireHost(ctx, name)
		if err != nil {
			return "", err
		}
		p.closeLocked()
		s, err := m.checkSite(p)
		if err != nil {
			return "", err
		}
		defer s.close()
		// A fault met by an interrupted registration, re-registration or
		// adoption: the command is run again after the acknowledgement, and
		// a take-over it authorised is not checked again here.
		registering := rec.GetState() == pb.StoragePoolState_STORAGE_POOL_STATE_REGISTERING
		id, err := m.identify(name, s)
		if err != nil {
			return "", err
		}
		switch {
		case !registering && s.marker == nil:
			return "", refused(name, ReasonMarkerInvalid, errText(s.markerErr))
		case !registering && s.marker.HostID != host:
			return "", refused(name, ReasonForeignHost, "")
		case !registering:
			if fld := identityMismatch(rec, id, s.marker); fld != "" {
				return "", refused(name, ReasonIdentityMismatch, fld)
			}
		case rec.GetFsUuid() != "" && id.FSUUID != rec.GetFsUuid():
			return "", refused(name, ReasonIdentityMismatch, "fs_uuid")
		}
		if err := m.syncPoint(s.dir, guard.PoolSyncAckRoot); err != nil {
			return "", err
		}
		if registering && rec.GetLastMarker() == nil {
			next := clonePool(rec)
			if _, err := m.update(ctx, "ack", func(tx *journal.Tx) error { return clearFault(tx, next) }); err != nil {
				return "", err
			}
			return "run the interrupted command again", nil
		}
		if s.marker == nil {
			return "", refused(name, ReasonMarkerInvalid, errText(s.markerErr))
		}
		last := rec.GetLastMarker()
		switch {
		case last.GetRenameUnconfirmed() && s.marker.sameWriter(last):
			next := clonePool(rec)
			next.LastMarker = s.marker.record()
			if _, err := m.update(ctx, "ack", func(tx *journal.Tx) error { return clearFault(tx, next) }); err != nil {
				return "", err
			}
			return "the marker rename was durable", nil
		case last.GetRenameUnconfirmed() && s.marker.sameWriter(last.GetPrevious()):
			if err := m.reconcile(ctx, p, rec, peer, clearFault); err != nil {
				return "", err
			}
			return "reconciled to the marker on the pool", nil
		case s.marker.sameWriter(last):
			next := clonePool(rec)
			if _, err := m.update(ctx, "ack", func(tx *journal.Tx) error { return clearFault(tx, next) }); err != nil {
				return "", err
			}
			return "", nil
		}
		dec, err := m.decide(ctx, name, s.marker, rec)
		if err != nil {
			return "", err
		}
		return "", refused(name, dec.Reason, "the marker on the pool does not match the store")
	})
}

// countCacheTx counts the cache records of a pool.
func countCacheTx(tx *journal.Tx, name string) (int, error) {
	k, err := storage.PoolKey(name)
	if err != nil {
		return 0, err
	}
	n := 0
	if err := tx.ForEach(storage.BucketCache, k, func(_, _ []byte) error {
		n++
		return nil
	}); err != nil {
		return 0, fmt.Errorf("count the pool's cache records: %w", err)
	}
	return n, nil
}

// passSeq is the request sequence of a verification pass requested in tx.
func passSeq(tx *journal.Tx) uint64 { return max(tx.Seq(), 1) }

// isReverifyHold reports the reverify hold (it names no operation).
func isReverifyHold(h *pb.StorageHold) bool {
	return h.GetReason() == holdReverif && len(h.GetOpRef().GetOpId()) == 0
}

// setReverifyHold holds b for reverification under the pass request seq. A
// reverify hold b already carries is renewed (its request and its last
// failure replaced), so the record changes and a pass that started under an
// older request does not release it; otherwise the hold is added beside any
// other.
func setReverifyHold(b *pb.StorageBinding, seq uint64) {
	for _, h := range append([]*pb.StorageHold{b.GetHold()}, b.GetExtraHolds()...) {
		if isReverifyHold(h) {
			if !guard.Off(guard.PoolReverifyHoldRenewed) {
				h.PassSeq, h.VerifyFailure = seq, ""
			}
			return
		}
	}
	storage.AddHold(b, &pb.StorageHold{Reason: holdReverif, PassSeq: seq})
}

// requestPass records on next the verification pass the pool owes when n
// bindings or cache entries live on it. A request made while another is
// owed replaces it: the pass that ends must have started after the last
// request.
func requestPass(tx *journal.Tx, next *pb.StoragePool, n int) {
	if n == 0 {
		return
	}
	next.VerifyPass = &pb.StorageVerifyPass{RequestedSeq: passSeq(tx)}
}
