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
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/journal/journalpb"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal/journaltest"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage"
)

func TestBuckets_NoneReserved(t *testing.T) {
	seen := map[string]bool{}
	for _, b := range storage.Buckets() {
		assert.False(t, strings.HasPrefix(b, "journal."), b)
		assert.True(t, strings.HasPrefix(b, "stor_"), b)
		assert.False(t, seen[b], "duplicate %s", b)
		seen[b] = true
	}
	assert.Len(t, storage.Buckets(), 7)
}

func TestKeys_Layouts(t *testing.T) {
	ref := opstore.OpRef{EnrolmentID: rid(), OpID: rid()}

	k, err := storage.OpKey(ref, 5)
	require.NoError(t, err)
	assert.Len(t, k, 34)
	got, sub, err := storage.ParseOpKey(k)
	require.NoError(t, err)
	assert.Equal(t, ref, got)
	assert.EqualValues(t, 5, sub)

	// An enrolment's records share a prefix; the sub-key orders last.
	k2, _ := storage.OpKey(ref, 6)
	assert.True(t, bytes.HasPrefix(k2, storage.EnrolmentPrefix(ref.EnrolmentID)))
	assert.Equal(t, -1, bytes.Compare(k, k2))

	_, err = storage.OpKey(opstore.OpRef{EnrolmentID: []byte{1}, OpID: ref.OpID}, 0)
	assert.ErrorIs(t, err, storage.ErrKey)
	_, _, err = storage.ParseOpKey(k[:10])
	assert.ErrorIs(t, err, storage.ErrKey)

	// The reserved compensation sub-key keeps the step number in its low bits
	// and never collides with a step's own key.
	c, err := storage.CompensationSubKey(7)
	require.NoError(t, err)
	assert.EqualValues(t, 0x4007, c)
	assert.True(t, storage.IsCompensationSubKey(c))
	own, err := storage.StepSubKey(7)
	require.NoError(t, err)
	assert.False(t, storage.IsCompensationSubKey(own))
	assert.NotEqual(t, own, c)
	_, err = storage.StepSubKey(0x4000)
	assert.ErrorIs(t, err, storage.ErrKey)
	_, err = storage.CompensationSubKey(-1)
	assert.ErrorIs(t, err, storage.ErrKey)

	_, err = storage.InternalKey([]byte{1, 2})
	assert.ErrorIs(t, err, storage.ErrKey)
	_, err = storage.PoolKey("")
	assert.ErrorIs(t, err, storage.ErrKey)
	_, err = storage.CacheKey("p", []byte{1}, 1)
	assert.ErrorIs(t, err, storage.ErrKey)
	_, err = storage.BindingKey("vm", []byte{1})
	assert.ErrorIs(t, err, storage.ErrKey)
}

// A compensation sub-key's record never overwrites the record of the step it
// undoes.
func TestOps_CompensationKeyIsDistinct(t *testing.T) {
	f := newFx(t)
	ref := opstore.OpRef{EnrolmentID: f.enrol, OpID: rid()}
	vm, b := "vm-1", rid()
	own, _ := storage.StepSubKey(2)
	comp, _ := storage.CompensationSubKey(2)
	f.putOp(ref, own, bindingOp(opCr, vm, b, done))
	f.putOp(ref, comp, bindingOp(opDel, vm, b, staged))
	var a, c *pb.StorageOp
	f.view(func(tx *journal.Tx) error {
		a, _, _ = storage.GetOp(tx, ref, own)
		c, _, _ = storage.GetOp(tx, ref, comp)
		return nil
	})
	assert.Equal(t, opCr, a.GetKind())
	assert.Equal(t, opDel, c.GetKind())
}

// The storage tombstone has the key of the operation store's VM tombstone.
func TestTombstoneKeyMatchesVMTombstone(t *testing.T) {
	f := newFx(t)
	vm, b := "vm-1", rid()
	_, st := f.run(vm, b, kDelete)
	require.Equal(t, opstore.StateCompleted, st)
	f.view(func(tx *journal.Tx) error {
		ok, err := opstore.VMTombstonedTx(tx, vm, b)
		require.NoError(t, err)
		require.True(t, ok)
		k, err := storage.BindingKey(vm, b)
		require.NoError(t, err)
		assert.Equal(t, opstore.VMTombstoneKey(vm, b), k)
		tomb, err := storage.Tombstoned(tx, vm, b)
		require.NoError(t, err)
		assert.True(t, tomb, "a create is refused through the VM tombstone alone")
		return nil
	})
}

