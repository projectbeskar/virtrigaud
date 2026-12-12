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
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/journal/journalpb"
	"github.com/projectbeskar/virtrigaud/internal/operation/grantverify"
)

// The clock-floor reset at the store (host-scoped fencing, development
// builds only). A fencing-mode enrolment takes the reset issuer and time
// source pins of the trust configuration when it starts (Enrolment.ResetPins
// and TimePins). A verified RESET grant (grantverify.VerifyReset, the clock
// checks of the agent's server) is applied under the store lock, in one
// commit with the clock floor it resets: the batch generation becomes the
// minimum generation, the request joins the consumed request journal, the
// record's digest is the applied ceremony, a ClockReset entry is journalled,
// and the host enters clock probation naming the time sources the reset
// floor came from. While in probation, every grant other than an
// attestation, an activation, a time synchronisation, a quarantine and a
// reset is refused CLOCK_PROBATION; only a time synchronisation that carries
// a time proof from a current pinned source other than those ends it.

// Bounds of the clock-floor reset journal.
const (
	// MaxClockResets is how many applied resets an enrolment journals (the
	// newest are kept; older ones are below the newest's position anyway).
	MaxClockResets = 16
	// ReasonClockProbation refuses a grant while the host is in clock
	// probation.
	ReasonClockProbation = "CLOCK_PROBATION"
)

// ErrNoIndependentTimePin refuses a reset whose time sources leave the
// enrolment no other current time pin: its probation could never end.
var ErrNoIndependentTimePin = errors.New("the reset's time sources leave no other current time pin to end probation")

// ErrNoResetPins refuses a reset of an enrolment that took no reset issuer
// pin: it can never be reset (re-enrolment is its recovery).
var ErrNoResetPins = errors.New("the enrolment took no reset issuer pin")

// ClockResetRequest is what one verified RESET grant asks of the store.
type ClockResetRequest struct {
	// EnrolmentID is the grant's enrolment.
	EnrolmentID []byte
	// Epoch is the grant's epoch: at or above the activated one.
	Epoch Epoch
	// Generation is the batch generation; GenerationFloor the record's
	// generation floor (Generation - 1).
	Generation      uint64
	GenerationFloor uint64
	// EALSeq is the reset record's sequence number in its log.
	EALSeq uint64
	// RequestUID is the approved request.
	RequestUID string
	// RecordDigest is the SHA-256 digest of the reset record's body.
	RecordDigest []byte
	// CustodySources are the time sources the reset floor was taken from.
	CustodySources []string
	// CustodyKeyDigests are the SHA-256 digests of those sources' public
	// keys, one each, in the same order.
	CustodyKeyDigests [][]byte
	// Wall is the host's wall clock now (pins are current at it).
	Wall time.Time
	// FloorBefore is the host's effective clock floor before the reset;
	// ResetFloor the reset floor.
	FloorBefore, ResetFloor time.Time
	// ClockFloor writes the reset clock floor in the same transaction.
	ClockFloor ClockFloorUpdate
}

// validate checks the shape of r.
func (r ClockResetRequest) validate() error {
	switch {
	case len(r.EnrolmentID) != idLen || r.Epoch.Counter == 0 || len(r.Epoch.Holder) != idLen:
		return fmt.Errorf("%w: malformed enrolment or epoch", ErrInvalidRequest)
	case r.Generation == 0 || r.GenerationFloor+1 != r.Generation || r.EALSeq == 0:
		return fmt.Errorf("%w: malformed generation or log position", ErrInvalidRequest)
	case r.RequestUID == "" || len(r.RequestUID) > maxNameLen || len(r.RecordDigest) != grantverify.CeremonyRecordDigestLen:
		return fmt.Errorf("%w: malformed request uid or record digest", ErrInvalidRequest)
	case len(r.CustodySources) == 0 || r.ClockFloor == nil:
		return fmt.Errorf("%w: no time source or no clock floor", ErrInvalidRequest)
	case len(r.CustodyKeyDigests) != len(r.CustodySources):
		return fmt.Errorf("%w: not one key digest per time source", ErrInvalidRequest)
	}
	for _, d := range r.CustodyKeyDigests {
		if len(d) != sha256.Size {
			return fmt.Errorf("%w: a time source key digest of %d bytes", ErrInvalidRequest, len(d))
		}
	}
	return nil
}

