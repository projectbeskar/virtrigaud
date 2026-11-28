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
	"google.golang.org/protobuf/proto"

	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/journal/journalpb"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage"
)

// Folding the same hold again changes nothing: the extra holds do not grow.
func TestDiscardHook_FoldIsIdempotentForHolds(t *testing.T) {
	f := newFx(t)
	old := f.enrol
	vm, b := "vm-a", rid()
	f.putBinding(vm, b, pb.StorageBindingState_STORAGE_BINDING_STATE_LIVE)
	op1 := opstore.OpRef{EnrolmentID: old, OpID: bytes.Repeat([]byte{1}, 16)}
	op2 := opstore.OpRef{EnrolmentID: old, OpID: bytes.Repeat([]byte{2}, 16)}
	f.putOp(op1, 1, bindingOp(opRes, vm, b, hold))
	f.putOp(op2, 2, bindingOp(opRes, vm, b, hold))
	f.reenrol()
	require.NoError(t, f.s.ConfirmFreeze(context.Background(), old))
	// The same operations appear again (a replayed pass) and are folded again.
	f.putOp(op1, 1, bindingOp(opRes, vm, b, hold))
	f.putOp(op2, 2, bindingOp(opRes, vm, b, hold))
	f.compact(storage.CompactOptions{})
	got, _ := f.binding(vm, b)
	assert.Len(t, got.GetExtraHolds(), 1)
}

// When a hold was cleared and others remain beside it, folding one of those
// again does not record it twice: the first extra hold is promoted, and a
// different operation's hold goes beside it.
func TestDiscardHook_ClearedHoldWithExtrasMakesNoDuplicate(t *testing.T) {
	f := newFx(t)
	old := f.enrol
	vm, b := "vm-a", rid()
	x := opstore.OpRef{EnrolmentID: old, OpID: bytes.Repeat([]byte{1}, 16)}
	y := opstore.OpRef{EnrolmentID: old, OpID: bytes.Repeat([]byte{2}, 16)}
	f.update(func(tx *journal.Tx) error {
		return storage.PutBinding(tx, vm, b, &pb.StorageBinding{Pool: "pool-a", State: pb.StorageBindingState_STORAGE_BINDING_STATE_HELD,
			ExtraHolds: []*pb.StorageHold{{OpRef: &pb.StorageOpRef{EnrolmentId: x.EnrolmentID, OpId: x.OpID}, Reason: "extra"}}})
	})
	f.putOp(x, 0, bindingOp(opRes, vm, b, hold))
	f.putOp(y, 0, bindingOp(opRes, vm, b, hold))
	f.reenrol()
	require.NoError(t, f.s.ConfirmFreeze(context.Background(), old))

	got, ok := f.binding(vm, b)
	require.True(t, ok)
	require.NotNil(t, got.GetHold())
	assert.Equal(t, x.OpID, got.GetHold().GetOpRef().GetOpId(), "the first extra hold was promoted")
	require.Len(t, got.GetExtraHolds(), 1, "no operation appears twice")
	assert.Equal(t, y.OpID, got.GetExtraHolds()[0].GetOpRef().GetOpId())
}

// A confirmation the discard would refuse runs no hook: a discard already
// under way for the enrolment folds nothing again.
func TestDiscardHook_NotRunForADiscardAlreadyUnderWay(t *testing.T) {
	f := newFxWith(t, func(o *opstore.Options) { o.DiscardChunk = 1 })
	old := f.enrol
	for i := 0; i < 3; i++ {
		f.run("vm-"+string(rune('a'+i)), rid(), kCreate) // records, tombstones and attempt marks of the old enrolment
	}
	f.reenrol()
	calls := 0
	real := f.hook
	f.hook = func(ctx context.Context, id []byte) error { calls++; return real(ctx, id) }
	require.NoError(t, f.s.ConfirmFreeze(context.Background(), old))
	require.Equal(t, 1, calls)
	require.True(t, f.s.Discarding(), "setup: the discard needs several transactions")
	require.NoError(t, f.s.ConfirmFreeze(context.Background(), old), "a second confirmation of the same enrolment is accepted")
	assert.Equal(t, 1, calls, "the hook ran again for an enrolment already being discarded")
}

// A malformed record neither stops the discard of the others nor is deleted,
// and is reported.
func TestDiscardHook_SkipsAMalformedRecord(t *testing.T) {
	var skipped []storage.Skipped
	f := newFx(t)
	f.fold.OnSkip = func(s storage.Skipped) { skipped = append(skipped, s) }
	old := f.enrol
	// A record no VM can own, forged past PutOp's checks.
	badRef := opstore.OpRef{EnrolmentID: old, OpID: bytes.Repeat([]byte{1}, 16)}
	raw, err := proto.Marshal(&pb.StorageOp{Kind: opRes, Pool: "pool-a", VmUid: "", BindingId: rid(), SubStep: hold})
	require.NoError(t, err)
	badKey, err := storage.OpKey(badRef, 0)
	require.NoError(t, err)
	f.update(func(tx *journal.Tx) error { return tx.Put(storage.BucketOps, badKey, raw) })
	// A good hold after it.
	vm, b := "vm-good", rid()
	goodRef := opstore.OpRef{EnrolmentID: old, OpID: bytes.Repeat([]byte{2}, 16)}
	f.putOp(goodRef, 0, bindingOp(opCr, vm, b, hold))
	f.reenrol()
	require.NoError(t, f.s.ConfirmFreeze(context.Background(), old))

	_, ok := f.binding(vm, b)
	assert.True(t, ok, "the good hold was folded")
	assert.True(t, f.hasOp(badRef, 0), "the malformed record was kept")
	assert.False(t, f.hasOp(goodRef, 0))
	require.Len(t, skipped, 1)
	assert.Equal(t, badKey, skipped[0].Key)
	assert.NotEmpty(t, skipped[0].Reason)

	// Compaction passes it again, keeps it, and ends.
	res := f.compact(storage.CompactOptions{})
	assert.Zero(t, res.Ops)
	assert.True(t, f.hasOp(badRef, 0))
}

// A finished operation a pool entry still references is kept by the discard
// as compaction would keep it, and goes once nothing references it.
func TestDiscardHook_KeepsFinishedOpsThatArePoolReferenced(t *testing.T) {
	f := newFx(t)
	old := f.enrol
	refd := true
	f.fold.Referenced = func(_ context.Context, _ string, _ []byte) (bool, error) { return refd, nil }
	kept := opstore.OpRef{EnrolmentID: old, OpID: bytes.Repeat([]byte{1}, 16)}
	f.putOp(kept, 0, bindingOp(opCr, "vm-a", rid(), done))
	holdRef := opstore.OpRef{EnrolmentID: old, OpID: bytes.Repeat([]byte{2}, 16)}
	f.putOp(holdRef, 0, bindingOp(opRes, "vm-h", rid(), hold))
	f.reenrol()
	require.NoError(t, f.s.ConfirmFreeze(context.Background(), old))
	assert.True(t, f.hasOp(kept, 0), "a referenced finished operation is kept")
	assert.False(t, f.hasOp(holdRef, 0), "a hold is folded whether or not it is referenced")

	refd = false
	res := f.compact(storage.CompactOptions{Referenced: f.fold.Referenced})
	assert.Equal(t, 1, res.Discarded)
	assert.False(t, f.hasOp(kept, 0))
}
