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

// SelftestPath is where a development host installs the selftest program.
const SelftestPath = "/usr/lib/virtrigaud/dev/vrtg-launcher-selftest"

// SelftestBuildDigest names the selftest program as a build-supplied
// digest.
const SelftestBuildDigest = "selftest"

// BuildArtefact is a development artefact whose SHA-256 the launcher build
// supplies as a C macro: the build either requires it (the selftest program,
// built together with the launcher) or compiles the profiles that run it
// with an empty digest set when it is absent (the static qemu-img, built
// separately), so their workload verification refuses every file.
type BuildArtefact struct {
	// Name is the name profiles give as Workload.BuildDigest.
	Name string
	// Macro is the C macro the build defines with the digest's bytes.
	Macro string
	// Required makes a launcher build without the macro fail.
	Required bool
}

// BuildArtefacts are the build-supplied digests.
var BuildArtefacts = []BuildArtefact{
	{Name: SelftestBuildDigest, Macro: "VRTG_SELFTEST_SHA256", Required: true},
	{Name: QemuImgBuildDigest, Macro: "VRTG_QEMU_IMG_SHA256"},
	{Name: CloudHypervisorBuildDigest, Macro: "VRTG_CLOUD_HYPERVISOR_SHA256"},
	{Name: CloudHypervisorFirmwareBuildDigest, Macro: "VRTG_CH_FIRMWARE_SHA256"},
}

// LookupBuildArtefact returns the build artefact called name.
func LookupBuildArtefact(name string) (BuildArtefact, bool) {
	for _, a := range BuildArtefacts {
		if a.Name == name {
			return a, true
		}
	}
	return BuildArtefact{}, false
}

// ExecFailPath is the test-only workload that passes verification but
// cannot be executed.
const ExecFailPath = "/usr/lib/virtrigaud/dev/vrtg-launcher-execfail"

// ExecFailContent is that workload's content: not an ELF file and no "#!"
// line, so the exec fails with ENOEXEC.
const ExecFailContent = "vrtg-launcher exec failure probe\n"

// ExecFailSHA256 is the SHA-256 of ExecFailContent.
const ExecFailSHA256 = "b58ee026329946ea4fb322ce086c52d83daee621bd15b602b7d61775c156c60b"

// Profile ids on the helper protocol.
const (
	// IDSelftest is the selftest profile.
	IDSelftest uint16 = 1
	// idTestBase numbers the test-only profiles.
	idTestBase uint16 = 0xf000
)

// minus1 is -1 as a syscall argument.
const minus1 = ^uint64(0)

// atFDCWD is AT_FDCWD as a syscall argument.
const atFDCWD = uint64(0xffffffffffffff9c)

// eqArg is a full 64-bit equality.
func eqArg(arg uint8, v uint64) Match { return Match{{Arg: arg, Value: v}} }

// selftestAllow is the selftest program's allow-list: what it needs to
// observe itself and to make its probes, plus the C library's start-up
// (set_tid_address, arch_prctl(ARCH_SET_FS)).
func selftestAllow() []Rule {
	return []Rule{
		{Syscall: "read"},
		{Syscall: "write", AnyOf: []Match{eqArg(0, 1)}},
		{Syscall: "openat"},
		{Syscall: "close"},
		{Syscall: "fcntl", AnyOf: []Match{eqArg(1, FGetFD), eqArg(1, FGetFL)}},
		{Syscall: "rt_sigaction"},
		{Syscall: "rt_sigprocmask"},
		{Syscall: "getsid"},
		{Syscall: "getpid"},
		{Syscall: "getuid"},
		{Syscall: "getresuid"},
		{Syscall: "getresgid"},
		{Syscall: "getgroups"},
		{Syscall: "capget"},
		{Syscall: "prlimit64"},
		{Syscall: "ioctl", AnyOf: []Match{{{Arg: 1, Value: TIOCGWINSZ, Mask: 0xffffffff, Low32: true}}}},
		{Syscall: "clone"},
		{Syscall: "prctl"},
		{Syscall: "arch_prctl", AnyOf: []Match{eqArg(0, ArchSetFS)}},
		{Syscall: "set_tid_address"},
		{Syscall: "exit"},
		{Syscall: "exit_group"},
	}
}

// pr builds a probe.
func pr(name, sys string, want Verdict, run string, args ...uint64) Probe {
	p := Probe{Name: name, Syscall: sys, Want: want, Run: run}
	copy(p.Args[:], args)
	return p
}

// denied builds a probe of a call the filter fails with errno e.
func denied(name, sys string, e uint16, args ...uint64) Probe {
	return pr(name, sys, Errno(e), ErrnoName(e), args...)
}