// ClockResetOutcome is what a reset did.
type ClockResetOutcome int

const (
	// ClockResetApplied: the clock floor was reset now.
	ClockResetApplied ClockResetOutcome = iota + 1
	// ClockResetAlreadyApplied: the enrolment applied this very record
	// before; nothing changed.
	ClockResetAlreadyApplied
)

// ClockResetResult is the outcome of an applied (or already applied) reset.
type ClockResetResult struct {
	// Outcome is what the reset did.
	Outcome ClockResetOutcome
	// State is the fencing state after it.
	State FencingState
}

// ClockPins returns the reset issuer and time source pins the active
// fencing-mode enrolment took; ok is false when none is active.
func (s *Store) ClockPins(ctx context.Context) (reset, timePins []grantverify.ClockPin, ok bool, err error) {
	err = s.j.View(ctx, func(tx *journal.Tx) error {
		_, f, err := s.activeFencing(tx)
		if err != nil || f == nil {
			return err
		}
		reset, timePins, ok = clockPinsOf(f.GetResetPins()), clockPinsOf(f.GetTimePins()), true
		return nil
	})
	if err != nil {
		return nil, nil, false, fmt.Errorf("read clock pins: %w", err)
	}
	return reset, timePins, ok, nil
}

// ClockResetApplied reports whether the active enrolment applied the reset
// record whose body digest is digest.
func (s *Store) ClockResetApplied(ctx context.Context, digest []byte) (bool, error) {
	applied := false
	err := s.j.View(ctx, func(tx *journal.Tx) error {
		_, f, err := s.activeFencing(tx)
		if err != nil || f == nil {
			return err
		}
		applied = resetApplied(f, digest)
		return nil
	})
	if err != nil {
		return false, fmt.Errorf("read clock resets: %w", err)
	}
	return applied, nil
}

// resetApplied reports whether f journals the reset record digest.
func resetApplied(f *pb.FencingState, digest []byte) bool {
	if guard.Off(guard.ResetAlreadyApplied) {
		return false
	}
	return slices.ContainsFunc(f.GetResets(), func(r *pb.ClockReset) bool { return bytes.Equal(r.GetRecordDigest(), digest) })
}

// clockResetVerdict judges r against f, in order: an enrolment without a
// reset pin (ErrNoResetPins); the epoch (below the activated one
// STALE_EPOCH); the generation (a generation floor below the minimum
// generation ErrGenerationBelowMinimum; a batch generation more than
// GenerationJumpBound above it JUMP_TOO_LARGE); the consumed request
// journal (REQUEST_CONSUMED, REQUEST_JOURNAL_FULL); the time sources
// (ErrNoIndependentTimePin). Nothing is changed.
//
// The record's position needs no rule of its own: its generation lies above
// the minimum generation, which is at least the generation of every
// position the enrolment accepted and of every reset it applied (each
// raised it), so the record lies after all of them; and a second reset in
// the same batch generation is below the minimum the first one set.
func clockResetVerdict(f *pb.FencingState, r ClockResetRequest) error {
	if len(f.GetResetPins()) == 0 && !guard.Off(guard.ResetPinsAtEnrolment) {
		return ErrNoResetPins
	}
	if compareEpochs(r.Epoch, epochOf(f.GetHw())) < 0 {
		return fencingRefused(ReasonStaleEpoch)
	}
	if !guard.Off(guard.ResetGenerationBump) {
		minGen := f.GetMinGeneration()
		if r.GenerationFloor < minGen {
			return ErrGenerationBelowMinimum
		}
		if minGen != 0 && r.Generation-minGen > GenerationJumpBound {
			return fencingRefused(ReasonJumpTooLarge)
		}
	}
	consumed := slices.Contains(f.GetConsumedRequestUids(), r.RequestUID)
	switch {
	case consumed && !guard.Off(guard.ResetReplay):
		return fencingRefused(ReasonRequestConsumed)
	case !consumed && len(f.GetConsumedRequestUids()) >= MaxConsumedRequests && !guard.Off(guard.RequestJournalBound):
		return fencingRefused(ReasonRequestJournalFull)
	}
	if !independentTimePin(f.GetTimePins(), r.CustodySources, r.CustodyKeyDigests, r.Wall) && !guard.Off(guard.ResetIndependentTimePin) {
		return ErrNoIndependentTimePin
	}
	return nil
}

