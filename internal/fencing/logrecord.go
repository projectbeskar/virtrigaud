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

package fencing

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/projectbeskar/virtrigaud/internal/operation"
	"github.com/projectbeskar/virtrigaud/internal/operation/grantverify"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// Record keys: <prefix>/<install id hex>/<provider uid>/inc-<20-digit
// incarnation>/<20-digit seq>. Zero padding makes key order position order.
const (
	// recordIncPrefix starts an incarnation's directory.
	recordIncPrefix = "inc-"
	// recordNumWidth is the width of a key's numbers.
	recordNumWidth = 20
	// recordIDLen is the length of an install id, enrolment id or nonce.
	recordIDLen = 16
)

// recordKinds maps the kinds this package writes to the wire kinds.
var recordKinds = map[LogRecordKind]providerv1.EALRecordKind{
	LogRecordGenesis:           providerv1.EALRecordKind_EAL_RECORD_KIND_GENESIS,
	LogRecordReserve:           providerv1.EALRecordKind_EAL_RECORD_KIND_RESERVE,
	LogRecordCheckpoint:        providerv1.EALRecordKind_EAL_RECORD_KIND_CHECKPOINT,
	LogRecordRevokeHost:        providerv1.EALRecordKind_EAL_RECORD_KIND_REVOKE_HOST,
	LogRecordRetireProvider:    providerv1.EALRecordKind_EAL_RECORD_KIND_RETIRE_PROVIDER,
	LogRecordRequestConsumed:   providerv1.EALRecordKind_EAL_RECORD_KIND_REQUEST_CONSUMED,
	LogRecordRecoveryPolicy:    providerv1.EALRecordKind_EAL_RECORD_KIND_RECOVERY_POLICY,
	LogRecordGenerationAdvance: providerv1.EALRecordKind_EAL_RECORD_KIND_GENERATION_ADVANCE,
	LogRecordIssuerCertified:   providerv1.EALRecordKind_EAL_RECORD_KIND_ISSUER_CERTIFIED,
	LogRecordCeremony:          providerv1.EALRecordKind_EAL_RECORD_KIND_CEREMONY,
	LogRecordHostAction:        providerv1.EALRecordKind_EAL_RECORD_KIND_HOST_ACTION,

	LogRecordGenerationBatchOpen:  providerv1.EALRecordKind_EAL_RECORD_KIND_GENERATION_BATCH_OPEN,
	LogRecordGenerationBatchClose: providerv1.EALRecordKind_EAL_RECORD_KIND_GENERATION_BATCH_CLOSE,
}

// wireKind is the wire kind of k: a clock-floor reset is a ceremony record
// on the wire (its payload tells it from a restore).
func wireKind(k LogRecordKind) (providerv1.EALRecordKind, bool) {
	if k == LogRecordClockFloorReset {
		return providerv1.EALRecordKind_EAL_RECORD_KIND_CEREMONY, true
	}
	wk, ok := recordKinds[k]
	return wk, ok
}

// kindOf is the LogRecordKind of a wire kind: the kinds this package writes
// by their names, any other defined kind by its lower-case short name
// (history this manager reads but cannot absorb).
func kindOf(k providerv1.EALRecordKind) LogRecordKind {
	for lk, wk := range recordKinds {
		if wk == k {
			return lk
		}
	}
	return LogRecordKind(strings.ToLower(strings.TrimPrefix(k.String(), "EAL_RECORD_KIND_")))
}

// providerLogPrefix is the key prefix of providerUID's log (with a trailing
// slash).
func providerLogPrefix(prefix, installHex, providerUID string) string {
	return prefix + "/" + installHex + "/" + providerUID + "/"
}

// recordKey is the key of the record at pos in providerUID's log.
func recordKey(prefix, installHex, providerUID string, pos LogPosition) string {
	return fmt.Sprintf("%s%s%0*d/%0*d", providerLogPrefix(prefix, installHex, providerUID), recordIncPrefix,
		recordNumWidth, pos.Incarnation, recordNumWidth, pos.Seq)
}

// parseRecordKey returns the position a key under providerPrefix names; ok
// is false for any other key.
func parseRecordKey(providerPrefix, key string) (LogPosition, bool) {
	rest, ok := strings.CutPrefix(key, providerPrefix)
	if !ok {
		return LogPosition{}, false
	}
	inc, seq, ok := strings.Cut(rest, "/")
	if !ok {
		return LogPosition{}, false
	}
	inc, ok = strings.CutPrefix(inc, recordIncPrefix)
	if !ok || len(inc) != recordNumWidth || len(seq) != recordNumWidth {
		return LogPosition{}, false
	}
	i, err1 := strconv.ParseUint(inc, 10, 64)
	n, err2 := strconv.ParseUint(seq, 10, 64)
	if err1 != nil || err2 != nil || i == 0 || n == 0 {
		return LogPosition{}, false
	}
	return LogPosition{Incarnation: i, Seq: n}, true
}

