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
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"

	"google.golang.org/protobuf/proto"

	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// External authority log records are signed by the authority generation's
// issuer key in its record role: the signature input frames an EALRecord
// exactly as a host-signed message is framed, with the authority domain
// separator in place of the host one, so neither signature can be read as
// the other, and no record input can be read as a certificate's signed part
// (a DER structure starts with a SEQUENCE byte, the separator with "v").

// AuthorityDomainSeparator starts the signature input of every authority
// log record: the 30 ASCII bytes "virtrigaud.authority-signed.v1" and one
// zero byte.
const AuthorityDomainSeparator = "virtrigaud.authority-signed.v1\x00"

// BodyTypeEALRecord is the body type of an external authority log record.
const BodyTypeEALRecord = "provider.v1.EALRecord"

// AuthorityRecordVersion is the record_version this build writes and the
// only one it reads.
const AuthorityRecordVersion = 1

// MaxAuthorityRecordBytes bounds a record body (a checkpoint carrying
// 10,000 revoked enrolments is about 200 KB).
const MaxAuthorityRecordBytes = 1 << 20

// authorityIDLen is the length of an install id, an enrolment id and a term
// nonce in a record.
const authorityIDLen = 16

// AuthorityRecordSignatureInput frames body (an EALRecord's exact bytes) for
// the authority signature: AuthorityDomainSeparator, the body type's length
// as a 2-byte big-endian integer, the body type, the body's length as a
// 4-byte big-endian integer, and the body.
func AuthorityRecordSignatureInput(body []byte) ([]byte, error) {
	if len(body) == 0 || len(body) > MaxAuthorityRecordBytes {
		return nil, fmt.Errorf("authority record body of %d bytes is outside 1 to %d", len(body), MaxAuthorityRecordBytes)
	}
	m := make([]byte, 0, len(AuthorityDomainSeparator)+2+len(BodyTypeEALRecord)+4+len(body))
	m = append(m, AuthorityDomainSeparator...)
	m = binary.BigEndian.AppendUint16(m, uint16(len(BodyTypeEALRecord)))
	m = append(m, BodyTypeEALRecord...)
	m = binary.BigEndian.AppendUint32(m, uint32(len(body))) // #nosec G115 -- bounded above
	return append(m, body...), nil
}

// errAuthorityInput is wrapped by every refusal of CheckAuthorityRecordInput.
var errAuthorityInput = errors.New("not an authority record signature input")

// CheckAuthorityRecordInput checks that input is the signature input of a
// well-formed authority log record of installID at generation: the frame of
// AuthorityRecordSignatureInput, a body that decodes strictly (no unknown
// field) as an EALRecord of the supported version naming installID, signed
// under generation, for a Provider, at a position, of a defined kind. A
// record signer checks it before it signs, so the issuer key's record role
// signs nothing else.
func CheckAuthorityRecordInput(input, installID []byte, generation uint64) error {
	rec, err := AuthorityRecordOfInput(input)
	if err != nil {
		return err
	}
	switch {
	case !bytes.Equal(rec.GetInstallId(), installID):
		return fmt.Errorf("%w: the record names another install", errAuthorityInput)
	case rec.GetAuthorityGeneration() != generation:
		return fmt.Errorf("%w: the record names generation %d, not the signer's %d", errAuthorityInput,
			rec.GetAuthorityGeneration(), generation)
	}
	return nil
}

