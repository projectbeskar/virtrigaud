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
	"crypto/sha256"
	"errors"
	"fmt"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/projectbeskar/virtrigaud/internal/operation/grantverify"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// LedgerPosition is a position of a host's operation store as the host
// ledger records it: the store, a chain sequence number and the chain head
// at it.
type LedgerPosition struct {
	// StoreID is the 16-byte store identifier.
	StoreID []byte
	// Seq is the chain sequence number, at least 1.
	Seq uint64
	// Head is the 32-byte chain head at Seq.
	Head []byte
}

// toProto converts p for a GrantBody. The bytes are copied.
func (p LedgerPosition) toProto() *providerv1.LedgerPosition {
	return &providerv1.LedgerPosition{StoreId: append([]byte(nil), p.StoreID...), Seq: p.Seq, Head: append([]byte(nil), p.Head...)}
}

// AttestMintRequest is the input of MintAttestGrant.
type AttestMintRequest struct {
	// ProviderUID is the Provider's metadata.uid.
	ProviderUID string
	// HostID is the Host the grant is for.
	HostID string
	// EnrolmentID is the host's 16-byte active enrolment.
	EnrolmentID []byte
	// Epoch is the epoch the grant is issued under.
	Epoch Epoch
	// ChallengeNonce is the 16-byte nonce of the host's attestation
	// challenge (from its signed ChallengeAnswer).
	ChallengeNonce []byte
	// Ledger is the ledger position the host attests against.
	Ledger LedgerPosition
	// Checkpoint, when set, is a checkpoint at or below Ledger through which
	// the host can reach Ledger.
	Checkpoint *LedgerPosition
	// IssuedAt is the manager's clock at signing.
	IssuedAt time.Time
	// Lifetime is the grant's validity from IssuedAt; 0 means
	// DefaultGrantLifetime. It may not exceed MaxGrantLifetime.
	Lifetime time.Duration
	// Fencing, when set, makes the grant a FencingGrantVersion attestation
	// (a development build, a host enrolled in fencing mode) carrying the
	// authority half: the external authority log position, the issued
	// floor and the acknowledged activated epoch. A release build refuses
	// it.
	Fencing *AttestFencing
}

// AttestFencing is the authority half of a FencingGrantVersion attestation.
type AttestFencing struct {
	// EALSeq is the sequence number, in the newest incarnation, of the
	// external authority log head the manager verified while preparing the
	// grant (eal_seq), at least 1.
	EALSeq uint64
	// IssuedFloor is the Provider's floor record counter read with the
	// host ledger (issued_floor), at least 1.
	IssuedFloor uint64
	// HWAcked is the activated epoch the host ledger acknowledges for the
	// grant's enrolment (ledger_hw_acked): counter at least 1, a 16-byte
	// holder that is all zero for the epoch a host initialises at
	// enrolment.
	HWAcked Epoch
	// CeremonyRecord, when set, is the exact stored SignedBlob of the
	// authority log record of a restore ceremony (a restore record or a
	// generation advance) that lets the host accept the grant's generation
	// or epoch jump: the grant names its body's SHA-256 digest
	// (ceremony_record_digest) and the request carries it.
	CeremonyRecord []byte
}

// CeremonyRecordOf decodes blob, a stored authority log record, as the
// SignedBlob an attestation request carries beside its grant, and returns it
// with the SHA-256 digest of its body (what the grant's
// ceremony_record_digest names).
func CeremonyRecordOf(blob []byte) (*providerv1.SignedBlob, []byte, error) {
	sb := &providerv1.SignedBlob{}
	if err := proto.Unmarshal(blob, sb); err != nil || len(sb.ProtoReflect().GetUnknown()) != 0 {
		return nil, nil, errors.New("the ceremony record is not a signed record")
	}
	if sb.GetBodyType() != BodyTypeEALRecord || len(sb.GetBody()) == 0 || len(sb.GetBody()) > MaxAuthorityRecordBytes {
		return nil, nil, errors.New("the ceremony record is not an authority log record within the size cap")
	}
	d := sha256.Sum256(sb.GetBody())
	return sb, d[:], nil
}