// errRecordInvalid is wrapped by every refusal of a record's content.
var errRecordInvalid = errors.New("invalid authority log record")

// decodeHexID decodes a 16-byte id from hex ("" is nil).
func decodeHexID(what, s string) ([]byte, error) {
	if s == "" {
		return nil, nil
	}
	b, err := hex.DecodeString(s)
	if err != nil || len(b) != recordIDLen {
		return nil, fmt.Errorf("%w: the %s is not 16 bytes of hex", errRecordInvalid, what)
	}
	return b, nil
}

// encodeRecord builds the exact body bytes of rec (deterministic protobuf),
// chained to prevDigest and stamped writtenAt (informational).
func encodeRecord(rec LogRecord, installID, prevDigest []byte, writtenAt time.Time) ([]byte, error) {
	kind, ok := wireKind(rec.Kind)
	if !ok {
		return nil, fmt.Errorf("%w: this manager does not write %q records", errRecordInvalid, rec.Kind)
	}
	nonce, err := decodeHexID("term nonce", rec.TermNonce)
	if err != nil {
		return nil, err
	}
	enrolment, err := decodeHexID("enrolment id", rec.EnrolmentID)
	if err != nil {
		return nil, err
	}
	m := &providerv1.EALRecord{
		RecordVersion: operation.AuthorityRecordVersion, InstallId: installID, ProviderUid: rec.ProviderUID,
		Incarnation: rec.Position.Incarnation, Seq: rec.Position.Seq, PrevDigest: prevDigest, Kind: kind,
		AuthorityGeneration: rec.Generation, TermNonce: nonce, HostId: rec.HostID, EnrolmentId: enrolment,
		WrittenAt: timestamppb.New(writtenAt),
	}
	switch rec.Kind {
	case LogRecordReserve:
		m.Counter = rec.Counter
	case LogRecordRevokeHost:
		if rec.HostID == "" || len(enrolment) != recordIDLen {
			return nil, fmt.Errorf("%w: a revocation names no host enrolment", errRecordInvalid)
		}
	case LogRecordCheckpoint:
		if rec.Checkpoint == nil {
			return nil, fmt.Errorf("%w: a checkpoint has no content", errRecordInvalid)
		}
		cp, err := checkpointMessage(*rec.Checkpoint)
		if err != nil {
			return nil, err
		}
		m.Payload = &providerv1.EALRecord_Checkpoint{Checkpoint: cp}
	case LogRecordRequestConsumed:
		if rec.Consumed == nil {
			return nil, fmt.Errorf("%w: a consumed request record has no content", errRecordInvalid)
		}
		if err := checkConsumed(*rec.Consumed); err != nil {
			return nil, err
		}
		if err := setConsumed(m, *rec.Consumed); err != nil {
			return nil, err
		}
	case LogRecordRecoveryPolicy:
		if rec.Policy == nil {
			return nil, fmt.Errorf("%w: a recovery policy record has no content", errRecordInvalid)
		}
		pm, err := policyMessage(*rec.Policy)
		if err != nil {
			return nil, err
		}
		m.Payload = &providerv1.EALRecord_RecoveryPolicy{RecoveryPolicy: pm}
	case LogRecordGenerationAdvance:
		if rec.Advance == nil || rec.Advance.Generation != rec.Generation {
			return nil, fmt.Errorf("%w: a generation advance without content, or not at its own generation", errRecordInvalid)
		}
		am, err := advanceMessage(*rec.Advance)
		if err != nil {
			return nil, err
		}
		m.Payload = &providerv1.EALRecord_GenerationAdvance{GenerationAdvance: am}
	case LogRecordIssuerCertified:
		if rec.Certified == nil {
			return nil, fmt.Errorf("%w: an issuer certification record has no content", errRecordInvalid)
		}
		cm, err := certificationMessage(*rec.Certified)
		if err != nil {
			return nil, err
		}
		m.Payload = &providerv1.EALRecord_IssuerCertified{IssuerCertified: cm}
	case LogRecordCeremony:
		if rec.Restore == nil || rec.Position.Seq != 1 || rec.Generation != rec.Position.Incarnation {
			return nil, fmt.Errorf("%w: a restore record without content, or not opening an incarnation of its generation",
				errRecordInvalid)
		}
		rm, err := restoreMessage(*rec.Restore, rec.Position)
		if err != nil {
			return nil, err
		}
		if err := setConsumed(m, rec.Restore.Request); err != nil {
			return nil, err
		}
		m.Payload = &providerv1.EALRecord_AuthorityRestore{AuthorityRestore: rm}
	case LogRecordHostAction:
		if err := setHostAction(m, rec); err != nil {
			return nil, err
		}
	case LogRecordGenerationBatchOpen:
		if rec.BatchOpen == nil {
			return nil, fmt.Errorf("%w: a generation batch open record has no content", errRecordInvalid)
		}
		bm, err := batchOpenMessage(*rec.BatchOpen, rec.Generation)
		if err != nil {
			return nil, err
		}
		m.Payload = &providerv1.EALRecord_GenerationBatchOpen{GenerationBatchOpen: bm}
	case LogRecordGenerationBatchClose:
		if rec.BatchClose == nil {
			return nil, fmt.Errorf("%w: a generation batch close record has no content", errRecordInvalid)
		}
		bm, err := batchCloseMessage(*rec.BatchClose, rec.Generation)
		if err != nil {
			return nil, err
		}
		m.Payload = &providerv1.EALRecord_GenerationBatchClose{GenerationBatchClose: bm}
	case LogRecordClockFloorReset:
		if err := setReset(m, rec); err != nil {
			return nil, err
		}
	}
	return proto.MarshalOptions{Deterministic: true}.Marshal(m)
}

