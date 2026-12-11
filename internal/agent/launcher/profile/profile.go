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

// Package profile declares the launcher's workload profiles (development
// builds only, through its users): what the launcher (cmd/vrtg-launcher, a
// small static C program) may run, as which fd layout, with which typed
// parameters, rlimits, Landlock rules and seccomp allow-list.
//
// A profile is pure data. The generator (internal/agent/launcher/codegen,
// run by go generate) compiles every profile into the C header the launcher
// is built with and into golden files the tests compare against; nothing
// reads a profile at run time. Validate refuses a profile the launcher must
// never be given: one that grants a capability, has an empty allow-list,
// lists a syscall twice or allows execve.
package profile

import "fmt"

// Arch is the only architecture the launcher supports: AUDIT_ARCH_X86_64.
const Arch uint32 = 0xc000003e

// X32Bit is the syscall-number bit of the x32 ABI; a filter kills any call
// that carries it.
const X32Bit uint32 = 0x40000000

// ReportFD is the number the launcher moves its report pipe to before the
// workload runs. The filter allows write on it, beyond the workload's own
// needs, so that a failed exec can still be reported.
const ReportFD = 100

// WorkloadFD is the number the launcher moves the verified workload file to;
// the exec runs that descriptor.
const WorkloadFD = 101

// FirstProfileFD is the number of the first profile file descriptor as the
// workload sees it.
const FirstProfileFD = 3

// MaxProfileFDs bounds the number of profile file descriptors.
const MaxProfileFDs = 8

// Limits of the launcher's compiled tables (cmd/vrtg-launcher): the argv
// template and slot counts match its MAX_ARGS and MAX_SLOTS, the argv
// buffer its ARGV_BUF, and every other count must fit the table's uint8_t
// fields.
const (
	// MaxArgv is the longest argv template.
	MaxArgv = 32
	// MaxSlots is the most typed parameters.
	MaxSlots = 16
	// MaxArgvBytes is the size of the launcher's argv buffer.
	MaxArgvBytes = 4096
	// MaxTableCount is the largest count of a uint8_t table field.
	MaxTableCount = 255
)

// FDKind is the type a profile file descriptor must have.
type FDKind uint8

// The file descriptor kinds.
const (
	// FDRegular is a regular file.
	FDRegular FDKind = 1
	// FDPipe is a pipe (FIFO).
	FDPipe FDKind = 2
	// FDSocket is a listening AF_UNIX stream socket (the VMM's API socket,
	// made and bound by the agent: the workload creates no socket and
	// binds no path).
	FDSocket FDKind = 3
	// FDDirectory is a directory opened read-only (never O_PATH); a Landlock
	// rule keyed on it covers the files beneath it (a VM's binding
	// directory, whose disks the VMM opens by path).
	FDDirectory FDKind = 4
)

// Access is the access mode a profile file descriptor must have been opened
// with.
type Access uint8

// The access modes (the values of O_RDONLY, O_WRONLY and O_RDWR).
const (
	// AccessRead is O_RDONLY.
	AccessRead Access = 0
	// AccessWrite is O_WRONLY.
	AccessWrite Access = 1
	// AccessReadWrite is O_RDWR.
	AccessReadWrite Access = 2
)

// Rights are Landlock filesystem access rights (LANDLOCK_ACCESS_FS_*).
type Rights uint64

// The Landlock filesystem rights, with the ABI that introduced them.
const (
	// RightExecute is LANDLOCK_ACCESS_FS_EXECUTE (ABI 1).
	RightExecute Rights = 1 << 0
	// RightWriteFile is LANDLOCK_ACCESS_FS_WRITE_FILE (ABI 1).
	RightWriteFile Rights = 1 << 1
	// RightReadFile is LANDLOCK_ACCESS_FS_READ_FILE (ABI 1).
	RightReadFile Rights = 1 << 2
	// RightReadDir is LANDLOCK_ACCESS_FS_READ_DIR (ABI 1).
	RightReadDir Rights = 1 << 3
	// RightTruncate is LANDLOCK_ACCESS_FS_TRUNCATE (ABI 3).
	RightTruncate Rights = 1 << 14
	// RightIoctlDev is LANDLOCK_ACCESS_FS_IOCTL_DEV (ABI 5).
	RightIoctlDev Rights = 1 << 15
)

