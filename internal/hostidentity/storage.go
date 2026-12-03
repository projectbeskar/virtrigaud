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
	"regexp"
	"slices"

	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// StorageVersion is the highest version of HostStorage this build
// implements: what a manager sends as GetHostInfoRequest.storage_version and
// the highest an agent answers.
const StorageVersion uint32 = 1

// StorageAgentAPIVersion is the agent API version from which an agent reports
// the state of its local storage pools in every answer to a request that asks
// for it (with no pools when it runs no local storage).
const StorageAgentAPIVersion uint32 = 7

// StorageHeadroomBytes is the free space a per-host agent leaves on a pool
// when it places a new disk there. The agent's allocatable storage and the
// manager's placement check both subtract it from a pool's free bytes.
const StorageHeadroomBytes uint64 = 1 << 30

// MaxStoragePools bounds the pools of one HostStorage.
const MaxStoragePools = 32

// The closed set of reasons a storage pool is not ready, as a host answer
// carries them (StoragePoolState.reason). A pool that is ready carries none.
const (
	// StoragePoolNotRegistered: the host's store has no complete record of
	// the pool.
	StoragePoolNotRegistered = "NOT_REGISTERED"
	// StoragePoolNotMounted: the pool's path is not the root of a mounted
	// filesystem.
	StoragePoolNotMounted = "NOT_MOUNTED"
	// StoragePoolMarkerInvalid: the pool's marker is missing, unreadable or
	// fails its seal.
	StoragePoolMarkerInvalid = "MARKER_INVALID"
	// StoragePoolForeignHost: the pool's marker names another host.
	StoragePoolForeignHost = "FOREIGN_HOST"
	// StoragePoolIdentityMismatch: the filesystem or device identity differs
	// from the one registered.
	StoragePoolIdentityMismatch = "IDENTITY_MISMATCH"
	// StoragePoolDuplicate: more than one mounted filesystem carries the
	// pool's identity.
	StoragePoolDuplicate = "DUPLICATE_POOL"
	// StoragePoolUnsupportedFS: the filesystem or device does not meet the
	// pool requirements.
	StoragePoolUnsupportedFS = "UNSUPPORTED_FS"
	// StoragePoolRolledBack: the pool is older than the host's store.
	StoragePoolRolledBack = "POOL_ROLLED_BACK"
	// StoragePoolJournalLost: the host's store is older than the pool.
	StoragePoolJournalLost = "JOURNAL_LOST"
	// StoragePoolFsyncFault: a write-back or I/O error on the pool is latched
	// until an administrator acknowledges it.
	StoragePoolFsyncFault = "FSYNC_FAULT"
	// StoragePoolMarkerChanged: the pool's marker changed under the running
	// agent.
	StoragePoolMarkerChanged = "MARKER_CHANGED"
	// StoragePoolLowSpace: the pool has too little free space to record its
	// next state change.
	StoragePoolLowSpace = "LOW_SPACE"
	// StoragePoolRecovering: the pool passed its checks and waits for (or
	// retries) its storage recovery.
	StoragePoolRecovering = "RECOVERING"
	// StoragePoolReregisteredVerifying: the pool owes a verification pass of
	// its disks and images (after a re-registration or an acknowledged
	// fault) before it serves storage work.
	StoragePoolReregisteredVerifying = "REREGISTERED_VERIFYING"
)

// StoragePoolReasons is the closed set of not-ready reasons, in contract
// order.
var StoragePoolReasons = []string{
	StoragePoolNotRegistered, StoragePoolNotMounted, StoragePoolMarkerInvalid, StoragePoolForeignHost,
	StoragePoolIdentityMismatch, StoragePoolDuplicate, StoragePoolUnsupportedFS, StoragePoolRolledBack,
	StoragePoolJournalLost, StoragePoolFsyncFault, StoragePoolMarkerChanged, StoragePoolLowSpace,
	StoragePoolRecovering, StoragePoolReregisteredVerifying,
}

