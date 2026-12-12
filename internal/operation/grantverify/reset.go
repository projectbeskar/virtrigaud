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
	"crypto/sha256"
	"crypto/x509"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// The RESET grant of a clock-floor reset (host-scoped fencing, development
// builds only). It is a GRANT_KIND_ADMIN grant at FencingGrantVersion whose
// action is AdminActionClockFloorReset, delivered by HostAuthority Admin with
// the reset record beside it (AdminRequest.authority_record), and it needs
// two custodies:
//
//   - the grant is signed by a reset issuer the host pins by the SHA-256
//     digest of its public key (its enrolment-time reset pins), never by the
//     authority: the chain is exactly a leaf and the pinned issuer, the leaf
//     valid for at most ResetLeafMaxWidth, lying entirely after the reset
//     floor and covering the host's clock floor (whose clock is what is in
//     question, so no other time decides it); the issuer's own validity is
//     not checked, it is retired only by removing its pin;
//   - the record is the clock_floor_reset ceremony record of the host's
//     Provider's authority log, signed by the authority issuer of the
//     grant's generation (chained to a pinned grant anchor, in its authority
//     log role), and every field the grant shares with it is equal.
//
// The host's state rules (the challenge, the floors against its clocks, the
// generation bump, the replay journal, probation) are the caller's.

// AdminActionClockFloorReset is the administrative action of a RESET grant.
const AdminActionClockFloorReset = "clock_floor_reset"

// Bounds of a RESET grant.
const (
	// ResetLeafMaxWidth is the widest validity window a reset leaf may
	// have.
	ResetLeafMaxWidth = 2 * time.Hour
	// MaxResetGrantLifetime bounds a RESET grant's issued_at to not_after.
	MaxResetGrantLifetime = 10 * time.Minute
	// ClockPinKeyLen is the length of a clock pin's key: the SHA-256 digest
	// of a reset issuer's public key, or an Ed25519 public key.
	ClockPinKeyLen = 32
	// MaxClockPins bounds the pins of one role.
	MaxClockPins = 8
	// MaxClockPinPeriod is the longest cryptoperiod of a clock pin, from
	// the enrolment that took it.
	MaxClockPinPeriod = 400 * 24 * time.Hour
	// maxCustodySourceLen bounds a reset record's custody source.
	maxCustodySourceLen = 512
	// maxTimeSourceNameLen bounds a time source name.
	maxTimeSourceNameLen = 64
	// minResetApprovers is the fewest distinct approver identities a reset
	// record names (the requester and an approver).
	minResetApprovers = 2
)

// RuleReset is the rule of a RESET grant or record that does not verify, or
// that do not belong together.
const RuleReset Rule = "clock_floor_reset"

// ClockPin is a trust pin of the clock-floor reset: a reset issuer (Key is
// the SHA-256 digest of its DER SubjectPublicKeyInfo, Name is empty) or an
// authenticated time source (Name names it as reset records and time proofs
// do, Key is its Ed25519 public key). It is usable until NotAfter, on the
// host's wall clock.
type ClockPin struct {
	// Name names a time source; empty for a reset issuer.
	Name string
	// Key is the pinned key (ClockPinKeyLen bytes).
	Key []byte
	// NotAfter ends the pin's cryptoperiod.
	NotAfter time.Time
}

// Current reports whether the pin is usable at wall.
func (p ClockPin) Current(wall time.Time) bool { return wall.Before(p.NotAfter) }

// SPKIDigest is the SHA-256 digest of c's DER SubjectPublicKeyInfo: a reset
// issuer's pin.
func SPKIDigest(c *x509.Certificate) []byte {
	d := sha256.Sum256(c.RawSubjectPublicKeyInfo)
	return d[:]
}

// ValidTimeSourceName reports whether n is a time source name: 1 to 64
// lower-case letters, digits, '-' and '.'.
func ValidTimeSourceName(n string) bool {
	if n == "" || len(n) > maxTimeSourceNameLen {
		return false
	}
	for _, c := range n {
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' && c != '.' {
			return false
		}
	}
	return true
}

// CustodySources splits a reset record's custody source into its time
// source names (comma-separated); ok is false when it is not a list of
// distinct valid names.
func CustodySources(s string) ([]string, bool) {
	if s == "" || len(s) > maxCustodySourceLen {
		return nil, false
	}
	names := strings.Split(s, ",")
	for i, n := range names {
		if !ValidTimeSourceName(n) || slices.Contains(names[:i], n) {
			return nil, false
		}
	}
	return names, true
}