// maxRequestUIDLen bounds a recovery request or approval uid in a record (a
// Kubernetes uid is 36 characters).
const maxRequestUIDLen = 128

// MinRecordApprovers is the fewest distinct people a consumed request
// record names: the requester and at least one approver.
const MinRecordApprovers = 2

// decodeDigest decodes a hex SHA-256 digest.
func decodeDigest(what, s string) ([]byte, error) {
	b, err := hex.DecodeString(s)
	if err != nil || len(b) != sha256.Size {
		return nil, fmt.Errorf("%w: the %s is not a SHA-256 digest", errRecordInvalid, what)
	}
	return b, nil
}

// checkConsumed refuses a consumed request record that does not bind its
// request and at least two distinct people: a request uid, the request's
// spec digest, and an approver list whose first entry is the requester's
// (the request's own uid and spec digest) and whose identity digests are
// pairwise distinct, with at least MinRecordApprovers entries.
func checkConsumed(c ConsumedRequest) error {
	if c.RequestUID == "" || len(c.RequestUID) > maxRequestUIDLen {
		return fmt.Errorf("%w: a consumed request record names no request", errRecordInvalid)
	}
	if _, err := decodeDigest("request spec digest", c.SpecDigest); err != nil {
		return err
	}
	if len(c.Approvals) < MinRecordApprovers && !mutationOff(guardRecordApproverList) {
		return fmt.Errorf("%w: a consumed request record names fewer than %d people", errRecordInvalid, MinRecordApprovers)
	}
	seen := map[string]bool{}
	for i, ap := range c.Approvals {
		if ap.ApprovalUID == "" || len(ap.ApprovalUID) > maxRequestUIDLen {
			return fmt.Errorf("%w: an approval without an object uid", errRecordInvalid)
		}
		if _, err := decodeDigest("approval digest", ap.ApprovalDigest); err != nil {
			return err
		}
		if _, err := decodeDigest("identity digest", ap.IdentityDigest); err != nil {
			return err
		}
		if seen[ap.IdentityDigest] && !mutationOff(guardRecordApproverList) {
			return fmt.Errorf("%w: a consumed request record names one person twice", errRecordInvalid)
		}
		seen[ap.IdentityDigest] = true
		if i == 0 && (ap.ApprovalUID != c.RequestUID || ap.ApprovalDigest != c.SpecDigest) {
			return fmt.Errorf("%w: the first approval of a consumed request record is not the requester's", errRecordInvalid)
		}
	}
	return nil
}

// setConsumed puts c into m.
func setConsumed(m *providerv1.EALRecord, c ConsumedRequest) error {
	spec, err := decodeDigest("request spec digest", c.SpecDigest)
	if err != nil {
		return err
	}
	m.RequestUid, m.SpecDigest = c.RequestUID, spec
	for _, ap := range c.Approvals {
		ad, err := decodeDigest("approval digest", ap.ApprovalDigest)
		if err != nil {
			return err
		}
		id, err := decodeDigest("identity digest", ap.IdentityDigest)
		if err != nil {
			return err
		}
		m.Approvals = append(m.Approvals, &providerv1.EALApproval{ApprovalUid: ap.ApprovalUID, ApprovalDigest: ad, IdentityDigest: id})
	}
	return nil
}

