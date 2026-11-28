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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/journal/journalpb"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage"
)

func (f *fx) putBinding(vm string, b []byte, state pb.StorageBindingState) {
	f.t.Helper()
	f.update(func(tx *journal.Tx) error {
		return storage.PutBinding(tx, vm, b, &pb.StorageBinding{Pool: "pool-a", State: state})
	})
}

func (f *fx) putTombstone(vm string, b []byte, del opstore.OpRef) {
	f.t.Helper()
	f.update(func(tx *journal.Tx) error {
		return storage.PutTombstone(tx, vm, b, &pb.StorageTombstone{DeleteOpId: del.OpID, EnrolmentId: del.EnrolmentID, IntentSeq: 1})
	})
}

func (f *fx) hasTombstone(vm string, b []byte) bool {
	f.t.Helper()
	var ok bool
	f.view(func(tx *journal.Tx) error {
		var err error
		_, ok, err = storage.GetTombstone(tx, vm, b)
		return err
	})
	return ok
}

// TestCompact_Ops: one case per reason a storage operation record is dropped
// or kept.
func TestCompact_Ops(t *testing.T) {
	live := pb.StorageBindingState_STORAGE_BINDING_STATE_LIVE
	tests := []struct {
		name string
		// build writes the state and returns the operation record to watch.
		build func(f *fx, vm string, b []byte) opstore.OpRef
		// referenced makes the pool report an entry for every operation.
		referenced bool
		wantDrop   bool
	}{
		{name: "done create reflected by its binding, owner finished", wantDrop: true,
			build: func(f *fx, vm string, b []byte) opstore.OpRef {
				ref, st := f.run(vm, b, kCreate)
				require.Equal(t, opstore.StateCompleted, st)
				f.putOp(ref, 0, bindingOp(opCr, vm, b, done))
				f.putBinding(vm, b, live)
				return ref
			}},
		{name: "done create reflected by a storage tombstone", wantDrop: true,
			build: func(f *fx, vm string, b []byte) opstore.OpRef {
				ref, _ := f.run(vm, b, kCreate)
				f.putOp(ref, 0, bindingOp(opCr, vm, b, done))
				f.putTombstone(vm, b, opstore.OpRef{EnrolmentID: f.enrol, OpID: rid()})
				return ref
			}},
		{name: "not performed create needs no binding", wantDrop: true,
			build: func(f *fx, vm string, b []byte) opstore.OpRef {
				ref, _ := f.run(vm, b, kCreate)
				f.putOp(ref, 0, bindingOp(opCr, vm, b, notPerf))
				return ref
			}},
		{name: "done delete reflected by its tombstone", wantDrop: true,
			build: func(f *fx, vm string, b []byte) opstore.OpRef {
				ref, _ := f.run(vm, b, kCreate)
				f.putOp(ref, 3, bindingOp(opDel, vm, b, done))
				f.putTombstone(vm, b, ref)
				return ref
			}},
		{name: "done resize needs no reflection", wantDrop: true,
			build: func(f *fx, vm string, b []byte) opstore.OpRef {
				ref, _ := f.run(vm, b, kCreate)
				f.putOp(ref, 1, bindingOp(opRes, vm, b, done))
				return ref
			}},
		{name: "held operation is kept", wantDrop: false,
			build: func(f *fx, vm string, b []byte) opstore.OpRef {
				ref, _ := f.run(vm, b, kCreate)
				op := bindingOp(opCr, vm, b, hold)
				op.HoldReason = "publish_unverifiable"
				f.putOp(ref, 0, op)
				f.putBinding(vm, b, live)
				return ref
			}},
		{name: "unfinished operation is kept", wantDrop: false,
			build: func(f *fx, vm string, b []byte) opstore.OpRef {
				ref, _ := f.run(vm, b, kCreate)
				f.putOp(ref, 0, bindingOp(opCr, vm, b, staged))
				return ref
			}},
		{name: "owner failed dirty keeps it", wantDrop: false,
			build: func(f *fx, vm string, b []byte) opstore.OpRef {
				ref, st := f.run(vm, b, kPowerOff)
				require.Equal(t, opstore.StateFailedDirty, st)
				f.putOp(ref, 0, bindingOp(opRes, vm, b, done))
				return ref
			}},
		{name: "owner outcome unknown keeps it", wantDrop: false,
			build: func(f *fx, vm string, b []byte) opstore.OpRef {
				ref, st := f.run(vm, b, kPowerOn)
				require.Equal(t, opstore.StateOutcomeUnknown, st)
				f.putOp(ref, 0, bindingOp(opRes, vm, b, done))
				return ref
			}},
		{name: "owner still executing keeps it", wantDrop: false,
			build: func(f *fx, vm string, b []byte) opstore.OpRef {
				ref := f.executing(vm, b)
				f.putOp(ref, 0, bindingOp(opRes, vm, b, done))
				return ref
			}},
		{name: "a pool entry still carries its identifier", wantDrop: false, referenced: true,
			build: func(f *fx, vm string, b []byte) opstore.OpRef {
				ref, _ := f.run(vm, b, kCreate)
				f.putOp(ref, 0, bindingOp(opRes, vm, b, done))
				return ref
			}},
		{name: "done create with neither binding nor tombstone is kept", wantDrop: false,
			build: func(f *fx, vm string, b []byte) opstore.OpRef {
				ref, _ := f.run(vm, b, kCreate)
				f.putOp(ref, 0, bindingOp(opCr, vm, b, done))
				return ref
			}},
		{name: "done delete without its tombstone is kept", wantDrop: false,
			build: func(f *fx, vm string, b []byte) opstore.OpRef {
				ref, _ := f.run(vm, b, kCreate)
				f.putOp(ref, 3, bindingOp(opDel, vm, b, done))
				return ref
			}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newFx(t)
			vm, b := "vm-1", rid()
			ref := tc.build(f, vm, b)
			var sub uint16
			f.view(func(tx *journal.Tx) error {
				return tx.ForEach(storage.BucketOps, nil, func(k, _ []byte) error {
					r, s, err := storage.ParseOpKey(k)
					if err == nil && bytes.Equal(r.OpID, ref.OpID) {
						sub = s
					}
					return err
				})
			})
			opts := storage.CompactOptions{}
			if tc.referenced {
				opts.Referenced = func(_ context.Context, pool string, opID []byte) (bool, error) {
					return pool == "pool-a" && bytes.Equal(opID, ref.OpID), nil
				}
			}
			res := f.compact(opts)
			assert.Equal(t, !tc.wantDrop, f.hasOp(ref, sub), "operation record present after compaction")
			if tc.wantDrop {
				assert.Equal(t, 1, res.Ops)
			} else {
				assert.Zero(t, res.Ops)
			}
		})
	}
}

