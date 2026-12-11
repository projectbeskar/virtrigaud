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

package hostidentity

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/x509"
	"encoding/asn1"
	"encoding/binary"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/projectbeskar/virtrigaud/internal/operation/grantverify"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// Signed host answers. A per-host agent signs an answer about one operation,
// one VM placement or itself with its enrolled host key; the Provider relays
// it unchanged; the manager verifies it here without trusting the Provider.
// The agent (internal/agent/answer) builds the signature input with
// AnswerSignatureInput, so both sides frame the signed bytes the same way.

// AnswerDomainSeparator starts the signature input of every message a host
// signs: the 25 ASCII bytes "virtrigaud.host-signed.v1" and a zero byte.
const AnswerDomainSeparator = "virtrigaud.host-signed.v1\x00"

// The closed set of body types of a signed host answer. Each is the protobuf
// full name of its message.
const (
	// BodyTypeOperationAnswer answers TaskStatus: one operation.
	BodyTypeOperationAnswer = "provider.v1.OperationAnswer"
	// BodyTypeVMAnswer answers Describe: one VM placement.
	BodyTypeVMAnswer = "provider.v1.VMAnswer"
	// BodyTypeHostAnswer answers GetHostInfo: the host.
	BodyTypeHostAnswer = "provider.v1.HostAnswer"
)

// Body types of the host ledger protocol (development builds).
// VerifyAnswer accepts a ChallengeAnswer and an AuthorityAnswer when the
// expectation names them; an OperationReceipt is not an answer to a request
// (it carries no nonce) and is verified only by VerifyReceipt.
const (
	// BodyTypeOperationReceipt is a host's receipt for an accepted
	// operation (CreateResponse and TaskResponse operation_receipt).
	BodyTypeOperationReceipt = "provider.v1.OperationReceipt"
	// BodyTypeChallengeAnswer is a host's answer to an attestation
	// challenge request (ChallengeResponse.host_answer).
	BodyTypeChallengeAnswer = "provider.v1.ChallengeAnswer"
	// BodyTypeAuthorityAnswer is a host's answer to an authority grant
	// (AuthorityResponse.host_answer).
	BodyTypeAuthorityAnswer = "provider.v1.AuthorityAnswer"
)

// ReservedBodyTypes are the body types of the host ledger protocol that
// VerifyAnswer refuses unless the expectation names one of the two answer
// types among them; an OperationReceipt is always refused by VerifyAnswer.
var ReservedBodyTypes = []string{BodyTypeOperationReceipt, BodyTypeChallengeAnswer, BodyTypeAuthorityAnswer}

// Size limits of a signed host answer.
const (
	// MaxAnswerBodyBytes bounds the body.
	MaxAnswerBodyBytes = 64 << 10
	// MaxAnswerBodyTypeBytes bounds the body type.
	MaxAnswerBodyTypeBytes = 64
	// MaxAnswerSignatureBytes bounds the signature.
	MaxAnswerSignatureBytes = 160
	// MaxAnswerCertBytes bounds the signer certificate.
	MaxAnswerCertBytes = 8192
	// MaxAnswerBlobBytes bounds the encoded SignedBlob in a response field.
	MaxAnswerBlobBytes = 74 << 10
	// MaxAnswerDetailBytes bounds the encoded SignedBlob in a status detail.
	MaxAnswerDetailBytes = 16 << 10
	// AnswerNonceLen is the length of a request nonce.
	AnswerNonceLen = 16
	// ChainPositionLen is the length of a chain position: store id (16),
	// big-endian sequence number (8), head (32).
	ChainPositionLen = 16 + 8 + 32
	// CheckpointInterval is the checkpoint interval of an identity-mode
	// agent's store: it keeps the head of each of its last CheckpointInterval
	// commits and every checkpoint head.
	CheckpointInterval = 1024
)

// QuarantineReasons are the state reasons of a quarantined agent store, the
// only values an answer may carry in state_reason.
var QuarantineReasons = []string{
	"journal_corrupt", "rolled_back", "inconsistent_store", "anchor_missing", "anchor_corrupt", "journal_missing", "io_error",
}

// LedgerQuarantineReasons are the state reasons of an agent store the host
// ledger protocol quarantined (an attestation or a ledger mark that did not
// match its chain, or a retire-if-unknown that found a trace of an unknown
// operation). An answer may carry one only to a request that asked for the
// ledger protocol (a ledger version of at least 1, or a host authority
// request); an agent reports rolled_back to any other.
var LedgerQuarantineReasons = []string{
	"ledger_store_mismatch", "ledger_ahead", "ledger_mismatch", "ledger_unverifiable", "unknown_op_trace", "hw_regressed",
	"admin_quarantine",
}