// consumedOf reads the consumed request a decoded record carries.
func consumedOf(m *providerv1.EALRecord) (*ConsumedRequest, error) {
	c := &ConsumedRequest{RequestUID: m.GetRequestUid(), SpecDigest: hex.EncodeToString(m.GetSpecDigest())}
	for _, ap := range m.GetApprovals() {
		c.Approvals = append(c.Approvals, LogApproval{ApprovalUID: ap.GetApprovalUid(),
			ApprovalDigest: hex.EncodeToString(ap.GetApprovalDigest()), IdentityDigest: hex.EncodeToString(ap.GetIdentityDigest())})
	}
	if err := checkConsumed(*c); err != nil {
		return nil, err
	}
	return c, nil
}

// maxPolicyObjects bounds the objects of a recovery policy.
const maxPolicyObjects = 16

// checkPolicy refuses a recovery policy that names no object, an object
// without a role, name or uid, a generation below 1, roles out of ascending
// order, or no effective time.
func checkPolicy(p RecoveryPolicy) error {
	if len(p.Objects) == 0 || len(p.Objects) > maxPolicyObjects {
		return fmt.Errorf("%w: a recovery policy names no object, or too many", errRecordInvalid)
	}
	for i, o := range p.Objects {
		if o.Role == "" || o.Name == "" || o.UID == "" || o.Generation < 1 {
			return fmt.Errorf("%w: a recovery policy object without a role, name, uid or generation", errRecordInvalid)
		}
		if i > 0 && p.Objects[i-1].Role >= o.Role {
			return fmt.Errorf("%w: the recovery policy's objects are not in ascending role order", errRecordInvalid)
		}
	}
	if p.EffectiveSince.IsZero() {
		return fmt.Errorf("%w: a recovery policy without an effective time", errRecordInvalid)
	}
	return nil
}

// policyMessage converts a recovery policy.
func policyMessage(p RecoveryPolicy) (*providerv1.RecoveryPolicy, error) {
	if err := checkPolicy(p); err != nil {
		return nil, err
	}
	m := &providerv1.RecoveryPolicy{EffectiveSince: timestamppb.New(p.EffectiveSince)}
	for _, o := range p.Objects {
		m.Objects = append(m.Objects, &providerv1.RecoveryPolicyObject{Role: o.Role, Name: o.Name, Uid: o.UID, Generation: o.Generation})
	}
	return m, nil
}

// policyOf converts a decoded recovery policy.
func policyOf(m *providerv1.RecoveryPolicy) (*RecoveryPolicy, error) {
	if m.GetEffectiveSince() == nil || m.GetEffectiveSince().CheckValid() != nil {
		return nil, fmt.Errorf("%w: a recovery policy without a valid effective time", errRecordInvalid)
	}
	p := &RecoveryPolicy{EffectiveSince: m.GetEffectiveSince().AsTime()}
	for _, o := range m.GetObjects() {
		p.Objects = append(p.Objects, RecoveryPolicyObject{Role: o.GetRole(), Name: o.GetName(), UID: o.GetUid(), Generation: o.GetGeneration()})
	}
	if err := checkPolicy(*p); err != nil {
		return nil, err
	}
	return p, nil
}