// CustodyKeyDigests checks a reset record's custody source key digests for n
// custody sources: exactly n distinct SHA-256 digests. It returns a deep
// copy; ok is false otherwise.
func CustodyKeyDigests(ds [][]byte, n int) ([][]byte, bool) {
	if len(ds) != n {
		return nil, false
	}
	out := make([][]byte, 0, n)
	for i, d := range ds {
		if len(d) != sha256.Size || slices.ContainsFunc(ds[:i], func(x []byte) bool { return bytes.Equal(x, d) }) {
			return nil, false
		}
		out = append(out, bytes.Clone(d))
	}
	return out, true
}

// CheckResetBody applies every rule that a RESET grant body must satisfy on
// its own: an administrative grant at FencingGrantVersion with the common
// fields (1 to 8, 30 and 31) and an epoch whose holder is not all zero;
// target_namespace, request_uid, spec_digest and eal_seq as for every
// administrative grant; action AdminActionClockFloorReset; a 16-byte
// single_use_nonce (the host's RESET challenge); a precondition naming
// exactly the clock floor the host reported; a reset_floor (28) below it; a
// ceremony_record_digest (29) of CeremonyRecordDigestLen bytes; not_after at
// most MaxResetGrantLifetime after issued_at; and every other field unset. A
// release build refuses every body.
func CheckResetBody(b *providerv1.GrantBody) *Refusal {
	if r := walkMessage(b.ProtoReflect(), "GrantBody"); r != nil {
		return r
	}
	if !FencingCompiled || b.GetGrantVersion() != FencingGrantVersion {
		return versionNotImplemented(b.GetGrantVersion())
	}
	if b.GetGrantKind() != providerv1.GrantKind_GRANT_KIND_ADMIN || b.GetAction() != AdminActionClockFloorReset {
		return mismatch(RuleGrantKind, "the grant is not a clock-floor reset (kind %s, action %q)", b.GetGrantKind(), b.GetAction())
	}
	if r := checkCommonFields(b); r != nil {
		return r
	}
	if r := checkEpochHolderAt(b, FencingGrantVersion); r != nil {
		return r
	}
	if r := checkNoOperationFields(b, "a clock-floor reset"); r != nil {
		return r
	}
	switch {
	case b.GetLedger() != nil || b.GetLedgerCheckpoint() != nil || len(b.GetAttestationId()) != 0:
		return mismatch(RuleFieldNotForKind, "a ledger field or attestation_id is set in a clock-floor reset")
	case b.GetIssuedFloor() != 0 || b.GetLedgerHwAcked() != nil:
		return mismatch(RuleFieldNotForKind, "issued_floor or ledger_hw_acked is set in a clock-floor reset")
	case b.GetNotAfter().AsTime().Sub(b.GetIssuedAt().AsTime()) > MaxResetGrantLifetime:
		return mismatch(RuleValidity, "a clock-floor reset valid for longer than %s", MaxResetGrantLifetime)
	}
	switch ns, uid := b.GetTargetNamespace(), b.GetRequestUid(); {
	case ns == "" || len(ns) > maxAdminNamespace:
		return mismatch(RuleMalformedField, "target_namespace is %d bytes, not 1 to %d", len(ns), maxAdminNamespace)
	case uid == "" || len(uid) > maxAdminRequestUID:
		return mismatch(RuleMalformedField, "request_uid is %d bytes, not 1 to %d", len(uid), maxAdminRequestUID)
	case len(b.GetSpecDigest()) != SpecDigestLen:
		return mismatch(RuleMalformedField, "spec_digest is %d bytes, not %d", len(b.GetSpecDigest()), SpecDigestLen)
	case len(b.GetSingleUseNonce()) != IDLen:
		return mismatch(RuleMalformedField, "single_use_nonce is %d bytes, not %d", len(b.GetSingleUseNonce()), IDLen)
	case b.GetEalSeq() == 0:
		return mismatch(RuleCounterZero, "eal_seq is 0 in a clock-floor reset")
	case len(b.GetCeremonyRecordDigest()) != CeremonyRecordDigestLen:
		return mismatch(RuleReset, "a clock-floor reset names no %d-byte reset record digest", CeremonyRecordDigestLen)
	}
	p := b.GetPrecondition()
	switch {
	case p == nil || p.GetClockFloor() == nil || p.GetClockFloor().CheckValid() != nil:
		return mismatch(RuleMalformedField, "a clock-floor reset names no precondition clock floor")
	case len(p.GetStoreId()) != 0 || p.GetSeq() != 0 || len(p.GetHead()) != 0 || len(p.GetQuarantineId()) != 0:
		return mismatch(RuleFieldNotForKind, "a precondition field other than clock_floor is set in a clock-floor reset")
	case b.GetResetFloor() == nil || b.GetResetFloor().CheckValid() != nil:
		return mismatch(RuleMalformedField, "a clock-floor reset names no reset_floor")
	case !b.GetResetFloor().AsTime().Before(p.GetClockFloor().AsTime()) && !mutationOff(guardResetBodyFloorBelow):
		return mismatch(RuleReset, "the reset floor is not below the precondition floor")
	}
	return nil
}