// ErrAnswer is wrapped by every error VerifyAnswer returns. A caller treats
// any of them as "no answer": never negative, never positive.
var ErrAnswer = errors.New("host answer refused")

// answerBodyTypes is the closed set of answers to a request.
var answerBodyTypes = []string{BodyTypeOperationAnswer, BodyTypeVMAnswer, BodyTypeHostAnswer, BodyTypeChallengeAnswer,
	BodyTypeAuthorityAnswer}

// AnswerSignatureInput returns the exact bytes a host signs for body of
// bodyType: AnswerDomainSeparator, the length of bodyType as a 2-byte
// big-endian integer, bodyType, the length of body as a 4-byte big-endian
// integer, body.
func AnswerSignatureInput(bodyType string, body []byte) ([]byte, error) {
	if len(bodyType) == 0 || len(bodyType) > MaxAnswerBodyTypeBytes {
		return nil, fmt.Errorf("body type of %d bytes", len(bodyType))
	}
	if len(body) > MaxAnswerBodyBytes {
		return nil, fmt.Errorf("body of %d bytes exceeds %d", len(body), MaxAnswerBodyBytes)
	}
	m := make([]byte, 0, len(AnswerDomainSeparator)+2+len(bodyType)+4+len(body))
	m = append(m, AnswerDomainSeparator...)
	m = binary.BigEndian.AppendUint16(m, uint16(len(bodyType))) // #nosec G115 -- bounded above
	m = append(m, bodyType...)
	m = binary.BigEndian.AppendUint32(m, uint32(len(body))) // #nosec G115 -- bounded above
	return append(m, body...), nil
}

// AnswerExpectation is what the manager expects of one answer: everything a
// verified answer must match comes from the manager's own state for the
// request it made, never from the answer or the Provider.
type AnswerExpectation struct {
	// BodyType is the body type the request's RPC answers with.
	BodyType string
	// Anchors are the host-agent subordinate CA certificates.
	Anchors *x509.CertPool
	// HostURI is the URI identity of the host the manager chose for the
	// request (HostURI of the trust domain, the Host's namespace and name).
	HostURI string
	// HostName is the Host's name (the only common name a host certificate
	// may carry).
	HostName string
	// HostID is the host identity the answer must name.
	HostID string
	// Pins are the Host's pinned agent keys (SPKIPin).
	Pins []string
	// ProviderUID is the Provider's metadata.uid.
	ProviderUID string
	// InstallID is the manager installation's 16-byte identifier.
	InstallID []byte
	// EnrolmentID is the Host's current 16-byte enrolment identifier.
	EnrolmentID []byte
	// Nonce is the 16-byte nonce the manager drew for this request.
	Nonce []byte
	// InventoryVersion is the inventory version the manager sent in a
	// GetHostInfo request (0: it asked for no inventory). Only a HostAnswer
	// uses it: its inventory must echo it (VerifyInventory).
	InventoryVersion uint32
	// RenewalVersion is the renewal version the manager sent in a GetHostInfo
	// request (0: it asked for no renewal request). Only a HostAnswer uses
	// it: a pending renewal request is allowed only when it is at least 1,
	// and must pass VerifyRenewal.
	RenewalVersion uint32
	// StoreCapacityVersion is the store capacity version the manager sent in
	// a GetHostInfo request (0: it asked for none). Only a HostAnswer uses
	// it: a store capacity is allowed only when it is at least 1, and must
	// pass VerifyStoreCapacity.
	StoreCapacityVersion uint32
	// StorageVersion is the storage version the manager sent in a GetHostInfo
	// request (0: it asked for none). Only a HostAnswer uses it: a storage
	// state is allowed only when it is at least 1, and must pass
	// VerifyStorage.
	StorageVersion uint32
	// LedgerVersion is the host ledger version the manager sent in the
	// request (0: it asked for none). With 0, an operation, VM or host answer
	// that sets any host ledger field is refused; with 1 or more, the answer
	// must echo it and its ledger fields must follow their rules (a host
	// answer must carry its ledger state). A challenge or authority answer
	// always follows the ledger rules and echoes 0.
	LedgerVersion uint32
	// ContinuitySeq is the continuity_seq the request named (0: none). It is
	// recorded with the answer's continuity head in the ledger evidence.
	ContinuitySeq uint64
	// ChallengePurpose is the purpose a challenge request asked for; only a
	// ChallengeAnswer uses it.
	ChallengePurpose providerv1.ChallengePurpose
	// GrantKind is the grant kind the authority request carried, and
	// GrantDigest its grantverify.GrantDigest; only an AuthorityAnswer uses
	// them.
	GrantKind   providerv1.GrantKind
	GrantDigest []byte
	// FencingMode reports that the manager holds the host's current
	// enrolment in fencing mode (development builds): the answer must be
	// signed with a fencing-mode certificate, and its fencing fields follow
	// their rules (fencing_answer.go). False: the certificate must be in
	// identity mode and no fencing field is allowed.
	FencingMode bool
	// FencingVersion is the fencing version the manager sent in a host or
	// challenge request (0: it asked for none); the answer of a host in
	// fencing mode must echo it, with its fencing state exactly when it is
	// at least 1.
	FencingVersion uint32
	// AfterOpID is the inherited operations cursor an activation request
	// carried; its answer must echo it.
	AfterOpID []byte
	// Now is the manager's clock.
	Now time.Time
}