// independentTimePin reports whether a time pin current at wall is
// independent of the reset's time sources: it names a source not in sources,
// and its key's digest is not in keyDigests (the same key pinned under
// another name is the same source).
func independentTimePin(pins []*pb.ClockPin, sources []string, keyDigests [][]byte, wall time.Time) bool {
	for _, p := range clockPinsOf(pins) {
		if p.Name == "" || !p.Current(wall) || slices.Contains(sources, p.Name) {
			continue
		}
		if pinKeyIn(p.Key, keyDigests) && !guard.Off(guard.ResetIndependentTimePinKey) {
			continue
		}
		return true
	}
	return false
}

// pinKeyIn reports whether the SHA-256 digest of the pinned key key is one
// of digests.
func pinKeyIn(key []byte, digests [][]byte) bool {
	d := sha256.Sum256(key)
	return slices.ContainsFunc(digests, func(x []byte) bool { return bytes.Equal(x, d[:]) })
}

// applyClockReset returns the fencing state after the accepted reset r.
func applyClockReset(f *pb.FencingState, r ClockResetRequest) *pb.FencingState {
	next := cloneFencing(f)
	if r.Generation > next.GetMinGeneration() {
		next.MinGeneration = r.Generation
	}
	if !slices.Contains(next.GetConsumedRequestUids(), r.RequestUID) {
		next.ConsumedRequestUids = append(next.ConsumedRequestUids, r.RequestUID)
	}
	next.AppliedCeremonyDigest = bytes.Clone(r.RecordDigest)
	next.Resets = append(next.Resets, &pb.ClockReset{Generation: r.Generation, EalSeq: r.EALSeq, RequestUid: r.RequestUID,
		RecordDigest: bytes.Clone(r.RecordDigest), FloorBeforeUnixMs: r.FloorBefore.UnixMilli(),
		FloorAfterUnixMs: r.ResetFloor.UnixMilli(), WallUnixMs: r.Wall.UnixMilli()})
	if n := len(next.Resets); n > MaxClockResets {
		next.Resets = next.Resets[n-MaxClockResets:]
	}
	if !guard.Off(guard.ResetEntersProbation) {
		next.Probation = &pb.ClockProbation{Sources: slices.Clone(r.CustodySources), RequestUid: r.RequestUID,
			SourceKeyDigests: cloneDigests(r.CustodyKeyDigests)}
	}
	return next
}

