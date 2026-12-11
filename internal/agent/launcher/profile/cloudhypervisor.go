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

// The cloud-hypervisor profile runs the VMM of one VM: the static Cloud
// Hypervisor v54.0 release binary, as the VM's own uid, with the kvm group
// as its only supplementary group, no capability and no new privileges, in
// the VM's leaf. The VM is configured through the VMM's HTTP API (vm.create
// then vm.boot), never on its command line, which carries only the API
// socket:
//
//	cloud-hypervisor --api-socket fd=3
//
// Descriptors, as the workload sees them:
//
//	0  /dev/null
//	1  the serial console's output: the write end of a pipe the agent
//	   drains (the VM's serial port in Tty mode writes to standard output;
//	   the helper refuses a file)
//	2  the VMM's log: the write end of another pipe the agent drains
//	3  the API socket: a listening AF_UNIX stream socket the agent made and
//	   bound in its own directory; the VMM accepts on it and never creates,
//	   binds or removes a socket path, so the agent's own uid reaches it
//	   through the socket's own permissions, not the VMM's
//	4  the VM's binding directory, opened read-only: the root disk, the
//	   data disks and the seed lie in it and the VMM opens them by the paths
//	   vm.create names (Landlock read and write of existing files beneath
//	   it; the files' access ACL entries for the VM uid decide which may be
//	   written)
//	5  the firmware (an asset): opened by the launcher from its compiled
//	   path and checked against the pinned digest, never supplied by the
//	   agent. The VMM does not read this descriptor: vm.create names the
//	   same compiled path and the VMM opens it again. The Landlock rule is
//	   keyed on the verified file (its inode), so that open succeeds only
//	   while the path still names the verified file, and no other firmware
//	   can be read; the file and its parents are root's, so only root can
//	   change it in place
//
// The VMM also opens /dev/kvm read-write and /dev/urandom read-only (the
// entropy device) by path: those are its only Landlock path rules. The two
// typed parameters (the vCPU count and the memory size in MiB, which the
// agent repeats in vm.create) size the VMM's limits only.
//
// The block devices use synchronous I/O: the filter denies io_uring and
// asynchronous I/O, whose probes fail and fall back. The VMM's own seccomp
// filters stay on (its default): they stack beneath the launcher's and can
// only narrow it, per thread.

// CloudHypervisorVersion is the Cloud Hypervisor release the profile runs.
const CloudHypervisorVersion = "54.0"

// CloudHypervisorPath is where a host installs the static release binary
// (mode 0711).
const CloudHypervisorPath = "/usr/lib/virtrigaud/runtimes/cloud-hypervisor/" + CloudHypervisorVersion + "/cloud-hypervisor"

// CloudHypervisorFirmwareVersion names the firmware build the profile
// boots (an EDK II CloudHv CLOUDHV.fd).
const CloudHypervisorFirmwareVersion = "ch-13b4963ec4"

// CloudHypervisorFirmwarePath is where a host installs the firmware (root
// owned, mode 0644).
const CloudHypervisorFirmwarePath = "/usr/lib/virtrigaud/runtimes/cloud-hypervisor/firmware/" + CloudHypervisorFirmwareVersion + "/CLOUDHV.fd"

// The upstream release digests the artefact check pins: the build-supplied
// digests the launcher compiles come from manifests that check refused to
// write for any other file.
const (
	// CloudHypervisorReleaseSHA256 is the SHA-256 of the static
	// cloud-hypervisor v54.0 x86_64 release binary.
	CloudHypervisorReleaseSHA256 = "4f4f98a3d661a40f3e5272627cc895a1b2e525f2f6bedf5f895f9cd21ba5c65b"
	// CloudHypervisorFirmwareSHA256 is the SHA-256 of the pinned CLOUDHV.fd.
	CloudHypervisorFirmwareSHA256 = "f46ebc32e6b32fb58b83e10e9bf89df5ea7f103b4f8fc3999b6557b513d62b4e"
)