// TestCompact_Internal: an agent-internal operation is dropped when it is
// done or not performed and no pool entry carries its identifier.
func TestCompact_Internal(t *testing.T) {
	cache := pb.StorageOpKind_STORAGE_OP_KIND_CACHE_PUBLISH
	tests := []struct {
		name       string
		step       pb.StorageSubStep
		referenced bool
		wantDrop   bool
	}{
		{"done", done, false, true},
		{"not performed", notPerf, false, true},
		{"unfinished", pb.StorageSubStep_STORAGE_SUB_STEP_PUBLISHING, false, false},
		{"done but a cache-tmp entry carries its id", done, true, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newFx(t)
			id := rid()
			f.update(func(tx *journal.Tx) error {
				return storage.PutInternalOp(tx, id, &pb.StorageOp{Kind: cache, Pool: "pool-a", SubStep: tc.step})
			})
			opts := storage.CompactOptions{}
			if tc.referenced {
				opts.Referenced = func(_ context.Context, _ string, opID []byte) (bool, error) { return bytes.Equal(opID, id), nil }
			}
			res := f.compact(opts)
			var present bool
			f.view(func(tx *journal.Tx) error {
				var err error
				_, present, err = storage.GetInternalOp(tx, id)
				return err
			})
			assert.Equal(t, !tc.wantDrop, present)
			if tc.wantDrop {
				assert.Equal(t, 1, res.Internal)
			}
		})
	}
}

// TestCompact_InternalOpsLiveApartFromEnrolmentOps: an internal operation is
// keyed by its own id in its own bucket, so an enrolment with the all-zero id
// aliases nothing, and compacting or discarding that enrolment's operations
// never touches it.
func TestCompact_InternalOpsLiveApartFromEnrolmentOps(t *testing.T) {
	f := newFx(t)
	id := rid()
	f.update(func(tx *journal.Tx) error {
		return storage.PutInternalOp(tx, id, &pb.StorageOp{Kind: pb.StorageOpKind_STORAGE_OP_KIND_CACHE_EVICT, SubStep: pb.StorageSubStep_STORAGE_SUB_STEP_INTENT})
	})
	zero := opstore.OpRef{EnrolmentID: make([]byte, 16), OpID: id}
	f.putOp(zero, 0, bindingOp(opRes, "vm-z", rid(), done))
	f.update(func(tx *journal.Tx) error { return nil })
	require.True(t, f.hasOp(zero, 0))
	var internal bool
	f.view(func(tx *journal.Tx) error {
		var err error
		_, internal, err = storage.GetInternalOp(tx, id)
		return err
	})
	require.True(t, internal)
	// The all-zero enrolment is not an enrolment of the store: its operation
	// has no owner and stays.
	f.compact(storage.CompactOptions{})
	assert.True(t, f.hasOp(zero, 0))
	f.view(func(tx *journal.Tx) error {
		_, internal, _ = storage.GetInternalOp(tx, id)
		return nil
	})
	assert.True(t, internal, "an unfinished internal operation is kept")
}

