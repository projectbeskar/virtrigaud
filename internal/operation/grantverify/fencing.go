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
	"google.golang.org/protobuf/proto"

	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// The version 3 (host-scoped fencing) field rules. A release build never
// reaches them: authorityVersion and knownVersion refuse FencingGrantVersion
// there, so every body that names it is refused on its version first.

// MaxInheritedCursorLen is the length of a non-empty
// ActivateRequest.after_op_id: an op_id.
const MaxInheritedCursorLen = IDLen

// authorityVersion reports whether version is a grant_version at which this
// build verifies authority grants.
func authorityVersion(version uint32) bool {
	return version == LedgerGrantVersion || (version == FencingGrantVersion && FencingCompiled)
}

// CheckStrictRequestAt is CheckStrictRequest for a host whose grant verifier
// is at grant_version version. At FencingGrantVersion (a development build,
// a host enrolled in fencing mode) a ChallengeRequest may carry a
// fencing_version and name the TIME purpose, ActivateRequest and
// TimeSyncRequest are requests this host serves (an after_op_id, when set,
// is one op_id), and an AttestRequest or ActivateRequest may carry a
// ceremony record (authority_record, verified with its grant); a RESET
// challenge and any AdminRequest are still refused. At every other version it is CheckStrictRequest. The error is a
// *Refusal.
func CheckStrictRequestAt(m proto.Message, version uint32) error {
	if version != FencingGrantVersion || !FencingCompiled {
		return CheckStrictRequest(m)
	}
	if m == nil {
		return mismatch(RuleNotMutatingRequest, "no request")
	}
	if r := walkMessage(m.ProtoReflect(), string(m.ProtoReflect().Descriptor().Name())); r != nil {
		return r
	}
	if r := checkRequestShape(m, version); r != nil {
		return r
	}
	return nil
}

// checkRequestShape refuses a host authority request that uses a shape the
// verifier's grant_version does not implement: CheckNoFencingRequest below
// FencingGrantVersion, checkFencingRequest at it.
func checkRequestShape(m proto.Message, version uint32) *Refusal {
	if version == FencingGrantVersion && FencingCompiled {
		return checkFencingRequest(m)
	}
	return CheckNoFencingRequest(m)
}

// checkFencingRequest is the request shape rule of a host enrolled in
// fencing mode (see CheckStrictRequestAt). An authority_record on an
// AttestRequest or an ActivateRequest is a ceremony record, verified with the
// grant (VerifyAuthority); this shape check does not refuse it.
func checkFencingRequest(m proto.Message) *Refusal {
	const notYet = "; administrative grants and clock-floor resets are not yet implemented"
	switch r := m.(type) {
	case *providerv1.ChallengeRequest:
		if r.GetPurpose() == providerv1.ChallengePurpose_CHALLENGE_PURPOSE_RESET && !mutationOff(guardResetChallengeRefused) {
			return mismatch(RuleFencingReserved, "ChallengeRequest names the reserved purpose %s"+notYet, r.GetPurpose())
		}
	case *providerv1.ActivateRequest:
		if n := len(r.GetAfterOpId()); n != 0 && n != MaxInheritedCursorLen {
			return mismatch(RuleMalformedField, "after_op_id is %d bytes, not 0 or %d", n, MaxInheritedCursorLen)
		}
	case *providerv1.AdminRequest:
		return mismatch(RuleFencingReserved, "%s is reserved"+notYet, m.ProtoReflect().Descriptor().Name())
	}
	return nil
}

// checkEpochHolderAt refuses, at FencingGrantVersion, a grant whose epoch
// (8) has an all-zero holder: that holder marks only the epoch a host
// initialises at enrolment, which no manager term holds. It is allowed in
// ledger_hw_acked, which may acknowledge exactly that epoch.
func checkEpochHolderAt(b *providerv1.GrantBody, version uint32) *Refusal {
	if version != FencingGrantVersion || mutationOff(guardEpochHolderNonzero) {
		return nil
	}
	for _, x := range b.GetEpoch().GetHolder() {
		if x != 0 {
			return nil
		}
	}
	return mismatch(RuleMalformedField, "epoch.holder is all zero in a version %d grant", FencingGrantVersion)
}

// checkAuthorityCommonV3 checks what the version 3 authority grant kinds
// share: the common fields (1 to 8, 30 and 31), no operation or
// administrative field and reset_floor (28) unset. A ceremony_record_digest
// (29) is allowed only where ceremony is set (ATTEST and ACTIVATE, which
// carry the record beside the grant), as exactly CeremonyRecordDigestLen
// bytes; any other kind that names one is refused rather than read as if it
// named none. what names the kind in errors.
func checkAuthorityCommonV3(b *providerv1.GrantBody, what string, ceremony bool) *Refusal {
	if r := checkCommonFields(b); r != nil {
		return r
	}
	if r := checkEpochHolderAt(b, FencingGrantVersion); r != nil {
		return r
	}
	if r := checkNoOperationOrAdminFields(b, what); r != nil {
		return r
	}
	if b.GetResetFloor() != nil {
		return mismatch(RuleFieldNotForKind, "reset_floor (28) is set in %s", what)
	}
	switch n := len(b.GetCeremonyRecordDigest()); {
	case n == 0:
	case !ceremony && !mutationOff(guardCeremonyDigestRefused):
		return mismatch(RuleFieldNotForKind, "ceremony_record_digest (29) is set in %s", what)
	case ceremony && n != CeremonyRecordDigestLen:
		return mismatch(RuleMalformedField, "ceremony_record_digest is %d bytes, not %d", n, CeremonyRecordDigestLen)
	}
	return nil
}