// The build-supplied digests of the profile: a launcher built without them
// compiles the profile with empty digest sets, and refuses every file.
const (
	// CloudHypervisorBuildDigest names the static cloud-hypervisor.
	CloudHypervisorBuildDigest = "cloud-hypervisor"
	// CloudHypervisorFirmwareBuildDigest names the firmware.
	CloudHypervisorFirmwareBuildDigest = "cloud-hypervisor-firmware"
)

// IDCloudHypervisor is the profile's id on the helper protocol.
const IDCloudHypervisor uint16 = 4

// Bounds of the profile's slots and limits.
const (
	// MaxVCPUs bounds the vCPU slot.
	MaxVCPUs = 64
	// MinMemoryMiB and MaxMemoryMiB bound the memory slot.
	MinMemoryMiB = 128
	MaxMemoryMiB = 1 << 20
	// CloudHypervisorNOFILE is RLIMIT_NOFILE: vCPU fds, one ioeventfd and
	// one irqfd per virtqueue, epoll and timer fds, the disks.
	CloudHypervisorNOFILE = 1024
	// CloudHypervisorASOverhead is added to the guest memory for
	// RLIMIT_AS: the binary, thread stacks, the vCPU run areas, heap. The
	// leaf's memory.max bounds what is resident; this bounds the mappings.
	CloudHypervisorASOverhead = 4 << 30
	// CloudHypervisorNPROCOverhead is added to the vCPU count for
	// RLIMIT_NPROC (the uid is the VM's alone): the VMM, API, signal,
	// device and vCPU threads.
	CloudHypervisorNPROCOverhead = 64
	// MaxCloudHypervisorFileBytes is RLIMIT_FSIZE: a write past it fails,
	// so it bounds the largest disk offset the VMM may write.
	MaxCloudHypervisorFileBytes = 1 << 44
)

// The profile's descriptor and asset numbers.
const (
	// CloudHypervisorAPIFD is the API socket.
	CloudHypervisorAPIFD = 3
	// CloudHypervisorBindingDirFD is the VM's binding directory.
	CloudHypervisorBindingDirFD = 4
	// CloudHypervisorFirmwareFD is the firmware asset.
	CloudHypervisorFirmwareFD = 5
)

// Values the cloud-hypervisor allow-list names.
const (
	// FDupFDCloexec is F_DUPFD_CLOEXEC.
	FDupFDCloexec uint64 = 1030
	// FOFDGetLk is F_OFD_GETLK.
	FOFDGetLk uint64 = 36
	// FOFDSetLk is F_OFD_SETLK (never F_OFD_SETLKW: a lock is tried, not
	// waited for).
	FOFDSetLk uint64 = 37
	// TCGETS is the TCGETS ioctl request (isatty on the serial output).
	TCGETS uint64 = 0x5401
	// FIONBIO is the FIONBIO ioctl request (non-blocking sockets).
	FIONBIO uint64 = 0x5421
	// FIOCLEX is the FIOCLEX ioctl request (close-on-exec).
	FIOCLEX uint64 = 0x5451
	// chFDMask covers every descriptor below the profile's RLIMIT_NOFILE.
	chFDMask = ^uint64(CloudHypervisorNOFILE - 1)
)