// FileRights are the rights Landlock accepts in a rule on a regular file.
const FileRights = RightExecute | RightWriteFile | RightReadFile | RightTruncate | RightIoctlDev

// FD is one profile file descriptor, numbered from FirstProfileFD in order.
type FD struct {
	// Kind is the type the descriptor must have.
	Kind FDKind
	// Access is the access mode it must have been opened with.
	Access Access
	// Landlock are the rights a rule keyed on this descriptor grants
	// (regular files only; zero adds no rule).
	Landlock Rights
}

// PathRule is a Landlock rule on a fixed path (development profiles only).
type PathRule struct {
	// Path is the absolute path the launcher opens O_PATH to key the rule.
	Path string
	// Rights are the rights granted beneath it.
	Rights Rights
}

// Landlock is a profile's Landlock policy. The workload file always gets a
// rule granting execute (and the read the kernel's exec open needs).
type Landlock struct {
	// Required refuses to run when the host has no Landlock (ABI 0).
	// Every profile requires it except a development or test-only profile
	// that opts out with a reason.
	Required bool
	// OptOut is the reason a development or test-only profile runs without
	// Landlock on a host that has none.
	OptOut string
	// Paths are fixed-path rules.
	Paths []PathRule
}

// SlotType is the type of a typed parameter.
type SlotType uint8

// The slot types.
const (
	// SlotDecimal is an unsigned decimal in [Min, Max].
	SlotDecimal SlotType = 1
	// SlotEnum is one of Values, matched exactly.
	SlotEnum SlotType = 2
)

// Slot is one typed parameter, given to the launcher as --p-<Name>=<value>.
type Slot struct {
	// Name is the parameter's name (a-z, 0-9, -).
	Name string
	// Type is its type.
	Type SlotType
	// Min and Max bound a decimal.
	Min, Max uint64
	// Values are an enum's values.
	Values []string
}

// Arg is one element of the workload's argv template: a literal, or a
// literal prefix followed by a slot's validated value and a literal suffix.
type Arg struct {
	// Literal is copied as is (or prefixes the slot's value).
	Literal string
	// Slot, when set, names the slot whose value follows Literal.
	Slot string
	// Suffix, with Slot only, follows the slot's value (a unit, "M").
	Suffix string
}

// Resource is an rlimit resource (RLIMIT_* on Linux).
type Resource uint8

// The rlimit resources a profile may set.
const (
	// RlimitCPU is RLIMIT_CPU.
	RlimitCPU Resource = 0
	// RlimitFSIZE is RLIMIT_FSIZE.
	RlimitFSIZE Resource = 1
	// RlimitCORE is RLIMIT_CORE.
	RlimitCORE Resource = 4
	// RlimitNPROC is RLIMIT_NPROC.
	RlimitNPROC Resource = 6
	// RlimitNOFILE is RLIMIT_NOFILE.
	RlimitNOFILE Resource = 7
	// RlimitMEMLOCK is RLIMIT_MEMLOCK.
	RlimitMEMLOCK Resource = 8
	// RlimitAS is RLIMIT_AS.
	RlimitAS Resource = 9
)

// Rlimit is one resource limit, soft = hard.
type Rlimit struct {
	// Resource is the limit's resource.
	Resource Resource
	// Value is the limit when Slot is empty; with Slot it is added to the
	// slot's shifted value.
	Value uint64
	// Slot, when set, names a decimal slot: the limit is
	// (slot value << Shift) + Value, refused when it overflows 64 bits.
	Slot string
	// Shift scales the slot's value (20: a MiB slot as bytes); at most
	// MaxRlimitShift, and only with Slot.
	Shift uint8
}

// MaxRlimitShift bounds Rlimit.Shift.
const MaxRlimitShift = 40

// RlimitValue is the limit an rlimit takes for a slot value, as the
// launcher computes it; ok is false on overflow (the launcher refuses).
func RlimitValue(r Rlimit, slot uint64) (uint64, bool) {
	if r.Slot == "" {
		return r.Value, true
	}
	if r.Shift > MaxRlimitShift || slot > ^uint64(0)>>r.Shift {
		return 0, false
	}
	v := slot << r.Shift
	if v > ^uint64(0)-r.Value {
		return 0, false
	}
	return v + r.Value, true
}

