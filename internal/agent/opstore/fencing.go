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
	"slices"

	"google.golang.org/protobuf/proto"

	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/journal/journalpb"
	"github.com/projectbeskar/virtrigaud/internal/operation/grantverify"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// Host-scoped fencing (development builds only, Options.Fencing): a
// fencing-mode enrolment keeps a durable fencing state (bucketFencing, keyed
// by enrolment id), written with the enrolment and changed only under the
// store lock, each change committed before the host answers:
//
//   - hw, the epoch the host has activated for the Provider: (fencing floor,
//     all-zero holder) at enrolment, raised only by a manager-signed
//     activation (an ACTIVATE grant, or an ATTEST grant at grant version 3),
//     by at most ActivationJumpBound; with hw_grant, the exact grant that
//     set it;
//   - min_generation, the lowest authority generation accepted, raised to
//     each activation's generation; a generation may exceed it by at most
//     GenerationJumpBound;
//   - eal_position, the highest position of the manager's external
//     authority log accepted, with eal_grant, the exact manager-signed grant
//     that set it (evidence the host reports; a position without it is a
//     bare claim);
//   - consumed request uids, a bounded journal of executed approved
//     requests;
//   - applied_ceremony_digest, the digest of the last restore ceremony
//     record an attestation or activation applied.
//
// Across a restore ceremony a grant carries a verified ceremony record
// (AuthorityGrant.Ceremony): the restore record of the host's Provider's log
// or the generation advance of it. Only such a record raises the bounds: the
// generation may then exceed the minimum by up to CeremonyGenerationJumpBound
// when the ceremony took the generation margin (by GenerationJumpBound when
// it verified its log head current), and a restore record lets the activated
// epoch jump to just above its counter floor (at most ActivationJumpBound
// above it). The host's own authority log position must not lie past the
// restore record's old head in an incarnation the record does not
// acknowledge exactly. The record's request is journalled with the fencing
// state it sets, in the same commit; a record of a consumed request with
// another digest is a replay (REQUEST_CONSUMED).
//
// Operations are accepted only under hw (the grant's epoch equal to it) and
// into the current attestation session, and a step of an operation starts
// only while its accepted or adopted epoch is hw (ErrAwaitingEpoch).

// bucketFencing holds the fencing state of each fencing-mode enrolment.
const bucketFencing = "fencing"

// Constants of host-scoped fencing.
const (
	// ActivationJumpBound is the most an activation may raise the activated
	// epoch's counter by (2^20). A larger jump needs a verified restore
	// record of the host's Provider, and lands at most this far above the
	// record's counter floor; any other is refused JUMP_TOO_LARGE.
	ActivationJumpBound uint64 = 1 << 20
	// GenerationJumpBound is the most an authority generation may exceed
	// the minimum the host accepts once it has one, without a ceremony
	// record that took the generation margin.
	GenerationJumpBound uint64 = 16
	// CeremonyGenerationJumpBound is the most an authority generation may
	// exceed the minimum with a verified ceremony record of the host's
	// Provider whose ceremony took the generation margin: the margin, one,
	// and GenerationJumpBound.
	CeremonyGenerationJumpBound = grantverify.CeremonyGenerationMargin + 1 + GenerationJumpBound
	// MaxConsumedRequests bounds the consumed request journal of one
	// enrolment; a full journal refuses every further request
	// (ErrRequestJournalFull).
	MaxConsumedRequests = 1024
	// MaxInherited is the most inherited operations one activation answer
	// lists.
	MaxInherited = 1024
	// MaxFenceFloor is the absolute ceiling of a fencing floor (2^63): an
	// enrolment whose floor is at or above it is refused.
	MaxFenceFloor uint64 = 1 << 63
	// maxGrantEvidenceBytes bounds a grant kept as evidence: the largest
	// grant a verifier accepts (body, signature and a two-certificate chain
	// at their caps) with its encoding overhead.
	maxGrantEvidenceBytes = grantverify.MaxGrantBodyBytes + grantverify.MaxSignatureBytes + 2*grantverify.MaxCertBytes + 64
)

// The fencing reasons, as the provider contract and the authority answers
// at grant version 3 spell them.
const (
	// ReasonStaleEpoch: the grant's epoch is below the activated one.
	ReasonStaleEpoch = "STALE_EPOCH"
	// ReasonEpochNotActivated: the grant's epoch is above the activated
	// one.
	ReasonEpochNotActivated = "EPOCH_NOT_ACTIVATED"
	// ReasonJumpTooLarge: an activation would raise the activated epoch, or
	// a grant the authority generation, beyond its bound.
	ReasonJumpTooLarge = "JUMP_TOO_LARGE"
	// ReasonEALBehind: the grant's authority log position is below the
	// host's.
	ReasonEALBehind = "EAL_BEHIND"
	// ReasonStaleIssued: an attestation's epoch is below the counter the
	// manager has recorded as issued.
	ReasonStaleIssued = "STALE_ISSUED"
	// ReasonHWRegressed: an attestation found the store's activated epoch
	// below the one the manager's ledger acknowledges; the store is
	// quarantined.
	ReasonHWRegressed = "HW_REGRESSED"
	// ReasonRequestConsumed: the approved request was executed already.
	ReasonRequestConsumed = "REQUEST_CONSUMED"
	// ReasonRequestJournalFull: the consumed request journal is full.
	ReasonRequestJournalFull = "REQUEST_JOURNAL_FULL"
	// ReasonClockUncorroborated: the host's clock floor was not
	// corroborated: an attestation that would leave it unset, or a time
	// synchronisation whose corroboration was stale or disagreed.
	ReasonClockUncorroborated = "CLOCK_UNCORROBORATED"
)

// Errors of host-scoped fencing. None changes anything.
var (
	// ErrNotFencing is returned for a fencing call on a store whose active
	// enrolment is not in fencing mode (or that has none).
	ErrNotFencing = errors.New("the active enrolment is not in fencing mode")
	// ErrFencingRefused wraps a *FencingRefusal.
	ErrFencingRefused = errors.New("refused by host-scoped fencing")
	// ErrGenerationBelowMinimum is returned for a grant whose authority
	// generation is below the host's minimum.
	ErrGenerationBelowMinimum = errors.New("the authority generation is below the host's minimum")
	// ErrAwaitingEpoch is returned by Execute for an operation whose next
	// step may not start: its accepted or adopted epoch is not the epoch the
	// host has activated (a later manager term activated a newer one and has
	// not adopted the operation). Nothing is committed; the operation is not
	// failed. A re-delivery under the activated epoch adopts it.
	ErrAwaitingEpoch = errors.New("the operation is not adopted under the activated epoch")
	// ErrRequestConsumed is returned by ConsumeRequest for a request already
	// executed under the enrolment.
	ErrRequestConsumed = errors.New("the approved request was already executed under this enrolment")
	// ErrRequestJournalFull is returned by ConsumeRequest when the consumed
	// request journal is full.
	ErrRequestJournalFull = errors.New("the consumed request journal is full")
)

// FencingRefusal is a refusal by host-scoped fencing, with the reason the
// host answers (Reason* constants above).
type FencingRefusal struct {
	// Reason is the upper-case reason.
	Reason string
}

// Error implements error.
func (r *FencingRefusal) Error() string { return "host-scoped fencing: " + r.Reason }

