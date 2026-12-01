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
)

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
	// host-scoped record (revoke_host).
	HostID      string
	EnrolmentID string
	// Checkpoint is the content of a checkpoint record.
	Checkpoint *LogCheckpoint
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
