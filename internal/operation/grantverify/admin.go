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
	"slices"

	"google.golang.org/protobuf/proto"

	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// Administrative grants (GRANT_KIND_ADMIN) at FencingGrantVersion: one host's
// part of an approved recovery request, delivered by HostAuthority Admin to
// a host in fencing mode (development builds only).

// The administrative actions a version 3 ADMIN grant may name.
const (
	// AdminActionQuarantine: the host quarantines the operation store the
	// grant's precondition names.
	AdminActionQuarantine = "quarantine"
	// AdminActionJumpApproval: the host may activate once at the grant's
	// epoch beyond its activation jump bound; the request carries the host
	// action record that authorises it.
	AdminActionJumpApproval = "jump_approval"
)

// Bounds of an administrative grant's fields.
const (
	// SpecDigestLen is the length of an approved request's spec digest.
	SpecDigestLen = 32
	// maxAdminRequestUID bounds request_uid (a Kubernetes uid).
	maxAdminRequestUID = 253
	// maxAdminNamespace bounds target_namespace (a Kubernetes namespace).
	maxAdminNamespace = 63
)

// RuleAdminRecord is the rule of an administrative grant whose host action
// record is missing, unnamed, or does not verify or match the grant
// (GRANT_MISMATCH, or GRANT_UNAUTHENTICATED for its signature).
const RuleAdminRecord Rule = "admin_record"

// adminActions is the closed set of administrative actions.
var adminActions = []string{AdminActionQuarantine, AdminActionJumpApproval}

// AdminGrant is what a verified version 3 administrative grant asks of the
// host.
type AdminGrant struct {
	// Action is AdminActionQuarantine or AdminActionJumpApproval.
	Action string
	// RequestUID is the approved request the grant executes.
	RequestUID string
	// SpecDigest is the request's 32-byte spec digest.
	SpecDigest []byte
	// StoreID is the 16-byte operation store the grant requires.
	StoreID []byte
	// SingleUseNonce is the grant's 16-byte single-use nonce.
	SingleUseNonce []byte
	// TargetCounter is, for a jump approval, the epoch counter the host may
	// activate at (the grant's epoch counter); 0 otherwise.
	TargetCounter uint64
	// RecordDigest is, for a jump approval, the SHA-256 digest of the host
	// action record's body; nil otherwise.
	RecordDigest []byte
}

// CheckAdminBody applies every rule that a GRANT_KIND_ADMIN body at
// FencingGrantVersion must satisfy on its own: the common fields (1 to 8, 30
// and 31) set, counters at least 1 and lengths exact, an epoch holder that is
// not all zero; target_namespace (20) of 1 to 63 bytes, request_uid (21) of
// 1 to 253 bytes, action (22) one of the administrative actions, spec_digest
// (23) of SpecDigestLen bytes, single_use_nonce (24) of IDLen bytes,
// precondition (25) naming exactly a 16-byte store_id, eal_seq (26) at least
// 1; a ceremony_record_digest (29) of CeremonyRecordDigestLen bytes exactly
// for a jump approval and unset for a quarantine; and every other field
// unset: the operation fields, reset_floor, the ledger fields 32 and 33,
// attestation_id, issued_floor and ledger_hw_acked. A release build refuses
// every body (FencingGrantVersion is not implemented there).
func CheckAdminBody(b *providerv1.GrantBody) *Refusal {
	if r := walkMessage(b.ProtoReflect(), "GrantBody"); r != nil {
		return r
	}
	if !FencingCompiled || b.GetGrantVersion() != FencingGrantVersion {
		return versionNotImplemented(b.GetGrantVersion())
	}
	if b.GetGrantKind() != providerv1.GrantKind_GRANT_KIND_ADMIN {
		return mismatch(RuleGrantKind, "grant_kind %s is not an administrative grant", b.GetGrantKind())
	}
	if r := checkCommonFields(b); r != nil {
		return r
	}
	if r := checkEpochHolderAt(b, FencingGrantVersion); r != nil {
		return r
	}
	if r := checkNoOperationFields(b, "an administrative grant"); r != nil {
		return r
	}
	switch {
	case b.GetResetFloor() != nil:
		return mismatch(RuleFieldNotForKind, "reset_floor (28) is set in an administrative grant")
	case b.GetLedger() != nil || b.GetLedgerCheckpoint() != nil:
		return mismatch(RuleFieldNotForKind, "ledger or ledger_checkpoint is set in an administrative grant")
	case len(b.GetAttestationId()) != 0:
		return mismatch(RuleFieldNotForKind, "attestation_id is set in an administrative grant")
	case b.GetIssuedFloor() != 0 || b.GetLedgerHwAcked() != nil:
		return mismatch(RuleFieldNotForKind, "issued_floor or ledger_hw_acked is set in an administrative grant")
	}
	if r := checkAdminFields(b); r != nil {
		return r
	}
	if r := checkAdminPrecondition(b.GetPrecondition()); r != nil {
		return r
	}
	n := len(b.GetCeremonyRecordDigest())
	if mutationOff(guardAdminRecordPaired) {
		if n != 0 && n != CeremonyRecordDigestLen {
			return mismatch(RuleMalformedField, "ceremony_record_digest is %d bytes, not %d", n, CeremonyRecordDigestLen)
		}
		return nil
	}
	switch b.GetAction() {
	case AdminActionJumpApproval:
		if n != CeremonyRecordDigestLen {
			return mismatch(RuleAdminRecord, "a jump approval names no %d-byte host action record digest (it has %d bytes)",
				CeremonyRecordDigestLen, n)
		}
	default:
		if n != 0 {
			return mismatch(RuleFieldNotForKind, "ceremony_record_digest (29) is set in a %s grant", b.GetAction())
		}
	}
	return nil
}

