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
	"crypto/sha256"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// GrantVersion is the grant_version a verifier implements unless configured
// otherwise (VerifierConfig.GrantVersion), and the only one the manager's
// minter issues for an operation by default.
const GrantVersion uint32 = 1

// LedgerGrantVersion is the grant_version of the host ledger protocol. A
// verifier configured for it (a per-host agent with agent API version 5,
// development builds only) accepts OPERATION grants with the version 1 field
// rules and GRANT_KIND_ATTEST grants (VerifyAuthority), and refuses version
// 1. No manager issues it yet.
const LedgerGrantVersion uint32 = 2

// FencingGrantVersion is the grant_version of host-scoped fencing. Only a
// development build implements it (FencingCompiled): there a verifier
// configured for it (a per-host agent enrolled in fencing mode) accepts
// OPERATION grants with the version 1 field rules plus a required
// attestation_id, and the authority grants of VerifyAuthority with the
// version 3 field rules (CheckActivateBody, CheckAttestBodyAt). A release
// build refuses every body that names it (RuleGrantVersion) and no verifier
// can be configured for it. No manager issues it yet.
const FencingGrantVersion uint32 = 3

// Field lengths, in bytes, of the random identifiers and digests of a version
// 1 OPERATION grant.
const (
	// IDLen is the length of install_id, enrolment_id, binding_id, op_id and
	// Epoch.holder.
	IDLen = 16
	// SaltLen is the length of the digest_salt this package draws.
	SaltLen = 32
	// MinSaltLen is the shortest digest_salt the verifier accepts.
	MinSaltLen = 16
	// DigestLen is the length of intent_digest (SHA-256).
	DigestLen = 32
)

// MaxGrantLifetime is the longest validity the grant packages mint or accept:
// not_after is defence in depth only, and never decides what a host has
// executed.
const MaxGrantLifetime = time.Hour

// IntentDigest is SHA-256(salt || request), the GrantBody.intent_digest over
// the exact request bytes.
func IntentDigest(salt, request []byte) []byte {
	h := sha256.New()
	_, _ = h.Write(salt) // hash.Hash.Write never returns an error
	_, _ = h.Write(request)
	return h.Sum(nil)
}

// DecodeRequest decodes requestBytes as the request type kind names and
// applies the verifier's request rules (no unknown fields or enum values, no
// envelope of its own, the kind's fixed field). The error never quotes the
// request.
func DecodeRequest(kind providerv1.OperationKind, requestBytes []byte) (proto.Message, error) {
	row, ok := RowFor(kind)
	if !ok {
		return nil, mismatch(RuleUnknownEnum, "kind %d is not implemented", kind)
	}
	m, refusal := DecodeRequestFor(row, requestBytes)
	if refusal != nil {
		return nil, refusal
	}
	return m, nil
}

// Size caps, checked before anything is parsed, so a refused call costs
// bounded work.
const (
	// MaxGrantBodyBytes is the largest serialised GrantBody accepted.
	MaxGrantBodyBytes = 64 << 10
	// MaxCertBytes is the largest DER certificate accepted in the chain.
	MaxCertBytes = 8 << 10
	// MaxSignatureBytes is the largest signature accepted (a DER ECDSA P-256
	// signature is at most 72 bytes).
	MaxSignatureBytes = 160
	// MaxRequestBytes is the largest serialised request accepted; it equals
	// the default gRPC receive limit.
	MaxRequestBytes = 4 << 20
)

// envelopeFieldName is the name of the operation_envelope field on every
// mutating request message.
const envelopeFieldName protoreflect.Name = "operation_envelope"

// walkMessage refuses m, or any message reachable from it through a set field,
// when it carries unknown fields or an enum value its descriptor does not
// define. what names m in the refusal.
func walkMessage(m protoreflect.Message, what string) *Refusal {
	if len(m.GetUnknown()) > 0 {
		return mismatch(RuleUnknownField, "%s carries unknown fields", what)
	}
	var refusal *Refusal
	m.Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		refusal = walkValue(fd, v, what+"."+string(fd.Name()))
		return refusal == nil
	})
	return refusal
}

