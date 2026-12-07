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

// Package role is the table of the host helper roles: which verbs each role
// serves, the capabilities it holds, which verbs use the reserved control
// connections, the per-verb rate limits, which verbs change state, which
// peer units each verb accepts and the closed set of reasons per status.
// It is pure data and the single source for the helper, the agent's client
// and the tests.
//
// Three roles of one binary:
//
//   - scope: the only role that talks to systemd (PID 1); it keeps the VM
//     scope. It takes no parameters and no file descriptors. Reaching PID 1
//     makes it host root whatever its capabilities.
//   - vmm: leaf cgroups, kills, workload slots, spawn, wait and the VMM scan.
//     Its unit hides /run, so it cannot reach PID 1 or the system bus
//     directly.
//   - fs: project quotas and relabelling under the configured pools. Its unit
//     hides /run too.
//
// On a host without SELinux the roles do not contain one another: each runs
// as root, and the split is defence in depth. The split's purpose is that
// the busiest inputs (spawn with file descriptors, the filesystem verbs) are
// not decoded by the process that holds PID 1's keys.
package role

import (
	"time"

	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/config"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/hostsup/hostsuppb"
)

// Role is a helper role.
type Role uint8

// The roles.
const (
	// Unknown is no role.
	Unknown Role = iota
	// Scope keeps the VM scope; the only role that reaches PID 1.
	Scope
	// VMM keeps leaves, kills, slots, spawns and waits.
	VMM
	// FS sets project quotas and labels.
	FS
)

// Role names, as in unit names, socket names and IDENTIFY.
const (
	NameScope = "scope"
	NameVMM   = "vmm"
	NameFS    = "fs"
)

// All lists the roles.
func All() []Role { return []Role{Scope, VMM, FS} }

// String is the role's name.
func (r Role) String() string {
	switch r {
	case Scope:
		return NameScope
	case VMM:
		return NameVMM
	case FS:
		return NameFS
	}
	return "unknown"
}

// Parse returns the role of a name, or Unknown.
func Parse(name string) Role {
	for _, r := range All() {
		if r.String() == name {
			return r
		}
	}
	return Unknown
}

// Verb is a request verb: the field number of its member of Request.verb.
type Verb uint8

// The verbs, numbered as their Request.verb fields.
const (
	VerbNone            Verb = 0
	VerbIdentify        Verb = 10
	VerbEnsureScope     Verb = 11
	VerbScopeStatus     Verb = 12
	VerbCreateLeaf      Verb = 13
	VerbKillLeaf        Verb = 14
	VerbKillHelpers     Verb = 15
	VerbRemoveLeaf      Verb = 16
	VerbSpawn           Verb = 17
	VerbScanVMM         Verb = 18
	VerbReserveSlot     Verb = 19
	VerbWait            Verb = 20
	VerbSetProjectQuota Verb = 30
	VerbClearQuota      Verb = 31
	VerbRelabel         Verb = 32
)

// Verbs lists every verb.
func Verbs() []Verb {
	return []Verb{VerbIdentify, VerbEnsureScope, VerbScopeStatus, VerbCreateLeaf, VerbKillLeaf, VerbKillHelpers,
		VerbRemoveLeaf, VerbSpawn, VerbScanVMM, VerbReserveSlot, VerbWait, VerbSetProjectQuota, VerbClearQuota, VerbRelabel}
}

// verbNames are the verbs' names for logs.
var verbNames = map[Verb]string{
	VerbIdentify: "IDENTIFY", VerbEnsureScope: "ENSURE_SCOPE", VerbScopeStatus: "SCOPE_STATUS",
	VerbCreateLeaf: "CREATE_LEAF", VerbKillLeaf: "KILL_LEAF", VerbKillHelpers: "KILL_HELPERS",
	VerbRemoveLeaf: "REMOVE_LEAF", VerbSpawn: "SPAWN", VerbScanVMM: "SCAN_VMM", VerbReserveSlot: "RESERVE_SLOT",
	VerbWait: "WAIT", VerbSetProjectQuota: "SET_PROJECT_QUOTA", VerbClearQuota: "CLEAR_PROJECT_QUOTA", VerbRelabel: "RELABEL",
}

// String is the verb's name.
func (v Verb) String() string {
	if n, ok := verbNames[v]; ok {
		return n
	}
	return "NONE"
}

// VerbOf returns the verb of a request, or VerbNone when none is set.
func VerbOf(r *pb.Request) Verb {
	if r == nil {
		return VerbNone
	}
	m := r.ProtoReflect()
	fd := m.WhichOneof(m.Descriptor().Oneofs().ByName("verb"))
	if fd == nil {
		return VerbNone
	}
	v := Verb(fd.Number()) // #nosec G115 -- verb field numbers are below 50
	if _, ok := verbNames[v]; !ok {
		return VerbNone
	}
	return v
}