// ResetVerifyConfig is what VerifyReset checks a RESET grant against.
type ResetVerifyConfig struct {
	// InstallID, ProviderUID, HostID and EnrolmentID bind the grant to this
	// host's enrolment.
	InstallID   []byte
	ProviderUID string
	HostID      string
	EnrolmentID []byte
	// Anchors are the pinned grant anchors: the record's signer is the
	// authority issuer of the grant's generation under one of them.
	Anchors []*x509.Certificate
	// ResetPins are the host's reset issuer pins.
	ResetPins []ClockPin
	// Wall is the host's wall clock: the pins' cryptoperiods and the
	// grant's not_after are checked at it.
	Wall time.Time
}

// VerifiedReset is what a verified RESET grant and its record ask of the
// host.
type VerifiedReset struct {
	// Body is the grant's body.
	Body *providerv1.GrantBody
	// GrantDigest is the grant's digest (GrantDigest).
	GrantDigest []byte
	// RecordDigest is the SHA-256 digest of the reset record's body.
	RecordDigest []byte
	// RequestUID is the approved request the reset executes.
	RequestUID string
	// Generation is the batch generation (the grant's authority_generation).
	Generation uint64
	// GenerationFloor is the record's generation floor (Generation - 1).
	GenerationFloor uint64
	// EALSeq is the record's sequence number in its Provider's log.
	EALSeq uint64
	// ChallengeNonce is the host's RESET challenge nonce.
	ChallengeNonce []byte
	// PreconditionFloor is the clock floor the host reported with it.
	PreconditionFloor time.Time
	// ResetFloor is the new clock floor.
	ResetFloor time.Time
	// CustodySources are the time sources custody took the reset floor
	// from.
	CustodySources []string
	// CustodyKeyDigests are the SHA-256 digests of those sources' public
	// keys, one each, in the same order (CustodyKeyDigests).
	CustodyKeyDigests [][]byte
	// LeafNotBefore and LeafNotAfter are the reset leaf's validity window
	// (CheckResetWindow).
	LeafNotBefore, LeafNotAfter time.Time
}