// ChainPosition is a position in a host's operation store.
type ChainPosition struct {
	// StoreID identifies the store.
	StoreID [16]byte
	// Seq is the sequence number of the last commit, at least 1.
	Seq uint64
	// Head is the chain head at Seq.
	Head [32]byte
}

// VerifiedAnswer is an answer that passed VerifyAnswer. Exactly one of
// Operation, VM and Host is set, by body type.
type VerifiedAnswer struct {
	// Context is the answer's context.
	Context *providerv1.AnswerContext
	// Position is Context.chain_position decoded.
	Position ChainPosition
	// Operation is the body of an OperationAnswer.
	Operation *providerv1.OperationAnswer
	// VM is the body of a VMAnswer.
	VM *providerv1.VMAnswer
	// Host is the body of a HostAnswer.
	Host *providerv1.HostAnswer
	// Challenge is the body of a ChallengeAnswer.
	Challenge *providerv1.ChallengeAnswer
	// Authority is the body of an AuthorityAnswer.
	Authority *providerv1.AuthorityAnswer
	// Record is the enrolment record of the answer's signer certificate.
	Record Record
	// Ledger is the host ledger state of a HostAnswer to a request that
	// asked for it, or of a ChallengeAnswer; nil otherwise.
	Ledger *providerv1.HostLedgerState
	// Attestation is the store's attestation record decoded from Ledger
	// (zero when Ledger is nil or does not report it).
	Attestation StoreAttestation
	// ContinuitySeq is the continuity_seq of the request (exp's).
	ContinuitySeq uint64
	// VerifiedAt is the manager's clock when the answer verified (exp's).
	VerifiedAt time.Time
	// Renewal is the host's pending renewal request of a HostAnswer that
	// carried one (VerifyRenewal passed); nil when it carried none.
	Renewal *VerifiedRenewal
	// SignerPin is the pin of the signer's key.
	SignerPin string
	// SignerCertificate is the signer's DER certificate.
	SignerCertificate []byte
	// BlobSHA256 is the SHA-256 of the deterministic encoding of the
	// SignedBlob (for audit).
	BlobSHA256 [32]byte

	// verified is set only by VerifyAnswer: a VerifiedAnswer built any other
	// way yields no ledger evidence.
	verified bool
	// nonce is the request nonce the answer carried (exp's).
	nonce []byte
}

// Ready reports whether the answer's agent state is READY: only such an
// answer can be definite.
func (v VerifiedAnswer) Ready() bool {
	return v.Context.GetAgentState() == providerv1.AgentState_AGENT_STATE_READY
}

// refuse wraps ErrAnswer with what failed.
func refuse(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrAnswer, fmt.Sprintf(format, args...))
}