// authorityGrantVersion is the grant_version of an authority grant minted at
// version (0 meaning LedgerGrantVersion): LedgerGrantVersion, or
// FencingGrantVersion in a development build. what names the caller in
// errors.
func authorityGrantVersion(version uint32, what string) (uint32, error) {
	switch {
	case version == 0 || version == LedgerGrantVersion:
		return LedgerGrantVersion, nil
	case version == FencingGrantVersion && grantverify.FencingCompiled:
		return FencingGrantVersion, nil
	case version == FencingGrantVersion:
		return 0, fmt.Errorf("%s: grant_version %d: host-scoped fencing grants are not yet implemented by the manager", what, version)
	default:
		return 0, fmt.Errorf("%s: grant_version %d is not an authority grant version", what, version)
	}
}

// grantLifetime checks lifetime (0 meaning DefaultGrantLifetime) and
// issuedAt for what.
func grantLifetime(lifetime time.Duration, issuedAt time.Time, what string) (time.Duration, error) {
	if lifetime == 0 {
		lifetime = DefaultGrantLifetime
	}
	if lifetime < 0 || lifetime > MaxGrantLifetime {
		return 0, fmt.Errorf("%s: lifetime %s is outside (0, %s]", what, lifetime, MaxGrantLifetime)
	}
	if issuedAt.IsZero() {
		return 0, fmt.Errorf("%s: issued_at is not set", what)
	}
	return lifetime, nil
}

// MintAttestGrant builds a GRANT_KIND_ATTEST GrantBody at LedgerGrantVersion
// for r (fields 1-8, 24, 30-33; every other field unset), checks it with
// grantverify.CheckAttestBody, serialises it once and has s sign those exact
// bytes. A nil signer is refused with ErrNoSigner.
//
// No manager controller calls it yet: the host ledger protocol is not wired
// to the manager.
func MintAttestGrant(ctx context.Context, s Signer, r AttestMintRequest) (*providerv1.OperationGrant, error) {
	if isNilSigner(s) {
		return nil, fmt.Errorf("mint attestation grant: %w", ErrNoSigner)
	}
	lifetime := r.Lifetime
	if lifetime == 0 {
		lifetime = DefaultGrantLifetime
	}
	if lifetime < 0 || lifetime > MaxGrantLifetime {
		return nil, fmt.Errorf("mint attestation grant: lifetime %s is outside (0, %s]", lifetime, MaxGrantLifetime)
	}
	if r.IssuedAt.IsZero() {
		return nil, errors.New("mint attestation grant: issued_at is not set")
	}
	version := LedgerGrantVersion
	if r.Fencing != nil {
		v, err := authorityGrantVersion(FencingGrantVersion, "mint attestation grant")
		if err != nil {
			return nil, err
		}
		version = v
	}
	body := &providerv1.GrantBody{
		GrantVersion:        version,
		GrantKind:           providerv1.GrantKind_GRANT_KIND_ATTEST,
		InstallId:           append([]byte(nil), s.InstallID()...),
		ProviderUid:         r.ProviderUID,
		HostId:              r.HostID,
		EnrolmentId:         append([]byte(nil), r.EnrolmentID...),
		AuthorityGeneration: s.AuthorityGeneration(),
		Epoch:               r.Epoch.toProto(),
		SingleUseNonce:      append([]byte(nil), r.ChallengeNonce...),
		Ledger:              r.Ledger.toProto(),
		IssuedAt:            timestamppb.New(r.IssuedAt),
		NotAfter:            timestamppb.New(r.IssuedAt.Add(lifetime)),
	}
	if r.Checkpoint != nil {
		body.LedgerCheckpoint = r.Checkpoint.toProto()
	}
	if f := r.Fencing; f != nil {
		body.EalSeq, body.IssuedFloor, body.LedgerHwAcked = f.EALSeq, f.IssuedFloor, f.HWAcked.toProto()
		if len(f.CeremonyRecord) > 0 {
			_, digest, err := CeremonyRecordOf(f.CeremonyRecord)
			if err != nil {
				return nil, fmt.Errorf("mint attestation grant: %w", err)
			}
			body.CeremonyRecordDigest = digest
		}
	}
	if refusal := grantverify.CheckAttestBodyAt(body, version); refusal != nil {
		return nil, fmt.Errorf("mint attestation grant: %w", refusal)
	}
	return signGrantBody(ctx, s, body, "mint attestation grant")
}