// VerifyReset verifies the RESET grant an AdminRequest carries with the
// reset record beside it, in this order (a *Refusal otherwise):
//
//  1. the request has no unknown field, carries a grant within the size
//     caps and a record;
//  2. the chain is exactly a leaf and an issuer whose public key a current
//     reset pin names (CA, path length 0, ECDSA P-256); the leaf has the
//     grant-signing profile and is signed by that issuer; the signature
//     over the body verifies in low-S form;
//  3. the body passes CheckResetBody and is for this installation,
//     Provider, host and enrolment, and not_after is after cfg.Wall;
//  4. the record is the one ceremony_record_digest names, signed by the
//     authority issuer of the grant's generation and installation (chained
//     to a pinned anchor at the reset floor, in its authority log role);
//  5. the record is a clock_floor_reset ceremony record of the grant's
//     installation, Provider and generation, at sequence eal_seq, naming the
//     grant's host, enrolment, request, spec digest, challenge nonce,
//     precondition floor and reset floor, at least two distinct approvers,
//     a generation floor one below the grant's generation, distinct custody
//     sources and its signer's certificate digest.
//
// The leaf's window against the host's clock floor (CheckResetWindow) is
// checked apart, by a host about to apply the reset: a host that applied
// this record already answers so whatever its floor is now.
func VerifyReset(req *providerv1.AdminRequest, cfg ResetVerifyConfig) (*VerifiedReset, error) {
	if !FencingCompiled {
		return nil, versionNotImplemented(FencingGrantVersion)
	}
	if r := walkMessage(req.ProtoReflect(), "AdminRequest"); r != nil {
		return nil, r
	}
	g := req.GetGrant()
	if g == nil {
		return nil, unauthenticated(RuleGrantMissing, "the call carries no grant")
	}
	if r := checkGrantSizes(g); r != nil {
		return nil, r
	}
	blob := req.GetAuthorityRecord()
	if blob == nil {
		return nil, mismatch(RuleReset, "a clock-floor reset carries no reset record")
	}
	body := &providerv1.GrantBody{}
	leaf, r := authenticateReset(g, cfg)
	if r != nil {
		return nil, r
	}
	if err := proto.Unmarshal(g.GetBody(), body); err != nil {
		return nil, mismatch(RuleMalformedField, "the grant body does not decode")
	}
	if r := CheckResetBody(body); r != nil {
		return nil, r
	}
	if !bytes.Equal(body.GetInstallId(), cfg.InstallID) || body.GetHostId() != cfg.HostID ||
		body.GetProviderUid() != cfg.ProviderUID || !bytes.Equal(body.GetEnrolmentId(), cfg.EnrolmentID) {
		return nil, mismatch(RuleBinding, "the grant is for another installation, Provider, host or enrolment")
	}
	if !cfg.Wall.Before(body.GetNotAfter().AsTime()) && !mutationOff(guardResetNotAfter) {
		return nil, unauthenticated(RuleValidity, "the clock-floor reset expired at the host's wall clock")
	}
	out, r := verifyResetRecord(blob, body, cfg.Anchors)
	if r != nil {
		return nil, r
	}
	out.Body, out.GrantDigest = body, GrantDigest(g)
	out.LeafNotBefore, out.LeafNotAfter = leaf.NotBefore, leaf.NotAfter
	return out, nil
}

// CheckResetWindow refuses a verified reset whose leaf is valid for longer
// than ResetLeafMaxWidth, whose window does not lie entirely after the reset
// floor, or that does not cover floor, the host's effective clock floor.
func CheckResetWindow(v *VerifiedReset, floor time.Time) *Refusal {
	if mutationOff(guardResetLeafWindow) {
		return nil
	}
	switch {
	case v.LeafNotAfter.Sub(v.LeafNotBefore) > ResetLeafMaxWidth:
		return unauthenticated(RuleReset, "the reset leaf is valid for longer than %s", ResetLeafMaxWidth)
	case !v.LeafNotBefore.After(v.ResetFloor):
		return unauthenticated(RuleReset, "the reset leaf is valid at or before the reset floor")
	case floor.IsZero() || floor.Before(v.LeafNotBefore) || floor.After(v.LeafNotAfter):
		return unauthenticated(RuleReset, "the reset leaf does not cover the host's clock floor")
	}
	return nil
}

// authenticateReset checks a RESET grant's chain against the current reset
// pins and its signature, and returns the leaf.
func authenticateReset(g *providerv1.OperationGrant, cfg ResetVerifyConfig) (*x509.Certificate, *Refusal) {
	chain := g.GetSignerCertChain()
	if len(chain) != chainLen {
		return nil, unauthenticated(RuleChain, "the chain has %d certificates, not %d", len(chain), chainLen)
	}
	leaf, err := x509.ParseCertificate(chain[0])
	if err != nil {
		return nil, unauthenticated(RuleChain, "the leaf certificate does not parse")
	}
	issuer, err := x509.ParseCertificate(chain[1])
	if err != nil {
		return nil, unauthenticated(RuleChain, "the issuer certificate does not parse")
	}
	if !pinned(cfg.ResetPins, SPKIDigest(issuer), cfg.Wall) && !mutationOff(guardResetIssuerPinned) {
		return nil, unauthenticated(RuleReset, "the issuer is not a current pinned reset issuer")
	}
	if !issuer.IsCA || !issuer.BasicConstraintsValid || issuer.MaxPathLen != 0 || !issuer.MaxPathLenZero ||
		issuer.KeyUsage&x509.KeyUsageCertSign == 0 || !isP256(issuer.PublicKey) {
		return nil, unauthenticated(RuleChain, "the reset issuer is not a path length 0 CA with an ECDSA P-256 key")
	}
	if !IsGrantSigningLeaf(leaf) {
		return nil, unauthenticated(RuleChain, "the leaf is not a grant-signing certificate")
	}
	// The issuer is pinned by its key, so its validity is not checked:
	// CheckSignatureFrom verifies only the signature and the CA profile.
	if err := leaf.CheckSignatureFrom(issuer); err != nil {
		return nil, unauthenticated(RuleChain, "the leaf is not signed by the pinned reset issuer")
	}
	pub, _ := leaf.PublicKey.(*ecdsa.PublicKey) // IsGrantSigningLeaf checked the type
	digest := sha256.Sum256(g.GetBody())
	if !IsLowS(g.GetSignature(), pub.Curve) || !ecdsa.VerifyASN1(pub, digest[:], g.GetSignature()) {
		return nil, unauthenticated(RuleSignature, "the signature over the body does not verify in low-S form")
	}
	return leaf, nil
}

