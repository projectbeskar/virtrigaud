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
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/journal/journalpb"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage"
)

// holdReverify holds a binding for reverification as the pool layer does
// (ack-fault, reregister): a reverify hold beside any other, the state held
// unless it is deleting.
func (x *bx) holdReverify(s *BindingSpec) {
	x.t.Helper()
	x.editBinding(s, func(b *pb.StorageBinding) {
		storage.AddHold(b, &pb.StorageHold{Reason: string(HoldReverify)})
		if b.GetState() != pb.StorageBindingState_STORAGE_BINDING_STATE_DELETING {
			b.State = pb.StorageBindingState_STORAGE_BINDING_STATE_HELD
		}
	})
}

func (x *bx) editBinding(s *BindingSpec, fn func(b *pb.StorageBinding)) {
	x.t.Helper()
	_, err := x.j.Update(context.Background(), func(tx *journal.Tx) error {
		b, ok, err := storage.GetBinding(tx, s.VMUID, s.BindingID)
		if err != nil || !ok {
			return err
		}
		fn(b)
		return storage.PutBinding(tx, s.VMUID, s.BindingID, b)
	})
	require.NoError(x.t, err)
}

// pass runs the bindings' recovery of the pool (which carries the
// verification pass) with the pool recovering.
func (x *bx) pass(ctx context.Context) error {
	x.t.Helper()
	x.pools.SetState(false, true)
	defer x.pools.SetState(true, false)
	return x.m.Recover(ctx, testPool)
}

func opHold(reason HoldReason) *pb.StorageHold {
	return &pb.StorageHold{OpRef: &pb.StorageOpRef{EnrolmentId: rid(), OpId: rid()}, Reason: string(reason)}
}

// A binding held for reverification that verifies is released by the pass,
// under its binding lock, and is live again; a second pass changes nothing
// (guard storage-reverify-lock: while another holder has the binding lock,
// the pass cannot release it).
func TestReverifyReleasesVerifiedBinding(t *testing.T) {
	x := newBx(t)
	s := x.spec(4096)
	x.mustCreate(s)
	x.holdReverify(s)
	v, err := x.m.Verify(context.Background(), s.VMUID, s.BindingID)
	require.NoError(t, err)
	assert.Equal(t, HoldReverify, v.Hold, "a held binding is reported with its hold")

	held, err := x.m.lockBinding(context.Background(), s.VMUID, s.BindingID)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	err = x.pass(ctx)
	cancel()
	require.Error(t, err, "the pass waits for the binding lock")
	assert.True(t, reverifyHeld(x.mustBinding(s)), "nothing is released without the binding lock")
	held.Release()

	x.resetEvents()
	require.NoError(t, x.pass(context.Background()))
	br := x.mustBinding(s)
	assert.Equal(t, pb.StorageBindingState_STORAGE_BINDING_STATE_LIVE, br.GetState())
	assert.Nil(t, br.GetHold())
	assert.Empty(t, br.GetExtraHolds())
	assert.True(t, x.hasAudit("binding_reverified", ""))
	tr := x.trace()
	assert.Less(t, index(tr, "lock:"+s.VMUID), index(tr, "commit:reverify-release"))
	x.requireVerified(s)

	x.resetEvents()
	require.NoError(t, x.pass(context.Background()))
	assert.Equal(t, -1, index(x.trace(), "commit:reverify"), "a second pass changes nothing")
}

// A binding that does not verify stays held, with the reason the pass found
// recorded on its reverify hold and audited; once the cause is gone, the
// next pass releases it (guards storage-reverify-verified,
// storage-reverify-failure-recorded).
func TestReverifyKeepsUnverifiedBindingHeld(t *testing.T) {
	x := newBx(t)
	s := x.spec(4096)
	x.mustCreate(s)
	x.holdReverify(s)
	link := x.path("seed-link")
	require.NoError(t, os.Link(x.bindingDir(s)+"/seed.iso", link))

	require.NoError(t, x.pass(context.Background()), "a binding that does not verify does not fail the pass")
	br := x.mustBinding(s)
	assert.Equal(t, pb.StorageBindingState_STORAGE_BINDING_STATE_HELD, br.GetState())
	assert.Equal(t, string(HoldReverify), br.GetHold().GetReason())
	assert.Equal(t, string(HoldUnverifiable), br.GetHold().GetVerifyFailure())
	assert.True(t, x.hasAudit("binding_reverify_failed", string(HoldUnverifiable)))
	v, err := x.m.Verify(context.Background(), s.VMUID, s.BindingID)
	require.NoError(t, err)
	assert.False(t, v.Verified)
	assert.Contains(t, v.Detail, "the last verification pass found unverifiable")

	require.NoError(t, os.Remove(link))
	require.NoError(t, x.pass(context.Background()))
	br = x.mustBinding(s)
	assert.Equal(t, pb.StorageBindingState_STORAGE_BINDING_STATE_LIVE, br.GetState())
	assert.Nil(t, br.GetHold())
}

