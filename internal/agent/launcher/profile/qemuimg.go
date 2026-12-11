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

// QemuImgVersion is the version of the static qemu-img the profiles run
// (hack/qemu-img-static.sh builds it).
const QemuImgVersion = "10.1.0"

// QemuImgPath is where a host installs that qemu-img (mode 0711).
const QemuImgPath = "/usr/lib/virtrigaud/runtimes/qemu-img/" + QemuImgVersion + "/qemu-img"

// QemuImgBuildDigest names the static qemu-img as a build-supplied digest:
// the launcher build takes it from the artefact's manifest. A launcher built
// without the artefact compiles the qemu-img profiles with no digest at all,
// so its workload verification refuses every file.
const QemuImgBuildDigest = "qemu-img"

// Profile ids on the helper protocol of the qemu-img profiles.
const (
	// IDQemuImgInfo is the qemu-img-info profile.
	IDQemuImgInfo uint16 = 2
	// IDQemuImgConvert is the qemu-img-convert profile.
	IDQemuImgConvert uint16 = 3
)

// QemuImgSourceFormats are the source formats the profiles accept: the
// format is named by the image options (driver=), never probed.
var QemuImgSourceFormats = []string{"qcow2"}

// MaxQemuImgOutputBytes bounds the convert profile's output size slot,
// which is also its RLIMIT_FSIZE.
const MaxQemuImgOutputBytes uint64 = 1 << 44

// The image option strings. The source and target are the passed
// descriptors, reopened by qemu-img through /proc/self/fd/N (the reopen the
// slot uid's ACL entry and the Landlock rules keyed on the descriptors
// allow); locking is off because the agent owns the files' exclusivity, and
// the source driver comes last so that the typed format slot completes it.
// The convert source also disables the backing chain ("backing=", an empty
// reference: qemu 10.1 accepts it with a deprecation warning, and a qemu that
// no longer does refuses the option, so it fails closed); info opens no
// backing file and refuses that option. An external data file cannot be
// disabled by an option (qemu refuses the option on an image without one), so
// the runner refuses such a source from its header before anything runs.
const (
	qemuImgSourceOpts        = "file.driver=file,file.filename=/proc/self/fd/3,file.locking=off,driver="
	qemuImgConvertSourceOpts = "file.driver=file,file.filename=/proc/self/fd/3,file.locking=off,backing=,driver="
	qemuImgTargetOpts        = "driver=raw,file.driver=file,file.filename=/proc/self/fd/4,file.locking=off"
)

// ioctl requests and other argument values the qemu-img allow-list names.
const (
	// FSIOCFSGetXattr is FS_IOC_FSGETXATTR (qemu's file driver reads a
	// file's extent size hint).
	FSIOCFSGetXattr uint64 = 0x801c581f
	// FSetFD is F_SETFD.
	FSetFD uint64 = 2
	// FSetFL is F_SETFL.
	FSetFL uint64 = 4
	// ProtExec is PROT_EXEC.
	ProtExec uint64 = 4
	// SigUSR2 is SIGUSR2 (the coroutine switch of a musl build).
	SigUSR2 uint64 = 12
	// FallocPunchHoleKeepSize is FALLOC_FL_PUNCH_HOLE|FALLOC_FL_KEEP_SIZE,
	// the only fallocate mode allowed: it frees blocks inside the file and
	// never allocates or changes the size (FALLOC_FL_KEEP_SIZE alone would
	// allocate past the end of the file, beyond RLIMIT_FSIZE).
	FallocPunchHoleKeepSize uint64 = 0x03
	// qemuImgFDMask covers every descriptor below the profile's
	// RLIMIT_NOFILE (32).
	qemuImgFDMask = ^uint64(31)
)

// qemuImgOutputFD is the convert output's shape: a regular file opened
// O_RDWR, Landlock read and write but not TRUNCATE (qemu never truncates the
// pre-sized output).
var qemuImgOutputFD = FD{Kind: FDRegular, Access: AccessReadWrite, Landlock: RightReadFile | RightWriteFile}

// qemuImgNOFILE is the profiles' RLIMIT_NOFILE; qemuImgFDMask depends on it.
const qemuImgNOFILE = 32

