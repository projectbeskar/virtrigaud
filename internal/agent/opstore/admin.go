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

package opstore

import (
	"bytes"
	"context"
	"fmt"
	"slices"

	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/journal/journalpb"
	"github.com/projectbeskar/virtrigaud/internal/operation/grantverify"
)

// Administrative grants under host-scoped fencing (development builds
// only): one host's part of an approved recovery request. A quarantine
// quarantines the store the grant's precondition names; a jump approval
// lets exactly one activation at the grant's epoch exceed the activation
// jump bound. Each approved request is executed once per enrolment: its uid
// joins the consumed request journal in the commit that applies it.

// The administrative actions (grantverify's closed set).
const (
	// AdminActionQuarantine quarantines the store (journal.LostAdminQuarantine).
	AdminActionQuarantine = grantverify.AdminActionQuarantine
	// AdminActionJumpApproval records a jump approval.
	AdminActionJumpApproval = grantverify.AdminActionJumpApproval
)

// ReasonPreconditionFailed is the fencing reason of an administrative grant
// whose precondition names another operation store than this one.
const ReasonPreconditionFailed = "PRECONDITION_FAILED"

// AdminRequest is what one verified administrative grant asks of the store.
type AdminRequest struct {
	// EnrolmentID is the grant's enrolment.
	EnrolmentID []byte
	// Epoch is the grant's epoch: for a jump approval, the one epoch an
	// activation may then raise the activated epoch to beyond the bound.
	Epoch Epoch
	// Generation is the grant's authority generation.
	Generation uint64
	// Action is AdminActionQuarantine or AdminActionJumpApproval.
	Action string
	// RequestUID is the approved request the grant executes.
	RequestUID string
	// StoreID is the operation store the grant's precondition names.
	StoreID []byte
}

// validate checks the shape of r.
func (r AdminRequest) validate() error {
	switch {
	case len(r.EnrolmentID) != idLen || r.Epoch.Counter == 0 || len(r.Epoch.Holder) != idLen || r.Generation == 0:
		return fmt.Errorf("%w: malformed enrolment, epoch or generation", ErrInvalidRequest)
	case r.Action != AdminActionQuarantine && r.Action != AdminActionJumpApproval:
		return fmt.Errorf("%w: unknown administrative action", ErrInvalidRequest)
	case r.RequestUID == "" || len(r.RequestUID) > maxNameLen || len(r.StoreID) != idLen:
		return fmt.Errorf("%w: malformed request uid or store", ErrInvalidRequest)
	}
	return nil
}

// AdminOutcome is what an administrative grant did.
type AdminOutcome int

const (
	// AdminApplied: the action took effect now.
	AdminApplied AdminOutcome = iota + 1
	// AdminAlreadyApplied: the same jump approval is already held; nothing
	// changed.
	AdminAlreadyApplied
)

// AdminResult is the outcome of an applied administrative grant.
type AdminResult struct {
	// Outcome is what the grant did.
	Outcome AdminOutcome
	// Quarantined is the reason the store was quarantined with (a
	// quarantine); empty otherwise.
	Quarantined journal.LostReason
	// State is the fencing state after the grant.
	State FencingState
}

// adminVerdict judges r against the fencing state f of the store whose
// identifier is storeID, in order: the precondition store
// (PRECONDITION_FAILED), the authority generation rule (checkGeneration),
// the epoch (below the activated one STALE_EPOCH; a jump approval at or
// below it STALE_EPOCH, it could never be used), and the consumed request
// journal (REQUEST_CONSUMED, unless it is the very jump approval held, or a
// quarantine, which is applied again: then already applied;
// REQUEST_JOURNAL_FULL). Nothing is changed.
func adminVerdict(f *pb.FencingState, storeID [16]byte, r AdminRequest) (already bool, err error) {
	if !bytes.Equal(r.StoreID, storeID[:]) && !guard.Off(guard.AdminPrecondition) {
		return false, fencingRefused(ReasonPreconditionFailed)
	}
	if !guard.Off(guard.AdminGeneration) {
		if err := checkGeneration(f, r.Generation); err != nil {
			return false, err
		}
	}
	if r.Action == AdminActionJumpApproval {
		// A quarantine reaches a host in clock probation; a jump approval
		// does not.
		if err := checkProbation(f); err != nil {
			return false, err
		}
	}
	hw := epochOf(f.GetHw())
	switch c := compareEpochs(r.Epoch, hw); {
	case c < 0 && !guard.Off(guard.AdminEpochFloor):
		return false, fencingRefused(ReasonStaleEpoch)
	case c == 0 && r.Action == AdminActionJumpApproval && !guard.Off(guard.JumpApprovalAboveHW):
		return false, fencingRefused(ReasonStaleEpoch)
	}
	if slices.Contains(f.GetConsumedRequestUids(), r.RequestUID) {
		if r.Action == AdminActionQuarantine && !guard.Off(guard.AdminQuarantineIdempotent) {
			// The request was journalled but the store may not have been
			// quarantined (the agent stopped in between): quarantining is
			// monotone, so it is applied again.
			return true, nil
		}
		a := f.GetJumpApproval()
		if r.Action == AdminActionJumpApproval && a != nil && a.GetRequestUid() == r.RequestUID &&
			compareEpochs(epochOf(a.GetEpoch()), r.Epoch) == 0 {
			return true, nil
		}
		if !guard.Off(guard.AdminReplay) {
			return false, fencingRefused(ReasonRequestConsumed)
		}
	} else if len(f.GetConsumedRequestUids()) >= MaxConsumedRequests && !guard.Off(guard.RequestJournalBound) {
		return false, fencingRefused(ReasonRequestJournalFull)
	}
	return false, nil
}

