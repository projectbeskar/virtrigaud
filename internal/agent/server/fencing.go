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

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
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

// Host-scoped fencing at the agent's server (development builds only): a host
// whose certificate carries a fencing-mode enrolment record verifies grants
// at grant version 3 only, serves HostAuthority Activate, carries its
// fencing state in the host and challenge answers of a request that asks for
// it, and applies the fencing rules of the operation store
// (opstore.Store.Activate) to every grant.

// fencingMode reports whether this host is in fencing mode and serves the
// host authority service.
func (s *Server) fencingMode() bool {
	return s.opts.Authority != nil && answer.FencingMode(s.opts.Credentials.Load().Identity.Record)
}

// grantVersion is the one grant version this host verifies.
func (s *Server) grantVersion() uint32 {
	return answer.GrantVersionFor(s.opts.Credentials.Load().Identity.Record)
}

// authorityGrant is the fencing part of the verified version 3 authority
// grant g (verified as got), with the ceremony record it names, if any.
func authorityGrant(got *grantverify.VerifiedAuthority, g *providerv1.OperationGrant) (opstore.AuthorityGrant, error) {
	raw, err := proto.MarshalOptions{Deterministic: true}.Marshal(g)
	if err != nil {
		return opstore.AuthorityGrant{}, err
	}
	b := got.Body
	return opstore.AuthorityGrant{EnrolmentID: bytes.Clone(b.GetEnrolmentId()), Epoch: epochOf(b.GetEpoch()),
		Generation: b.GetAuthorityGeneration(), EALSeq: b.GetEalSeq(), Grant: raw, Ceremony: got.Ceremony}, nil
}

// epochOf is the store form of a grant's epoch.
func epochOf(e *providerv1.Epoch) opstore.Epoch {
	return opstore.Epoch{Counter: e.GetCounter(), Holder: bytes.Clone(e.GetHolder())}
}

// fencingEpochOf is the grant's epoch for the store when this host is in
// fencing mode, nil otherwise.
func (s *Server) fencingEpochOf(b *providerv1.GrantBody) *opstore.Epoch {
	if !s.fencingMode() {
		return nil
	}
	e := epochOf(b.GetEpoch())
	return &e
}

// fencingOutcome classifies an error of a fencing rule of the operation store
// as a REFUSED authority outcome and its reason; ok is false for any other
// error.
func fencingOutcome(err error) (providerv1.AuthorityOutcome, string, bool) {
	refused := providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_REFUSED
	if reason := opstore.FencingReason(err); reason != "" {
		return refused, reason, true
	}
	if errors.Is(err, opstore.ErrGenerationBelowMinimum) {
		return refused, answer.ReasonGrantInvalid, true
	}
	return 0, "", false
}

// clockStamp is the clock stamp of a challenge being issued: the clock
// floor's reading for a host in fencing mode, the zero stamp otherwise.
func (s *Server) clockStamp() attest.Stamp {
	if s.opts.Clock == nil || !s.fencingMode() {
		return attest.Stamp{}
	}
	st := s.opts.Clock.Stamp()
	return attest.Stamp{Raw: st.Raw, Wall: st.Wall, OK: st.OK}
}

// beginCatchUp plans the clock floor's catch-up of a corroboration bound to
// a challenge stamped at, for a grant issued at issuedAt; nil when the host
// has no corroborated floor or it cannot plan (a failed floor): such a
// corroboration corroborates nothing.
func (s *Server) beginCatchUp(at attest.Stamp, issuedAt time.Time) *clockfloor.CatchUpPlan {
	if s.opts.Clock == nil {
		return nil
	}
	plan, err := s.opts.Clock.BeginCatchUp(clockfloor.Stamp{Raw: at.Raw, Wall: at.Wall, OK: at.OK}, issuedAt)
	if err != nil {
		s.opts.Log.Info("the clock floor cannot be caught up", "error", err.Error())
		return nil
	}
	return plan
}

