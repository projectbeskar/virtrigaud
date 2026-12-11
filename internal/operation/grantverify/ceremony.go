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
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"crypto/x509"
	"encoding/binary"
	"slices"

	"google.golang.org/protobuf/proto"

	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// Ceremony records at grant version 3 (host-scoped fencing, development
// builds). An attestation or activation grant that moves a host across a
// restore ceremony names, in ceremony_record_digest (29), the SHA-256 digest
// of the body of the authority log record that lets the host accept the
// larger jump, and the request carries that record (authority_record) as a
// SignedBlob. The verifier checks the record on its own, holding no state:
// signed by the very issuer that certifies the grant's leaf, in that issuer's
// authority log role, for the grant's installation, Provider and authority
// generation, and of one of the two kinds a ceremony leaves in a Provider's
// log: the restore record that opens incarnation g of a restored Provider's
// log (sequence 1), or the generation advance to g of every other Provider's
// log. What the record allows (the larger generation and epoch jumps) and
// whether it was applied before are the host's to judge.

// Ceremony record constants.
const (
	// CeremonyRecordDigestLen is the length of ceremony_record_digest.
	CeremonyRecordDigestLen = 32
	// CeremonyGenerationMargin is the generation margin a ceremony that did
	// not verify its authority log head current takes: a host accepts a
	// generation jump of up to CeremonyGenerationMargin + 1 +
	// GenerationJumpBound with such a record.
	CeremonyGenerationMargin uint64 = 256
	// CeremonyCounterRegionShift places generation g's counter region at
	// g << CeremonyCounterRegionShift: a restore record's counter floor lies
	// in its generation's region.
	CeremonyCounterRegionShift = 40
	// ceremonyRecordDomainSeparator starts the signature input of every
	// authority log record (the record signer's framing).
	ceremonyRecordDomainSeparator = "virtrigaud.authority-signed.v1\x00"
	// CeremonyRecordBodyType is the body type of an authority log record.
	CeremonyRecordBodyType = "provider.v1.EALRecord"
	// maxCeremonyRecordBytes bounds a record body.
	maxCeremonyRecordBytes = 1 << 20
	// ceremonyRecordVersion is the record_version this build reads.
	ceremonyRecordVersion = 1
	// ceremonyActionRestore and ceremonyActionSiteRestore are the restore
	// actions this build applies: a site restore also puts the host into
	// restored mode.
	ceremonyActionRestore     = "authority_restore"
	ceremonyActionSiteRestore = "site_restore"
	// maxCeremonyTails bounds a restore record's acknowledged tails.
	maxCeremonyTails = 64
	// maxCeremonyTailEntries bounds the keys and the revocations of one
	// acknowledged tail.
	maxCeremonyTailEntries = 1 << 16
	// maxCeremonyRequestUID bounds a request uid.
	maxCeremonyRequestUID = 253
	// maxCeremonyGeneration is the first authority generation no record
	// may name.
	maxCeremonyGeneration = uint64(1) << 23
)

// RuleCeremonyRecord is the rule of a ceremony record that does not verify,
// or of a grant and a record that do not belong together.
const RuleCeremonyRecord Rule = "ceremony_record"

// CeremonyKind is the kind of a verified ceremony record.
type CeremonyKind int

const (
	// CeremonyRestore: the restore record opening incarnation g of a
	// restored Provider's log.
	CeremonyRestore CeremonyKind = iota + 1
	// CeremonyAdvance: the generation advance to g of another Provider's
	// log.
	CeremonyAdvance
)

// CeremonyTail is one acknowledged tail of a restore record: the exact keys
// of an older incarnation after a head that the ceremony found.
type CeremonyTail struct {
	// Generation is the incarnation the keys lie in.
	Generation uint64
	// AfterSeq is the sequence number the keys follow.
	AfterSeq uint64
	// LastSeq is the last key's sequence number.
	LastSeq uint64
	// Seqs are exactly the keys acknowledged, ascending, the last LastSeq.
	Seqs []uint64
	// AfterGeneration is the authority generation of the record at
	// AfterSeq (0: not known).
	AfterGeneration uint64
	// MaxGeneration is the highest authority generation a valid record in
	// the range was signed under (0: none read).
	MaxGeneration uint64
	// RevokedEnrolmentIDs are the valid revocations found there.
	RevokedEnrolmentIDs [][]byte
}

