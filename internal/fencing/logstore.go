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

// The external authority log's store is an object store bucket with
// versioning and object lock. LogStore is the contract the log needs from
// it; an object store qualifies (QualifyLogStore) only when it provides:
//
//   - atomic create-if-absent (a conditional create that fails when the key
//     already has a current object version);
//   - COMPLIANCE-mode retention per object version, set at the write;
//   - extend-only retention (a COMPLIANCE retention can be extended, never
//     shortened or weakened);
//   - versioning (every write is a new version; nothing is overwritten);
//   - read-after-write consistency for new keys;
//   - a version listing that shows every version, delete markers included;
//   - a readable lifecycle configuration (so that an expiring rule over the
//     log is noticed).

// Retention modes a log store reports.
const (
	// LogRetentionCompliance is the COMPLIANCE retention mode: no one, the
	// bucket owner included, can shorten the retention or delete the
	// version before it ends.
	LogRetentionCompliance = "COMPLIANCE"
	// LogRetentionGovernance is the GOVERNANCE retention mode, which a
	// privileged caller can bypass. The log refuses it.
	LogRetentionGovernance = "GOVERNANCE"
)

// LogObject is one version of an object in the log store.
type LogObject struct {
	// Key is the object key.
	Key string
	// VersionID is the version id.
	VersionID string
	// IsLatest reports the key's current version.
	IsLatest bool
	// DeleteMarker reports a delete marker (no content).
	DeleteMarker bool
	// LastModified is when the store wrote the version, on its clock.
	LastModified time.Time
	// Mode is the version's retention mode ("" when none, or when the call
	// does not report it: listings do not).
	Mode string
	// RetainUntil is the end of the version's retention.
	RetainUntil time.Time
}

// LogLockStatus is a bucket's object-lock and versioning configuration.
type LogLockStatus struct {
	// ObjectLockEnabled reports that object lock is enabled on the bucket.
	ObjectLockEnabled bool
	// DefaultMode is the default retention mode of the bucket's object-lock
	// rule ("" when it has none).
	DefaultMode string
	// Versioning is the bucket's versioning status ("Enabled",
	// "Suspended", or "" when never enabled).
	Versioning string
}

// LogLifecycleStatus is what a bucket's lifecycle configuration does to a
// key prefix.
type LogLifecycleStatus struct {
	// ExpiringRules names every enabled rule that could expire, transition
	// or remove a version or delete marker under the prefix (its id, or
	// "<unnamed>").
	ExpiringRules []string
}

// LogStore is the external authority log's object store backend. Every
// method's failure to reach the store wraps ErrLogUnavailable; errors never
// name the store's endpoint, bucket or key prefix.
type LogStore interface {
	// Head returns key's current version: a delete marker is returned
	// with DeleteMarker set and no error; a key without any version is
	// ErrLogObjectAbsent.
	Head(ctx context.Context, key string) (LogObject, error)
	// Get returns the content and metadata (retention included) of
	// version versionID of key ("" for the current version). A delete
	// marker or a missing version is ErrLogObjectAbsent.
	Get(ctx context.Context, key, versionID string) ([]byte, LogObject, error)
	// ConditionalCreate writes body as the first version of key, with
	// COMPLIANCE retention until retainUntil and an integrity checksum,
	// only if key has no current object version (If-None-Match: *). A key
	// that has one is ErrLogObjectExists.
	ConditionalCreate(ctx context.Context, key string, body []byte, retainUntil time.Time) (LogObject, error)
	// ListVersions lists every version of every key under prefix whose key
	// sorts after startAfter (all when ""), delete markers included, in
	// key order and newest first within a key. Retention is not reported.
	ListVersions(ctx context.Context, prefix, startAfter string) ([]LogObject, error)
	// ExtendRetention extends version versionID of key to COMPLIANCE
	// retention until retainUntil. It never shortens: a retainUntil before
	// the version's current retention is ErrLogRetentionShortening, and it
	// never uses a governance bypass.
	ExtendRetention(ctx context.Context, key, versionID string, retainUntil time.Time) error
	// LockStatus reads the bucket's object-lock and versioning
	// configuration.
	LockStatus(ctx context.Context) (LogLockStatus, error)
	// LifecycleStatus reads the bucket's lifecycle configuration as it
	// applies to prefix.
	LifecycleStatus(ctx context.Context, prefix string) (LogLifecycleStatus, error)
}

// logRetentionProber is implemented by a store that can ask the backend to
// shorten a retention, so that qualification proves the backend refuses.
type logRetentionProber interface {
	// shortenRetention asks the backend for a COMPLIANCE retention of
	// version versionID of key until retainUntil, without the client-side
	// extend-only check and without any bypass. A qualified backend
	// refuses when that is a shortening.
	shortenRetention(ctx context.Context, key, versionID string, retainUntil time.Time) error
}

// Log store results.
var (
	// ErrLogObjectAbsent: the key (or version) has no object.
	ErrLogObjectAbsent = errors.New("authority log object absent")
	// ErrLogObjectExists: a conditional create found the key taken.
	ErrLogObjectExists = errors.New("authority log object already exists")
	// ErrLogRetentionShortening: a retention change would shorten or
	// weaken a retention; the log never asks for one.
	ErrLogRetentionShortening = errors.New("authority log retention may only be extended")
)
