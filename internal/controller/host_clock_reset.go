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

package controller

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/fencing"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
	"github.com/projectbeskar/virtrigaud/internal/operation"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// The host side of the clock-floor reset (development builds with the
// fencing authority): the reset executor (fencing.ResetExecutor) asks a
// host for a RESET challenge and has a RESET grant delivered to it. The
// challenge's signed answer gives the host's clock floor, activated epoch
// and wall clock; the RESET grant is minted by the reset custody
// (operation.MintResetGrant, the pinned reset issuer) from the stored reset
// record alone and relayed by the Provider; the host's signed answer is
// verified before it counts.

// HostResets implements fencing.ResetHosts.
type HostResets struct {
	// Answers is the host attestation driver: its host trust verifies the
	// hosts' signed answers. Required.
	Answers *HostAnswers
	// Reader reads Provider objects (uncached). Required.
	Reader client.Reader
	// Providers resolves a Provider's client. Required.
	Providers ProviderResolver
	// Signer is the reset custody. Required.
	Signer operation.ResetSigner
}

var _ fencing.ResetHosts = (*HostResets)(nil)

// resetReasonGrantInvalid is the host's reason for a grant that does not
// verify.
const resetReasonGrantInvalid = "grant_invalid"

// Host refusal reasons a RESET grant meets again whenever it is sent: the
// request is left out.
var finalResetRefusals = map[string]bool{
	resetReasonGrantInvalid: true, "PRECONDITION_FAILED": true, "REQUEST_CONSUMED": true,
	"REQUEST_JOURNAL_FULL": true, "JUMP_TOO_LARGE": true, hostidentity.AuthorityReasonEnrolmentNotActive: true,
}

// Host refusal reasons that say the record's challenge is gone (or the host
// activated another epoch since it): the request is recorded again.
var goneResetRefusals = map[string]bool{
	hostidentity.AuthorityReasonChallengeUnknown: true, hostidentity.AuthorityReasonChallengeExpired: true, "STALE_EPOCH": true,
}

// target resolves Provider p and its client and the trust of host.
func (r *HostResets) target(ctx context.Context, p fencing.ProviderRef, host string) (*infravirtrigaudiov1beta1.Provider,
	contracts.Provider, HostTrust, error) {
	if r.Answers == nil || r.Answers.Trust == nil || r.Reader == nil || r.Providers == nil {
		return nil, nil, HostTrust{}, errors.New("the host side of the clock-floor reset is not configured")
	}
	prov := &infravirtrigaudiov1beta1.Provider{}
	if err := r.Reader.Get(ctx, client.ObjectKey{Namespace: p.Namespace, Name: p.Name}, prov); err != nil {
		return nil, nil, HostTrust{}, fmt.Errorf("read Provider %s/%s: %w", p.Namespace, p.Name, err)
	}
	if string(prov.UID) != p.UID {
		return nil, nil, HostTrust{}, fmt.Errorf("Provider %s/%s is not the one the request names (uid %s)", p.Namespace, p.Name, p.UID)
	}
	inst, err := r.Providers.GetProvider(ctx, prov)
	if err != nil {
		return nil, nil, HostTrust{}, fmt.Errorf("reach Provider %s/%s: %w", p.Namespace, p.Name, err)
	}
	t, err := r.Answers.Trust.HostTrust(ctx, prov, host)
	if err != nil {
		return nil, nil, HostTrust{}, fmt.Errorf("the trust of host %s: %w", host, err)
	}
	if !t.FencingMode {
		return nil, nil, HostTrust{}, fmt.Errorf("host %s is not enrolled in fencing mode", host)
	}
	return prov, inst, t, nil
}

// ResetTarget implements fencing.ResetHosts: a RESET challenge asking for
// the fencing state, its signed answer verified (signature, host, enrolment,
// answer nonce, purpose and fencing version) before anything it reports is
// used, the digest of the last ceremony record the host applied included.
func (r *HostResets) ResetTarget(ctx context.Context, p fencing.ProviderRef, host string) (fencing.ResetTarget, error) {
	prov, inst, t, err := r.target(ctx, p, host)
	if err != nil {
		return fencing.ResetTarget{}, err
	}
	auth, ok := inst.(contracts.HostAuthorityCaller)
	if !ok {
		return fencing.ResetTarget{}, errors.New("the Provider client cannot call the host authority service")
	}
	q := contracts.ChallengeQuery{HostID: host, Purpose: providerv1.ChallengePurpose_CHALLENGE_PURPOSE_RESET,
		FencingVersion: hostFencingStateVersion}
	read, err := auth.Challenge(ctx, q)
	if read.Answer == nil {
		return fencing.ResetTarget{}, fmt.Errorf("no signed RESET challenge from the host: %s", errString(err))
	}
	exp := t.expectation(prov, host, hostidentity.BodyTypeChallengeAnswer, read.Nonce, r.Answers.now())
	exp.ChallengePurpose, exp.FencingVersion = q.Purpose, q.FencingVersion
	v, err := hostidentity.VerifyAnswer(blobOf(read.Answer), exp)
	if err != nil {
		return fencing.ResetTarget{}, fmt.Errorf("the host's RESET challenge did not verify: %w", err)
	}
	ch := v.Challenge
	if reason := ch.GetNotIssuedReason(); reason != "" {
		return fencing.ResetTarget{}, fmt.Errorf("the host issued no RESET challenge (%s)", reason)
	}
	fs := ch.GetFencing()
	if fs.GetClockFloor() == nil || fs.GetClockFloor().CheckValid() != nil || fs.GetHw() == nil {
		return fencing.ResetTarget{}, errors.New("the host's RESET challenge carries no clock floor or activated epoch")
	}
	at := ch.GetContext().GetAgentTime()
	if at == nil || at.CheckValid() != nil {
		return fencing.ResetTarget{}, errors.New("the host's RESET challenge carries no wall clock")
	}
	return fencing.ResetTarget{HostID: host, EnrolmentID: hex.EncodeToString(ch.GetContext().GetEnrolmentId()),
		ChallengeNonce: bytes.Clone(ch.GetChallengeNonce()), ClockFloor: fs.GetClockFloor().AsTime(),
		Activated: operation.Epoch{Counter: fs.GetHw().GetCounter(), Holder: bytes.Clone(fs.GetHw().GetHolder())},
		HostWall:  at.AsTime(), AppliedCeremonyDigest: bytes.Clone(fs.GetAppliedCeremonyDigest())}, nil
}