// CeremonyRecord is a verified ceremony record.
type CeremonyRecord struct {
	// Kind is the record's kind.
	Kind CeremonyKind
	// Digest is the SHA-256 digest of the record's body (the grant's
	// ceremony_record_digest).
	Digest []byte
	// ProviderUID is the Provider whose log holds the record (the grant's).
	ProviderUID string
	// Generation is the authority generation the ceremony moved to (the
	// grant's authority_generation).
	Generation uint64
	// RequestUID is the approved request the ceremony executed.
	RequestUID string
	// VerifiedCurrent reports that the ceremony verified the log head
	// current (no margin taken).
	VerifiedCurrent bool
	// SiteRestore reports a restore record of a site restore: the host's
	// own store was restored with the site, so its continuity is not
	// trusted (restored mode).
	SiteRestore bool
	// CounterFloor is a restore record's counter floor (0 for an advance).
	CounterFloor uint64
	// OldHeadIncarnation and OldHeadSeq are a restore record's old head:
	// the position of the last record of the incarnation the new one chains
	// to (0 for an advance).
	OldHeadIncarnation, OldHeadSeq uint64
	// OldHeadGeneration is the authority generation the old head record was
	// signed under, at least OldHeadIncarnation (0 for an advance).
	OldHeadGeneration uint64
	// Tails are a restore record's acknowledged tails.
	Tails []CeremonyTail
}

// authorityRecordOf returns the ceremony record a host authority request
// carries (nil when none, or for a request that never carries one).
func authorityRecordOf(req proto.Message) *providerv1.SignedBlob {
	switch r := req.(type) {
	case *providerv1.AttestRequest:
		return r.GetAuthorityRecord()
	case *providerv1.ActivateRequest:
		return r.GetAuthorityRecord()
	}
	return nil
}

// checkCeremony pairs the ceremony record a request carries with the grant
// body b whose chain's issuer is issuer: none with no digest; otherwise
// verifyCeremonyRecord.
func checkCeremony(req proto.Message, b *providerv1.GrantBody, issuer *x509.Certificate) (*CeremonyRecord, *Refusal) {
	blob := authorityRecordOf(req)
	digest := b.GetCeremonyRecordDigest()
	if !mutationOff(guardCeremonyRecordPaired) {
		switch {
		case blob == nil && len(digest) == 0:
			return nil, nil
		case blob == nil:
			return nil, mismatch(RuleCeremonyRecord, "the grant names a ceremony record the request does not carry")
		case len(digest) == 0:
			return nil, mismatch(RuleCeremonyRecord, "the request carries a ceremony record the grant does not name")
		}
	} else if blob == nil {
		return nil, nil
	}
	return verifyCeremonyRecord(blob, b, issuer)
}

// ceremonySignatureInput frames body for the authority record signature:
// the domain separator, the body type's length (2 bytes, big-endian), the
// body type, the body's length (4 bytes, big-endian) and the body.
func ceremonySignatureInput(body []byte) []byte {
	m := make([]byte, 0, len(ceremonyRecordDomainSeparator)+2+len(CeremonyRecordBodyType)+4+len(body))
	m = append(m, ceremonyRecordDomainSeparator...)
	m = binary.BigEndian.AppendUint16(m, uint16(len(CeremonyRecordBodyType)))
	m = append(m, CeremonyRecordBodyType...)
	m = binary.BigEndian.AppendUint32(m, uint32(len(body))) // #nosec G115 -- bounded by maxCeremonyRecordBytes
	return append(m, body...)
}

// CeremonyRecordSignatureInput is the signature input of an authority log
// record body (exported so that the framing can be checked against the
// record signer's).
func CeremonyRecordSignatureInput(body []byte) []byte { return ceremonySignatureInput(body) }