// qemuImgAllow is the qemu-img allow-list, from a syscall trace of the
// static build running info and convert on passed descriptors (strace -f,
// as a normal user), with these choices:
//   - write on any descriptor below RLIMIT_NOFILE: qemu signals its event
//     notifiers by writing an eventfd whose number is not fixed; writev
//     (the C library's stdio) only on stdout and stderr;
//   - mmap and mprotect never with PROT_EXEC: the program is static, so the
//     kernel maps all its code at exec and nothing needs executable memory;
//   - tkill only with SIGUSR2, the coroutine switch of a musl build (which
//     has no makecontext);
//   - ioctl only TIOCGWINSZ (stdio) and FS_IOC_FSGETXATTR (the file
//     driver's alignment probe), both reads;
//   - fcntl only F_GETFD, F_SETFD, F_GETFL and F_SETFL;
//   - open and openat without O_CREAT, O_TMPFILE, O_TRUNC and O_PATH (the
//     policy's own rule) for the /proc/self/fd/N reopen; Landlock grants
//     only the passed files, and the output's rule has no TRUNCATE right;
//   - prctl is not listed: qemu's PR_SET_TIMERSLACK fails with EPERM, which
//     it ignores; readlink of /proc/self/exe and epoll_create1 are not
//     listed either: qemu falls back when they fail (ENOSYS);
//   - fallocate only with FALLOC_FL_PUNCH_HOLE|FALLOC_FL_KEEP_SIZE (qemu
//     punches holes for zero runs): no mode that allocates or changes the
//     file's size, which could fill the store past RLIMIT_FSIZE;
//   - the reads and writes of the vectored and positional families and the
//     flushes are allowed on any descriptor: Landlock, the descriptors'
//     access modes and the slot uid bound what they reach.
func qemuImgAllow() []Rule {
	low32 := func(arg uint8, v uint64) Match { return Match{{Arg: arg, Value: v, Mask: 0xffffffff, Low32: true}} }
	noExec := func(arg uint8) []Match { return []Match{{{Arg: arg, Mask: ProtExec, Value: 0, Low32: true}}} }
	return []Rule{
		{Syscall: "read"},
		{Syscall: "readv"},
		{Syscall: "pread64"},
		{Syscall: "preadv"},
		{Syscall: "preadv2"},
		{Syscall: "write", AnyOf: []Match{{{Arg: 0, Mask: qemuImgFDMask, Value: 0}}}},
		{Syscall: "writev", AnyOf: []Match{eqArg(0, 1), eqArg(0, 2)}},
		{Syscall: "pwrite64"},
		{Syscall: "pwritev"},
		{Syscall: "pwritev2"},
		{Syscall: "lseek"},
		{Syscall: "fstat"},
		{Syscall: "open"},
		{Syscall: "openat"},
		{Syscall: "close"},
		{Syscall: "fcntl", AnyOf: []Match{eqArg(1, FGetFD), eqArg(1, FSetFD), eqArg(1, FGetFL), eqArg(1, FSetFL)}},
		{Syscall: "ioctl", AnyOf: []Match{low32(1, TIOCGWINSZ), low32(1, FSIOCFSGetXattr)}},
		{Syscall: "fallocate", AnyOf: []Match{low32(1, FallocPunchHoleKeepSize)}},
		{Syscall: "fsync"},
		{Syscall: "fdatasync"},
		{Syscall: "mmap", AnyOf: noExec(2)},
		{Syscall: "mprotect", AnyOf: noExec(2)},
		{Syscall: "munmap"},
		{Syscall: "mremap"},
		{Syscall: "madvise"},
		{Syscall: "brk"},
		{Syscall: "futex"},
		{Syscall: "clone"},
		{Syscall: "set_tid_address"},
		{Syscall: "arch_prctl", AnyOf: []Match{eqArg(0, ArchSetFS)}},
		{Syscall: "rt_sigaction"},
		{Syscall: "rt_sigprocmask"},
		{Syscall: "rt_sigreturn"},
		{Syscall: "rt_sigsuspend"},
		{Syscall: "sigaltstack"},
		{Syscall: "tkill", AnyOf: []Match{eqArg(1, SigUSR2)}},
		{Syscall: "signalfd4"},
		{Syscall: "eventfd2"},
		{Syscall: "ppoll"},
		{Syscall: "nanosleep"},
		{Syscall: "getrandom"},
		{Syscall: "exit"},
		{Syscall: "exit_group"},
	}
}