// TestCompact_Tombstones: a storage tombstone stays until the operation
// store's VM tombstone of the same key exists, no binding record remains and
// its delete operation is done.
func TestCompact_Tombstones(t *testing.T) {
	live := pb.StorageBindingState_STORAGE_BINDING_STATE_LIVE
	tests := []struct {
		name     string
		build    func(f *fx, vm string, b []byte) // writes the storage tombstone and its surroundings
		wantDrop bool
	}{
		{name: "no VM tombstone yet", wantDrop: false,
			build: func(f *fx, vm string, b []byte) {
				f.putTombstone(vm, b, opstore.OpRef{EnrolmentID: f.enrol, OpID: rid()})
			}},
		{name: "VM tombstone exists, delete operation compacted", wantDrop: true,
			build: func(f *fx, vm string, b []byte) {
				del, st := f.run(vm, b, kDelete)
				require.Equal(t, opstore.StateCompleted, st)
				f.putTombstone(vm, b, del)
			}},
		{name: "VM tombstone exists, delete operation done", wantDrop: true,
			build: func(f *fx, vm string, b []byte) {
				del, _ := f.run(vm, b, kDelete)
				f.putOp(del, 0, bindingOp(opDel, vm, b, done))
				f.putTombstone(vm, b, del)
			}},
		{name: "VM tombstone exists, delete operation held", wantDrop: false,
			build: func(f *fx, vm string, b []byte) {
				del, _ := f.run(vm, b, kDelete)
				f.putOp(del, 0, bindingOp(opDel, vm, b, hold))
				f.putTombstone(vm, b, del)
			}},
		{name: "VM tombstone exists, a binding record remains", wantDrop: false,
			build: func(f *fx, vm string, b []byte) {
				del, _ := f.run(vm, b, kDelete)
				f.putTombstone(vm, b, del)
				f.putBinding(vm, b, live)
			}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newFx(t)
			vm, b := "vm-1", rid()
			tc.build(f, vm, b)
			res := f.compact(storage.CompactOptions{})
			assert.Equal(t, !tc.wantDrop, f.hasTombstone(vm, b))
			if tc.wantDrop {
				assert.Equal(t, 1, res.Tombstones)
			}
			// The protection outlives the storage tombstone: a create is
			// still refused through the VM tombstone.
			if tc.wantDrop {
				f.view(func(tx *journal.Tx) error {
					ok, err := storage.Tombstoned(tx, vm, b)
					assert.True(t, ok)
					return err
				})
			}
		})
	}
}

// TestCompact_NeverDropsPoolsBindingsOrCache: compaction leaves pool, binding
// and cache records alone, and a pool's epoch high-water mark never
// decreases, by compaction or by a write.
func TestCompact_NeverDropsPoolsBindingsOrCache(t *testing.T) {
	f := newFx(t)
	vm, b := "vm-1", rid()
	digest := bytes.Repeat([]byte{7}, 32)
	f.update(func(tx *journal.Tx) error {
		if err := storage.PutPool(tx, "pool-a", &pb.StoragePool{PoolUuid: "u-1", EpochHw: 9,
			State: pb.StoragePoolState_STORAGE_POOL_STATE_READY}); err != nil {
			return err
		}
		if err := storage.PutBinding(tx, vm, b, &pb.StorageBinding{Pool: "pool-a", State: pb.StorageBindingState_STORAGE_BINDING_STATE_LIVE}); err != nil {
			return err
		}
		return storage.PutCache(tx, "pool-a", digest, 1, &pb.StorageCacheEntry{State: pb.StorageCacheState_STORAGE_CACHE_STATE_PUBLISHED})
	})
	f.compact(storage.CompactOptions{})
	f.view(func(tx *journal.Tx) error {
		p, ok, err := storage.GetPool(tx, "pool-a")
		require.NoError(t, err)
		require.True(t, ok, "pool record dropped")
		assert.EqualValues(t, 9, p.GetEpochHw())
		_, ok, err = storage.GetBinding(tx, vm, b)
		require.NoError(t, err)
		assert.True(t, ok, "binding record dropped")
		_, ok, err = storage.GetCache(tx, "pool-a", digest, 1)
		require.NoError(t, err)
		assert.True(t, ok, "cache entry dropped")
		return nil
	})
}

// TestCompact_EmptyStoreWritesNothing: a compaction with nothing to drop
// commits nothing.
func TestCompact_EmptyStoreWritesNothing(t *testing.T) {
	f := newFx(t)
	before := f.j.Position()
	res := f.compact(storage.CompactOptions{})
	assert.Equal(t, storage.CompactResult{}, res)
	assert.Equal(t, before, f.j.Position())
}

// TestCompact_Batches: with a small batch, every droppable record goes in
// several transactions and the rest stays.
func TestCompact_Batches(t *testing.T) {
	f := newFx(t)
	var gone, kept []opstore.OpRef
	for i := 0; i < 10; i++ {
		vm, b := "vm-batch-"+string(rune('a'+i)), rid()
		ref, _ := f.run(vm, b, kCreate)
		if i%3 == 0 {
			f.putOp(ref, 0, bindingOp(opCr, vm, b, staged))
			kept = append(kept, ref)
			continue
		}
		f.putOp(ref, 0, bindingOp(opRes, vm, b, done))
		gone = append(gone, ref)
	}
	res := f.compact(storage.CompactOptions{Batch: 2})
	assert.Equal(t, len(gone), res.Ops)
	for _, r := range gone {
		assert.False(t, f.hasOp(r, 0))
	}
	for _, r := range kept {
		assert.True(t, f.hasOp(r, 0))
	}
}