// LedgerMarkMintRequest is the input of MintLedgerMarkGrant.
type LedgerMarkMintRequest struct {
	// ProviderUID is the Provider's metadata.uid.
	ProviderUID string
	// HostID is the Host the grant is for.
	HostID string
	// EnrolmentID is the host's 16-byte active enrolment.
	EnrolmentID []byte
	// Epoch is the epoch the grant is issued under.
	Epoch Epoch
	// AttestationID is the 16-byte attestation session the mark is for (the
	// session the host's signed answers name).
	AttestationID []byte
	// Ledger is the ledger position the host's mark is raised to.
	Ledger LedgerPosition
	// IssuedAt is the manager's clock at signing.
	IssuedAt time.Time
	// Lifetime is the grant's validity from IssuedAt; 0 means
	// DefaultGrantLifetime. It may not exceed MaxGrantLifetime.
	Lifetime time.Duration
	// GrantVersion is LedgerGrantVersion (also when 0) or, in a development
	// build for a host enrolled in fencing mode, FencingGrantVersion (the
	// field rules are the same; the host also requires Epoch to be the one
	// it has activated).
	GrantVersion uint32
}

// MintLedgerMarkGrant builds a GRANT_KIND_LEDGER_MARK GrantBody at
// LedgerGrantVersion for r (fields 1-8, 30-32 and 34; every other field
// unset), checks it with grantverify.CheckLedgerMarkBody, serialises it once
// and has s sign those exact bytes. A nil signer is refused with
// ErrNoSigner.
//
// No manager controller calls it yet: the host ledger protocol is not wired
// to the manager.
func MintLedgerMarkGrant(ctx context.Context, s Signer, r LedgerMarkMintRequest) (*providerv1.OperationGrant, error) {
	const what = "mint ledger mark grant"
	if isNilSigner(s) {
		return nil, fmt.Errorf("%s: %w", what, ErrNoSigner)
	}
	lifetime := r.Lifetime
	if lifetime == 0 {
		lifetime = DefaultGrantLifetime
	}
	if lifetime < 0 || lifetime > MaxGrantLifetime {
		return nil, fmt.Errorf("%s: lifetime %s is outside (0, %s]", what, lifetime, MaxGrantLifetime)
	}
	if r.IssuedAt.IsZero() {
		return nil, fmt.Errorf("%s: issued_at is not set", what)
	}
	version, err := authorityGrantVersion(r.GrantVersion, what)
	if err != nil {
		return nil, err
	}
	body := &providerv1.GrantBody{
		GrantVersion:        version,
		GrantKind:           providerv1.GrantKind_GRANT_KIND_LEDGER_MARK,
		InstallId:           append([]byte(nil), s.InstallID()...),
		ProviderUid:         r.ProviderUID,
		HostId:              r.HostID,
		EnrolmentId:         append([]byte(nil), r.EnrolmentID...),
		AuthorityGeneration: s.AuthorityGeneration(),
		Epoch:               r.Epoch.toProto(),
		Ledger:              r.Ledger.toProto(),
		AttestationId:       append([]byte(nil), r.AttestationID...),
		IssuedAt:            timestamppb.New(r.IssuedAt),
		NotAfter:            timestamppb.New(r.IssuedAt.Add(lifetime)),
	}
	if refusal := grantverify.CheckLedgerMarkBodyAt(body, version); refusal != nil {
		return nil, fmt.Errorf("%s: %w", what, refusal)
	}
	return signGrantBody(ctx, s, body, what)
}

// RetireMintRequest is the input of MintRetireGrant.
type RetireMintRequest struct {
	// Identity is the identity of the operation retired, from the attempt's
	// authenticated intent: its Provider, host, enrolment, epoch, VM,
	// binding, op_id, kind, attempt and mint epoch.
	Identity Identity
	// IntentDigest is the salted intent digest of the operation's exact
	// request bytes (32 bytes), as its operation grants named it. The salt
	// itself is never in a retirement grant.
	IntentDigest []byte
	// AttestationID is the 16-byte attestation session the retirement is
	// for (the session of the host's signed answer that it holds no record
	// of the operation).
	AttestationID []byte
	// IssuedAt is the manager's clock at signing.
	IssuedAt time.Time
	// Lifetime is the grant's validity from IssuedAt; 0 means
	// DefaultGrantLifetime. It may not exceed MaxGrantLifetime.
	Lifetime time.Duration
	// GrantVersion is LedgerGrantVersion (also when 0) or, in a development
	// build for a host enrolled in fencing mode, FencingGrantVersion.
	GrantVersion uint32
}