// qemuImgProbes is the golden table of the qemu-img allow-list: verdicts
// only (the selftest program does not run these profiles' calls).
func qemuImgProbes() []Probe {
	v := func(name, sys string, want Verdict, args ...uint64) Probe {
		p := Probe{Name: name, Syscall: sys, Want: want}
		if want.Kind == ActErrno {
			p.Run = ErrnoName(want.Errno)
		}
		copy(p.Args[:], args)
		return p
	}
	deny := func(name, sys string, args ...uint64) Probe { return v(name, sys, Errno(EPERM), args...) }
	ps := []Probe{
		v("pread64", "pread64", Allow, 3, 0, 512, 0),
		v("pwrite64", "pwrite64", Allow, 4, 0, 512, 0),
		v("preadv", "preadv", Allow, 3, 0, 1, 0),
		v("pwritev2", "pwritev2", Allow, 4, 0, 1, 0, 0, 0),
		v("write-eventfd", "write", Allow, 9, 0, 8),
		v("write-report-fd", "write", Allow, ReportFD, 0, 0),
		deny("write-beyond-nofile", "write", qemuImgNOFILE, 0, 0),
		deny("write-high-word", "write", 1<<32|9, 0, 0),
		v("writev-stdout", "writev", Allow, 1, 0, 1),
		v("writev-stderr", "writev", Allow, 2, 0, 1),
		deny("writev-output", "writev", 4, 0, 1),
		v("open-reopen-read", "open", Allow, 0, 0),
		v("open-reopen-rdwr", "open", Allow, 0, 2),
		deny("open-creat", "open", 0, OCreat|2),
		deny("open-tmpfile", "open", 0, OTmpfileBit|0x10000|2),
		deny("open-trunc", "open", 0, OTrunc|2),
		deny("open-path", "open", 0, OPath),
		deny("openat-trunc", "openat", atFDCWD, 0, OTrunc|2),
		deny("openat-path", "openat", atFDCWD, 0, OPath|0x10000),
		v("openat-reopen", "openat", Allow, atFDCWD, 0, 2),
		deny("openat-creat", "openat", atFDCWD, 0, OCreat),
		v("openat2", "openat2", Errno(ENOSYS), atFDCWD, 0, 0, 0),
		deny("creat", "creat", 0, 0o600),
		deny("unlink", "unlink", 0),
		deny("rename", "rename", 0, 0),
		deny("mkdirat", "mkdirat", atFDCWD, 0, 0o700),
		deny("linkat", "linkat", atFDCWD, 0, atFDCWD, 0, 0),
		v("fcntl-getfl", "fcntl", Allow, 4, FGetFL),
		v("fcntl-setfl", "fcntl", Allow, 4, FSetFL, 0x800),
		v("fcntl-setfd", "fcntl", Allow, 4, FSetFD, 1),
		deny("fcntl-dupfd", "fcntl", 4, 0, 10),
		deny("fcntl-setlk", "fcntl", 4, 6, 0),
		v("ioctl-tiocgwinsz", "ioctl", Allow, 1, TIOCGWINSZ),
		v("ioctl-fsgetxattr", "ioctl", Allow, 3, FSIOCFSGetXattr),
		v("ioctl-fsgetxattr-high-padding", "ioctl", Allow, 3, 0xffffffff00000000|FSIOCFSGetXattr),
		deny("ioctl-fssetxattr", "ioctl", 3, 0x401c5820),
		deny("ioctl-ficlone", "ioctl", 4, 0x40049409),
		v("fallocate-punch-hole", "fallocate", Allow, 4, FallocPunchHoleKeepSize, 0, 4096),
		v("fallocate-punch-hole-high-padding", "fallocate", Allow, 4, 0xffffffff00000000|FallocPunchHoleKeepSize, 0, 4096),
		deny("fallocate-allocate", "fallocate", 4, 0, 0, 4096),
		deny("fallocate-keep-size", "fallocate", 4, 0x01, 1<<40, 4096),
		deny("fallocate-zero-range", "fallocate", 4, 0x10, 0, 4096),
		deny("fallocate-zero-range-keep-size", "fallocate", 4, 0x11, 0, 4096),
		deny("fallocate-collapse-range", "fallocate", 4, 0x08, 0, 4096),
		deny("fallocate-insert-range", "fallocate", 4, 0x20, 0, 4096),
		deny("fallocate-unshare-range", "fallocate", 4, 0x41, 0, 4096),
		deny("fallocate-punch-hole-without-keep-size", "fallocate", 4, 0x02, 0, 4096),
		v("mmap-rw", "mmap", Allow, 0, 4096, 3, 0x22, minus1, 0),
		deny("mmap-exec", "mmap", 0, 4096, 5, 0x22, minus1, 0),
		v("mprotect-none", "mprotect", Allow, 0, 4096, 0),
		deny("mprotect-exec", "mprotect", 0, 4096, 4),
		v("clone-thread", "clone", Allow, CloneThread|0x3d0f00),
		deny("clone-process", "clone", 0x11),
		deny("clone-thread-newuser", "clone", CloneThread|0x3d0f00|0x10000000),
		deny("clone-thread-newcgroup", "clone", CloneThread|0x3d0f00|0x02000000),
		deny("clone-thread-pidfd", "clone", CloneThread|0x3d0f00|ClonePidfd),
		v("clone3", "clone3", Errno(ENOSYS), 0, 0),
		v("tkill-sigusr2", "tkill", Allow, 1, SigUSR2),
		deny("tkill-sigkill", "tkill", 1, 9),
		v("signalfd4", "signalfd4", Allow, minus1, 0, 8, 0),
		v("eventfd2", "eventfd2", Allow, 0, 0x80800),
		v("ppoll", "ppoll", Allow, 0, 0, 0, 0, 8),
		deny("prctl-timerslack", "prctl", 29, 1),
		deny("prctl-set-name-unlisted", "prctl", PRSetName, 0),
		deny("execve", "execve", 0, 0, 0),
		v("execveat-workload-fd", "execveat", Allow, WorkloadFD, 0, 0, 0, ATEmptyPath),
		deny("execveat-other-fd", "execveat", 3, 0, 0, 0, ATEmptyPath),
		v("readlink-unlisted", "readlink", Errno(ENOSYS), 0, 0, 0),
		v("epoll-create1-unlisted", "epoll_create1", Errno(ENOSYS), 0x80000),
		v("ftruncate-unlisted", "ftruncate", Errno(ENOSYS), 4, 0),
		v("memfd-create-unlisted", "memfd_create", Errno(ENOSYS), 0, 0),
		v("getrandom", "getrandom", Allow, 0, 0, 0),
		{Name: "wrong-arch-i386", Syscall: "read", Arch: 0x40000003, Want: Kill},
		{Name: "x32-bit", Syscall: "read", NRBits: X32Bit, Want: Kill},
	}
	for _, name := range Denied {
		if name == "prctl" || name == "execve" {
			continue
		}
		ps = append(ps, deny("denied-"+name, name, minus1, 0, 0, 0, 0, 0))
	}
	return ps
}

