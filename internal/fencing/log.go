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
	"context"
	"errors"
	"slices"
	"time"
)

// The external authority log is a per-Provider, append-only log kept outside
// etcd's failure domain (an object store with object lock: ObjectLog on a
// qualified LogStore). Acquisition reads its head before reserving a counter and
// appends the reservation before raising the floor record, so an etcd restore
// that lowered the floor record leaves the log ahead of it, and the Provider
// is held instead of issuing a counter twice.

// LogPosition is a position in a Provider's authority log: an incarnation
// (the authority generation that opened it) and a sequence number counting
// from 1 within it.
type LogPosition struct {
	// Incarnation is the incarnation.
	Incarnation uint64
	// Seq is the sequence number within the incarnation.
	Seq uint64
}

// Less reports whether p is before q.
func (p LogPosition) Less(q LogPosition) bool {
	return p.Incarnation < q.Incarnation || (p.Incarnation == q.Incarnation && p.Seq < q.Seq)
}

// Next is the position after p in the same incarnation.
func (p LogPosition) Next() LogPosition {
	return LogPosition{Incarnation: p.Incarnation, Seq: p.Seq + 1}
}

// IsZero reports whether p is the zero position (no record).
func (p LogPosition) IsZero() bool { return p.Incarnation == 0 && p.Seq == 0 }

// LogRecordKind is the kind of an authority log record. Only the kinds this
// package writes or reads are named; any other kind a log holds is treated
// as authority history this manager cannot absorb.
type LogRecordKind string

// Authority log record kinds.
const (
	// LogRecordGenesis opens a Provider's log.
	LogRecordGenesis LogRecordKind = "genesis"
	// LogRecordReserve reserves an epoch counter for a term.
	LogRecordReserve LogRecordKind = "reserve"
	// LogRecordRetireProvider retires the Provider.
	LogRecordRetireProvider LogRecordKind = "retire_provider"
	// LogRecordCheckpoint summarises the log up to the record before it;
	// older records may expire behind it.
	LogRecordCheckpoint LogRecordKind = "checkpoint"
	// LogRecordRevokeHost revokes a host enrolment.
	LogRecordRevokeHost LogRecordKind = "revoke_host"
	// LogRecordRequestConsumed records that an approved recovery request
	// was consumed: it is never acted on again.
	LogRecordRequestConsumed LogRecordKind = "request_consumed"
	// LogRecordRecoveryPolicy records the recovery request policy in force.
	LogRecordRecoveryPolicy LogRecordKind = "recovery_policy"
	// LogRecordGenerationAdvance records that the installation's authority
	// generation moved; it is signed by the new generation's issuer.
	LogRecordGenerationAdvance LogRecordKind = "generation_advance"
	// LogRecordIssuerCertified records that the manager verified the trust
	// anchor's certificate of a generation issuer.
	LogRecordIssuerCertified LogRecordKind = "issuer_certified"
	// LogRecordCeremony is an approved restore ceremony: it opens a new
	// incarnation. (A ceremony record that resets a clock floor has the
	// kind LogRecordClockFloorReset here.)
	LogRecordCeremony LogRecordKind = "ceremony"
	// LogRecordHostAction records one host's part of an approved host
	// action request (quarantine, fence, jump approval, re-enrolment),
	// before the manager acts on the host.
	LogRecordHostAction LogRecordKind = "host_action"
)

// Generation advance causes and restore actions: the generation-advancing
// recovery actions, as they appear in records.
const (
	// CauseAuthorityRestore: an authority restore.
	CauseAuthorityRestore = "authority_restore"
	// CauseClockFloorReset: a clock floor reset batch.
	CauseClockFloorReset = "clock_floor_reset"
	// CauseWKeyRotate: a signing key rotation.
	CauseWKeyRotate = "wkey_rotate"
	// CauseSiteRestore: a site restore.
	CauseSiteRestore = "site_restore"
)