// ClockReset applies a verified RESET grant under the store lock, in this
// order (nothing changes on a refusal):
//
//  1. a malformed request is ErrInvalidRequest; the store is lost: an error
//     wrapping journal.ErrLost; its active enrolment is not in fencing mode:
//     ErrNotFencing; the grant names another enrolment:
//     ErrEnrolmentNotActive;
//  2. the enrolment applied this record before: ClockResetAlreadyApplied,
//     nothing changed;
//  3. clockResetVerdict;
//  4. the new fencing state and the reset clock floor (r.ClockFloor) are
//     committed in one transaction before the call returns (a store that
//     cannot commit yet is ErrContinuityPending).
func (s *Store) ClockReset(ctx context.Context, r ClockResetRequest) (ClockResetResult, error) {
	if err := r.validate(); err != nil {
		return ClockResetResult{}, fmt.Errorf("clock reset: %w", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if st, lost := s.j.State(); st == journal.StateLost {
		return ClockResetResult{}, fmt.Errorf("clock reset: %w", &journal.LostError{Reason: lost})
	}
	if st, _ := s.j.State(); st != journal.StateReady {
		return ClockResetResult{}, fmt.Errorf("clock reset: %w", ErrContinuityPending)
	}
	var res ClockResetResult
	if _, err := s.j.Update(ctx, func(tx *journal.Tx) error {
		e, f, err := s.activeFencing(tx)
		switch {
		case err != nil:
			return err
		case f == nil:
			return ErrNotFencing
		case !bytes.Equal(e.GetEnrolmentId(), r.EnrolmentID):
			return ErrEnrolmentNotActive
		}
		if resetApplied(f, r.RecordDigest) {
			res = ClockResetResult{Outcome: ClockResetAlreadyApplied, State: fencingStateOf(f)}
			return errAlreadyApplied
		}
		if err := clockResetVerdict(f, r); err != nil {
			return err
		}
		next := applyClockReset(f, r)
		if err := commitFencing(tx, next); err != nil {
			return err
		}
		res = ClockResetResult{Outcome: ClockResetApplied, State: fencingStateOf(next)}
		return writeClockFloor(tx, r.ClockFloor)
	}); err != nil {
		if errors.Is(err, errAlreadyApplied) {
			return res, nil
		}
		return ClockResetResult{}, fmt.Errorf("clock reset: %w", err)
	}
	return res, nil
}

// cloneDigests returns a deep copy of ds.
func cloneDigests(ds [][]byte) [][]byte {
	out := make([][]byte, 0, len(ds))
	for _, d := range ds {
		out = append(out, bytes.Clone(d))
	}
	return out
}

// errAlreadyApplied aborts the transaction of a reset applied before.
var errAlreadyApplied = errors.New("the reset was applied before")

// checkProbation refuses (CLOCK_PROBATION) a grant while f is in clock
// probation.
func checkProbation(f *pb.FencingState) error {
	if f.GetProbation() != nil && !guard.Off(guard.ProbationRefusesGrants) {
		return fencingRefused(ReasonClockProbation)
	}
	return nil
}

// clockPinsOf converts stored pins.
func clockPinsOf(ms []*pb.ClockPin) []grantverify.ClockPin {
	out := make([]grantverify.ClockPin, 0, len(ms))
	for _, m := range ms {
		out = append(out, grantverify.ClockPin{Name: m.GetName(), Key: bytes.Clone(m.GetKey()),
			NotAfter: time.UnixMilli(m.GetNotAfterUnixMs()).UTC()})
	}
	return out
}

// pbClockPins converts pins for storage.
func pbClockPins(ps []grantverify.ClockPin) []*pb.ClockPin {
	out := make([]*pb.ClockPin, 0, len(ps))
	for _, p := range ps {
		out = append(out, &pb.ClockPin{Name: p.Name, Key: bytes.Clone(p.Key), NotAfterUnixMs: p.NotAfter.UnixMilli()})
	}
	return out
}

// checkClockPins refuses more than grantverify.MaxClockPins pins of a role,
// a pin whose key is not grantverify.ClockPinKeyLen bytes, a named reset
// pin and an unnamed or ill-named time pin.
func checkClockPins(reset, timePins []grantverify.ClockPin) error {
	if len(reset) > grantverify.MaxClockPins || len(timePins) > grantverify.MaxClockPins {
		return fmt.Errorf("%w: more than %d clock pins of a role", ErrEnrolment, grantverify.MaxClockPins)
	}
	for _, p := range reset {
		if len(p.Key) != grantverify.ClockPinKeyLen || p.Name != "" {
			return fmt.Errorf("%w: a malformed reset issuer pin", ErrEnrolment)
		}
	}
	for _, p := range timePins {
		if len(p.Key) != grantverify.ClockPinKeyLen || !grantverify.ValidTimeSourceName(p.Name) {
			return fmt.Errorf("%w: a malformed time source pin", ErrEnrolment)
		}
	}
	return nil
}
