//go:build virtrigaud_dev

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

package pool

import (
	"errors"
	"fmt"
)

// Reason is the closed set of reasons a pool is not ready, or a pool
// administration command was refused.
type Reason string

// The reasons.
const (
	// ReasonReady: the pool is ready.
	ReasonReady Reason = "READY"
	// ReasonNotRegistered: the store has no record of the pool (detail
	// foreign_store when the path holds a marker of a pool the store does
	// not know), or its registration is incomplete.
	ReasonNotRegistered Reason = "NOT_REGISTERED"
	// ReasonNotMounted: the path is not the root of a mounted filesystem.
	ReasonNotMounted Reason = "NOT_MOUNTED"
	// ReasonMarkerInvalid: the marker is missing, unreadable, fails its seal,
	// or was not written by this store.
	ReasonMarkerInvalid Reason = "MARKER_INVALID"
	// ReasonForeignHost: the marker names another host.
	ReasonForeignHost Reason = "FOREIGN_HOST"
	// ReasonIdentityMismatch: the filesystem type, filesystem UUID, device
	// identity or pool UUID differs from the record.
	ReasonIdentityMismatch Reason = "IDENTITY_MISMATCH"
	// ReasonUnsupportedFS: the filesystem or device does not meet the pool
	// requirements (detail names which).
	ReasonUnsupportedFS Reason = "UNSUPPORTED_FS"
	// ReasonDuplicatePool: more than one mounted filesystem carries this
	// pool's UUID.
	ReasonDuplicatePool Reason = "DUPLICATE_POOL"
	// ReasonPoolRolledBack: the pool is older than the store (a restore of
	// the pool from a backup or a snapshot).
	ReasonPoolRolledBack Reason = "POOL_ROLLED_BACK"
	// ReasonJournalLost: the store is older than the pool, or a lost store
	// commit cannot be told apart.
	ReasonJournalLost Reason = "JOURNAL_LOST"
	// ReasonFsyncFault: an fsync or I/O error on the pool is latched.
	ReasonFsyncFault Reason = "FSYNC_FAULT"
	// ReasonMarkerChanged: the marker changed under the running agent.
	ReasonMarkerChanged Reason = "MARKER_CHANGED"
	// ReasonRecovering: the pool passed its checks and waits for storage
	// recovery.
	ReasonRecovering Reason = "RECOVERING"
	// ReasonRecoveryFailed: the pool passed its checks but its storage
	// recovery (image cache or bindings) failed or left an operation it
	// could not resolve; it is retried, and the pool is not ready meanwhile.
	ReasonRecoveryFailed Reason = "RECOVERY_FAILED"
	// ReasonLowSpace: the next marker could not be pre-allocated.
	ReasonLowSpace Reason = "LOW_SPACE"
	// ReasonRefused: an administration command was refused for a reason that
	// is not a pool state (a missing confirmation flag, for one).
	ReasonRefused Reason = "REFUSED"
	// ReasonGrowHardHold: resume-grow named a grow held for a reason that is
	// not retryable; only a fenced Delete of the binding resolves it.
	ReasonGrowHardHold Reason = "GROW_HARD_HOLD"
	// ReasonGrowNotHeld: resume-grow named a binding with no held grow.
	ReasonGrowNotHeld Reason = "GROW_NOT_HELD"
	// ReasonGrowEnrolmentFrozen: resume-grow named a grow of a frozen or
	// retired enrolment; the re-enrolment discard folds it into its binding,
	// and only a fenced Delete of the binding resolves it.
	ReasonGrowEnrolmentFrozen Reason = "GROW_ENROLMENT_FROZEN"
	// ReasonGrowBindingBusy: resume-grow could not take the binding's lock
	// in time (a boot or another storage operation holds it); try again.
	ReasonGrowBindingBusy Reason = "GROW_BINDING_BUSY"
)

// Details used with more than one reason.
const (
	detailForeignStore   = "foreign_store"
	detailIncomplete     = "registration_incomplete"
	detailNotEncrypted   = "not_encrypted"
	detailNoFSUUID       = "no_fs_uuid"
	detailNoPrjquota     = "no_prjquota"
	detailNotEnrolled    = "not_enrolled"
	detailUnstableDevice = "unstable_device"
	// detailVerifyPass qualifies RECOVERING while the pool owes a
	// verification pass (an acknowledged fsync fault, a re-registration).
	detailVerifyPass = "verify_pass"
)

// ErrUnsupported is returned on platforms where pools cannot exist.
var ErrUnsupported = errors.New("pool: unsupported")

// RefusedError reports that a pool is not ready, or that a command was
// refused, with its closed reason and a detail that never holds a secret.
type RefusedError struct {
	// Pool is the pool name.
	Pool string
	// Reason is the closed reason.
	Reason Reason
	// Detail qualifies it: a field name, a probe name or a short phrase.
	Detail string
}

// Error implements error.
func (e *RefusedError) Error() string {
	if e.Detail == "" {
		return fmt.Sprintf("pool %q: %s", e.Pool, e.Reason)
	}
	return fmt.Sprintf("pool %q: %s: %s", e.Pool, e.Reason, e.Detail)
}

// refused returns a *RefusedError.
func refused(pool string, r Reason, detail string) error {
	return &RefusedError{Pool: pool, Reason: r, Detail: detail}
}

// ReasonOf returns the reason of a *RefusedError in err's chain, or "".
func ReasonOf(err error) Reason {
	var re *RefusedError
	if errors.As(err, &re) {
		return re.Reason
	}
	return ""
}