// KVMIoctls are the KVM ioctl requests the profile allows (x86_64): the
// requests Cloud Hypervisor v54.0's own KVM rules allow on its VMM and vCPU
// threads, without the confidential-computing (SEV, guest_memfd, memory
// attributes, the second memory region form), migration and snapshot
// (dirty log, nested state), debugger (guest debug, translate),
// device-assignment (device creation) and non-x86 (one-reg) requests, which
// a VM of this profile never makes. The values are the kernel's uapi
// numbers as CH v54.0 spells them.
var KVMIoctls = map[string]uint64{
	// /dev/kvm.
	"KVM_GET_API_VERSION": 0xae00, "KVM_CREATE_VM": 0xae01, "KVM_GET_MSR_INDEX_LIST": 0xc004ae02,
	"KVM_CHECK_EXTENSION": 0xae03, "KVM_GET_VCPU_MMAP_SIZE": 0xae04, "KVM_GET_SUPPORTED_CPUID": 0xc008ae05,
	"KVM_GET_MSR_FEATURE_INDEX_LIST": 0xc004ae0a,
	// The VM.
	"KVM_CREATE_VCPU": 0xae41, "KVM_SET_USER_MEMORY_REGION": 0x4020ae46, "KVM_SET_TSS_ADDR": 0xae47,
	"KVM_SET_IDENTITY_MAP_ADDR": 0x4008ae48, "KVM_CREATE_IRQCHIP": 0xae60, "KVM_SET_GSI_ROUTING": 0x4008ae6a,
	"KVM_IRQFD": 0x4020ae76, "KVM_CREATE_PIT2": 0x4040ae77, "KVM_IOEVENTFD": 0x4040ae79,
	"KVM_SET_CLOCK": 0x4030ae7b, "KVM_GET_CLOCK": 0x8030ae7c, "KVM_ENABLE_CAP": 0x4068aea3,
	"KVM_SET_DEVICE_ATTR": 0x4018aee1, "KVM_GET_DEVICE_ATTR": 0x4018aee2, "KVM_HAS_DEVICE_ATTR": 0x4018aee3,
	// A vCPU.
	"KVM_RUN": 0xae80, "KVM_GET_REGS": 0x8090ae81, "KVM_SET_REGS": 0x4090ae82, "KVM_GET_SREGS": 0x8138ae83,
	"KVM_SET_SREGS": 0x4138ae84, "KVM_GET_MSRS": 0xc008ae88, "KVM_SET_MSRS": 0x4008ae89,
	"KVM_GET_FPU": 0x81a0ae8c, "KVM_SET_FPU": 0x41a0ae8d, "KVM_GET_LAPIC": 0x8400ae8e,
	"KVM_SET_LAPIC": 0x4400ae8f, "KVM_SET_CPUID2": 0x4008ae90, "KVM_GET_CPUID2": 0xc008ae91,
	"KVM_GET_MP_STATE": 0x8004ae98, "KVM_SET_MP_STATE": 0x4004ae99, "KVM_NMI": 0xae9a,
	"KVM_GET_VCPU_EVENTS": 0x8040ae9f, "KVM_SET_VCPU_EVENTS": 0x4040aea0, "KVM_SET_TSC_KHZ": 0xaea2,
	"KVM_GET_TSC_KHZ": 0xaea3, "KVM_GET_XSAVE": 0x9000aea4, "KVM_SET_XSAVE": 0x5000aea5,
	"KVM_GET_XCRS": 0x8188aea6, "KVM_SET_XCRS": 0x4188aea7, "KVM_KVMCLOCK_CTRL": 0xaead,
	"KVM_GET_XSAVE2": 0x9000aecf,
}

// chIoctls are every ioctl request the profile allows, sorted for a stable
// filter: KVMIoctls, TCGETS, FIONBIO and FIOCLEX.
func chIoctls() []uint64 {
	out := make([]uint64, 0, len(KVMIoctls)+3)
	for _, v := range KVMIoctls {
		out = append(out, v)
	}
	out = append(out, TCGETS, FIONBIO, FIOCLEX)
	sortUint64(out)
	return out
}

// sortUint64 sorts a small slice in place.
func sortUint64(a []uint64) {
	for i := 1; i < len(a); i++ {
		for j := i; j > 0 && a[j] < a[j-1]; j-- {
			a[j], a[j-1] = a[j-1], a[j]
		}
	}
}

