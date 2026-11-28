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

func (f *fx) runnable(enrolment, op []byte) bool {
	f.t.Helper()
	var ok bool
	f.view(func(tx *journal.Tx) error {
		var err error
		ok, err = opstore.OpRunnableTx(tx, enrolment, op)
		return err
	})
	return ok
}

// forge writes an operation record in state st under any enrolment id, as
// the operation store would only write for its active enrolment.
func (f *fx) forge(enrolment, op []byte, st pb.OpState) {
	f.t.Helper()
	b, err := proto.MarshalOptions{Deterministic: true}.Marshal(&pb.OpRecord{State: st, Identity: &pb.OpIdentity{ProviderUid: f.provider, EnrolmentId: enrolment, OpId: op, VmUid: "vm-forged",
		BindingId: rid(), Kind: int32(kCreate), Attempt: 1, IntentDigest: make([]byte, 32), MintEpoch: &pb.Epoch{Counter: f.start, Holder: f.holder}}})
	require.NoError(f.t, err)
	key := append(append([]byte(nil), enrolment...), op...)
	f.update(func(tx *journal.Tx) error { return tx.Put("ops", key, b) })
}

// OpRunnableTx is true only for an operation that is Executing in the active
// enrolment.
func TestOpRunnableTx(t *testing.T) {
	f := newFx(t)
	exec := f.executing("vm-exec", rid())
	assert.True(t, f.runnable(exec.EnrolmentID, exec.OpID), "an Executing operation of the active enrolment")

	t.Run("not executing", func(t *testing.T) {
		done, st := f.run("vm-done", rid(), kCreate)
		require.Equal(t, opstore.StateCompleted, st)
		assert.False(t, f.runnable(done.EnrolmentID, done.OpID), "completed")

		dirty, st := f.run("vm-dirty", rid(), kPowerOff)
		require.Equal(t, opstore.StateFailedDirty, st)
		assert.False(t, f.runnable(dirty.EnrolmentID, dirty.OpID), "failed dirty")

		unknown, st := f.run("vm-unknown", rid(), kPowerOn)
		require.Equal(t, opstore.StateOutcomeUnknown, st)
		assert.False(t, f.runnable(unknown.EnrolmentID, unknown.OpID), "outcome unknown")

		r := f.req("vm-accepted", rid(), kCreate)
		d, err := f.s.Admit(context.Background(), r)
		require.NoError(t, err)
		require.Equal(t, opstore.OutcomeAccepted, d.Outcome)
		assert.False(t, f.runnable(r.EnrolmentID, r.OpID), "accepted, no step intent yet")
	})

	t.Run("unknown or malformed", func(t *testing.T) {
		assert.False(t, f.runnable(f.enrol, rid()), "no record")
		assert.False(t, f.runnable(f.enrol, []byte{1}), "short operation id")
		assert.False(t, f.runnable([]byte{1}, exec.OpID), "short enrolment id")
		assert.False(t, f.runnable(nil, nil))
	})

	t.Run("an enrolment that is not the active one", func(t *testing.T) {
		other, op := rid(), rid()
		f.forge(other, op, pb.OpState_OP_STATE_EXECUTING)
		assert.False(t, f.runnable(other, op), "an Executing record of an enrolment that is not active")
	})

}

// A record that says Executing is not runnable once its enrolment is frozen
// or retired.
func TestOpRunnableTx_FrozenAndRetired(t *testing.T) {
	f := newFx(t)
	old := f.enrol
	op := rid()
	f.forge(old, op, pb.OpState_OP_STATE_EXECUTING)
	require.True(t, f.runnable(old, op), "setup: runnable while the enrolment is active")
	f.reenrol()
	assert.False(t, f.runnable(old, op), "frozen")
	require.NoError(t, f.s.ConfirmFreeze(context.Background(), old))
	assert.False(t, f.runnable(old, op), "retired")
}