// qemuImgRlimits are the qemu-img limits: fsize is the output's size cap for
// convert, and zero for info, which writes no file.
func qemuImgRlimits(fsize Rlimit) []Rlimit {
	return []Rlimit{
		{Resource: RlimitCPU, Value: 3600},
		fsize,
		{Resource: RlimitCORE, Value: 0},
		{Resource: RlimitNPROC, Value: 64},
		{Resource: RlimitNOFILE, Value: qemuImgNOFILE},
		{Resource: RlimitMEMLOCK, Value: 0},
		{Resource: RlimitAS, Value: 2 << 30},
	}
}

// qemuImgFormatSlot is the source format, completing the source image
// options.
func qemuImgFormatSlot() Slot {
	return Slot{Name: "format", Type: SlotEnum, Values: append([]string(nil), QemuImgSourceFormats...)}
}

// qemuImg builds one qemu-img profile.
func qemuImg(name string, id uint16, fds []FD, slots []Slot, argv []Arg, fsize Rlimit) Profile {
	return Profile{
		Name: name, Version: 1, ID: id, Dev: true,
		Workload:  Workload{Path: QemuImgPath, BuildDigest: QemuImgBuildDigest},
		UIDSource: UIDHelperSlot,
		FDs:       fds,
		Slots:     slots,
		Argv:      argv,
		Rlimits:   qemuImgRlimits(fsize),
		Landlock:  Landlock{Required: true},
		Allow:     qemuImgAllow(),
		Probes:    qemuImgProbes(),
	}
}

