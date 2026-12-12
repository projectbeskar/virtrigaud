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

package operation

import (
	"context"
	"errors"
	"fmt"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/projectbeskar/virtrigaud/internal/operation/grantverify"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// The RESET grant of a clock-floor reset (host-scoped fencing, development
// builds): minted by the reset custody, a principal separate from the
// authority, only for a reset record that exists in the host's Provider's
// authority log. Everything the grant shares with the record is taken from
// the stored record itself (MintResetGrant decodes it), so the grant can
// name nothing the authority did not record.

// ResetEpsilon is the agreement bound of the reset custody's policy and of
// the host's checks: the host's clock corroboration bound.
const ResetEpsilon = 5 * time.Minute

// ResetSigner is the reset custody: it signs RESET grants with a fresh leaf
// under the pinned reset issuer. Implementations never log, return or put
// in an error any key material.
type ResetSigner interface {
	// SignReset signs body, the exact serialised GrantBody, with a fresh
	// leaf valid exactly over [notBefore, notAfter] (which may lie in the
	// future), issued by the reset issuer; the chain is leaf, issuer.
	SignReset(ctx context.Context, body []byte, notBefore, notAfter time.Time) (Signature, error)
	// IssuerPin is the SHA-256 digest of the reset issuer's public key, the
	// value a host pins (grantverify.SPKIDigest).
	IssuerPin() []byte
}

// ResetMintRequest is what MintResetGrant takes besides the stored record.
type ResetMintRequest struct {
	// Record is the exact stored SignedBlob of the reset record.
	Record []byte
	// TargetNamespace is the Provider's namespace.
	TargetNamespace string
	// Epoch is the epoch the host has activated, as its RESET challenge
	// answer reported it.
	Epoch Epoch
	// HostWall is the host's wall clock as its RESET challenge answer
	// reported it.
	HostWall time.Time
	// CustodyTime is the custody's authenticated time now.
	CustodyTime time.Time
}

// ErrResetPolicy is wrapped by MintResetGrant when the reset custody's
// policy refuses: the host's floor is not ahead of the custody's time by
// more than two ResetEpsilon (an error that small only refuses certificates
// near their expiry; it is waited out), or the host's wall clock does not
// agree with the custody's time within ResetEpsilon.
var ErrResetPolicy = errors.New("the reset custody's policy refuses the reset")

// ResetWindow is the reset leaf's validity window for a host whose
// reported floor is floor, at custody time custody: floor ± min(1 h,
// (floor - custody) / 2). It lies after custody (and so after a reset floor
// taken at or before it) and is at most two hours wide.
func ResetWindow(floor, custody time.Time) (notBefore, notAfter time.Time) {
	half := min(time.Hour, floor.Sub(custody)/2)
	return floor.Add(-half), floor.Add(half)
}

// MintResetGrant builds the RESET grant of the stored reset record
// r.Record: a GRANT_KIND_ADMIN GrantBody at FencingGrantVersion with action
// grantverify.AdminActionClockFloorReset whose host, enrolment, generation,
// request, spec digest, challenge nonce (single_use_nonce), precondition
// floor, reset floor and authority log position (eal_seq) are the record's,
// naming the record's body digest (ceremony_record_digest). The custody's
// policy is applied first (ErrResetPolicy). The body is checked with
// grantverify.CheckResetBody and signed by rs with a leaf over ResetWindow.
// A release build refuses it; a nil signer is refused with ErrNoSigner.
func MintResetGrant(ctx context.Context, rs ResetSigner, r ResetMintRequest) (*providerv1.OperationGrant, error) {
	const what = "mint clock-floor reset grant"
	if rs == nil {
		return nil, fmt.Errorf("%s: %w", what, ErrNoSigner)
	}
	version, err := authorityGrantVersion(FencingGrantVersion, what)
	if err != nil {
		return nil, err
	}
	sb, digest, err := CeremonyRecordOf(r.Record)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	m, err := DecodeAuthorityRecord(sb.GetBody())
	if err != nil {
		return nil, fmt.Errorf("%s: the reset record: %w", what, err)
	}
	p := m.GetClockFloorReset()
	if m.GetKind() != providerv1.EALRecordKind_EAL_RECORD_KIND_CEREMONY || p == nil ||
		p.GetPreconditionFloor().CheckValid() != nil || p.GetResetFloor().CheckValid() != nil {
		return nil, fmt.Errorf("%s: the record is not a clock-floor reset record", what)
	}
	floor, resetFloor := p.GetPreconditionFloor().AsTime(), p.GetResetFloor().AsTime()
	switch {
	case floor.Sub(r.CustodyTime) <= 2*ResetEpsilon:
		return nil, fmt.Errorf("%s: %w: the host's floor is not ahead of the custody's time by more than %s", what, ErrResetPolicy,
			2*ResetEpsilon)
	case absDuration(r.HostWall.Sub(r.CustodyTime)) > ResetEpsilon:
		return nil, fmt.Errorf("%s: %w: the host's wall clock is %s from the custody's time", what, ErrResetPolicy,
			r.HostWall.Sub(r.CustodyTime).Round(time.Second))
	case resetFloor.After(r.CustodyTime):
		return nil, fmt.Errorf("%s: %w: the reset floor lies after the custody's time", what, ErrResetPolicy)
	}
	notBefore, notAfter := ResetWindow(floor, r.CustodyTime)
	body := &providerv1.GrantBody{
		GrantVersion:         version,
		GrantKind:            providerv1.GrantKind_GRANT_KIND_ADMIN,
		InstallId:            append([]byte(nil), m.GetInstallId()...),
		ProviderUid:          m.GetProviderUid(),
		HostId:               m.GetHostId(),
		EnrolmentId:          append([]byte(nil), m.GetEnrolmentId()...),
		AuthorityGeneration:  m.GetAuthorityGeneration(),
		Epoch:                r.Epoch.toProto(),
		TargetNamespace:      r.TargetNamespace,
		RequestUid:           m.GetRequestUid(),
		Action:               grantverify.AdminActionClockFloorReset,
		SpecDigest:           append([]byte(nil), m.GetSpecDigest()...),
		SingleUseNonce:       append([]byte(nil), p.GetChallengeNonce()...),
		Precondition:         &providerv1.GrantPrecondition{ClockFloor: timestamppb.New(floor)},
		EalSeq:               m.GetSeq(),
		ResetFloor:           timestamppb.New(resetFloor),
		CeremonyRecordDigest: digest,
		IssuedAt:             timestamppb.New(r.CustodyTime),
		NotAfter:             timestamppb.New(r.CustodyTime.Add(grantverify.MaxResetGrantLifetime)),
	}
	if refusal := grantverify.CheckResetBody(body); refusal != nil {
		return nil, fmt.Errorf("%s: %w", what, refusal)
	}
	raw, err := proto.MarshalOptions{Deterministic: true}.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("%s: serialise body: %w", what, err)
	}
	if len(raw) > MaxGrantBodyBytes {
		return nil, fmt.Errorf("%s: body is larger than %d bytes", what, MaxGrantBodyBytes)
	}
	sig, err := rs.SignReset(ctx, raw, notBefore, notAfter)
	if err != nil {
		return nil, fmt.Errorf("%s: sign: %w", what, err)
	}
	return &providerv1.OperationGrant{Body: raw, Signature: sig.Signature, SignerCertChain: sig.Chain}, nil
}

// absDuration is the absolute value of d.
func absDuration(d time.Duration) time.Duration {
	if d < 0 {
		return -d
	}
	return d
}
