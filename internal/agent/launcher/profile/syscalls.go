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

// Syscalls are the x86_64 syscall numbers the profiles and the policy name.
// The generator emits a static assertion of every number against the C
// library's own headers (SYS_<name>), so a wrong entry fails the C build.
var Syscalls = map[string]uint32{
	"read": 0, "write": 1, "open": 2, "close": 3, "fstat": 5, "lseek": 8,
	"mmap": 9, "mprotect": 10, "munmap": 11, "brk": 12,
	"rt_sigaction": 13, "rt_sigprocmask": 14, "rt_sigreturn": 15, "ioctl": 16,
	"pread64": 17, "pwrite64": 18, "readv": 19, "writev": 20, "mremap": 25, "madvise": 28, "shmget": 29, "nanosleep": 35, "getpid": 39,
	"socket": 41, "connect": 42, "bind": 49, "socketpair": 53,
	"clone": 56, "execve": 59, "exit": 60, "uname": 63, "semget": 64, "msgget": 68, "fcntl": 72,
	"fsync": 74, "fdatasync": 75, "ftruncate": 77, "getcwd": 79,
	"rename": 82, "mkdir": 83, "creat": 85, "link": 86, "unlink": 87,
	"symlink": 88, "readlink": 89, "ptrace": 101, "getuid": 102, "getgid": 104,
	"geteuid": 107, "getegid": 108, "getgroups": 115, "getresuid": 118,
	"getresgid": 120, "getsid": 124, "capget": 125, "rt_sigsuspend": 130, "sigaltstack": 131,
	"mknod": 133, "personality": 135, "pivot_root": 155, "prctl": 157,
	"arch_prctl": 158, "mount": 165, "gettid": 186, "tkill": 200, "futex": 202,
	"set_tid_address": 218, "restart_syscall": 219, "clock_gettime": 228,
	"exit_group": 231, "mq_open": 240, "add_key": 248, "keyctl": 250, "openat": 257,
	"mkdirat": 258, "mknodat": 259, "unlinkat": 263, "renameat": 264,
	"linkat": 265, "symlinkat": 266, "ppoll": 271, "unshare": 272, "set_robust_list": 273,
	"fallocate": 285, "signalfd4": 289, "eventfd2": 290, "epoll_create1": 291, "preadv": 295, "pwritev": 296,
	"perf_event_open": 298, "prlimit64": 302, "setns": 308,
	"process_vm_readv": 310, "process_vm_writev": 311, "kcmp": 312,
	"renameat2": 316, "seccomp": 317, "getrandom": 318, "bpf": 321,
	"execveat": 322, "memfd_create": 319, "userfaultfd": 323, "preadv2": 327, "pwritev2": 328, "statx": 332, "rseq": 334,
	"io_uring_setup": 425, "pidfd_open": 434, "clone3": 435, "openat2": 437,
	"pidfd_getfd": 438,
	// Calls of the VMM profile.
	"stat": 4, "poll": 7, "sched_yield": 24, "mincore": 27, "dup": 32, "sendto": 44,
	"recvfrom": 45, "sendmsg": 46, "recvmsg": 47, "shutdown": 48, "getpgid": 121,
	"statfs": 137, "fstatfs": 138, "sched_setaffinity": 203, "sched_getaffinity": 204,
	"io_setup": 206, "io_destroy": 207, "io_getevents": 208, "io_submit": 209,
	"getdents64": 217, "timer_create": 222, "clock_nanosleep": 230, "epoll_wait": 232,
	"epoll_ctl": 233, "tgkill": 234, "newfstatat": 262, "epoll_pwait": 281,
	"timerfd_create": 283, "timerfd_settime": 286, "timerfd_gettime": 287, "accept4": 288,
	"dup3": 292, "pipe2": 293, "io_uring_enter": 426, "io_uring_register": 427,
	"listen": 50, "kill": 62, "landlock_create_ruleset": 444,
}

