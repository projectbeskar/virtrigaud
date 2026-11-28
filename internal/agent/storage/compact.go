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

package storage

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/journal/journalpb"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
)

// DefaultCompactBatch is the default number of records one compaction
// transaction drops.
const DefaultCompactBatch = 256

// compactScanFactor bounds the records one batch reads, as a multiple of the
// batch size, so that a store full of records that cannot be dropped never
// makes one scan read the whole bucket.
const compactScanFactor = 16

// CompactOptions configures Compact.
type CompactOptions struct {
	// Batch is the most records one transaction drops. Zero uses
	// DefaultCompactBatch.
	Batch int
	// Referenced reports whether a staging, trash or cache-tmp entry on the
	// pool still carries the operation's identifier (its 16 bytes, which the
	// entry's name holds in hex). A record that is still referenced is
	// kept: the entry is explained only by it. Nil reports no entry; the
	// storage executor sets it.
	//
	// When it is wired it must run under the pool's lock: the answer is read
	// outside the transaction that drops the record, and only the lock that
	// serialises staging and trash changes makes the two agree.
	Referenced func(ctx context.Context, pool string, opID []byte) (bool, error)
	// OnSkip, when set, is told of every record a pass left in place because
	// it is malformed (see FoldOptions.OnSkip).
	OnSkip func(Skipped)
}

// CompactResult counts what one Compact dropped.
type CompactResult struct {
	// Ops is the number of storage operation records dropped.
	Ops int
	// Internal is the number of agent-internal operation records dropped.
	Internal int
	// Tombstones is the number of storage tombstones dropped.
	Tombstones int
	// Discarded is the number of operation records of retired enrolments
	// folded or removed.
	Discarded int
}

// Compact drops storage records that nothing needs any more, batch records
// per transaction. It runs after the operation store's own compaction. It is
// safe to interrupt between batches, and to run while operations run: each
// decision is made again inside the transaction that acts on it.
//
// It first finishes the discard of every retired enrolment: each held or
// unfinished storage operation of one is folded into its binding record and
// its finished ones are removed (the discard hook does the same before the
// discard is confirmed; this repeats it until nothing of the enrolment
// remains). Then it drops:
//
//   - a storage operation that is done or not performed, when its owning
//     operation has an op_id tombstone or its enrolment is retired, when a
//     finished create or delete is reflected by its binding record or storage
//     tombstone, and when no pool entry still carries its identifier. It
//     never drops a held operation, nor one whose owning operation is
//     OutcomeUnknown or FailedDirty in a live enrolment;
//   - an agent-internal operation that is done or not performed and not
//     referenced by a pool entry;
//   - a storage tombstone, once the operation store's VM tombstone of the same
//     key exists, no binding record remains and its delete operation is done
//     (or already compacted).
//
// It never drops a pool record (the epoch high-water mark only grows), a
// binding record (only the end of a fenced delete removes one) or a cache
// entry (only eviction removes one).
func Compact(ctx context.Context, j *journal.Store, o CompactOptions) (CompactResult, error) {
	if o.Batch <= 0 {
		o.Batch = DefaultCompactBatch
	}
	var res CompactResult
	var retired [][]byte
	if err := j.View(ctx, func(tx *journal.Tx) error {
		var err error
		retired, err = opstore.RetiredEnrolmentsTx(tx)
		return err
	}); err != nil {
		return res, fmt.Errorf("compact storage: read retired enrolments: %w", err)
	}
	for _, id := range retired {
		n, err := foldEnrolment(ctx, j, id, o.Batch, FoldOptions{Referenced: o.Referenced, OnSkip: o.OnSkip})
		res.Discarded += n
		if err != nil {
			return res, fmt.Errorf("compact storage: finish discard: %w", err)
		}
	}
	var after []byte
	for {
		n, more, next, err := compactOpsBatch(ctx, j, o, after)
		res.Ops += n
		if err != nil {
			return res, fmt.Errorf("compact storage: operations: %w", err)
		}
		if !more {
			break
		}
		after = next
	}
	n, err := compactInternal(ctx, j, o)
	res.Internal = n
	if err != nil {
		return res, fmt.Errorf("compact storage: internal operations: %w", err)
	}
	n, err = compactTombstones(ctx, j, o.Batch)
	res.Tombstones = n
	if err != nil {
		return res, fmt.Errorf("compact storage: tombstones: %w", err)
	}
	if err := mutantDrops(ctx, j); err != nil {
		return res, fmt.Errorf("compact storage: %w", err)
	}
	return res, nil
}