func TestPutOp_Validation(t *testing.T) {
	f := newFx(t)
	ref := opstore.OpRef{EnrolmentID: f.enrol, OpID: rid()}
	b := rid()
	tests := []struct {
		name string
		op   *pb.StorageOp
		ok   bool
	}{
		{"valid create", bindingOp(opCr, "vm", b, done), true},
		{"no kind", &pb.StorageOp{SubStep: done}, false},
		{"no sub-step", &pb.StorageOp{Kind: opCr, VmUid: "vm", BindingId: b, Pool: "p"}, false},
		{"binding operation without a vm", &pb.StorageOp{Kind: opCr, BindingId: b, Pool: "p", SubStep: done}, false},
		{"binding operation without a binding", &pb.StorageOp{Kind: opCr, VmUid: "vm", Pool: "p", SubStep: done}, false},
		{"binding operation without a pool", &pb.StorageOp{Kind: opCr, VmUid: "vm", BindingId: b, SubStep: done}, false},
		{"internal kind in the operation bucket", &pb.StorageOp{Kind: pb.StorageOpKind_STORAGE_OP_KIND_CACHE_PUBLISH, SubStep: done}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := f.j.Update(context.Background(), func(tx *journal.Tx) error { return storage.PutOp(tx, ref, 0, tc.op) })
			if tc.ok {
				require.NoError(t, err)
				return
			}
			assert.ErrorIs(t, err, storage.ErrInvalidRecord)
		})
	}
	_, err := f.j.Update(context.Background(), func(tx *journal.Tx) error {
		return storage.PutInternalOp(tx, rid(), bindingOp(opCr, "vm", b, done))
	})
	assert.ErrorIs(t, err, storage.ErrInvalidRecord, "a binding kind in the internal bucket")
}

// The pool's epoch high-water mark only grows.
func TestPutPool_EpochNeverLowers(t *testing.T) {
	f := newFx(t)
	put := func(epoch uint64) error {
		_, err := f.j.Update(context.Background(), func(tx *journal.Tx) error {
			return storage.PutPool(tx, "pool-a", &pb.StoragePool{PoolUuid: "u", EpochHw: epoch})
		})
		return err
	}
	require.NoError(t, put(5))
	require.NoError(t, put(5))
	require.NoError(t, put(6))
	err := put(3)
	assert.ErrorIs(t, err, storage.ErrEpochLowered)
	var epoch uint64
	f.view(func(tx *journal.Tx) error {
		p, _, err := storage.GetPool(tx, "pool-a")
		epoch = p.GetEpochHw()
		return err
	})
	assert.EqualValues(t, 6, epoch)
	_, err = f.j.Update(context.Background(), func(tx *journal.Tx) error {
		return storage.PutPool(tx, "pool-b", &pb.StoragePool{EpochHw: 1})
	})
	assert.ErrorIs(t, err, storage.ErrInvalidRecord, "a pool without a uuid")
}

// A binding is removed only while its storage tombstone exists.
func TestRemoveBinding_NeedsTombstone(t *testing.T) {
	f := newFx(t)
	vm, b := "vm-1", rid()
	f.putBinding(vm, b, pb.StorageBindingState_STORAGE_BINDING_STATE_LIVE)
	_, err := f.j.Update(context.Background(), func(tx *journal.Tx) error { return storage.RemoveBinding(tx, vm, b) })
	require.ErrorIs(t, err, storage.ErrNoTombstone)
	_, ok := f.binding(vm, b)
	require.True(t, ok)

	// The tombstone and the removal in one transaction, as the end of a
	// fenced delete does it.
	f.update(func(tx *journal.Tx) error {
		if err := storage.PutTombstone(tx, vm, b, &pb.StorageTombstone{DeleteOpId: rid(), EnrolmentId: f.enrol, IntentSeq: 2}); err != nil {
			return err
		}
		return storage.RemoveBinding(tx, vm, b)
	})
	_, ok = f.binding(vm, b)
	assert.False(t, ok)
	assert.True(t, f.hasTombstone(vm, b))
}