// Unwrap makes errors.Is(err, ErrFencingRefused) hold.
func (r *FencingRefusal) Unwrap() error { return ErrFencingRefused }

// fencingRefused returns a *FencingRefusal for reason.
func fencingRefused(reason string) error { return &FencingRefusal{Reason: reason} }

// FencingReason returns the reason of a fencing refusal, or "".
func FencingReason(err error) string {
	var r *FencingRefusal
	if errors.As(err, &r) {
		return r.Reason
	}
	return ""
}

// EALPosition is a position in the manager's external authority log.
type EALPosition struct {
	// Generation is the authority generation.
	Generation uint64
	// Seq is the record's sequence number in it.
	Seq uint64
}

// less reports whether p is ordered before o.
func (p EALPosition) less(o EALPosition) bool {
	return p.Generation < o.Generation || (p.Generation == o.Generation && p.Seq < o.Seq)
}

// FencingState is the fencing state of a fencing-mode enrolment, as the
// store records it.
type FencingState struct {
	// EnrolmentID is the enrolment.
	EnrolmentID []byte
	// ProviderUID is its Provider.
	ProviderUID string
	// FenceFloor is the enrolment record's fencing floor.
	FenceFloor uint64
	// HW is the activated epoch.
	HW Epoch
	// HWGrant is the exact grant that set HW; nil for the epoch initialised
	// at enrolment.
	HWGrant []byte
	// MinGeneration is the lowest authority generation accepted; 0 until
	// the first activation.
	MinGeneration uint64
	// EALPosition is the highest authority log position accepted; nil
	// until the first activation.
	EALPosition *EALPosition
	// EALGrant is the exact grant that set EALPosition; nil exactly when it
	// is nil.
	EALGrant []byte
	// ConsumedRequests is the number of entries in the consumed request
	// journal.
	ConsumedRequests int
	// AppliedCeremonyDigest is the digest of the last ceremony record an
	// attestation or activation applied (nil when none).
	AppliedCeremonyDigest []byte
	// JumpApproval is the epoch a held jump approval lets one activation
	// raise the activated epoch to beyond the jump bound (nil when none).
	JumpApproval *Epoch
	// SiteRestored is the restored mode a site restore put the enrolment in
	// (nil when none).
	SiteRestored *SiteRestored
	// Probation reports that the host is in clock probation after a reset;
	// ProbationSources are the time sources it must be independent of.
	Probation        bool
	ProbationSources []string
	// ClockResets is the number of resets journalled.
	ClockResets int
}

// SiteRestored is an enrolment's restored mode after a site restore.
type SiteRestored struct {
	// RequestUID is the site restore's approved request.
	RequestUID string
	// Epoch is the epoch of the grant that carried the restore record; a
	// retire-if-unknown of an operation minted below it is refused.
	Epoch Epoch
}

// fencingStateOf converts a stored record.
func fencingStateOf(m *pb.FencingState) FencingState {
	st := FencingState{
		EnrolmentID:      bytes.Clone(m.GetEnrolmentId()),
		ProviderUID:      m.GetProviderUid(),
		FenceFloor:       m.GetFenceFloor(),
		HW:               Epoch{Counter: m.GetHw().GetCounter(), Holder: bytes.Clone(m.GetHw().GetHolder())},
		HWGrant:          bytes.Clone(m.GetHwGrant()),
		MinGeneration:    m.GetMinGeneration(),
		EALGrant:         bytes.Clone(m.GetEalGrant()),
		ConsumedRequests: len(m.GetConsumedRequestUids()),

		AppliedCeremonyDigest: bytes.Clone(m.GetAppliedCeremonyDigest()),
	}
	if p := m.GetEalPosition(); p != nil {
		st.EALPosition = &EALPosition{Generation: p.GetGeneration(), Seq: p.GetSeq()}
	}
	if sr := m.GetSiteRestore(); sr != nil {
		st.SiteRestored = &SiteRestored{RequestUID: sr.GetRequestUid(), Epoch: epochOf(sr.GetEpoch())}
	}
	if a := m.GetJumpApproval(); a != nil {
		e := epochOf(a.GetEpoch())
		st.JumpApproval = &e
	}
	if p := m.GetProbation(); p != nil {
		st.Probation, st.ProbationSources = true, slices.Clone(p.GetSources())
	}
	st.ClockResets = len(m.GetResets())
	return st
}

// compareEpochs orders two epochs by counter, then holder.
func compareEpochs(a, b Epoch) int {
	switch {
	case a.Counter < b.Counter:
		return -1
	case a.Counter > b.Counter:
		return 1
	}
	return bytes.Compare(a.Holder, b.Holder)
}

// epochOf converts a stored epoch.
func epochOf(e *pb.Epoch) Epoch {
	return Epoch{Counter: e.GetCounter(), Holder: bytes.Clone(e.GetHolder())}
}

// pbEpoch converts an epoch for storage.
func pbEpoch(e Epoch) *pb.Epoch { return &pb.Epoch{Counter: e.Counter, Holder: bytes.Clone(e.Holder)} }

// zeroHolder is the holder of an epoch initialised at enrolment.
func zeroHolder() []byte { return make([]byte, idLen) }

// initialFencingState is the fencing state of the fencing-mode enrolment e,
// in tx: the activated epoch is (fencing floor, all-zero holder); the minimum
// generation is the highest any earlier enrolment of the same Provider and
// installation held in this store (never lower, so a re-enrolment does not
// reopen generations a previous enrolment had retired; authority generations
// belong to one installation, so after a reinstall, whose generations start
// again at 1, nothing is carried); nothing else is set yet.
func initialFencingState(tx *journal.Tx, e Enrolment) (*pb.FencingState, error) {
	st := &pb.FencingState{EnrolmentId: bytes.Clone(e.ID), ProviderUid: e.ProviderUID, InstallId: bytes.Clone(e.InstallID),
		FenceFloor: e.FenceFloor}
	if !guard.Off(guard.ResetPinsAtEnrolment) {
		st.ResetPins, st.TimePins = pbClockPins(e.ResetPins), pbClockPins(e.TimePins)
	}
	if !guard.Off(guard.FenceFloorInit) {
		st.Hw = &pb.Epoch{Counter: e.FenceFloor, Holder: zeroHolder()}
	}
	if guard.Off(guard.MinGenerationCarried) {
		return st, nil
	}
	err := tx.ForEach(bucketFencing, nil, func(_, raw []byte) error {
		prev := &pb.FencingState{}
		if err := unmarshalRecord(raw, prev); err != nil {
			return err
		}
		sameInstall := bytes.Equal(prev.GetInstallId(), e.InstallID) || guard.Off(guard.MinGenerationSameInstall)
		if prev.GetProviderUid() == e.ProviderUID && sameInstall && prev.GetMinGeneration() > st.GetMinGeneration() {
			st.MinGeneration = prev.GetMinGeneration()
		}
		return nil
	})
	return st, err
}

// readFencing reads the fencing state of the enrolment id in tx; nil when it
// has none (an identity-mode enrolment, or a store without fencing).
func (s *Store) readFencing(tx *journal.Tx, id []byte) (*pb.FencingState, error) {
	if !s.opts.Fencing {
		return nil, nil
	}
	m := &pb.FencingState{}
	ok, err := get(tx, bucketFencing, id, m)
	if err != nil || !ok {
		return nil, err
	}
	return m, nil
}