// pinned reports whether a pin of pins current at wall names key.
func pinned(pins []ClockPin, key []byte, wall time.Time) bool {
	for _, p := range pins {
		if p.Name == "" && bytes.Equal(p.Key, key) && p.Current(wall) {
			return true
		}
	}
	return false
}

// verifyResetRecord verifies the reset record blob against the RESET grant
// body b (VerifyReset steps 4 and 5).
func verifyResetRecord(blob *providerv1.SignedBlob, b *providerv1.GrantBody, anchors []*x509.Certificate) (*VerifiedReset, *Refusal) {
	rb := blob.GetBody()
	if blob.GetBodyType() != CeremonyRecordBodyType || len(rb) == 0 || len(rb) > maxCeremonyRecordBytes {
		return nil, mismatch(RuleReset, "the reset record is not an authority log record within the size cap")
	}
	sum := sha256.Sum256(rb)
	if !bytes.Equal(sum[:], b.GetCeremonyRecordDigest()) && !mutationOff(guardResetRecordDigest) {
		return nil, mismatch(RuleReset, "the reset record is not the one the grant names")
	}
	g := b.GetAuthorityGeneration()
	signer, r := resetRecordSigner(blob, b, anchors)
	if r != nil {
		return nil, r
	}
	if r := checkCeremonySigner(blob, signer); r != nil {
		return nil, &Refusal{Reason: r.Reason, Rule: RuleReset, detail: r.detail}
	}
	m := &providerv1.EALRecord{}
	if err := proto.Unmarshal(rb, m); err != nil {
		return nil, mismatch(RuleReset, "the reset record's body does not decode")
	}
	if r := walkMessage(m.ProtoReflect(), "EALRecord"); r != nil {
		return nil, r
	}
	p := m.GetClockFloorReset()
	switch {
	case m.GetRecordVersion() != ceremonyRecordVersion:
		return nil, mismatch(RuleReset, "reset record version %d is not %d", m.GetRecordVersion(), ceremonyRecordVersion)
	case m.GetKind() != providerv1.EALRecordKind_EAL_RECORD_KIND_CEREMONY || p == nil:
		return nil, mismatch(RuleReset, "the record is not a clock-floor reset ceremony record")
	case !bytes.Equal(m.GetInstallId(), b.GetInstallId()) || m.GetProviderUid() != b.GetProviderUid():
		return nil, mismatch(RuleReset, "the reset record is for another installation or Provider")
	case m.GetAuthorityGeneration() != g || m.GetSeq() != b.GetEalSeq():
		return nil, mismatch(RuleReset, "the reset record is at generation %d sequence %d, not the grant's %d and %d",
			m.GetAuthorityGeneration(), m.GetSeq(), g, b.GetEalSeq())
	case p.GetGenerationFloor()+1 != g && !mutationOff(guardResetRecordGenerationFloor):
		return nil, mismatch(RuleReset, "the reset record's generation floor %d is not one below its generation %d",
			p.GetGenerationFloor(), g)
	}
	if !mutationOff(guardResetRecordBinding) {
		pre, rf := p.GetPreconditionFloor(), p.GetResetFloor()
		switch {
		case m.GetHostId() != b.GetHostId() || !bytes.Equal(m.GetEnrolmentId(), b.GetEnrolmentId()):
			return nil, mismatch(RuleReset, "the reset record is for another host or enrolment")
		case m.GetRequestUid() != b.GetRequestUid() || !bytes.Equal(m.GetSpecDigest(), b.GetSpecDigest()):
			return nil, mismatch(RuleReset, "the reset record executes another request")
		case !bytes.Equal(p.GetChallengeNonce(), b.GetSingleUseNonce()):
			return nil, mismatch(RuleReset, "the reset record names another challenge")
		case pre.CheckValid() != nil || rf.CheckValid() != nil ||
			!pre.AsTime().Equal(b.GetPrecondition().GetClockFloor().AsTime()) || !rf.AsTime().Equal(b.GetResetFloor().AsTime()):
			return nil, mismatch(RuleReset, "the reset record names other floors than the grant")
		case !bytes.Equal(p.GetIssuerCertDigest(), signerDigest(blob)):
			return nil, mismatch(RuleReset, "the reset record names another issuer certificate than its signer's")
		}
	}
	if !distinctApprovers(m.GetApprovals()) && !mutationOff(guardResetApprovers) {
		return nil, mismatch(RuleReset, "the reset record names fewer than %d distinct approvers", minResetApprovers)
	}
	sources, ok := CustodySources(p.GetCustodySource())
	if !ok {
		return nil, mismatch(RuleReset, "the reset record's custody source is not a list of time source names")
	}
	keys, ok := CustodyKeyDigests(p.GetCustodySourceKeyDigests(), len(sources))
	if !ok && !mutationOff(guardResetRecordKeyDigests) {
		return nil, mismatch(RuleReset, "the reset record does not carry one distinct key digest per custody source")
	}
	return &VerifiedReset{RecordDigest: sum[:], RequestUID: m.GetRequestUid(), Generation: g, GenerationFloor: p.GetGenerationFloor(),
		EALSeq: m.GetSeq(), ChallengeNonce: bytes.Clone(p.GetChallengeNonce()), PreconditionFloor: p.GetPreconditionFloor().AsTime(),
		ResetFloor: p.GetResetFloor().AsTime(), CustodySources: sources, CustodyKeyDigests: keys}, nil
}