// The pass removes only the reverify hold: a binding the faulted operation
// held (fsync_error) stays held with that hold, whichever of its holds the
// reverify one was (guard storage-reverify-only-reverify).
func TestReverifyRemovesOnlyTheReverifyHold(t *testing.T) {
	for name, first := range map[string]bool{"reverify beside another": false, "reverify first": true} {
		t.Run(name, func(t *testing.T) {
			x := newBx(t)
			s := x.spec(4096)
			x.mustCreate(s)
			other := opHold(HoldFsyncError)
			x.editBinding(s, func(b *pb.StorageBinding) {
				b.State = pb.StorageBindingState_STORAGE_BINDING_STATE_HELD
				if first {
					b.Hold, b.ExtraHolds = &pb.StorageHold{Reason: string(HoldReverify)}, []*pb.StorageHold{other}
				} else {
					b.Hold, b.ExtraHolds = other, []*pb.StorageHold{{Reason: string(HoldReverify)}}
				}
			})
			require.NoError(t, x.pass(context.Background()))
			br := x.mustBinding(s)
			assert.Equal(t, pb.StorageBindingState_STORAGE_BINDING_STATE_HELD, br.GetState())
			assert.Equal(t, string(HoldFsyncError), br.GetHold().GetReason())
			assert.Empty(t, br.GetExtraHolds())
			assert.False(t, reverifyHeld(br))
		})
	}
}

// A binding whose Delete began is never made live by the pass: a deleting
// one keeps its state (its reverify hold is dropped once it verifies), and
// a held one with a storage tombstone keeps its reverify hold (guard
// storage-reverify-tombstone-kept).
func TestReverifyNeverRevivesADeletedBinding(t *testing.T) {
	x := newBx(t)
	s := x.spec(4096)
	x.mustCreate(s)
	x.holdReverify(s)
	x.tombstone(s.VMUID, s.BindingID)
	require.NoError(t, x.pass(context.Background()))
	br := x.mustBinding(s)
	assert.Equal(t, pb.StorageBindingState_STORAGE_BINDING_STATE_HELD, br.GetState())
	assert.True(t, reverifyHeld(br))
	assert.True(t, x.hasAudit("binding_reverify_kept", "tombstoned"))

	s2 := x.spec(4096)
	x.mustCreate(s2)
	x.editBinding(s2, func(b *pb.StorageBinding) { b.State = pb.StorageBindingState_STORAGE_BINDING_STATE_DELETING })
	x.holdReverify(s2)
	require.NoError(t, x.pass(context.Background()))
	br = x.mustBinding(s2)
	assert.Equal(t, pb.StorageBindingState_STORAGE_BINDING_STATE_DELETING, br.GetState())
	assert.False(t, reverifyHeld(br))
}

// The pass releases a binding only when its record is still the one it
// verified: a record changed in between keeps its reverify hold for the next
// pass (guard storage-reverify-reread).
func TestReverifyRereadsTheRecord(t *testing.T) {
	x := newBx(t)
	s := x.spec(4096)
	x.mustCreate(s)
	x.holdReverify(s)
	changed := false
	x.h.beforeReverifyCommit = func() {
		if changed {
			return
		}
		changed = true
		x.editBinding(s, func(b *pb.StorageBinding) { b.ReadyGen++ })
	}
	x.open()
	require.NoError(t, x.pass(context.Background()))
	assert.True(t, reverifyHeld(x.mustBinding(s)), "a changed record is not released")
	assert.True(t, x.hasAudit("binding_reverify_kept", "changed"))
}

// A released binding whose grow left its READY rewrite pending has the
// rewrite completed in the same pass (guard
// storage-reverify-completes-pending).
func TestReverifyCompletesPendingRewrite(t *testing.T) {
	x := newBx(t)
	s := x.spec(4096)
	x.mustCreate(s)
	x.h.readyWriteErr = func() error { return unix.ENOSPC }
	x.open()
	ref, err := x.grow(s, growTarget)
	require.NoError(t, err)
	require.NotNil(t, x.mustBinding(s).GetPendingReadyRewrite())
	x.holdReverify(s)

	x.h.readyWriteErr = nil
	x.open()
	require.NoError(t, x.pass(context.Background()))
	br := x.mustBinding(s)
	assert.Equal(t, pb.StorageBindingState_STORAGE_BINDING_STATE_LIVE, br.GetState())
	assert.Nil(t, br.GetPendingReadyRewrite())
	assert.Equal(t, uint64(2), br.GetReadyGen())
	assert.Equal(t, hexID(ref.OpID), x.readyOf(s).OpID)
	x.requireVerified(s)
}

