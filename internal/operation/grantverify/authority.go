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

package grantverify

import (
	"bytes"
	"crypto/sha256"
	"crypto/x509"
	"encoding/binary"
	"time"

	"google.golang.org/protobuf/proto"

	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// Lengths of the host ledger fields of an authority grant.
const (
	// LedgerHeadLen is the length of LedgerPosition.head (a chain head).
	LedgerHeadLen = 32
	// ChallengeNonceLen is the length of an attestation challenge nonce
	// (GrantBody.single_use_nonce of an ATTEST grant).
	ChallengeNonceLen = 16
	// LedgerCheckpointEvery is the interval of the chain checkpoints a
	// ledger checkpoint may name: its seq is a multiple of it.
	LedgerCheckpointEvery = 1024
	// AttestationIDLen is the length of an attestation session id
	// (GrantBody.attestation_id of a LEDGER_MARK grant).
	AttestationIDLen = 16
)

// VerifiedAuthority is an authority grant that passed every rule.
type VerifiedAuthority struct {
	// Body is the decoded GrantBody.
	Body *providerv1.GrantBody
	// GrantDigest is GrantDigest of the grant, which the host's signed
	// answer echoes.
	GrantDigest []byte
	// Ceremony is the verified ceremony record the grant names (nil when it
	// names none): only an attestation or activation grant at
	// FencingGrantVersion names one.
	Ceremony *CeremonyRecord
	// Admin is what a verified administrative grant asks of the host (nil
	// for every other kind): only a verifier at FencingGrantVersion accepts
	// one.
	Admin *AdminGrant
}

// authorityKinds maps each HostAuthority method that carries a grant to the
// one grant kind it carries.
var authorityKinds = map[string]providerv1.GrantKind{
	providerv1.HostAuthority_Attest_FullMethodName:          providerv1.GrantKind_GRANT_KIND_ATTEST,
	providerv1.HostAuthority_LedgerMark_FullMethodName:      providerv1.GrantKind_GRANT_KIND_LEDGER_MARK,
	providerv1.HostAuthority_RetireIfUnknown_FullMethodName: providerv1.GrantKind_GRANT_KIND_RETIRE_IF_UNKNOWN,
	// Only a verifier at FencingGrantVersion accepts an activation or a time
	// synchronisation.
	providerv1.HostAuthority_Activate_FullMethodName: providerv1.GrantKind_GRANT_KIND_ACTIVATE,
	providerv1.HostAuthority_TimeSync_FullMethodName: providerv1.GrantKind_GRANT_KIND_TIME_SYNC,
	providerv1.HostAuthority_Admin_FullMethodName:    providerv1.GrantKind_GRANT_KIND_ADMIN,
}

// fencingOnlyKind reports whether kind is a grant kind only a verifier at
// FencingGrantVersion accepts.
func fencingOnlyKind(kind providerv1.GrantKind) bool {
	return kind == providerv1.GrantKind_GRANT_KIND_ACTIVATE || kind == providerv1.GrantKind_GRANT_KIND_TIME_SYNC ||
		kind == providerv1.GrantKind_GRANT_KIND_ADMIN
}

// GrantDigest is SHA-256(be32(len(body)) || body || signature) over g: the
// binding of a host-signed answer to the one delivery of a grant. Each send
// mints a fresh grant and ECDSA signatures are randomised, so it is unique
// per send. It is nil for a nil grant.
func GrantDigest(g *providerv1.OperationGrant) []byte {
	if g == nil {
		return nil
	}
	h := sha256.New()
	var n [4]byte
	binary.BigEndian.PutUint32(n[:], uint32(len(g.GetBody()))) // #nosec G115 -- bounded by MaxGrantBodyBytes before it is called on a verified grant
	_, _ = h.Write(n[:])
	_, _ = h.Write(g.GetBody())
	_, _ = h.Write(g.GetSignature())
	return h.Sum(nil)
}

// CheckStrictRequest refuses m, or any message reachable from it through a
// set field, when it carries a field or an enum value its descriptor does
// not define, or a request shape reserved for host-scoped fencing
// (CheckNoFencingRequest): the strict path of a host authority request. The
// error is a *Refusal.
func CheckStrictRequest(m proto.Message) error {
	if m == nil {
		return mismatch(RuleNotMutatingRequest, "no request")
	}
	if r := walkMessage(m.ProtoReflect(), string(m.ProtoReflect().Descriptor().Name())); r != nil {
		return r
	}
	if r := CheckNoFencingRequest(m); r != nil {
		return r
	}
	return nil
}

// CheckNoFencingRequest refuses a host authority request that uses a shape
// reserved for host-scoped fencing: a ChallengeRequest with a
// fencing_version or a TIME or RESET purpose, an AttestRequest with an
// authority_record, and any ActivateRequest, AdminRequest or
// TimeSyncRequest. Presence counts, not content: an authority_record is
// refused even when empty, but a fencing_version encoded explicitly as 0
// decodes as unset and is accepted (an older agent refused it as an unknown
// field). Host-scoped fencing is not yet implemented (RuleFencingReserved,
// GRANT_MISMATCH). It returns nil for every other request.
func CheckNoFencingRequest(m proto.Message) *Refusal {
	const notYet = "; host-scoped fencing is not yet implemented"
	switch r := m.(type) {
	case *providerv1.ChallengeRequest:
		if r.GetFencingVersion() != 0 {
			return mismatch(RuleFencingReserved, "ChallengeRequest sets the reserved fencing_version (4)"+notYet)
		}
		switch r.GetPurpose() {
		case providerv1.ChallengePurpose_CHALLENGE_PURPOSE_TIME, providerv1.ChallengePurpose_CHALLENGE_PURPOSE_RESET:
			return mismatch(RuleFencingReserved, "ChallengeRequest names the reserved purpose %s"+notYet, r.GetPurpose())
		}
	case *providerv1.AttestRequest:
		if r.GetAuthorityRecord() != nil {
			return mismatch(RuleFencingReserved, "AttestRequest sets the reserved authority_record (4)"+notYet)
		}
	case *providerv1.ActivateRequest, *providerv1.AdminRequest, *providerv1.TimeSyncRequest:
		return mismatch(RuleFencingReserved, "%s is reserved"+notYet, m.ProtoReflect().Descriptor().Name())
	}
	return nil
}

// VerifyAuthority checks one host authority call that arrived on fullMethod
// with request req (an AttestRequest, LedgerMarkRequest or
// RetireIfUnknownRequest; at FencingGrantVersion also an ActivateRequest,
// TimeSyncRequest or AdminRequest)
// and returns the decoded grant. Otherwise the error is a *Refusal and
// nothing may be applied.
//
// The rules, in order:
//
//  1. the verifier is configured for LedgerGrantVersion or (a development
//     build) FencingGrantVersion, and fullMethod is a HostAuthority method
//     that carries a grant of a kind that version accepts, with the request
//     type of that method (else GRANT_MISMATCH);
//  2. the grant is present and within the size caps, the request and
//     every message in it carry no unknown fields or enum values, and the
//     request uses no shape the verifier's version does not implement
//     (CheckStrictRequestAt);
//  3. the chain and the signature verify as for an operation grant (else
//     GRANT_UNAUTHENTICATED);
//  4. the body decodes, at the verifier's grant_version, and its grant_kind
//     is the one fullMethod carries, checked before any other field (else
//     GRANT_MISMATCH);
//  5. the kind's field rules at that version (CheckAttestBodyAt,
//     CheckLedgerMarkBodyAt, CheckRetireBodyAt, CheckActivateBody,
//     CheckTimeSyncBody, CheckAdminBody);
//  6. authority_generation, validity, and the installation, Provider, host
//     and enrolment are the verifier's;
//  7. at FencingGrantVersion, a ceremony record the request carries is the
//     one the grant names and verifies (checkCeremony; else GRANT_MISMATCH or
//     GRANT_UNAUTHENTICATED); for an administrative grant, the host action
//     record a jump approval carries instead (checkAdminRecord).
//
// The host-scoped fencing rules that depend on host state (the epoch against
// the activated one, the minimum authority generation and its jump, the
// authority log position) are the caller's: this package holds no state.
//
// clock, when not nil, replaces the verifier's Clock for this call.
func (v *Verifier) VerifyAuthority(fullMethod string, req proto.Message, clock Clock) (*VerifiedAuthority, error) {
	if clock == nil {
		clock = v.clock
	}
	if !authorityVersion(v.version) {
		return nil, mismatch(RuleGrantVersion, "this verifier implements no authority grant")
	}
	want, ok := authorityKinds[fullMethod]
	if !ok || (fencingOnlyKind(want) && v.version != FencingGrantVersion) {
		return nil, mismatch(RuleWrongRPC, "%s carries no authority grant", fullMethod)
	}
	grant, refusal := authorityGrantOf(fullMethod, req)
	if refusal != nil {
		return nil, refusal
	}
	if grant == nil {
		return nil, unauthenticated(RuleGrantMissing, "the call carries no grant")
	}
	if refusal := checkGrantSizes(grant); refusal != nil {
		return nil, refusal
	}
	if refusal := walkMessage(req.ProtoReflect(), string(req.ProtoReflect().Descriptor().Name())); refusal != nil {
		return nil, refusal
	}
	if refusal := checkRequestShape(req, v.version); refusal != nil {
		return nil, refusal
	}
	now := clock.Now()
	if now.IsZero() {
		return nil, unauthenticated(RuleUntrustedClock, "the verifier's clock is not trustworthy")
	}
	authority, refusal := v.authenticate(grant, now)
	if refusal != nil {
		return nil, refusal
	}
	body := &providerv1.GrantBody{}
	if err := proto.Unmarshal(grant.GetBody(), body); err != nil {
		return nil, mismatch(RuleMalformedField, "the grant body does not decode")
	}
	if r := walkMessage(body.ProtoReflect(), "GrantBody"); r != nil {
		return nil, r
	}
	if body.GetGrantVersion() != v.version {
		return nil, versionNotImplemented(body.GetGrantVersion())
	}
	// The kind first: an authority grant of another kind, or an operation
	// grant, is refused before any field is read as if it were this kind's.
	if body.GetGrantKind() != want {
		return nil, mismatch(RuleGrantKind, "grant_kind %s does not belong to %s", body.GetGrantKind(), fullMethod)
	}
	switch want {
	case providerv1.GrantKind_GRANT_KIND_ATTEST:
		if refusal := CheckAttestBodyAt(body, v.version); refusal != nil {
			return nil, refusal
		}
	case providerv1.GrantKind_GRANT_KIND_LEDGER_MARK:
		if refusal := CheckLedgerMarkBodyAt(body, v.version); refusal != nil {
			return nil, refusal
		}
	case providerv1.GrantKind_GRANT_KIND_RETIRE_IF_UNKNOWN:
		if refusal := CheckRetireBodyAt(body, v.version); refusal != nil {
			return nil, refusal
		}
	case providerv1.GrantKind_GRANT_KIND_ACTIVATE:
		if refusal := CheckActivateBody(body); refusal != nil {
			return nil, refusal
		}
	case providerv1.GrantKind_GRANT_KIND_TIME_SYNC:
		if refusal := CheckTimeSyncBody(body); refusal != nil {
			return nil, refusal
		}
	case providerv1.GrantKind_GRANT_KIND_ADMIN:
		if refusal := CheckAdminBody(body); refusal != nil {
			return nil, refusal
		}
	default:
		return nil, mismatch(RuleGrantKind, "grant_kind %s is not implemented", want)
	}
	if body.GetAuthorityGeneration() < v.minGeneration {
		return nil, unauthenticated(RuleAuthorityGeneration, "authority_generation %d is below %d",
			body.GetAuthorityGeneration(), v.minGeneration)
	}
	if refusal := v.checkValidity(body, now); refusal != nil {
		return nil, refusal
	}
	if !bytes.Equal(body.GetInstallId(), v.installID) || body.GetHostId() != v.hostID ||
		body.GetProviderUid() != v.providerUID || !bytes.Equal(body.GetEnrolmentId(), v.enrolmentID) {
		return nil, mismatch(RuleBinding, "the grant is for another installation, Provider, host or enrolment")
	}
	// The binding first, so a grant for another installation stays a
	// mismatch; then the chain must name this body's generation and
	// installation.
	if refusal := checkGenerationBinding(authority, body.GetAuthorityGeneration(), body.GetInstallId()); refusal != nil {
		return nil, refusal
	}
	out := &VerifiedAuthority{Body: body, GrantDigest: GrantDigest(grant)}
	if v.version == FencingGrantVersion {
		// The chain verified above (authenticate), so its issuer parses.
		issuer, err := x509.ParseCertificate(grant.GetSignerCertChain()[1])
		if err != nil {
			return nil, unauthenticated(RuleChain, "the issuer certificate does not parse")
		}
		if admin, ok := req.(*providerv1.AdminRequest); ok {
			a, refusal := checkAdminRecord(admin, body, issuer)
			if refusal != nil {
				return nil, refusal
			}
			out.Admin = a
			return out, nil
		}
		c, refusal := checkCeremony(req, body, issuer)
		if refusal != nil {
			return nil, refusal
		}
		out.Ceremony = c
	}
	return out, nil
}

// authorityGrantOf returns the grant of req, which must be the request type
// of fullMethod.
func authorityGrantOf(fullMethod string, req proto.Message) (*providerv1.OperationGrant, *Refusal) {
	switch r := req.(type) {
	case *providerv1.AttestRequest:
		if fullMethod == providerv1.HostAuthority_Attest_FullMethodName {
			return r.GetGrant(), nil
		}
	case *providerv1.LedgerMarkRequest:
		if fullMethod == providerv1.HostAuthority_LedgerMark_FullMethodName {
			return r.GetGrant(), nil
		}
	case *providerv1.RetireIfUnknownRequest:
		if fullMethod == providerv1.HostAuthority_RetireIfUnknown_FullMethodName {
			return r.GetGrant(), nil
		}
	case *providerv1.ActivateRequest:
		if fullMethod == providerv1.HostAuthority_Activate_FullMethodName {
			return r.GetGrant(), nil
		}
	case *providerv1.TimeSyncRequest:
		if fullMethod == providerv1.HostAuthority_TimeSync_FullMethodName {
			return r.GetGrant(), nil
		}
	case *providerv1.AdminRequest:
		if fullMethod == providerv1.HostAuthority_Admin_FullMethodName {
			return r.GetGrant(), nil
		}
	}
	return nil, mismatch(RuleWrongRPC, "the request is not the request type of %s", fullMethod)
}

// checkValidity applies the validity rules of every grant: not expired, not
// issued in the future beyond the skew, and valid for at most
// MaxGrantLifetime.
func (v *Verifier) checkValidity(body *providerv1.GrantBody, now time.Time) *Refusal {
	if !now.Before(body.GetNotAfter().AsTime()) {
		return unauthenticated(RuleValidity, "the grant expired")
	}
	if body.GetIssuedAt().AsTime().After(now.Add(v.maxSkew)) {
		return unauthenticated(RuleValidity, "the grant is issued in the future")
	}
	if body.GetNotAfter().AsTime().Sub(body.GetIssuedAt().AsTime()) > MaxGrantLifetime {
		return unauthenticated(RuleValidity, "the grant is valid for longer than %s", MaxGrantLifetime)
	}
	return nil
}

// CheckAttestBody applies every rule that a GRANT_KIND_ATTEST body at
// LedgerGrantVersion must satisfy on its own: the common fields (1 to 8, 30
// and 31) set, counters at least 1 and lengths exact; single_use_nonce (the
// challenge nonce) of ChallengeNonceLen bytes; ledger set with a 16-byte
// store, a seq of at least 1 and a 32-byte head; ledger_checkpoint, when
// set, in the same store, at a seq of at least 1, a multiple of
// LedgerCheckpointEvery and at most ledger.seq, with a 32-byte head; and
// every other field unset. A minter runs it on every attestation body it
// builds.
func CheckAttestBody(b *providerv1.GrantBody) *Refusal {
	return CheckAttestBodyAt(b, LedgerGrantVersion)
}

// CheckAttestBodyAt is CheckAttestBody at grant_version version
// (LedgerGrantVersion, or FencingGrantVersion in a development build): the
// body must name exactly that version. At FencingGrantVersion the
// attestation also carries the host-scoped fencing fields: eal_seq (26),
// issued_floor (35) and ledger_hw_acked (36) are required (counters at least
// 1, a 16-byte holder, which may be all zero), reset_floor (28) stays unset
// and a ceremony_record_digest (29), when set, is CeremonyRecordDigestLen
// bytes; at LedgerGrantVersion every one of them is unset.
func CheckAttestBodyAt(b *providerv1.GrantBody, version uint32) *Refusal {
	if r := walkMessage(b.ProtoReflect(), "GrantBody"); r != nil {
		return r
	}
	if !authorityVersion(version) || b.GetGrantVersion() != version {
		return versionNotImplemented(b.GetGrantVersion())
	}
	if b.GetGrantKind() != providerv1.GrantKind_GRANT_KIND_ATTEST {
		return mismatch(RuleGrantKind, "grant_kind %s is not an attestation grant", b.GetGrantKind())
	}
	if version == FencingGrantVersion {
		if r := checkAuthorityCommonV3(b, "an attestation grant", true); r != nil {
			return r
		}
		if r := checkAttestFencingFields(b); r != nil {
			return r
		}
	} else if r := checkAuthorityCommon(b, "an attestation grant"); r != nil {
		return r
	}
	if len(b.GetAttestationId()) > 0 {
		return mismatch(RuleFieldNotForKind, "attestation_id is set in an attestation grant")
	}
	if len(b.GetSingleUseNonce()) != ChallengeNonceLen {
		return mismatch(RuleMalformedField, "single_use_nonce is %d bytes, not %d", len(b.GetSingleUseNonce()), ChallengeNonceLen)
	}
	l := b.GetLedger()
	if r := checkLedgerPosition(l, "ledger"); r != nil {
		return r
	}
	if cp := b.GetLedgerCheckpoint(); cp != nil {
		if r := checkLedgerPosition(cp, "ledger_checkpoint"); r != nil {
			return r
		}
		switch {
		case !bytes.Equal(cp.GetStoreId(), l.GetStoreId()):
			return mismatch(RuleMalformedField, "ledger_checkpoint names another store than ledger")
		case cp.GetSeq()%LedgerCheckpointEvery != 0:
			return mismatch(RuleMalformedField, "ledger_checkpoint.seq is not a multiple of %d", LedgerCheckpointEvery)
		case cp.GetSeq() > l.GetSeq():
			return mismatch(RuleMalformedField, "ledger_checkpoint.seq is above ledger.seq")
		}
	}
	return nil
}

// CheckLedgerMarkBody applies every rule that a GRANT_KIND_LEDGER_MARK body
// at LedgerGrantVersion must satisfy on its own: the common fields (1 to 8,
// 30 and 31) set, counters at least 1 and lengths exact; ledger set with a
// 16-byte store, a seq of at least 1 and a 32-byte head; attestation_id of
// AttestationIDLen bytes (the session the mark is for); and every other
// field unset, the challenge nonce and ledger_checkpoint included. A minter
// runs it on every ledger mark body it builds.
func CheckLedgerMarkBody(b *providerv1.GrantBody) *Refusal {
	return CheckLedgerMarkBodyAt(b, LedgerGrantVersion)
}

// CheckLedgerMarkBodyAt is CheckLedgerMarkBody at grant_version version
// (LedgerGrantVersion, or FencingGrantVersion in a development build): the
// body must name exactly that version; the field rules are the same at both
// (at version 3 the host also requires the epoch to be the one it has
// activated, which is host state this package does not hold).
func CheckLedgerMarkBodyAt(b *providerv1.GrantBody, version uint32) *Refusal {
	if r := walkMessage(b.ProtoReflect(), "GrantBody"); r != nil {
		return r
	}
	if !authorityVersion(version) || b.GetGrantVersion() != version {
		return versionNotImplemented(b.GetGrantVersion())
	}
	if b.GetGrantKind() != providerv1.GrantKind_GRANT_KIND_LEDGER_MARK {
		return mismatch(RuleGrantKind, "grant_kind %s is not a ledger mark grant", b.GetGrantKind())
	}
	if r := checkAuthorityCommon(b, "a ledger mark grant"); r != nil {
		return r
	}
	if r := checkEpochHolderAt(b, version); r != nil {
		return r
	}
	if len(b.GetSingleUseNonce()) > 0 {
		return mismatch(RuleFieldNotForKind, "single_use_nonce is set in a ledger mark grant")
	}
	if b.GetLedgerCheckpoint() != nil {
		return mismatch(RuleFieldNotForKind, "ledger_checkpoint is set in a ledger mark grant")
	}
	if len(b.GetAttestationId()) != AttestationIDLen {
		return mismatch(RuleMalformedField, "attestation_id is %d bytes, not %d", len(b.GetAttestationId()), AttestationIDLen)
	}
	return checkLedgerPosition(b.GetLedger(), "ledger")
}

// CheckRetireBody applies every rule that a GRANT_KIND_RETIRE_IF_UNKNOWN
// body at LedgerGrantVersion must satisfy on its own: the common fields (1
// to 8, 30 and 31) set, counters at least 1 and lengths exact; the identity
// of the operation it retires (vm_uid set, binding_id and op_id of IDLen
// bytes, kind a defined operation kind this package implements, attempt at
// least 1, intent_digest of DigestLen bytes and mint_epoch valid);
// attestation_id of AttestationIDLen bytes (the session the retirement is
// for); and every other field unset: digest_salt, expect_known, the
// challenge nonce, ledger and ledger_checkpoint included. A minter runs it
// on every retirement body it builds.
func CheckRetireBody(b *providerv1.GrantBody) *Refusal {
	return CheckRetireBodyAt(b, LedgerGrantVersion)
}

// CheckRetireBodyAt is CheckRetireBody at grant_version version
// (LedgerGrantVersion, or FencingGrantVersion in a development build): the
// body must name exactly that version; the field rules are the same at both
// (at version 3 the host also requires the epoch to be the one it has
// activated).
func CheckRetireBodyAt(b *providerv1.GrantBody, version uint32) *Refusal {
	if r := walkMessage(b.ProtoReflect(), "GrantBody"); r != nil {
		return r
	}
	if !authorityVersion(version) || b.GetGrantVersion() != version {
		return versionNotImplemented(b.GetGrantVersion())
	}
	if b.GetGrantKind() != providerv1.GrantKind_GRANT_KIND_RETIRE_IF_UNKNOWN {
		return mismatch(RuleGrantKind, "grant_kind %s is not a retirement grant", b.GetGrantKind())
	}
	if r := checkCommonFields(b); r != nil {
		return r
	}
	if r := checkEpochHolderAt(b, version); r != nil {
		return r
	}
	// The identity of the operation (10 to 15 and 17) is required; the salt
	// (16) and expect_known (18) belong to operation grants only.
	if len(b.GetDigestSalt()) > 0 || b.GetExpectKnown() {
		return mismatch(RuleFieldNotForKind, "digest_salt or expect_known is set in a retirement grant")
	}
	if b.GetVmUid() == "" {
		return mismatch(RuleMalformedField, "vm_uid is empty")
	}
	if len(b.GetBindingId()) != IDLen || len(b.GetOpId()) != IDLen {
		return mismatch(RuleMalformedField, "binding_id and op_id must be %d bytes", IDLen)
	}
	if b.GetKind() == providerv1.OperationKind_OPERATION_KIND_UNSPECIFIED {
		return mismatch(RuleUnspecifiedEnum, "kind is UNSPECIFIED")
	}
	if _, ok := RowFor(b.GetKind()); !ok {
		return mismatch(RuleUnknownEnum, "kind %d is not implemented", b.GetKind())
	}
	if b.GetAttempt() == 0 {
		return mismatch(RuleCounterZero, "attempt is 0")
	}
	if len(b.GetIntentDigest()) != DigestLen {
		return mismatch(RuleMalformedField, "intent_digest is %d bytes, not %d", len(b.GetIntentDigest()), DigestLen)
	}
	if r := checkEpoch(b.GetMintEpoch(), "mint_epoch"); r != nil {
		return r
	}
	// Fields 20 to 25 belong to administrative grants and the challenge.
	if b.GetTargetNamespace() != "" || b.GetRequestUid() != "" || b.GetAction() != "" ||
		len(b.GetSpecDigest()) > 0 || len(b.GetSingleUseNonce()) > 0 || b.GetPrecondition() != nil {
		return mismatch(RuleFieldNotForKind, "an administrative field (20-25) is set in a retirement grant")
	}
	if r := fencingFieldRefusal(b); r != nil {
		return r
	}
	if placeholderSet(b) {
		return mismatch(RulePlaceholderSet, "a field set aside (26, 28, 29) is set")
	}
	if b.GetLedger() != nil || b.GetLedgerCheckpoint() != nil {
		return mismatch(RuleFieldNotForKind, "ledger or ledger_checkpoint is set in a retirement grant")
	}
	if len(b.GetAttestationId()) != AttestationIDLen {
		return mismatch(RuleMalformedField, "attestation_id is %d bytes, not %d", len(b.GetAttestationId()), AttestationIDLen)
	}
	return nil
}

// checkAuthorityCommon checks what every authority grant kind shares: the
// common fields (1 to 8, 30 and 31), and the operation fields (10 to 18),
// the administrative fields (20 to 23 and 25), the fields set aside (26,
// 28, 29) and the fields reserved for host-scoped fencing (35, 36) unset.
// what names the kind in errors.
func checkAuthorityCommon(b *providerv1.GrantBody, what string) *Refusal {
	if r := checkCommonFields(b); r != nil {
		return r
	}
	if r := checkNoOperationOrAdminFields(b, what); r != nil {
		return r
	}
	if r := fencingFieldRefusal(b); r != nil {
		return r
	}
	if placeholderSet(b) {
		return mismatch(RulePlaceholderSet, "a field set aside (26, 28, 29) is set")
	}
	return nil
}

// checkNoOperationOrAdminFields refuses a body of an authority grant kind
// that sets an operation field (10 to 18) or an administrative field (20 to
// 23 and 25; 24 is the challenge nonce, which each kind checks). what names
// the kind in errors.
func checkNoOperationOrAdminFields(b *providerv1.GrantBody, what string) *Refusal {
	// Fields 10 to 18 belong to operation grants.
	if b.GetVmUid() != "" || len(b.GetBindingId()) > 0 || len(b.GetOpId()) > 0 ||
		b.GetKind() != providerv1.OperationKind_OPERATION_KIND_UNSPECIFIED || b.GetAttempt() != 0 ||
		len(b.GetIntentDigest()) > 0 || len(b.GetDigestSalt()) > 0 || b.GetMintEpoch() != nil || b.GetExpectKnown() {
		return mismatch(RuleFieldNotForKind, "an operation field (10-18) is set in %s", what)
	}
	// Fields 20 to 23 and 25 belong to administrative grants; 24 is the
	// challenge nonce, which each kind checks.
	if b.GetTargetNamespace() != "" || b.GetRequestUid() != "" || b.GetAction() != "" ||
		len(b.GetSpecDigest()) > 0 || b.GetPrecondition() != nil {
		return mismatch(RuleFieldNotForKind, "an administrative field (20-23, 25) is set in %s", what)
	}
	return nil
}

// checkCommonFields checks the fields every grant kind sets (1 to 8, 30 and
// 31) beyond version and kind.
func checkCommonFields(b *providerv1.GrantBody) *Refusal {
	if b.GetAuthorityGeneration() == 0 {
		return mismatch(RuleCounterZero, "authority_generation is 0")
	}
	if r := checkEpoch(b.GetEpoch(), "epoch"); r != nil {
		return r
	}
	if len(b.GetInstallId()) != IDLen || len(b.GetEnrolmentId()) != IDLen {
		return mismatch(RuleMalformedField, "install_id and enrolment_id must be %d bytes", IDLen)
	}
	if b.GetProviderUid() == "" || b.GetHostId() == "" {
		return mismatch(RuleMalformedField, "provider_uid and host_id are required")
	}
	if b.GetIssuedAt() == nil || b.GetIssuedAt().CheckValid() != nil || b.GetNotAfter() == nil || b.GetNotAfter().CheckValid() != nil {
		return mismatch(RuleMalformedField, "issued_at or not_after is not set or not a valid timestamp")
	}
	if !b.GetIssuedAt().AsTime().Before(b.GetNotAfter().AsTime()) {
		return mismatch(RuleMalformedField, "issued_at is not before not_after")
	}
	return nil
}

// checkLedgerPosition checks a set LedgerPosition: a 16-byte store, a seq of
// at least 1 and a 32-byte head.
func checkLedgerPosition(p *providerv1.LedgerPosition, what string) *Refusal {
	switch {
	case p == nil:
		return mismatch(RuleMalformedField, "%s is not set", what)
	case len(p.GetStoreId()) != IDLen:
		return mismatch(RuleMalformedField, "%s.store_id is %d bytes, not %d", what, len(p.GetStoreId()), IDLen)
	case p.GetSeq() == 0:
		return mismatch(RuleCounterZero, "%s.seq is 0", what)
	case len(p.GetHead()) != LedgerHeadLen:
		return mismatch(RuleMalformedField, "%s.head is %d bytes, not %d", what, len(p.GetHead()), LedgerHeadLen)
	}
	return nil
}