// TimeSync applies a time synchronisation grant (host-scoped fencing,
// development builds, a host in fencing mode; Unimplemented otherwise), in
// this order:
//
//  1. the request rules (strict path at grant version 3, this host, a
//     16-byte answer_nonce);
//  2. the grant verifies at grant version 3 as a time synchronisation grant
//     for this host, Provider, installation and the certificate's
//     enrolment, at the clock floor (else REFUSED grant_invalid);
//  3. a quarantined store is QUARANTINED, unchanged; an agent that is not
//     attested is REFUSED not_attested;
//  4. the grant's challenge nonce names an outstanding TIME challenge (else
//     REFUSED challenge_unknown or challenge_expired); only then is it
//     consumed;
//  5. the clock floor plans the catch-up against the challenge's stamp and
//     the grant's issued_at;
//  6. the store checks the grant against the fencing state under its lock
//     (opstore.Store.TimeSync: the grant's enrolment, the minimum
//     generation, the activated epoch, else REFUSED with the fencing
//     reason) and commits a fresh, agreeing catch-up in the same
//     transaction: APPLIED. A stale or disagreeing corroboration commits
//     nothing, keeps the alarm it raised, and is REFUSED
//     CLOCK_UNCORROBORATED.
//
// The answer carries no fencing state; the host's clock floor and alarms
// are in its next host or challenge answer.
func (a *authorityService) TimeSync(ctx context.Context, req *providerv1.TimeSyncRequest) (*providerv1.AuthorityResponse, error) {
	s := a.s
	if !s.fencingMode() {
		return nil, status.Error(codes.Unimplemented, "this host is not enrolled in fencing mode")
	}
	if err := s.checkAuthorityRequest(req, req.GetTargetHostId(), req.GetAnswerNonce()); err != nil {
		return nil, err
	}
	s.attestMu.Lock()
	defer s.attestMu.Unlock()
	outcome, reason := s.timeSync(ctx, req)
	digest := decodedGrantDigest(req.GetGrant())
	blob := s.signAnswer(ctx, req.GetAnswerNonce(), 0, func(h answer.Host) (proto.Message, error) {
		view, err := s.opts.Agent.HostView(ctx, 0)
		if err != nil {
			return nil, err
		}
		h.View = view
		return answer.AuthorityAnswer(answer.Authority{Host: h, GrantKind: providerv1.GrantKind_GRANT_KIND_TIME_SYNC,
			GrantDigest: digest, Outcome: outcome, Reason: reason})
	})
	s.opts.Log.V(1).Info("time synchronisation", "outcome", outcome.String(), "reason", reason)
	return &providerv1.AuthorityResponse{HostAnswer: blob}, nil
}

// timeSync decides on one time synchronisation grant (TimeSync steps 2 to
// 6).
func (s *Server) timeSync(ctx context.Context, req *providerv1.TimeSyncRequest) (providerv1.AuthorityOutcome, string) {
	refused := providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_REFUSED
	v, err := s.verifier()
	if err != nil {
		return refused, answer.ReasonGrantInvalid
	}
	clock, _ := s.grantClock()
	got, err := v.VerifyAuthority(providerv1.HostAuthority_TimeSync_FullMethodName, req, clock)
	if err != nil {
		if r, ok := grantverify.AsRefusal(err); ok {
			s.opts.Log.Info("time synchronisation grant refused", "rule", string(r.Rule))
		}
		return refused, answer.ReasonGrantInvalid
	}
	if state, _ := s.opts.Agent.TrustState(); state == providerv1.AgentState_AGENT_STATE_QUARANTINED {
		return providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_QUARANTINED, ""
	}
	if _, ok := s.opts.Authority.Attestation(); !ok {
		return refused, answer.ReasonNotAttested
	}
	b := got.Body
	nonce := b.GetSingleUseNonce()
	purpose, found := s.challenges.Find(nonce)
	switch {
	case found == attest.Unknown:
		return refused, answer.ReasonChallengeUnknown
	case found == attest.Expired:
		return refused, answer.ReasonChallengeExpired
	case purpose != providerv1.ChallengePurpose_CHALLENGE_PURPOSE_TIME && !guard.Off(guard.TimeSyncRefusesAttestChallenge):
		return refused, answer.ReasonChallengeUnknown
	}
	stamp, ok := s.challenges.Take(purpose, nonce)
	if !ok {
		return refused, answer.ReasonChallengeUnknown
	}
	plan := s.beginCatchUp(stamp, b.GetIssuedAt().AsTime())
	if plan == nil {
		return refused, opstore.ReasonClockUncorroborated
	}
	defer plan.Abort()
	r := opstore.TimeSyncRequest{EnrolmentID: bytes.Clone(b.GetEnrolmentId()), Epoch: epochOf(b.GetEpoch()),
		Generation: b.GetAuthorityGeneration()}
	if plan.Corroborated() {
		r.ClockFloor = plan.Merge
		sources, ok := s.timeProofSources(ctx, req.GetTimeProofs(), nonce, s.opts.Now(), plan.Result().Floor)
		if !ok {
			return refused, answer.ReasonGrantInvalid
		}
		r.ProofSources = sources
	}
	res, err := s.opts.Authority.TimeSync(ctx, r)
	if o, reason, ok := fencingOutcome(err); ok {
		return o, reason
	}
	switch {
	case errors.Is(err, journal.ErrLost):
		return providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_QUARANTINED, ""
	case errors.Is(err, opstore.ErrAttestState):
		return refused, answer.ReasonNotAttested
	case errors.Is(err, opstore.ErrEnrolmentNotActive), errors.Is(err, opstore.ErrNotFencing):
		return refused, answer.ReasonEnrolmentNotActive
	case err != nil:
		s.logNoAnswer(err, "the time synchronisation could not be decided")
		return refused, answer.ReasonStoreBusy
	}
	if !plan.Corroborated() {
		// A verified grant at the activated epoch whose corroboration was
		// stale or disagreed: its alarm stays, nothing else changes.
		plan.NoteAlarms()
		s.opts.Log.Info("a time synchronisation did not corroborate the clock floor",
			"corroboration", string(plan.Result().Outcome))
		return refused, opstore.ReasonClockUncorroborated
	}
	if res.ClockFloorWritten || guard.Off(guard.ClockCatchUpCommitted) {
		plan.Commit()
	}
	return providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_APPLIED, ""
}

