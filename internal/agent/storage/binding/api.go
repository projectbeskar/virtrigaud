//go:build virtrigaud_dev && linux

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

package binding

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"time"

	"github.com/go-logr/logr"

	"github.com/projectbeskar/virtrigaud/internal/agent/executor"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/cache"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/fsx"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/label"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/pool"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/vmmfence"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
)

// StepRef names the operation-store step a storage sub-journal belongs to:
// the owning operation (its enrolment and op_id) and the step's index in the
// plan, which is the storage record's sub-key. Sub-keys with
// storage.CompensationFlag set are reserved for compensations (UndoCreate).
type StepRef struct {
	// EnrolmentID is the owning operation's enrolment (16 bytes).
	EnrolmentID []byte
	// OpID is the owning operation's op_id (16 bytes).
	OpID []byte
	// Step is the storage sub-key: the step's index, or
	// storage.CompensationFlag|index for a compensation.
	Step uint16
}

// ImageRef names the base image of a root disk.
type ImageRef struct {
	// URL is the source URL. It is held in memory only: never recorded,
	// logged or returned in an error.
	URL string
	// Digest is the SHA-256 of the source bytes.
	Digest [sha256.Size]byte
	// Format is the source format: raw, or qcow2, which the image cache
	// converts to raw through the confined converter and refuses
	// (IMAGE_FORMAT_UNSUPPORTED) when none is configured.
	Format cache.Format
}

// DataDisk is one empty data disk created with the binding.
type DataDisk struct {
	// Name is the disk's name: lower-case letters, digits and dashes,
	// starting with a letter or digit, at most 63 bytes. The file is
	// data-<name>.raw.
	Name string
	// Size is the disk's size in bytes (sparse), greater than zero.
	Size uint64
}

// SeedContent is the NoCloud seed's content. It is held in memory only and
// never logged; the seed image is streamed from it into the binding.
type SeedContent struct {
	// UserData is the user-data file.
	UserData []byte
	// MetaData is the meta-data file.
	MetaData []byte
	// NetworkConfig is the network-config file; empty leaves it out.
	NetworkConfig []byte
}

// BindingSpec is what a Create's storage step needs from the request. It is
// built from the verified request and never persisted except as the
// non-secret fields of the intent record (pool, VM, binding, image digest
// and format, sizes).
type BindingSpec struct {
	// Pool is the pool name.
	Pool string
	// VMUID is the VirtualMachine metadata.uid (lower-case letters, digits
	// and dashes, at most 128 bytes).
	VMUID string
	// BindingID is the VM's 16-byte placement identifier on this host.
	BindingID []byte
	// VMUnixUID is the VM's allocated unix uid: the ACL subject of its disks
	// and seed. Zero is refused.
	VMUnixUID uint32
	// Image is the root disk's base image.
	Image ImageRef
	// RootSize is the root disk's size in bytes; zero means the image's
	// size. A size below the image's is refused (never a shrink).
	RootSize uint64
	// DataDisks are the empty data disks, at most MaxDataDisks.
	DataDisks []DataDisk
	// Seed is the NoCloud seed's content. Required.
	Seed *SeedContent
}

// HoldReason is the closed set of reasons a binding, or a storage operation
// on it, is held: its state is in doubt and nothing is decided until a
// fenced Delete or an operator resolves it.
type HoldReason string