// MintRetireGrant builds a GRANT_KIND_RETIRE_IF_UNKNOWN GrantBody at
// LedgerGrantVersion for r (fields 1-8, 10-15, 17, 30, 31 and 34; every
// other field unset), checks it with grantverify.CheckRetireBody,
// serialises it once and has s sign those exact bytes. A nil signer is
// refused with ErrNoSigner.
func MintRetireGrant(ctx context.Context, s Signer, r RetireMintRequest) (*providerv1.OperationGrant, error) {
	const what = "mint retirement grant"
	if isNilSigner(s) {
		return nil, fmt.Errorf("%s: %w", what, ErrNoSigner)
	}
	lifetime := r.Lifetime
	if lifetime == 0 {
		lifetime = DefaultGrantLifetime
	}
	if lifetime < 0 || lifetime > MaxGrantLifetime {
		return nil, fmt.Errorf("%s: lifetime %s is outside (0, %s]", what, lifetime, MaxGrantLifetime)
	}
	if r.IssuedAt.IsZero() {
		return nil, fmt.Errorf("%s: issued_at is not set", what)
	}
	version, err := authorityGrantVersion(r.GrantVersion, what)
	if err != nil {
		return nil, err
	}
	id := r.Identity
	body := &providerv1.GrantBody{
		GrantVersion:        version,
		GrantKind:           providerv1.GrantKind_GRANT_KIND_RETIRE_IF_UNKNOWN,
		InstallId:           append([]byte(nil), s.InstallID()...),
		ProviderUid:         id.ProviderUID,
		HostId:              id.HostID,
		EnrolmentId:         append([]byte(nil), id.EnrolmentID...),
		AuthorityGeneration: s.AuthorityGeneration(),
		Epoch:               id.Epoch.toProto(),
		VmUid:               id.VMUID,
		BindingId:           append([]byte(nil), id.BindingID...),
		OpId:                append([]byte(nil), id.OpID...),
		Kind:                id.Kind,
		Attempt:             id.Attempt,
		IntentDigest:        append([]byte(nil), r.IntentDigest...),
		MintEpoch:           id.MintEpoch.toProto(),
		AttestationId:       append([]byte(nil), r.AttestationID...),
		IssuedAt:            timestamppb.New(r.IssuedAt),
		NotAfter:            timestamppb.New(r.IssuedAt.Add(lifetime)),
	}
	if refusal := grantverify.CheckRetireBodyAt(body, version); refusal != nil {
		return nil, fmt.Errorf("%s: %w", what, refusal)
	}
	return signGrantBody(ctx, s, body, what)
}

// ActivateMintRequest is the input of MintActivateGrant.
type ActivateMintRequest struct {
	// ProviderUID is the Provider's metadata.uid.
	ProviderUID string
	// HostID is the Host the grant is for.
	HostID string
	// EnrolmentID is the host's 16-byte active enrolment.
	EnrolmentID []byte
	// Epoch is the manager term's epoch for the Provider, the epoch the
	// host is asked to activate (a non-zero holder).
	Epoch Epoch
	// EALSeq is the sequence number, in the newest incarnation, of the
	// external authority log head the manager verified while preparing the
	// grant, at least 1.
	EALSeq uint64
	// AttestationID is the host's current 16-byte attestation session.
	AttestationID []byte
	// IssuedAt is the manager's clock at signing.
	IssuedAt time.Time
	// Lifetime is the grant's validity from IssuedAt; 0 means
	// DefaultGrantLifetime. It may not exceed MaxGrantLifetime.
	Lifetime time.Duration
}

