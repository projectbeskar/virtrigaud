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

package opstore_test

import (
	"errors"
	"testing"

	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal/journaltest"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
)

// Administrative grants under host-scoped fencing (guards admin-* and
// jump-approval-*).

// adminReq is an administrative request of action for h's enrolment and
// store at epoch (counter, holder 2) and generation 1.
func adminReq(h *harness, action, uid string, counter uint64) opstore.AdminRequest {
	id := h.s.Position().StoreID
	return opstore.AdminRequest{EnrolmentID: h.enrol, Epoch: opstore.Epoch{Counter: counter, Holder: holderOf(2)}, Generation: 1,
		Action: action, RequestUID: uid, StoreID: id[:]}
}

// TestAdmin_QuarantineDurable: an approved quarantine journals its request
// and quarantines the store with admin_quarantine; the quarantine survives a
// power cut and a reopen, and every later grant meets a lost store.
func TestAdmin_QuarantineDurable(t *testing.T) {
	h, c := fencingHarness(t)
	atGeneration(t, h, c, 1, 1)
	res, err := h.s.Admin(t.Context(), adminReq(h, opstore.AdminActionQuarantine, "req-q", testFloor+1))
	if err != nil || res.Outcome != opstore.AdminApplied || res.Quarantined != journal.LostAdminQuarantine {
		t.Fatalf("quarantine: %+v %v", res, err)
	}
	if res.State.ConsumedRequests != 1 {
		t.Fatalf("the request was not journalled with the quarantine: %+v", res.State)
	}
	if st, why := h.s.Journal().State(); st != journal.StateLost || why != journal.LostAdminQuarantine {
		t.Fatalf("store state %v{%s}", st, why)
	}
	if _, err := h.s.Admin(t.Context(), adminReq(h, opstore.AdminActionQuarantine, "req-q2", testFloor+1)); !errors.Is(err, journal.ErrLost) {
		t.Fatalf("a grant on a quarantined store: %v", err)
	}
	_ = h.s.Close()
	h.mem.Crash()
	h.crash = nil
	s := h.open()
	if st, why := s.Journal().State(); st != journal.StateLost || why != journal.LostAdminQuarantine {
		t.Fatalf("after a reopen: %v{%s}, want the approved quarantine", st, why)
	}
	if st, ok, err := s.Fencing(t.Context()); err != nil || !ok || st.ConsumedRequests != 1 {
		t.Fatalf("after a reopen the request is journalled: %+v %v %v", st, ok, err)
	}
}

// TestAdmin_Refusals: every rule refuses on its own and changes nothing.
func TestAdmin_Refusals(t *testing.T) {
	for name, tc := range map[string]struct {
		edit   func(h *harness, c []byte, r *opstore.AdminRequest)
		reason string
		err    error
	}{
		"another store": {edit: func(_ *harness, _ []byte, r *opstore.AdminRequest) { r.StoreID = holderOf(9) },
			reason: opstore.ReasonPreconditionFailed},
		"a stale epoch": {edit: func(_ *harness, _ []byte, r *opstore.AdminRequest) { r.Epoch.Counter = testFloor - 1 },
			reason: opstore.ReasonStaleEpoch},
		"a generation below the minimum": {edit: func(h *harness, c []byte, r *opstore.AdminRequest) {
			atGeneration(t, h, c, 5, 2)
			r.Generation, r.Epoch.Counter = 4, testFloor+2
		}, err: opstore.ErrGenerationBelowMinimum},
		"a generation jump": {edit: func(_ *harness, _ []byte, r *opstore.AdminRequest) {
			r.Generation = 1 + opstore.GenerationJumpBound + 1
		},
			reason: opstore.ReasonJumpTooLarge},
		"a jump approval at the activated epoch": {edit: func(_ *harness, _ []byte, r *opstore.AdminRequest) {
			r.Action, r.Epoch = opstore.AdminActionJumpApproval, opstore.Epoch{Counter: testFloor + 1, Holder: holderOf(1)}
		}, reason: opstore.ReasonStaleEpoch},
		"another enrolment": {edit: func(_ *harness, _ []byte, r *opstore.AdminRequest) { r.EnrolmentID = holderOf(7) },
			err: opstore.ErrEnrolmentNotActive},
		"a consumed request": {edit: func(h *harness, c []byte, r *opstore.AdminRequest) {
			r.Action = opstore.AdminActionJumpApproval
			if err := h.s.ConsumeRequest(t.Context(), r.RequestUID); err != nil {
				t.Fatalf("consume: %v", err)
			}
		}, reason: opstore.ReasonRequestConsumed},
	} {
		t.Run(name, func(t *testing.T) {
			h, c := fencingHarness(t)
			atGeneration(t, h, c, 1, 1)
			r := adminReq(h, opstore.AdminActionQuarantine, "req-x", testFloor+5)
			if tc.edit != nil {
				tc.edit(h, c, &r)
			}
			before := fencingState(t, h)
			_, err := h.s.Admin(t.Context(), r)
			if tc.reason != "" {
				wantFencingRefusal(t, err, tc.reason)
			} else if !errors.Is(err, tc.err) {
				t.Fatalf("err = %v, want %v", err, tc.err)
			}
			if st, _ := h.s.Journal().State(); st == journal.StateLost {
				t.Fatal("a refused quarantine quarantined the store")
			}
			if after := fencingState(t, h); after.ConsumedRequests != before.ConsumedRequests || after.JumpApproval != nil {
				t.Fatalf("a refused grant changed the state: %+v", after)
			}
		})
	}
}