// checkAdminFields checks the administrative fields 20 to 24 and eal_seq.
func checkAdminFields(b *providerv1.GrantBody) *Refusal {
	if mutationOff(guardAdminFields) {
		return nil
	}
	switch ns, uid := b.GetTargetNamespace(), b.GetRequestUid(); {
	case ns == "" || len(ns) > maxAdminNamespace:
		return mismatch(RuleMalformedField, "target_namespace is %d bytes, not 1 to %d", len(ns), maxAdminNamespace)
	case uid == "" || len(uid) > maxAdminRequestUID:
		return mismatch(RuleMalformedField, "request_uid is %d bytes, not 1 to %d", len(uid), maxAdminRequestUID)
	case !slices.Contains(adminActions, b.GetAction()):
		return mismatch(RuleFieldNotForKind, "action %q is not an administrative action this verifier implements", b.GetAction())
	case len(b.GetSpecDigest()) != SpecDigestLen:
		return mismatch(RuleMalformedField, "spec_digest is %d bytes, not %d", len(b.GetSpecDigest()), SpecDigestLen)
	case len(b.GetSingleUseNonce()) != IDLen:
		return mismatch(RuleMalformedField, "single_use_nonce is %d bytes, not %d", len(b.GetSingleUseNonce()), IDLen)
	case b.GetEalSeq() == 0:
		return mismatch(RuleCounterZero, "eal_seq is 0 in an administrative grant")
	}
	return nil
}

// checkAdminPrecondition checks that p names exactly a 16-byte store_id:
// both administrative actions require it, and neither defines another
// precondition field.
func checkAdminPrecondition(p *providerv1.GrantPrecondition) *Refusal {
	if mutationOff(guardAdminPrecondition) {
		return nil
	}
	switch {
	case p == nil || len(p.GetStoreId()) != IDLen:
		return mismatch(RuleMalformedField, "precondition.store_id is %d bytes, not %d", len(p.GetStoreId()), IDLen)
	case p.GetSeq() != 0 || len(p.GetHead()) != 0 || len(p.GetQuarantineId()) != 0 || p.GetClockFloor() != nil:
		return mismatch(RuleFieldNotForKind, "a precondition field other than store_id is set in an administrative grant")
	}
	return nil
}

// checkNoOperationFields refuses a body that sets an operation field (10 to
// 18). what names the kind in errors.
func checkNoOperationFields(b *providerv1.GrantBody, what string) *Refusal {
	if b.GetVmUid() != "" || len(b.GetBindingId()) > 0 || len(b.GetOpId()) > 0 ||
		b.GetKind() != providerv1.OperationKind_OPERATION_KIND_UNSPECIFIED || b.GetAttempt() != 0 ||
		len(b.GetIntentDigest()) > 0 || len(b.GetDigestSalt()) > 0 || b.GetMintEpoch() != nil || b.GetExpectKnown() {
		return mismatch(RuleFieldNotForKind, "an operation field (10-18) is set in %s", what)
	}
	return nil
}

