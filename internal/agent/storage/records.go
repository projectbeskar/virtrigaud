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
	"bytes"
	"errors"
	"fmt"

	"google.golang.org/protobuf/proto"

	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/journal/journalpb"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
)

// Errors returned by the typed record access.
var (
	// ErrEpochLowered is returned when a pool record would be written with an
	// epoch high-water mark below the stored one.
	ErrEpochLowered = errors.New("pool epoch high-water mark would decrease")
	// ErrNoTombstone is returned when a binding record would be removed
	// without its storage tombstone.
	ErrNoTombstone = errors.New("binding removal without a storage tombstone")
	// ErrCorruptRecord wraps a storage record that does not decode.
	ErrCorruptRecord = errors.New("storage record does not decode")
	// ErrInvalidRecord reports a record that is not written because it is
	// malformed.
	ErrInvalidRecord = errors.New("storage record invalid")
	// ErrNotCreatedBy is returned when a binding record would be removed
	// without its tombstone by an operation that did not create it.
	ErrNotCreatedBy = errors.New("binding not created by that operation")
)

// marshal is the deterministic encoding of every record.
var marshal = proto.MarshalOptions{Deterministic: true}

func put(tx *journal.Tx, bucket string, key []byte, m proto.Message) error {
	b, err := marshal.Marshal(m)
	if err != nil {
		return fmt.Errorf("encode %s record: %w", bucket, err)
	}
	return tx.Put(bucket, key, b)
}

func get(tx *journal.Tx, bucket string, key []byte, m proto.Message) (bool, error) {
	b, err := tx.Get(bucket, key)
	if err != nil {
		return false, fmt.Errorf("read %s record: %w", bucket, err)
	}
	if b == nil {
		return false, nil
	}
	if err := proto.Unmarshal(b, m); err != nil {
		return false, fmt.Errorf("%w: %s: %w", ErrCorruptRecord, bucket, err)
	}
	return true, nil
}

func has(tx *journal.Tx, bucket string, key []byte) (bool, error) {
	b, err := tx.Get(bucket, key)
	if err != nil {
		return false, fmt.Errorf("read %s record: %w", bucket, err)
	}
	return b != nil, nil
}

// decode decodes one value read by ForEach.
func decode(bucket string, v []byte, m proto.Message) error {
	if err := proto.Unmarshal(v, m); err != nil {
		return fmt.Errorf("%w: %s: %w", ErrCorruptRecord, bucket, err)
	}
	return nil
}

// Terminal reports whether s ends a storage operation: done or not
// performed. A hold does not: it keeps its binding in doubt.
func Terminal(s pb.StorageSubStep) bool {
	return s == pb.StorageSubStep_STORAGE_SUB_STEP_DONE || s == pb.StorageSubStep_STORAGE_SUB_STEP_NOT_PERFORMED
}

// binding-operation kinds act on one binding and carry its identity.
func bindingKind(k pb.StorageOpKind) bool {
	switch k {
	case pb.StorageOpKind_STORAGE_OP_KIND_CREATE, pb.StorageOpKind_STORAGE_OP_KIND_RESIZE,
		pb.StorageOpKind_STORAGE_OP_KIND_DELETE, pb.StorageOpKind_STORAGE_OP_KIND_REVERT:
		return true
	}
	return false
}

// GetPool reads the pool record named name.
func GetPool(tx *journal.Tx, name string) (*pb.StoragePool, bool, error) {
	k, err := PoolKey(name)
	if err != nil {
		return nil, false, err
	}
	p := &pb.StoragePool{}
	ok, err := get(tx, BucketPools, k, p)
	return p, ok, err
}