// The hold reasons.
const (
	// HoldPublishUnverifiable: a publish was recorded and neither the
	// published nor the staged binding verifies.
	HoldPublishUnverifiable HoldReason = "publish_unverifiable"
	// HoldInconsistentStore: the pool and the store disagree (a binding
	// directory without its record, a publish target that exists).
	HoldInconsistentStore HoldReason = "inconsistent_store"
	// HoldFrozenPublish: an operation of a frozen or retired enrolment was
	// publishing; its effect is never rolled forward.
	HoldFrozenPublish HoldReason = "frozen_publish"
	// HoldFrozenDelete: a delete of a frozen or retired enrolment had not
	// moved the binding to the trash; it is never rolled forward.
	HoldFrozenDelete HoldReason = "frozen_delete"
	// HoldBindingMissing: the binding's record exists, its directory does
	// not.
	HoldBindingMissing HoldReason = "binding_missing"
	// HoldJournalBehind: the READY record is newer than the store's.
	HoldJournalBehind HoldReason = "journal_behind"
	// HoldPoolBehind: the READY record is older than the store's.
	HoldPoolBehind HoldReason = "pool_behind"
	// HoldUnverifiable: the binding cannot be verified (a seal, a birth
	// time, a stamp, a file, an owner, an ACL or a label).
	HoldUnverifiable HoldReason = "unverifiable"
	// HoldVMMPresent: a VMM holds a file of the binding.
	HoldVMMPresent HoldReason = "vmm_present"
	// HoldVMMEvidenceUnknown: the no-VMM evidence could not be obtained.
	HoldVMMEvidenceUnknown HoldReason = "vmm_evidence_unknown"
	// HoldFsyncError: an fsync or I/O error on the pool; the pool is
	// latched FSYNC_FAULT.
	HoldFsyncError HoldReason = "fsync_error"
	// HoldMarkerChanged: the pool marker changed under the agent at the
	// terminal's bump.
	HoldMarkerChanged HoldReason = "marker_changed"
	// HoldPoolNotReady: the binding's pool is not ready.
	HoldPoolNotReady HoldReason = "pool_not_ready"
	// HoldReadyGenMismatch: a READY rewrite found a generation that is
	// neither the store's nor the next one.
	HoldReadyGenMismatch HoldReason = "ready_gen_mismatch"
	// HoldFrozenResize: a disk grow of a frozen or retired enrolment had
	// not rewritten READY; the rewrite is never performed on its behalf.
	HoldFrozenResize HoldReason = "frozen_resize"
	// HoldGrowSizeBelowTarget: the record of an online grow found the disk
	// below the target the VMM reported it had grown to.
	HoldGrowSizeBelowTarget HoldReason = "grow_size_below_target"
	// HoldPoolReregistered: the binding's pool was registered again after
	// its identity changed (the pool layer holds the pool's operations
	// with this reason).
	HoldPoolReregistered HoldReason = "pool_reregistered"
	// HoldQuotaUnavailable: the VMM grew the disk and the binding's limit
	// could not be raised to cover it for a reason that may clear (the
	// helper unavailable, the mount not enforcing quotas); the grow is
	// retried.
	HoldQuotaUnavailable HoldReason = "quota_unavailable"
	// HoldQuotaRefused: the VMM grew the disk and the binding's limit can
	// never be raised to cover it (above the per-binding maximum, or a
	// binding without a project id under the regulated profile). It is not
	// retried: an operator resolves it (a fenced Delete).
	HoldQuotaRefused HoldReason = "quota_refused"
)