// resetRecordSigner parses the reset record's signer certificate and checks
// that it is the authority issuer of the grant's generation and
// installation: a path length 0 CA chained to a pinned anchor, verified at
// the reset floor (the host's own clock is what is in question).
func resetRecordSigner(blob *providerv1.SignedBlob, b *providerv1.GrantBody, anchors []*x509.Certificate) (*x509.Certificate, *Refusal) {
	signer, err := x509.ParseCertificate(blob.GetSignerCertificate())
	if err != nil {
		return nil, unauthenticated(RuleReset, "the reset record's signer does not parse")
	}
	if mutationOff(guardResetRecordAuthority) {
		return signer, nil
	}
	if !signer.IsCA || !signer.BasicConstraintsValid || signer.MaxPathLen != 0 || !signer.MaxPathLenZero || !isP256(signer.PublicKey) {
		return nil, unauthenticated(RuleReset, "the reset record's signer is not an authority issuer")
	}
	roots := x509.NewCertPool()
	for _, a := range anchors {
		roots.AddCert(a)
	}
	if _, err := signer.Verify(x509.VerifyOptions{Roots: roots, CurrentTime: b.GetResetFloor().AsTime(),
		KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny}}); err != nil {
		return nil, unauthenticated(RuleReset, "the reset record's signer does not chain to a pinned anchor at the reset floor")
	}
	name, err := CertAuthorityName(signer, "")
	if err != nil {
		return nil, unauthenticated(RuleReset, "the reset record's signer names no authority generation")
	}
	if name.Generation != b.GetAuthorityGeneration() || !bytes.Equal(name.InstallID, b.GetInstallId()) {
		return nil, unauthenticated(RuleReset, "the reset record's signer is the authority of generation %d, not the grant's %d",
			name.Generation, b.GetAuthorityGeneration())
	}
	return signer, nil
}

// signerDigest is the SHA-256 digest of blob's signer certificate.
func signerDigest(blob *providerv1.SignedBlob) []byte {
	d := sha256.Sum256(blob.GetSignerCertificate())
	return d[:]
}

// distinctApprovers reports whether as names at least minResetApprovers
// distinct 32-byte identity digests.
func distinctApprovers(as []*providerv1.EALApproval) bool {
	seen := map[string]bool{}
	for _, a := range as {
		if len(a.GetIdentityDigest()) == sha256.Size {
			seen[string(a.GetIdentityDigest())] = true
		}
	}
	return len(seen) >= minResetApprovers
}