// administration is what the agent decided on one administrative grant.
type administration struct {
	outcome providerv1.AuthorityOutcome
	reason  string
	res     opstore.AdminResult
}

// Admin applies an administrative grant (host-scoped fencing, development
// builds, a host in fencing mode; Unimplemented otherwise). A RESET grant
// (action clock_floor_reset) is decided by clockReset; any other, in this
// order:
//
//  1. the request rules (strict path at grant version 3, this host, a
//     16-byte answer_nonce);
//  2. the grant verifies at grant version 3 as an administrative grant for
//     this host, Provider, installation and the certificate's enrolment, at
//     the clock floor, with the host action record a jump approval carries
//     (else REFUSED grant_invalid);
//  3. a quarantined store is QUARANTINED, unchanged;
//  4. the store applies it under its lock (opstore.Store.Admin): another
//     store PRECONDITION_FAILED, a generation below the minimum
//     grant_invalid, JUMP_TOO_LARGE, STALE_EPOCH, REQUEST_CONSUMED or
//     REQUEST_JOURNAL_FULL refused; a quarantine quarantines the store
//     durably and is answered QUARANTINED (the host's state reason is
//     admin_quarantine); a jump approval
//     is durable and answered APPLIED, or ALREADY_APPLIED when the same
//     approval is held already.
//
// The answer carries no fencing state; the host's state after the grant
// (its jump approval, or its quarantine) is in its next host or challenge
// answer.
func (a *authorityService) Admin(ctx context.Context, req *providerv1.AdminRequest) (*providerv1.AuthorityResponse, error) {
	s := a.s
	if !s.fencingMode() {
		return nil, status.Error(codes.Unimplemented, "this host is not enrolled in fencing mode")
	}
	if err := s.checkAuthorityRequest(req, req.GetTargetHostId(), req.GetAnswerNonce()); err != nil {
		return nil, err
	}
	s.attestMu.Lock()
	defer s.attestMu.Unlock()
	d := s.admin(ctx, req)
	digest := decodedGrantDigest(req.GetGrant())
	blob := s.signAnswer(ctx, req.GetAnswerNonce(), 0, func(h answer.Host) (proto.Message, error) {
		view, err := s.opts.Agent.HostView(ctx, 0)
		if err != nil {
			return nil, err
		}
		h.View = view
		return answer.AuthorityAnswer(answer.Authority{Host: h, GrantKind: providerv1.GrantKind_GRANT_KIND_ADMIN, GrantDigest: digest,
			Outcome: d.outcome, Reason: d.reason})
	})
	s.opts.Log.Info("administrative grant", "outcome", d.outcome.String(), "reason", d.reason)
	return &providerv1.AuthorityResponse{HostAnswer: blob}, nil
}