// VerifyAnswer verifies blob against exp, in this order, each failure being
// "no answer": sizes; no unknown field in the SignedBlob; the body type is in
// the closed set and is the one exp names; the signer certificate is one DER
// ECDSA P-256 certificate with the agent certificate profile
// (CheckLeafProfile) whose URI subject alternative names are exactly the
// host URI exp names and one enrolment record; it chains to exp.Anchors for
// server authentication at exp.Now; its key is one of exp.Pins; the
// signature over AnswerSignatureInput is a low-S DER ECDSA signature that
// verifies; the body decodes with no unknown field in it or any nested
// message, no undefined enum value, no field reserved for the host ledger
// protocol (CheckNoLedgerFields) or for host-scoped fencing
// (CheckNoFencingFields), and every field rule of its type; the
// nonce is exp.Nonce; the Provider UID, host, installation and enrolment are
// exp's and the certificate's record's; last, a HostAnswer's inventory passes
// VerifyInventory for exp.InventoryVersion, and its pending renewal request,
// allowed only when exp.RenewalVersion is at least 1, passes VerifyRenewal
// with the answer's own signer certificate, and its store capacity, allowed
// only when exp.StoreCapacityVersion is at least 1, passes
// VerifyStoreCapacity, and its storage state, allowed only when
// exp.StorageVersion is at least 1, passes VerifyStorage. Nothing is decoded before the
// signature verifies, and no inventory is judged before everything else
// passed.
func VerifyAnswer(blob *providerv1.SignedBlob, exp AnswerExpectation) (VerifiedAnswer, error) {
	if blob == nil {
		return VerifiedAnswer{}, refuse("no signed answer")
	}
	// Sizes.
	switch {
	case len(blob.GetBodyType()) == 0 || len(blob.GetBodyType()) > MaxAnswerBodyTypeBytes:
		return VerifiedAnswer{}, refuse("body type size")
	case len(blob.GetBody()) > MaxAnswerBodyBytes:
		return VerifiedAnswer{}, refuse("body size")
	case len(blob.GetSignature()) == 0 || len(blob.GetSignature()) > MaxAnswerSignatureBytes:
		return VerifiedAnswer{}, refuse("signature size")
	case len(blob.GetSignerCertificate()) == 0 || len(blob.GetSignerCertificate()) > MaxAnswerCertBytes:
		return VerifiedAnswer{}, refuse("signer certificate size")
	case proto.Size(blob) > MaxAnswerBlobBytes:
		return VerifiedAnswer{}, refuse("signed answer size")
	}
	// No unknown field.
	if len(blob.ProtoReflect().GetUnknown()) != 0 {
		return VerifiedAnswer{}, refuse("the signed answer carries unknown fields")
	}
	// Body type.
	if !slices.Contains(answerBodyTypes, blob.GetBodyType()) || blob.GetBodyType() != exp.BodyType {
		return VerifiedAnswer{}, refuse("body type %q is not the one this request answers with", blob.GetBodyType())
	}
	// Signer certificate: profile, names, chain and pin.
	pub, rec, pin, err := verifySigner(blob.GetSignerCertificate(), exp)
	if err != nil {
		return VerifiedAnswer{}, err
	}
	// Signature.
	if err := verifyAnswerSignature(pub, blob); err != nil {
		return VerifiedAnswer{}, err
	}
	// Body.
	out := VerifiedAnswer{SignerPin: pin, SignerCertificate: bytes.Clone(blob.GetSignerCertificate()), Record: rec}
	var body proto.Message
	switch exp.BodyType {
	case BodyTypeOperationAnswer:
		out.Operation = &providerv1.OperationAnswer{}
		body = out.Operation
	case BodyTypeVMAnswer:
		out.VM = &providerv1.VMAnswer{}
		body = out.VM
	case BodyTypeChallengeAnswer:
		out.Challenge = &providerv1.ChallengeAnswer{}
		body = out.Challenge
	case BodyTypeAuthorityAnswer:
		out.Authority = &providerv1.AuthorityAnswer{}
		body = out.Authority
	default:
		out.Host = &providerv1.HostAnswer{}
		body = out.Host
	}
	if err := proto.Unmarshal(blob.GetBody(), body); err != nil {
		return VerifiedAnswer{}, refuse("the body does not decode as %s", exp.BodyType)
	}
	if err := checkMessage(body.ProtoReflect()); err != nil {
		return VerifiedAnswer{}, err
	}
	// One encoding per answer: the body must be exactly the deterministic
	// encoding of what it decodes to (the agent signs that encoding), so no
	// repeated singular field or other non-canonical bytes ride along into
	// the logged answer.
	if canon, err := (proto.MarshalOptions{Deterministic: true}).Marshal(body); err != nil || !bytes.Equal(canon, blob.GetBody()) {
		return VerifiedAnswer{}, refuse("the body is not canonically encoded")
	}
	// The fields of host-scoped fencing: refused in every answer of a host
	// in identity mode, whatever the request asked for
	// (fencing_reserved.go); checked against their rules for a host in
	// fencing mode (fencing_answer.go, development builds).
	if err := checkFencingAnswer(body, rec, exp); err != nil {
		return VerifiedAnswer{}, err
	}
	// The host ledger fields: refused when the request asked for none,
	// checked against their rules otherwise (ledger.go).
	ledgerAware := exp.LedgerVersion >= 1 || out.Challenge != nil || out.Authority != nil
	if !ledgerAware {
		if err := CheckNoLedgerFields(body); err != nil {
			return VerifiedAnswer{}, err
		}
	}
	switch {
	case out.Operation != nil:
		out.Context, err = out.Operation.GetContext(), checkOperationAnswer(out.Operation)
	case out.VM != nil:
		out.Context, err = out.VM.GetContext(), checkVMAnswer(out.VM)
	case out.Challenge != nil:
		out.Context = out.Challenge.GetContext()
	case out.Authority != nil:
		out.Context = out.Authority.GetContext()
	default:
		out.Context, err = out.Host.GetContext(), checkHostAnswer(out.Host)
	}
	if err != nil {
		return VerifiedAnswer{}, err
	}
	pos, err := checkContext(out.Context, ledgerAware)
	if err != nil {
		return VerifiedAnswer{}, err
	}
	out.Position = pos
	if ledgerAware {
		if err := checkLedgerAnswer(&out, exp); err != nil {
			return VerifiedAnswer{}, err
		}
	}
	// Nonce.
	if len(exp.Nonce) != AnswerNonceLen || subtle.ConstantTimeCompare(out.Context.GetNonce(), exp.Nonce) != 1 {
		return VerifiedAnswer{}, refuse("the answer does not carry this request's nonce")
	}
	// Bindings to the manager's own state and the certificate.
	ctx := out.Context
	switch {
	case ctx.GetProviderUid() != exp.ProviderUID || rec.ProviderUID != exp.ProviderUID:
		return VerifiedAnswer{}, refuse("the answer names another Provider")
	case ctx.GetHostId() != exp.HostID:
		return VerifiedAnswer{}, refuse("the answer names another host")
	case !bytes.Equal(ctx.GetInstallId(), exp.InstallID) || !bytes.Equal(rec.InstallID, exp.InstallID):
		return VerifiedAnswer{}, refuse("the answer names another installation")
	case !bytes.Equal(ctx.GetEnrolmentId(), exp.EnrolmentID) || !bytes.Equal(rec.EnrolmentID, exp.EnrolmentID):
		return VerifiedAnswer{}, refuse("the answer names another enrolment")
	case out.Host != nil && !fencingRecord(rec) && (out.Host.GetMode() != providerv1.AgentMode_AGENT_MODE_IDENTITY || rec.Mode != ModeIdentity):
		return VerifiedAnswer{}, refuse("the answer's mode is not the certificate's identity mode")
	case out.Host != nil && fencingRecord(rec) && out.Host.GetMode() != providerv1.AgentMode_AGENT_MODE_FENCING:
		return VerifiedAnswer{}, refuse("the answer's mode is not the certificate's fencing mode")
	}
	// The host inventory, judged only once everything else passed, so an
	// inventory fault is known to be the agent's (or, for the echo, the
	// relay's) and nobody else's.
	if out.Host != nil {
		if exp.InventoryVersion > InventoryVersion {
			return VerifiedAnswer{}, refuse("the request asked for inventory version %d, above %d", exp.InventoryVersion, InventoryVersion)
		}
		if err := VerifyInventory(out.Host.GetInventory(), exp.InventoryVersion); err != nil {
			return VerifiedAnswer{}, err
		}
		if exp.StoreCapacityVersion > StoreCapacityVersion {
			return VerifiedAnswer{}, refuse("the request asked for store capacity version %d, above %d", exp.StoreCapacityVersion, StoreCapacityVersion)
		}
		if err := VerifyStoreCapacity(out.Host.GetStoreCapacity(), exp.StoreCapacityVersion, out.Host.GetAgentApiVersion()); err != nil {
			return VerifiedAnswer{}, err
		}
		if exp.StorageVersion > StorageVersion {
			return VerifiedAnswer{}, refuse("the request asked for storage version %d, above %d", exp.StorageVersion, StorageVersion)
		}
		if err := VerifyStorage(out.Host.GetStorage(), exp.StorageVersion, out.Host.GetAgentApiVersion()); err != nil {
			return VerifiedAnswer{}, err
		}
		if pr := out.Host.GetPendingRenewal(); pr != nil {
			r, err := verifyPendingRenewal(blob, pr, exp)
			if err != nil {
				return VerifiedAnswer{}, err
			}
			out.Renewal = &r
		}
	}
	enc, err := proto.MarshalOptions{Deterministic: true}.Marshal(blob)
	if err != nil {
		return VerifiedAnswer{}, refuse("encode the signed answer")
	}
	out.BlobSHA256 = sha256.Sum256(enc)
	out.ContinuitySeq, out.VerifiedAt = exp.ContinuitySeq, exp.Now
	out.nonce, out.verified = bytes.Clone(exp.Nonce), true
	return out, nil
}