// activeFencing reads the active enrolment and its fencing state in tx; the
// state is nil when the active enrolment is not in fencing mode, and both
// are nil when no enrolment is active.
func (s *Store) activeFencing(tx *journal.Tx) (*pb.Enrolment, *pb.FencingState, error) {
	e, err := activeEnrolment(tx)
	if err != nil || e == nil {
		return nil, nil, err
	}
	f, err := s.readFencing(tx, e.GetEnrolmentId())
	return e, f, err
}

// Fencing returns the fencing state of the active enrolment; ok is false when
// it is not in fencing mode (or none is active).
func (s *Store) Fencing(ctx context.Context) (st FencingState, ok bool, err error) {
	err = s.j.View(ctx, func(tx *journal.Tx) error {
		_, f, err := s.activeFencing(tx)
		if err != nil || f == nil {
			return err
		}
		st, ok = fencingStateOf(f), true
		return nil
	})
	if err != nil {
		return FencingState{}, false, fmt.Errorf("read fencing state: %w", err)
	}
	return st, ok, nil
}

// checkGeneration is the authority generation rule of every grant at grant
// version 3: below the host's minimum generation ErrGenerationBelowMinimum;
// above it by more than GenerationJumpBound JUMP_TOO_LARGE (once the host has
// a minimum). Neither changes anything.
func checkGeneration(f *pb.FencingState, gen uint64) error {
	return checkGenerationWith(f, gen, nil)
}

// checkGenerationWith is checkGeneration for a grant that carries the
// verified ceremony record c (nil: none): with a record whose ceremony took
// the generation margin, the jump bound is CeremonyGenerationJumpBound.
func checkGenerationWith(f *pb.FencingState, gen uint64, c *grantverify.CeremonyRecord) error {
	if gen < f.GetMinGeneration() && !guard.Off(guard.MinGeneration) {
		return ErrGenerationBelowMinimum
	}
	bound := GenerationJumpBound
	switch {
	case c == nil:
	case guard.Off(guard.CeremonyGenerationBound):
		return nil
	case !c.VerifiedCurrent:
		bound = CeremonyGenerationJumpBound
	}
	if minGen := f.GetMinGeneration(); minGen != 0 && gen > minGen && gen-minGen > bound &&
		!guard.Off(guard.GenerationJumpBound) {
		return fencingRefused(ReasonJumpTooLarge)
	}
	return nil
}

// checkGrantAgainstState applies, to a grant at grant version 3 that is not an
// activation, the generation rule (checkGeneration), the epoch rule
// (checkEpochEqualsHW) and then clock probation (CLOCK_PROBATION).
func checkGrantAgainstState(f *pb.FencingState, epoch *Epoch, gen uint64) error {
	if !guard.Off(guard.GenerationEveryGrant) {
		if err := checkGeneration(f, gen); err != nil {
			return err
		}
	}
	if err := checkEpochEqualsHW(f, epoch); err != nil {
		return err
	}
	return checkProbation(f)
}

// checkEpochEqualsHW is the epoch rule of every grant that is not an
// activation at grant version 3 (OPERATION, LEDGER_MARK,
// RETIRE_IF_UNKNOWN): the grant's epoch must be the activated one, else
// STALE_EPOCH below it and EPOCH_NOT_ACTIVATED above it. A nil epoch is
// stale.
func checkEpochEqualsHW(f *pb.FencingState, epoch *Epoch) error {
	if guard.Off(guard.FencingEpochEqualsHW) {
		return nil
	}
	if epoch == nil {
		return fencingRefused(ReasonStaleEpoch)
	}
	switch c := compareEpochs(*epoch, epochOf(f.GetHw())); {
	case c < 0:
		return fencingRefused(ReasonStaleEpoch)
	case c > 0:
		return fencingRefused(ReasonEpochNotActivated)
	}
	return nil
}

// checkActiveGrant applies checkGrantAgainstState to the active enrolment
// when it is in fencing mode; nil otherwise.
func (s *Store) checkActiveGrant(ctx context.Context, epoch *Epoch, gen uint64) error {
	if !s.opts.Fencing {
		return nil
	}
	return s.j.View(ctx, func(tx *journal.Tx) error {
		_, f, err := s.activeFencing(tx)
		if err != nil || f == nil {
			return err
		}
		return checkGrantAgainstState(f, epoch, gen)
	})
}

// AuthorityGrant is what host-scoped fencing reads from a verified version 3
// authority grant (ACTIVATE, or ATTEST at grant version 3).
type AuthorityGrant struct {
	// EnrolmentID is the grant's enrolment.
	EnrolmentID []byte
	// Epoch is the grant's epoch.
	Epoch Epoch
	// Generation is the grant's authority generation.
	Generation uint64
	// EALSeq is the grant's authority log sequence number.
	EALSeq uint64
	// Grant is the exact serialised grant, kept as evidence when it sets
	// the activated epoch or the authority log position.
	Grant []byte
	// Ceremony is the verified ceremony record the grant names (nil when
	// none): it is for the grant's Provider and authority generation.
	Ceremony *grantverify.CeremonyRecord
}

// position is the grant's authority log position.
func (g AuthorityGrant) position() EALPosition {
	return EALPosition{Generation: g.Generation, Seq: g.EALSeq}
}

// validate checks the shape of g.
func (g AuthorityGrant) validate() error {
	switch {
	case len(g.EnrolmentID) != idLen || g.Epoch.Counter == 0 || len(g.Epoch.Holder) != idLen:
		return errors.New("malformed enrolment or epoch")
	case g.Generation == 0 || g.EALSeq == 0:
		return errors.New("authority generation and log position count from 1")
	case len(g.Grant) == 0 || len(g.Grant) > maxGrantEvidenceBytes:
		return errors.New("grant evidence empty or too large")
	case g.Ceremony != nil && (g.Ceremony.Generation != g.Generation || len(g.Ceremony.Digest) != grantverify.CeremonyRecordDigestLen ||
		g.Ceremony.RequestUID == "" || len(g.Ceremony.RequestUID) > maxNameLen):
		return errors.New("a ceremony record that does not belong to the grant")
	}
	return nil
}

// activationVerdict judges the authority grant g against the fencing state
// f, in the order of the version 3 rules: the minimum generation and its
// jump, the authority log position, then the epoch (below the activated one
// STALE_EPOCH; equal, nothing to raise; above it by more than
// ActivationJumpBound JUMP_TOO_LARGE, unless a verified ceremony record or
// a held jump approval for exactly that epoch allows it). raise reports
// whether g raises the activated epoch. Nothing is changed.
func activationVerdict(f *pb.FencingState, g AuthorityGrant) (raise bool, err error) {
	if err := checkGenerationWith(f, g.Generation, g.Ceremony); err != nil {
		return false, err
	}
	if err := checkCeremonyReplay(f, g.Ceremony); err != nil {
		return false, err
	}
	if p := f.GetEalPosition(); p != nil && !guard.Off(guard.EALPosition) {
		pos := EALPosition{Generation: p.GetGeneration(), Seq: p.GetSeq()}
		if g.position().less(pos) {
			return false, fencingRefused(ReasonEALBehind)
		}
		if !ceremonyCoversPosition(g.Ceremony, pos) && !guard.Off(guard.CeremonyHostPosition) {
			return false, fencingRefused(ReasonEALBehind)
		}
	}
	hw := epochOf(f.GetHw())
	switch c := compareEpochs(g.Epoch, hw); {
	case c < 0:
		return false, fencingRefused(ReasonStaleEpoch)
	case c == 0:
		return false, nil
	}
	if g.Epoch.Counter > hw.Counter && g.Epoch.Counter-hw.Counter > ActivationJumpBound && !guard.Off(guard.ActivateJumpBound) &&
		!ceremonyEpochAllowed(g) && !jumpApproved(f, g.Epoch) {
		return false, fencingRefused(ReasonJumpTooLarge)
	}
	return true, nil
}