// GenerationAdvance is the content of a generation_advance record.
type GenerationAdvance struct {
	// Generation is the new authority generation (also the record's
	// generation: the new generation's issuer signs it).
	Generation uint64
	// Cause is the ceremony action that moved it (a Cause constant).
	Cause string
	// CauseRequestUID is the metadata.uid of that ceremony's approved
	// request.
	CauseRequestUID string
	// VerifiedCurrent reports that every restored log head was verified
	// current, so hosts accept only the ordinary generation jump.
	VerifiedCurrent bool
	// IssuerCertDigest is the SHA-256 digest (hex) of the new generation
	// issuer's DER certificate.
	IssuerCertDigest string
}

// IssuerCertification is the content of an issuer_certified record: the
// manager verified the anchor certificate of generation Generation's
// issuer, whose DER digest is CertificateDigest.
type IssuerCertification struct {
	// Generation is the certified generation.
	Generation uint64
	// CertificateDigest is the SHA-256 digest (hex) of the issuer's DER
	// certificate.
	CertificateDigest string
	// CauseRequestUID is the metadata.uid of the approved request the
	// certification was made for.
	CauseRequestUID string
	// CauseSpecDigest is that request's spec digest (hex).
	CauseSpecDigest string
}

// IncarnationRestore is the content of the ceremony record that opens a new
// incarnation of a Provider's log (sequence 1, chained to the previous
// incarnation's head).
type IncarnationRestore struct {
	// Action is the restore action (CauseAuthorityRestore or
	// CauseSiteRestore).
	Action string
	// CounterFloor is the new incarnation's epoch counter floor.
	CounterFloor uint64
	// OldHead is the position of the previous incarnation's last record.
	OldHead LogPosition
	// OldHeadGeneration is the authority generation that record was signed
	// under (0 in a record that does not carry it). Hosts judge their own
	// log positions, which name authority generations, against it.
	OldHeadGeneration uint64
	// VerifiedCurrent reports that the old head was verified current.
	VerifiedCurrent bool
	// ExcludedHosts are the hosts the ceremony does not wait for,
	// ascending.
	ExcludedHosts []string
	// IssuerCertDigest is the SHA-256 digest (hex) of the new generation
	// issuer's DER certificate.
	IssuerCertDigest string
	// Request is the approved request (uid, spec digest, approver list).
	Request ConsumedRequest
	// AcknowledgedTails are the ranges of older incarnations' keys after a
	// head that the ceremony acknowledges (a deposed writer's records after
	// the head a newer incarnation chained to, or a jammed log's objects
	// after its last valid record): reads no longer jam on them, and their
	// valid revocations are carried forward. At most one per incarnation,
	// ascending.
	AcknowledgedTails []AcknowledgedTail
}

// AcknowledgedTail is a range of keys of one older incarnation of a
// Provider's log, after a head, that a restore record acknowledges.
type AcknowledgedTail struct {
	// Incarnation is the incarnation the range lies in.
	Incarnation uint64
	// AfterSeq is the sequence number the range follows (0: the whole
	// incarnation).
	AfterSeq uint64
	// LastSeq is the range's last sequence number, above AfterSeq.
	LastSeq uint64
	// RevokedEnrolments are the enrolment ids (hex) of the valid
	// revocations found in the range, ascending.
	RevokedEnrolments []string
	// Seqs are exactly the sequence numbers acknowledged, ascending, the
	// last LastSeq: a key that appears later in a gap is not covered.
	Seqs []uint64
	// AfterGeneration is the authority generation of the record at
	// AfterSeq (0: not known).
	AfterGeneration uint64
	// MaxGeneration is the highest authority generation any valid version
	// of a key in the range was signed under (0: none read).
	MaxGeneration uint64
}

// Covers reports whether t covers pos: one of its sequence numbers in its
// incarnation.
func (t AcknowledgedTail) Covers(pos LogPosition) bool {
	if pos.Incarnation != t.Incarnation || pos.Seq <= t.AfterSeq || pos.Seq > t.LastSeq {
		return false
	}
	if mutationOff(guardTailAckExact) {
		return true
	}
	_, found := slices.BinarySearch(t.Seqs, pos.Seq)
	return found
}