// verifyPendingRenewal verifies the pending renewal request pr of a host
// answer blob: only when the request asked for one (exp.RenewalVersion at
// least 1 and at most RenewalVersion), signed with the very certificate that
// signed the answer, and passing VerifyRenewal. A renewal request that fails
// makes the whole answer "no answer" (fail closed, like every other field
// rule): an agent that offers a broken renewal is held like one that signs a
// broken answer, until it stops offering it (its request is discarded after a
// bound, or re-enrolment replaces it). The coupling is deliberate: the
// renewal request is part of the signed answer, so a broken one is the
// agent's fault, as any other broken field is.
func verifyPendingRenewal(blob, pr *providerv1.SignedBlob, exp AnswerExpectation) (VerifiedRenewal, error) {
	switch {
	case exp.RenewalVersion == 0:
		return VerifiedRenewal{}, refuse("a renewal request the request did not ask for")
	case exp.RenewalVersion > RenewalVersion:
		return VerifiedRenewal{}, refuse("the request asked for renewal version %d, above %d", exp.RenewalVersion, RenewalVersion)
	case !bytes.Equal(pr.GetSignerCertificate(), blob.GetSignerCertificate()):
		return VerifiedRenewal{}, refuse("the renewal request is not signed with the answer's certificate")
	}
	r, err := VerifyRenewal(pr, RenewalExpectation{
		Anchors: exp.Anchors, HostURI: exp.HostURI, HostName: exp.HostName, HostID: exp.HostID, Pins: exp.Pins,
		ProviderUID: exp.ProviderUID, InstallID: exp.InstallID, EnrolmentID: exp.EnrolmentID, Version: exp.RenewalVersion, Now: exp.Now,
	})
	if err != nil {
		return VerifiedRenewal{}, refuse("%v", err)
	}
	return r, nil
}