// verbRole maps every verb but IDENTIFY to its one role.
var verbRole = map[Verb]Role{
	VerbEnsureScope: Scope, VerbScopeStatus: Scope,
	VerbCreateLeaf: VMM, VerbKillLeaf: VMM, VerbKillHelpers: VMM, VerbRemoveLeaf: VMM, VerbSpawn: VMM,
	VerbScanVMM: VMM, VerbReserveSlot: VMM, VerbWait: VMM,
	VerbSetProjectQuota: FS, VerbClearQuota: FS, VerbRelabel: FS,
}

// Serves reports whether role r serves verb v. IDENTIFY is served by every
// role.
func Serves(r Role, v Verb) bool {
	if v == VerbIdentify {
		return r != Unknown
	}
	got, ok := verbRole[v]
	return ok && got == r
}

// RoleOf returns the role that serves v; Unknown for IDENTIFY (every role)
// and for an unknown verb.
func RoleOf(v Verb) Role { return verbRole[v] }

// VerbsOf lists the verbs role r serves.
func VerbsOf(r Role) []Verb {
	var out []Verb
	for _, v := range Verbs() {
		if Serves(r, v) {
			out = append(out, v)
		}
	}
	return out
}

// Capability is a Linux capability number.
type Capability uint8

// The capabilities the roles hold.
const (
	CapDACReadSearch Capability = 2
	CapFowner        Capability = 3
	CapSetgid        Capability = 6
	CapSetuid        Capability = 7
	CapSetpcap       Capability = 8
	CapSysAdmin      Capability = 21
)

// Caps lists the bounding (and permitted) capabilities of role r.
func Caps(r Role) []Capability {
	switch r {
	case Scope:
		return []Capability{CapSetgid, CapSetuid}
	case VMM:
		return []Capability{CapSetgid, CapSetuid, CapSetpcap}
	case FS:
		return []Capability{CapDACReadSearch, CapFowner, CapSysAdmin}
	}
	return nil
}

// CapMask is Caps as a bit mask.
func CapMask(r Role) uint64 {
	var m uint64
	for _, c := range Caps(r) {
		m |= 1 << c
	}
	return m
}

// KeepsEffective reports whether role r uses its capabilities directly and
// keeps them effective. The scope and vmm roles clear their effective set
// at start: they keep the capabilities permitted only to hand them to the
// processes they start.
func KeepsEffective(r Role) bool { return r == FS }

// ControlLane reports whether v may use the connections reserved for
// control verbs: the verbs that keep the fence and the scope reachable while
// data verbs fill every other connection.
func ControlLane(v Verb) bool {
	switch v {
	case VerbIdentify, VerbScopeStatus, VerbEnsureScope, VerbKillLeaf, VerbKillHelpers, VerbRemoveLeaf:
		return true
	}
	return false
}

// Connection budget per role.
const (
	// MaxConnections is the most connections a helper serves at once.
	MaxConnections = 16
	// ControlConnections of them are kept for ControlLane verbs.
	ControlConnections = 4
	// MaxDataConnections is what data verbs may hold.
	MaxDataConnections = MaxConnections - ControlConnections
)

// Deadlines of one connection.
const (
	// FirstMessageTimeout bounds the wait for a connection's request:
	// a peer that connects and sends nothing frees its slot quickly.
	FirstMessageTimeout = time.Second
	// DefaultDeadline bounds a connection after its request arrived.
	DefaultDeadline = 5 * time.Second
	// MaxWaitTimeout is the longest WAIT long-poll a request may ask.
	MaxWaitTimeout = 30 * time.Second
	// waitDeadline leaves WAIT room past its longest long-poll.
	waitDeadline = MaxWaitTimeout + DefaultDeadline
)

// Deadline is how long a connection carrying v may take from its accept:
// WAIT's long-poll, the kills' waits and the scope creation need more than
// the other verbs.
func Deadline(v Verb) time.Duration {
	switch v {
	case VerbWait:
		return waitDeadline
	case VerbKillLeaf, VerbKillHelpers:
		return MaxKillDeadline + DefaultDeadline
	case VerbEnsureScope:
		return EnsureScopeDeadline
	case VerbSpawn:
		return SpawnDeadline
	}
	return DefaultDeadline
}

// Deadlines of the scope and leaf verbs.
const (
	// MaxKillDeadline is the longest wait for a killed leaf to empty that a
	// request may ask.
	MaxKillDeadline = 60 * time.Second
	// DefaultKillDeadline is the wait of a request that asks none.
	DefaultKillDeadline = 10 * time.Second
	// EnsureScopeDeadline bounds a scope creation or repair, its property
	// probes included.
	EnsureScopeDeadline = 60 * time.Second
	// SpawnDeadline bounds a SPAWN: the launcher's verification, the start
	// in the leaf, the launcher's report and the readiness sample.
	SpawnDeadline = 20 * time.Second
)