// checkAttestFencingFields checks the host-scoped fencing fields of a
// version 3 attestation grant: eal_seq (26) and issued_floor (35) at least
// 1, and ledger_hw_acked (36) set with a counter of at least 1 and a 16-byte
// holder (all zero for an epoch initialised at enrolment).
func checkAttestFencingFields(b *providerv1.GrantBody) *Refusal {
	if mutationOff(guardAttestFencingFields) {
		return nil
	}
	if b.GetEalSeq() == 0 {
		return mismatch(RuleCounterZero, "eal_seq is 0 in a version %d attestation grant", FencingGrantVersion)
	}
	if b.GetIssuedFloor() == 0 {
		return mismatch(RuleCounterZero, "issued_floor is 0 in a version %d attestation grant", FencingGrantVersion)
	}
	return checkEpoch(b.GetLedgerHwAcked(), "ledger_hw_acked")
}

// CheckActivateBody applies every rule that a GRANT_KIND_ACTIVATE body at
// FencingGrantVersion must satisfy on its own: the common fields (1 to 8, 30
// and 31) set, counters at least 1 and lengths exact; eal_seq (26) at least
// 1; attestation_id (34) of AttestationIDLen bytes (the host's current
// attestation session); and every other field unset: the challenge nonce,
// the ledger fields 32 and 33, reset_floor, issued_floor and
// ledger_hw_acked. A ceremony_record_digest, when set, is
// CeremonyRecordDigestLen bytes (the record travels beside the grant). A
// release build refuses every body (FencingGrantVersion is not implemented
// there).
func CheckActivateBody(b *providerv1.GrantBody) *Refusal {
	if r := walkMessage(b.ProtoReflect(), "GrantBody"); r != nil {
		return r
	}
	if !FencingCompiled || b.GetGrantVersion() != FencingGrantVersion {
		return versionNotImplemented(b.GetGrantVersion())
	}
	if b.GetGrantKind() != providerv1.GrantKind_GRANT_KIND_ACTIVATE {
		return mismatch(RuleGrantKind, "grant_kind %s is not an activation grant", b.GetGrantKind())
	}
	if r := checkAuthorityCommonV3(b, "an activation grant", true); r != nil {
		return r
	}
	if len(b.GetSingleUseNonce()) > 0 {
		return mismatch(RuleFieldNotForKind, "single_use_nonce is set in an activation grant")
	}
	if b.GetLedger() != nil || b.GetLedgerCheckpoint() != nil {
		return mismatch(RuleFieldNotForKind, "ledger or ledger_checkpoint is set in an activation grant")
	}
	if b.GetIssuedFloor() != 0 || b.GetLedgerHwAcked() != nil {
		return mismatch(RuleFieldNotForKind, "issued_floor or ledger_hw_acked is set in an activation grant")
	}
	if !mutationOff(guardActivateFields) {
		if b.GetEalSeq() == 0 {
			return mismatch(RuleCounterZero, "eal_seq is 0 in an activation grant")
		}
		if len(b.GetAttestationId()) != AttestationIDLen {
			return mismatch(RuleMalformedField, "attestation_id is %d bytes, not %d", len(b.GetAttestationId()), AttestationIDLen)
		}
	}
	return nil
}

// CheckTimeSyncBody applies every rule that a GRANT_KIND_TIME_SYNC body at
// FencingGrantVersion must satisfy on its own: the common fields (1 to 8, 30
// and 31) set, counters at least 1 and lengths exact, an epoch holder that is
// not all zero; single_use_nonce (24), the time challenge nonce, of
// ChallengeNonceLen bytes; and every other field unset: the operation and
// administrative fields, eal_seq, reset_floor, the ledger fields 32 and 33,
// attestation_id, issued_floor and ledger_hw_acked. A ceremony_record_digest
// is refused. A release build refuses every body (FencingGrantVersion is not
// implemented there).
func CheckTimeSyncBody(b *providerv1.GrantBody) *Refusal {
	if r := walkMessage(b.ProtoReflect(), "GrantBody"); r != nil {
		return r
	}
	if !FencingCompiled || b.GetGrantVersion() != FencingGrantVersion {
		return versionNotImplemented(b.GetGrantVersion())
	}
	if b.GetGrantKind() != providerv1.GrantKind_GRANT_KIND_TIME_SYNC {
		return mismatch(RuleGrantKind, "grant_kind %s is not a time synchronisation grant", b.GetGrantKind())
	}
	if r := checkAuthorityCommonV3(b, "a time synchronisation grant", false); r != nil {
		return r
	}
	if mutationOff(guardTimeSyncFields) {
		return nil
	}
	if len(b.GetSingleUseNonce()) != ChallengeNonceLen {
		return mismatch(RuleMalformedField, "single_use_nonce is %d bytes, not %d", len(b.GetSingleUseNonce()), ChallengeNonceLen)
	}
	switch {
	case b.GetEalSeq() != 0:
		return mismatch(RuleFieldNotForKind, "eal_seq is set in a time synchronisation grant")
	case b.GetLedger() != nil || b.GetLedgerCheckpoint() != nil:
		return mismatch(RuleFieldNotForKind, "ledger or ledger_checkpoint is set in a time synchronisation grant")
	case len(b.GetAttestationId()) != 0:
		return mismatch(RuleFieldNotForKind, "attestation_id is set in a time synchronisation grant")
	case b.GetIssuedFloor() != 0 || b.GetLedgerHwAcked() != nil:
		return mismatch(RuleFieldNotForKind, "issued_floor or ledger_hw_acked is set in a time synchronisation grant")
	}
	return nil
}