// PutPool writes the pool record named name. It refuses a record whose
// epoch_hw is below the stored one: the high-water mark is a field of the
// record, never derived from other records, and only grows, so that no
// compaction or rewrite can make a later epoch check read a rolled-back pool.
func PutPool(tx *journal.Tx, name string, p *pb.StoragePool) error {
	k, err := PoolKey(name)
	if err != nil {
		return err
	}
	if p.GetPoolUuid() == "" {
		return fmt.Errorf("%w: pool has no uuid", ErrInvalidRecord)
	}
	old := &pb.StoragePool{}
	ok, err := get(tx, BucketPools, k, old)
	if err != nil {
		return err
	}
	if ok && p.GetEpochHw() < old.GetEpochHw() && !guard.Off(guard.StorageEpochNeverLower) {
		return fmt.Errorf("%w: pool %q: %d below %d", ErrEpochLowered, name, p.GetEpochHw(), old.GetEpochHw())
	}
	return put(tx, BucketPools, k, p)
}

// GetOp reads the storage operation of ref at sub-key sub.
func GetOp(tx *journal.Tx, ref opstore.OpRef, sub uint16) (*pb.StorageOp, bool, error) {
	k, err := OpKey(ref, sub)
	if err != nil {
		return nil, false, err
	}
	op := &pb.StorageOp{}
	ok, err := get(tx, BucketOps, k, op)
	return op, ok, err
}

// PutOp writes the storage operation of ref at sub-key sub. A binding
// operation must name its pool and a VM and binding that fit the binding key
// layout. The record carries its owner (enrolment_id, op_id) in its own fields
// as well as in its key: empty fields are filled from ref, and fields that name
// another owner are refused (ErrInvalidRecord), so that a record read by key
// can be checked against it.
func PutOp(tx *journal.Tx, ref opstore.OpRef, sub uint16, op *pb.StorageOp) error {
	k, err := OpKey(ref, sub)
	if err != nil {
		return err
	}
	switch {
	case op.GetKind() == pb.StorageOpKind_STORAGE_OP_KIND_UNSPECIFIED, op.GetSubStep() == pb.StorageSubStep_STORAGE_SUB_STEP_UNSPECIFIED:
		return fmt.Errorf("%w: operation has no kind or sub-step", ErrInvalidRecord)
	case op.GetKind() == pb.StorageOpKind_STORAGE_OP_KIND_CACHE_PUBLISH || op.GetKind() == pb.StorageOpKind_STORAGE_OP_KIND_CACHE_EVICT ||
		op.GetKind() == pb.StorageOpKind_STORAGE_OP_KIND_TRASH_GC:
		return fmt.Errorf("%w: kind %v is an agent-internal operation (use PutInternalOp)", ErrInvalidRecord, op.GetKind())
	case bindingKind(op.GetKind()) && op.GetPool() == "":
		return fmt.Errorf("%w: a binding operation names its pool", ErrInvalidRecord)
	}
	if bindingKind(op.GetKind()) {
		// The VM and binding must fit the key layout the binding and its
		// tombstone use, or nothing could ever place the record.
		if _, err := BindingKey(op.GetVmUid(), op.GetBindingId()); err != nil {
			return fmt.Errorf("%w: %w", ErrInvalidRecord, err)
		}
	}
	// The operation names its owner in its own fields as well as in its key.
	// Empty fields are filled from the key; fields that name another owner are
	// refused.
	mismatch := (len(op.GetEnrolmentId()) != 0 && !bytes.Equal(op.GetEnrolmentId(), ref.EnrolmentID)) ||
		(len(op.GetOpId()) != 0 && !bytes.Equal(op.GetOpId(), ref.OpID))
	if mismatch && !guard.Off(guard.StoragePutOpOwnerMatch) {
		return fmt.Errorf("%w: the operation names an owner other than its key", ErrInvalidRecord)
	}
	own, ok := proto.Clone(op).(*pb.StorageOp)
	if !ok {
		return fmt.Errorf("%w: operation does not clone", ErrInvalidRecord)
	}
	own.EnrolmentId, own.OpId = append([]byte(nil), ref.EnrolmentID...), append([]byte(nil), ref.OpID...)
	return put(tx, BucketOps, k, own)
}