// checkpointMessage converts a checkpoint.
func checkpointMessage(c LogCheckpoint) (*providerv1.EALCheckpoint, error) {
	head, err := hex.DecodeString(c.HeadDigest)
	if err != nil || len(head) != sha256.Size {
		return nil, fmt.Errorf("%w: the checkpoint's head digest is not a SHA-256 digest", errRecordInvalid)
	}
	ids := make([][]byte, 0, len(c.RevokedEnrolments))
	for _, s := range c.RevokedEnrolments {
		id, err := decodeHexID("revoked enrolment id", s)
		if err != nil || id == nil {
			return nil, fmt.Errorf("%w: a revoked enrolment id is not 16 bytes of hex", errRecordInvalid)
		}
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return bytes.Compare(ids[i], ids[j]) < 0 })
	consumed := slices.Clone(c.ConsumedRequests)
	slices.Sort(consumed)
	for i, u := range consumed {
		if u == "" || len(u) > maxRequestUIDLen || (i > 0 && consumed[i-1] == u) {
			return nil, fmt.Errorf("%w: the checkpoint's consumed requests are not distinct request uids", errRecordInvalid)
		}
	}
	m := &providerv1.EALCheckpoint{
		Head:                &providerv1.EALPosition{Generation: c.Head.Incarnation, Seq: c.Head.Seq},
		HeadDigest:          head,
		HighestCounter:      c.HighestCounter,
		HighestGeneration:   c.HighestGeneration,
		RevokedEnrolmentIds: ids, ProviderRetired: c.ProviderRetired,
		ConsumedRequestUids: consumed,
	}
	if c.Policy != nil {
		pm, err := policyMessage(*c.Policy)
		if err != nil {
			return nil, err
		}
		m.RecoveryPolicy = pm
	}
	certified, err := certifiedMessages(c.CertifiedIssuers)
	if err != nil {
		return nil, err
	}
	m.CertifiedIssuers = certified
	for i, f := range c.FenceFloors {
		if f.RequestUID == "" || len(f.RequestUID) > maxRequestUIDLen || f.Counter == 0 ||
			(i > 0 && c.FenceFloors[i-1].RequestUID >= f.RequestUID) {
			return nil, fmt.Errorf("%w: the checkpoint's fence floors are not distinct requests in order with a counter", errRecordInvalid)
		}
		m.FenceFloors = append(m.FenceFloors, &providerv1.EALFenceFloor{RequestUid: f.RequestUID, Counter: f.Counter})
	}
	if m.HostActions, m.FinishedHostActions, err = checkpointHostActionMessages(c.HostActions, c.FinishedHostActions); err != nil {
		return nil, err
	}
	if c.OpenBatch != nil {
		// The checkpoint's own generation is below the batch's: it is
		// written before the batch's generation advance.
		if m.OpenBatch, err = batchOpenMessage(*c.OpenBatch, 0); err != nil {
			return nil, err
		}
	}
	if m.FinishedBatches, err = finishedBatchMessages(c.FinishedBatches); err != nil {
		return nil, err
	}
	return m, nil
}

// sealRecord signs body with signer and returns the stored object: the
// exact bytes of a SignedBlob {body, signature, signer certificate, body
// type}.
func sealRecord(sig, issuerDER, body []byte) ([]byte, error) {
	return proto.MarshalOptions{Deterministic: true}.Marshal(&providerv1.SignedBlob{
		Body: body, Signature: sig, SignerCertificate: issuerDER, BodyType: operation.BodyTypeEALRecord,
	})
}

// openedRecord is a verified record.
type openedRecord struct {
	rec    LogRecord
	body   []byte
	digest []byte
	prev   []byte
}