// verifySigner checks the signer certificate and returns its key,
// its enrolment record and its key pin.
func verifySigner(der []byte, exp AnswerExpectation) (*ecdsa.PublicKey, Record, string, error) {
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, Record{}, "", refuse("the signer certificate is not one DER certificate")
	}
	pub, ok := leaf.PublicKey.(*ecdsa.PublicKey)
	if !ok || pub.Curve != elliptic.P256() {
		return nil, Record{}, "", refuse("the signer key is not ECDSA P-256")
	}
	if err := CheckLeafProfile(leaf, exp.HostName); err != nil {
		return nil, Record{}, "", refuse("the signer certificate: %v", err)
	}
	rec, err := RecordFromURIs(leaf.URIs, exp.HostURI)
	if err != nil {
		return nil, Record{}, "", refuse("the signer certificate's URI names are not the host's: %v", err)
	}
	if exp.Anchors == nil {
		return nil, Record{}, "", refuse("no host-agent CA is configured")
	}
	if _, err := leaf.Verify(x509.VerifyOptions{Roots: exp.Anchors, CurrentTime: exp.Now,
		KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}); err != nil {
		return nil, Record{}, "", refuse("the signer certificate does not chain to the host-agent CA")
	}
	pin, err := SPKIPin(pub)
	if err != nil || !slices.Contains(exp.Pins, pin) {
		return nil, Record{}, "", refuse("the signer key is not pinned for the host")
	}
	return pub, rec, pin, nil
}

// verifyAnswerSignature checks a low-S, exactly DER encoded ECDSA
// signature over SHA-256 of the signature input.
func verifyAnswerSignature(pub *ecdsa.PublicKey, blob *providerv1.SignedBlob) error {
	sig := blob.GetSignature()
	parsed, err := grantverify.ParseECDSASignature(sig)
	if err != nil {
		return refuse("the signature is not a DER ECDSA signature")
	}
	if again, err := asn1.Marshal(parsed); err != nil || !bytes.Equal(again, sig) {
		return refuse("the signature is not exactly DER encoded")
	}
	if !grantverify.IsLowS(sig, elliptic.P256()) {
		return refuse("the signature is not low-S")
	}
	m, err := AnswerSignatureInput(blob.GetBodyType(), blob.GetBody())
	if err != nil {
		return refuse("signature input: %v", err)
	}
	d := sha256.Sum256(m)
	if !ecdsa.VerifyASN1(pub, d[:], sig) {
		return refuse("the signature does not verify")
	}
	return nil
}

// CheckNoLedgerFields refuses a host answer body (OperationAnswer, VMAnswer
// or HostAnswer) that sets a field reserved for the host ledger protocol:
// AnswerContext.attestation_id or ledger_version_echo,
// OperationAnswer.accepted_seq, accepted_head or awaiting_request, or
// HostAnswer.ledger. Presence counts, not content. Nothing implements these
// fields yet: an agent never sets them (it answers a request that carries a
// ledger_version exactly as one that does not), so an answer that sets one
// was not made by an agent this verifier understands, and is "no answer".
// The manager's verifier and the agent's signer both apply it. Any other
// body type is refused.
func CheckNoLedgerFields(body proto.Message) error {
	var ctx *providerv1.AnswerContext
	switch b := body.(type) {
	case *providerv1.OperationAnswer:
		if b.GetAcceptedSeq() != 0 || len(b.GetAcceptedHead()) != 0 || b.GetAwaitingRequest() {
			return refuse("the operation answer sets a reserved ledger field (12-14)")
		}
		ctx = b.GetContext()
	case *providerv1.VMAnswer:
		ctx = b.GetContext()
	case *providerv1.HostAnswer:
		if b.GetLedger() != nil {
			return refuse("the host answer sets the reserved ledger field (12)")
		}
		ctx = b.GetContext()
	default:
		return refuse("not a host answer body")
	}
	if len(ctx.GetAttestationId()) != 0 || ctx.GetLedgerVersionEcho() != 0 {
		return refuse("the answer context sets a reserved ledger field (13, 14)")
	}
	return nil
}

