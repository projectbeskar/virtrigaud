/*
 * Copyright 2026.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

/*
 * sys.h: the kernel interfaces the launcher and the selftest program use
 * that the C library's headers do not carry (musl ships no linux/ headers).
 * x86_64 only.
 */
#ifndef VRTG_SYS_H
#define VRTG_SYS_H

#include <errno.h>
#include <fcntl.h>
#include <stddef.h>
#include <stdint.h>
#include <string.h>
#include <sys/prctl.h>
#include <sys/stat.h>
#include <sys/syscall.h>
#include <unistd.h>

#if !defined(__x86_64__)
#error "the launcher is built for x86_64 only"
#endif

#ifndef SYS_close_range
#define SYS_close_range 436
#endif
#ifndef SYS_landlock_create_ruleset
#define SYS_landlock_create_ruleset 444
#define SYS_landlock_add_rule 445
#define SYS_landlock_restrict_self 446
#endif

#ifndef CLOSE_RANGE_CLOEXEC
#define CLOSE_RANGE_CLOEXEC (1U << 2)
#endif
#ifndef AT_EMPTY_PATH
#define AT_EMPTY_PATH 0x1000
#endif

#define VRTG_PR_SET_PDEATHSIG 1
#define VRTG_PR_CAPBSET_READ 23
#define VRTG_PR_CAPBSET_DROP 24
#define VRTG_PR_GET_SECUREBITS 27
#define VRTG_PR_SET_NO_NEW_PRIVS 38
#define VRTG_PR_CAP_AMBIENT 47
#define VRTG_PR_CAP_AMBIENT_IS_SET 1
#define VRTG_PR_CAP_AMBIENT_CLEAR_ALL 4

/* Capabilities (linux/capability.h). */
#define VRTG_CAP_VERSION_3 0x20080522
#define VRTG_CAP_SETGID 6
#define VRTG_CAP_SETUID 7
#define VRTG_CAP_SETPCAP 8
struct vrtg_cap_header {
	uint32_t version;
	int pid;
};
struct vrtg_cap_data {
	uint32_t effective, permitted, inheritable;
};

/* Seccomp (linux/seccomp.h, linux/filter.h). */
#define VRTG_SECCOMP_SET_MODE_FILTER 1
struct vrtg_sock_fprog {
	unsigned short len;
	const void *filter;
};

/* Landlock (linux/landlock.h). */
#define VRTG_LANDLOCK_CREATE_RULESET_VERSION (1U << 0)
#define VRTG_LANDLOCK_RULE_PATH_BENEATH 1
#define VRTG_LL_FS_EXECUTE (1ULL << 0)
#define VRTG_LL_FS_READ_FILE (1ULL << 2)
#define VRTG_LL_FS_FILE_RIGHTS ((1ULL << 0) | (1ULL << 1) | (1ULL << 2) | (1ULL << 14) | (1ULL << 15))
struct vrtg_landlock_ruleset_attr {
	uint64_t handled_access_fs;
	uint64_t handled_access_net;
	uint64_t scoped;
};
struct vrtg_landlock_path_beneath_attr {
	uint64_t allowed_access;
	int32_t parent_fd;
} __attribute__((packed));

/* The kernel's struct sigaction for rt_sigaction on x86_64. */
struct vrtg_k_sigaction {
	unsigned long handler;
	unsigned long flags;
	unsigned long restorer;
	uint64_t mask;
};

/* sc6 is a raw system call: it returns the kernel's value (a negative
 * errno on failure) and never touches errno. */
static inline long sc6(long nr, long a, long b, long c, long d, long e, long f)
{
	long ret;
	register long r10 __asm__("r10") = d;
	register long r8 __asm__("r8") = e;
	register long r9 __asm__("r9") = f;
	__asm__ volatile("syscall"
			 : "=a"(ret)
			 : "a"(nr), "D"(a), "S"(b), "d"(c), "r"(r10), "r"(r8), "r"(r9)
			 : "rcx", "r11", "memory");
	return ret;
}
#define sc0(n) sc6((n), 0, 0, 0, 0, 0, 0)
#define sc1(n, a) sc6((n), (long)(a), 0, 0, 0, 0, 0)
#define sc2(n, a, b) sc6((n), (long)(a), (long)(b), 0, 0, 0, 0)
#define sc3(n, a, b, c) sc6((n), (long)(a), (long)(b), (long)(c), 0, 0, 0)
#define sc4(n, a, b, c, d) sc6((n), (long)(a), (long)(b), (long)(c), (long)(d), 0, 0)
#define sc5(n, a, b, c, d, e) sc6((n), (long)(a), (long)(b), (long)(c), (long)(d), (long)(e), 0)

#endif