// Not-performed reasons: the closed set a step's definite failure carries.
const (
	// ReasonStorageNotReady: the pool is not ready or not configured.
	ReasonStorageNotReady = "STORAGE_NOT_READY"
	// ReasonOpNotRunnable: the owning operation is no longer executing in a
	// current enrolment.
	ReasonOpNotRunnable = "OP_NOT_RUNNABLE"
	// ReasonBindingTombstoned: the binding was deleted, or its delete began.
	ReasonBindingTombstoned = "BINDING_TOMBSTONED"
	// ReasonInsufficientSpace: the pool has not enough free space.
	ReasonInsufficientSpace = "INSUFFICIENT_SPACE"
	// ReasonSizeBelowImage: the requested root size is below the image's.
	ReasonSizeBelowImage = "SIZE_BELOW_IMAGE"
	// ReasonInvalidRequest: the request does not fit the binding rules.
	ReasonInvalidRequest = "INVALID_REQUEST"
	// ReasonNoRequest: the step has no request bytes and no record (true by
	// write-ahead: nothing was created without an intent).
	ReasonNoRequest = "NO_REQUEST"
	// ReasonDeadline: the step's deadline (or a stop) ended it before the
	// publish; its staging was removed.
	ReasonDeadline = "DEADLINE"
	// ReasonStagingFailed: preparing the staging failed before the publish;
	// the staging was removed.
	ReasonStagingFailed = "STAGING_FAILED"
	// ReasonNotImplemented: the step is part of the frozen API but not
	// implemented; nothing was done. No step returns it now.
	ReasonNotImplemented = "NOT_IMPLEMENTED"
	// ReasonNoBirthTime: the pool's filesystem reported no birth time for a
	// new file before the publish; the staging was removed.
	ReasonNoBirthTime = "NO_BIRTH_TIME"
	// ReasonNotCreatedHere: an undo was asked for a binding this operation
	// did not create, one that may have booted, or one whose VM may run.
	ReasonNotCreatedHere = "NOT_CREATED_BY_OPERATION"
	// ReasonNoBinding: the binding has no record.
	ReasonNoBinding = "NO_BINDING"
	// ReasonBindingNotLive: the binding is deleting or held.
	ReasonBindingNotLive = "BINDING_NOT_LIVE"
	// ReasonShrinkRefused: a grow target is below the disk's recorded
	// smallest size; a disk is never shrunk.
	ReasonShrinkRefused = "SHRINK_REFUSED"
	// ReasonVMMPresent: a VMM holds the disk; an offline grow never kills.
	ReasonVMMPresent = "VMM_PRESENT"
	// ReasonVMMEvidenceUnknown: the no-VMM evidence could not be obtained;
	// nothing was changed.
	ReasonVMMEvidenceUnknown = "VMM_EVIDENCE_UNKNOWN"
	// ReasonGrowReverted: recovery found the disk below the grow's target:
	// the grow never reached the disk, or power loss took it back.
	ReasonGrowReverted = "GROW_REVERTED"
	// ReasonGrowInDoubt: another grow of the binding is unfinished or held.
	ReasonGrowInDoubt = "GROW_IN_DOUBT"
	// ReasonPendingReady: a pending READY rewrite of an earlier grow could
	// not be completed, so no new grow was started.
	ReasonPendingReady = "PENDING_READY"
	// ReasonQuotaUnavailable: the binding needs a per-binding project quota
	// (the regulated profile, or a grow of a binding that has one) and it
	// could not be set: no quota on the pool, or the host helper refused or
	// failed. Nothing of the step remains.
	ReasonQuotaUnavailable = "QUOTA_UNAVAILABLE"
	// ReasonNoProjectID: every project id of the configured range is
	// allocated, or the binding still holds the id of another create.
	ReasonNoProjectID = "NO_PROJECT_ID"
	// ReasonVMUIDIsAgent: the VM unix uid is the agent's own uid; a VM uid
	// must never own a binding file.
	ReasonVMUIDIsAgent = "VM_UID_IS_AGENT"
)

// Limits.
const (
	// MaxDataDisks bounds the data disks of one binding.
	MaxDataDisks = 64
)

// ErrInDoubt is wrapped by every error whose outcome is in doubt: the
// storage operation holds (or stopped at a durable sub-step that recovery
// finishes). It never wraps executor.ErrNotPerformed.
var ErrInDoubt = errors.New("storage step in doubt")

// ErrNotConfirmed is returned by BootHandle.Release before ConfirmLocked
// succeeded on the handle: the binding lock is kept, and the caller must
// kill the VMM, confirm its absence and call Abort.
var ErrNotConfirmed = errors.New("storage: release refused before the VMM's locks were confirmed")

// ErrNotLocked is returned by BootHandle.ConfirmLocked when the VMM did not
// lock every verified inode before the context ended.
var ErrNotLocked = errors.New("storage: the VMM did not lock the verified disks")

// Error is a storage step failure with a closed reason. A definite one
// wraps executor.ErrNotPerformed; any other wraps ErrInDoubt. Its text holds
// the reason and, for a hold, the storage cause; never request content.
type Error struct {
	// Reason is the closed reason: a not-performed reason or a HoldReason.
	Reason string
	// Definite reports a definite failure: the effect did not happen.
	Definite bool
	// Err is the cause, if any.
	Err error
}

// Error implements error.
func (e *Error) Error() string {
	kind := "in doubt"
	if e.Definite {
		kind = "not performed"
	}
	if e.Err == nil {
		return fmt.Sprintf("storage step %s: %s", kind, e.Reason)
	}
	return fmt.Sprintf("storage step %s: %s: %v", kind, e.Reason, e.Err)
}

// Unwrap returns executor.ErrNotPerformed (definite) or ErrInDoubt, and the
// cause.
func (e *Error) Unwrap() []error {
	head := ErrInDoubt
	if e.Definite {
		head = executor.ErrNotPerformed
	}
	if e.Err == nil {
		return []error{head}
	}
	return []error{head, e.Err}
}

// ReasonOf returns the closed reason of a step error, or "".
func ReasonOf(err error) string {
	var e *Error
	if errors.As(err, &e) {
		return e.Reason
	}
	return ""
}

func notPerformed(reason string, cause error) *Error {
	return &Error{Reason: reason, Definite: true, Err: cause}
}

func inDoubt(reason string, cause error) *Error { return &Error{Reason: reason, Err: cause} }