// setPassRequest sets the pool record's verification pass request (0: none).
func (x *bx) setPassRequest(seq uint64) {
	x.t.Helper()
	_, err := x.j.Update(context.Background(), func(tx *journal.Tx) error {
		rec, _, err := storage.GetPool(tx, testPool)
		if err != nil {
			return err
		}
		if rec.GetPoolUuid() == "" {
			rec.PoolUuid = "00112233445566778899aabbccddeeff"
		}
		rec.VerifyPass = nil
		if seq != 0 {
			rec.VerifyPass = &pb.StorageVerifyPass{RequestedSeq: seq}
		}
		return storage.PutPool(tx, testPool, rec)
	})
	require.NoError(x.t, err)
}

// A pass request made between a binding's verification and its release (a
// second ack-fault or a re-registration) keeps the binding held: the
// verification predates the newer request, whose pass verifies it again
// (guard storage-reverify-same-request).
func TestReverifySupersededRequestKeepsBindingHeld(t *testing.T) {
	x := newBx(t)
	s := x.spec(4096)
	x.mustCreate(s)
	x.setPassRequest(5)
	x.holdReverify(s)
	bumped := false
	x.h.beforeReverifyCommit = func() {
		if !bumped {
			bumped = true
			x.setPassRequest(9)
		}
	}
	x.open()
	require.NoError(t, x.pass(context.Background()))
	br := x.mustBinding(s)
	assert.Equal(t, pb.StorageBindingState_STORAGE_BINDING_STATE_HELD, br.GetState())
	assert.True(t, reverifyHeld(br), "a verification made before the newer request releases nothing")
	assert.True(t, x.hasAudit("binding_reverify_kept", "superseded"))

	require.NoError(t, x.pass(context.Background()), "the newer request's pass")
	assert.Equal(t, pb.StorageBindingState_STORAGE_BINDING_STATE_LIVE, x.mustBinding(s).GetState())
}

// A grow held by an fsync fault is resolved by the verification pass that
// the acknowledgement starts, although the binding is then held for
// reverification: the grow is done from READY and the store, then the pass
// releases the binding (guard storage-grow-reverify-only: a binding with any
// other hold is still refused by grow recovery).
func TestReverifyResolvesGrowHeldByFault(t *testing.T) {
	x := newBx(t)
	s := x.spec(4096)
	x.mustCreate(s)
	x.h.failSync = map[guard.Name]error{guard.StorageSyncReadyRewritePart: errors.New("EIO")}
	x.open()
	ref, err := x.grow(s, growTarget)
	require.ErrorIs(t, err, ErrInDoubt)
	assert.Equal(t, string(HoldFsyncError), ReasonOf(err))
	x.h.failSync = nil
	x.pools.Reopen()
	x.open()
	x.holdReverify(s) // what ack-fault does

	require.NoError(t, x.pass(context.Background()))
	op, _ := x.op(ref)
	assert.Equal(t, pb.StorageSubStep_STORAGE_SUB_STEP_DONE, op.GetSubStep())
	br := x.mustBinding(s)
	assert.Equal(t, pb.StorageBindingState_STORAGE_BINDING_STATE_LIVE, br.GetState())
	assert.Nil(t, br.GetHold())
	assert.Nil(t, br.GetOpenResize())
	assert.Equal(t, uint64(2), br.GetReadyGen())
	assert.Equal(t, uint64(growTarget), rootMin(x.readyOf(s)))
	x.requireVerified(s)

	// The same with another hold beside the reverify one: grow recovery
	// still refuses the binding as in doubt.
	s2 := x.spec(4096)
	x.mustCreate(s2)
	x.h.failSync = map[guard.Name]error{guard.StorageSyncReadyRewritePart: errors.New("EIO")}
	x.open()
	ref2, err := x.grow(s2, growTarget)
	require.ErrorIs(t, err, ErrInDoubt)
	x.h.failSync = nil
	x.pools.Reopen()
	x.open()
	x.editBinding(s2, func(b *pb.StorageBinding) {
		b.State = pb.StorageBindingState_STORAGE_BINDING_STATE_HELD
		b.Hold, b.ExtraHolds = opHold(HoldFrozenPublish), []*pb.StorageHold{{Reason: string(HoldReverify)}}
	})
	_ = x.pass(context.Background())
	op, _ = x.op(ref2)
	assert.Equal(t, pb.StorageSubStep_STORAGE_SUB_STEP_HOLD, op.GetSubStep())
	assert.Equal(t, string(HoldInconsistentStore), op.GetHoldReason())
}