func TestPutTombstone_Validation(t *testing.T) {
	f := newFx(t)
	_, err := f.j.Update(context.Background(), func(tx *journal.Tx) error {
		return storage.PutTombstone(tx, "vm", rid(), &pb.StorageTombstone{})
	})
	assert.ErrorIs(t, err, storage.ErrInvalidRecord)
}

func TestCache_PutGetDelete(t *testing.T) {
	f := newFx(t)
	d := bytes.Repeat([]byte{3}, 32)
	f.update(func(tx *journal.Tx) error {
		return storage.PutCache(tx, "pool-a", d, 1, &pb.StorageCacheEntry{State: pb.StorageCacheState_STORAGE_CACHE_STATE_PUBLISHED, RawSize: 10})
	})
	f.view(func(tx *journal.Tx) error {
		e, ok, err := storage.GetCache(tx, "pool-a", d, 1)
		require.NoError(t, err)
		require.True(t, ok)
		assert.EqualValues(t, 10, e.GetRawSize())
		_, ok, _ = storage.GetCache(tx, "pool-a", d, 2)
		assert.False(t, ok, "the format is part of the key")
		_, ok, _ = storage.GetCache(tx, "pool-b", d, 1)
		assert.False(t, ok, "the pool is part of the key")
		return nil
	})
	_, err := f.j.Update(context.Background(), func(tx *journal.Tx) error {
		return storage.PutCache(tx, "pool-a", d, 1, &pb.StorageCacheEntry{})
	})
	assert.ErrorIs(t, err, storage.ErrInvalidRecord)
	f.update(func(tx *journal.Tx) error { return storage.DeleteCache(tx, "pool-a", d, 1) })
	f.view(func(tx *journal.Tx) error {
		_, ok, _ := storage.GetCache(tx, "pool-a", d, 1)
		assert.False(t, ok)
		return nil
	})
}

// No record the storage package writes holds request bytes or a URL: the
// messages have no field for them. The cache publish keeps the digest of its
// URL only.
func TestRecords_HoldNoURLOrRequestBytes(t *testing.T) {
	forbidden := []string{"url", "user_data", "meta_data", "request", "token", "password", "secret", "credential"}
	for _, m := range []proto.Message{&pb.StorageOp{}, &pb.StoragePool{}, &pb.StorageBinding{}, &pb.StorageBindingFile{},
		&pb.StorageTombstone{}, &pb.StorageCacheEntry{}, &pb.StorageMarker{}, &pb.StorageHold{}} {
		fields := m.ProtoReflect().Descriptor().Fields()
		for i := 0; i < fields.Len(); i++ {
			name := string(fields.Get(i).Name())
			if name == "url_sha256" {
				continue
			}
			for _, bad := range forbidden {
				assert.NotContains(t, name, bad, "%s.%s", m.ProtoReflect().Descriptor().Name(), name)
			}
		}
	}
}

// --- migration and the minimum reader ---

func storageJournalOptions(t *testing.T) (journal.Options, *journaltest.MemFS) {
	t.Helper()
	mem := journaltest.NewMemFS()
	return storage.JournalOptions(journal.Options{Dir: journaltest.FastTempDir(t), FS: mem, OpenTimeout: 200 * time.Millisecond}), mem
}

func TestJournalOptions_FreshStoreRaisesMinReader(t *testing.T) {
	o, _ := storageJournalOptions(t)
	s, err := journal.Open(context.Background(), o)
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	require.NoError(t, s.EstablishContinuity(context.Background()))
	info, err := s.Schema(context.Background())
	require.NoError(t, err)
	assert.Equal(t, journal.SchemaStorage, info.SchemaVersion)
	assert.Equal(t, journal.SchemaStorage, info.MinReaderVersion)
	assert.EqualValues(t, 3, journal.SchemaStorage, "the next free schema number")
	for _, b := range storage.Buckets() {
		_, err := s.Update(context.Background(), func(tx *journal.Tx) error {
			return tx.Put(b, []byte("k"), []byte("v"))
		})
		assert.NoError(t, err, "bucket %s exists", b)
	}
}