// errBatchFull ends a scan that read its share of records or found one more
// record to drop than the batch holds.
var errBatchFull = errors.New("compaction batch full")

type candidate struct {
	key []byte
	op  *pb.StorageOp
}

// droppableOp decides, inside tx, whether the finished storage operation at
// key may be dropped, apart from the pool-entry check (the caller makes it
// outside the transaction).
func droppableOp(tx *journal.Tx, key []byte, op *pb.StorageOp) (bool, error) {
	switch {
	case op.GetSubStep() == pb.StorageSubStep_STORAGE_SUB_STEP_HOLD:
		if !guard.Off(guard.StorageCompactHoldKept) {
			return false, nil
		}
	case !Terminal(op.GetSubStep()):
		return false, nil
	}
	ref, _, err := ParseOpKey(key)
	if err != nil {
		// A key that does not fit its layout: nothing can say what the
		// record explains, so it is kept (and does not stop the pass).
		return false, nil
	}
	retired, err := opstore.EnrolmentRetiredTx(tx, ref.EnrolmentID)
	if err != nil {
		return false, err
	}
	if !retired && !guard.Off(guard.StorageCompactLiveOwnerKept) {
		st, found, err := opstore.OpStateTx(tx, ref.EnrolmentID, ref.OpID)
		if err != nil {
			return false, err
		}
		if found && (st == opstore.StateOutcomeUnknown || st == opstore.StateFailedDirty) {
			return false, nil
		}
	}
	if !retired && !guard.Off(guard.StorageCompactOwnerTerminal) {
		tomb, err := opstore.OpTombstonedTx(tx, ref.EnrolmentID, ref.OpID)
		if err != nil {
			return false, err
		}
		if !tomb {
			return false, nil
		}
	}
	if op.GetSubStep() == pb.StorageSubStep_STORAGE_SUB_STEP_DONE && !guard.Off(guard.StorageCompactReflectedOnly) {
		reflected, err := reflects(tx, op)
		if errors.Is(err, ErrKey) {
			return false, nil // a VM identifier that fits no key: kept
		}
		if err != nil || !reflected {
			return false, err
		}
	}
	return true, nil
}

// reflects reports whether the binding record or the storage tombstone shows
// the effect of a finished create or delete. Other kinds are reflected by
// nothing else.
func reflects(tx *journal.Tx, op *pb.StorageOp) (bool, error) {
	switch op.GetKind() {
	case pb.StorageOpKind_STORAGE_OP_KIND_CREATE:
		_, found, err := GetBinding(tx, op.GetVmUid(), op.GetBindingId())
		if err != nil || found {
			return found, err
		}
		_, found, err = GetTombstone(tx, op.GetVmUid(), op.GetBindingId())
		return found, err
	case pb.StorageOpKind_STORAGE_OP_KIND_DELETE:
		_, found, err := GetTombstone(tx, op.GetVmUid(), op.GetBindingId())
		return found, err
	}
	return true, nil
}

// compactOpsBatch drops at most Batch storage operation records, scanning
// after the key after. It returns the records dropped, whether the scan
// stopped before the end of the bucket, and the key to resume after.
func compactOpsBatch(ctx context.Context, j *journal.Store, o CompactOptions, after []byte) (int, bool, []byte, error) {
	var cands []candidate
	more := false
	var last []byte
	visited := 0
	if err := j.View(ctx, func(tx *journal.Tx) error {
		cands, more, last, visited = nil, false, nil, 0
		return tx.ForEachAfter(BucketOps, nil, after, func(k, v []byte) error {
			if len(cands) == o.Batch || visited == o.Batch*compactScanFactor {
				more = true
				return errBatchFull
			}
			visited++
			last = k
			op := &pb.StorageOp{}
			if err := decode(BucketOps, v, op); err != nil {
				return err
			}
			ok, err := droppableOp(tx, k, op)
			if err != nil {
				return err
			}
			if ok {
				cands = append(cands, candidate{key: k, op: op})
			}
			return nil
		})
	}); err != nil && !errors.Is(err, errBatchFull) {
		return 0, false, nil, err
	}
	keep := cands[:0]
	for _, c := range cands {
		ref, err := referenced(ctx, o, c.op.GetPool(), c.key[idLen:2*idLen], guard.StorageCompactReferencedKept)
		if err != nil {
			return 0, false, nil, err
		}
		if !ref {
			keep = append(keep, c)
		}
	}
	if len(keep) == 0 {
		return 0, more, last, nil
	}
	dropped := 0
	if _, err := j.Update(ctx, func(tx *journal.Tx) error {
		dropped = 0
		for _, c := range keep {
			// The decision is made again where it acts: a record that
			// changed since the scan is not dropped.
			cur := &pb.StorageOp{}
			ok, err := get(tx, BucketOps, c.key, cur)
			if err != nil {
				return err
			}
			if !ok {
				continue
			}
			again, err := droppableOp(tx, c.key, cur)
			if err != nil {
				return err
			}
			if !again {
				continue
			}
			if err := tx.Delete(BucketOps, c.key); err != nil {
				return err
			}
			dropped++
		}
		return nil
	}); err != nil {
		return 0, false, nil, err
	}
	return dropped, more, last, nil
}