// verifyCeremonyRecord verifies blob as the ceremony record the grant body b
// names, b's chain's issuer being issuer, in this order:
//
//  1. a SignedBlob of the authority log record body type, its body at most
//     1 MiB, whose SHA-256 digest is b's ceremony_record_digest;
//  2. signed (a low-S ECDSA P-256 signature over the authority record
//     framing) by issuer itself (the signer certificate is the grant's
//     issuer, byte for byte), which carries the authority log role;
//  3. a body that decodes with no unknown field or enum value, at the record
//     version this build reads, for b's installation and Provider, signed
//     under b's authority generation;
//  4. a restore record (kind ceremony, action authority_restore or
//     site_restore, the latter reported as SiteRestore) at
//     sequence 1 of incarnation g, with an old head in an older incarnation,
//     a counter floor in generation g's counter region, a request, and
//     well-formed acknowledged tails; or a generation advance to g naming its
//     request; where g is b's authority generation.
func verifyCeremonyRecord(blob *providerv1.SignedBlob, b *providerv1.GrantBody, issuer *x509.Certificate) (*CeremonyRecord, *Refusal) {
	body := blob.GetBody()
	if blob.GetBodyType() != CeremonyRecordBodyType || len(body) == 0 || len(body) > maxCeremonyRecordBytes {
		return nil, mismatch(RuleCeremonyRecord, "the ceremony record is not an authority log record within the size cap")
	}
	if len(b.GetCeremonyRecordDigest()) != CeremonyRecordDigestLen {
		return nil, mismatch(RuleMalformedField, "ceremony_record_digest is %d bytes, not %d", len(b.GetCeremonyRecordDigest()),
			CeremonyRecordDigestLen)
	}
	sum := sha256.Sum256(body)
	if !bytes.Equal(sum[:], b.GetCeremonyRecordDigest()) && !mutationOff(guardCeremonyRecordDigest) {
		return nil, mismatch(RuleCeremonyRecord, "the ceremony record is not the one the grant names")
	}
	if r := checkCeremonySigner(blob, issuer); r != nil {
		return nil, r
	}
	m := &providerv1.EALRecord{}
	if err := proto.Unmarshal(body, m); err != nil {
		return nil, mismatch(RuleCeremonyRecord, "the ceremony record's body does not decode")
	}
	if r := walkMessage(m.ProtoReflect(), "EALRecord"); r != nil {
		return nil, r
	}
	g := b.GetAuthorityGeneration()
	switch {
	case m.GetRecordVersion() != ceremonyRecordVersion:
		return nil, mismatch(RuleCeremonyRecord, "ceremony record version %d is not %d", m.GetRecordVersion(), ceremonyRecordVersion)
	case !bytes.Equal(m.GetInstallId(), b.GetInstallId()):
		return nil, mismatch(RuleCeremonyRecord, "the ceremony record names another installation")
	case m.GetProviderUid() != b.GetProviderUid() && !mutationOff(guardCeremonyRecordProvider):
		return nil, mismatch(RuleCeremonyRecord, "the ceremony record is for another Provider's log")
	case (m.GetAuthorityGeneration() != g || g == 0 || g >= maxCeremonyGeneration) && !mutationOff(guardCeremonyRecordGeneration):
		return nil, mismatch(RuleCeremonyRecord, "the ceremony record is signed under generation %d, not the grant's %d",
			m.GetAuthorityGeneration(), g)
	}
	out := &CeremonyRecord{Digest: sum[:], ProviderUID: m.GetProviderUid(), Generation: g}
	switch m.GetKind() {
	case providerv1.EALRecordKind_EAL_RECORD_KIND_CEREMONY:
		if r := ceremonyRestoreOf(m, g, out); r != nil {
			return nil, r
		}
	case providerv1.EALRecordKind_EAL_RECORD_KIND_GENERATION_ADVANCE:
		a := m.GetGenerationAdvance()
		if a == nil || (a.GetGeneration() != g && !mutationOff(guardCeremonyRecordGeneration)) {
			return nil, mismatch(RuleCeremonyRecord, "the generation advance does not move to the grant's generation %d", g)
		}
		out.Kind, out.RequestUID, out.VerifiedCurrent = CeremonyAdvance, a.GetCauseRequestUid(), a.GetVerifiedCurrent()
	default:
		return nil, mismatch(RuleCeremonyRecord, "a %s record is not a ceremony record", m.GetKind())
	}
	if out.RequestUID == "" || len(out.RequestUID) > maxCeremonyRequestUID {
		return nil, mismatch(RuleCeremonyRecord, "the ceremony record names no request")
	}
	return out, nil
}

