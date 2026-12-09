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
	"context"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/go-logr/logr"

	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
)

// Profile is the agent's compliance profile.
type Profile string

// The profiles.
const (
	// ProfileStandard has no extra pool requirements.
	ProfileStandard Profile = "standard"
	// ProfileRegulated requires every pool to be encrypted (a dm-crypt
	// device in its device chain) and to have project quotas.
	ProfileRegulated Profile = "regulated"
)

// Config names one configured pool.
type Config struct {
	// Name is the pool name: lower-case letters, digits and dashes.
	Name string
	// Path is the absolute mount point.
	Path string
}

var vmUIDRE = regexp.MustCompile(`^[0-9a-z-]{1,128}$`)

// validate checks a configured pool.
func (c Config) validate() error {
	if !poolNameRE.MatchString(c.Name) {
		return refused(c.Name, ReasonRefused, "invalid pool name")
	}
	if !filepath.IsAbs(c.Path) || filepath.Clean(c.Path) != c.Path || c.Path == "/" || strings.ContainsAny(c.Path, "\n\t") {
		return refused(c.Name, ReasonRefused, "the pool path must be a clean absolute path other than /")
	}
	return nil
}

// Peer is the caller of an administration command, for the audit record.
// UID and PID come from the kernel (SO_PEERCRED). The advisory fields are
// read from /proc for the person behind the command: they are what the
// login session says, which root can change, so they help an audit and
// prove nothing.
type Peer struct {
	// UID and PID are the peer's credentials (SO_PEERCRED).
	UID, PID int32
	// AdvisoryLoginUID is the peer's /proc/<pid>/loginuid: the login user
	// behind sudo. "4294967295" means unset and is recorded as such;
	// "unknown" means it could not be read.
	AdvisoryLoginUID string
	// AdvisorySessionID is the peer's /proc/<pid>/sessionid.
	AdvisorySessionID string
	// PIDVerified reports that the advisory fields were read while the
	// peer's process, held through a pidfd (SO_PEERPIDFD), still had that
	// pid, so they cannot belong to a process that reused it. False when
	// the kernel has no SO_PEERPIDFD or the process was gone.
	PIDVerified bool
}

// AuditEvent is one audit record of a pool administration command, or of a
// pool state change the agent made on its own (a reconciliation at start, a
// latched fault, an entry moved by a purge).
type AuditEvent struct {
	// Event names the command or change: register, reregister, adopt,
	// ack-fault, status, reconcile, fault, purge-entry, purge-skip.
	Event string
	// Pool is the pool name.
	Pool string
	// Peer is the caller of a command; nil for a change the agent made.
	Peer *Peer
	// Result is ok, refused, incomplete or error.
	Result string
	// Reason is the closed reason of a refusal.
	Reason Reason
	// Detail qualifies the event; it never holds a secret.
	Detail string
}

// Audit results.
const (
	resultOK         = "ok"
	resultRefused    = "refused"
	resultError      = "error"
	resultIncomplete = "incomplete"
)

// Options configure a Manager.
type Options struct {
	// Journal is the agent's store, opened with the storage buckets.
	Journal *journal.Store
	// Pools are the configured pools.
	Pools []Config
	// Profile is the compliance profile (standard when empty).
	Profile Profile
	// QuotasApplied reports that the bindings set per-binding project
	// quotas through the host helper; a pool's status reports quota only
	// then (and when its mount enforces project quotas).
	QuotasApplied bool
	// Paths are the host paths the identity probe reads.
	Paths SysPaths
	// HostID returns the enrolled host identity, "" when the agent is not
	// enrolled. Nil reads the active enrolment from the store.
	HostID func(ctx context.Context) (string, error)
	// Evidence is the no-VMM evidence source adoption needs. Nil refuses
	// adoption.
	Evidence VMMEvidence
	// HostRevoked reports whether another host's enrolment is revoked, for
	// the take-over rule. Nil means unknown: a take-over then needs the
	// operator's confirmation that the host is down.
	HostRevoked func(ctx context.Context, hostID string) (bool, error)
	// AllowUnstableDevice accepts a device without a stable identity (a
	// test flag; development builds only, like the whole package).
	AllowUnstableDevice bool
	// StateDir is the agent's state directory, to record whether the store
	// shares the pool's device.
	StateDir string
	// Audit receives every audit event. Nil drops them (the log still has
	// them).
	Audit func(AuditEvent)
	// Log is the logger.
	Log logr.Logger
}

// Status is the internal status of one pool.
type Status struct {
	// Name and Path are the configured pool.
	Name string `json:"name"`
	Path string `json:"path"`
	// Ready reports whether storage operations may run on the pool.
	Ready bool `json:"ready"`
	// Reason is ReasonReady, or why the pool is not ready.
	Reason Reason `json:"reason"`
	// Detail qualifies the reason.
	Detail string `json:"detail,omitempty"`
	// PoolUUID is the pool identifier, once registered.
	PoolUUID string `json:"poolUUID,omitempty"`
	// FSType is the registered filesystem type.
	FSType string `json:"fsType,omitempty"`
	// EpochHW is the store's epoch high-water mark.
	EpochHW uint64 `json:"epochHW,omitempty"`
	// Reflink reports whether the filesystem clones files (XFS); false is
	// the degraded, copying mode (ext4).
	Reflink bool `json:"reflink"`
	// Quota reports whether per-binding project quotas are applied on the
	// pool: its mount enforces project quotas (recorded at registration)
	// and the agent sets them through the host helper. A standard agent
	// without the helper reports false.
	Quota bool `json:"quota"`
	// SELinux reports whether the filesystem carries security labels.
	SELinux bool `json:"selinux"`
	// VerifyPass reports that the pool owes a verification pass (its
	// bindings are verified again and its cache entries deep-scrubbed
	// before it serves storage work).
	VerifyPass bool `json:"verifyPass,omitempty"`
}

// AdoptReport is the outcome of an adoption.
type AdoptReport struct {
	// Moved counts the bindings moved to the trash.
	Moved int `json:"moved"`
	// Entries counts the staging and cache entries moved to the trash.
	Entries int `json:"entries"`
	// Skipped names each binding left in place, with its reason.
	Skipped []string `json:"skipped,omitempty"`
	// Epoch is the new epoch, when the adoption completed.
	Epoch uint64 `json:"epoch,omitempty"`
}