// DeleteOp removes the storage operation of ref at sub-key sub. Only a
// terminal operation may be removed, and a compaction or discard pass is the
// caller.
func DeleteOp(tx *journal.Tx, ref opstore.OpRef, sub uint16) error {
	k, err := OpKey(ref, sub)
	if err != nil {
		return err
	}
	return tx.Delete(BucketOps, k)
}

// GetInternalOp reads an agent-internal operation.
func GetInternalOp(tx *journal.Tx, opID []byte) (*pb.StorageOp, bool, error) {
	k, err := InternalKey(opID)
	if err != nil {
		return nil, false, err
	}
	op := &pb.StorageOp{}
	ok, err := get(tx, BucketInternal, k, op)
	return op, ok, err
}

// PutInternalOp writes an agent-internal operation (cache publish, eviction
// or trash collection).
func PutInternalOp(tx *journal.Tx, opID []byte, op *pb.StorageOp) error {
	k, err := InternalKey(opID)
	if err != nil {
		return err
	}
	switch op.GetKind() {
	case pb.StorageOpKind_STORAGE_OP_KIND_CACHE_PUBLISH, pb.StorageOpKind_STORAGE_OP_KIND_CACHE_EVICT, pb.StorageOpKind_STORAGE_OP_KIND_TRASH_GC:
	default:
		return fmt.Errorf("%w: kind %v is not an agent-internal operation", ErrInvalidRecord, op.GetKind())
	}
	if op.GetSubStep() == pb.StorageSubStep_STORAGE_SUB_STEP_UNSPECIFIED {
		return fmt.Errorf("%w: operation has no sub-step", ErrInvalidRecord)
	}
	return put(tx, BucketInternal, k, op)
}

// DeleteInternalOp removes an agent-internal operation.
func DeleteInternalOp(tx *journal.Tx, opID []byte) error {
	k, err := InternalKey(opID)
	if err != nil {
		return err
	}
	return tx.Delete(BucketInternal, k)
}

// GetBinding reads the binding record of a VM placement.
func GetBinding(tx *journal.Tx, vmUID string, bindingID []byte) (*pb.StorageBinding, bool, error) {
	k, err := BindingKey(vmUID, bindingID)
	if err != nil {
		return nil, false, err
	}
	b := &pb.StorageBinding{}
	ok, err := get(tx, BucketBindings, k, b)
	return b, ok, err
}

// PutBinding writes the binding record of a VM placement.
func PutBinding(tx *journal.Tx, vmUID string, bindingID []byte, b *pb.StorageBinding) error {
	k, err := BindingKey(vmUID, bindingID)
	if err != nil {
		return err
	}
	if b.GetPool() == "" || b.GetState() == pb.StorageBindingState_STORAGE_BINDING_STATE_UNSPECIFIED {
		return fmt.Errorf("%w: binding has no pool or state", ErrInvalidRecord)
	}
	return put(tx, BucketBindings, k, b)
}

// RemoveBinding removes the binding record of a VM placement. It refuses
// (ErrNoTombstone) unless the storage tombstone of the same key exists in the
// same transaction: a binding disappears only as the end of a fenced delete,
// whose tombstone was committed at its intent, so that a re-create of the
// binding is refused from then on.
func RemoveBinding(tx *journal.Tx, vmUID string, bindingID []byte) error {
	k, err := BindingKey(vmUID, bindingID)
	if err != nil {
		return err
	}
	if !guard.Off(guard.StorageBindingRemovalNeedsTombstone) {
		ok, err := has(tx, BucketTombstones, k)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("%w: vm %q", ErrNoTombstone, vmUID)
		}
	}
	return tx.Delete(BucketBindings, k)
}

