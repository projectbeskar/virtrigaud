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

package profile

import (
	"fmt"
	"sort"
)

// Denied are the calls every filter fails with EPERM unless a profile is
// allowed to list them (only prctl, and then only PR_SET_NAME): sockets,
// tracing and cross-process access, exec by path, namespaces and mounts,
// BPF, keys, io_uring, further filters, personality, System V and POSIX
// IPC objects (shared memory, semaphores, message queues), and every call that
// creates, links, renames or removes a file.
var Denied = []string{
	"socket", "socketpair", "connect", "bind", "ptrace", "process_vm_readv",
	"process_vm_writev", "pidfd_getfd", "pidfd_open", "kcmp", "execve",
	"unshare", "setns", "mount", "pivot_root", "bpf", "perf_event_open",
	"userfaultfd", "keyctl", "add_key", "io_uring_setup", "seccomp", "prctl",
	"personality", "shmget", "semget", "msgget", "mq_open",
	"creat", "mknod", "mknodat", "mkdir", "mkdirat", "link", "linkat",
	"symlink", "symlinkat", "rename", "renameat", "renameat2", "unlink",
	"unlinkat",
}

// FixedENOSYS are calls every filter fails with ENOSYS, so that the C
// library falls back to a call whose arguments the filter can check:
// clone3 (its flags are in a struct) and openat2 (its flags too).
var FixedENOSYS = []string{"clone3", "openat2"}

// Entry is one syscall's compiled decision.
type Entry struct {
	// Syscall and NR name the call.
	Syscall string
	NR      uint32
	// Verdict applies when AnyOf is empty.
	Verdict Verdict
	// AnyOf, when not empty, allows the call when one alternative matches
	// and returns Else otherwise.
	AnyOf []Match
	// Else is the verdict of a call no alternative matches.
	Else Verdict
}

// flagsArg is the index of the open flags argument of open and openat.
var flagsArg = map[string]uint8{"open": 1, "openat": 2}

// noCreate refuses O_CREAT, O_TMPFILE, O_TRUNC and O_PATH in an open flags
// argument: no workload creates or truncates a file through open, and none
// needs a path-only descriptor (which Landlock's file rights do not
// govern).
func noCreate(arg uint8) Match {
	return Match{{Arg: arg, Mask: OCreat | OTmpfileBit | OTrunc | OPath, Value: 0, Low32: true}}
}

// Policy merges a profile's allow-list with the rules every filter has:
//   - the denied set fails with EPERM and clone3 and openat2 with ENOSYS;
//   - clone is allowed only with CLONE_THREAD and with no CLONE_NEW* flag
//     and no CLONE_PIDFD (threads in the caller's namespaces, never
//     processes, never a pidfd);
//   - prctl, when listed, is allowed only as PR_SET_NAME;
//   - with StackedFilter, seccomp is allowed only as
//     SECCOMP_SET_MODE_FILTER with no flags (no listener, no thread sync,
//     no logging or speculation flags), and prctl also as
//     PR_SET_NO_NEW_PRIVS with 1, PR_GET_NO_NEW_PRIVS and PR_GET_NAME: the
//     calls a workload makes to stack its own, narrower filters;
//   - open and openat refuse O_CREAT, O_TMPFILE, O_TRUNC and O_PATH with
//     EPERM;
//   - write is allowed on the report fd beyond the profile's own fds;
//   - fcntl(F_GETFD) and exit_group are always allowed (the launcher's
//     last checks and its exit after a failed exec);
//   - execveat is allowed only on the workload fd with AT_EMPTY_PATH, the
//     launcher's own exec. The filter cannot read the path argument, and
//     the kernel ignores the fd when the path is absolute, so this narrows
//     the call but is not on its own an exec control: what can be executed
//     is bounded by Landlock's execute right (granted on the workload file
//     only) together with this rule, no-new-privileges and the denied
//     execve. memfd_create may not be listed without a justification: an
//     anonymous memory file is not a path Landlock mediates.
//
// Entries are sorted by syscall number. Policy fails on a profile Validate
// refuses.
func Policy(p *Profile) ([]Entry, error) {
	if err := Validate(p); err != nil {
		return nil, err
	}
	byName := map[string]*Entry{}
	add := func(e Entry) {
		e.NR = Syscalls[e.Syscall]
		byName[e.Syscall] = &e
	}
	for _, name := range Denied {
		add(Entry{Syscall: name, Verdict: Errno(EPERM)})
	}
	for _, name := range FixedENOSYS {
		add(Entry{Syscall: name, Verdict: Errno(ENOSYS)})
	}
	for _, r := range p.Allow {
		switch r.Syscall {
		case "clone":
			add(Entry{Syscall: r.Syscall, AnyOf: []Match{{{Arg: 0, Mask: CloneThreadOnly, Value: CloneThread, Low32: true}}}, Else: Errno(EPERM)})
		case "prctl":
			add(Entry{Syscall: r.Syscall, AnyOf: append(append([]Match{{{Arg: 0, Value: PRSetName}}}, stackedPrctl(p)...), coreSchedPrctl(p)...), Else: Errno(EPERM)})
		case "open", "openat":
			add(Entry{Syscall: r.Syscall, AnyOf: []Match{noCreate(flagsArg[r.Syscall])}, Else: Errno(EPERM)})
		case "write":
			alts := append(append([]Match{}, r.AnyOf...), Match{{Arg: 0, Value: ReportFD}})
			add(Entry{Syscall: r.Syscall, AnyOf: alts, Else: Errno(EPERM)})
		case "fcntl":
			if len(r.AnyOf) == 0 {
				add(Entry{Syscall: r.Syscall, Verdict: Allow})
				continue
			}
			alts := append(append([]Match{}, r.AnyOf...), Match{{Arg: 1, Value: FGetFD}})
			add(Entry{Syscall: r.Syscall, AnyOf: alts, Else: Errno(EPERM)})
		default:
			if len(r.AnyOf) == 0 {
				add(Entry{Syscall: r.Syscall, Verdict: Allow})
			} else {
				add(Entry{Syscall: r.Syscall, AnyOf: r.AnyOf, Else: Errno(EPERM)})
			}
		}
	}
	if p.StackedFilter != "" {
		if _, ok := byName["prctl"]; !ok {
			add(Entry{Syscall: "prctl", AnyOf: stackedPrctl(p), Else: Errno(EPERM)})
		}
		add(Entry{Syscall: "seccomp", AnyOf: []Match{{
			{Arg: 0, Value: SeccompSetModeFilter, Mask: 0xffffffff, Low32: true},
			{Arg: 1, Value: 0, Mask: 0xffffffff, Low32: true},
		}}, Else: Errno(EPERM)})
	}
	if _, ok := byName["write"]; !ok {
		add(Entry{Syscall: "write", AnyOf: []Match{{{Arg: 0, Value: ReportFD}}}, Else: Errno(EPERM)})
	}
	if _, ok := byName["fcntl"]; !ok {
		add(Entry{Syscall: "fcntl", AnyOf: []Match{{{Arg: 1, Value: FGetFD}}}, Else: Errno(EPERM)})
	}
	add(Entry{Syscall: "execveat", AnyOf: []Match{{
		{Arg: 0, Value: WorkloadFD, Mask: 0xffffffff, Low32: true},
		{Arg: 4, Value: ATEmptyPath, Mask: 0xffffffff, Low32: true},
	}}, Else: Errno(EPERM)})
	if _, ok := byName["exit_group"]; !ok {
		add(Entry{Syscall: "exit_group", Verdict: Allow})
	}
	out := make([]Entry, 0, len(byName))
	for _, e := range byName {
		out = append(out, *e)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].NR < out[j].NR })
	return out, nil
}

