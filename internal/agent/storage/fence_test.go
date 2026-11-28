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
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/journal/journalpb"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal/journaltest"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage"
)

// The operation names its owner in its own fields as well as in its key: empty
// fields are filled from the key, and fields that name another owner are
// refused.
func TestPutOp_OwnerMustMatchTheKey(t *testing.T) {
	f := newFx(t)
	ref := opstore.OpRef{EnrolmentID: f.enrol, OpID: rid()}
	vm, b := "vm", rid()

	f.putOp(ref, 0, bindingOp(opCr, vm, b, done))
	f.view(func(tx *journal.Tx) error {
		got, ok, err := storage.GetOp(tx, ref, 0)
		require.NoError(t, err)
		require.True(t, ok)
		assert.Equal(t, ref.EnrolmentID, got.GetEnrolmentId())
		assert.Equal(t, ref.OpID, got.GetOpId())
		return nil
	})

	other := bindingOp(opCr, vm, b, done)
	other.EnrolmentId, other.OpId = ref.EnrolmentID, rid()
	_, err := f.j.Update(context.Background(), func(tx *journal.Tx) error { return storage.PutOp(tx, ref, 1, other) })
	assert.ErrorIs(t, err, storage.ErrInvalidRecord, "another operation's id")
	other.EnrolmentId, other.OpId = rid(), ref.OpID
	_, err = f.j.Update(context.Background(), func(tx *journal.Tx) error { return storage.PutOp(tx, ref, 1, other) })
	assert.ErrorIs(t, err, storage.ErrInvalidRecord, "another enrolment's id")
	assert.False(t, f.hasOp(ref, 1))

	same := bindingOp(opCr, vm, b, done)
	same.EnrolmentId, same.OpId = ref.EnrolmentID, ref.OpID
	f.putOp(ref, 2, same)
}

// A VM or binding that fits no key layout is refused when the operation is
// written, so that nothing is written that no pass could place.
func TestPutOp_RefusesAVMThatFitsNoKey(t *testing.T) {
	f := newFx(t)
	ref := opstore.OpRef{EnrolmentID: f.enrol, OpID: rid()}
	for name, op := range map[string]*pb.StorageOp{
		"empty vm":         bindingOp(opCr, "", rid(), done),
		"vm over the cap":  bindingOp(opCr, strings.Repeat("v", 1025), rid(), done),
		"short binding id": bindingOp(opCr, "vm", []byte{1, 2}, done),
	} {
		_, err := f.j.Update(context.Background(), func(tx *journal.Tx) error { return storage.PutOp(tx, ref, 0, op) })
		assert.ErrorIs(t, err, storage.ErrInvalidRecord, name)
	}
}

// RefuseStorageRecords is read-only and refuses only when storage records
// exist.
func TestRefuseStorageRecords(t *testing.T) {
	f := newFx(t)
	id := opstore.ExecutorIdentity{Name: "none", PlanVersion: 1}
	refuse := func() error { return f.s.RefuseStorageRecords(context.Background(), id, storage.HasRecords) }
	require.NoError(t, refuse())
	f.update(func(tx *journal.Tx) error { return storage.PutPool(tx, "pool-a", &pb.StoragePool{PoolUuid: "u"}) })
	require.ErrorIs(t, refuse(), opstore.ErrExecutorChanged)
	after := f.j.Position()
	_ = refuse()
	assert.Equal(t, after, f.j.Position(), "the check writes nothing")
}

// --- the bucket fence, independent of schema numbers ---

// testSchema is a schema number above the storage one, standing for another
// feature that took the next number.
const testSchema = journal.SchemaStorage + 1

func otherFeature() journal.Migration {
	return journal.Migration{ToVersion: testSchema, MinReader: testSchema}
}

func openWith(t *testing.T, dir string, mem *journaltest.MemFS, o journal.Options) (*journal.Store, error) {
	t.Helper()
	o.Dir, o.FS, o.OpenTimeout = dir, mem, 200*time.Millisecond
	return journal.Open(context.Background(), o)
}