// RemoveCreatedBinding removes the binding record of a VM placement without
// a storage tombstone, for the undo of the create that made it: it refuses
// (ErrNotCreatedBy) unless the record names createOp as its creator. Such an
// undo is a compensation, and the only later creator of the placement is a
// legitimate retry, which a tombstone would refuse.
func RemoveCreatedBinding(tx *journal.Tx, vmUID string, bindingID []byte, createOp opstore.OpRef) error {
	k, err := BindingKey(vmUID, bindingID)
	if err != nil {
		return err
	}
	b := &pb.StorageBinding{}
	ok, err := get(tx, BucketBindings, k, b)
	if err != nil || !ok {
		return err
	}
	own := bytes.Equal(b.GetCreateOp().GetEnrolmentId(), createOp.EnrolmentID) && bytes.Equal(b.GetCreateOp().GetOpId(), createOp.OpID)
	if !own && !guard.Off(guard.StorageUndoOwnBinding) {
		return fmt.Errorf("%w: vm %q", ErrNotCreatedBy, vmUID)
	}
	return tx.Delete(BucketBindings, k)
}

// GetTombstone reads the storage tombstone of a VM placement.
func GetTombstone(tx *journal.Tx, vmUID string, bindingID []byte) (*pb.StorageTombstone, bool, error) {
	k, err := BindingKey(vmUID, bindingID)
	if err != nil {
		return nil, false, err
	}
	t := &pb.StorageTombstone{}
	ok, err := get(tx, BucketTombstones, k, t)
	return t, ok, err
}

// PutTombstone writes the storage tombstone of a VM placement. There is no
// function that removes one outside compaction.
func PutTombstone(tx *journal.Tx, vmUID string, bindingID []byte, t *pb.StorageTombstone) error {
	k, err := BindingKey(vmUID, bindingID)
	if err != nil {
		return err
	}
	if len(t.GetDeleteOpId()) != idLen || len(t.GetEnrolmentId()) != idLen {
		return fmt.Errorf("%w: tombstone names the delete operation and its enrolment", ErrInvalidRecord)
	}
	return put(tx, BucketTombstones, k, t)
}

// Tombstoned reports whether a storage tombstone or the operation store's VM
// tombstone exists for the placement: a create must refuse it (the binding
// was deleted, or its delete began).
func Tombstoned(tx *journal.Tx, vmUID string, bindingID []byte) (bool, error) {
	k, err := BindingKey(vmUID, bindingID)
	if err != nil {
		return false, err
	}
	ok, err := has(tx, BucketTombstones, k)
	if err != nil || ok {
		return ok, err
	}
	return opstore.VMTombstonedTx(tx, vmUID, bindingID)
}

// GetCache reads a cache entry.
func GetCache(tx *journal.Tx, pool string, digest []byte, format byte) (*pb.StorageCacheEntry, bool, error) {
	k, err := CacheKey(pool, digest, format)
	if err != nil {
		return nil, false, err
	}
	e := &pb.StorageCacheEntry{}
	ok, err := get(tx, BucketCache, k, e)
	return e, ok, err
}

// PutCache writes a cache entry.
func PutCache(tx *journal.Tx, pool string, digest []byte, format byte, e *pb.StorageCacheEntry) error {
	k, err := CacheKey(pool, digest, format)
	if err != nil {
		return err
	}
	if e.GetState() == pb.StorageCacheState_STORAGE_CACHE_STATE_UNSPECIFIED {
		return fmt.Errorf("%w: cache entry has no state", ErrInvalidRecord)
	}
	return put(tx, BucketCache, k, e)
}

// DeleteCache removes a cache entry. Only the eviction protocol removes one.
func DeleteCache(tx *journal.Tx, pool string, digest []byte, format byte) error {
	k, err := CacheKey(pool, digest, format)
	if err != nil {
		return err
	}
	return tx.Delete(BucketCache, k)
}

// errFound stops a scan at the first record.
var errFound = errors.New("record found")

// HasRecords reports whether the store holds any binding, storage operation
// or pool record: a store that does is served only by the executor that
// wrote them. A store that never had the storage buckets holds none.
func HasRecords(tx *journal.Tx) (bool, error) {
	for _, b := range []string{BucketBindings, BucketOps, BucketPools} {
		err := tx.ForEach(b, nil, func(_, _ []byte) error { return errFound })
		if errors.Is(err, errFound) {
			return true, nil
		}
		if err != nil {
			return false, fmt.Errorf("look for %s records: %w", b, err)
		}
	}
	return false, nil
}