// coreSchedPrctl are the prctl alternatives of a profile with
// CoreScheduling (none otherwise): a cookie created for, or read from, the
// calling thread only (pid 0), or shared from another thread, each in
// thread scope; never a cookie pushed to another task (SHARE_TO) or a
// thread group or process group scope.
func coreSchedPrctl(p *Profile) []Match {
	if !p.CoreScheduling {
		return nil
	}
	return []Match{
		{{Arg: 0, Value: PRSchedCore}, {Arg: 1, Value: PRSchedCoreCreate}, {Arg: 2, Value: 0}, {Arg: 3, Value: PRSchedCoreScopeThread}},
		{{Arg: 0, Value: PRSchedCore}, {Arg: 1, Value: PRSchedCoreGet}, {Arg: 2, Value: 0}, {Arg: 3, Value: PRSchedCoreScopeThread}},
		{{Arg: 0, Value: PRSchedCore}, {Arg: 1, Value: PRSchedCoreShareFrom}, {Arg: 3, Value: PRSchedCoreScopeThread}},
	}
}

// stackedPrctl are the prctl alternatives of a profile with StackedFilter
// (none otherwise): what a workload stacking its own filters calls.
func stackedPrctl(p *Profile) []Match {
	if p.StackedFilter == "" {
		return nil
	}
	return []Match{
		{{Arg: 0, Value: PRGetName}},
		{{Arg: 0, Value: PRSetNoNewPrivs}, {Arg: 1, Value: 1}},
		{{Arg: 0, Value: PRGetNoNewPrivs}},
	}
}

// Matches reports whether args satisfy the comparison.
func (c Cmp) Matches(args [6]uint64) bool {
	mask := c.Mask
	if mask == 0 {
		mask = ^uint64(0)
	}
	a := args[c.Arg]
	if c.Low32 {
		return uint32(a)&uint32(mask) == uint32(c.Value) // #nosec G115 -- seccomp compares the low 32 bits by design
	}
	return a&mask == c.Value
}

// Evaluate is the reference meaning of a policy, independent of the BPF
// encoding: the verdict for one call. The tests compare the encoded program
// with it and with the golden table.
func Evaluate(entries []Entry, arch, nr uint32, args [6]uint64) Verdict {
	if arch != Arch || nr&X32Bit != 0 {
		return Kill
	}
	for _, e := range entries {
		if e.NR != nr {
			continue
		}
		if len(e.AnyOf) == 0 {
			return e.Verdict
		}
		for _, m := range e.AnyOf {
			ok := true
			for _, c := range m {
				if !c.Matches(args) {
					ok = false
					break
				}
			}
			if ok {
				return Allow
			}
		}
		return e.Else
	}
	return Errno(ENOSYS)
}

// ProbeNR is the syscall number a probe uses.
func ProbeNR(pr Probe) (uint32, error) {
	nr, ok := Syscalls[pr.Syscall]
	if !ok {
		return 0, fmt.Errorf("probe %s: unknown syscall %q", pr.Name, pr.Syscall)
	}
	return nr | pr.NRBits, nil
}

// ProbeArch is the architecture a probe uses.
func ProbeArch(pr Probe) uint32 {
	if pr.Arch != 0 {
		return pr.Arch
	}
	return Arch
}