// ceremonyEpochAllowed reports whether the verified ceremony record of g
// allows its epoch beyond the ordinary jump bound: a restore record of the
// host's Provider lets the activated epoch land just above the record's
// counter floor, at most ActivationJumpBound above it. A generation advance
// allows no epoch jump (the other Providers' epochs did not move).
func ceremonyEpochAllowed(g AuthorityGrant) bool {
	c := g.Ceremony
	switch {
	case c == nil:
		return false
	case guard.Off(guard.CeremonyEpochBound):
		return true
	}
	return c.Kind == grantverify.CeremonyRestore && g.Epoch.Counter > c.CounterFloor &&
		g.Epoch.Counter-c.CounterFloor <= ActivationJumpBound
}

// ceremonyCoversPosition reports whether the host's authority log position
// pos is consistent with the verified ceremony record c. A position names
// the authority generation of the grant that set it and a sequence number in
// the incarnation that was then the newest; a generation advance moves the
// generation within an incarnation, so the incarnation a position lies in is
// the highest incarnation the record names (its old head's, or an
// acknowledged tail's) at or below the position's generation. Without a
// restore record, or at or above the record's generation, it is not judged
// by the record: true. Otherwise the
// position must lie at or before the old head, by sequence and generation,
// in the old head's incarnation; or at or before an acknowledged tail's
// head, or on exactly one of its keys within the generations it names, in
// that tail's incarnation. A position past them names a record the ceremony
// did not find: the host keeps its evidence and refuses (EAL_BEHIND).
//
// A position below every incarnation the record names lies in an
// incarnation an earlier ceremony closed while the host was away: this
// record cannot tell whether that ceremony found the record the position
// names, so the host refuses (EAL_BEHIND) and must be re-enrolled. A tail's
// after-sequence rule (positions at or before after_seq) applies only when
// the record at after_seq was read (after_generation set) or the tail lies
// below the old head's incarnation: a tail of a newer incarnation than the
// old head's follows no head the ceremony found, so only its exact keys
// count.
func ceremonyCoversPosition(c *grantverify.CeremonyRecord, pos EALPosition) bool {
	if c == nil || c.Kind != grantverify.CeremonyRestore || pos.Generation >= c.Generation {
		return true
	}
	if guard.Off(guard.CeremonyPositionGeneration) {
		// The mutant reads the position's generation as its incarnation.
		for _, t := range c.Tails {
			if t.Generation == pos.Generation {
				return pos.Seq <= t.AfterSeq || t.Acknowledges(pos.Seq)
			}
		}
		return pos.Generation != c.OldHeadIncarnation || pos.Seq <= c.OldHeadSeq
	}
	inc := uint64(0)
	if c.OldHeadIncarnation <= pos.Generation {
		inc = c.OldHeadIncarnation
	}
	var tail *grantverify.CeremonyTail
	for i := range c.Tails {
		if t := &c.Tails[i]; t.Generation <= pos.Generation && t.Generation >= inc {
			inc, tail = t.Generation, t
		}
	}
	if tail != nil && tail.Generation != inc {
		tail = nil
	}
	if inc == 0 {
		return guard.Off(guard.CeremonyPositionUnjudged)
	}
	if inc == c.OldHeadIncarnation && pos.Seq <= c.OldHeadSeq && pos.Generation <= c.OldHeadGeneration {
		return true
	}
	if tail == nil {
		return inc != c.OldHeadIncarnation
	}
	afterKnown := tail.AfterGeneration != 0 || tail.Generation < c.OldHeadIncarnation || guard.Off(guard.CeremonyTailAfterSeq)
	if afterKnown && pos.Seq <= tail.AfterSeq && (tail.AfterGeneration == 0 || pos.Generation <= tail.AfterGeneration) {
		return true
	}
	return tail.Acknowledges(pos.Seq) && pos.Generation <= max(tail.AfterGeneration, tail.MaxGeneration)
}

// checkCeremonyReplay refuses a ceremony record c whose request the
// enrolment has executed under another record (REQUEST_CONSUMED: a replay),
// and one that would need a new entry in a full consumed request journal
// (REQUEST_JOURNAL_FULL). The record last applied may come again (a retried
// attestation): it changes nothing.
func checkCeremonyReplay(f *pb.FencingState, c *grantverify.CeremonyRecord) error {
	if c == nil {
		return nil
	}
	consumed := slices.Contains(f.GetConsumedRequestUids(), c.RequestUID)
	switch {
	case consumed && !bytes.Equal(f.GetAppliedCeremonyDigest(), c.Digest) && !guard.Off(guard.CeremonyReplay):
		return fencingRefused(ReasonRequestConsumed)
	case !consumed && len(f.GetConsumedRequestUids()) >= MaxConsumedRequests && !guard.Off(guard.RequestJournalBound):
		return fencingRefused(ReasonRequestJournalFull)
	}
	return nil
}

// applyActivation returns the fencing state after the accepted authority
// grant g (raise from activationVerdict), and whether anything changed: the
// activated epoch and its grant when g raises it (a jump approval at or
// below the new epoch is cleared: used, or never usable), the minimum
// generation,
// and the authority log position and its grant when g's is higher.
func applyActivation(f *pb.FencingState, g AuthorityGrant, raise bool) (*pb.FencingState, bool) {
	next := cloneFencing(f)
	changed := false
	if raise {
		next.Hw, next.HwGrant = pbEpoch(g.Epoch), bytes.Clone(g.Grant)
		clearUsedJumpApproval(next, g.Epoch)
		changed = true
	}
	if g.Generation > next.GetMinGeneration() {
		next.MinGeneration = g.Generation
		changed = true
	}
	p := next.GetEalPosition()
	if p == nil || (EALPosition{Generation: p.GetGeneration(), Seq: p.GetSeq()}).less(g.position()) {
		next.EalPosition = &pb.EALPosition{Generation: g.Generation, Seq: g.EALSeq}
		if !guard.Off(guard.EALGrantKept) {
			next.EalGrant = bytes.Clone(g.Grant)
		}
		changed = true
	}
	if c := g.Ceremony; c != nil {
		if c.SiteRestore && next.GetSiteRestore().GetRequestUid() != c.RequestUID && !guard.Off(guard.SiteRestoreMode) {
			// Restored mode: the enrolment's open operations are recorded
			// OutcomeUnknown{site_restore} in the commit that sets it
			// (commitActivation).
			next.SiteRestore = &pb.SiteRestore{RequestUid: c.RequestUID, Epoch: pbEpoch(g.Epoch)}
			changed = true
		}
		if !slices.Contains(next.GetConsumedRequestUids(), c.RequestUID) && !guard.Off(guard.CeremonyConsumed) {
			next.ConsumedRequestUids = append(next.ConsumedRequestUids, c.RequestUID)
			changed = true
		}
		if !bytes.Equal(next.GetAppliedCeremonyDigest(), c.Digest) {
			next.AppliedCeremonyDigest = bytes.Clone(c.Digest)
			changed = true
		}
	}
	return next, changed
}