// checkMessage refuses unknown fields and undefined enum values in m and in
// every message nested in it.
func checkMessage(m protoreflect.Message) error {
	if len(m.GetUnknown()) != 0 {
		return refuse("%s carries unknown fields", m.Descriptor().FullName())
	}
	var err error
	m.Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		err = checkValue(fd, v)
		return err == nil
	})
	return err
}

// checkValue checks one field value of a message (see checkMessage).
func checkValue(fd protoreflect.FieldDescriptor, v protoreflect.Value) error {
	one := func(x protoreflect.Value) error {
		switch fd.Kind() {
		case protoreflect.MessageKind, protoreflect.GroupKind:
			return checkMessage(x.Message())
		case protoreflect.EnumKind:
			if fd.Enum().Values().ByNumber(x.Enum()) == nil {
				return refuse("%s has an undefined value %d", fd.FullName(), x.Enum())
			}
		}
		return nil
	}
	switch {
	case fd.IsList():
		l := v.List()
		for i := 0; i < l.Len(); i++ {
			if err := one(l.Get(i)); err != nil {
				return err
			}
		}
		return nil
	case fd.IsMap():
		var err error
		v.Map().Range(func(_ protoreflect.MapKey, mv protoreflect.Value) bool {
			if fd.MapValue().Kind() == protoreflect.MessageKind {
				err = checkMessage(mv.Message())
			}
			return err == nil
		})
		return err
	}
	return one(v)
}

// reasonRE is the shape of a state or outcome reason.
var reasonRE = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

// answerUIDRE is the shape of a Provider or VM UID in an answer.
var answerUIDRE = regexp.MustCompile(`^[0-9a-z-]{1,128}$`)

// checkContext checks the field rules of an answer context and decodes its
// chain position. ledgerAware admits the ledger quarantine reasons
// (LedgerQuarantineReasons) for an answer to a request of the host ledger
// protocol.
func checkContext(c *providerv1.AnswerContext, ledgerAware bool) (ChainPosition, error) {
	var pos ChainPosition
	quarantineReason := c.GetStateReason() != "" && (slices.Contains(QuarantineReasons, c.GetStateReason()) ||
		(ledgerAware && slices.Contains(LedgerQuarantineReasons, c.GetStateReason())))
	switch {
	case c == nil:
		return pos, refuse("the answer has no context")
	case len(c.GetNonce()) != AnswerNonceLen || len(c.GetInstallId()) != IDLen || len(c.GetEnrolmentId()) != IDLen:
		return pos, refuse("a context identifier is not %d bytes", IDLen)
	case !answerUIDRE.MatchString(c.GetProviderUid()) || c.GetHostId() == "":
		return pos, refuse("the context's Provider UID or host is malformed")
	case len(c.GetChainPosition()) != ChainPositionLen:
		return pos, refuse("the chain position is not %d bytes", ChainPositionLen)
	case len(c.GetContinuityHead()) != 0 && len(c.GetContinuityHead()) != sha256.Size:
		return pos, refuse("the continuity head is malformed")
	case c.GetAgentState() == providerv1.AgentState_AGENT_STATE_UNSPECIFIED:
		return pos, refuse("the agent state is unspecified")
	case c.GetStateReason() != "" && !reasonRE.MatchString(c.GetStateReason()):
		return pos, refuse("the state reason is malformed")
	case (c.GetAgentState() == providerv1.AgentState_AGENT_STATE_QUARANTINED) != quarantineReason:
		return pos, refuse("the state reason does not match the agent state")
	}
	raw := c.GetChainPosition()
	copy(pos.StoreID[:], raw[:16])
	pos.Seq = binary.BigEndian.Uint64(raw[16:24])
	copy(pos.Head[:], raw[24:])
	switch {
	case pos.Seq == 0 || pos.StoreID == [16]byte{}:
		return pos, refuse("the chain position has no store or sequence number")
	case c.GetCheckpointSeq() > pos.Seq:
		return pos, refuse("the checkpoint is above the position")
	case (c.GetCheckpointSeq() > 0) != (len(c.GetCheckpointHead()) == sha256.Size) ||
		(c.GetCheckpointSeq() == 0 && len(c.GetCheckpointHead()) != 0):
		return pos, refuse("the checkpoint head is malformed")
	}
	return pos, nil
}

