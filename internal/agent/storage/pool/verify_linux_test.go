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
	"errors"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/journal/journalpb"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage"
)

// binding reads a binding record.
func (h *hx) binding(vm string, b []byte) *pb.StorageBinding {
	h.t.Helper()
	var out *pb.StorageBinding
	require.NoError(h.t, h.j.View(context.Background(), func(tx *journal.Tx) error {
		var ok bool
		var err error
		out, ok, err = storage.GetBinding(tx, vm, b)
		require.True(h.t, ok)
		return err
	}))
	return out
}

// woken reports (and consumes) a verification pass wake-up.
func (h *hx) woken() bool {
	select {
	case <-h.m.VerifyWake():
		return true
	default:
		return false
	}
}

// requireOwesPass asserts that the pool is RECOVERING, not ready, owing its
// verification pass.
func requireOwesPass(t *testing.T, h *hx, msg string) {
	t.Helper()
	st := h.status()
	assert.False(t, st.Ready, msg)
	assert.Equal(t, ReasonRecovering, st.Reason, msg)
	assert.Equal(t, detailVerifyPass, st.Detail, msg)
	assert.True(t, st.VerifyPass, msg)
}

// ack-fault on a pool with bindings and cache entries is accepted: in the
// commit that clears the fault, every binding of the pool is held for
// reverification (a deleting one stays deleting) and the pass the pool owes
// is recorded. The pool stays RECOVERING until the pass ends, also across a
// restart and the end of recovery; the pass ends only the request it
// started under; then the pool is ready (guards pool-ack-reverify,
// pool-ack-requests-pass, pool-reverify-keeps-deleting,
// pool-verify-pass-not-ready, pool-verify-pass-keeps-recovering,
// pool-verify-pass-same-request).
func TestAckFaultWithBindingsOwesVerificationPass(t *testing.T) {
	h := newHx(t)
	h.register()
	h.m.RecoveryDone()
	ctx := context.Background()
	live, deleting, other := rid(), rid(), rid()
	held := &pb.StorageHold{OpRef: &pb.StorageOpRef{EnrolmentId: h.enrol, OpId: rid()}, Reason: "fsync_error"}
	h.update(func(tx *journal.Tx) error {
		if err := storage.PutBinding(tx, "vm-a", live, &pb.StorageBinding{Pool: testPool, State: pb.StorageBindingState_STORAGE_BINDING_STATE_LIVE}); err != nil {
			return err
		}
		if err := storage.PutBinding(tx, "vm-c", deleting, &pb.StorageBinding{Pool: testPool, State: pb.StorageBindingState_STORAGE_BINDING_STATE_DELETING}); err != nil {
			return err
		}
		if err := storage.PutBinding(tx, "vm-d", rid(), &pb.StorageBinding{Pool: testPool, State: pb.StorageBindingState_STORAGE_BINDING_STATE_HELD, Hold: held}); err != nil {
			return err
		}
		if err := storage.PutBinding(tx, "vm-b", other, &pb.StorageBinding{Pool: "pool-b", State: pb.StorageBindingState_STORAGE_BINDING_STATE_LIVE}); err != nil {
			return err
		}
		return storage.PutCache(tx, testPool, make([]byte, 32), 1, &pb.StorageCacheEntry{State: pb.StorageCacheState_STORAGE_CACHE_STATE_PUBLISHED})
	})
	require.NoError(t, h.m.RecordFault(ctx, testPool, opstore.OpRef{EnrolmentID: h.enrol, OpID: rid()}, errors.New("EIO")))
	assert.False(t, h.woken())

	require.NoError(t, h.m.AckFault(ctx, testPeer, testPool))
	rec := h.rec()
	assert.Nil(t, rec.GetFault())
	require.NotNil(t, rec.GetVerifyPass(), "the pass is recorded with the acknowledgement")
	request := rec.GetVerifyPass().GetRequestedSeq()
	assert.NotZero(t, request)
	assert.True(t, h.woken(), "the storage loop is woken")
	evs := h.auditEvents()
	assert.Contains(t, evs[len(evs)-1].Detail, "reverify_bindings=3 scrub_entries=1")

	b := h.binding("vm-a", live)
	assert.Equal(t, pb.StorageBindingState_STORAGE_BINDING_STATE_HELD, b.GetState())
	assert.Equal(t, holdReverif, b.GetHold().GetReason())
	d := h.binding("vm-c", deleting)
	assert.Equal(t, pb.StorageBindingState_STORAGE_BINDING_STATE_DELETING, d.GetState(), "a deleting binding stays deleting")
	assert.Equal(t, holdReverif, d.GetHold().GetReason())
	assert.Equal(t, pb.StorageBindingState_STORAGE_BINDING_STATE_LIVE, h.binding("vm-b", other).GetState(), "another pool's binding is untouched")

	requireOwesPass(t, h, "the pool waits for its pass")
	h.m.RecoveryDone()
	requireOwesPass(t, h, "the end of recovery does not end the pass")
	got, ok := h.m.VerifyPass(testPool)
	assert.True(t, ok)
	assert.Equal(t, request, got)

	h.open()
	requireOwesPass(t, h, "the owed pass survives a restart")
	h.m.RecoveryDone()
	requireOwesPass(t, h, "the end of recovery at start does not end the pass")
	h.m.MarkRecoveryFailed(testPool, "verify_pass")
	assert.Equal(t, ReasonRecoveryFailed, h.status().Reason)
	h.m.MarkRecovered(testPool)
	requireOwesPass(t, h, "a recovery that succeeded again does not end the pass")

	err := h.m.FinishVerifyPass(ctx, testPool, request+1)
	require.Error(t, err)
	assert.Equal(t, ReasonRecovering, ReasonOf(err), "another request is not ended")
	assert.NotNil(t, h.rec().GetVerifyPass())
	requireOwesPass(t, h, "a refused end keeps the pool waiting")

	require.NoError(t, h.m.FinishVerifyPass(ctx, testPool, request))
	assert.Nil(t, h.rec().GetVerifyPass())
	assert.Equal(t, ReasonReady, h.status().Reason, h.status().Detail)
	assert.False(t, h.status().VerifyPass)
	evs = h.auditEvents()
	assert.Equal(t, "verify_pass", evs[len(evs)-1].Event)

	h.open()
	h.m.RecoveryDone()
	assert.Equal(t, ReasonReady, h.status().Reason, "the ended pass is not owed again")
	require.NoError(t, h.m.FinishVerifyPass(ctx, testPool, request), "ending a pass that is not owed does nothing")
}