// referenced asks Options.Referenced, unless the guard that keeps referenced
// records is switched off in a mutation build.
func referenced(ctx context.Context, o CompactOptions, pool string, opID []byte, g guard.Name) (bool, error) {
	if o.Referenced == nil || guard.Off(g) {
		return false, nil
	}
	ok, err := o.Referenced(ctx, pool, append([]byte(nil), opID...))
	if err != nil {
		return false, fmt.Errorf("look for pool entries of an operation: %w", err)
	}
	return ok, nil
}

// compactInternal drops finished agent-internal operations that no pool entry
// references. Each transaction reads at most Batch*compactScanFactor records
// and drops at most Batch, so a large bucket never makes one pass read it all.
func compactInternal(ctx context.Context, j *journal.Store, o CompactOptions) (int, error) {
	total := 0
	var after []byte
	for {
		var cands []candidate
		more := false
		var last []byte
		visited := 0
		if err := j.View(ctx, func(tx *journal.Tx) error {
			cands, more, last, visited = nil, false, nil, 0
			return tx.ForEachAfter(BucketInternal, nil, after, func(k, v []byte) error {
				if len(cands) == o.Batch || visited == o.Batch*compactScanFactor {
					more = true
					return errBatchFull
				}
				visited++
				last = k
				op := &pb.StorageOp{}
				if err := decode(BucketInternal, v, op); err != nil {
					return err
				}
				if !Terminal(op.GetSubStep()) && !guard.Off(guard.StorageCompactInternalTerminal) {
					return nil
				}
				cands = append(cands, candidate{key: k, op: op})
				return nil
			})
		}); err != nil && !errors.Is(err, errBatchFull) {
			return total, err
		}
		var keep []candidate
		for _, c := range cands {
			ref, err := referenced(ctx, o, c.op.GetPool(), c.key, guard.StorageCompactInternalReferenced)
			if err != nil {
				return total, err
			}
			if !ref {
				keep = append(keep, c)
			}
		}
		if len(keep) > 0 {
			n := 0
			if _, err := j.Update(ctx, func(tx *journal.Tx) error {
				n = 0
				for _, c := range keep {
					cur := &pb.StorageOp{}
					ok, err := get(tx, BucketInternal, c.key, cur)
					if err != nil {
						return err
					}
					if !ok || (!Terminal(cur.GetSubStep()) && !guard.Off(guard.StorageCompactInternalTerminal)) {
						continue
					}
					if err := tx.Delete(BucketInternal, c.key); err != nil {
						return err
					}
					n++
				}
				return nil
			}); err != nil {
				return total, err
			}
			total += n
		}
		if !more {
			return total, nil
		}
		after = last
	}
}

// parseBindingKey splits lp(vm_uid) || binding_id.
func parseBindingKey(k []byte) (string, []byte, error) {
	if len(k) < 2 {
		return "", nil, fmt.Errorf("%w: binding key has %d bytes", ErrKey, len(k))
	}
	n := int(binary.BigEndian.Uint16(k))
	if len(k) != 2+n+idLen {
		return "", nil, fmt.Errorf("%w: binding key has %d bytes for a %d-byte vm uid", ErrKey, len(k), n)
	}
	return string(k[2 : 2+n]), append([]byte(nil), k[2+n:]...), nil
}