// UIDSource says where the workload's uid comes from.
type UIDSource uint8

// The uid sources.
const (
	// UIDHelperSlot is a uid the helper reserved for the operation.
	UIDHelperSlot UIDSource = 1
	// UIDVM is the VM's uid, bound to its VM leaf by the helper.
	UIDVM UIDSource = 2
)

// GroupSource says which supplementary group a workload runs with.
type GroupSource uint8

// The group sources.
const (
	// GroupNone: no supplementary group.
	GroupNone GroupSource = 0
	// GroupKVM: the configured group of /dev/kvm, passed by the helper as
	// --sgid; the launcher refuses a profile with this source without it,
	// and any --sgid for a profile without it.
	GroupKVM GroupSource = 1
)

// Asset is a file the launcher opens from a compiled path and verifies like
// the workload (every directory root-owned and not group or other
// writable, the file root-owned, regular, mode 0644 or 0444, its SHA-256 in
// the digest set) and hands to the workload as a read-only descriptor
// numbered after the profile's: FirstProfileFD+len(FDs)+i. The agent never
// supplies it.
type Asset struct {
	// Name labels the asset.
	Name string
	// Path is the compiled absolute path.
	Path string
	// Digests are the allowed SHA-256 digests (hex).
	Digests []string
	// BuildDigest names a build-supplied digest (see BuildArtefacts);
	// mutually exclusive with Digests.
	BuildDigest string
	// Landlock are the rights of the rule keyed on its descriptor.
	Landlock Rights
}

// MaxAssets bounds the assets of a profile.
const MaxAssets = 2

// Workload is the program a profile runs.
type Workload struct {
	// Path is the compiled absolute path.
	Path string
	// Digests are the allowed SHA-256 digests (hex).
	Digests []string
	// BuildDigest names a development artefact built together with the
	// launcher whose digest the build supplies (the selftest program);
	// mutually exclusive with Digests.
	BuildDigest string
}

// Cmp is one argument comparison: (args[Arg] & Mask) == Value. Low32
// compares the low 32-bit word only, for arguments the kernel truncates to
// 32 bits (ioctl requests, clone flags, open flags); otherwise both words
// are compared. A zero Mask means all ones.
type Cmp struct {
	// Arg is the argument index, 0 to 5.
	Arg uint8
	// Mask selects the compared bits (zero: all).
	Mask uint64
	// Value is the expected value of the selected bits.
	Value uint64
	// Low32 compares the low word only.
	Low32 bool
}

// Match is a conjunction of comparisons.
type Match []Cmp

// Rule allows one syscall: unconditionally when AnyOf is empty, else when
// one of the alternatives matches (a mismatch returns EPERM).
type Rule struct {
	// Syscall is the syscall's name (see Syscalls).
	Syscall string
	// AnyOf are the alternatives.
	AnyOf []Match
	// Justification is required for a call the generator refuses
	// otherwise (memfd_create: an anonymous memory file can be executed
	// without any path Landlock mediates).
	Justification string
}