// qemuImgProfiles are the qemu-img profiles:
//
//	qemu-img-info: info --output=json --image-opts <source opts>,driver=<format>
//	qemu-img-convert: convert -S 4k -n --image-opts <source opts>,driver=<format>
//	                  --target-image-opts driver=raw,...,file.filename=/proc/self/fd/4,...
//
// fd 3 is the source, read-only (Landlock READ_FILE); fd 4, convert only, is
// the output, read-write (READ_FILE and WRITE_FILE, no TRUNCATE): qemu's raw
// driver reopens a writable image O_RDWR. The output is pre-sized by the
// agent (-n: qemu creates nothing and truncates nothing), so the output size
// slot is only the RLIMIT_FSIZE that keeps a malicious image from growing
// it; the runner also checks the output's size is unchanged afterwards.
func qemuImgProfiles() []Profile {
	src := Arg{Literal: qemuImgSourceOpts, Slot: "format"}
	convSrc := Arg{Literal: qemuImgConvertSourceOpts, Slot: "format"}
	info := qemuImg("qemu-img-info", IDQemuImgInfo, []FD{readFD}, []Slot{qemuImgFormatSlot()},
		[]Arg{{Literal: "qemu-img"}, {Literal: "info"}, {Literal: "--output=json"}, {Literal: "--image-opts"}, src},
		Rlimit{Resource: RlimitFSIZE, Value: 0})
	convert := qemuImg("qemu-img-convert", IDQemuImgConvert, []FD{readFD, qemuImgOutputFD},
		[]Slot{qemuImgFormatSlot(), {Name: "size", Type: SlotDecimal, Min: 1, Max: MaxQemuImgOutputBytes}},
		[]Arg{{Literal: "qemu-img"}, {Literal: "convert"}, {Literal: "-S"}, {Literal: "4k"}, {Literal: "-n"},
			{Literal: "--image-opts"}, convSrc, {Literal: "--target-image-opts"}, {Literal: qemuImgTargetOpts}},
		Rlimit{Resource: RlimitFSIZE, Slot: "size"})
	return []Profile{info, convert}
}

// QemuImgTestSuffix ends the names of the test-only copies of the qemu-img
// profiles.
const QemuImgTestSuffix = "-t"

// qemuImgTestNPROCSlot is the test copies' decimal slot that sets their
// RLIMIT_NPROC.
const qemuImgTestNPROCSlot = "nproc"

// qemuImgTestProfiles are test-only copies of the qemu-img profiles for the
// unprivileged real-kernel tests, which run the workload as the developer's
// own uid: RLIMIT_NPROC counts every process of a uid, so the profiles' 64
// (sized for a slot uid that runs nothing else) would fail qemu's thread
// creation there, and an unprivileged launch cannot raise the limit past the
// uid's hard limit either. The copies take RLIMIT_NPROC as a slot the test
// sets to its own hard limit. Everything else, the filter included, is the
// profile's own; the tests check that the filter is the same program.
func qemuImgTestProfiles() []Profile {
	out := qemuImgProfiles()
	for i := range out {
		out[i].Name += QemuImgTestSuffix
		out[i].ID = idTestBase + 5 + uint16(i) // #nosec G115 -- two profiles
		out[i].TestOnly = true
		out[i].Slots = append(out[i].Slots, Slot{Name: qemuImgTestNPROCSlot, Type: SlotDecimal, Min: 1, Max: 1 << 32})
		for j := range out[i].Rlimits {
			if out[i].Rlimits[j].Resource == RlimitNPROC {
				out[i].Rlimits[j] = Rlimit{Resource: RlimitNPROC, Slot: qemuImgTestNPROCSlot}
			}
		}
	}
	return out
}