// Verification is the result of a read-only verification of a binding.
type Verification struct {
	// Exists reports whether the store has a record of the binding.
	Exists bool
	// Verified reports that the binding verified: READY seal and identity,
	// every file's identity, size, type, link count, owner, exact ACL and
	// label.
	Verified bool
	// Pool is the binding's pool.
	Pool string
	// Hold is why it did not verify, or why its record is held.
	Hold HoldReason
	// Detail names the rule that failed; never file content.
	Detail string
	// Gen is the binding's READY generation in the store.
	Gen uint64
	// VMUnixUID is the VM uid the binding's READY names, when it verified.
	VMUnixUID uint32
}

// Attachment is one file a VMM attaches.
type Attachment struct {
	// ID is "root", "data-<name>" or "seed".
	ID string
	// Path is the absolute path under the pool; the VMM opens it by path as
	// the VM's unix uid.
	Path string
	// ReadOnly is true for the seed.
	ReadOnly bool
	// Size is the file's size in bytes.
	Size uint64
}

// Pools is what the bindings need from the pool layer; *pool.Manager
// satisfies it.
type Pools interface {
	// Root returns the root of a pool storage work may run on (a ready
	// pool, or with recovery true one whose start-up recovery runs).
	Root(name string, recovery bool) (*fsx.Root, error)
	// Locked runs fn under the pool mutex.
	Locked(name string, fn func() error) error
	// Space reports the pool filesystem's free and total bytes.
	Space(name string) (free, total uint64, err error)
	// RecordFault latches and records an fsync or I/O error on the pool.
	RecordFault(ctx context.Context, name string, ref opstore.OpRef, cause error) error
	// Bump is the terminal of a completed binding operation: the marker
	// epoch bump and the terminal records in one transaction.
	Bump(ctx context.Context, name string, req pool.BumpRequest) (uint64, error)
	// RepairPending names the operation whose first commit must absorb an
	// interrupted bump, if any.
	RepairPending(name string) (pool.RepairRef, bool)
	// CommitRepair commits that operation's first record with the bump.
	CommitRepair(ctx context.Context, name string, ref opstore.OpRef, step uint16, fn func(tx *journal.Tx) error) error
	// PoolStatus returns the status of one pool.
	PoolStatus(name string) (pool.Status, bool)
	// QuotaEnforced reports whether the pool's mount enforces project
	// quotas now (the mount table, read at the call).
	QuotaEnforced(name string) (bool, error)
	// Status returns the status of every configured pool.
	Status() []pool.Status
}

// Images is what the bindings need from the image cache; *cache.Cache
// satisfies it.
type Images interface {
	// Acquire returns a verified, pinned cache image, downloading it first
	// when needed; while it waits it releases what the requester holds.
	Acquire(ctx context.Context, req cache.Request, w cache.Waiter) (*cache.Image, error)
	// Available returns a pool's free space less the running downloads'
	// reservations.
	Available(pool string) (uint64, error)
}

// AuditEvent is one audit record of the bindings. It never holds a URL,
// user data or file content; VM uids, binding and op ids are fine.
type AuditEvent struct {
	// Event is binding_published, binding_deleted, binding_held,
	// binding_not_performed, binding_verified, binding_unverified,
	// unexplained_entry, binding_recovered, binding_resized,
	// binding_grow_retried or binding_resize_marker_repaired, among others.
	Event string
	// Pool is the pool name.
	Pool string
	// VM is the VM uid.
	VM string
	// Binding is the binding id in hex.
	Binding string
	// Op is the owning op_id in hex.
	Op string
	// Reason is the closed reason.
	Reason string
	// Detail qualifies the event; never a secret.
	Detail string
}

// QuotaHook sets and clears the project quota of a binding directory (the
// host helper's filesystem role; fshelper.Quota satisfies it). The agent
// holds no quota privilege itself.
type QuotaHook interface {
	// Set gives the directory d, at at, the project id and a hard limit of
	// hardBytes: a staged directory before any file is created in it, or a
	// published one whose limit a grow raises.
	Set(ctx context.Context, d *fsx.File, at fsx.Location, projectID uint32, hardBytes uint64) error
	// Clear makes the project id of the directory d, at at, unlimited.
	Clear(ctx context.Context, d *fsx.File, at fsx.Location, projectID uint32) error
}