// checkAdminRecord pairs the host action record an AdminRequest carries with
// the record digest its grant b names, verifies the record against issuer
// and the grant, and returns what the grant asks (the body rules,
// CheckAdminBody, have passed). A quarantine carries no record; a jump
// approval carries exactly the record its grant names: a signed
// EAL_RECORD_KIND_HOST_ACTION record of the grant's installation, Provider,
// authority generation, host, enrolment, request and spec digest, whose
// payload names the jump approval, the grant's precondition store and the
// grant's epoch counter as its target counter.
func checkAdminRecord(req *providerv1.AdminRequest, b *providerv1.GrantBody, issuer *x509.Certificate) (*AdminGrant, *Refusal) {
	out := &AdminGrant{Action: b.GetAction(), RequestUID: b.GetRequestUid(), SpecDigest: bytes.Clone(b.GetSpecDigest()),
		StoreID: bytes.Clone(b.GetPrecondition().GetStoreId()), SingleUseNonce: bytes.Clone(b.GetSingleUseNonce())}
	blob, digest := req.GetAuthorityRecord(), b.GetCeremonyRecordDigest()
	switch {
	case blob == nil && len(digest) == 0:
		return out, nil
	case blob == nil:
		return nil, mismatch(RuleAdminRecord, "the grant names a host action record the request does not carry")
	case len(digest) == 0:
		return nil, mismatch(RuleAdminRecord, "the request carries a host action record the grant does not name")
	}
	body := blob.GetBody()
	if blob.GetBodyType() != CeremonyRecordBodyType || len(body) == 0 || len(body) > maxCeremonyRecordBytes {
		return nil, mismatch(RuleAdminRecord, "the host action record is not an authority log record within the size cap")
	}
	sum := sha256.Sum256(body)
	if !bytes.Equal(sum[:], digest) && !mutationOff(guardAdminRecordDigest) {
		return nil, mismatch(RuleAdminRecord, "the host action record is not the one the grant names")
	}
	if r := checkCeremonySigner(blob, issuer); r != nil {
		return nil, &Refusal{Reason: r.Reason, Rule: RuleAdminRecord, detail: r.detail}
	}
	m := &providerv1.EALRecord{}
	if err := proto.Unmarshal(body, m); err != nil {
		return nil, mismatch(RuleAdminRecord, "the host action record's body does not decode")
	}
	if r := walkMessage(m.ProtoReflect(), "EALRecord"); r != nil {
		return nil, r
	}
	if r := checkHostActionRecord(m, b); r != nil {
		return nil, r
	}
	out.TargetCounter, out.RecordDigest = m.GetHostAction().GetTargetCounter(), sum[:]
	return out, nil
}

// checkHostActionRecord checks the decoded host action record m against the
// grant b.
func checkHostActionRecord(m *providerv1.EALRecord, b *providerv1.GrantBody) *Refusal {
	p := m.GetHostAction()
	switch {
	case m.GetRecordVersion() != ceremonyRecordVersion:
		return mismatch(RuleAdminRecord, "host action record version %d is not %d", m.GetRecordVersion(), ceremonyRecordVersion)
	case !bytes.Equal(m.GetInstallId(), b.GetInstallId()) || m.GetProviderUid() != b.GetProviderUid():
		return mismatch(RuleAdminRecord, "the host action record is for another installation or Provider")
	case m.GetAuthorityGeneration() != b.GetAuthorityGeneration():
		return mismatch(RuleAdminRecord, "the host action record is signed under generation %d, not the grant's %d",
			m.GetAuthorityGeneration(), b.GetAuthorityGeneration())
	case (m.GetKind() != providerv1.EALRecordKind_EAL_RECORD_KIND_HOST_ACTION || p == nil || p.GetAction() != AdminActionJumpApproval) &&
		!mutationOff(guardAdminRecordKind):
		return mismatch(RuleAdminRecord, "the record is not a jump approval's host action record")
	}
	if mutationOff(guardAdminRecordBinding) {
		return nil
	}
	switch {
	case m.GetHostId() != b.GetHostId() || !bytes.Equal(m.GetEnrolmentId(), b.GetEnrolmentId()):
		return mismatch(RuleAdminRecord, "the host action record is for another host or enrolment")
	case m.GetRequestUid() != b.GetRequestUid() || !bytes.Equal(m.GetSpecDigest(), b.GetSpecDigest()):
		return mismatch(RuleAdminRecord, "the host action record executes another request")
	case !bytes.Equal(p.GetStoreId(), b.GetPrecondition().GetStoreId()):
		return mismatch(RuleAdminRecord, "the host action record names another operation store")
	case p.GetTargetCounter() != b.GetEpoch().GetCounter():
		return mismatch(RuleAdminRecord, "the host action record's target counter %d is not the grant's epoch counter %d",
			p.GetTargetCounter(), b.GetEpoch().GetCounter())
	}
	return nil
}