// selftestProbes is the golden table of the selftest allow-list. Every
// argument is an integer (pointers are 0), so a call the filter lets through
// fails harmlessly in the kernel (EBADF, EFAULT, EINVAL, ENOTTY) or does
// nothing; Run is that kernel result.
func selftestProbes() []Probe {
	ps := []Probe{
		pr("read-badfd", "read", Allow, "EBADF", minus1),
		pr("write-stdout", "write", Allow, "ok", 1, 0, 0),
		pr("write-report-fd", "write", Allow, "EBADF", ReportFD, 0, 0),
		denied("write-stderr", "write", EPERM, 2, 0, 0),
		denied("write-profile-fd", "write", EPERM, 3, 0, 0),
		denied("write-report-fd-high-word", "write", EPERM, 1<<32|ReportFD, 0, 0),
		pr("openat-read", "openat", Allow, "EFAULT", atFDCWD, 0, 0),
		denied("openat-creat", "openat", EPERM, atFDCWD, 0, OCreat),
		denied("openat-tmpfile", "openat", EPERM, atFDCWD, 0, OTmpfileBit|0x10000),
		pr("openat-flags-high-word", "openat", Allow, "EFAULT", atFDCWD, 0, 1<<32),
		denied("openat2", "openat2", ENOSYS, atFDCWD, 0, 0, 0),
		denied("open-unlisted", "open", ENOSYS, 0, OCreat),
		pr("close-badfd", "close", Allow, "EBADF", minus1),
		pr("fcntl-getfd", "fcntl", Allow, "EBADF", minus1, FGetFD),
		pr("fcntl-getfl", "fcntl", Allow, "EBADF", minus1, FGetFL),
		denied("fcntl-dupfd", "fcntl", EPERM, minus1, 0),
		denied("fcntl-setfd", "fcntl", EPERM, minus1, 2),
		pr("ioctl-tiocgwinsz", "ioctl", Allow, "ENOTTY", 1, TIOCGWINSZ),
		pr("ioctl-tiocgwinsz-high-padding", "ioctl", Allow, "ENOTTY", 1, 0xffffffff00000000|TIOCGWINSZ),
		denied("ioctl-fionread", "ioctl", EPERM, 1, 0x541b),
		denied("ioctl-fionread-padding-of-allowed-low", "ioctl", EPERM, 1, 0x5413_0000_541b),
		denied("clone-no-thread", "clone", EPERM, 0x800),
		denied("clone-thread-in-high-word", "clone", EPERM, CloneThread<<32|0x800),
		pr("clone-thread", "clone", Allow, "EINVAL", CloneThread|0x800),
		denied("clone-thread-newnet", "clone", EPERM, CloneThread|0x800|0x40000000),
		denied("clone-thread-newns", "clone", EPERM, CloneThread|0x800|0x00020000),
		denied("clone-thread-pidfd", "clone", EPERM, CloneThread|0x800|ClonePidfd),
		denied("clone3", "clone3", ENOSYS, 0, 0),
		denied("execve", "execve", EPERM, 0, 0, 0),
		// The path argument is the unmapped address 1, so the call faults copying
		// the path (EFAULT) before any kernel looks at the descriptor.
		pr("execveat-workload-fd", "execveat", Allow, "EFAULT", WorkloadFD, 1, 0, 0, ATEmptyPath),
		pr("execveat-workload-fd-high-words", "execveat", Allow, "EFAULT", 1<<32|WorkloadFD, 1, 0, 0, 1<<32|ATEmptyPath),
		denied("execveat-other-fd", "execveat", EPERM, minus1, 0, 0, 0, ATEmptyPath),
		denied("execveat-no-empty-path", "execveat", EPERM, WorkloadFD, 0, 0, 0, 0),
		denied("memfd-create-unlisted", "memfd_create", ENOSYS, 0, 0),
		pr("prctl-set-name", "prctl", Allow, "EFAULT", PRSetName, 0),
		denied("prctl-get-dumpable", "prctl", EPERM, 3),
		pr("arch-prctl-set-fs", "arch_prctl", Allow, "", ArchSetFS, 0),
		denied("arch-prctl-get-fs", "arch_prctl", EPERM, 0x1003, 0),
		pr("getuid", "getuid", Allow, "ok"),
		pr("getpid", "getpid", Allow, "ok"),
		pr("getsid", "getsid", Allow, "ok", 0),
		pr("getgroups", "getgroups", Allow, "ok", 0, 0),
		pr("getresuid", "getresuid", Allow, "EFAULT", 0, 0, 0),
		pr("capget", "capget", Allow, "EFAULT", 0, 0),
		pr("prlimit64-bad-resource", "prlimit64", Allow, "EINVAL", 0, 0xffff, 0, 0),
		pr("rt-sigprocmask-query", "rt_sigprocmask", Allow, "ok", 0, 0, 0, 8),
		pr("set-tid-address", "set_tid_address", Allow, ""),
		pr("exit", "exit", Allow, ""),
		pr("exit-group", "exit_group", Allow, ""),
		denied("uname-unlisted", "uname", ENOSYS, 0),
		denied("getcwd-unlisted", "getcwd", ENOSYS, 0, 0),
		denied("getrandom-unlisted", "getrandom", ENOSYS, 0, 0, 0),
		{Name: "wrong-arch-i386", Syscall: "getuid", Arch: 0x40000003, Want: Kill},
		{Name: "wrong-arch-aarch64", Syscall: "getuid", Arch: 0xc00000b7, Want: Kill},
		{Name: "x32-bit", Syscall: "getuid", NRBits: X32Bit, Want: Kill},
		{Name: "x32-bit-denied-call", Syscall: "socket", NRBits: X32Bit, Want: Kill},
	}
	for _, name := range Denied {
		if name == "prctl" || name == "execve" {
			continue
		}
		ps = append(ps, denied("denied-"+name, name, EPERM, minus1, 0, 0, 0, 0, 0))
	}
	return ps
}