// Workload slots.
const (
	// ReservationTTL is how long a slot reservation lives without a SPAWN.
	ReservationTTL = 10 * time.Minute
	// DrainMax bounds how long a vmm helper whose binary or launcher
	// changed keeps serving its running workloads before it exits for a
	// restart.
	DrainMax = 2 * time.Minute
)

// Rate is a token bucket: PerSec tokens a second, at most Burst.
type Rate struct {
	// PerSec is the sustained rate.
	PerSec int
	// Burst is the bucket size.
	Burst int
}

// StateChangingRate is the per-verb rate of each state-changing verb: far
// above what the agent needs (a few requests per operation), low enough
// that a flood of them cannot rotate the audit out of the journal.
var StateChangingRate = Rate{PerSec: 50, Burst: 100}

// EnsureScopeRate is ENSURE_SCOPE's rate: a scope creation forks an anchor
// and asks PID 1 for transient units, so it is kept far below the other
// state-changing verbs (the scope role also backs off after a failed
// creation).
var EnsureScopeRate = Rate{PerSec: 1, Burst: 5}

// RateLimit returns the rate limit of v; ok is false for a verb bounded by
// the connection budget only. Every verb has one: the cheap reads, WAIT,
// and each state-changing verb (StateChangingRate). A request over its
// limit changes nothing; it is answered BUSY and counted in the summary.
func RateLimit(v Verb) (Rate, bool) {
	switch v {
	case VerbIdentify, VerbScopeStatus, VerbScanVMM:
		return Rate{PerSec: 10, Burst: 20}, true
	case VerbWait:
		return Rate{PerSec: 20, Burst: 40}, true
	case VerbEnsureScope:
		return EnsureScopeRate, true
	}
	if StateChanging(v) {
		return StateChangingRate, true
	}
	return Rate{}, false
}

// StateChanging reports whether v changes host state. Every such request
// that reaches its verb's handler is logged individually and never
// suppressed; one refused before that (peer, decode, role, lane, rate)
// changed nothing and is audited like any other refusal.
func StateChanging(v Verb) bool {
	switch v {
	case VerbEnsureScope, VerbCreateLeaf, VerbKillLeaf, VerbKillHelpers, VerbRemoveLeaf, VerbReserveSlot,
		VerbSpawn, VerbSetProjectQuota, VerbClearQuota, VerbRelabel:
		return true
	}
	return false
}

// shutdownVerbs are the verbs the VM shutdown unit may also ask, once VMs
// run through the helpers.
func shutdownVerb(v Verb) bool {
	return v == VerbKillLeaf || v == VerbKillHelpers || v == VerbScopeStatus
}

// ExpectedUnits returns the systemd units a peer asking v may run in: the
// agent's units, and for the kill and scope status verbs the configured
// shutdown units too (none until VMs run through the helpers).
func ExpectedUnits(v Verb, u config.AgentUnits) []string {
	out := append([]string(nil), u.Default...)
	if shutdownVerb(v) {
		out = append(out, u.ShutdownKill...)
	}
	return out
}

// MaxFDs is how many file descriptors a request of role r may carry: only
// SPAWN carries any, and only the vmm role serves it.
func MaxFDs(r Role) int {
	if r == VMM {
		return MaxSpawnFDs
	}
	return 0
}

// MaxSpawnFDs bounds the descriptors of one SPAWN: the profile's files plus
// standard output and error.
const MaxSpawnFDs = 8

// The closed reasons. A response's reason is one of its status's set.
const (
	ReasonNone             = ""
	ReasonDecode           = "decode"
	ReasonUnexpectedFDs    = "unexpected_fds"
	ReasonPeerUnreadable   = "peer_unreadable"
	ReasonUID              = "uid"
	ReasonUnit             = "unit"
	ReasonLabel            = "label"
	ReasonVerbNotInRole    = "verb_not_in_role"
	ReasonNotImplemented   = "not_implemented"
	ReasonRateLimited      = "rate_limited"
	ReasonLanesFull        = "lanes_full"
	ReasonControlReserved  = "control_lane_reserved"
	ReasonInternal         = "internal"
	ReasonLeafKindVM       = "leaf_kind_vm"
	ReasonMount            = "mount"
	ReasonScopeMissing     = "scope_missing"
	ReasonScopeProperty    = "scope_property"
	ReasonGeneration       = "generation"
	ReasonLeafPopulated    = "leaf_populated"
	ReasonLeafMissing      = "leaf_missing"
	ReasonTarget           = "target"
	ReasonRange            = "range"
	ReasonLauncherDigest   = "launcher_digest"
	ReasonExec             = "exec"
	ReasonReadiness        = "readiness"
	ReasonDeadline         = "deadline"
	ReasonReservation      = "reservation"
	ReasonUnsupportedProbe = "probe"
)