// Reset implements fencing.ResetHosts: the reset custody mints the RESET
// grant of o's stored record (its policy refusing is final), the Provider
// relays it with the record, and the host's signed answer is verified and
// judged.
func (r *HostResets) Reset(ctx context.Context, p fencing.ProviderRef, host string, o fencing.ResetOrder) (fencing.ResetOutcome, error) {
	if r.Signer == nil {
		return fencing.ResetOutcome{}, errors.New("no reset custody is configured")
	}
	prov, inst, t, err := r.target(ctx, p, host)
	if err != nil {
		return fencing.ResetOutcome{}, err
	}
	g, err := operation.MintResetGrant(ctx, r.Signer, operation.ResetMintRequest{Record: o.Record, TargetNamespace: o.TargetNamespace,
		Epoch: o.Epoch, HostWall: o.HostWall, CustodyTime: o.CustodyTime})
	if errors.Is(err, operation.ErrResetPolicy) {
		return fencing.ResetOutcome{Final: true, Reason: err.Error()}, nil
	}
	if err != nil {
		return fencing.ResetOutcome{}, err
	}
	rs, ok := inst.(contracts.HostResetter)
	if !ok {
		return fencing.ResetOutcome{}, errors.New("the Provider client cannot relay a RESET grant")
	}
	ar, err := rs.ResetClock(ctx, contracts.ResetClockOrder{HostID: host, Grant: g, Record: o.Record})
	if ar.Answer == nil {
		return fencing.ResetOutcome{}, fmt.Errorf("no signed answer to the RESET grant: %s", errString(err))
	}
	exp := t.expectation(prov, host, hostidentity.BodyTypeAuthorityAnswer, ar.Nonce, r.Answers.now())
	exp.GrantKind, exp.GrantDigest = providerv1.GrantKind_GRANT_KIND_ADMIN, ar.GrantDigest
	va, err := hostidentity.VerifyAnswer(blobOf(ar.Answer), exp)
	if err != nil {
		return fencing.ResetOutcome{}, fmt.Errorf("the answer to the RESET grant did not verify: %w", err)
	}
	return judgeResetAnswer(va.Authority), nil
}

// judgeResetAnswer maps a host's verified answer to a RESET grant.
func judgeResetAnswer(a *providerv1.AuthorityAnswer) fencing.ResetOutcome {
	reason := a.GetOutcomeReason()
	switch {
	case a.GetOutcome() == providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_APPLIED,
		a.GetOutcome() == providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_ALREADY_APPLIED:
		return fencing.ResetOutcome{Applied: true, Reason: a.GetOutcome().String()}
	case a.GetOutcome() == providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_QUARANTINED:
		return fencing.ResetOutcome{Final: true, Reason: "the host's store is quarantined"}
	case goneResetRefusals[reason]:
		return fencing.ResetOutcome{ChallengeGone: true, Reason: reason}
	case finalResetRefusals[reason]:
		return fencing.ResetOutcome{Final: true, Reason: reason}
	}
	return fencing.ResetOutcome{Reason: fmt.Sprintf("%s (%s)", a.GetOutcome(), reason)}
}

// TimeProver is an authenticated time source the time synchronisation of a
// host in clock probation asks for a time proof (fencing.DevTimeSource in a
// development install).
type TimeProver interface {
	// Name names the source as hosts pin it.
	Name() string
	// Prove signs a time proof for the host's time challenge nonce.
	Prove(ctx context.Context, nonce []byte) (*providerv1.TimeProof, error)
}

// maxTimeProofs bounds the time proofs one time synchronisation carries
// (grantverify.MaxTimeProofs).
const maxTimeProofs = 4

// timeProofs asks every time prover for a proof of the challenge nonce, at
// most maxTimeProofs, within a bounded time; a prover that fails is
// skipped.
func (h *HostAnswers) timeProofs(ctx context.Context, nonce []byte) []*providerv1.TimeProof {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var out []*providerv1.TimeProof
	for _, p := range h.TimeProvers {
		if len(out) == maxTimeProofs {
			break
		}
		proof, err := p.Prove(ctx, nonce)
		if err != nil {
			continue
		}
		out = append(out, proof)
	}
	return out
}