// applyAdmin returns the fencing state after the accepted grant r: its
// request journalled, and for a jump approval the approval recorded
// (replacing an older unused one).
func applyAdmin(f *pb.FencingState, r AdminRequest) *pb.FencingState {
	next := cloneFencing(f)
	if !slices.Contains(next.GetConsumedRequestUids(), r.RequestUID) && !guard.Off(guard.AdminConsumed) {
		next.ConsumedRequestUids = append(next.ConsumedRequestUids, r.RequestUID)
	}
	if r.Action == AdminActionJumpApproval {
		next.JumpApproval = &pb.JumpApproval{Epoch: pbEpoch(r.Epoch), RequestUid: r.RequestUID}
	}
	return next
}

// Admin applies a verified administrative grant, under the store lock, in
// this order (nothing changes on a refusal):
//
//  1. a malformed request is ErrInvalidRequest; the store is lost: an error
//     wrapping journal.ErrLost; its active enrolment is not in fencing mode:
//     ErrNotFencing; the grant names another enrolment:
//     ErrEnrolmentNotActive;
//  2. adminVerdict: PRECONDITION_FAILED, ErrGenerationBelowMinimum,
//     JUMP_TOO_LARGE, STALE_EPOCH, REQUEST_CONSUMED or
//     REQUEST_JOURNAL_FULL;
//  3. a quarantine journals the request (when the store can commit) and then
//     quarantines the store durably with journal.LostAdminQuarantine: from
//     then on the store refuses every commit and answers QUARANTINED; a jump
//     approval commits the approval with the request before the call
//     returns (a store that cannot commit yet is ErrContinuityPending).
//
// No attestation session is needed: a quarantine must reach a host the
// manager cannot attest.
func (s *Store) Admin(ctx context.Context, r AdminRequest) (AdminResult, error) {
	if err := r.validate(); err != nil {
		return AdminResult{}, fmt.Errorf("admin: %w", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if st, lost := s.j.State(); st == journal.StateLost {
		return AdminResult{}, fmt.Errorf("admin: %w", &journal.LostError{Reason: lost})
	}
	storeID := s.j.Position().StoreID
	var already bool
	check := func(tx *journal.Tx) (*pb.FencingState, error) {
		e, f, err := s.activeFencing(tx)
		switch {
		case err != nil:
			return nil, err
		case f == nil:
			return nil, ErrNotFencing
		case !bytes.Equal(e.GetEnrolmentId(), r.EnrolmentID):
			return nil, ErrEnrolmentNotActive
		}
		already, err = adminVerdict(f, storeID, r)
		return f, err
	}
	ready := false
	if st, _ := s.j.State(); st == journal.StateReady {
		ready = true
	}
	var next *pb.FencingState
	if !ready {
		if r.Action == AdminActionJumpApproval {
			return AdminResult{}, fmt.Errorf("admin: %w", ErrContinuityPending)
		}
		var f *pb.FencingState
		if err := s.j.View(ctx, func(tx *journal.Tx) error {
			var err error
			f, err = check(tx)
			return err
		}); err != nil {
			return AdminResult{}, fmt.Errorf("admin: %w", err)
		}
		next = f
	} else if _, err := s.j.Update(ctx, func(tx *journal.Tx) error {
		f, err := check(tx)
		if err != nil || already {
			next = f
			return err
		}
		next = applyAdmin(f, r)
		return commitFencing(tx, next)
	}); err != nil {
		return AdminResult{}, fmt.Errorf("admin: %w", err)
	}
	res := AdminResult{Outcome: AdminApplied, State: fencingStateOf(next)}
	if already {
		res.Outcome = AdminAlreadyApplied
	}
	if r.Action == AdminActionQuarantine {
		if err := s.j.CrashPoint(PointBeforeAdminQuarantine); err != nil {
			return AdminResult{}, fmt.Errorf("admin: %w", err)
		}
		s.j.Quarantine(journal.LostAdminQuarantine, "an approved recovery request quarantined the store")
		res.Quarantined = journal.LostAdminQuarantine
	}
	return res, nil
}

// jumpApproved reports whether f holds a jump approval for exactly the epoch
// e.
func jumpApproved(f *pb.FencingState, e Epoch) bool {
	a := f.GetJumpApproval()
	if a == nil {
		return false
	}
	return guard.Off(guard.JumpApprovalExact) || compareEpochs(epochOf(a.GetEpoch()), e) == 0
}

// clearUsedJumpApproval clears, in next, a jump approval at or below the
// newly activated epoch hw: it was used, or can never be used.
func clearUsedJumpApproval(next *pb.FencingState, hw Epoch) bool {
	a := next.GetJumpApproval()
	if a == nil || guard.Off(guard.JumpApprovalOnce) || compareEpochs(epochOf(a.GetEpoch()), hw) > 0 {
		return false
	}
	next.JumpApproval = nil
	return true
}