// checkCeremonySigner refuses a record not signed by issuer (byte for byte
// the certificate in the record), an issuer without the authority log role,
// and a signature that is not a low-S ECDSA P-256 signature over the record's
// framing by issuer's key.
func checkCeremonySigner(blob *providerv1.SignedBlob, issuer *x509.Certificate) *Refusal {
	if issuer == nil || (!bytes.Equal(blob.GetSignerCertificate(), issuer.Raw) && !mutationOff(guardCeremonyRecordSigner)) {
		return unauthenticated(RuleCeremonyRecord, "the ceremony record is not signed by the grant's issuer")
	}
	if !slices.Contains(IssuerRoles(issuer), IssuerRoleEAL) && !mutationOff(guardCeremonyRecordRole) {
		return unauthenticated(RuleCeremonyRecord, "the grant's issuer does not carry the authority log role")
	}
	signer := issuer
	if mutationOff(guardCeremonyRecordSigner) {
		c, err := x509.ParseCertificate(blob.GetSignerCertificate())
		if err != nil {
			return unauthenticated(RuleCeremonyRecord, "the ceremony record's signer does not parse")
		}
		signer = c
	}
	pub, ok := signer.PublicKey.(*ecdsa.PublicKey)
	if !ok || pub.Curve != elliptic.P256() {
		return unauthenticated(RuleCeremonyRecord, "the ceremony record's signer has no ECDSA P-256 key")
	}
	d := sha256.Sum256(ceremonySignatureInput(blob.GetBody()))
	if (!IsLowS(blob.GetSignature(), pub.Curve) || !ecdsa.VerifyASN1(pub, d[:], blob.GetSignature())) &&
		!mutationOff(guardCeremonyRecordSignature) {
		return unauthenticated(RuleCeremonyRecord, "the ceremony record's signature does not verify")
	}
	return nil
}

// ceremonyRestoreOf checks the restore record m at generation g and fills
// out.
func ceremonyRestoreOf(m *providerv1.EALRecord, g uint64, out *CeremonyRecord) *Refusal {
	p := m.GetAuthorityRestore()
	switch {
	case p == nil || (p.GetAction() != ceremonyActionRestore && (p.GetAction() != ceremonyActionSiteRestore ||
		mutationOff(guardCeremonySiteRestore))):
		return mismatch(RuleCeremonyRecord, "the ceremony record is not an authority restore")
	case (m.GetIncarnation() != g || m.GetSeq() != 1) && !mutationOff(guardCeremonyRecordGeneration):
		return mismatch(RuleCeremonyRecord, "the restore record does not open incarnation %d", g)
	case p.GetOldHead() == nil || p.GetOldHead().GetSeq() == 0 || p.GetOldHead().GetGeneration() == 0 ||
		p.GetOldHead().GetGeneration() >= g:
		return mismatch(RuleCeremonyRecord, "the restore record's old head is not in an older incarnation")
	case p.GetCounterFloor() < g<<CeremonyCounterRegionShift || p.GetCounterFloor() >= (g+1)<<CeremonyCounterRegionShift-1:
		return mismatch(RuleCeremonyRecord, "the restore record's counter floor is outside generation %d's counter region", g)
	case (p.GetOldHeadGeneration() < p.GetOldHead().GetGeneration() || p.GetOldHeadGeneration() >= g) &&
		!mutationOff(guardCeremonyOldHeadGeneration):
		return mismatch(RuleCeremonyRecord, "the restore record does not name its old head's authority generation")
	}
	tails, r := ceremonyTailsOf(p.GetAcknowledgedTails(), g)
	if r != nil {
		return r
	}
	out.Kind, out.RequestUID, out.VerifiedCurrent = CeremonyRestore, m.GetRequestUid(), p.GetVerifiedCurrent()
	out.SiteRestore = p.GetAction() == ceremonyActionSiteRestore
	out.CounterFloor, out.Tails = p.GetCounterFloor(), tails
	out.OldHeadIncarnation, out.OldHeadSeq = p.GetOldHead().GetGeneration(), p.GetOldHead().GetSeq()
	out.OldHeadGeneration = p.GetOldHeadGeneration()
	return nil
}