// The closed reasons of the scope and leaf verbs.
const (
	// ReasonInvalid: a field outside its grammar or range.
	ReasonInvalid = "invalid"
	// ReasonUnreadable: the scope's state could not be read.
	ReasonUnreadable = "unreadable"
	// ReasonScopeConflict: the scope's unit and directory disagree, or a
	// foreign process sits in the scope.
	ReasonScopeConflict = "scope_conflict"
	// ReasonScopeCreateFailed: systemd did not complete the scope.
	ReasonScopeCreateFailed = "scope_create_failed"
	// ReasonLeafCount: the leaf count is at its cap.
	ReasonLeafCount = "leaf_count"
)

// The closed reasons of the slot, spawn and wait verbs.
const (
	// ReasonSlotsFull: every workload slot is reserved.
	ReasonSlotsFull = "slots_full"
	// ReasonDraining: the helper's binary or launcher changed; it serves
	// its running workloads and then exits for a restart.
	ReasonDraining = "draining"
	// ReasonProfile: the profile is not available in this build.
	ReasonProfile = "profile"
	// ReasonFDMap: the passed descriptors do not match the profile's map.
	ReasonFDMap = "fd_map"
	// ReasonSlotACL: a pool file does not carry exactly one named-user
	// access entry, for the reserved slot uid.
	ReasonSlotACL = "slot_acl"
	// ReasonHelperChanged: the helper's own binary changed on disk.
	ReasonHelperChanged = "helper_changed"
	// ReasonHelperIdentity: the helper could not identify its own binary at
	// start, so it cannot tell a stale one.
	ReasonHelperIdentity = "helper_identity"
	// ReasonNothingSpawned: the operation's reservation started nothing.
	ReasonNothingSpawned = "nothing_spawned"
)

// reasons is the closed reason set of every status.
var reasons = map[pb.Status][]string{
	pb.Status_STATUS_UNSPECIFIED:  {},
	pb.Status_OK:                  {ReasonNone},
	pb.Status_BAD_REQUEST:         {ReasonDecode, ReasonUnexpectedFDs, ReasonInvalid, ReasonFDMap},
	pb.Status_VERB_NOT_IN_ROLE:    {ReasonVerbNotInRole},
	pb.Status_PEER_REFUSED:        {ReasonPeerUnreadable, ReasonUID, ReasonUnit, ReasonLabel},
	pb.Status_NOT_IMPLEMENTED:     {ReasonNotImplemented},
	pb.Status_NOT_YET:             {ReasonLeafKindVM, ReasonProfile},
	pb.Status_UNSUPPORTED_HOST:    {ReasonMount, ReasonUnsupportedProbe, ReasonScopeProperty},
	pb.Status_SCOPE_UNKNOWN:       {ReasonScopeMissing, ReasonUnreadable},
	pb.Status_SCOPE_CONFLICT:      {ReasonScopeProperty, ReasonScopeConflict},
	pb.Status_SCOPE_GENERATION:    {ReasonGeneration},
	pb.Status_LEAF_BUSY:           {ReasonLeafPopulated},
	pb.Status_LEAF_UNKNOWN:        {ReasonLeafMissing},
	pb.Status_TARGET_MISMATCH:     {ReasonTarget, ReasonSlotACL},
	pb.Status_OUT_OF_RANGE:        {ReasonRange, ReasonLeafCount},
	pb.Status_LAUNCHER_UNVERIFIED: {ReasonLauncherDigest, ReasonHelperChanged, ReasonHelperIdentity},
	pb.Status_SPAWN_FAILED:        {ReasonExec},
	pb.Status_READINESS_FAILED:    {ReasonReadiness},
	pb.Status_TIMEOUT:             {ReasonDeadline},
	pb.Status_BUSY:                {ReasonRateLimited, ReasonLanesFull, ReasonControlReserved, ReasonSlotsFull, ReasonDraining},
	pb.Status_NO_RESERVATION:      {ReasonReservation, ReasonNothingSpawned},
	pb.Status_INTERNAL:            {ReasonInternal, ReasonScopeCreateFailed},
}

// Reasons returns the closed reason set of status s.
func Reasons(s pb.Status) []string { return append([]string(nil), reasons[s]...) }

// ValidReason reports whether reason is in status s's set.
func ValidReason(s pb.Status, reason string) bool {
	for _, r := range reasons[s] {
		if r == reason {
			return true
		}
	}
	return false
}