// A pass is not ended while a fault is latched: a fault met during the pass
// (or recorded since) keeps the request, so that the next acknowledgement's
// pass runs in full (guard pool-verify-pass-fault-kept).
func TestFinishVerifyPassRefusedWhileFaulted(t *testing.T) {
	h := newHx(t)
	h.register()
	h.m.RecoveryDone()
	ctx := context.Background()
	h.update(func(tx *journal.Tx) error {
		return storage.PutBinding(tx, "vm-a", rid(), &pb.StorageBinding{Pool: testPool, State: pb.StorageBindingState_STORAGE_BINDING_STATE_LIVE})
	})
	require.NoError(t, h.m.RecordFault(ctx, testPool, opstore.OpRef{}, errors.New("EIO")))
	require.NoError(t, h.m.AckFault(ctx, testPeer, testPool))
	request, ok := h.m.VerifyPass(testPool)
	require.True(t, ok)

	h.update(func(tx *journal.Tx) error {
		rec, _, err := storage.GetPool(tx, testPool)
		if err != nil {
			return err
		}
		rec.Fault = &pb.StorageFault{Kind: pb.StorageFaultKind_STORAGE_FAULT_KIND_FSYNC_ERROR}
		return storage.PutPool(tx, testPool, rec)
	})
	err := h.m.FinishVerifyPass(ctx, testPool, request)
	require.Error(t, err)
	assert.Equal(t, ReasonFsyncFault, ReasonOf(err))
	assert.NotNil(t, h.rec().GetVerifyPass(), "the request is kept")
	assert.False(t, h.status().Ready)
}

// A pool with nothing on it owes no pass: ack-fault makes it ready at once.
func TestAckFaultEmptyPoolOwesNoPass(t *testing.T) {
	h := newHx(t)
	h.register()
	h.m.RecoveryDone()
	ctx := context.Background()
	require.NoError(t, h.m.RecordFault(ctx, testPool, opstore.OpRef{}, errors.New("EIO")))
	require.NoError(t, h.m.AckFault(ctx, testPeer, testPool))
	assert.Nil(t, h.rec().GetVerifyPass())
	assert.False(t, h.woken())
	assert.Equal(t, ReasonReady, h.status().Reason)
	_, ok := h.m.VerifyPass(testPool)
	assert.False(t, ok)
}