// cloudHypervisorAllow is the VMM's allow-list: the calls Cloud Hypervisor
// v54.0 makes for a VM of this profile, derived from its own per-thread
// seccomp rules (main, VMM, vCPU, HTTP API, signal handler, block and
// entropy device threads) narrowed to this configuration, plus what the
// Rust standard library and musl do at start (poll on the standard
// descriptors, the alternate signal stack, thread creation). Choices:
//   - no socket, socketpair, bind, connect or listen (the policy denies
//     them): the API listener arrives made; the VMM's signal handling
//     thread, which needs a socket pair, does not start (the VMM is stopped
//     through its API or its leaf's kill, never by a signal);
//   - accept4, recvfrom, recvmsg and sendto for the API connections only
//     (no sendmsg: the VMM passes no descriptor);
//   - write and writev below RLIMIT_NOFILE (eventfds, the serial and log
//     pipes, API connections), the positional and vectored file calls on
//     any descriptor: Landlock, the descriptors' modes and the VM uid bound
//     what they reach;
//   - mmap and mprotect never with PROT_EXEC (a static binary; guest memory
//     is never executable on the host);
//   - fcntl only to read and set descriptor and status flags, duplicate
//     close-on-exec, and take or test an open file description lock (the
//     disk image lock that keeps a second VMM off a disk);
//   - ioctl only the KVM requests above and three terminal and socket
//     flags requests;
//   - fallocate only FALLOC_FL_PUNCH_HOLE|FALLOC_FL_KEEP_SIZE (discard): no
//     mode allocates or grows a file;
//   - no io_uring or asynchronous I/O (the disks are synchronous), no
//     memfd_create, userfaultfd, mbind, CPU affinity changes, process
//     creation, kill, rlimit reads or writes, readlink or directory reads;
//   - clone only for threads (the policy), seccomp and prctl only to stack
//     the VMM's own filters (StackedFilter), and prctl PR_SCHED_CORE for the
//     vCPU threads' core scheduling cookie (CoreScheduling: Cloud Hypervisor
//     v54.0 creates one per VM by default, and a vCPU thread whose cookie
//     fails other than for a kernel without core scheduling never runs).
func cloudHypervisorAllow() []Rule {
	low32 := func(arg uint8, v uint64) Match { return Match{{Arg: arg, Value: v, Mask: 0xffffffff, Low32: true}} }
	noExec := func(arg uint8) []Match { return []Match{{{Arg: arg, Mask: ProtExec, Value: 0, Low32: true}}} }
	belowNOFILE := []Match{{{Arg: 0, Mask: chFDMask, Value: 0}}}
	var ioctls []Match
	for _, req := range chIoctls() {
		ioctls = append(ioctls, low32(1, req))
	}
	return []Rule{
		{Syscall: "read"},
		{Syscall: "readv"},
		{Syscall: "pread64"},
		{Syscall: "preadv"},
		{Syscall: "preadv2"},
		{Syscall: "write", AnyOf: belowNOFILE},
		{Syscall: "writev", AnyOf: belowNOFILE},
		{Syscall: "pwrite64"},
		{Syscall: "pwritev"},
		{Syscall: "pwritev2"},
		{Syscall: "lseek"},
		{Syscall: "fstat"},
		{Syscall: "stat"},
		{Syscall: "newfstatat"},
		{Syscall: "statx"},
		{Syscall: "open"},
		{Syscall: "openat"},
		{Syscall: "close"},
		{Syscall: "dup"},
		{Syscall: "fcntl", AnyOf: []Match{eqArg(1, FGetFD), eqArg(1, FSetFD), eqArg(1, FGetFL), eqArg(1, FSetFL),
			eqArg(1, FDupFDCloexec), eqArg(1, FOFDGetLk), eqArg(1, FOFDSetLk)}},
		{Syscall: "ioctl", AnyOf: ioctls},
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
		{Syscall: "set_robust_list"},
		{Syscall: "set_tid_address"},
		{Syscall: "sched_yield"},
		{Syscall: "sched_getaffinity"},
		{Syscall: "arch_prctl", AnyOf: []Match{eqArg(0, ArchSetFS)}},
		{Syscall: "prctl"},
		{Syscall: "rt_sigaction"},
		{Syscall: "rt_sigprocmask"},
		{Syscall: "rt_sigreturn"},
		{Syscall: "sigaltstack"},
		{Syscall: "tkill"},
		{Syscall: "tgkill"},
		{Syscall: "gettid"},
		{Syscall: "getpid"},
		{Syscall: "eventfd2"},
		{Syscall: "epoll_create1"},
		{Syscall: "epoll_ctl"},
		{Syscall: "epoll_wait"},
		{Syscall: "epoll_pwait"},
		{Syscall: "poll"},
		{Syscall: "ppoll"},
		{Syscall: "timerfd_create"},
		{Syscall: "timerfd_settime"},
		{Syscall: "accept4"},
		{Syscall: "recvfrom"},
		{Syscall: "recvmsg"},
		{Syscall: "sendto"},
		{Syscall: "clock_gettime"},
		{Syscall: "clock_nanosleep"},
		{Syscall: "nanosleep"},
		{Syscall: "getrandom"},
		{Syscall: "getcwd"},
		{Syscall: "restart_syscall"},
		{Syscall: "exit"},
		{Syscall: "exit_group"},
	}
}