// walkValue applies walkMessage's rules to one set field.
func walkValue(fd protoreflect.FieldDescriptor, v protoreflect.Value, what string) *Refusal {
	switch {
	case fd.IsList():
		l := v.List()
		for i := 0; i < l.Len(); i++ {
			if r := walkSingular(fd, l.Get(i), what); r != nil {
				return r
			}
		}
	case fd.IsMap():
		var refusal *Refusal
		v.Map().Range(func(_ protoreflect.MapKey, mv protoreflect.Value) bool {
			refusal = walkSingular(fd.MapValue(), mv, what)
			return refusal == nil
		})
		return refusal
	default:
		return walkSingular(fd, v, what)
	}
	return nil
}

// walkSingular checks one value of a singular, list or map-value field.
func walkSingular(fd protoreflect.FieldDescriptor, v protoreflect.Value, what string) *Refusal {
	switch fd.Kind() {
	case protoreflect.MessageKind, protoreflect.GroupKind:
		return walkMessage(v.Message(), what)
	case protoreflect.EnumKind:
		if fd.Enum().Values().ByNumber(v.Enum()) == nil {
			return mismatch(RuleUnknownEnum, "%s has enum value %d, which is not implemented", what, v.Enum())
		}
	}
	return nil
}

// checkEpoch refuses a missing epoch, a zero counter or a holder of the wrong
// length.
func checkEpoch(e *providerv1.Epoch, what string) *Refusal {
	if e == nil {
		return mismatch(RuleMalformedField, "%s is not set", what)
	}
	if e.GetCounter() == 0 {
		return mismatch(RuleCounterZero, "%s.counter is 0", what)
	}
	if len(e.GetHolder()) != IDLen {
		return mismatch(RuleMalformedField, "%s.holder is %d bytes, not %d", what, len(e.GetHolder()), IDLen)
	}
	return nil
}

// knownVersion reports whether version is a grant_version this package
// implements.
func knownVersion(version uint32) bool {
	return version == GrantVersion || version == LedgerGrantVersion || (version == FencingGrantVersion && FencingCompiled)
}

// versionNotImplemented is the refusal of a body whose grant_version is
// not one this package implements; the version reserved for host-scoped
// fencing says so.
func versionNotImplemented(version uint32) *Refusal {
	if version == FencingGrantVersion && FencingCompiled {
		return mismatch(RuleGrantVersion,
			"grant_version %d is host-scoped fencing, which is not yet implemented for this check or a host in identity mode", version)
	}
	if version == FencingGrantVersion {
		return mismatch(RuleGrantVersion, "grant_version %d is reserved for host-scoped fencing and not yet implemented", version)
	}
	return mismatch(RuleGrantVersion, "grant_version %d is not implemented", version)
}

// fencingFieldSet reports whether b sets a GrantBody field reserved for
// host-scoped fencing (issued_floor, ledger_hw_acked). Presence counts, not
// content: an empty Epoch is set. An issued_floor encoded explicitly as 0
// decodes as unset and is not refused (an older verifier refused it as an
// unknown field); it changes nothing a grant permits.
func fencingFieldSet(b *providerv1.GrantBody) bool {
	return b.GetIssuedFloor() != 0 || b.GetLedgerHwAcked() != nil
}

// fencingFieldRefusal is the refusal of a body that sets a field reserved
// for host-scoped fencing, at any grant_version; nil when it sets none.
func fencingFieldRefusal(b *providerv1.GrantBody) *Refusal {
	if fencingFieldSet(b) {
		return mismatch(RuleFencingReserved,
			"a field reserved for host-scoped fencing (35, 36) is set; host-scoped fencing is not yet implemented")
	}
	return nil
}

// placeholderSet reports whether b sets a field set aside for the
// authority-history protocol (eal_seq, reset_floor, ceremony_record_digest).
func placeholderSet(b *providerv1.GrantBody) bool {
	return b.GetEalSeq() != 0 || b.GetResetFloor() != nil || len(b.GetCeremonyRecordDigest()) > 0
}