// RecoveryPolicyObject is one admission or schema object of the recovery
// request policy, as observed.
type RecoveryPolicyObject struct {
	// Role is what the object is to the policy (a RecoveryPolicyRole).
	Role string
	// Name is the object's name.
	Name string
	// UID is the object's metadata.uid.
	UID string
	// Generation is the object's metadata.generation.
	Generation int64
}

// RecoveryPolicy is the recovery request policy in force from
// EffectiveSince on: the objects that seal and shape recovery requests and
// approvals. A request or approval created at or before EffectiveSince is
// never acted on.
type RecoveryPolicy struct {
	// Objects are the policy's objects, one per role, in ascending role
	// order.
	Objects []RecoveryPolicyObject
	// EffectiveSince is when the policy took force.
	EffectiveSince time.Time
}

// SameObjects reports whether p and q name the same objects at the same
// generations (their effective times may differ).
func (p RecoveryPolicy) SameObjects(q RecoveryPolicy) bool {
	return slices.Equal(p.Objects, q.Objects)
}

// LogApproval is one entry of a recovery request's approver list in a log
// record: the requester first, then each approval. It names a person only by
// a digest, never by a user name.
type LogApproval struct {
	// ApprovalUID is the metadata.uid of the approval object (of the
	// request itself for the requester's entry).
	ApprovalUID string
	// ApprovalDigest is the SHA-256 digest (hex) of the approval object's
	// spec (of the request's spec for the requester's entry).
	ApprovalDigest string
	// IdentityDigest is the approver's identity digest (hex,
	// IdentityDigest).
	IdentityDigest string
}

// ConsumedRequest is what a request_consumed record records.
type ConsumedRequest struct {
	// RequestUID is the request's metadata.uid.
	RequestUID string
	// SpecDigest is the request's spec digest (hex).
	SpecDigest string
	// Approvals is the approver list, the requester first: at least two
	// entries with distinct identity digests.
	Approvals []LogApproval
}

// LogCheckpoint is the content of a checkpoint record: a summary of the log
// up to the record before it.
type LogCheckpoint struct {
	// Head is the position of the record before the checkpoint.
	Head LogPosition
	// HeadDigest is that record's digest (hex).
	HeadDigest string
	// HighestCounter is the highest counter reserved in this and every
	// older incarnation.
	HighestCounter uint64
	// HighestGeneration is the highest authority generation the log names.
	HighestGeneration uint64
	// RevokedEnrolments are the revoked enrolment ids (hex), ascending.
	RevokedEnrolments []string
	// ProviderRetired reports that the Provider was retired.
	ProviderRetired bool
	// ConsumedRequests are the uids of every consumed recovery request,
	// ascending.
	ConsumedRequests []string
	// Policy is the newest recovery policy recorded before the
	// checkpoint, if any.
	Policy *RecoveryPolicy
	// CertifiedIssuers are the issuer certifications recorded in this and
	// every older incarnation, one per generation, ascending.
	CertifiedIssuers []IssuerCertification
	// FenceFloors are the counter floors of every fence recorded in this and
	// every older incarnation and not finished, one per request, ascending
	// by request uid.
	FenceFloors []FenceFloor
	// HostActions are the first per-host host action record of each host of
	// every request recorded and not finished, ascending by (request, host).
	HostActions []HostActionSummary
	// FinishedHostActions are the host action requests recorded as
	// finished, ascending by request uid.
	FinishedHostActions []FinishedHostAction
	// OpenBatch is the generation batch open at the checkpoint, if any.
	OpenBatch *GenerationBatchOpen
	// FinishedBatches are the generation batches recorded as closed in this
	// and every older incarnation, ascending by generation.
	FinishedBatches []FinishedBatch
}

// FinishedBatch is a closed generation batch a checkpoint carries forward:
// its open and its close.
type FinishedBatch struct {
	// Open is the batch's open.
	Open GenerationBatchOpen
	// Close is the batch's close.
	Close GenerationBatchClose
}

