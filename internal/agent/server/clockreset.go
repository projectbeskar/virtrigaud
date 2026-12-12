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

package server

import (
	"bytes"
	"context"
	"errors"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/projectbeskar/virtrigaud/internal/agent/answer"
	"github.com/projectbeskar/virtrigaud/internal/agent/attest"
	"github.com/projectbeskar/virtrigaud/internal/agent/clockfloor"
	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	"github.com/projectbeskar/virtrigaud/internal/operation/grantverify"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// The clock-floor reset at the agent's server (host-scoped fencing,
// development builds): a host in fencing mode answers a RESET challenge
// with its clock floor (in the signed fencing state), and applies a RESET
// grant delivered by HostAuthority Admin (action clock_floor_reset) after
// the checks clockReset lists. The reset puts the host in clock probation;
// a time synchronisation carrying a time proof from a pinned source other
// than the reset's ends it (timeProofSources).

// isClockReset reports whether g's body names the clock-floor reset action.
// It is read before the grant is verified, only to route it to the reset's
// own verification (VerifyReset), which checks everything again.
func isClockReset(g *providerv1.OperationGrant) bool {
	b := &providerv1.GrantBody{}
	return g != nil && proto.Unmarshal(g.GetBody(), b) == nil && b.GetAction() == grantverify.AdminActionClockFloorReset
}

// clockReset decides on one RESET grant (Admin, action clock_floor_reset),
// in this order (nothing changes on a refusal):
//
//  1. the grant and its reset record verify against this host's
//     enrolment, its grant anchors and the reset issuer pins its enrolment
//     took (grantverify.VerifyReset; else REFUSED grant_invalid);
//  2. a reset record the enrolment applied before is ALREADY_APPLIED,
//     whatever the floor is now;
//  3. a quarantined store is QUARANTINED;
//  4. the reset leaf covers the host's effective floor and lies after the
//     reset floor (else REFUSED grant_invalid); the floor lies ahead of the
//     wall clock by more than the corroboration bound (else REFUSED
//     PRECONDITION_FAILED: nothing to reset); the reset floor lies within the bound below the
//     wall clock (else REFUSED grant_invalid);
//  5. the grant names an outstanding RESET challenge (else REFUSED
//     challenge_unknown or challenge_expired), which is used, and its
//     precondition floor is the floor the host reported with it (else
//     REFUSED PRECONDITION_FAILED);
//  6. the store applies it with the reset clock floor in one commit
//     (opstore.Store.ClockReset: the generation bump, the log position, the
//     replay journal, an independent time pin; else REFUSED with the
//     fencing reason, or grant_invalid): APPLIED, and the host is in clock
//     probation.
func (s *Server) clockReset(ctx context.Context, req *providerv1.AdminRequest) administration {
	refused := func(reason string) administration {
		return administration{outcome: providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_REFUSED, reason: reason}
	}
	quarantined := administration{outcome: providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_QUARANTINED}
	if s.opts.Clock == nil {
		return refused(answer.ReasonGrantInvalid)
	}
	resetPins, _, ok, err := s.opts.Authority.ClockPins(ctx)
	if err != nil || !ok {
		return refused(answer.ReasonEnrolmentNotActive)
	}
	c := s.opts.Credentials.Load()
	wall := s.opts.Now()
	v, err := grantverify.VerifyReset(req, grantverify.ResetVerifyConfig{InstallID: c.Identity.Record.InstallID,
		ProviderUID: c.Identity.Record.ProviderUID, HostID: c.Identity.HostID(), EnrolmentID: c.Identity.Record.EnrolmentID,
		Anchors: c.Trust.GrantAnchors, ResetPins: resetPins, Wall: wall})
	if err != nil {
		if r, ok := grantverify.AsRefusal(err); ok {
			s.opts.Log.Info("clock-floor reset grant refused", "rule", string(r.Rule))
		}
		return refused(answer.ReasonGrantInvalid)
	}
	if applied, err := s.opts.Authority.ClockResetApplied(ctx, v.RecordDigest); err == nil && applied {
		return administration{outcome: providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_ALREADY_APPLIED}
	}
	if state, _ := s.opts.Agent.TrustState(); state == providerv1.AgentState_AGENT_STATE_QUARANTINED {
		return quarantined
	}
	cs := s.opts.Clock.Status()
	floor := cs.Floor
	if cs.State != clockfloor.StateOK && cs.State != clockfloor.StateClockFloorAhead {
		return refused(answer.ReasonGrantInvalid)
	}
	if r := grantverify.CheckResetWindow(v, floor); r != nil {
		s.opts.Log.Info("clock-floor reset grant refused", "rule", string(r.Rule))
		return refused(answer.ReasonGrantInvalid)
	}
	const eps = clockfloor.CorroborationEpsilon
	if !floor.After(wall.Add(eps)) && !guard.Off(guard.ResetFloorAhead) {
		// Nothing to reset: a floor ahead by less only refuses certificates
		// near their expiry, and is waited out.
		return refused(opstore.ReasonPreconditionFailed)
	}
	if (v.ResetFloor.After(wall) || v.ResetFloor.Before(wall.Add(-eps))) && !guard.Off(guard.ResetFloorNearWall) {
		s.opts.Log.Info("clock-floor reset grant refused: the reset floor disagrees with the wall clock")
		return refused(answer.ReasonGrantInvalid)
	}
	stamp, reason := s.takeResetChallenge(v.ChallengeNonce, v.PreconditionFloor)
	if reason != "" {
		return refused(reason)
	}
	if !v.PreconditionFloor.Equal(stamp.Floor) && !guard.Off(guard.ResetPreconditionFloor) {
		return refused(opstore.ReasonPreconditionFailed)
	}
	plan, err := s.opts.Clock.BeginReset(v.ResetFloor)
	if err != nil {
		s.opts.Log.Info("the clock floor cannot be reset", "error", err.Error())
		return refused(answer.ReasonStoreBusy)
	}
	defer plan.Abort()
	b := v.Body
	res, err := s.opts.Authority.ClockReset(ctx, opstore.ClockResetRequest{EnrolmentID: bytes.Clone(b.GetEnrolmentId()),
		Epoch: epochOf(b.GetEpoch()), Generation: v.Generation, GenerationFloor: v.GenerationFloor, EALSeq: v.EALSeq,
		RequestUID: v.RequestUID, RecordDigest: v.RecordDigest, CustodySources: v.CustodySources,
		CustodyKeyDigests: v.CustodyKeyDigests, Wall: wall,
		FloorBefore: floor, ResetFloor: v.ResetFloor, ClockFloor: plan.Merge})
	if o, reason, ok := fencingOutcome(err); ok {
		return administration{outcome: o, reason: reason}
	}
	switch {
	case errors.Is(err, journal.ErrLost):
		return quarantined
	case errors.Is(err, opstore.ErrNoResetPins), errors.Is(err, opstore.ErrNoIndependentTimePin):
		s.opts.Log.Info("clock-floor reset refused", "error", err.Error())
		return refused(answer.ReasonGrantInvalid)
	case errors.Is(err, opstore.ErrEnrolmentNotActive), errors.Is(err, opstore.ErrNotFencing):
		return refused(answer.ReasonEnrolmentNotActive)
	case err != nil:
		s.logNoAnswer(err, "the clock-floor reset could not be decided")
		return refused(answer.ReasonStoreBusy)
	case res.Outcome == opstore.ClockResetAlreadyApplied:
		return administration{outcome: providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_ALREADY_APPLIED}
	}
	plan.Commit()
	s.opts.Log.Info("the clock floor was reset by an approved request; the host is in clock probation",
		"request", v.RequestUID, "generation", v.Generation)
	return administration{outcome: providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_APPLIED}
}

// takeResetChallenge uses the outstanding RESET challenge nonce and returns
// its stamp, or the refusal reason when there is none.
func (s *Server) takeResetChallenge(nonce []byte, precondition time.Time) (attest.Stamp, string) {
	if guard.Off(guard.ResetChallengeFresh) {
		// The mutant takes the grant's word for the challenge.
		if st, ok := s.challenges.Take(providerv1.ChallengePurpose_CHALLENGE_PURPOSE_RESET, nonce); ok {
			return st, ""
		}
		return attest.Stamp{Floor: precondition}, ""
	}
	purpose, found := s.challenges.Find(nonce)
	switch {
	case found == attest.Unknown || purpose != providerv1.ChallengePurpose_CHALLENGE_PURPOSE_RESET:
		return attest.Stamp{}, answer.ReasonChallengeUnknown
	case found == attest.Expired:
		return attest.Stamp{}, answer.ReasonChallengeExpired
	}
	st, ok := s.challenges.Take(purpose, nonce)
	if !ok {
		return attest.Stamp{}, answer.ReasonChallengeUnknown
	}
	return st, ""
}

// timeProofSources verifies the time proofs a time synchronisation carries
// for the time challenge nonce against the enrolment's time source pins at
// the wall clock wall, each agreeing with the wall clock and with floor
// (the clock floor after the catch-up) within the corroboration bound plus
// its radius, and returns the sources of those that verify and agree. More
// than grantverify.MaxTimeProofs is ok false.
func (s *Server) timeProofSources(ctx context.Context, proofs []*providerv1.TimeProof, nonce []byte, wall, floor time.Time) ([]string, bool) {
	if len(proofs) == 0 {
		return nil, true
	}
	if len(proofs) > grantverify.MaxTimeProofs {
		return nil, false
	}
	_, timePins, ok, err := s.opts.Authority.ClockPins(ctx)
	if err != nil || !ok {
		return nil, true
	}
	var out []string
	for _, p := range proofs {
		v, r := grantverify.VerifyTimeProof(p, timePins, nonce, wall)
		if r != nil {
			s.opts.Log.Info("a time proof was refused", "rule", string(r.Rule))
			continue
		}
		bound := clockfloor.CorroborationEpsilon + v.Radius
		if (absDuration(v.Midpoint.Sub(wall)) > bound || absDuration(v.Midpoint.Sub(floor)) > bound) && !guard.Off(guard.TimeProofAgrees) {
			s.opts.Log.Info("a time proof disagrees with the host's clocks", "source", v.Source)
			continue
		}
		out = append(out, v.Source)
	}
	return out, true
}

// absDuration is the absolute value of d.
func absDuration(d time.Duration) time.Duration {
	if d < 0 {
		return -d
	}
	return d
}