// ledgerFieldSet reports whether b sets a GrantBody field reserved for the
// host ledger protocol (ledger, ledger_checkpoint, attestation_id). Presence
// counts, not content: an empty LedgerPosition is set.
func ledgerFieldSet(b *providerv1.GrantBody) bool {
	return b.GetLedger() != nil || b.GetLedgerCheckpoint() != nil || len(b.GetAttestationId()) > 0
}

// CheckOperationBody applies every rule that a version 1 OPERATION grant body
// must satisfy on its own, independent of the call it arrives with and of the
// verifier's clock and expectations. The minter runs it on every body it
// builds, so a minted grant always passes it.
func CheckOperationBody(b *providerv1.GrantBody) *Refusal {
	return CheckOperationBodyAt(b, GrantVersion)
}

// CheckOperationBodyAt is CheckOperationBody for an OPERATION grant at
// grant_version version (GrantVersion, LedgerGrantVersion or, in a
// development build, FencingGrantVersion): the body must name exactly that
// version, and the field rules are those of version 1 at each (the ledger
// fields 32 and 33 are unset in an OPERATION grant at every version), except
// that at FencingGrantVersion attestation_id (34) is required, of
// AttestationIDLen bytes: the attestation session the operation is accepted
// into. Any other version refuses every body.
func CheckOperationBodyAt(b *providerv1.GrantBody, version uint32) *Refusal {
	if r := walkMessage(b.ProtoReflect(), "GrantBody"); r != nil {
		return r
	}
	if b.GetGrantVersion() == 0 {
		return mismatch(RuleGrantVersion, "grant_version is 0")
	}
	if !knownVersion(version) || b.GetGrantVersion() != version {
		return versionNotImplemented(b.GetGrantVersion())
	}
	if b.GetGrantKind() == providerv1.GrantKind_GRANT_KIND_UNSPECIFIED {
		return mismatch(RuleUnspecifiedEnum, "grant_kind is UNSPECIFIED")
	}
	if b.GetGrantKind() != providerv1.GrantKind_GRANT_KIND_OPERATION {
		return mismatch(RuleGrantKind, "grant_kind %s is not an operation grant", b.GetGrantKind())
	}
	if b.GetKind() == providerv1.OperationKind_OPERATION_KIND_UNSPECIFIED {
		return mismatch(RuleUnspecifiedEnum, "kind is UNSPECIFIED")
	}
	if _, ok := RowFor(b.GetKind()); !ok {
		return mismatch(RuleUnknownEnum, "kind %d is not implemented", b.GetKind())
	}
	// Fields 35 and 36 are reserved for host-scoped fencing.
	if r := fencingFieldRefusal(b); r != nil {
		return r
	}
	// Fields 26, 28 and 29 are unset at versions 1 and 2.
	if placeholderSet(b) {
		return mismatch(RulePlaceholderSet, "a field set aside at grant_version 1 (26, 28, 29) is set")
	}
	// At version 3 an OPERATION grant names the attestation session it is
	// for (34); the other ledger fields stay unset.
	if version == FencingGrantVersion {
		if len(b.GetAttestationId()) != AttestationIDLen && !mutationOff(guardOperationSessionRequired) {
			return mismatch(RuleMalformedField, "attestation_id is %d bytes, not %d", len(b.GetAttestationId()), AttestationIDLen)
		}
		if b.GetLedger() != nil || b.GetLedgerCheckpoint() != nil {
			return mismatch(RuleFieldNotForKind, "a host ledger field (32, 33) is set in an OPERATION grant")
		}
	} else if ledgerFieldSet(b) {
		// Fields 32 to 34 belong to the host ledger protocol's authority
		// grants and are unset in an OPERATION grant at versions 1 and 2,
		// so a body that sets any is refused rather than read as if it did
		// not.
		if version == GrantVersion {
			return mismatch(RulePlaceholderSet, "a field reserved at grant_version 1 (32, 33, 34) is set")
		}
		return mismatch(RuleFieldNotForKind, "a host ledger field (32, 33, 34) is set in an OPERATION grant")
	}
	// Fields 20 to 25 belong to ADMIN and ENROL grants.
	if b.GetTargetNamespace() != "" || b.GetRequestUid() != "" || b.GetAction() != "" ||
		len(b.GetSpecDigest()) > 0 || len(b.GetSingleUseNonce()) > 0 || b.GetPrecondition() != nil {
		return mismatch(RuleFieldNotForKind, "an administrative field (20-25) is set in an OPERATION grant")
	}
	if b.GetAuthorityGeneration() == 0 {
		return mismatch(RuleCounterZero, "authority_generation is 0")
	}
	if b.GetAttempt() == 0 {
		return mismatch(RuleCounterZero, "attempt is 0")
	}
	if r := checkEpoch(b.GetEpoch(), "epoch"); r != nil {
		return r
	}
	if r := checkEpochHolderAt(b, version); r != nil {
		return r
	}
	if r := checkEpoch(b.GetMintEpoch(), "mint_epoch"); r != nil {
		return r
	}
	for _, f := range []struct {
		name string
		got  []byte
	}{
		{"install_id", b.GetInstallId()},
		{"enrolment_id", b.GetEnrolmentId()},
		{"binding_id", b.GetBindingId()},
		{"op_id", b.GetOpId()},
	} {
		if len(f.got) != IDLen {
			return mismatch(RuleMalformedField, "%s is %d bytes, not %d", f.name, len(f.got), IDLen)
		}
	}
	if len(b.GetDigestSalt()) < MinSaltLen {
		return mismatch(RuleMalformedField, "digest_salt is %d bytes, fewer than %d", len(b.GetDigestSalt()), MinSaltLen)
	}
	if len(b.GetIntentDigest()) != DigestLen {
		return mismatch(RuleMalformedField, "intent_digest is %d bytes, not %d", len(b.GetIntentDigest()), DigestLen)
	}
	for _, f := range []struct{ name, got string }{
		{"provider_uid", b.GetProviderUid()},
		{"host_id", b.GetHostId()},
		{"vm_uid", b.GetVmUid()},
	} {
		if f.got == "" {
			return mismatch(RuleMalformedField, "%s is empty", f.name)
		}
	}
	for _, ts := range []struct {
		name string
		set  bool
		err  error
	}{
		{"issued_at", b.GetIssuedAt() != nil, b.GetIssuedAt().CheckValid()},
		{"not_after", b.GetNotAfter() != nil, b.GetNotAfter().CheckValid()},
	} {
		if !ts.set || ts.err != nil {
			return mismatch(RuleMalformedField, "%s is not set or not a valid timestamp", ts.name)
		}
	}
	if !b.GetIssuedAt().AsTime().Before(b.GetNotAfter().AsTime()) {
		return mismatch(RuleMalformedField, "issued_at is not before not_after")
	}
	return nil
}