// Errnos are the errno values the policy and the probes name (Linux,
// x86_64).
var Errnos = map[string]uint16{
	"EPERM": 1, "ENOENT": 2, "ESRCH": 3, "EIO": 5, "EBADF": 9, "EAGAIN": 11,
	"EFAULT": 14, "EINVAL": 22, "ENOTTY": 25, "ENOSYS": 38,
	"EOPNOTSUPP": 95, "EAFNOSUPPORT": 97, "EACCES": 13, "ENOEXEC": 8,
}

// ErrnoName returns the name of errno e in Errnos, or "".
func ErrnoName(e uint16) string {
	for name, v := range Errnos {
		if v == e {
			return name
		}
	}
	return ""
}

// Errno values the policy uses.
const (
	// EPERM is the errno of a denied call.
	EPERM uint16 = 1
	// ENOSYS is the errno of an unlisted call.
	ENOSYS uint16 = 38
)

// Argument constants the policy and the profiles use.
const (
	// CloneThread is CLONE_THREAD.
	CloneThread uint64 = 0x00010000
	// ClonePidfd is CLONE_PIDFD.
	ClonePidfd uint64 = 0x00001000
	// CloneNewNamespaces are the namespace flags clone takes: CLONE_NEWNS,
	// CLONE_NEWCGROUP, CLONE_NEWUTS, CLONE_NEWIPC, CLONE_NEWUSER,
	// CLONE_NEWPID and CLONE_NEWNET (CLONE_NEWTIME exists for clone3 and
	// unshare only; in clone's low byte is the exit signal).
	CloneNewNamespaces uint64 = 0x00020000 | 0x02000000 | 0x04000000 | 0x08000000 | 0x10000000 | 0x20000000 | 0x40000000
	// CloneThreadOnly selects the clone flags the policy decides on: a
	// thread (CLONE_THREAD set) in no new namespace and with no pidfd.
	CloneThreadOnly = CloneThread | ClonePidfd | CloneNewNamespaces
	// OCreat is O_CREAT.
	OCreat uint64 = 0x40
	// OTmpfileBit is __O_TMPFILE (O_TMPFILE without O_DIRECTORY).
	OTmpfileBit uint64 = 0x400000
	// OTrunc is O_TRUNC.
	OTrunc uint64 = 0x200
	// OPath is O_PATH.
	OPath uint64 = 0x200000
	// PRSetName is PR_SET_NAME.
	PRSetName uint64 = 15
	// PRGetName is PR_GET_NAME.
	PRGetName uint64 = 16
	// PRSetNoNewPrivs is PR_SET_NO_NEW_PRIVS.
	PRSetNoNewPrivs uint64 = 38
	// PRGetNoNewPrivs is PR_GET_NO_NEW_PRIVS.
	PRGetNoNewPrivs uint64 = 39
	// PRSchedCore is PR_SCHED_CORE.
	PRSchedCore uint64 = 62
	// PRSchedCoreGet, PRSchedCoreCreate and PRSchedCoreShareFrom are its
	// PR_SCHED_CORE_GET, PR_SCHED_CORE_CREATE and PR_SCHED_CORE_SHARE_FROM
	// commands; PRSchedCoreScopeThread is PR_SCHED_CORE_SCOPE_THREAD.
	PRSchedCoreGet         uint64 = 0
	PRSchedCoreCreate      uint64 = 1
	PRSchedCoreShareFrom   uint64 = 3
	PRSchedCoreScopeThread uint64 = 0
	// SeccompSetModeFilter is SECCOMP_SET_MODE_FILTER.
	SeccompSetModeFilter uint64 = 1
	// ArchSetFS is ARCH_SET_FS.
	ArchSetFS uint64 = 0x1002
	// FGetFD is F_GETFD.
	FGetFD uint64 = 1
	// FGetFL is F_GETFL.
	FGetFL uint64 = 3
	// ATEmptyPath is AT_EMPTY_PATH.
	ATEmptyPath uint64 = 0x1000
	// TIOCGWINSZ is the TIOCGWINSZ ioctl request.
	TIOCGWINSZ uint64 = 0x5413
)