// admin decides on one administrative grant (Admin steps 2 to 4).
func (s *Server) admin(ctx context.Context, req *providerv1.AdminRequest) administration {
	if isClockReset(req.GetGrant()) {
		return s.clockReset(ctx, req)
	}
	refused := func(reason string) administration {
		return administration{outcome: providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_REFUSED, reason: reason}
	}
	quarantined := administration{outcome: providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_QUARANTINED}
	v, err := s.verifier()
	if err != nil {
		return refused(answer.ReasonGrantInvalid)
	}
	clock, _ := s.grantClock()
	got, err := v.VerifyAuthority(providerv1.HostAuthority_Admin_FullMethodName, req, clock)
	if err != nil || got.Admin == nil {
		if r, ok := grantverify.AsRefusal(err); ok {
			s.opts.Log.Info("administrative grant refused", "rule", string(r.Rule))
		}
		return refused(answer.ReasonGrantInvalid)
	}
	if state, _ := s.opts.Agent.TrustState(); state == providerv1.AgentState_AGENT_STATE_QUARANTINED {
		return quarantined
	}
	b := got.Body
	res, err := s.opts.Authority.Admin(ctx, opstore.AdminRequest{EnrolmentID: bytes.Clone(b.GetEnrolmentId()), Epoch: epochOf(b.GetEpoch()),
		Generation: b.GetAuthorityGeneration(), Action: got.Admin.Action, RequestUID: got.Admin.RequestUID,
		StoreID: bytes.Clone(got.Admin.StoreID)})
	if o, reason, ok := fencingOutcome(err); ok {
		return administration{outcome: o, reason: reason}
	}
	switch {
	case errors.Is(err, journal.ErrLost):
		return quarantined
	case errors.Is(err, opstore.ErrEnrolmentNotActive), errors.Is(err, opstore.ErrNotFencing):
		return refused(answer.ReasonEnrolmentNotActive)
	case err != nil:
		s.logNoAnswer(err, "the administrative grant could not be decided")
		return refused(answer.ReasonStoreBusy)
	case res.Quarantined != "":
		s.opts.Log.Error(nil, "an approved recovery request quarantined the store", "request", got.Admin.RequestUID)
		return administration{outcome: providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_QUARANTINED, res: res}
	case res.Outcome == opstore.AdminAlreadyApplied:
		return administration{outcome: providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_ALREADY_APPLIED, res: res}
	}
	return administration{outcome: providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_APPLIED, res: res}
}

// activation is what the agent decided on one activation grant.
type activation struct {
	outcome providerv1.AuthorityOutcome
	reason  string
	res     opstore.ActivateResult
}