// cloneFencing copies a stored fencing state.
func cloneFencing(f *pb.FencingState) *pb.FencingState { return proto.CloneOf(f) }

// ReasonSiteRestore is the OutcomeUnknown reason of an operation a site
// restore found open: the store was restored with the site, so whether its
// effect happened is not known.
const ReasonSiteRestore = "site_restore"

// ReasonSiteRestored refuses a retire-if-unknown of an operation minted
// before the site restore that put the enrolment in restored mode: the
// store that would know it may have been restored to before it.
const ReasonSiteRestored = "SITE_RESTORED"

// commitActivation writes the fencing state next in tx, as commitFencing
// does; when next enters restored mode (a site restore, not marked yet),
// every operation of the enrolment that is accepted or executing and has no
// runner in this process is recorded OutcomeUnknown{site_restore} in the
// same transaction (an operation running now completes on its own
// evidence), and the mode is marked. The caller holds s.mu.
func (s *Store) commitActivation(tx *journal.Tx, next *pb.FencingState) error {
	if sr := next.GetSiteRestore(); sr != nil && !sr.GetMarked() && !guard.Off(guard.SiteRestoreMarksOps) {
		buf := &auditBuf{}
		enrolment := next.GetEnrolmentId()
		var open []*pb.OpRecord
		if err := tx.ForEach(bucketOps, enrolment, func(_, v []byte) error {
			rec := &pb.OpRecord{}
			if err := proto.Unmarshal(v, rec); err != nil {
				return fmt.Errorf("decode an operation record: %w", err)
			}
			if st := rec.GetState(); st == StateAccepted || st == StateExecuting {
				open = append(open, rec)
			}
			return nil
		}); err != nil {
			return err
		}
		for _, rec := range open {
			id := rec.GetIdentity()
			if s.running[runKey(OpRef{EnrolmentID: id.GetEnrolmentId(), OpID: id.GetOpId()})] {
				continue
			}
			rec.State, rec.Reason = StateOutcomeUnknown, ReasonSiteRestore
			if err := put(tx, bucketOps, opKey(id.GetEnrolmentId(), id.GetOpId()), rec); err != nil {
				return err
			}
			if err := buf.write(tx, AuditEvent{Event: "outcome_unknown", Ref: OpRef{EnrolmentID: id.GetEnrolmentId(), OpID: id.GetOpId()},
				VMUID: id.GetVmUid(), Kind: providerv1.OperationKind(id.GetKind()), Reason: ReasonSiteRestore,
				State: StateOutcomeUnknown}); err != nil {
				return err
			}
		}
		sr.Marked = true
	}
	return commitFencing(tx, next)
}

// checkSiteRestored refuses (SITE_RESTORED) a retire-if-unknown of an
// operation minted before the site restore that put the active enrolment in
// restored mode. The caller holds s.mu.
func (s *Store) checkSiteRestored(ctx context.Context, mint Epoch) error {
	if !s.opts.Fencing {
		return nil
	}
	return s.j.View(ctx, func(tx *journal.Tx) error {
		_, f, err := s.activeFencing(tx)
		if err != nil || f == nil {
			return err
		}
		sr := f.GetSiteRestore()
		if sr != nil && compareEpochs(mint, epochOf(sr.GetEpoch())) < 0 && !guard.Off(guard.SiteRestoreRetireRefused) {
			return fencingRefused(ReasonSiteRestored)
		}
		return nil
	})
}

// commitFencing writes the fencing state next of its enrolment in tx.
func commitFencing(tx *journal.Tx, next *pb.FencingState) error {
	return put(tx, bucketFencing, next.GetEnrolmentId(), next)
}

// ActivateRequest is what one verified activation grant asks of the store.
type ActivateRequest struct {
	// Session is the attestation session the grant names.
	Session []byte
	// Grant is the grant's fencing part.
	Grant AuthorityGrant
	// AfterOpID is the inherited list's cursor: the first page when empty,
	// else the operations after this op_id.
	AfterOpID []byte
}

// ActivateOutcome is what an activation did.
type ActivateOutcome int

const (
	// ActivateApplied: the activated epoch was raised to the grant's.
	ActivateApplied ActivateOutcome = iota + 1
	// ActivateAlreadyApplied: the grant's epoch is the activated one; the
	// authority log position and the minimum generation may have risen.
	ActivateAlreadyApplied
)

// InheritedOp is one operation of the enrolment that the activated epoch has
// not adopted: accepted under an earlier epoch, not terminal.
type InheritedOp struct {
	// View is the operation's record as the store holds it.
	View OpView
}

// ActivateResult is the outcome of an applied (or already applied)
// activation.
type ActivateResult struct {
	// Outcome is what the activation did.
	Outcome ActivateOutcome
	// State is the fencing state after the activation.
	State FencingState
	// Inherited lists the operations the activated epoch has not adopted,
	// in ascending op_id order after the request's cursor, at most
	// MaxInherited.
	Inherited []InheritedOp
	// Truncated is set when more inherited operations follow.
	Truncated bool
}