// The executor the store remembers: another one is refused while storage
// records or open operations could be answered for wrongly.
func TestCheckExecutor(t *testing.T) {
	ctx := context.Background()
	fake := opstore.ExecutorIdentity{Name: "fake", PlanVersion: 1}
	storageExec := opstore.ExecutorIdentity{Name: "fakestorage", PlanVersion: 1}
	check := func(f *fx, id opstore.ExecutorIdentity) error {
		return f.s.CheckExecutor(ctx, id, storage.HasRecords)
	}
	pool := func(f *fx) {
		f.update(func(tx *journal.Tx) error { return storage.PutPool(tx, "pool-a", &pb.StoragePool{PoolUuid: "u"}) })
	}

	t.Run("an unrecorded store accepts any executor", func(t *testing.T) {
		f := newFx(t)
		require.NoError(t, check(f, fake))
		require.NoError(t, f.s.RecordExecutor(ctx, fake))
		require.NoError(t, check(f, fake))
		pos := f.j.Position()
		require.NoError(t, f.s.RecordExecutor(ctx, fake), "recording the same identity writes nothing")
		assert.Equal(t, pos, f.j.Position())
	})

	t.Run("another name with no storage record and no open operation", func(t *testing.T) {
		f := newFx(t)
		require.NoError(t, f.s.RecordExecutor(ctx, fake))
		require.NoError(t, check(f, storageExec))
		require.NoError(t, f.s.RecordExecutor(ctx, storageExec))
		require.NoError(t, check(f, storageExec))
		require.NoError(t, check(f, storageExec))
	})

	t.Run("another name while a pool record exists", func(t *testing.T) {
		f := newFx(t)
		require.NoError(t, f.s.RecordExecutor(ctx, storageExec))
		pool(f)
		err := check(f, fake)
		require.ErrorIs(t, err, opstore.ErrExecutorChanged)
		assert.Contains(t, err.Error(), "storage records")
		require.NoError(t, check(f, storageExec), "the recorded executor is always accepted")
	})

	t.Run("a binding record or a storage operation alone is enough", func(t *testing.T) {
		f := newFx(t)
		require.NoError(t, f.s.RecordExecutor(ctx, storageExec))
		f.putBinding("vm-1", rid(), pb.StorageBindingState_STORAGE_BINDING_STATE_LIVE)
		assert.ErrorIs(t, check(f, fake), opstore.ErrExecutorChanged)

		g := newFx(t)
		require.NoError(t, g.s.RecordExecutor(ctx, storageExec))
		g.putOp(opstore.OpRef{EnrolmentID: g.enrol, OpID: rid()}, 0, bindingOp(opCr, "vm-1", rid(), done))
		assert.ErrorIs(t, check(g, fake), opstore.ErrExecutorChanged)
	})

	t.Run("an unrecorded store that already holds storage records", func(t *testing.T) {
		f := newFx(t)
		pool(f)
		assert.ErrorIs(t, check(f, fake), opstore.ErrExecutorChanged)
	})

	t.Run("another name while an operation is not terminal", func(t *testing.T) {
		f := newFx(t)
		require.NoError(t, f.s.RecordExecutor(ctx, fake))
		f.executing("vm-exec", rid())
		err := check(f, storageExec)
		require.ErrorIs(t, err, opstore.ErrExecutorChanged)
		assert.Contains(t, err.Error(), "not terminal")
		require.NoError(t, check(f, fake))
	})

	t.Run("another plan version while an operation is not terminal", func(t *testing.T) {
		f := newFx(t)
		require.NoError(t, f.s.RecordExecutor(ctx, fake))
		next := opstore.ExecutorIdentity{Name: "fake", PlanVersion: 2}
		require.NoError(t, check(f, next), "no open operation")
		f.executing("vm-exec", rid())
		assert.ErrorIs(t, check(f, next), opstore.ErrExecutorChanged)
		require.NoError(t, check(f, fake))
	})

	t.Run("another plan version of the same executor with storage records", func(t *testing.T) {
		f := newFx(t)
		require.NoError(t, f.s.RecordExecutor(ctx, storageExec))
		pool(f)
		require.NoError(t, check(f, opstore.ExecutorIdentity{Name: "fakestorage", PlanVersion: 2}),
			"a plan version change is refused only while an operation is open")
	})

	t.Run("a terminal operation does not count", func(t *testing.T) {
		f := newFx(t)
		require.NoError(t, f.s.RecordExecutor(ctx, fake))
		f.run("vm-done", rid(), kCreate)
		f.run("vm-dirty", rid(), kPowerOff)
		require.NoError(t, check(f, storageExec))
	})
}

// ActiveEnrolmentTx names the active enrolment and its host, and nothing
// before enrolment.
func TestActiveEnrolmentTx(t *testing.T) {
	f := newFx(t)
	var id []byte
	var host string
	var ok bool
	f.view(func(tx *journal.Tx) error {
		var err error
		id, host, ok, err = opstore.ActiveEnrolmentTx(tx)
		return err
	})
	require.True(t, ok)
	assert.Equal(t, f.enrol, id)
	assert.Equal(t, "host-1", host)

	o := opstore.Options{Journal: storage.JournalOptions(journal.Options{Dir: journaltest.FastTempDir(t), FS: journaltest.NewMemFS(), OpenTimeout: 200 * time.Millisecond}), Executor: f.exec}
	s, err := opstore.Open(context.Background(), o)
	require.NoError(t, err)
	defer func() { _ = s.Close() }()
	require.NoError(t, s.EstablishContinuity(context.Background()))
	require.NoError(t, s.Journal().View(context.Background(), func(tx *journal.Tx) error {
		var err error
		_, _, ok, err = opstore.ActiveEnrolmentTx(tx)
		return err
	}))
	assert.False(t, ok, "a store that was never enrolled has no active enrolment")
}

// AddHold keeps a second hold beside the first and is idempotent.
func TestAddHoldExported(t *testing.T) {
	b := &pb.StorageBinding{}
	h1 := &pb.StorageHold{OpRef: &pb.StorageOpRef{EnrolmentId: rid(), OpId: rid()}, Reason: "a"}
	h2 := &pb.StorageHold{Reason: "reverify"}
	assert.True(t, storage.AddHold(b, h1))
	assert.True(t, storage.AddHold(b, h2))
	assert.False(t, storage.AddHold(b, h2), "the same hold is recorded once")
	assert.Equal(t, "a", b.GetHold().GetReason())
	require.Len(t, b.GetExtraHolds(), 1)
}