// cloudHypervisorStackedFilter is the profile's reason to let the VMM stack
// its own filters.
const cloudHypervisorStackedFilter = "Cloud Hypervisor installs a narrower seccomp filter per thread " +
	"(its VMM, vCPU, API and device threads) beneath the launcher's"

// cloudHypervisorProbes is the golden table of the allow-list: verdicts only
// (the selftest program does not run this profile's calls).
func cloudHypervisorProbes() []Probe {
	v := func(name, sys string, want Verdict, args ...uint64) Probe {
		p := Probe{Name: name, Syscall: sys, Want: want}
		if want.Kind == ActErrno {
			p.Run = ErrnoName(want.Errno)
		}
		copy(p.Args[:], args)
		return p
	}
	deny := func(name, sys string, args ...uint64) Probe { return v(name, sys, Errno(EPERM), args...) }
	unlisted := func(name, sys string, args ...uint64) Probe { return v(name, sys, Errno(ENOSYS), args...) }
	ps := []Probe{
		v("kvm-run", "ioctl", Allow, 20, KVMIoctls["KVM_RUN"]),
		v("kvm-create-vm", "ioctl", Allow, 10, KVMIoctls["KVM_CREATE_VM"]),
		v("kvm-run-high-padding", "ioctl", Allow, 20, 0xffffffff00000000|KVMIoctls["KVM_RUN"]),
		v("kvm-set-user-memory-region", "ioctl", Allow, 11, KVMIoctls["KVM_SET_USER_MEMORY_REGION"]),
		v("kvm-irqfd", "ioctl", Allow, 11, KVMIoctls["KVM_IRQFD"]),
		v("tcgets", "ioctl", Allow, 1, TCGETS),
		v("fionbio", "ioctl", Allow, 3, FIONBIO),
		deny("kvm-set-user-memory-region2", "ioctl", 11, 0x40a0ae49),
		deny("kvm-create-guest-memfd", "ioctl", 11, 0xc040aed4),
		deny("kvm-get-dirty-log", "ioctl", 11, 0x4010ae42),
		deny("kvm-create-device", "ioctl", 11, 0xc00caee0),
		deny("kvm-set-guest-debug", "ioctl", 20, 0x4048ae9b),
		deny("kvm-memory-encrypt-op", "ioctl", 11, 0xc008aeba),
		deny("tiocsti", "ioctl", 1, 0x5412),
		deny("tunsetiff", "ioctl", 7, 0x400454ca),
		deny("siocsifhwaddr", "ioctl", 7, 0x8924),
		deny("ficlone", "ioctl", 4, 0x40049409),
		v("write-eventfd", "write", Allow, 40, 0, 8),
		v("write-report-fd", "write", Allow, ReportFD, 0, 0),
		deny("write-beyond-nofile", "write", CloudHypervisorNOFILE, 0, 0),
		deny("write-high-word", "write", 1<<32|9, 0, 0),
		v("writev-serial", "writev", Allow, 1, 0, 1),
		deny("writev-beyond-nofile", "writev", CloudHypervisorNOFILE, 0, 1),
		v("pwritev2-disk", "pwritev2", Allow, 4, 0, 1, 0, 0, 0),
		v("open-reopen-rdwr", "open", Allow, 0, 2),
		deny("open-creat", "open", 0, OCreat|2),
		deny("open-trunc", "open", 0, OTrunc|2),
		deny("open-path", "open", 0, OPath),
		v("openat-reopen", "openat", Allow, atFDCWD, 0, 0x80002),
		deny("openat-creat", "openat", atFDCWD, 0, OCreat|1),
		deny("openat-tmpfile", "openat", atFDCWD, 0, OTmpfileBit|0x10000|2),
		v("openat2", "openat2", Errno(ENOSYS), atFDCWD, 0, 0, 0),
		v("fcntl-ofd-setlk", "fcntl", Allow, 4, FOFDSetLk, 0),
		v("fcntl-ofd-getlk", "fcntl", Allow, 4, FOFDGetLk, 0),
		v("fcntl-dupfd-cloexec", "fcntl", Allow, 9, FDupFDCloexec, 3),
		deny("fcntl-ofd-setlkw", "fcntl", 4, 38, 0),
		deny("fcntl-setlk", "fcntl", 4, 6, 0),
		deny("fcntl-dupfd", "fcntl", 4, 0, 10),
		deny("fcntl-setown", "fcntl", 4, 8, 1),
		v("fallocate-punch-hole", "fallocate", Allow, 4, FallocPunchHoleKeepSize, 0, 4096),
		deny("fallocate-allocate", "fallocate", 4, 0, 0, 4096),
		deny("fallocate-keep-size", "fallocate", 4, 0x01, 1<<40, 4096),
		deny("fallocate-zero-range-keep-size", "fallocate", 4, 0x11, 0, 4096),
		v("mmap-guest-memory", "mmap", Allow, 0, 1<<30, 3, 0x4022, minus1, 0),
		v("mmap-vcpu-run", "mmap", Allow, 0, 12288, 3, 0x01, 20, 0),
		deny("mmap-exec", "mmap", 0, 4096, 5, 0x22, minus1, 0),
		deny("mprotect-exec", "mprotect", 0, 4096, 4),
		v("clone-thread", "clone", Allow, CloneThread|0x3d0f00),
		deny("clone-process", "clone", 0x11),
		deny("clone-thread-newuser", "clone", CloneThread|0x3d0f00|0x10000000),
		deny("clone-thread-newcgroup", "clone", CloneThread|0x3d0f00|0x02000000),
		deny("clone-thread-pidfd", "clone", CloneThread|0x3d0f00|ClonePidfd),
		v("clone3", "clone3", Errno(ENOSYS), 0, 0),
		v("seccomp-stack-filter", "seccomp", Allow, SeccompSetModeFilter, 0, 0),
		deny("seccomp-filter-tsync", "seccomp", SeccompSetModeFilter, 1, 0),
		deny("seccomp-filter-new-listener", "seccomp", SeccompSetModeFilter, 8, 0),
		deny("seccomp-mode-strict", "seccomp", 0, 0, 0),
		deny("seccomp-get-action-avail", "seccomp", 2, 0, 0),
		deny("seccomp-filter-high-word-flags", "seccomp", SeccompSetModeFilter, 1<<32|1, 0),
		v("prctl-set-name", "prctl", Allow, PRSetName, 0),
		v("prctl-get-name", "prctl", Allow, PRGetName, 0),
		v("prctl-set-no-new-privs", "prctl", Allow, PRSetNoNewPrivs, 1),
		v("prctl-get-no-new-privs", "prctl", Allow, PRGetNoNewPrivs),
		deny("prctl-set-no-new-privs-zero", "prctl", PRSetNoNewPrivs, 0),
		deny("prctl-set-dumpable", "prctl", 4, 1),
		deny("prctl-cap-ambient", "prctl", 47, 2, 21),
		deny("prctl-set-mm", "prctl", 35, 1),
		v("prctl-sched-core-create", "prctl", Allow, PRSchedCore, PRSchedCoreCreate, 0, PRSchedCoreScopeThread, 0),
		v("prctl-sched-core-get", "prctl", Allow, PRSchedCore, PRSchedCoreGet, 0, PRSchedCoreScopeThread, 0x7ffe0000),
		v("prctl-sched-core-share-from", "prctl", Allow, PRSchedCore, PRSchedCoreShareFrom, 4242, PRSchedCoreScopeThread, 0),
		deny("prctl-sched-core-share-to", "prctl", PRSchedCore, 2, 4242, PRSchedCoreScopeThread, 0),
		deny("prctl-sched-core-create-other-task", "prctl", PRSchedCore, PRSchedCoreCreate, 4242, PRSchedCoreScopeThread, 0),
		deny("prctl-sched-core-create-thread-group", "prctl", PRSchedCore, PRSchedCoreCreate, 0, 1, 0),
		deny("prctl-sched-core-share-from-process-group", "prctl", PRSchedCore, PRSchedCoreShareFrom, 4242, 2, 0),
		v("accept4", "accept4", Allow, 3, 0, 0, 0x80800),
		v("recvmsg", "recvmsg", Allow, 9, 0, 0),
		v("sendto", "sendto", Allow, 9, 0, 0, 0x4000, 0, 0),
		deny("socket-unix", "socket", 1, 1, 0),
		deny("socket-netlink", "socket", 16, 3, 0),
		deny("socketpair", "socketpair", 1, 1, 0, 0),
		deny("connect", "connect", 3, 0, 0),
		deny("bind", "bind", 3, 0, 0),
		unlisted("sendmsg-unlisted", "sendmsg", 9, 0, 0),
		unlisted("listen-unlisted", "listen", 3, 1),
		deny("io-uring-setup", "io_uring_setup", 8, 0),
		unlisted("io-uring-enter-unlisted", "io_uring_enter", 3, 1, 0, 0, 0, 0),
		unlisted("io-setup-unlisted", "io_setup", 128, 0),
		unlisted("memfd-create-unlisted", "memfd_create", 0, 0),
		deny("userfaultfd", "userfaultfd", 0),
		deny("unshare", "unshare", 0x10000000),
		deny("ptrace", "ptrace", 16, 1),
		deny("pidfd-open", "pidfd_open", 1, 0),
		unlisted("sched-setaffinity-unlisted", "sched_setaffinity", 0, 8, 0),
		unlisted("prlimit64-unlisted", "prlimit64", 0, 7, 0, 0),
		unlisted("kill-unlisted", "kill", 1, 9),
		unlisted("readlink-unlisted", "readlink", 0, 0, 0),
		unlisted("getdents64-unlisted", "getdents64", 3, 0, 0),
		unlisted("ftruncate-unlisted", "ftruncate", 4, 0),
		unlisted("landlock-create-ruleset-unlisted", "landlock_create_ruleset", 0, 0, 1),
		deny("execve", "execve", 0, 0, 0),
		v("execveat-workload-fd", "execveat", Allow, WorkloadFD, 0, 0, 0, ATEmptyPath),
		deny("execveat-other-fd", "execveat", 3, 0, 0, 0, ATEmptyPath),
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

// cloudHypervisorRlimits are the VMM's limits: no core, a bounded descriptor
// table, a thread budget of the vCPUs plus the VMM's own threads, nothing
// locked (the VMM never locks memory, and a lockable budget would let a
// compromised VMM pin host memory), an address space of the guest memory
// plus overhead, and the largest disk offset. No CPU limit: the workload
// runs for the VM's life.
func cloudHypervisorRlimits() []Rlimit {
	return []Rlimit{
		{Resource: RlimitFSIZE, Value: MaxCloudHypervisorFileBytes},
		{Resource: RlimitCORE, Value: 0},
		{Resource: RlimitNPROC, Slot: "vcpus", Value: CloudHypervisorNPROCOverhead},
		{Resource: RlimitNOFILE, Value: CloudHypervisorNOFILE},
		{Resource: RlimitMEMLOCK, Value: 0},
		{Resource: RlimitAS, Slot: "memory-mib", Shift: 20, Value: CloudHypervisorASOverhead},
	}
}

// cloudHypervisorArgv is the VMM's argv template: the API socket only.
func cloudHypervisorArgv() []Arg {
	return []Arg{{Literal: "cloud-hypervisor"}, {Literal: "--api-socket"}, {Literal: "fd=3"}}
}

// The profile's descriptors.
var (
	chAPISocketFD  = FD{Kind: FDSocket, Access: AccessReadWrite}
	chBindingDirFD = FD{Kind: FDDirectory, Access: AccessRead, Landlock: RightReadFile | RightWriteFile}
)

// cloudHypervisorProfile builds the profile.
func cloudHypervisorProfile() Profile {
	return Profile{
		Name: "cloud-hypervisor", Version: 1, ID: IDCloudHypervisor, Dev: true,
		Workload:  Workload{Path: CloudHypervisorPath, BuildDigest: CloudHypervisorBuildDigest},
		UIDSource: UIDVM,
		Group:     GroupKVM,
		FDs:       []FD{chAPISocketFD, chBindingDirFD},
		Assets: []Asset{{Name: "firmware", Path: CloudHypervisorFirmwarePath, BuildDigest: CloudHypervisorFirmwareBuildDigest,
			Landlock: RightReadFile}},
		Slots: []Slot{
			{Name: "vcpus", Type: SlotDecimal, Min: 1, Max: MaxVCPUs},
			{Name: "memory-mib", Type: SlotDecimal, Min: MinMemoryMiB, Max: MaxMemoryMiB},
		},
		Argv:    cloudHypervisorArgv(),
		Rlimits: cloudHypervisorRlimits(),
		Landlock: Landlock{Required: true, Paths: []PathRule{
			{Path: "/dev/kvm", Rights: RightReadFile | RightWriteFile | RightIoctlDev},
			{Path: "/dev/urandom", Rights: RightReadFile},
		}},
		Allow:          cloudHypervisorAllow(),
		StackedFilter:  cloudHypervisorStackedFilter,
		CoreScheduling: true,
		Probes:         cloudHypervisorProbes(),
	}
}

// CloudHypervisorTestSuffix ends the name of the profile's test-only copy.
const CloudHypervisorTestSuffix = "-t"

// CloudHypervisorTestFirmware is the test copy's firmware content, and
// CloudHypervisorTestFirmwareSHA256 its SHA-256.
const (
	CloudHypervisorTestFirmware       = "vrtg-launcher test firmware\n"
	CloudHypervisorTestFirmwareSHA256 = "ec67634d96769b968d2ec7adf3c9654ac1ceb5a349b660767abdc2c46f9d5f67"
)

// CloudHypervisorTestFirmwarePath is the test copy's firmware path (the
// test build reads its last component from its workload directory).
const CloudHypervisorTestFirmwarePath = "/usr/lib/virtrigaud/dev/vrtg-launcher-test-firmware"

// cloudHypervisorTestProfile is a test-only copy of the profile for the
// unprivileged real-kernel test, which never runs a VMM: its workload is the
// exec-failure file (verified, then refused by the kernel with ENOEXEC), so
// the launcher takes every step of the real profile up to the exec, loads
// the real filter and Landlock rules and reports; its firmware asset is a
// small test file pinned by digest; and it has no /dev/kvm rule, so it runs
// on a host without KVM. Everything else is the profile's own; a test
// checks the filter is the same program.
func cloudHypervisorTestProfile() Profile {
	p := cloudHypervisorProfile()
	p.Name += CloudHypervisorTestSuffix
	p.ID = idTestBase + 7
	p.TestOnly = true
	p.Workload = Workload{Path: ExecFailPath, Digests: []string{ExecFailSHA256}}
	p.Assets = []Asset{{Name: "firmware", Path: CloudHypervisorTestFirmwarePath,
		Digests: []string{CloudHypervisorTestFirmwareSHA256}, Landlock: RightReadFile}}
	p.Landlock.Paths = []PathRule{{Path: "/dev/urandom", Rights: RightReadFile}}
	return p
}