// tombstoneDroppable decides, inside tx, whether the storage tombstone at
// key may be dropped: the operation store's VM tombstone of the same key
// exists (its Delete completed and gives the same protection, and is never
// dropped), no binding record remains, and the storage delete operation is
// done or already compacted (compaction drops only finished operations).
func tombstoneDroppable(tx *journal.Tx, key []byte, t *pb.StorageTombstone) (bool, error) {
	if guard.Off(guard.StorageTombstoneKept) {
		return true, nil
	}
	vm, binding, err := parseBindingKey(key)
	if err != nil {
		return false, nil // a key that fits no layout is kept, not fatal
	}
	vmTomb, err := opstore.VMTombstonedTx(tx, vm, binding)
	if err != nil || !vmTomb {
		return false, err
	}
	_, found, err := GetBinding(tx, vm, binding)
	if err != nil || found {
		return false, err
	}
	prefix := make([]byte, 0, 2*idLen)
	prefix = append(append(prefix, t.GetEnrolmentId()...), t.GetDeleteOpId()...)
	open := false
	if err := tx.ForEach(BucketOps, prefix, func(_, v []byte) error {
		op := &pb.StorageOp{}
		if err := decode(BucketOps, v, op); err != nil {
			return err
		}
		if op.GetSubStep() != pb.StorageSubStep_STORAGE_SUB_STEP_DONE {
			open = true
		}
		return nil
	}); err != nil {
		return false, err
	}
	return !open, nil
}

// compactTombstones drops the storage tombstones the VM tombstone now covers,
// reading at most batch*compactScanFactor records per transaction.
func compactTombstones(ctx context.Context, j *journal.Store, batch int) (int, error) {
	total := 0
	var after []byte
	for {
		var keys [][]byte
		more := false
		var last []byte
		visited := 0
		if err := j.View(ctx, func(tx *journal.Tx) error {
			keys, more, last, visited = nil, false, nil, 0
			return tx.ForEachAfter(BucketTombstones, nil, after, func(k, v []byte) error {
				if len(keys) == batch || visited == batch*compactScanFactor {
					more = true
					return errBatchFull
				}
				visited++
				last = k
				t := &pb.StorageTombstone{}
				if err := decode(BucketTombstones, v, t); err != nil {
					return err
				}
				ok, err := tombstoneDroppable(tx, k, t)
				if err != nil {
					return err
				}
				if ok {
					keys = append(keys, k)
				}
				return nil
			})
		}); err != nil && !errors.Is(err, errBatchFull) {
			return total, err
		}
		if len(keys) > 0 {
			dropped := 0
			if _, err := j.Update(ctx, func(tx *journal.Tx) error {
				dropped = 0
				for _, k := range keys {
					t := &pb.StorageTombstone{}
					ok, err := get(tx, BucketTombstones, k, t)
					if err != nil {
						return err
					}
					if !ok {
						continue
					}
					again, err := tombstoneDroppable(tx, k, t)
					if err != nil {
						return err
					}
					if !again {
						continue
					}
					if err := tx.Delete(BucketTombstones, k); err != nil {
						return err
					}
					dropped++
				}
				return nil
			}); err != nil {
				return total, err
			}
			total += dropped
		}
		if !more {
			return total, nil
		}
		after = last
	}
}

// mutantDrops is what a mutation build adds when the guard that keeps a
// bucket's records is switched off: compaction then drops them. It does
// nothing in any other build.
func mutantDrops(ctx context.Context, j *journal.Store) error {
	for _, m := range []struct {
		g      guard.Name
		bucket string
	}{{guard.StorageBindingsKept, BucketBindings}, {guard.StoragePoolsKept, BucketPools}, {guard.StorageCacheKept, BucketCache}} {
		if !guard.Off(m.g) {
			continue
		}
		var keys [][]byte
		if err := j.View(ctx, func(tx *journal.Tx) error {
			return tx.ForEach(m.bucket, nil, func(k, _ []byte) error { keys = append(keys, k); return nil })
		}); err != nil {
			return err
		}
		if len(keys) == 0 {
			continue
		}
		if _, err := j.Update(ctx, func(tx *journal.Tx) error {
			for _, k := range keys {
				if err := tx.Delete(m.bucket, k); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}