// Activate applies an activation grant (host-scoped fencing, development
// builds, a host in fencing mode; Unimplemented otherwise), in this order:
//
//  1. the request rules (strict path at grant version 3, this host, a
//     16-byte answer_nonce, an after_op_id of 0 or 16 bytes);
//  2. the grant verifies at grant version 3 as an activation grant for this
//     host, Provider, installation and the certificate's enrolment, at the
//     clock floor (else REFUSED grant_invalid);
//  3. a quarantined store is QUARANTINED, unchanged;
//  4. the store applies it under its lock (opstore.Store.Activate): another
//     session REFUSED stale_attestation, none REFUSED not_attested; a
//     generation below the minimum REFUSED grant_invalid; JUMP_TOO_LARGE,
//     EAL_BEHIND, STALE_EPOCH or, for a ceremony record, REQUEST_CONSUMED or
//     REQUEST_JOURNAL_FULL refused; otherwise the new fencing state is
//     durable and the answer is APPLIED (the epoch was raised) or
//     ALREADY_APPLIED.
//
// A ceremony record beside the grant (authority_record) is verified with it
// in step 2 and judged against the fencing state in step 4.
//
// The answer carries the fencing state after the grant (hw, hw_grant,
// min_generation, eal_position, eal_grant), the inherited operations of the
// page after after_op_id, and after_op_id echoed.
func (a *authorityService) Activate(ctx context.Context, req *providerv1.ActivateRequest) (*providerv1.AuthorityResponse, error) {
	s := a.s
	if !s.fencingMode() {
		return nil, status.Error(codes.Unimplemented, "this host is not enrolled in fencing mode")
	}
	if err := s.checkAuthorityRequest(req, req.GetTargetHostId(), req.GetAnswerNonce()); err != nil {
		return nil, err
	}
	s.attestMu.Lock()
	defer s.attestMu.Unlock()
	d := s.activate(ctx, req)
	digest := decodedGrantDigest(req.GetGrant())
	blob := s.signAnswer(ctx, req.GetAnswerNonce(), 0, func(h answer.Host) (proto.Message, error) {
		view, err := s.opts.Agent.HostView(ctx, 0)
		if err != nil {
			return nil, err
		}
		h.View = view
		au := answer.Authority{Host: h, GrantKind: providerv1.GrantKind_GRANT_KIND_ACTIVATE, GrantDigest: digest,
			Outcome: d.outcome, Reason: d.reason, AfterOpID: bytes.Clone(req.GetAfterOpId()), Fencing: view.Fencing}
		if d.res.Outcome != 0 {
			st := d.res.State
			au.Fencing, au.Inherited, au.Truncated = &st, d.res.Inherited, d.res.Truncated
		}
		return answer.AuthorityAnswer(au)
	})
	s.opts.Log.Info("activation", "outcome", d.outcome.String(), "reason", d.reason)
	return &providerv1.AuthorityResponse{HostAnswer: blob}, nil
}

// activate decides on one activation grant (Activate steps 2 to 4).
func (s *Server) activate(ctx context.Context, req *providerv1.ActivateRequest) activation {
	refused := func(reason string) activation {
		return activation{outcome: providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_REFUSED, reason: reason}
	}
	v, err := s.verifier()
	if err != nil {
		return refused(answer.ReasonGrantInvalid)
	}
	clock, _ := s.grantClock()
	got, err := v.VerifyAuthority(providerv1.HostAuthority_Activate_FullMethodName, req, clock)
	if err != nil {
		if r, ok := grantverify.AsRefusal(err); ok {
			s.opts.Log.Info("activation grant refused", "rule", string(r.Rule))
		}
		return refused(answer.ReasonGrantInvalid)
	}
	if state, _ := s.opts.Agent.TrustState(); state == providerv1.AgentState_AGENT_STATE_QUARANTINED {
		return activation{outcome: providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_QUARANTINED}
	}
	g, err := authorityGrant(got, req.GetGrant())
	if err != nil {
		return refused(answer.ReasonGrantInvalid)
	}
	res, err := s.opts.Authority.Activate(ctx, opstore.ActivateRequest{Session: bytes.Clone(got.Body.GetAttestationId()), Grant: g,
		AfterOpID: bytes.Clone(req.GetAfterOpId())})
	if o, reason, ok := fencingOutcome(err); ok {
		return activation{outcome: o, reason: reason}
	}
	switch {
	case opstore.IsActivationApplied(err):
		// Applied and durable; only the inherited list could not be read:
		// the answer carries none, and the manager asks again.
		s.logNoAnswer(err, "the inherited operations could not be listed")
		res.Inherited, res.Truncated = nil, true
	case errors.Is(err, journal.ErrLost):
		return activation{outcome: providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_QUARANTINED}
	case errors.Is(err, opstore.ErrStaleAttestation):
		return refused(answer.ReasonStaleAttestation)
	case errors.Is(err, opstore.ErrAttestState):
		return refused(answer.ReasonNotAttested)
	case errors.Is(err, opstore.ErrEnrolmentNotActive), errors.Is(err, opstore.ErrNotFencing):
		return refused(answer.ReasonEnrolmentNotActive)
	case err != nil:
		s.logNoAnswer(err, "the activation could not be decided")
		return refused(answer.ReasonStoreBusy)
	}
	out := activation{outcome: providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_ALREADY_APPLIED, res: res}
	if res.Outcome == opstore.ActivateApplied {
		out.outcome = providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_APPLIED
	}
	return out
}