// AuthorityRecordOfInput decodes the record a signature input frames
// (AuthorityRecordSignatureInput), checked as DecodeAuthorityRecord checks
// it, without binding it to an install or a generation.
func AuthorityRecordOfInput(input []byte) (*providerv1.EALRecord, error) {
	rest, ok := bytes.CutPrefix(input, []byte(AuthorityDomainSeparator))
	if !ok || len(rest) < 2 {
		return nil, fmt.Errorf("%w: no authority domain separator", errAuthorityInput)
	}
	n := int(binary.BigEndian.Uint16(rest))
	rest = rest[2:]
	if n != len(BodyTypeEALRecord) || len(rest) < n+4 || string(rest[:n]) != BodyTypeEALRecord {
		return nil, fmt.Errorf("%w: the body type is not %s", errAuthorityInput, BodyTypeEALRecord)
	}
	rest = rest[n:]
	bl := binary.BigEndian.Uint32(rest)
	body := rest[4:]
	if uint64(bl) != uint64(len(body)) || len(body) == 0 || len(body) > MaxAuthorityRecordBytes {
		return nil, fmt.Errorf("%w: the body length does not match", errAuthorityInput)
	}
	rec, err := DecodeAuthorityRecord(body)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errAuthorityInput, err)
	}
	return rec, nil
}

// CertifiesGeneration reports whether input frames an issuer_certified
// record of generation g's issuer (the one record an issuer key of the
// generation before g still signs while a ceremony records g's
// certification).
func CertifiesGeneration(input []byte, g uint64) bool {
	rec, err := AuthorityRecordOfInput(input)
	return err == nil && rec.GetKind() == providerv1.EALRecordKind_EAL_RECORD_KIND_ISSUER_CERTIFIED &&
		rec.GetIssuerCertified().GetGeneration() == g
}

// DecodeAuthorityRecord decodes body strictly as an EALRecord and checks the
// fields every record carries: the supported record_version, a 16-byte
// install id, a Provider uid, an incarnation and a sequence number of at
// least 1, a defined kind, an authority generation of at least 1, and, when
// set, a 16-byte term nonce and enrolment id.
func DecodeAuthorityRecord(body []byte) (*providerv1.EALRecord, error) {
	rec := &providerv1.EALRecord{}
	if err := (proto.UnmarshalOptions{}).Unmarshal(body, rec); err != nil {
		return nil, fmt.Errorf("the body is not an EALRecord: %w", err)
	}
	if len(rec.ProtoReflect().GetUnknown()) != 0 {
		return nil, errors.New("the record carries an unknown field")
	}
	_, defined := providerv1.EALRecordKind_name[int32(rec.GetKind())]
	switch {
	case rec.GetRecordVersion() != AuthorityRecordVersion:
		return nil, fmt.Errorf("record version %d is not %d", rec.GetRecordVersion(), AuthorityRecordVersion)
	case len(rec.GetInstallId()) != authorityIDLen:
		return nil, errors.New("the install id is not 16 bytes")
	case rec.GetProviderUid() == "":
		return nil, errors.New("the record names no Provider")
	case rec.GetIncarnation() == 0 || rec.GetSeq() == 0:
		return nil, errors.New("the record is at a zero position")
	case rec.GetKind() == providerv1.EALRecordKind_EAL_RECORD_KIND_UNSPECIFIED || !defined:
		return nil, errors.New("the record kind is not defined")
	case rec.GetAuthorityGeneration() == 0:
		return nil, errors.New("the record names no authority generation")
	case len(rec.GetTermNonce()) != 0 && len(rec.GetTermNonce()) != authorityIDLen:
		return nil, errors.New("the term nonce is not 16 bytes")
	case len(rec.GetEnrolmentId()) != 0 && len(rec.GetEnrolmentId()) != authorityIDLen:
		return nil, errors.New("the enrolment id is not 16 bytes")
	}
	return rec, nil
}

// AuthorityRecordSigner signs external authority log records with the
// current authority generation's issuer key in its record role. It checks
// every input with CheckAuthorityRecordInput first. Implementations never
// log, return or put in an error any key material.
type AuthorityRecordSigner interface {
	// InstallID is the 16-byte install id the records name.
	InstallID() []byte
	// AuthorityGeneration is the generation whose issuer signs.
	AuthorityGeneration() uint64
	// SignAuthorityRecord signs input (AuthorityRecordSignatureInput of a
	// record) and returns the ECDSA signature (ASN.1 DER, low-S) and the
	// DER certificate of the issuer key that made it.
	SignAuthorityRecord(ctx context.Context, input []byte) (signature, issuerCert []byte, err error)
}