// checkOperationAnswer checks the field rules of an OperationAnswer.
func checkOperationAnswer(a *providerv1.OperationAnswer) error {
	if len(a.GetOpId()) != IDLen || len(a.GetOpEnrolmentId()) != IDLen {
		return refuse("op_id or op_enrolment_id is not %d bytes", IDLen)
	}
	if a.GetOutcomeReason() != "" && !reasonRE.MatchString(a.GetOutcomeReason()) {
		return refuse("the outcome reason is malformed")
	}
	switch s := a.GetState(); s {
	case providerv1.OperationRecordState_OPERATION_RECORD_STATE_UNSPECIFIED:
		return refuse("the operation state is unspecified")
	case providerv1.OperationRecordState_OPERATION_RECORD_STATE_NO_RECORD,
		providerv1.OperationRecordState_OPERATION_RECORD_STATE_UNKNOWN_TO_AGENT:
		if a.GetKind() != 0 || a.GetAttempt() != 0 || a.GetVmUid() != "" || len(a.GetBindingId()) != 0 ||
			len(a.GetIntentDigest()) != 0 || a.GetTombstoned() || a.GetOutcomeReason() != "" {
			return refuse("an answer without a record carries record fields")
		}
		return nil
	}
	kind := providerv1.OperationKind(a.GetKind())
	switch {
	case kind == providerv1.OperationKind_OPERATION_KIND_UNSPECIFIED || kind.Descriptor().Values().ByNumber(protoreflect.EnumNumber(kind)) == nil:
		return refuse("the operation kind is not defined")
	case a.GetAttempt() == 0:
		return refuse("the attempt is 0")
	case !answerUIDRE.MatchString(a.GetVmUid()):
		return refuse("the VM UID is malformed")
	case len(a.GetBindingId()) != IDLen || len(a.GetIntentDigest()) != sha256.Size:
		return refuse("the binding id or intent digest is malformed")
	case a.GetTombstoned() && !terminalRecordState(a.GetState()):
		return refuse("a tombstone of a state that is not terminal")
	}
	return nil
}

// terminalRecordState reports whether s is a state a tombstone may record.
func terminalRecordState(s providerv1.OperationRecordState) bool {
	switch s {
	case providerv1.OperationRecordState_OPERATION_RECORD_STATE_COMPLETED, providerv1.OperationRecordState_OPERATION_RECORD_STATE_FAILED_CLEAN,
		providerv1.OperationRecordState_OPERATION_RECORD_STATE_FAILED_DIRTY, providerv1.OperationRecordState_OPERATION_RECORD_STATE_RETIRED:
		return true
	}
	return false
}

// checkVMAnswer checks the field rules of a VMAnswer.
func checkVMAnswer(a *providerv1.VMAnswer) error {
	deleted := a.GetPresence() == providerv1.VMPresence_VM_PRESENCE_DELETED
	switch {
	case a.GetPresence() == providerv1.VMPresence_VM_PRESENCE_UNSPECIFIED:
		return refuse("the VM presence is unspecified")
	case !answerUIDRE.MatchString(a.GetVmUid()) || len(a.GetBindingId()) != IDLen:
		return refuse("the VM UID or binding id is malformed")
	case deleted && (len(a.GetDeleteOpId()) != IDLen || len(a.GetDeleteEnrolmentId()) != IDLen || a.GetDeleteSeq() == 0):
		return refuse("a deleted placement without its Delete")
	case !deleted && (len(a.GetDeleteOpId()) != 0 || len(a.GetDeleteEnrolmentId()) != 0 || a.GetDeleteSeq() != 0):
		return refuse("a placement that is not deleted names a Delete")
	}
	return nil
}

// checkHostAnswer checks the field rules of a HostAnswer other than its
// inventory (VerifyInventory, checked last).
func checkHostAnswer(a *providerv1.HostAnswer) error {
	gv := a.GetGrantVersions()
	switch {
	case len(gv) == 0:
		return refuse("no grant version")
	case a.GetAgentApiVersion() == 0:
		return refuse("agent API version 0")
	case a.GetMode() == providerv1.AgentMode_AGENT_MODE_UNSPECIFIED:
		return refuse("the agent mode is unspecified")
	case len(a.GetStagedCertificateSha256()) != 0 && len(a.GetStagedCertificateSha256()) != sha256.Size:
		return refuse("the staged certificate digest is malformed")
	}
	for i, v := range gv {
		if v == 0 || (i > 0 && v <= gv[i-1]) {
			return refuse("the grant versions are not strictly ascending from 1")
		}
	}
	return nil
}