// Profile is one compiled workload profile.
type Profile struct {
	// Name and Version key the profile; the version changes whenever a
	// field below changes.
	Name    string
	Version uint16
	// ID is the profile's number on the helper protocol.
	ID uint16
	// Dev marks a development-only profile; TestOnly a profile compiled
	// only into the unprivileged test build of the launcher.
	Dev, TestOnly bool
	// Workload is the program.
	Workload Workload
	// UIDSource is where the uid comes from.
	UIDSource UIDSource
	// Groups are literal supplementary groups: always empty (a group id
	// differs per host; Group names a configured one instead).
	Groups []uint32
	// Group is the supplementary group source.
	Group GroupSource
	// Caps must be empty: no profile may grant a capability.
	Caps []string
	// FDs are the profile file descriptors, numbered from 3.
	FDs []FD
	// Assets are the files the launcher opens and verifies itself,
	// numbered after FDs.
	Assets []Asset
	// Slots are the typed parameters.
	Slots []Slot
	// Argv is the workload's argv template.
	Argv []Arg
	// Env is the fixed environment (usually empty).
	Env []string
	// Rlimits are the resource limits.
	Rlimits []Rlimit
	// Landlock is the Landlock policy.
	Landlock Landlock
	// Allow is the seccomp allow-list.
	Allow []Rule
	// StackedFilter, when set, is the reason the workload installs seccomp
	// filters of its own beneath the launcher's: the policy then also
	// allows seccomp(SECCOMP_SET_MODE_FILTER) with no flags and prctl
	// PR_SET_NO_NEW_PRIVS (1 only), PR_GET_NO_NEW_PRIVS and PR_GET_NAME.
	// A stacked filter can only narrow what the launcher's allows.
	StackedFilter string
	// CoreScheduling, when set, lets the workload tag its own threads for
	// core scheduling (so that no thread of another process shares a CPU
	// core's SMT siblings with them): prctl PR_SCHED_CORE with
	// PR_SCHED_CORE_CREATE or PR_SCHED_CORE_GET for the calling thread
	// (pid 0) and PR_SCHED_CORE_SHARE_FROM, each in thread scope only.
	CoreScheduling bool
	// Probes are the golden table: calls with expected verdicts.
	Probes []Probe
}

// Key is the profile's name and version.
func (p *Profile) Key() string { return fmt.Sprintf("%s/%d", p.Name, p.Version) }

// FilterID is the identifier of a compiled filter.
func FilterID(p *Profile, sha256Hex string) string {
	return fmt.Sprintf("%s/%d/x86_64/%s", p.Name, p.Version, sha256Hex[:16])
}

// ActionKind is a seccomp verdict kind.
type ActionKind uint8

// The verdict kinds.
const (
	// ActAllow lets the call run.
	ActAllow ActionKind = 1
	// ActErrno fails the call with an errno.
	ActErrno ActionKind = 2
	// ActKill kills the process.
	ActKill ActionKind = 3
)

// Verdict is a filter's decision for one call.
type Verdict struct {
	// Kind is the decision.
	Kind ActionKind
	// Errno is the error for ActErrno.
	Errno uint16
}

// Seccomp return values.
const (
	// RetKillProcess is SECCOMP_RET_KILL_PROCESS.
	RetKillProcess uint32 = 0x80000000
	// RetErrno is SECCOMP_RET_ERRNO; the errno is in the low 16 bits.
	RetErrno uint32 = 0x00050000
	// RetAllow is SECCOMP_RET_ALLOW.
	RetAllow uint32 = 0x7fff0000
)

// Ret is the verdict's seccomp return value.
func (v Verdict) Ret() uint32 {
	switch v.Kind {
	case ActAllow:
		return RetAllow
	case ActErrno:
		return RetErrno | uint32(v.Errno)
	default:
		return RetKillProcess
	}
}

// String renders the verdict.
func (v Verdict) String() string {
	switch v.Kind {
	case ActAllow:
		return "allow"
	case ActErrno:
		return fmt.Sprintf("errno(%d)", v.Errno)
	default:
		return "kill"
	}
}

// Common verdicts.
var (
	// Allow lets a call run.
	Allow = Verdict{Kind: ActAllow}
	// Kill kills the process.
	Kill = Verdict{Kind: ActKill}
)

// Errno is an ActErrno verdict.
func Errno(e uint16) Verdict { return Verdict{Kind: ActErrno, Errno: e} }

// Probe is one golden call: the verdict the filter must return and, for a
// call the selftest program can make, the result the kernel gives it.
type Probe struct {
	// Name labels the probe.
	Name string
	// Syscall names the call.
	Syscall string
	// Args are the arguments (integers only: pointers are 0).
	Args [6]uint64
	// Arch overrides the architecture (0: x86_64).
	Arch uint32
	// NRBits are or-ed into the syscall number (the x32 bit).
	NRBits uint32
	// Want is the filter's expected verdict.
	Want Verdict
	// Run is the result the selftest program expects from the real
	// kernel: "ok", or an errno name; empty when the call is not made
	// (exits, other architectures).
	Run string
}