// Per-binding quota sizing: the hard limit is the sum of the binding's
// virtual sizes plus QuotaSlackPercent of it, at least QuotaSlackMinBytes.
const (
	// QuotaSlackPercent is the share of the virtual size added as slack.
	QuotaSlackPercent = 1
	// QuotaSlackMinBytes is the smallest slack.
	QuotaSlackMinBytes = 64 << 20
)

// Defaults of Options.
const (
	// DefaultMaxConcurrent bounds concurrent storage operations (and the
	// threads parked in binding-lock waits).
	DefaultMaxConcurrent = 32
	// DefaultHeadroomBytes is the free space a create must leave: the
	// contract's hostidentity.StorageHeadroomBytes, which the manager's
	// placement check subtracts too.
	DefaultHeadroomBytes = hostidentity.StorageHeadroomBytes
	// DefaultHeadroomPercent is the share of the binding's virtual size a
	// create must leave free in addition.
	DefaultHeadroomPercent = 2
	// DefaultCleanupTimeout bounds the synchronous discard that runs after
	// a step's context ended.
	DefaultCleanupTimeout = 30 * time.Second
	// DefaultConfirmPoll is how often ConfirmLocked probes the VMM's lock.
	DefaultConfirmPoll = 100 * time.Millisecond
	// DefaultLockFile is the binding lock file, relative to the state
	// directory. It is created once and never unlinked.
	DefaultLockFile = "locks/bindings.lock"
)

// Options configure a Manager.
type Options struct {
	// Journal is the agent's store, opened with the storage buckets.
	Journal *journal.Store
	// Pools is the pool layer.
	Pools Pools
	// Images is the image cache.
	Images Images
	// Fence is the no-VMM evidence; nil is vmmfence.Unknown (every probe
	// unknown: deletes hold).
	Fence vmmfence.Fence
	// Locks is the agent's state directory, under which the binding lock
	// file lives.
	Locks *fsx.Root
	// LockFile is the lock file below Locks; empty means DefaultLockFile.
	LockFile string
	// MaxConcurrent bounds concurrent storage operations; 0 means
	// DefaultMaxConcurrent.
	MaxConcurrent int
	// AgentUID is the owner every pool file must have; negative means the
	// effective uid.
	AgentUID int
	// Labeler sets and checks the MAC label of disks and seeds; nil is
	// fsx.NopLabeler (hosts without SELinux).
	Labeler fsx.Labeler
	// Quota sets and clears the per-binding project quota through the host
	// helper; nil sets none (the pools then report no quota).
	Quota QuotaHook
	// ProjectIDs is the range the bindings' project ids are allocated from;
	// it must be valid when Quota is set.
	ProjectIDs storage.ProjectRange
	// RequireQuota (the regulated profile) refuses a create on a pool where
	// the per-binding quota cannot be set, and a boot or grow of a binding
	// that has none.
	RequireQuota bool
	// QuotaMaxBytes is the largest hard limit the helper sets for one
	// binding (its configuration's per-binding maximum); a binding that
	// would need more is refused as an invalid request. 0 means no check
	// here: the helper still refuses a limit over its maximum, and that
	// refusal comes back as QUOTA_UNAVAILABLE, which is retryable, so a
	// grow over the maximum is then held for retry instead of refused for
	// good. Set it from the helper configuration.
	QuotaMaxBytes uint64
	// LabelFor returns the categories of a VM's label (the Key's Type is
	// ignored: the binding directory gets label.TypeVMDir and its files
	// label.TypeVMImage); ok false, or a nil LabelFor, gives no label.
	LabelFor func(vmUID string, vmUnixUID uint32) (k label.Key, ok bool)
	// HeadroomBytes and HeadroomPercent are the free space a create must
	// leave; zero means the defaults.
	HeadroomBytes   uint64
	HeadroomPercent int
	// CleanupTimeout bounds a discard after the step's context ended; 0
	// means DefaultCleanupTimeout.
	CleanupTimeout time.Duration
	// ConfirmPoll is ConfirmLocked's probe interval; 0 means
	// DefaultConfirmPoll.
	ConfirmPoll time.Duration
	// NeverBooted reports whether a binding was never booted, from the
	// executor's boot records; UndoCreate refuses without it (nil) and
	// whenever it cannot say so.
	NeverBooted func(ctx context.Context, vmUID string, bindingID []byte) (bool, error)
	// Audit receives every audit event; nil drops them.
	Audit func(AuditEvent)
	// Log is the logger.
	Log logr.Logger
}