var (
	// storagePoolNameRE is a pool's configured name: a DNS label.
	storagePoolNameRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	// storageFSTypeRE is a filesystem type name.
	storageFSTypeRE = regexp.MustCompile(`^[a-z0-9]{0,16}$`)
)

// VerifyStorage checks the storage state s of a HostAnswer from an agent of
// API version agentAPI against the storage_version the manager sent
// (requested):
//   - none is allowed when it sent 0;
//   - a state echoes requested (requested_version) and names the content
//     version it used (version): at least 1, at most requested and at most
//     StorageVersion;
//   - at most MaxStoragePools pools, each named by a DNS label and named
//     once; a READY pool carries no reason, a NOT_READY pool one reason of
//     the closed set StoragePoolReasons, and no pool another state; its
//     filesystem type is a short lower-case word; its free bytes are at
//     most its capacity and its held bindings at most its bindings;
//   - when it sent at least 1, an agent of StorageAgentAPIVersion or later
//     must have answered with one: its absence means the request lost its
//     storage_version in transit (or a faulty agent), never "not reported".
//
// A nil s from an older agent is valid: the manager treats it as no report.
func VerifyStorage(s *providerv1.HostStorage, requested, agentAPI uint32) error {
	if s == nil {
		if requested != 0 && agentAPI >= StorageAgentAPIVersion && !mutationOff(guardAnswerStorageStrip) {
			return refuse("the request asked for the storage state and an agent of API version %d answered without it "+
				"(the request was altered in transit, or the agent is faulty)", agentAPI)
		}
		return nil
	}
	switch {
	case requested == 0:
		return refuse("a storage state in the answer to a request that asked for none")
	case s.GetRequestedVersion() != requested:
		return refuse("the storage state echoes version %d, but the request sent %d", s.GetRequestedVersion(), requested)
	case s.GetVersion() == 0 || s.GetVersion() > requested || s.GetVersion() > StorageVersion:
		return refuse("the storage state uses version %d, not between 1 and the lower of the request's %d and %d",
			s.GetVersion(), requested, StorageVersion)
	case len(s.GetPools()) > MaxStoragePools:
		return refuse("the storage state names %d pools, above %d", len(s.GetPools()), MaxStoragePools)
	}
	seen := make(map[string]bool, len(s.GetPools()))
	for i, p := range s.GetPools() {
		if broken := storagePoolRule(p); broken != "" {
			return refuse("storage pool %d: %s", i, broken)
		}
		if seen[p.GetName()] {
			return refuse("storage pool %d: the name is repeated", i)
		}
		seen[p.GetName()] = true
	}
	return nil
}

// storagePoolRule returns the field rule of one pool that p breaks, or "".
func storagePoolRule(p *providerv1.StoragePoolState) string {
	switch {
	case !storagePoolNameRE.MatchString(p.GetName()):
		return "the name is not a DNS label"
	case !storageFSTypeRE.MatchString(p.GetFsType()):
		return "the filesystem type is malformed"
	case p.GetFreeBytes() > p.GetCapacityBytes():
		return "more free bytes than capacity"
	// cache_bytes is deliberately not bounded by capacity_bytes: a pool
	// that is not ready reports a capacity of 0 while its cache records
	// still count.
	case p.GetHeldBindings() > p.GetBindings():
		return "more held bindings than bindings"
	}
	switch p.GetState() {
	case providerv1.StoragePoolReadiness_STORAGE_POOL_READINESS_READY:
		if p.GetReason() != "" {
			return "a ready pool carries a reason"
		}
	case providerv1.StoragePoolReadiness_STORAGE_POOL_READINESS_NOT_READY:
		if !slices.Contains(StoragePoolReasons, p.GetReason()) && !mutationOff(guardAnswerStorageReasons) {
			return "the not-ready reason is not in the closed set"
		}
	default:
		return "the readiness is not READY or NOT_READY"
	}
	return ""
}

// DefaultStoragePool returns the host's default pool of a verified storage
// state: its first pool; nil when it names none.
func DefaultStoragePool(s *providerv1.HostStorage) *providerv1.StoragePoolState {
	if len(s.GetPools()) == 0 {
		return nil
	}
	return s.GetPools()[0]
}
