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
	"errors"
	"fmt"

	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/journal/journalpb"
)

// Attestation is the agent's current attestation session against the
// manager's host ledger. It is held in memory only: every start begins
// without one, awaiting attestation. That the store was ever attested is
// durable (the store's attestation record, see Store.Attest).
type Attestation struct {
	// Session is the 16-byte attestation id: the challenge nonce of the last
	// attestation applied since the store opened.
	Session []byte
	// Mark is the ledger mark: the highest ledger position an attestation
	// confirmed on the store's chain.
	Mark journal.Position
}

// AttestRequest is what one verified attestation grant asks of the store.
type AttestRequest struct {
	// Session is the challenge nonce the grant names; it becomes the
	// attestation id.
	Session []byte
	// Ledger is the manager's ledger position for this store.
	Ledger journal.Position
	// Checkpoint, when set, is a chain checkpoint at or below Ledger.Seq
	// that the store may hold when it holds no head at Ledger.Seq (its
	// StoreID is not used).
	Checkpoint *journal.Position
	// Reattest is true for a re-attestation of an attested agent, false for
	// the first attestation after a start.
	Reattest bool
	// Fencing is the fencing part of an attestation grant at grant version
	// 3, for a fencing-mode enrolment; nil otherwise. It is required exactly
	// when the active enrolment is in fencing mode.
	Fencing *AttestFencing
}

// AttestResult is the outcome of an attestation the store applied or that
// quarantined it.
type AttestResult struct {
	// First is true when this was the first attestation since the store
	// opened: the agent's start sequence may go on.
	First bool
	// Attestation is the session after the call; zero when Quarantined is
	// set.
	Attestation Attestation
	// Quarantined is the lost reason the attestation recorded; empty when it
	// was applied.
	Quarantined journal.LostReason
	// Recorded is true when this attestation committed the store's
	// attestation record (the store's first attestation ever).
	Recorded bool
	// Fencing is the fencing state after an attestation of a fencing-mode
	// enrolment; nil otherwise.
	Fencing *FencingState
	// Raised is true when the attestation raised the activated epoch.
	Raised bool
	// ClockFloorWritten is true when the attestation's clock floor catch-up
	// (AttestFencing.ClockFloor) was committed with it.
	ClockFloorWritten bool
}

// ErrAttestState is returned for a first attestation while the store is
// attested, or a re-attestation while it awaits its first one. Nothing is
// changed.
var ErrAttestState = errors.New("the attestation does not match the store's attestation state")

// ErrContinuityPending is returned for the first attestation of a store that
// records no attestation yet while its journal has not established
// continuity: the attestation record cannot be committed. The ledger
// position passed the checks and nothing was changed; the caller
// establishes continuity (and commits what must precede any other commit)
// and attests again.
var ErrContinuityPending = errors.New("the store's continuity is not established; its attestation record cannot be committed")

// errLedgerVerdict aborts the transaction that records the attestation when
// the ledger position no longer passes the checks.
var errLedgerVerdict = errors.New("the attested ledger position does not pass the checks")

// Attestation returns the store's current attestation session; ok is false
// while the store awaits its first attestation. It does not wait for the
// store lock.
func (s *Store) Attestation() (a Attestation, ok bool) {
	p := s.attestation.Load()
	if p == nil {
		return Attestation{}, false
	}
	return Attestation{Session: bytes.Clone(p.Session), Mark: p.Mark}, true
}

