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
	LogRecordGenesis:        providerv1.EALRecordKind_EAL_RECORD_KIND_GENESIS,
	LogRecordReserve:        providerv1.EALRecordKind_EAL_RECORD_KIND_RESERVE,
	LogRecordCheckpoint:     providerv1.EALRecordKind_EAL_RECORD_KIND_CHECKPOINT,
	LogRecordRevokeHost:     providerv1.EALRecordKind_EAL_RECORD_KIND_REVOKE_HOST,
	LogRecordRetireProvider: providerv1.EALRecordKind_EAL_RECORD_KIND_RETIRE_PROVIDER,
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
	kind, ok := recordKinds[rec.Kind]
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
	}
	return proto.MarshalOptions{Deterministic: true}.Marshal(m)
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
	return &providerv1.EALCheckpoint{
		Head:                &providerv1.EALPosition{Generation: c.Head.Incarnation, Seq: c.Head.Seq},
		HeadDigest:          head,
		HighestCounter:      c.HighestCounter,
		HighestGeneration:   c.HighestGeneration,
		RevokedEnrolmentIds: ids, ProviderRetired: c.ProviderRetired,
	}, nil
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
func openRecord(blob []byte, anchors []*x509.Certificate, installID []byte) (openedRecord, error) {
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
	if err != nil || !bytes.Equal(name.InstallID, installID) {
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
	sum := sha256.Sum256(sb.GetBody())
	rec.Digest = hex.EncodeToString(sum[:])
	return openedRecord{rec: rec, body: sb.GetBody(), digest: sum[:], prev: m.GetPrevDigest()}, nil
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
		if (!bytes.Equal(cp.GetHeadDigest(), m.GetPrevDigest()) || c.Head.Next() != rec.Position) && !mutationOff(guardLogCheckpointHead) {
			return rec, fmt.Errorf("%w: the checkpoint does not summarise the record before it", errRecordInvalid)
		}
		rec.Checkpoint = c
	}
	return rec, nil
}