// A second request (a new fault acknowledged while the pass is owed) renews
// every binding's reverify hold with the new request, in place, so a pass
// that started under the first request sees the record change (guard
// pool-reverify-hold-renewed).
func TestNewRequestRenewsReverifyHold(t *testing.T) {
	h := newHx(t)
	h.register()
	h.m.RecoveryDone()
	ctx := context.Background()
	b := rid()
	h.update(func(tx *journal.Tx) error {
		return storage.PutBinding(tx, "vm-a", b, &pb.StorageBinding{Pool: testPool, State: pb.StorageBindingState_STORAGE_BINDING_STATE_LIVE})
	})
	require.NoError(t, h.m.RecordFault(ctx, testPool, opstore.OpRef{}, errors.New("EIO")))
	require.NoError(t, h.m.AckFault(ctx, testPeer, testPool))
	first := h.rec().GetVerifyPass().GetRequestedSeq()
	assert.Equal(t, first, h.binding("vm-a", b).GetHold().GetPassSeq())
	h.update(func(tx *journal.Tx) error {
		cur, _, err := storage.GetBinding(tx, "vm-a", b)
		if err != nil {
			return err
		}
		cur.Hold.VerifyFailure = "unverifiable"
		return storage.PutBinding(tx, "vm-a", b, cur)
	})

	require.NoError(t, h.m.RecordFault(ctx, testPool, opstore.OpRef{}, errors.New("EIO")))
	require.NoError(t, h.m.AckFault(ctx, testPeer, testPool))
	second := h.rec().GetVerifyPass().GetRequestedSeq()
	require.Greater(t, second, first)
	br := h.binding("vm-a", b)
	assert.Equal(t, second, br.GetHold().GetPassSeq(), "the hold carries the newer request")
	assert.Empty(t, br.GetHold().GetVerifyFailure(), "the last failure belongs to the older request")
	assert.Empty(t, br.GetExtraHolds(), "one reverify hold, renewed, never two")
}

// A pass is not ended while the pool's open root has a fault latched, even
// before the fault reaches the record (guard pool-verify-pass-latch-kept).
func TestFinishVerifyPassRefusedWhileLatched(t *testing.T) {
	h := newHx(t)
	h.register()
	h.m.RecoveryDone()
	ctx := context.Background()
	h.update(func(tx *journal.Tx) error {
		return storage.PutBinding(tx, "vm-a", rid(), &pb.StorageBinding{Pool: testPool, State: pb.StorageBindingState_STORAGE_BINDING_STATE_LIVE})
	})
	require.NoError(t, h.m.RecordFault(ctx, testPool, opstore.OpRef{}, errors.New("EIO")))
	require.NoError(t, h.m.AckFault(ctx, testPeer, testPool))
	request, ok := h.m.VerifyPass(testPool)
	require.True(t, ok)
	p := h.m.pools[testPool]
	p.mu.Lock()
	require.NotNil(t, p.root)
	_ = p.root.Latch().Record("io", "test", syscall.EIO)
	p.mu.Unlock()
	assert.Nil(t, h.rec().GetFault())
	err := h.m.FinishVerifyPass(ctx, testPool, request)
	require.Error(t, err)
	assert.Equal(t, ReasonFsyncFault, ReasonOf(err))
	assert.NotNil(t, h.rec().GetVerifyPass())
}

// The commit of a forward repair leaves a pool that owes a verification pass
// RECOVERING (guard pool-repair-keeps-verify-pass).
func TestRepairKeepsOwedPassRecovering(t *testing.T) {
	h := newHx(t)
	h.register()
	h.h.crash = func(p string) bool { return p == "before-terminal-commit" }
	h.open()
	h.m.RecoveryDone()
	ref, _, err := h.bump()
	require.ErrorIs(t, err, errCrashed)
	h.h.crash = nil
	h.update(func(tx *journal.Tx) error {
		rec, _, err := storage.GetPool(tx, testPool)
		if err != nil {
			return err
		}
		rec.VerifyPass = &pb.StorageVerifyPass{RequestedSeq: 3}
		return storage.PutPool(tx, testPool, rec)
	})
	h.open()
	h.m.RecoveryDone()
	_, ok := h.m.RepairPending(testPool)
	require.True(t, ok)
	hold := h.setOpStep(ref, 1, pb.StorageSubStep_STORAGE_SUB_STEP_HOLD, nil)
	require.NoError(t, h.m.CommitRepair(context.Background(), testPool, ref, 1, func(tx *journal.Tx) error { return hold(tx, "vmm_evidence_unknown") }))
	requireOwesPass(t, h, "the repaired pool still owes its pass")
	require.NoError(t, h.m.FinishVerifyPass(context.Background(), testPool, 3))
	assert.Equal(t, ReasonReady, h.status().Reason)
}