// TestAdmin_JumpApproval: an activation beyond the jump bound is refused
// until a jump approval for exactly its epoch is held; the approval then
// lets that one activation through, and is gone afterwards. Another epoch
// stays refused while the approval is held; a repeated approval is already
// applied; a used one is a consumed request.
func TestAdmin_JumpApproval(t *testing.T) {
	h, c := fencingHarness(t)
	atGeneration(t, h, c, 1, 1)
	far := testFloor + 1 + opstore.ActivationJumpBound + 10
	_, err := activate(t, h, c, grant(h, far, holderOf(2), 1, 2))
	wantFencingRefusal(t, err, opstore.ReasonJumpTooLarge)

	res, err := h.s.Admin(t.Context(), adminReq(h, opstore.AdminActionJumpApproval, "req-j", far))
	if err != nil || res.Outcome != opstore.AdminApplied || res.Quarantined != "" {
		t.Fatalf("jump approval: %+v %v", res, err)
	}
	if ja := fencingState(t, h).JumpApproval; ja == nil || ja.Counter != far {
		t.Fatalf("approval not held: %+v", ja)
	}
	again, err := h.s.Admin(t.Context(), adminReq(h, opstore.AdminActionJumpApproval, "req-j", far))
	if err != nil || again.Outcome != opstore.AdminAlreadyApplied {
		t.Fatalf("a repeated approval: %+v %v", again, err)
	}
	// Another epoch: another counter, or the same counter with another
	// holder, stays refused.
	_, err = activate(t, h, c, grant(h, far+1, holderOf(2), 1, 2))
	wantFencingRefusal(t, err, opstore.ReasonJumpTooLarge)
	_, err = activate(t, h, c, grant(h, far, holderOf(3), 1, 2))
	wantFencingRefusal(t, err, opstore.ReasonJumpTooLarge)

	if r, err := activate(t, h, c, grant(h, far, holderOf(2), 1, 2)); err != nil || r.Outcome != opstore.ActivateApplied {
		t.Fatalf("the approved activation: %+v %v", r, err)
	}
	st := fencingState(t, h)
	if st.HW.Counter != far || st.JumpApproval != nil {
		t.Fatalf("after the approved activation: %+v", st)
	}
	// Used once: a later jump from here needs a new approval, and the old
	// request is consumed.
	_, err = activate(t, h, c, grant(h, far+opstore.ActivationJumpBound+5, holderOf(2), 1, 3))
	wantFencingRefusal(t, err, opstore.ReasonJumpTooLarge)
	_, err = h.s.Admin(t.Context(), adminReq(h, opstore.AdminActionJumpApproval, "req-j", far+opstore.ActivationJumpBound+5))
	wantFencingRefusal(t, err, opstore.ReasonRequestConsumed)
}

// TestAdmin_JumpApprovalClearedByHigherActivation: an activation within the
// bound that passes a held approval's epoch clears it (it can never be used
// again); a newer approval replaces an older unused one.
func TestAdmin_JumpApprovalClearedByHigherActivation(t *testing.T) {
	h, c := fencingHarness(t)
	atGeneration(t, h, c, 1, 1)
	if _, err := h.s.Admin(t.Context(), adminReq(h, opstore.AdminActionJumpApproval, "req-a", testFloor+5)); err != nil {
		t.Fatalf("approval a: %v", err)
	}
	if _, err := h.s.Admin(t.Context(), adminReq(h, opstore.AdminActionJumpApproval, "req-b", testFloor+7)); err != nil {
		t.Fatalf("approval b: %v", err)
	}
	if ja := fencingState(t, h).JumpApproval; ja == nil || ja.Counter != testFloor+7 {
		t.Fatalf("the newer approval does not replace the older: %+v", ja)
	}
	if _, err := activate(t, h, c, grant(h, testFloor+9, holderOf(2), 1, 2)); err != nil {
		t.Fatalf("activate: %v", err)
	}
	if ja := fencingState(t, h).JumpApproval; ja != nil {
		t.Fatalf("an approval below the activated epoch is kept: %+v", ja)
	}
}

// TestAdmin_QuarantineCrashBetweenCommitAndQuarantine: an agent that stops
// after journalling the quarantine's request and before quarantining the
// store quarantines it when the same grant comes again (guard
// admin-quarantine-idempotent): the request is not refused as a replay.
func TestAdmin_QuarantineCrashBetweenCommitAndQuarantine(t *testing.T) {
	h, c := fencingHarness(t)
	atGeneration(t, h, c, 1, 1)
	r := adminReq(h, opstore.AdminActionQuarantine, "req-q", testFloor+1)
	h.crash = &journaltest.Crasher{Point: opstore.PointBeforeAdminQuarantine, N: 1}
	if _, err := h.s.Admin(t.Context(), r); !errors.Is(err, journal.ErrCrashed) {
		t.Fatalf("crash between the commit and the quarantine: %v", err)
	}
	h.restart()
	if st, _ := h.s.Journal().State(); st == journal.StateLost {
		t.Fatal("the store is quarantined before the grant came again")
	}
	if st := fencingState(t, h); st.ConsumedRequests != 1 {
		t.Fatalf("the request was journalled before the crash: %+v", st)
	}
	res, err := h.s.Admin(t.Context(), adminReq(h, opstore.AdminActionQuarantine, "req-q", testFloor+1))
	if err != nil || res.Outcome != opstore.AdminAlreadyApplied || res.Quarantined != journal.LostAdminQuarantine {
		t.Fatalf("the same grant again: %+v %v", res, err)
	}
	if st, why := h.s.Journal().State(); st != journal.StateLost || why != journal.LostAdminQuarantine {
		t.Fatalf("store state %v{%s}", st, why)
	}
}
