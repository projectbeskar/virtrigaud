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

	"google.golang.org/protobuf/proto"

	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/journal/journalpb"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage"
)

// HoldReverify is the hold of a binding whose pool had an fsync fault
// acknowledged, or was registered again: the binding is held until a
// verification pass verifies it again. The pool layer sets it on every
// binding of the pool; only the pass removes it.
const HoldReverify HoldReason = "reverify"

// isReverify reports a reverify hold (it names no operation).
func isReverify(h *pb.StorageHold) bool {
	return h.GetReason() == string(HoldReverify) && len(h.GetOpRef().GetOpId()) == 0
}

// reverifyHeld reports whether a binding carries a reverify hold.
func reverifyHeld(br *pb.StorageBinding) bool {
	if isReverify(br.GetHold()) {
		return true
	}
	for _, h := range br.GetExtraHolds() {
		if isReverify(h) {
			return true
		}
	}
	return false
}

// onlyReverifyHeld reports a held binding whose every hold is a reverify
// hold.
func onlyReverifyHeld(br *pb.StorageBinding) bool {
	if br.GetState() != pb.StorageBindingState_STORAGE_BINDING_STATE_HELD || !reverifyHeld(br) {
		return false
	}
	if guard.Off(guard.StorageGrowReverifyOnly) {
		return true
	}
	for _, h := range append([]*pb.StorageHold{br.GetHold()}, br.GetExtraHolds()...) {
		if h != nil && !isReverify(h) {
			return false
		}
	}
	return true
}

// dropReverify removes the reverify holds of b and keeps every other hold:
// the first remaining extra hold becomes the hold when the hold was the
// reverify one.
func dropReverify(b *pb.StorageBinding) {
	if guard.Off(guard.StorageReverifyOnlyReverify) {
		b.Hold, b.ExtraHolds = nil, nil
		return
	}
	var keep []*pb.StorageHold
	if h := b.GetHold(); h != nil && !isReverify(h) {
		keep = append(keep, h)
	}
	for _, h := range b.GetExtraHolds() {
		if !isReverify(h) {
			keep = append(keep, h)
		}
	}
	b.Hold, b.ExtraHolds = nil, nil
	if len(keep) > 0 {
		b.Hold, b.ExtraHolds = keep[0], keep[1:]
	}
}

// reverifyLocked is the verification pass of one binding whose lock the
// caller holds. It reads the record again; a binding without a reverify hold
// is returned as it is. The binding is verified in full (READY's seal, pool,
// VM, binding and generation against the store, every file's identity,
// size, type, link count, owner, exact ACL and label), without the seed
// hash, read-only. When it verifies, one commit removes the reverify hold
// (only that hold) provided the record is still the one verified, and the
// binding becomes live again when no other hold remains and no Delete began
// on it. When it does not verify, it stays held and the reason found is
// recorded on the reverify hold and audited. It returns the record as it is
// afterwards (nil when it has none).
//
// A pass proves identity and size only: it cannot vouch for guest data that
// a writeback error lost before the fault was acknowledged.
func (m *Manager) reverifyLocked(ctx context.Context, poolName, vm string, b []byte) (*pb.StorageBinding, error) {
	br, ok, err := m.readBinding(ctx, vm, b)
	if err != nil || !ok {
		return nil, err
	}
	if !reverifyHeld(br) {
		return br, nil
	}
	// The pool's pass request, read before the binding is verified: the
	// release below is made only while it is still the same, so that a
	// verification made before a newer acknowledgement or re-registration
	// never releases the binding under that newer request.
	var request uint64
	if err := m.o.Journal.View(ctx, func(tx *journal.Tx) error {
		var err error
		request, err = passRequestTx(tx, poolName)
		return err
	}); err != nil {
		return br, err
	}
	v := m.verifyLocked(ctx, vm, b, br, false, true)
	if m.h.beforeReverifyCommit != nil {
		m.h.beforeReverifyCommit()
	}
	ev := AuditEvent{Pool: poolName, VM: vm, Binding: hexID(b)}
	if !v.Verified && !guard.Off(guard.StorageReverifyVerified) {
		reason := v.Hold
		if reason == "" {
			reason = HoldUnverifiable
		}
		out := br
		if !guard.Off(guard.StorageReverifyFailureRecorded) {
			if out, err = m.recordReverifyFailure(ctx, vm, b, reason); err != nil {
				return br, err
			}
		}
		ev.Event, ev.Reason, ev.Detail = "binding_reverify_failed", string(reason), v.Detail
		m.audit(ev)
		return out, nil
	}
	var out *pb.StorageBinding
	released, kept := false, ""
	err = m.update(ctx, "reverify-release", func(tx *journal.Tx) error {
		released, kept = false, ""
		cur, ok, err := storage.GetBinding(tx, vm, b)
		if err != nil || !ok {
			out = nil
			return err
		}
		out = cur
		if !proto.Equal(cur, br) && !guard.Off(guard.StorageReverifyReread) {
			// Changed since it was verified: the next pass verifies it
			// again.
			kept = "changed"
			return nil
		}
		now, err := passRequestTx(tx, poolName)
		if err != nil {
			return err
		}
		if now != request && !guard.Off(guard.StorageReverifySameRequest) {
			// A newer pass was requested since the verification: that
			// pass verifies the binding again.
			kept = "superseded"
			return nil
		}
		tomb, err := storage.Tombstoned(tx, vm, b)
		if err != nil {
			return err
		}
		next, _ := proto.Clone(cur).(*pb.StorageBinding)
		dropReverify(next)
		if next.GetState() == pb.StorageBindingState_STORAGE_BINDING_STATE_HELD && next.GetHold() == nil {
			if tomb && !guard.Off(guard.StorageReverifyTombstoneKept) {
				kept = "tombstoned"
				return nil
			}
			next.State = pb.StorageBindingState_STORAGE_BINDING_STATE_LIVE
		}
		out, released = next, true
		return storage.PutBinding(tx, vm, b, next)
	})
	if err != nil {
		return br, err
	}
	switch {
	case released:
		ev.Event, ev.Detail = "binding_reverified", out.GetState().String()
		m.audit(ev)
	case kept != "":
		ev.Event, ev.Reason = "binding_reverify_kept", kept
		m.audit(ev)
	}
	return out, nil
}

// passRequestTx returns the request of the verification pass the pool owes,
// 0 when it owes none (or has no record).
func passRequestTx(tx *journal.Tx, poolName string) (uint64, error) {
	rec, _, err := storage.GetPool(tx, poolName)
	if err != nil {
		return 0, err
	}
	return rec.GetVerifyPass().GetRequestedSeq(), nil
}

// recordReverifyFailure records reason on the binding's reverify holds and
// returns the record as it is afterwards.
func (m *Manager) recordReverifyFailure(ctx context.Context, vm string, b []byte, reason HoldReason) (*pb.StorageBinding, error) {
	var out *pb.StorageBinding
	err := m.update(ctx, "reverify-failed", func(tx *journal.Tx) error {
		cur, ok, err := storage.GetBinding(tx, vm, b)
		if err != nil || !ok {
			out = nil
			return err
		}
		next, _ := proto.Clone(cur).(*pb.StorageBinding)
		changed := false
		for _, h := range append([]*pb.StorageHold{next.GetHold()}, next.GetExtraHolds()...) {
			if isReverify(h) && h.GetVerifyFailure() != string(reason) {
				h.VerifyFailure, changed = string(reason), true
			}
		}
		out = next
		if !changed {
			return nil
		}
		return storage.PutBinding(tx, vm, b, next)
	})
	return out, err
}