// Activate applies a verified activation grant, under the store lock, in this
// order (nothing changes on a refusal):
//
//  1. the store is lost: an error wrapping journal.ErrLost; its active
//     enrolment is not in fencing mode: ErrNotFencing; the grant names
//     another enrolment: ErrEnrolmentNotActive;
//  2. the store is not attested: ErrAttestState; the grant names another
//     session than the current one: ErrStaleAttestation;
//  3. activationVerdict: ErrGenerationBelowMinimum, or a *FencingRefusal
//     (JUMP_TOO_LARGE, EAL_BEHIND, STALE_EPOCH);
//  4. the new fencing state (applyActivation) is committed before the call
//     returns; the operations waiting on the epoch are woken.
//
// The result lists the operations of the enrolment the new epoch has not
// adopted (inherited), one page after r.AfterOpID.
func (s *Store) Activate(ctx context.Context, r ActivateRequest) (ActivateResult, error) {
	if err := r.Grant.validate(); err != nil {
		return ActivateResult{}, fmt.Errorf("activate: %w: %v", ErrAttestState, err)
	}
	if n := len(r.AfterOpID); n != 0 && n != idLen {
		return ActivateResult{}, fmt.Errorf("activate: %w: malformed cursor", ErrAttestState)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if st, lost := s.j.State(); st == journal.StateLost {
		return ActivateResult{}, fmt.Errorf("activate: %w", &journal.LostError{Reason: lost})
	}
	var f *pb.FencingState
	if err := s.j.View(ctx, func(tx *journal.Tx) error {
		e, st, err := s.activeFencing(tx)
		switch {
		case err != nil:
			return err
		case st == nil:
			return ErrNotFencing
		case !bytes.Equal(e.GetEnrolmentId(), r.Grant.EnrolmentID):
			return ErrEnrolmentNotActive
		}
		f = st
		return nil
	}); err != nil {
		return ActivateResult{}, fmt.Errorf("activate: %w", err)
	}
	if !guard.Off(guard.ActivateSession) {
		cur := s.attestation.Load()
		switch {
		case cur == nil:
			return ActivateResult{}, fmt.Errorf("activate: %w", ErrAttestState)
		case !bytes.Equal(cur.Session, r.Session):
			return ActivateResult{}, fmt.Errorf("activate: %w", ErrStaleAttestation)
		}
	}
	raise, err := activationVerdict(f, r.Grant)
	if err != nil {
		return ActivateResult{}, fmt.Errorf("activate: %w", err)
	}
	next, changed := applyActivation(f, r.Grant, raise)
	if changed && !guard.Off(guard.HWDurableBeforeAck) {
		if _, err := s.j.Update(ctx, func(tx *journal.Tx) error { return s.commitActivation(tx, next) }); err != nil {
			return ActivateResult{}, fmt.Errorf("activate: commit the fencing state: %w", err)
		}
	}
	res := ActivateResult{Outcome: ActivateAlreadyApplied, State: fencingStateOf(next)}
	if raise {
		res.Outcome = ActivateApplied
		s.wakeParked()
	}
	if err := s.j.View(ctx, func(tx *journal.Tx) error {
		var err error
		res.Inherited, res.Truncated, err = inheritedTx(tx, next, r.AfterOpID)
		return err
	}); err != nil {
		// The activation is committed; only the list could not be read. The
		// caller answers without it and the manager asks again.
		return res, fmt.Errorf("activate: %w: read the inherited operations: %w", errInheritedUnreadable, err)
	}
	return res, nil
}

// errInheritedUnreadable is wrapped by Activate when the activation was
// applied but its inherited list could not be read.
var errInheritedUnreadable = errors.New("activation applied")

// IsActivationApplied reports whether err from Activate says the activation
// was applied though its inherited list could not be read.
func IsActivationApplied(err error) bool { return errors.Is(err, errInheritedUnreadable) }

// errStopScan stops a bounded scan.
var errStopScan = errors.New("scan bound reached")

// Bounds of one page of inherited operations.
const (
	// MaxInheritedBytes bounds the encoded size of one page of inherited
	// operations together with the two grants an answer also carries
	// (hw_grant, eal_grant), so that an activation or attestation answer
	// stays well below the largest body an agent signs.
	MaxInheritedBytes = 48 << 10
	// inheritedEntryOverhead bounds the encoded size of one
	// InheritedOperation apart from its vm_uid: op_id and binding_id (16
	// bytes each), kind, attempt, state and irreversible_started with their
	// tags and lengths, and the entry's own tag and length.
	inheritedEntryOverhead = 72
)

// maxInheritedScan bounds the VM records one page scans for the operations
// they hold. Beyond it the page is truncated. A variable so that tests can
// lower it.
var maxInheritedScan = 1 << 16

// InheritedEntrySize bounds the encoded size of the inherited entry of v
// in an answer.
func InheritedEntrySize(v OpView) int { return inheritedEntryOverhead + len(v.VMUID) }

// inheritedBudget is the encoded size left for inherited entries in an
// answer that also carries f's two grants.
func inheritedBudget(f *pb.FencingState) int {
	return max(MaxInheritedBytes-len(f.GetHwGrant())-len(f.GetEalGrant()), 0)
}

// inheritedTx lists, in tx, the operations of f's enrolment the activated
// epoch has not adopted (not terminal, neither accepted nor adopted at hw),
// in op_id order after the cursor after: at most MaxInherited, and at most
// inheritedBudget bytes encoded; truncated is set when another follows.
//
// Every operation that is not terminal holds its VM (the VM record names it
// busy until its terminal transaction), so the candidates are found through
// the VM records, a scan bounded by the host's VMs and not by its operation
// history, and capped at maxInheritedScan records: beyond the cap the page
// is truncated and may miss an operation (stated in the documentation).
func inheritedTx(tx *journal.Tx, f *pb.FencingState, after []byte) (out []InheritedOp, truncated bool, err error) {
	enrolment := f.GetEnrolmentId()
	var candidates [][]byte
	scanned := 0
	err = tx.ForEach(bucketVMs, nil, func(_, raw []byte) error {
		if scanned == maxInheritedScan && !guard.Off(guard.InheritedScanCap) {
			truncated = true
			return errStopScan
		}
		scanned++
		vm := &pb.VMRecord{}
		if err := unmarshalRecord(raw, vm); err != nil {
			return err
		}
		op := vm.GetBusyOpId()
		if len(op) == idLen && sameBytes(vm.GetBusyEnrolmentId(), enrolment) && bytes.Compare(op, after) > 0 {
			candidates = append(candidates, bytes.Clone(op))
		}
		return nil
	})
	if errors.Is(err, errStopScan) {
		err = nil
	}
	if err != nil {
		return nil, false, err
	}
	slices.SortFunc(candidates, bytes.Compare)
	hw := epochOf(f.GetHw())
	budget := inheritedBudget(f)
	used := 0
	for _, op := range candidates {
		rec := &pb.OpRecord{}
		ok, err := get(tx, bucketOps, opKey(enrolment, op), rec)
		if err != nil {
			return nil, false, err
		}
		if !ok || Terminal(rec.GetState()) || runsAtEpoch(rec, hw) {
			continue
		}
		v := viewOfRecord(rec)
		size := InheritedEntrySize(v)
		if len(out) == MaxInherited || (used+size > budget && !guard.Off(guard.InheritedPageBytes)) {
			return out, true, nil
		}
		used += size
		out = append(out, InheritedOp{View: v})
	}
	return out, truncated, nil
}

// runsAtEpoch reports whether rec may start a step under the activated epoch
// hw: it was accepted or adopted at hw.
func runsAtEpoch(rec *pb.OpRecord, hw Epoch) bool {
	if a := rec.GetAcceptedEpoch(); a != nil && compareEpochs(epochOf(a), hw) == 0 {
		return true
	}
	if a := rec.GetAdoptedEpoch(); a != nil && compareEpochs(epochOf(a), hw) == 0 {
		return true
	}
	return false
}

// epochBlocksStepLocked reports whether the operation rec may not start its
// next step: its enrolment is in fencing mode and the stored record was
// neither accepted nor adopted at the activated epoch. It refreshes rec's
// adopted epoch from the stored record (an adoption by a re-delivery while
// rec ran). s.mu is held.
func (s *Store) epochBlocksStepLocked(ctx context.Context, rec *pb.OpRecord) (bool, error) {
	if !s.opts.Fencing || guard.Off(guard.StepStartEpoch) {
		return false, nil
	}
	blocked := false
	err := s.j.View(ctx, func(tx *journal.Tx) error {
		id := rec.GetIdentity()
		f, err := s.readFencing(tx, id.GetEnrolmentId())
		if err != nil || f == nil {
			return err
		}
		cur := &pb.OpRecord{}
		ok, err := get(tx, bucketOps, opKey(id.GetEnrolmentId(), id.GetOpId()), cur)
		if err != nil {
			return err
		}
		if ok && cur.GetAdoptedEpoch() != nil {
			rec.AdoptedEpoch = cur.GetAdoptedEpoch()
		}
		blocked = !runsAtEpoch(rec, epochOf(f.GetHw()))
		return nil
	})
	return blocked, err
}

// laterAdoption returns the later of two adopted epochs (nil when both are
// nil): an adoption only ever rises, so a writer holding an older copy of a
// record never lowers it.
func laterAdoption(a, b *pb.Epoch) *pb.Epoch {
	switch {
	case a == nil:
		return b
	case b == nil:
		return a
	case compareEpochs(epochOf(a), epochOf(b)) >= 0:
		return a
	}
	return b
}

// AttestFencing is the fencing part of a verified attestation grant at grant
// version 3.
type AttestFencing struct {
	// Grant is the grant's fencing part.
	Grant AuthorityGrant
	// IssuedFloor is the highest epoch counter the manager records as
	// issued for the Provider.
	IssuedFloor uint64
	// HWAcked is the activated epoch the manager's host ledger
	// acknowledges for the grant's enrolment.
	//
	// Contract: the acknowledgement is scoped to the grant's enrolment_id
	// only. A new enrolment starts at (fencing floor, all-zero holder), and
	// the manager must reset its acknowledgement on re-enrolment: an
	// acknowledgement carried over from the previous enrolment (for example
	// (floor, h) from an activation in the same term) is above the new
	// enrolment's epoch and quarantines the store (hw_regressed), which
	// only a new enrolment clears. The agent does not start the new
	// enrolment at max(floor, acknowledgement): it cannot know the
	// acknowledgement at enrolment, and it needs none, because the floor is
	// a counter the manager's lease had committed when the record was drawn,
	// so no deposed term holds an epoch at or above it.
	HWAcked Epoch
	// ClockFloor, when set, is the clock floor catch-up the attestation
	// carries: given the stored clock floor record (nil for none), the
	// record to write. It is written in the same transaction as the
	// attestation's other changes, and only when the attestation applies.
	ClockFloor ClockFloorUpdate
}

// ClockFloorUpdate computes, inside a transaction, the clock floor record to
// write from the one stored (nil when none is). An error aborts the
// transaction.
type ClockFloorUpdate func(stored []byte) ([]byte, error)

// writeClockFloor writes the record next computes in tx (see
// UpdateClockFloor for the bounds).
func writeClockFloor(tx *journal.Tx, next ClockFloorUpdate) error {
	stored, err := tx.Get(bucketMeta, keyClockFloor)
	if err != nil {
		return err
	}
	rec, err := next(stored)
	if err != nil {
		return err
	}
	if len(rec) == 0 || len(rec) > maxClockFloorBytes {
		return fmt.Errorf("clock floor record of %d bytes (1 to %d)", len(rec), maxClockFloorBytes)
	}
	return tx.Put(bucketMeta, keyClockFloor, rec)
}

// TimeSyncRequest is what one verified time synchronisation grant asks of the
// store.
type TimeSyncRequest struct {
	// EnrolmentID is the grant's enrolment.
	EnrolmentID []byte
	// Epoch is the grant's epoch.
	Epoch Epoch
	// Generation is the grant's authority generation.
	Generation uint64
	// ClockFloor, when set, is the catch-up the corroboration carries,
	// written in the transaction that checks the grant against the fencing
	// state.
	ClockFloor ClockFloorUpdate
	// ProofSources are the current pinned time sources whose verified time
	// proofs (bound to the grant's time challenge, agreeing with the wall
	// clock and the floor after the catch-up) the grant carried. One that
	// the host's clock probation does not name ends the probation, in the
	// catch-up's commit.
	ProofSources []string
}

// TimeSyncResult is what a time synchronisation did.
type TimeSyncResult struct {
	// ClockFloorWritten reports that the catch-up was committed.
	ClockFloorWritten bool
	// ProbationEnded reports that it ended the host's clock probation.
	ProbationEnded bool
}

// TimeSync applies a verified time synchronisation grant under the store
// lock: the store must be attested (else ErrAttestState); the active
// enrolment must be the grant's and in fencing mode (else
// ErrEnrolmentNotActive or ErrNotFencing); the grant's generation and epoch
// must pass the rules of every non-activation grant at grant version 3 (a
// generation below the minimum is ErrGenerationBelowMinimum; an epoch other
// than the activated one STALE_EPOCH or EPOCH_NOT_ACTIVATED). Only then is
// the catch-up, when r carries one, committed, in one transaction with
// those checks. A refusal changes nothing; a lost store returns an error
// wrapping journal.ErrLost.
func (s *Store) TimeSync(ctx context.Context, r TimeSyncRequest) (TimeSyncResult, error) {
	if len(r.EnrolmentID) != idLen {
		return TimeSyncResult{}, fmt.Errorf("time sync: %w: malformed enrolment", ErrAttestState)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if st, lost := s.j.State(); st == journal.StateLost {
		return TimeSyncResult{}, fmt.Errorf("time sync: %w", &journal.LostError{Reason: lost})
	}
	if s.attestation.Load() == nil {
		return TimeSyncResult{}, fmt.Errorf("time sync: %w", ErrAttestState)
	}
	check := func(tx *journal.Tx) error {
		e, f, err := s.activeFencing(tx)
		switch {
		case err != nil:
			return err
		case f == nil:
			return ErrNotFencing
		case !bytes.Equal(e.GetEnrolmentId(), r.EnrolmentID):
			return ErrEnrolmentNotActive
		}
		if err := checkGeneration(f, r.Generation); err != nil {
			return err
		}
		if guard.Off(guard.TimeSyncEpochFenced) {
			return nil
		}
		return checkEpochEqualsHW(f, &r.Epoch)
	}
	if r.ClockFloor == nil {
		if err := s.j.View(ctx, check); err != nil {
			return TimeSyncResult{}, fmt.Errorf("time sync: %w", err)
		}
		return TimeSyncResult{}, nil
	}
	if st, _ := s.j.State(); st != journal.StateReady {
		return TimeSyncResult{}, fmt.Errorf("time sync: %w", ErrContinuityPending)
	}
	ended := false
	if _, err := s.j.Update(ctx, func(tx *journal.Tx) error {
		if err := check(tx); err != nil {
			return err
		}
		_, f, err := s.activeFencing(tx)
		if err != nil {
			return err
		}
		if p := f.GetProbation(); p != nil && endsProbation(p, r.ProofSources, f.GetTimePins()) {
			next := cloneFencing(f)
			next.Probation = nil
			if err := commitFencing(tx, next); err != nil {
				return err
			}
			ended = true
		}
		return writeClockFloor(tx, r.ClockFloor)
	}); err != nil {
		return TimeSyncResult{}, fmt.Errorf("time sync: %w", err)
	}
	return TimeSyncResult{ClockFloorWritten: true, ProbationEnded: ended}, nil
}

// endsProbation reports whether a time proof of one of sources ends
// probation p: a source p does not name, and no pin of that name (in pins,
// the enrolment's time source pins) has a key whose digest p names (the
// same key pinned under another name is one of the reset's sources).
func endsProbation(p *pb.ClockProbation, sources []string, pins []*pb.ClockPin) bool {
	for _, s := range sources {
		if guard.Off(guard.ProbationEndsOnProof) {
			return true
		}
		if slices.Contains(p.GetSources(), s) {
			continue
		}
		if probationKeyOf(p, pins, s) && !guard.Off(guard.ProbationEndsOnProofKey) {
			continue
		}
		return true
	}
	return false
}

// probationKeyOf reports whether a pin named name in pins has a key whose
// digest probation p names, or no pin is named name (fail closed: the proof
// verified against a pin of that name).
func probationKeyOf(p *pb.ClockProbation, pins []*pb.ClockPin, name string) bool {
	found := false
	for _, pin := range pins {
		if pin.GetName() != name {
			continue
		}
		found = true
		if pinKeyIn(pin.GetKey(), p.GetSourceKeyDigests()) {
			return true
		}
	}
	return !found
}

// attestFencingVerdict judges the fencing part a of an attestation against
// f, in order: an acknowledged epoch above the activated one quarantines the
// store (hw_regressed, returned as verdict); an epoch below the issued floor
// is STALE_ISSUED; then activationVerdict. Nothing is changed.
func attestFencingVerdict(f *pb.FencingState, a AttestFencing) (verdict journal.LostReason, raise bool, err error) {
	if compareEpochs(epochOf(f.GetHw()), a.HWAcked) < 0 && !guard.Off(guard.HWAckedAtAttest) {
		return journal.LostHWRegressed, false, nil
	}
	if a.Grant.Epoch.Counter < a.IssuedFloor && !guard.Off(guard.IssuedFloor) {
		return "", false, fencingRefused(ReasonStaleIssued)
	}
	raise, err = activationVerdict(f, a.Grant)
	return "", raise, err
}

// ConsumeRequest records the approved request uid as executed under the
// active fencing-mode enrolment, under the store lock: an uid already
// recorded is ErrRequestConsumed, a full journal ErrRequestJournalFull
// (nothing changes on either). No grant kind of this build executes an
// approved request yet; the journal exists so that the first one never
// re-executes.
func (s *Store) ConsumeRequest(ctx context.Context, uid string) error {
	if uid == "" || len(uid) > maxNameLen {
		return fmt.Errorf("consume request: %w: malformed request uid", ErrInvalidRequest)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.j.Update(ctx, func(tx *journal.Tx) error {
		_, f, err := s.activeFencing(tx)
		switch {
		case err != nil:
			return err
		case f == nil:
			return ErrNotFencing
		}
		for _, u := range f.GetConsumedRequestUids() {
			if u == uid && !guard.Off(guard.ConsumedRequest) {
				return ErrRequestConsumed
			}
		}
		if len(f.GetConsumedRequestUids()) >= MaxConsumedRequests && !guard.Off(guard.RequestJournalBound) {
			return ErrRequestJournalFull
		}
		next := cloneFencing(f)
		next.ConsumedRequestUids = append(next.ConsumedRequestUids, uid)
		return commitFencing(tx, next)
	})
	if err != nil {
		return fmt.Errorf("consume request: %w", err)
	}
	return nil
}

// fencingJournalOptions returns jo with the fencing bucket, the fencing
// migration and the fencing schema added.
func fencingJournalOptions(jo journal.Options) journal.Options {
	jo.Buckets = append(jo.Buckets, bucketFencing)
	jo.Migrations = append(append([]journal.Migration(nil), jo.Migrations...), journal.FencingMigration())
	if jo.SchemaVersion < journal.SchemaFencing {
		jo.SchemaVersion = journal.SchemaFencing
	}
	if jo.ReaderMax < journal.SchemaFencing {
		jo.ReaderMax = journal.SchemaFencing
	}
	return jo
}

// adoptLocked records the activated epoch of f as the adopted epoch of the
// runnable operation at key (a re-delivery under the activated epoch with
// the same identity fields), and wakes the operations waiting on the epoch.
// s.mu is held.
func (s *Store) adoptLocked(ctx context.Context, key []byte, f *pb.FencingState) error {
	_, err := s.j.Update(ctx, func(tx *journal.Tx) error {
		rec := &pb.OpRecord{}
		ok, err := get(tx, bucketOps, key, rec)
		if err != nil || !ok || (rec.GetState() != StateAccepted && rec.GetState() != StateExecuting) {
			return err
		}
		rec.AdoptedEpoch = laterAdoption(rec.GetAdoptedEpoch(), f.GetHw())
		return put(tx, bucketOps, key, rec)
	})
	if err != nil {
		return err
	}
	s.wakeParked()
	return nil
}

// Inherited lists the operations of the active fencing-mode enrolment the
// activated epoch has not adopted, one page after the cursor after (see
// Activate); ErrNotFencing when the active enrolment is not in fencing mode.
func (s *Store) Inherited(ctx context.Context, after []byte) (ops []InheritedOp, truncated bool, err error) {
	if n := len(after); n != 0 && n != idLen {
		return nil, false, fmt.Errorf("inherited operations: %w: malformed cursor", ErrInvalidRequest)
	}
	err = s.j.View(ctx, func(tx *journal.Tx) error {
		_, f, err := s.activeFencing(tx)
		switch {
		case err != nil:
			return err
		case f == nil:
			return ErrNotFencing
		}
		ops, truncated, err = inheritedTx(tx, f, after)
		return err
	})
	if err != nil {
		return nil, false, fmt.Errorf("inherited operations: %w", err)
	}
	return ops, truncated, nil
}

// epochAllowsResume applies the step-start epoch rule to a step whose intent
// is already recorded, before its witness and its effect: under the store
// lock, ErrAwaitingEpoch when the operation was neither accepted nor adopted
// at the activated epoch.
func (s *Store) epochAllowsResume(ctx context.Context, rec *pb.OpRecord) error {
	if guard.Off(guard.StepResumeEpoch) {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	blocked, err := s.epochBlocksStepLocked(ctx, rec)
	switch {
	case err != nil:
		return err
	case blocked:
		return ErrAwaitingEpoch
	}
	return nil
}

// trimPredecessorFencing trims, in tx, the fencing state of every enrolment
// other than active (the one being activated) to what a later enrolment
// still needs from it: its enrolment, Provider, installation and minimum
// generation. The grant evidence and the consumed request journal (up to
// about 160 KiB and 1024 entries per enrolment) are dropped: a frozen or
// discarded enrolment accepts no grant and runs no operation, so nothing
// reads them again. A state that holds nothing else is left as it is.
func trimPredecessorFencing(tx *journal.Tx, active []byte) error {
	if guard.Off(guard.FencingStateTrimmed) {
		return nil
	}
	var trimmed []*pb.FencingState
	err := tx.ForEach(bucketFencing, nil, func(_, raw []byte) error {
		prev := &pb.FencingState{}
		if err := unmarshalRecord(raw, prev); err != nil {
			return err
		}
		next := &pb.FencingState{EnrolmentId: prev.GetEnrolmentId(), ProviderUid: prev.GetProviderUid(),
			InstallId: prev.GetInstallId(), MinGeneration: prev.GetMinGeneration()}
		if sameBytes(prev.GetEnrolmentId(), active) || proto.Equal(prev, next) {
			return nil
		}
		trimmed = append(trimmed, next)
		return nil
	})
	if err != nil {
		return err
	}
	for _, t := range trimmed {
		if err := commitFencing(tx, t); err != nil {
			return err
		}
	}
	return nil
}