// A store the storage records were written into is refused by an agent
// without them (the release default, and an agent of this schema's
// predecessor), with the existing min_reader_version rule.
func TestJournalOptions_OlderReaderRefused(t *testing.T) {
	o, mem := storageJournalOptions(t)
	s, err := journal.Open(context.Background(), o)
	require.NoError(t, err)
	require.NoError(t, s.EstablishContinuity(context.Background()))
	_, err = s.Update(context.Background(), func(tx *journal.Tx) error {
		return storage.PutPool(tx, "pool-a", &pb.StoragePool{PoolUuid: "u", EpochHw: 1})
	})
	require.NoError(t, err)
	require.NoError(t, s.Close())

	// The same directory opened as a release agent does.
	_, err = journal.Open(context.Background(), journal.Options{Dir: o.Dir, FS: mem, OpenTimeout: 200 * time.Millisecond})
	require.Error(t, err)
	assert.True(t, errors.Is(err, journal.ErrSchemaTooNew), "got %v", err)
}

// A store written by the release agent is migrated by the storage options,
// after continuity, and then refuses the release agent.
func TestJournalOptions_MigratesAnOlderStore(t *testing.T) {
	dir, mem := journaltest.FastTempDir(t), journaltest.NewMemFS()
	base := journal.Options{Dir: dir, FS: mem, OpenTimeout: 200 * time.Millisecond}
	s, err := journal.Open(context.Background(), base)
	require.NoError(t, err)
	require.NoError(t, s.EstablishContinuity(context.Background()))
	info, _ := s.Schema(context.Background())
	require.Equal(t, journal.SchemaVersion, info.SchemaVersion)
	require.NoError(t, s.Close())

	s, err = journal.Open(context.Background(), storage.JournalOptions(base))
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	info, _ = s.Schema(context.Background())
	assert.Equal(t, journal.SchemaVersion, info.SchemaVersion, "no migration before continuity")
	require.NoError(t, s.EstablishContinuity(context.Background()))
	info, _ = s.Schema(context.Background())
	assert.Equal(t, journal.SchemaStorage, info.SchemaVersion)
	assert.Equal(t, journal.SchemaStorage, info.MinReaderVersion)
	require.NoError(t, s.Close())
	_, err = journal.Open(context.Background(), base)
	assert.ErrorIs(t, err, journal.ErrSchemaTooNew)
}

// The release options never touch the schema: JournalOptions is what raises
// it, and nothing outside the storage code calls it.
func TestJournalOptions_DefaultsKeepTheReleaseSchema(t *testing.T) {
	assert.EqualValues(t, 2, journal.SchemaVersion)
	assert.EqualValues(t, 2, journal.MinReaderVersion)
	assert.EqualValues(t, 2, journal.ReaderMax)
}

// HasRecords sees a binding, an operation or a pool record, and nothing else.
func TestHasRecords(t *testing.T) {
	f := newFx(t)
	has := func() bool {
		var ok bool
		f.view(func(tx *journal.Tx) error {
			var err error
			ok, err = storage.HasRecords(tx)
			return err
		})
		return ok
	}
	assert.False(t, has())
	// A cache entry, a tombstone or an internal operation alone do not make
	// the store executor-specific: they cannot exist without a pool.
	f.update(func(tx *journal.Tx) error {
		return storage.PutCache(tx, "pool-a", bytes.Repeat([]byte{1}, 32), 1, &pb.StorageCacheEntry{State: pb.StorageCacheState_STORAGE_CACHE_STATE_PUBLISHED})
	})
	assert.False(t, has())
	f.update(func(tx *journal.Tx) error { return storage.PutPool(tx, "pool-a", &pb.StoragePool{PoolUuid: "u"}) })
	assert.True(t, has())
}

// ParseBindingKey inverts BindingKey and refuses other layouts.
func TestParseBindingKey(t *testing.T) {
	b := rid()
	k, err := storage.BindingKey("vm-a", b)
	require.NoError(t, err)
	vm, got, err := storage.ParseBindingKey(k)
	require.NoError(t, err)
	require.Equal(t, "vm-a", vm)
	require.Equal(t, b, got)
	for _, bad := range [][]byte{nil, {0}, {0, 0}, append(append([]byte(nil), k...), 1), k[:len(k)-1]} {
		_, _, err := storage.ParseBindingKey(bad)
		require.ErrorIs(t, err, storage.ErrKey)
	}
}