// selftestSlots are the selftest program's typed parameters.
func selftestSlots() []Slot {
	return []Slot{
		{Name: "mode", Type: SlotEnum, Values: []string{"all", "report"}},
		{Name: "fsize", Type: SlotDecimal, Min: 4096, Max: 1 << 40},
	}
}

// selftestRlimits are the selftest program's limits.
func selftestRlimits() []Rlimit {
	return []Rlimit{
		{Resource: RlimitCPU, Value: 30},
		{Resource: RlimitFSIZE, Slot: "fsize"},
		{Resource: RlimitCORE, Value: 0},
		{Resource: RlimitNPROC, Value: 64},
		{Resource: RlimitNOFILE, Value: 64},
		{Resource: RlimitMEMLOCK, Value: 0},
		{Resource: RlimitAS, Value: 256 << 20},
	}
}

// selftest builds a selftest-shaped profile with the given fds.
func selftest(name string, id uint16, testOnly bool, path string, fds []FD) Profile {
	p := Profile{
		Name: name, Version: 1, ID: id, Dev: true, TestOnly: testOnly,
		Workload:  Workload{Path: path, BuildDigest: SelftestBuildDigest},
		UIDSource: UIDHelperSlot,
		FDs:       fds,
		Slots:     selftestSlots(),
		Argv: []Arg{
			{Literal: "vrtg-launcher-selftest"},
			{Literal: "--fsize=", Slot: "fsize"},
			{Slot: "mode"},
		},
		Rlimits: selftestRlimits(),
		Landlock: Landlock{
			OptOut: "the development probe also runs on hosts without Landlock, and reports the ABI it got",
			Paths:  []PathRule{{Path: "/proc/self", Rights: RightReadFile | RightReadDir}},
		},
		Allow:  selftestAllow(),
		Probes: selftestProbes(),
	}
	return p
}

// readFD and rwFD are the regular-file fd shapes of a converter (source
// read-only, output read-write) with their Landlock rights.
var (
	readFD = FD{Kind: FDRegular, Access: AccessRead, Landlock: RightReadFile}
	rwFD   = FD{Kind: FDRegular, Access: AccessReadWrite, Landlock: RightReadFile | RightWriteFile | RightTruncate}
	pipeW  = FD{Kind: FDPipe, Access: AccessWrite}
)

// All returns every profile: the development selftest profile, the
// qemu-img profiles, the cloud-hypervisor profile, and the profiles only
// the unprivileged test build of the launcher carries (the fd plans for 0,
// 1 and 3 descriptors, a workload whose exec fails, the qemu-img copies and
// the cloud-hypervisor copy for the unprivileged tests).
func All() []Profile {
	execFail := selftest("execfail", idTestBase+4, true, ExecFailPath, nil)
	execFail.Workload = Workload{Path: ExecFailPath, Digests: []string{ExecFailSHA256}}
	out := []Profile{selftest("selftest", IDSelftest, false, SelftestPath, []FD{readFD, rwFD})}
	out = append(out, qemuImgProfiles()...)
	out = append(out, cloudHypervisorProfile())
	out = append(append(out,
		selftest("fdplan-0", idTestBase+0, true, SelftestPath, nil),
		selftest("fdplan-1", idTestBase+1, true, SelftestPath, []FD{readFD}),
		selftest("fdplan-3", idTestBase+3, true, SelftestPath, []FD{readFD, rwFD, pipeW}),
		execFail,
	), qemuImgTestProfiles()...)
	return append(out, cloudHypervisorTestProfile())
}