// openRecord verifies a stored record object and decodes it: a SignedBlob
// with no unknown field and the record body type; a signer certificate that
// is an authority generation issuer (a path-length-0 CA naming the
// authority of this install) signed by one of anchors; a low-S ECDSA P-256
// signature over the record's signature input by that issuer's key; a body
// that decodes strictly as a record of this install whose authority
// generation is the issuer's. Validity periods are not checked: a record
// outlives the certificate of the key that signed it, and the anchor
// signature and the generation binding are what tie it to the authority.
// The signer must name trustDomain. A generation advance and a restore
// record must name their own signer's certificate as the new issuer's.
func openRecord(blob []byte, anchors []*x509.Certificate, trustDomain string, installID []byte) (openedRecord, error) {
	var sb providerv1.SignedBlob
	if err := proto.Unmarshal(blob, &sb); err != nil || len(sb.ProtoReflect().GetUnknown()) != 0 {
		return openedRecord{}, fmt.Errorf("%w: the object is not a signed record", errRecordInvalid)
	}
	if sb.GetBodyType() != operation.BodyTypeEALRecord {
		return openedRecord{}, fmt.Errorf("%w: the body type is not %s", errRecordInvalid, operation.BodyTypeEALRecord)
	}
	cert, err := x509.ParseCertificate(sb.GetSignerCertificate())
	if err != nil {
		return openedRecord{}, fmt.Errorf("%w: the signer certificate does not parse", errRecordInvalid)
	}
	if (!cert.IsCA || !cert.MaxPathLenZero || cert.MaxPathLen != 0 || cert.KeyUsage&x509.KeyUsageCertSign == 0) &&
		!mutationOff(guardLogRecordIssuerProfile) {
		return openedRecord{}, fmt.Errorf("%w: the signer is not an authority generation issuer", errRecordInvalid)
	}
	name, err := grantverify.CertAuthorityName(cert, "")
	if err != nil || !bytes.Equal(name.InstallID, installID) || (name.TrustDomain != trustDomain && !mutationOff(guardLogRecordTrustDomain)) {
		return openedRecord{}, fmt.Errorf("%w: the signer does not name this install's authority", errRecordInvalid)
	}
	if !underAnchor(cert, anchors) && !mutationOff(guardLogRecordAnchor) {
		return openedRecord{}, fmt.Errorf("%w: the signer is not certified by the authority anchor", errRecordInvalid)
	}
	input, err := operation.AuthorityRecordSignatureInput(sb.GetBody())
	if err != nil {
		return openedRecord{}, fmt.Errorf("%w: %w", errRecordInvalid, err)
	}
	pub, ok := cert.PublicKey.(*ecdsa.PublicKey)
	d := sha256.Sum256(input)
	if (!ok || pub.Curve != elliptic.P256() || !grantverify.IsLowS(sb.GetSignature(), pub.Curve) ||
		!ecdsa.VerifyASN1(pub, d[:], sb.GetSignature())) && !mutationOff(guardLogRecordSignature) {
		return openedRecord{}, fmt.Errorf("%w: the signature does not verify", errRecordInvalid)
	}
	m, err := operation.DecodeAuthorityRecord(sb.GetBody())
	if err != nil {
		return openedRecord{}, fmt.Errorf("%w: %w", errRecordInvalid, err)
	}
	if !bytes.Equal(m.GetInstallId(), installID) {
		return openedRecord{}, fmt.Errorf("%w: the record names another install", errRecordInvalid)
	}
	if m.GetAuthorityGeneration() != name.Generation && !mutationOff(guardLogRecordGeneration) {
		return openedRecord{}, fmt.Errorf("%w: the record's generation is not its signer's", errRecordInvalid)
	}
	rec, err := logRecordOf(m, hex.EncodeToString(installID))
	if err != nil {
		return openedRecord{}, err
	}
	if d := issuerDigestOf(rec); d != "" && d != CertDigest(cert) && !mutationOff(guardRecordIssuerDigestIsSigner) {
		return openedRecord{}, fmt.Errorf("%w: the record names another issuer certificate than its signer's", errRecordInvalid)
	}
	sum := sha256.Sum256(sb.GetBody())
	rec.Digest = hex.EncodeToString(sum[:])
	return openedRecord{rec: rec, body: sb.GetBody(), digest: sum[:], prev: m.GetPrevDigest()}, nil
}

// issuerDigestOf is the new issuer certificate digest a generation advance
// or a restore record names ("" for other kinds).
func issuerDigestOf(r LogRecord) string {
	switch {
	case r.Kind == LogRecordGenerationAdvance && r.Advance != nil:
		return r.Advance.IssuerCertDigest
	case r.Kind == LogRecordCeremony && r.Restore != nil:
		return r.Restore.IssuerCertDigest
	case r.Kind == LogRecordClockFloorReset && r.Reset != nil:
		return r.Reset.IssuerCertDigest
	}
	return ""
}

// underAnchor reports whether cert is signed by one of anchors.
func underAnchor(cert *x509.Certificate, anchors []*x509.Certificate) bool {
	for _, a := range anchors {
		if a != nil && bytes.Equal(cert.RawIssuer, a.RawSubject) && cert.CheckSignatureFrom(a) == nil {
			return true
		}
	}
	return false
}