// DecodeRequestFor decodes requestBytes as the request type row names and
// applies the request rules: no unknown fields or enum values anywhere in it,
// no operation_envelope of its own, and the kind's fixed field.
func DecodeRequestFor(row KindRow, requestBytes []byte) (proto.Message, *Refusal) {
	m := row.NewRequest()
	if m == nil {
		return nil, mismatch(RuleUnknownEnum, "the kind row names no request type")
	}
	if err := proto.Unmarshal(requestBytes, m); err != nil {
		// The decode error can quote request content; it is not returned.
		return nil, mismatch(RuleMalformedRequest, "request does not decode as %s", row.RequestType())
	}
	if fd := m.ProtoReflect().Descriptor().Fields().ByName(envelopeFieldName); fd != nil && m.ProtoReflect().Has(fd) {
		return nil, mismatch(RuleInnerEnvelope, "the decoded %s carries an operation_envelope", row.RequestType())
	}
	if r := walkMessage(m.ProtoReflect(), string(row.RequestType())); r != nil {
		return nil, r
	}
	if row.FixedPowerOp != providerv1.PowerOp_POWER_OP_UNSPECIFIED {
		pr, ok := m.(*providerv1.PowerRequest)
		if !ok || pr.GetOp() != row.FixedPowerOp {
			return nil, mismatch(RuleFixedField, "kind %s needs op %s", row.Kind, row.FixedPowerOp)
		}
	}
	return m, nil
}