// Equal reports whether f and o are the same finished batch.
func (f FinishedBatch) Equal(o FinishedBatch) bool {
	return f.Open.Equal(o.Open) && f.Close.Generation == o.Close.Generation && f.Close.Cause == o.Close.Cause &&
		f.Close.Abandoned == o.Close.Abandoned && slices.Equal(f.Close.RequestUIDs, o.Close.RequestUIDs)
}

// FenceFloor is a fence a checkpoint carries forward: its request and its
// counter floor.
type FenceFloor struct {
	// RequestUID is the fence's approved request.
	RequestUID string
	// Counter is the fence's counter floor.
	Counter uint64
}

// LogRecord is one authority log record, as far as acquisition reads it.
type LogRecord struct {
	// Kind is the record kind.
	Kind LogRecordKind
	// InstallID is the hex-encoded install id of the writer.
	InstallID string
	// ProviderUID is the Provider's metadata.uid.
	ProviderUID string
	// Position is where the record sits.
	Position LogPosition
	// Generation is the authority generation the record was written at.
	Generation uint64
	// Counter is the reserved counter (reserve records).
	Counter uint64
	// TermNonce is the writer's term nonce.
	TermNonce string
	// Digest is the record's digest as stored, set by the log on read and
	// on append (hex); it is what the initialised marker binds the genesis
	// record by.
	Digest string
	// HostID and EnrolmentID (hex, 16 bytes) name the host enrolment of a
	// host-scoped record (revoke_host, host_action).
	HostID      string
	EnrolmentID string
	// Checkpoint is the content of a checkpoint record.
	Checkpoint *LogCheckpoint
	// Consumed is the content of a request_consumed record.
	Consumed *ConsumedRequest
	// Policy is the content of a recovery_policy record.
	Policy *RecoveryPolicy
	// Advance is the content of a generation_advance record.
	Advance *GenerationAdvance
	// Certified is the content of an issuer_certified record.
	Certified *IssuerCertification
	// Restore is the content of a ceremony record that opens an
	// incarnation.
	Restore *IncarnationRestore
	// HostAction is the content of a host_action record.
	HostAction *HostActionRecord
	// BatchOpen and BatchClose are the content of a generation batch open
	// or close record.
	BatchOpen  *GenerationBatchOpen
	BatchClose *GenerationBatchClose
	// Reset is the content of a clock-floor reset record.
	Reset *ClockFloorReset
	// Unverified marks a checkpoint whose content could not be verified
	// against the records before it (they expired): it may be trusted only
	// as one this authority already applied.
	Unverified bool
	// StoredAt is when the store wrote the record, on the store's clock,
	// set by the log on read and append. It only schedules checkpoints;
	// nothing about authority is decided on it.
	StoredAt time.Time
}

// AuthorityLog is the external authority log, as acquisition uses it. An
// implementation must make Append an atomic create-if-absent at the record's
// position, and classify its failures with the errors below.
type AuthorityLog interface {
	// Records returns every readable record of providerUID's log, in every
	// incarnation, in position order, from the newest checkpoint on (the
	// checkpoint first) or from the genesis when there is no checkpoint.
	// An empty log returns no record and no error.
	Records(ctx context.Context, providerUID string) ([]LogRecord, error)
	// Append creates rec at rec.Position if nothing is there, and returns
	// it as stored (with its Digest). A taken position is ErrLogPositionTaken.
	Append(ctx context.Context, rec LogRecord) (LogRecord, error)
}

// Authority log failures. An implementation wraps one of them.
var (
	// ErrLogPositionTaken: the position is already written (the
	// conditional create lost); the caller re-reads.
	ErrLogPositionTaken = errors.New("authority log position already written")
	// ErrLogUnavailable: the log cannot be read or written now.
	ErrLogUnavailable = errors.New("authority log unavailable")
	// ErrLogJammed: the log holds something no legitimate writer leaves (a
	// delete marker, a second version of a record, a broken chain).
	ErrLogJammed = errors.New("authority log jammed")
	// ErrLogUnconfigured: the backend lacks a property the log needs
	// (object lock, versioning, no expiring lifecycle rule).
	ErrLogUnconfigured = errors.New("authority log not configured")
)