// ceremonyTailsOf checks a restore record's acknowledged tails at
// generation g: at most maxCeremonyTails, one per older incarnation in
// ascending order, each listing exactly its keys (ascending, distinct, above
// its after_seq, the last its last_seq) and distinct 16-byte revoked
// enrolment ids in ascending order.
func ceremonyTailsOf(ms []*providerv1.EALAcknowledgedTail, g uint64) ([]CeremonyTail, *Refusal) {
	if len(ms) > maxCeremonyTails {
		return nil, mismatch(RuleCeremonyRecord, "the restore record acknowledges %d tails, above %d", len(ms), maxCeremonyTails)
	}
	var out []CeremonyTail
	for i, m := range ms {
		seqs, ids := m.GetSeqs(), m.GetRevokedEnrolmentIds()
		switch {
		case m.GetGeneration() == 0 || m.GetGeneration() >= g || (i > 0 && ms[i-1].GetGeneration() >= m.GetGeneration()):
			return nil, mismatch(RuleCeremonyRecord, "the acknowledged tails are not ranges of older incarnations in order")
		case len(seqs) > maxCeremonyTailEntries || len(ids) > maxCeremonyTailEntries:
			return nil, mismatch(RuleCeremonyRecord, "an acknowledged tail lists too many keys or revocations")
		case m.GetLastSeq() <= m.GetAfterSeq() && !mutationOff(guardCeremonyTailExact):
			return nil, mismatch(RuleCeremonyRecord, "an acknowledged tail's range is empty")
		case (m.GetAfterGeneration() != 0 && m.GetAfterGeneration() < m.GetGeneration()) || m.GetAfterGeneration() >= g ||
			(m.GetMaxGeneration() != 0 && m.GetMaxGeneration() < m.GetGeneration()) || m.GetMaxGeneration() >= g:
			return nil, mismatch(RuleCeremonyRecord, "an acknowledged tail's generations are outside its incarnation's")
		}
		if !mutationOff(guardCeremonyTailExact) {
			if n := len(seqs); n == 0 || seqs[0] <= m.GetAfterSeq() || seqs[n-1] != m.GetLastSeq() {
				return nil, mismatch(RuleCeremonyRecord, "an acknowledged tail does not list its keys within its range")
			}
			for j := 1; j < len(seqs); j++ {
				if seqs[j-1] >= seqs[j] {
					return nil, mismatch(RuleCeremonyRecord, "an acknowledged tail's keys are not distinct and in order")
				}
			}
		}
		for j, id := range ids {
			if len(id) != IDLen || (j > 0 && bytes.Compare(ids[j-1], id) >= 0) {
				return nil, mismatch(RuleCeremonyRecord, "an acknowledged tail's revocations are not distinct enrolment ids in order")
			}
		}
		t := CeremonyTail{Generation: m.GetGeneration(), AfterSeq: m.GetAfterSeq(), LastSeq: m.GetLastSeq(), Seqs: slices.Clone(seqs),
			AfterGeneration: m.GetAfterGeneration(), MaxGeneration: m.GetMaxGeneration()}
		for _, id := range ids {
			t.RevokedEnrolmentIDs = append(t.RevokedEnrolmentIDs, bytes.Clone(id))
		}
		out = append(out, t)
	}
	return out, nil
}

// Acknowledges reports whether t acknowledges the key at sequence number seq
// of its incarnation: exactly one of the keys it lists, never a gap between
// them.
func (t CeremonyTail) Acknowledges(seq uint64) bool {
	if mutationOff(guardCeremonyTailExact) {
		return seq > t.AfterSeq && seq <= t.LastSeq
	}
	_, found := slices.BinarySearch(t.Seqs, seq)
	return found
}