// logRecordOf converts a decoded record, checking the kind-specific fields.
func logRecordOf(m *providerv1.EALRecord, installHex string) (LogRecord, error) {
	rec := LogRecord{
		Kind: kindOf(m.GetKind()), InstallID: installHex, ProviderUID: m.GetProviderUid(),
		Position:   LogPosition{Incarnation: m.GetIncarnation(), Seq: m.GetSeq()},
		Generation: m.GetAuthorityGeneration(), Counter: m.GetCounter(), HostID: m.GetHostId(),
	}
	if rec.Kind == LogRecordCeremony && m.GetClockFloorReset() != nil {
		rec.Kind = LogRecordClockFloorReset
	}
	if len(m.GetTermNonce()) != 0 {
		rec.TermNonce = hex.EncodeToString(m.GetTermNonce())
	}
	if len(m.GetEnrolmentId()) != 0 {
		rec.EnrolmentID = hex.EncodeToString(m.GetEnrolmentId())
	}
	cp := m.GetCheckpoint()
	switch {
	case rec.Kind == LogRecordGenesis && (len(m.GetPrevDigest()) != 0 || rec.Position.Seq != 1):
		return rec, fmt.Errorf("%w: a genesis record not at the start of an incarnation, or chained", errRecordInvalid)
	case rec.Kind != LogRecordGenesis && len(m.GetPrevDigest()) != sha256.Size:
		return rec, fmt.Errorf("%w: a record without a previous digest", errRecordInvalid)
	case rec.Kind == LogRecordReserve && rec.Counter == 0:
		return rec, fmt.Errorf("%w: a reservation of counter 0", errRecordInvalid)
	case rec.Kind != LogRecordReserve && rec.Counter != 0:
		return rec, fmt.Errorf("%w: a counter in a record that reserves none", errRecordInvalid)
	case rec.Kind == LogRecordRevokeHost && (rec.HostID == "" || rec.EnrolmentID == ""):
		return rec, fmt.Errorf("%w: a revocation names no host enrolment", errRecordInvalid)
	case (rec.Kind == LogRecordCheckpoint) != (cp != nil):
		return rec, fmt.Errorf("%w: a checkpoint payload on another kind, or a checkpoint without one", errRecordInvalid)
	case (rec.Kind == LogRecordRecoveryPolicy) != (m.GetRecoveryPolicy() != nil):
		return rec, fmt.Errorf("%w: a recovery policy payload on another kind, or a recovery policy record without one", errRecordInvalid)
	case rec.Kind != LogRecordRequestConsumed && rec.Kind != LogRecordCeremony && rec.Kind != LogRecordHostAction &&
		rec.Kind != LogRecordClockFloorReset &&
		(m.GetRequestUid() != "" || len(m.GetSpecDigest()) != 0 || len(m.GetApprovals()) != 0) &&
		!mutationOff(guardRecordRequestFieldsOnlyConsumed):
		return rec, fmt.Errorf("%w: a request uid, spec digest or approval list on a record that consumes no request", errRecordInvalid)
	case (rec.Kind == LogRecordGenerationAdvance) != (m.GetGenerationAdvance() != nil):
		return rec, fmt.Errorf("%w: a generation advance payload on another kind, or a generation advance without one", errRecordInvalid)
	case (rec.Kind == LogRecordIssuerCertified) != (m.GetIssuerCertified() != nil):
		return rec, fmt.Errorf("%w: an issuer certification payload on another kind, or an issuer certification without one",
			errRecordInvalid)
	case (rec.Kind == LogRecordHostAction) != (m.GetHostAction() != nil):
		return rec, fmt.Errorf("%w: a host action payload on another kind, or a host action record without one", errRecordInvalid)
	case (rec.Kind == LogRecordCeremony) != (m.GetAuthorityRestore() != nil):
		return rec, fmt.Errorf("%w: a restore payload on another kind, or a ceremony record without one", errRecordInvalid)
	case (rec.Kind == LogRecordClockFloorReset) != (m.GetClockFloorReset() != nil):
		return rec, fmt.Errorf("%w: a clock-floor reset payload on another kind than a ceremony", errRecordInvalid)
	case (rec.Kind == LogRecordGenerationBatchOpen) != (m.GetGenerationBatchOpen() != nil):
		return rec, fmt.Errorf("%w: a batch open payload on another kind, or a batch open record without one", errRecordInvalid)
	case (rec.Kind == LogRecordGenerationBatchClose) != (m.GetGenerationBatchClose() != nil):
		return rec, fmt.Errorf("%w: a batch close payload on another kind, or a batch close record without one", errRecordInvalid)
	case rec.Position.Seq == 1 && rec.Kind != LogRecordGenesis && rec.Kind != LogRecordCeremony &&
		!mutationOff(guardLogIncarnationOpener):
		return rec, fmt.Errorf("%w: an incarnation opened by a record that is neither a genesis nor a restore", errRecordInvalid)
	case rec.Kind == LogRecordCeremony && (rec.Position.Seq != 1 || rec.Generation != rec.Position.Incarnation) &&
		!mutationOff(guardLogIncarnationOpener):
		return rec, fmt.Errorf("%w: a restore record that does not open an incarnation of its own generation", errRecordInvalid)
	}
	switch rec.Kind {
	case LogRecordGenerationAdvance:
		a, err := advanceOf(m.GetGenerationAdvance(), rec.Generation)
		if err != nil {
			return rec, err
		}
		rec.Advance = a
	case LogRecordIssuerCertified:
		c, err := certificationOf(m.GetIssuerCertified())
		if err != nil {
			return rec, err
		}
		rec.Certified = c
	case LogRecordCeremony:
		r, err := restoreOf(m, rec.Position)
		if err != nil {
			return rec, err
		}
		rec.Restore = r
	case LogRecordHostAction:
		if err := hostActionOf(m, &rec); err != nil {
			return rec, err
		}
	case LogRecordGenerationBatchOpen:
		b, err := batchOpenOf(m.GetGenerationBatchOpen(), rec.Generation)
		if err != nil {
			return rec, err
		}
		rec.BatchOpen = b
	case LogRecordGenerationBatchClose:
		c, err := batchCloseOf(m.GetGenerationBatchClose(), rec.Generation)
		if err != nil {
			return rec, err
		}
		rec.BatchClose = c
	case LogRecordClockFloorReset:
		if err := resetOf(m, &rec); err != nil {
			return rec, err
		}
	}
	if rec.Kind == LogRecordRequestConsumed {
		c, err := consumedOf(m)
		if err != nil {
			return rec, err
		}
		rec.Consumed = c
	}
	if rec.Kind == LogRecordRecoveryPolicy {
		p, err := policyOf(m.GetRecoveryPolicy())
		if err != nil {
			return rec, err
		}
		rec.Policy = p
	}
	if cp != nil {
		if cp.GetHead() == nil || len(cp.GetHeadDigest()) != sha256.Size {
			return rec, fmt.Errorf("%w: a checkpoint without its head", errRecordInvalid)
		}
		c := &LogCheckpoint{
			Head:       LogPosition{Incarnation: cp.GetHead().GetGeneration(), Seq: cp.GetHead().GetSeq()},
			HeadDigest: hex.EncodeToString(cp.GetHeadDigest()), HighestCounter: cp.GetHighestCounter(),
			HighestGeneration: cp.GetHighestGeneration(), ProviderRetired: cp.GetProviderRetired(),
		}
		var last []byte
		for _, id := range cp.GetRevokedEnrolmentIds() {
			if len(id) != recordIDLen || (last != nil && bytes.Compare(last, id) >= 0) {
				return rec, fmt.Errorf("%w: the checkpoint's revoked enrolments are not distinct 16-byte ids in order", errRecordInvalid)
			}
			last = id
			c.RevokedEnrolments = append(c.RevokedEnrolments, hex.EncodeToString(id))
		}
		uids := cp.GetConsumedRequestUids()
		for i, u := range uids {
			if u == "" || len(u) > maxRequestUIDLen || (i > 0 && uids[i-1] >= u) {
				return rec, fmt.Errorf("%w: the checkpoint's consumed requests are not distinct request uids in order", errRecordInvalid)
			}
			c.ConsumedRequests = append(c.ConsumedRequests, u)
		}
		if pm := cp.GetRecoveryPolicy(); pm != nil {
			p, err := policyOf(pm)
			if err != nil {
				return rec, err
			}
			c.Policy = p
		}
		certified, err := certifiedOf(cp.GetCertifiedIssuers())
		if err != nil {
			return rec, err
		}
		c.CertifiedIssuers = certified
		floors := cp.GetFenceFloors()
		for i, f := range floors {
			if f.GetRequestUid() == "" || len(f.GetRequestUid()) > maxRequestUIDLen || f.GetCounter() == 0 ||
				(i > 0 && floors[i-1].GetRequestUid() >= f.GetRequestUid()) {
				return rec, fmt.Errorf("%w: the checkpoint's fence floors are not distinct requests in order with a counter", errRecordInvalid)
			}
			c.FenceFloors = append(c.FenceFloors, FenceFloor{RequestUID: f.GetRequestUid(), Counter: f.GetCounter()})
		}
		if c.HostActions, c.FinishedHostActions, err = checkpointHostActionsOf(cp); err != nil {
			return rec, err
		}
		if ob := cp.GetOpenBatch(); ob != nil {
			// Written before the batch's generation advance: below the
			// batch's generation.
			if c.OpenBatch, err = batchOpenOf(ob, rec.Generation); err != nil {
				return rec, err
			}
		}
		if c.FinishedBatches, err = finishedBatchesOf(cp.GetFinishedBatches()); err != nil {
			return rec, err
		}
		if (!bytes.Equal(cp.GetHeadDigest(), m.GetPrevDigest()) || c.Head.Next() != rec.Position) && !mutationOff(guardLogCheckpointHead) {
			return rec, fmt.Errorf("%w: the checkpoint does not summarise the record before it", errRecordInvalid)
		}
		rec.Checkpoint = c
	}
	return rec, nil
}