// MintActivateGrant builds a GRANT_KIND_ACTIVATE GrantBody at
// FencingGrantVersion for r (fields 1-8, 26, 30, 31 and 34; every other
// field unset), checks it with grantverify.CheckActivateBody, serialises it
// once and has s sign those exact bytes. A release build refuses it (host-
// scoped fencing is development-only); a nil signer is refused with
// ErrNoSigner.
func MintActivateGrant(ctx context.Context, s Signer, r ActivateMintRequest) (*providerv1.OperationGrant, error) {
	const what = "mint activation grant"
	if isNilSigner(s) {
		return nil, fmt.Errorf("%s: %w", what, ErrNoSigner)
	}
	version, err := authorityGrantVersion(FencingGrantVersion, what)
	if err != nil {
		return nil, err
	}
	lifetime, err := grantLifetime(r.Lifetime, r.IssuedAt, what)
	if err != nil {
		return nil, err
	}
	body := &providerv1.GrantBody{
		GrantVersion:        version,
		GrantKind:           providerv1.GrantKind_GRANT_KIND_ACTIVATE,
		InstallId:           append([]byte(nil), s.InstallID()...),
		ProviderUid:         r.ProviderUID,
		HostId:              r.HostID,
		EnrolmentId:         append([]byte(nil), r.EnrolmentID...),
		AuthorityGeneration: s.AuthorityGeneration(),
		Epoch:               r.Epoch.toProto(),
		EalSeq:              r.EALSeq,
		AttestationId:       append([]byte(nil), r.AttestationID...),
		IssuedAt:            timestamppb.New(r.IssuedAt),
		NotAfter:            timestamppb.New(r.IssuedAt.Add(lifetime)),
	}
	if refusal := grantverify.CheckActivateBody(body); refusal != nil {
		return nil, fmt.Errorf("%s: %w", what, refusal)
	}
	return signGrantBody(ctx, s, body, what)
}

// TimeSyncMintRequest is the input of MintTimeSyncGrant.
type TimeSyncMintRequest struct {
	// ProviderUID is the Provider's metadata.uid.
	ProviderUID string
	// HostID is the Host the grant is for.
	HostID string
	// EnrolmentID is the host's 16-byte active enrolment.
	EnrolmentID []byte
	// Epoch is the manager term's epoch for the Provider, the epoch the
	// host has activated (a non-zero holder).
	Epoch Epoch
	// ChallengeNonce is the 16-byte nonce of the host's time challenge
	// (from its signed ChallengeAnswer).
	ChallengeNonce []byte
	// IssuedAt is the manager's clock at signing: the time the host's clock
	// floor is corroborated against.
	IssuedAt time.Time
	// Lifetime is the grant's validity from IssuedAt; 0 means
	// DefaultGrantLifetime. It may not exceed MaxGrantLifetime.
	Lifetime time.Duration
}

// MintTimeSyncGrant builds a GRANT_KIND_TIME_SYNC GrantBody at
// FencingGrantVersion for r (fields 1-8, 24, 30 and 31; every other field
// unset), checks it with grantverify.CheckTimeSyncBody, serialises it once
// and has s sign those exact bytes. A release build refuses it (host-scoped
// fencing is development-only); a nil signer is refused with ErrNoSigner.
func MintTimeSyncGrant(ctx context.Context, s Signer, r TimeSyncMintRequest) (*providerv1.OperationGrant, error) {
	const what = "mint time synchronisation grant"
	if isNilSigner(s) {
		return nil, fmt.Errorf("%s: %w", what, ErrNoSigner)
	}
	version, err := authorityGrantVersion(FencingGrantVersion, what)
	if err != nil {
		return nil, err
	}
	lifetime, err := grantLifetime(r.Lifetime, r.IssuedAt, what)
	if err != nil {
		return nil, err
	}
	body := &providerv1.GrantBody{
		GrantVersion:        version,
		GrantKind:           providerv1.GrantKind_GRANT_KIND_TIME_SYNC,
		InstallId:           append([]byte(nil), s.InstallID()...),
		ProviderUid:         r.ProviderUID,
		HostId:              r.HostID,
		EnrolmentId:         append([]byte(nil), r.EnrolmentID...),
		AuthorityGeneration: s.AuthorityGeneration(),
		Epoch:               r.Epoch.toProto(),
		SingleUseNonce:      append([]byte(nil), r.ChallengeNonce...),
		IssuedAt:            timestamppb.New(r.IssuedAt),
		NotAfter:            timestamppb.New(r.IssuedAt.Add(lifetime)),
	}
	if refusal := grantverify.CheckTimeSyncBody(body); refusal != nil {
		return nil, fmt.Errorf("%s: %w", what, refusal)
	}
	return signGrantBody(ctx, s, body, what)
}