// Attest checks a manager's ledger position against the store's chain and,
// when it passes, makes r.Session the store's attestation session, under the
// store lock:
//
//   - a position that names another store quarantines the store
//     (ledger_store_mismatch);
//   - a position beyond the store's chain quarantines it (ledger_ahead);
//   - the store's head at the position must equal the position's head
//     (otherwise ledger_mismatch); when the store holds no head there, a
//     checkpoint at or below the position whose head the store holds and
//     equals passes, a held checkpoint head that differs is ledger_mismatch,
//     and anything else is ledger_unverifiable;
//   - when it passes and the store records no attestation yet (its first
//     attestation ever, which is never a re-attestation: a re-attestation
//     needs a session, and a session exists only after the record), the
//     store's attestation record (journal.Tx.RecordFirstAttestation: the
//     ledger position's sequence number and the active enrolment) is
//     committed, the checks repeated in the same transaction, before
//     anything else changes. When that commit fails no session is created
//     and the error is returned; when the journal has not established
//     continuity yet it returns ErrContinuityPending. A store that records
//     one commits nothing;
//   - then the mark becomes the position on a first attestation and the
//     higher of the old mark and the position on a re-attestation, and no
//     checkpoint prunes the chain at or above the mark from then on.
//
// Under host-scoped fencing (a fencing-mode active enrolment, r.Fencing
// required exactly then) the authority half comes first, before the ledger
// verdict is acted on: an acknowledged epoch above the store's activated one
// quarantines the store (hw_regressed); an epoch below the manager's issued
// floor is refused STALE_ISSUED; then the activation rules (Activate) refuse
// or accept the grant, and an accepted grant's fencing state (a raised
// activated epoch, the minimum generation, the authority log position) is
// committed in the same transaction as the store's attestation record, or
// on its own before the session is set.
//
// A quarantine is returned in AttestResult.Quarantined, not as an error. A
// store that is already lost returns an error wrapping journal.ErrLost; a
// request that does not match the store's attestation state returns
// ErrAttestState; a fencing refusal a *FencingRefusal. None changes
// anything.
func (s *Store) Attest(ctx context.Context, r AttestRequest) (AttestResult, error) {
	if len(r.Session) != idLen || r.Ledger.Seq == 0 {
		return AttestResult{}, fmt.Errorf("attest: %w: malformed session or ledger position", ErrAttestState)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if st, lost := s.j.State(); st == journal.StateLost {
		return AttestResult{}, fmt.Errorf("attest: %w", &journal.LostError{Reason: lost})
	}
	cur := s.attestation.Load()
	if r.Reattest != (cur != nil) {
		return AttestResult{}, fmt.Errorf("attest: %w", ErrAttestState)
	}
	var verdict journal.LostReason
	var detail string
	var rec journal.StoreAttestation
	var f *pb.FencingState
	if err := s.j.View(ctx, func(tx *journal.Tx) error {
		pos, ok := tx.CommittedPosition()
		if !ok {
			return errors.New("store position unreadable")
		}
		var e *pb.Enrolment
		var err error
		if e, f, err = s.activeFencing(tx); err != nil {
			return err
		}
		switch {
		case f == nil && r.Fencing != nil:
			return ErrNotFencing
		case f != nil && r.Fencing == nil:
			return fmt.Errorf("%w: the active enrolment is in fencing mode and the attestation carries no fencing part", ErrAttestState)
		case f != nil && !bytes.Equal(e.GetEnrolmentId(), r.Fencing.Grant.EnrolmentID):
			return ErrEnrolmentNotActive
		}
		verdict, detail = checkLedger(tx, pos, r)
		rec, err = tx.StoreAttestation()
		return err
	}); err != nil {
		return AttestResult{}, fmt.Errorf("attest: %w", err)
	}
	// Host-scoped fencing: the acknowledged epoch, the issued floor, then
	// the activation rules, before the ledger verdict is acted on (a
	// refusal changes nothing).
	var next *pb.FencingState
	raise := false
	if f != nil {
		if err := r.Fencing.Grant.validate(); err != nil {
			return AttestResult{}, fmt.Errorf("attest: %w: %v", ErrAttestState, err)
		}
		fv, up, err := attestFencingVerdict(f, *r.Fencing)
		switch {
		case fv != "":
			s.j.Quarantine(fv, "the host ledger acknowledges an activated epoch above the store's")
			return AttestResult{Quarantined: fv}, nil
		case err != nil:
			return AttestResult{}, fmt.Errorf("attest: %w", err)
		}
		raise = up
		var changed bool
		if next, changed = applyActivation(f, r.Fencing.Grant, raise); !changed {
			next = nil
		}
	}
	if verdict != "" {
		s.j.Quarantine(verdict, detail)
		return AttestResult{Quarantined: verdict}, nil
	}
	if guard.Off(guard.HWDurableBeforeAck) {
		next = nil
	}
	var floor ClockFloorUpdate
	if f != nil {
		floor = r.Fencing.ClockFloor
	}
	recorded := false
	if !rec.EverAttested && !guard.Off(guard.AttestRecordFirst) {
		var err error
		if recorded, verdict, detail, err = s.recordFirstAttestationLocked(ctx, r, next, floor); err != nil {
			return AttestResult{}, fmt.Errorf("attest: %w", err)
		}
		if verdict != "" {
			s.j.Quarantine(verdict, detail)
			return AttestResult{Quarantined: verdict}, nil
		}
	} else if next != nil || floor != nil {
		if st, _ := s.j.State(); st != journal.StateReady {
			return AttestResult{}, fmt.Errorf("attest: %w", ErrContinuityPending)
		}
		if _, err := s.j.Update(ctx, func(tx *journal.Tx) error {
			if next != nil {
				if err := s.commitActivation(tx, next); err != nil {
					return err
				}
			}
			if floor != nil {
				return writeClockFloor(tx, floor)
			}
			return nil
		}); err != nil {
			return AttestResult{}, fmt.Errorf("attest: commit the fencing state: %w", err)
		}
	}
	fencingNext := next
	nextAtt := &Attestation{Session: bytes.Clone(r.Session), Mark: r.Ledger}
	if cur != nil && cur.Mark.Seq > r.Ledger.Seq && !guard.Off(guard.AttestMarkMax) {
		nextAtt.Mark = cur.Mark
	}
	s.attestation.Store(nextAtt)
	s.j.SetRetentionFloor(nextAtt.Mark.Seq)
	// The accepted operations above the new mark are counted again from the
	// store (the count is held in memory only), and every parked operation
	// is woken: the mark may cover it now.
	if err := s.rebuildBacklogLocked(ctx, nextAtt.Mark.Seq); err != nil {
		s.parkMu.Lock()
		s.prunePendingLocked(nextAtt.Mark.Seq)
		s.parkMu.Unlock()
	}
	s.wakeParked()
	res := AttestResult{First: cur == nil, Attestation: Attestation{Session: bytes.Clone(nextAtt.Session), Mark: nextAtt.Mark},
		Recorded: recorded, Raised: raise, ClockFloorWritten: floor != nil}
	if f != nil {
		after := f
		if fencingNext != nil {
			after = fencingNext
		}
		st := fencingStateOf(after)
		res.Fencing = &st
	}
	return res, nil
}

// recordFirstAttestationLocked commits the store's attestation record for
// the attestation r, repeating the ledger checks in the same transaction. It
// returns whether it committed the record, or the lost reason and detail
// when the position no longer passes the checks (nothing is written then).
// A journal that has not established continuity returns
// ErrContinuityPending. The caller holds s.mu.
//
// fencing, when not nil, is the fencing state the attestation sets, and
// floor the clock floor catch-up it carries, both committed in the same
// transaction.
func (s *Store) recordFirstAttestationLocked(ctx context.Context, r AttestRequest, fencing *pb.FencingState,
	floor ClockFloorUpdate) (recorded bool, verdict journal.LostReason, detail string, err error) {
	if st, _ := s.j.State(); st != journal.StateReady {
		return false, "", "", ErrContinuityPending
	}
	_, err = s.j.Update(ctx, func(tx *journal.Tx) error {
		pos, ok := tx.CommittedPosition()
		if !ok {
			return errors.New("store position unreadable")
		}
		if verdict, detail = checkLedger(tx, pos, r); verdict != "" {
			return errLedgerVerdict
		}
		e, err := activeEnrolment(tx)
		if err != nil {
			return err
		}
		var enrolment []byte
		if e != nil {
			enrolment = e.GetEnrolmentId()
		}
		if recorded, err = tx.RecordFirstAttestation(r.Ledger.Seq, enrolment); err != nil {
			return err
		}
		if fencing != nil {
			if err := s.commitActivation(tx, fencing); err != nil {
				return err
			}
		}
		if floor != nil {
			return writeClockFloor(tx, floor)
		}
		return nil
	})
	switch {
	case errors.Is(err, errLedgerVerdict):
		return false, verdict, detail, nil
	case err != nil:
		return false, "", "", fmt.Errorf("record the store's first attestation: %w", err)
	}
	return recorded, "", "", nil
}

// checkLedger compares the ledger position of r with the store's chain at
// the committed position pos, in tx. It returns the lost reason and a short
// detail when the position is not on the chain, or "" when it is.
func checkLedger(tx *journal.Tx, pos journal.Position, r AttestRequest) (journal.LostReason, string) {
	if r.Ledger.StoreID != pos.StoreID && !guard.Off(guard.AttestStoreMatch) {
		return journal.LostLedgerStoreMismatch, "the attested ledger names another store"
	}
	if r.Ledger.Seq > pos.Seq && !guard.Off(guard.AttestNotAhead) {
		return journal.LostLedgerAhead, fmt.Sprintf("the attested ledger position %d is beyond the chain (%d)", r.Ledger.Seq, pos.Seq)
	}
	if guard.Off(guard.AttestHeadCompare) {
		return "", ""
	}
	if head, ok := tx.HeadAt(r.Ledger.Seq); ok {
		if head != r.Ledger.Head {
			return journal.LostLedgerMismatch, fmt.Sprintf("the chain head at %d differs from the attested ledger", r.Ledger.Seq)
		}
		return "", ""
	}
	cp := r.Checkpoint
	if cp == nil || cp.Seq == 0 || cp.Seq > r.Ledger.Seq {
		return journal.LostLedgerUnverifiable, fmt.Sprintf("the store holds no head at %d and no attested checkpoint", r.Ledger.Seq)
	}
	head, ok := tx.HeadAt(cp.Seq)
	switch {
	case !ok:
		return journal.LostLedgerUnverifiable, fmt.Sprintf("the store holds no head at %d nor at the checkpoint %d", r.Ledger.Seq, cp.Seq)
	case head != cp.Head:
		return journal.LostLedgerMismatch, fmt.Sprintf("the chain head at the checkpoint %d differs from the attested ledger", cp.Seq)
	}
	return "", ""
}