// A store whose min_reader_version was raised by another feature's migration
// before the storage records existed: the storage migration is skipped when
// the store is already at a higher schema, so the schema numbers alone no
// longer fence a reader that has the higher number and not the storage
// records. The buckets do.
func TestBucketFence_OtherMigrationFirstThenStorage(t *testing.T) {
	dir, mem := journaltest.FastTempDir(t), journaltest.NewMemFS()
	other := journal.Options{SchemaVersion: testSchema, ReaderMax: testSchema, Migrations: []journal.Migration{otherFeature()}}

	// 1. Another feature's agent creates the store at the higher schema.
	s, err := openWith(t, dir, mem, other)
	require.NoError(t, err)
	require.NoError(t, s.EstablishContinuity(context.Background()))
	require.NoError(t, s.Close())

	// 2. An agent with the storage records opens it later: the storage
	// migration is below the store's schema, so min_reader stays at the other
	// feature's number.
	both := storage.JournalOptions(other)
	both.SchemaVersion, both.ReaderMax = testSchema, testSchema
	both.Migrations = append(both.Migrations, otherFeature())
	s, err = openWith(t, dir, mem, both)
	require.NoError(t, err)
	require.NoError(t, s.EstablishContinuity(context.Background()))
	info, err := s.Schema(context.Background())
	require.NoError(t, err)
	assert.Equal(t, testSchema, info.SchemaVersion)
	assert.Equal(t, testSchema, info.MinReaderVersion, "the storage migration did not raise anything")
	_, err = s.Update(context.Background(), func(tx *journal.Tx) error {
		return storage.PutPool(tx, "pool-a", &pb.StoragePool{PoolUuid: "u", EpochHw: 1})
	})
	require.NoError(t, err)
	require.NoError(t, s.Close())

	// 3. An agent that reads the higher schema but does not have the storage
	// records is refused by the buckets, though its ReaderMax covers the
	// store's min_reader_version.
	_, err = openWith(t, dir, mem, other)
	require.Error(t, err)
	assert.ErrorIs(t, err, journal.ErrSchemaTooNew)
	assert.Contains(t, err.Error(), "stor_")

	// The agent that has them opens it.
	s, err = openWith(t, dir, mem, both)
	require.NoError(t, err)
	require.NoError(t, s.Close())
}

// The other order: the storage records first, then another feature's schema.
func TestBucketFence_StorageThenOtherMigration(t *testing.T) {
	dir, mem := journaltest.FastTempDir(t), journaltest.NewMemFS()
	s, err := openWith(t, dir, mem, storage.JournalOptions(journal.Options{}))
	require.NoError(t, err)
	require.NoError(t, s.EstablishContinuity(context.Background()))
	require.NoError(t, s.Close())

	both := storage.JournalOptions(journal.Options{})
	both.SchemaVersion, both.ReaderMax = testSchema, testSchema
	both.Migrations = append(both.Migrations, otherFeature())
	s, err = openWith(t, dir, mem, both)
	require.NoError(t, err)
	require.NoError(t, s.EstablishContinuity(context.Background()))
	require.NoError(t, s.Close())

	// A reader of the higher schema without the storage records is refused.
	_, err = openWith(t, dir, mem, journal.Options{SchemaVersion: testSchema, ReaderMax: testSchema, Migrations: []journal.Migration{otherFeature()}})
	assert.ErrorIs(t, err, journal.ErrSchemaTooNew)
}

// A store with no storage bucket is opened by an agent without them, as
// before.
func TestBucketFence_NoStorageBucketsNoRefusal(t *testing.T) {
	dir, mem := journaltest.FastTempDir(t), journaltest.NewMemFS()
	s, err := openWith(t, dir, mem, journal.Options{})
	require.NoError(t, err)
	require.NoError(t, s.EstablishContinuity(context.Background()))
	require.NoError(t, s.Close())
	s, err = openWith(t, dir, mem, journal.Options{})
	require.NoError(t, err)
	require.NoError(t, s.Close())
}
