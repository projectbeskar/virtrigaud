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
 * vrtg-launcher (development builds only): the per-host agent's workload
 * launcher. A host helper starts it as root with a fixed fd layout; it drops
 * to the profile's uid with no capability, no new privileges, Landlock and
 * a seccomp filter, and executes the verified workload. It is static,
 * single-threaded and takes no input beyond argv and the inherited
 * descriptors; every profile is compiled in.
 *
 * The gate: the helper starts the launcher in its own cgroup (a start into
 * the leaf, clone3 with CLONE_INTO_CGROUP, is refused by the helper unit's
 * namespace restriction), moves it into the leaf, verifies it is there, and
 * only then writes one byte to the gate (fd 5, the read end of a pipe). The
 * launcher's first action, before anything else, is to read that byte; on
 * end of file or any error it exits 126 at once, having done nothing. So
 * nothing of the launcher runs outside the leaf.
 *
 * Incoming fds: 0 /dev/null, 1 stdout, 2 stderr, 3 the report pipe (write
 * end), 4 the launcher's own image, 5 the gate (read end), 6 .. 5+n the
 * profile's n descriptors.
 * Outgoing (what the workload gets): 0, 1, 2, 3 .. 2+n the profile's
 * descriptors, then 3+n .. 2+n+a the profile's a assets, files the launcher
 * opened from compiled paths and verified itself.
 *
 * argv: --profile=<name> --version=<n> --uid=<n> --gid=<n> [--sgid=<n>]
 *       [--p-<slot>=<v>]...
 * --sgid is the one supplementary group of a profile whose group source is
 * the kvm group; it is required for such a profile and refused otherwise.
 *
 * Steps, in this order, after the gate; a failing step writes an error
 * record {step, errno} to the report pipe and exits 127:
 *   0 self-check (argv shape, credentials, the incoming fd layout)
 *   1 profile lookup        2 typed parameters and the workload's argv
 *   3 workload open and verify (path walk, owner, mode 0711, SHA-256),
 *     then each asset (path walk, owner, mode 0644 or 0444, SHA-256)
 *   4 signals unblocked and default, own session, no parent-death signal
 *   5 fd renumbering        6 rlimits      7 groups      8 gid
 *   9 bounding and ambient sets cleared   10 uid       11 capabilities 0
 *  12 no new privileges    13 Landlock    14 ready report
 *  15 seccomp              16 outgoing fd layout       17 exec of the fd
 *
 * The unprivileged test build (VRTG_LAUNCHER_TEST_BUILD) skips only what
 * needs root (the root credential check, ownership checks, steps 7 to 10
 * except the ambient clear) and runs workloads from a compiled test
 * directory. The shipped build refuses that macro, and every VRTG_MUT_*
 * macro is refused outside a mutation build (mutations.h).
 */
#include "mutations.h" /* first: refuses every mutation macro outside a mutation build */
#include "sys.h"
#include "report.h"
#include "sha256.h"
#include "profiles_gen.h"

#define LAUNCHER_VERSION 1
#define MAX_ARGS 32
#define MAX_ARG_LEN 256
#define MAX_SLOTS 16
#define ARGV_BUF 4096
#define FD_SCAN_CAP (1 << 20)
#define INCOMING_FIXED 6 /* 0, 1, 2, report, image, gate */
#define GATE_FD 5
#define GATE_EXIT 126 /* the gate closed without its byte: nothing ran */

#if defined(VRTG_LAUNCHER_TEST_BUILD)
#ifndef VRTG_TEST_WORKLOAD_DIR
#error "the test build needs VRTG_TEST_WORKLOAD_DIR"
#endif
__attribute__((used)) static const char test_build_marker[] = "VRTG-LAUNCHER-UNPRIVILEGED-TEST-BUILD";
#endif
#if defined(VRTG_MUTATION)
__attribute__((used)) static const char mutation_marker[] = "VRTG-LAUNCHER-MUTATION";
#endif

enum { S_SELF = 0, S_PROFILE, S_PARAMS, S_WORKLOAD, S_SIGNALS, S_FDS, S_RLIMITS, S_GROUPS, S_GID,
       S_BOUNDING, S_UID, S_CAPS, S_NNP, S_LANDLOCK, S_REPORT, S_SECCOMP, S_OUTGOING, S_EXEC };

static int report_fd = 3;

static void put_record(const struct vrtg_report *r)
{
	const char *p = (const char *)r;
	size_t left = sizeof *r;
	while (left > 0) {
		long n = sc3(SYS_write, report_fd, p, left);
		if (n == -EINTR)
			continue;
		if (n <= 0)
			return;
		p += n, left -= (size_t)n;
	}
}

/* fail reports {step, errno} and exits 127. */
static _Noreturn void fail(unsigned step, int err)
{
	struct vrtg_report r;
	memset(&r, 0, sizeof r);
	r.magic = VRTG_REPORT_MAGIC, r.format = VRTG_REPORT_FORMAT, r.kind = VRTG_REPORT_ERROR;
	r.step = step, r.err = err, r.launcher_version = LAUNCHER_VERSION;
	put_record(&r);
	_exit(127);
}

/* ---- step 0: argv shape ---- */

struct args {
	const char *profile, *version, *uid, *gid, *sgid;
	const char *pkey[MAX_SLOTS], *pval[MAX_SLOTS];
	size_t pklen[MAX_SLOTS];
	int np;
};

static int key_char(char c) { return (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-'; }

/* parse_argv checks the shape of argv: --key=value tokens, known keys, no
 * duplicate, every required key present. Values are checked in step 2. */
static int parse_argv(int argc, char *const *argv, struct args *a)
{
	memset(a, 0, sizeof *a);
	if (argc < 1 || argc > MAX_ARGS)
		return E2BIG;
	for (int i = 1; i < argc; i++) {
		const char *s = argv[i], *eq;
		size_t len = strnlen(s, MAX_ARG_LEN);
		if (len == MAX_ARG_LEN || len < 4 || s[0] != '-' || s[1] != '-')
			return EINVAL;
		eq = memchr(s, '=', len);
		if (eq == NULL || eq == s + 2 || eq[1] == '\0')
			return EINVAL;
		for (const char *c = s + 2; c < eq; c++)
			if (!key_char(*c))
				return EINVAL;
		size_t klen = (size_t)(eq - (s + 2));
		const char **slot = NULL;
		if (klen == 7 && memcmp(s + 2, "profile", 7) == 0)
			slot = &a->profile;
		else if (klen == 7 && memcmp(s + 2, "version", 7) == 0)
			slot = &a->version;
		else if (klen == 3 && memcmp(s + 2, "uid", 3) == 0)
			slot = &a->uid;
		else if (klen == 3 && memcmp(s + 2, "gid", 3) == 0)
			slot = &a->gid;
		else if (klen == 4 && memcmp(s + 2, "sgid", 4) == 0)
			slot = &a->sgid;
		if (slot != NULL) {
			if (*slot != NULL)
				return EINVAL;
			*slot = eq + 1;
			continue;
		}
		if (klen < 3 || memcmp(s + 2, "p-", 2) != 0 || a->np == MAX_SLOTS)
			return EINVAL;
		for (int j = 0; j < a->np; j++)
			if (a->pklen[j] == klen - 2 && memcmp(a->pkey[j], s + 4, klen - 2) == 0)
				return EINVAL;
		a->pkey[a->np] = s + 4; /* the slot name, pklen bytes */
		a->pklen[a->np] = klen - 2;
		a->pval[a->np] = eq + 1;
		a->np++;
	}
	if (a->profile == NULL || a->version == NULL || a->uid == NULL || a->gid == NULL)
		return EINVAL;
	return 0;
}

/* parse_dec parses a canonical unsigned decimal: digits only, no leading
 * zero, at most 20 digits, no overflow. */
static int parse_dec(const char *s, uint64_t *out)
{
	uint64_t v = 0;
	size_t n = strlen(s);
	if (n == 0 || n > 20 || (n > 1 && s[0] == '0'))
		return EINVAL;
	for (size_t i = 0; i < n; i++) {
		if (s[i] < '0' || s[i] > '9')
			return EINVAL;
		uint64_t d = (uint64_t)(s[i] - '0');
		if (v > (UINT64_MAX - d) / 10)
			return ERANGE;
		v = v * 10 + d;
	}
	*out = v;
	return 0;
}

/* ---- step 0: credentials ---- */

struct cred_state {
	uint32_t ruid, euid, suid;
	int securebits;
	uint64_t permitted, effective, inheritable, bounding, ambient;
	int last_cap;
};

#define CAPBIT(c) (1ULL << (c))
#define HELPER_CAPS (CAPBIT(VRTG_CAP_SETUID) | CAPBIT(VRTG_CAP_SETGID) | CAPBIT(VRTG_CAP_SETPCAP))

/* check_creds is the root launcher's credential assertion: root ids, no
 * securebits, permitted = bounding = {SETUID, SETGID, SETPCAP}, no
 * inheritable or ambient capability. */
static int check_creds(const struct cred_state *s)
{
#ifndef VRTG_MUT_STEP0_CREDS
	if (s->ruid != 0 || s->euid != 0 || s->suid != 0)
		return EPERM;
	if (s->securebits != 0)
		return EPERM;
	if (s->permitted != HELPER_CAPS || s->bounding != HELPER_CAPS)
		return EPERM;
	if (s->inheritable != 0 || s->ambient != 0)
		return EPERM;
	if (s->last_cap < VRTG_CAP_SETPCAP || s->last_cap > 63)
		return EPERM;
#else
	(void)s;
#endif
	return 0;
}

static int read_creds(struct cred_state *s)
{
	struct vrtg_cap_header h = {VRTG_CAP_VERSION_3, 0};
	struct vrtg_cap_data d[2];
	memset(s, 0, sizeof *s);
	if (sc3(SYS_getresuid, &s->ruid, &s->euid, &s->suid) < 0)
		return EPERM;
	s->securebits = (int)sc2(SYS_prctl, VRTG_PR_GET_SECUREBITS, 0);
	if (s->securebits < 0 || sc2(SYS_capget, &h, d) < 0)
		return EPERM;
	s->effective = d[0].effective | (uint64_t)d[1].effective << 32;
	s->permitted = d[0].permitted | (uint64_t)d[1].permitted << 32;
	s->inheritable = d[0].inheritable | (uint64_t)d[1].inheritable << 32;
	s->last_cap = -1;
	for (int c = 0; c < 64; c++) {
		long r = sc2(SYS_prctl, VRTG_PR_CAPBSET_READ, c);
		if (r < 0)
			break;
		s->last_cap = c;
		if (r == 1)
			s->bounding |= CAPBIT(c);
		if (sc5(SYS_prctl, VRTG_PR_CAP_AMBIENT, VRTG_PR_CAP_AMBIENT_IS_SET, c, 0, 0) == 1)
			s->ambient |= CAPBIT(c);
	}
	return 0;
}

/* ---- steps 0 and 16: fd layouts ---- */

typedef long (*fd_probe_fn)(int fd); /* F_GETFD flags, or < 0 when closed */

static long probe_fd(int fd) { return sc2(SYS_fcntl, fd, F_GETFD); }

/* check_incoming: fds 0 .. count-1 are open (0, 1 and 2 not close-on-exec),
 * nothing above is open up to bound, and count >= INCOMING_FIXED. */
static int check_incoming(fd_probe_fn probe, int bound, int *count)
{
	int n = 0;
	while (n < bound && probe(n) >= 0)
		n++;
#ifndef VRTG_MUT_STEP0_FDS
	if (n < INCOMING_FIXED)
		return EBADF;
	for (int fd = 0; fd < 3; fd++)
		if (probe(fd) & FD_CLOEXEC)
			return EBADF;
	for (int fd = n + 1; fd < bound; fd++)
		if (probe(fd) >= 0)
			return EBADF;
#endif
	*count = n;
	return 0;
}

/* check_outgoing: what survives the exec is exactly 0 .. 3+n-1 (open, not
 * close-on-exec; n counts the profile's descriptors and assets); the report
 * and workload fds are open and close-on-exec; every other open fd is
 * close-on-exec. */
static int check_outgoing(fd_probe_fn probe, int bound, int nfds)
{
#ifndef VRTG_MUT_STEP16_OUTGOING
	for (int fd = 0; fd < bound; fd++) {
		long f = probe(fd);
		if (fd < 3 + nfds) {
			if (f < 0 || (f & FD_CLOEXEC))
				return EBADF;
		} else if (fd == VRTG_GEN_REPORT_FD || fd == VRTG_GEN_WORKLOAD_FD) {
			if (f < 0 || !(f & FD_CLOEXEC))
				return EBADF;
		} else if (f >= 0 && !(f & FD_CLOEXEC)) {
			return EBADF;
		}
	}
#else
	(void)probe, (void)bound, (void)nfds;
#endif
	return 0;
}

/* check_fd_kind: a profile fd has its declared type and access mode. */
static int check_fd_kind(int fd, const struct vrtg_fd *want)
{
	struct stat st;
	long fl = sc2(SYS_fcntl, fd, F_GETFL);
	if (fl < 0 || sc2(SYS_fstat, fd, &st) < 0)
		return EBADF;
	if ((want->kind == VRTG_FD_REGULAR && !S_ISREG(st.st_mode)) ||
	    (want->kind == VRTG_FD_PIPE && !S_ISFIFO(st.st_mode)) ||
	    (want->kind == VRTG_FD_DIR && !S_ISDIR(st.st_mode)))
		return EBADF;
#ifndef VRTG_MUT_STEP0_SOCKET
	if (want->kind == VRTG_FD_SOCKET && !S_ISSOCK(st.st_mode))
		return EBADF;
#endif
	if ((fl & O_ACCMODE) != want->access)
		return EACCES;
	return 0;
}

#define VRTG_SOL_SOCKET 1
#define VRTG_SO_TYPE 3
#define VRTG_SO_ACCEPTCONN 30
#define VRTG_SO_DOMAIN 39
#define VRTG_AF_UNIX 1
#define VRTG_SOCK_STREAM 1

/* check_listener: a socket fd is a listening AF_UNIX stream socket. */
static int check_listener(int fd)
{
#ifndef VRTG_MUT_STEP0_SOCKET
	int v;
	unsigned int len;
	static const int opt[3] = {VRTG_SO_DOMAIN, VRTG_SO_TYPE, VRTG_SO_ACCEPTCONN};
	static const int want[3] = {VRTG_AF_UNIX, VRTG_SOCK_STREAM, 1};
	for (int i = 0; i < 3; i++) {
		v = -1, len = sizeof v;
		if (sc5(SYS_getsockopt, fd, VRTG_SOL_SOCKET, opt[i], &v, &len) < 0 || len != sizeof v || v != want[i])
			return EBADF;
	}
#else
	(void)fd;
#endif
	return 0;
}

#ifndef VRTG_LAUNCHER_UNIT

/* fd_bound is the fd scan bound: RLIMIT_NOFILE's hard limit, capped at the
 * default fs.nr_open. */
static int fd_bound(void)
{
	struct { uint64_t cur, max; } r;
	if (sc4(SYS_prlimit64, 0, 7, 0, &r) < 0)
		return FD_SCAN_CAP;
	return r.max > FD_SCAN_CAP ? FD_SCAN_CAP : (int)r.max;
}

/* ---- step 2: typed parameters ---- */

static const struct vrtg_profile *P;
static uint64_t slot_num[MAX_SLOTS];
static const char *slot_str[MAX_SLOTS];
static char argv_buf[ARGV_BUF];
static char *wargv[MAX_ARGS + 1];
static uint32_t target_uid, target_gid, target_sgid;
static int ngroups;

static int parse_id(const char *s, uint32_t *out)
{
	uint64_t v;
	if (parse_dec(s, &v) != 0 || v == 0 || v >= 0xffffffffULL)
		return EINVAL;
	*out = (uint32_t)v;
	return 0;
}

static int typed_params(const struct args *a)
{
	char num[24];
	size_t used = 0;

	if (parse_id(a->uid, &target_uid) != 0 || parse_id(a->gid, &target_gid) != 0)
		return EINVAL;
	/* The supplementary group: exactly when the profile names one, never
	 * the primary group. */
	ngroups = 0;
#ifndef VRTG_MUT_STEP2_SGID
	if ((P->group != VRTG_GROUP_NONE) != (a->sgid != NULL))
		return EINVAL;
#endif
	if (a->sgid != NULL) {
		if (parse_id(a->sgid, &target_sgid) != 0 || target_sgid == target_gid)
			return EINVAL;
		ngroups = 1;
	}
	if (a->np != P->nslots)
		return EINVAL;
	for (int i = 0; i < P->nslots; i++) {
		const struct vrtg_slot *s = &P->slots[i];
		size_t nl = strlen(s->name);
		const char *v = NULL;
		for (int j = 0; j < a->np; j++)
			if (a->pklen[j] == nl && memcmp(a->pkey[j], s->name, nl) == 0)
				v = a->pval[j];
		if (v == NULL)
			return EINVAL;
		if (s->type == VRTG_SLOT_DECIMAL) {
			if (parse_dec(v, &slot_num[i]) != 0)
				return EINVAL;
#ifndef VRTG_MUT_STEP2_RANGE
			if (slot_num[i] < s->min || slot_num[i] > s->max)
				return ERANGE;
#endif
		} else {
			slot_str[i] = NULL;
			for (int k = 0; k < s->nvalues; k++)
				if (strcmp(v, s->values[k]) == 0)
					slot_str[i] = s->values[k];
			if (slot_str[i] == NULL)
				return EINVAL;
		}
	}
	for (int i = 0; i < P->nargv; i++) {
		const struct vrtg_arg *t = &P->argv[i];
		const char *val = "", *suf = t->suffix != NULL && t->slot >= 0 ? t->suffix : "";
		size_t ll = strlen(t->literal), vl, sl = strlen(suf);
		if (t->slot >= 0) {
			if (P->slots[t->slot].type == VRTG_SLOT_ENUM) {
				val = slot_str[t->slot];
			} else {
				uint64_t x = slot_num[t->slot];
				char *e = num + sizeof num - 1;
				*e = '\0';
				do
					*--e = (char)('0' + x % 10);
				while ((x /= 10) != 0);
				val = e;
			}
		}
		vl = strlen(val);
		if (used + ll + vl + sl + 1 > sizeof argv_buf)
			return E2BIG;
		wargv[i] = argv_buf + used;
		memcpy(argv_buf + used, t->literal, ll);
		memcpy(argv_buf + used + ll, val, vl);
		memcpy(argv_buf + used + ll + vl, suf, sl + 1);
		used += ll + vl + sl + 1;
	}
	wargv[P->nargv] = NULL;
	return 0;
}

/* ---- step 3: workload ---- */

static int trusted_dir(int fd)
{
#ifndef VRTG_LAUNCHER_TEST_BUILD
	struct stat st;
	if (sc2(SYS_fstat, fd, &st) < 0 || !S_ISDIR(st.st_mode))
		return EPERM;
	if (st.st_uid != 0 || (st.st_mode & 022) != 0)
		return EPERM;
#else
	(void)fd;
#endif
	return 0;
}

/* open_trusted walks a compiled path component by component without
 * following any symlink, checks every directory (root-owned, not group or
 * other writable), and opens the file O_RDONLY|O_NOFOLLOW|O_CLOEXEC. The
 * test build reads base from its workload directory instead. */
static int open_trusted(const char *compiled, const char *base, int *wfd)
{
	static char path[512];
	const char *src = compiled;
#ifdef VRTG_LAUNCHER_TEST_BUILD
	static char tpath[512];
	size_t dl = strlen(VRTG_TEST_WORKLOAD_DIR), bl = strlen(base);
	if (dl + bl + 2 > sizeof tpath)
		return ENAMETOOLONG;
	memcpy(tpath, VRTG_TEST_WORKLOAD_DIR, dl);
	tpath[dl] = '/';
	memcpy(tpath + dl + 1, base, bl + 1);
	src = tpath;
#else
	(void)base;
#endif
	size_t len = strlen(src);
	if (len >= sizeof path || src[0] != '/')
		return ENAMETOOLONG;
	memcpy(path, src, len + 1);
	int dir = (int)sc4(SYS_openat, AT_FDCWD, "/", O_PATH | O_DIRECTORY | O_CLOEXEC, 0);
	if (dir < 0)
		return (int)-dir;
	char *comp = path + 1;
	for (;;) {
		char *slash = strchr(comp, '/');
		int err = trusted_dir(dir);
		if (err != 0) {
			sc1(SYS_close, dir);
			return err;
		}
		if (slash == NULL)
			break;
		*slash = '\0';
		int next = (int)sc4(SYS_openat, dir, comp, O_PATH | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC, 0);
		sc1(SYS_close, dir);
		if (next < 0)
			return (int)-next;
		dir = next;
		comp = slash + 1;
	}
	int fd = (int)sc4(SYS_openat, dir, comp, O_RDONLY | O_NOFOLLOW | O_CLOEXEC, 0);
	sc1(SYS_close, dir);
	if (fd < 0)
		return (int)-fd;
	*wfd = fd;
	return 0;
}

static int open_workload(int *wfd) { return open_trusted(P->workload, P->workload_base, wfd); }

/* file_sha256 hashes an open file from offset 0. */
static int file_sha256(int fd, uint8_t sum[32])
{
	struct vrtg_sha256 h;
	static uint8_t buf[65536];
	uint64_t off = 0;

	vrtg_sha256_init(&h);
	for (;;) {
		long n = sc4(SYS_pread64, fd, buf, sizeof buf, off);
		if (n == -EINTR)
			continue;
		if (n < 0)
			return (int)-n;
		if (n == 0)
			break;
		vrtg_sha256_update(&h, buf, (size_t)n);
		off += (uint64_t)n;
	}
	vrtg_sha256_final(&h, sum);
	return 0;
}

/* digest_in reports whether sum is one of n digests. */
static int digest_in(const uint8_t sum[32], const uint8_t (*digests)[32], int n)
{
	for (int i = 0; i < n; i++)
		if (memcmp(sum, digests[i], 32) == 0)
			return 1;
	return 0;
}

static int verify_workload(int fd)
{
	struct stat st;
	uint8_t sum[32];
	int err;

	if (sc2(SYS_fstat, fd, &st) < 0 || !S_ISREG(st.st_mode))
		return EPERM;
	if ((st.st_mode & 07777) != 0711)
		return EPERM;
#ifndef VRTG_LAUNCHER_TEST_BUILD
	if (st.st_uid != 0)
		return EPERM;
#endif
	if ((err = file_sha256(fd, sum)) != 0)
		return err;
#ifndef VRTG_MUT_STEP3_DIGEST
	return digest_in(sum, P->digests, P->ndigests) ? 0 : EBADMSG;
#else
	return 0;
#endif
}

/* verify_asset checks an asset: a regular file, root-owned, mode 0644 or
 * 0444 (read by the workload's uid through its descriptor's magic link,
 * written by no one but root), with one of its digests. */
static int verify_asset(int fd, const struct vrtg_asset *a)
{
	struct stat st;
	uint8_t sum[32];
	int err;

	if (sc2(SYS_fstat, fd, &st) < 0 || !S_ISREG(st.st_mode))
		return EPERM;
	if ((st.st_mode & 07777) != 0644 && (st.st_mode & 07777) != 0444)
		return EPERM;
#ifndef VRTG_LAUNCHER_TEST_BUILD
	if (st.st_uid != 0)
		return EPERM;
#endif
	if ((err = file_sha256(fd, sum)) != 0)
		return err;
#ifndef VRTG_MUT_STEP3_ASSET
	return digest_in(sum, a->digests, a->ndigests) ? 0 : EBADMSG;
#else
	(void)a;
	return 0;
#endif
}

#define MAX_ASSETS 2
static int asset_fd[MAX_ASSETS];

/* ---- step 4: signals and session ---- */

static int reset_signals(void)
{
#ifndef VRTG_MUT_STEP4_SIGNALS
	uint64_t none = 0;
	struct vrtg_k_sigaction dfl;
	memset(&dfl, 0, sizeof dfl); /* SIG_DFL */
	if (sc4(SYS_rt_sigprocmask, 2 /* SIG_SETMASK */, &none, 0, 8) < 0)
		return EINVAL;
	for (int sig = 1; sig <= 64; sig++) {
		if (sig == 9 || sig == 19) /* SIGKILL, SIGSTOP */
			continue;
		if (sc4(SYS_rt_sigaction, sig, &dfl, 0, 8) < 0)
			return EINVAL;
	}
#endif
	if (sc2(SYS_prctl, VRTG_PR_SET_PDEATHSIG, 0) < 0)
		return EINVAL;
#ifndef VRTG_MUT_STEP4_SETSID
	long r = sc0(SYS_setsid);
	if (r < 0)
		return (int)-r;
#endif
	return 0;
}

/* ---- step 5: fd renumbering ---- */

static int renumber(int wfd, int *R, int *W)
{
	*R = (int)sc3(SYS_fcntl, 3, F_DUPFD_CLOEXEC, VRTG_GEN_REPORT_FD);
	*W = (int)sc3(SYS_fcntl, wfd, F_DUPFD_CLOEXEC, VRTG_GEN_WORKLOAD_FD);
	if (*R != VRTG_GEN_REPORT_FD || *W != VRTG_GEN_WORKLOAD_FD)
		return EBADF;
	report_fd = *R;
	if (sc1(SYS_close, 3) < 0 || sc1(SYS_close, 4) < 0 || sc1(SYS_close, GATE_FD) < 0 || sc1(SYS_close, wfd) < 0)
		return EBADF;
	for (int k = 0; k < P->nfds; k++)
		if (sc3(SYS_dup3, INCOMING_FIXED + k, 3 + k, 0) != 3 + k)
			return EBADF;
	/* The assets follow, not close-on-exec; each was opened above every
	 * target (the lowest free numbers after the incoming fds and the
	 * workload), so no dup3 here replaces one not yet moved. */
	for (int i = 0; i < P->nassets; i++) {
		int to = 3 + P->nfds + i;
		if (asset_fd[i] <= to || sc3(SYS_dup3, asset_fd[i], to, 0) != to || sc1(SYS_close, asset_fd[i]) < 0)
			return EBADF;
		asset_fd[i] = to;
	}
#ifndef VRTG_MUT_STEP5_CLOEXEC
	if (sc3(SYS_close_range, 3 + P->nfds + P->nassets, ~0U, CLOSE_RANGE_CLOEXEC) < 0)
		return EBADF;
#endif
	return 0;
}

/* ---- step 13: Landlock ---- */

static uint64_t ll_fs_rights(int abi)
{
	uint64_t r = (1ULL << 13) - 1; /* ABI 1: EXECUTE .. MAKE_SYM */
	if (abi >= 2)
		r |= 1ULL << 13; /* REFER */
	if (abi >= 3)
		r |= 1ULL << 14; /* TRUNCATE */
	if (abi >= 5)
		r |= 1ULL << 15; /* IOCTL_DEV */
	return r;
}

static int add_rule(int rs, int fd, uint64_t rights)
{
	struct vrtg_landlock_path_beneath_attr pb = {rights, fd};
	if (rights == 0)
		return 0;
	return sc4(SYS_landlock_add_rule, rs, VRTG_LANDLOCK_RULE_PATH_BENEATH, &pb, 0) < 0 ? EINVAL : 0;
}

static int landlock(int W, uint32_t *enforced)
{
	long abi = sc3(SYS_landlock_create_ruleset, 0, 0, VRTG_LANDLOCK_CREATE_RULESET_VERSION);
	*enforced = 0;
	if (abi <= 0)
		return P->landlock_required ? EOPNOTSUPP : 0;
	struct vrtg_landlock_ruleset_attr attr;
	size_t size = 8;
	memset(&attr, 0, sizeof attr);
	uint64_t fs = ll_fs_rights((int)abi), file = fs & VRTG_LL_FS_FILE_RIGHTS;
	attr.handled_access_fs = fs;
	if (abi >= 4) {
		attr.handled_access_net = 3; /* BIND_TCP | CONNECT_TCP, no rule */
		size = 16;
	}
	if (abi >= 6) {
		attr.scoped = 3; /* ABSTRACT_UNIX_SOCKET | SIGNAL */
		size = 24;
	}
	int rs = (int)sc3(SYS_landlock_create_ruleset, &attr, size, 0);
	if (rs < 0)
		return (int)-rs;
	/* The kernel opens an exec target for reading too, so the workload rule
	 * grants READ_FILE with EXECUTE (EXECUTE alone fails the exec). */
	int err = add_rule(rs, W, (VRTG_LL_FS_EXECUTE | VRTG_LL_FS_READ_FILE) & file);
	for (int k = 0; err == 0 && k < P->nfds; k++)
		err = add_rule(rs, 3 + k, P->fds[k].landlock & file);
	for (int i = 0; err == 0 && i < P->nassets; i++)
		err = add_rule(rs, 3 + P->nfds + i, P->assets[i].landlock & file);
	for (int i = 0; err == 0 && i < P->npaths; i++) {
		int pfd = (int)sc4(SYS_openat, AT_FDCWD, P->paths[i].path, O_PATH | O_CLOEXEC, 0);
		if (pfd < 0) {
			err = (int)-pfd;
			break;
		}
		err = add_rule(rs, pfd, P->paths[i].rights & fs);
		sc1(SYS_close, pfd);
	}
#ifndef VRTG_MUT_STEP13_LANDLOCK
	if (err == 0 && sc2(SYS_landlock_restrict_self, rs, 0) < 0)
		err = EPERM;
#endif
	sc1(SYS_close, rs);
	if (err == 0)
		*enforced = (uint32_t)abi;
	return err;
}

/* ---- main ---- */

/* gate_wait: the first action. Block until the helper writes one byte to
 * the gate, which it does only once the launcher is in its leaf; on end of
 * file or any error, exit at once, having done nothing (no record either:
 * nothing of the launcher may run outside the leaf). */
static void gate_wait(void)
{
	char b;
	long n;
	do
		n = sc3(SYS_read, GATE_FD, &b, 1);
	while (n == -EINTR);
	if (n != 1)
		sc1(SYS_exit_group, GATE_EXIT);
}

int main(int argc, char **argv)
{
	struct args a;
	struct cred_state cs;
	struct vrtg_report rep;
	int err, count = 0, wfd = -1, R, W, bound;
	uint32_t applied = 0, ll_abi = 0;

#ifndef VRTG_MUT_GATE_LATE
	gate_wait();
#endif
	/* 0: argv shape, credentials, incoming layout (the count is matched
	 * against the profile once it is known, below). */
	if ((err = parse_argv(argc, argv, &a)) != 0)
		fail(S_SELF, err);
	if ((err = read_creds(&cs)) != 0)
		fail(S_SELF, err);
#ifndef VRTG_LAUNCHER_TEST_BUILD
	if ((err = check_creds(&cs)) != 0)
		fail(S_SELF, err);
#else
	if (cs.ruid == 0 || cs.euid == 0)
		fail(S_SELF, EPERM); /* the test build never runs as root */
#endif
	bound = fd_bound();
	if ((err = check_incoming(probe_fd, bound, &count)) != 0)
		fail(S_SELF, err);
#ifdef VRTG_MUT_GATE_LATE
	gate_wait();
#endif

	/* 1: profile lookup. */
	uint64_t ver;
	if (parse_dec(a.version, &ver) != 0 || ver == 0 || ver > 0xffff)
		fail(S_PROFILE, EINVAL);
	for (size_t i = 0; i < VRTG_NPROFILES; i++)
		if (strcmp(vrtg_profiles[i].name, a.profile) == 0 && vrtg_profiles[i].version == ver)
			P = &vrtg_profiles[i];
	if (P == NULL)
		fail(S_PROFILE, ENOENT);

	/* 0, completed: exactly 6+n fds, of the declared kinds. */
#ifndef VRTG_MUT_STEP0_FDS
	if (count != INCOMING_FIXED + P->nfds)
		fail(S_SELF, EBADF);
	{
		static const struct vrtg_fd report_pipe = {VRTG_FD_PIPE, O_WRONLY, 0}, image = {VRTG_FD_REGULAR, O_RDONLY, 0},
					    gate = {VRTG_FD_PIPE, O_RDONLY, 0};
		if (check_fd_kind(3, &report_pipe) != 0 || check_fd_kind(4, &image) != 0 || check_fd_kind(GATE_FD, &gate) != 0)
			fail(S_SELF, EBADF);
	}
	for (int k = 0; k < P->nfds; k++) {
		if ((err = check_fd_kind(INCOMING_FIXED + k, &P->fds[k])) != 0)
			fail(S_SELF, err);
		if (P->fds[k].kind == VRTG_FD_SOCKET && (err = check_listener(INCOMING_FIXED + k)) != 0)
			fail(S_SELF, err);
	}
#endif

	/* 2: typed parameters, workload argv. */
	if ((err = typed_params(&a)) != 0)
		fail(S_PARAMS, err);
	/* 3: workload open and verify, then the assets. */
	if ((err = open_workload(&wfd)) != 0 || (err = verify_workload(wfd)) != 0)
		fail(S_WORKLOAD, err);
	if (P->nassets > MAX_ASSETS)
		fail(S_WORKLOAD, E2BIG);
	for (int i = 0; i < P->nassets; i++)
		if ((err = open_trusted(P->assets[i].path, P->assets[i].base, &asset_fd[i])) != 0 ||
		    (err = verify_asset(asset_fd[i], &P->assets[i])) != 0)
			fail(S_WORKLOAD, err);
	/* 4: signals, session. */
	if ((err = reset_signals()) != 0)
		fail(S_SIGNALS, err);
	/* 5: fd renumbering. */
	if ((err = renumber(wfd, &R, &W)) != 0)
		fail(S_FDS, err);
	/* 6: rlimits, soft = hard. */
	for (int i = 0; i < P->nrlimits; i++) {
		const struct vrtg_rlimit *l = &P->rlimits[i];
		uint64_t v = l->value;
		if (l->slot >= 0) {
			/* (slot << shift) + value, never wrapping (the generator
			 * refuses a profile whose largest slot value would). */
			uint64_t s = slot_num[l->slot];
			if (l->shift > 40 || s > (UINT64_MAX >> l->shift) || (s << l->shift) > UINT64_MAX - l->value)
				fail(S_RLIMITS, ERANGE);
			v = (s << l->shift) + l->value;
		}
		struct { uint64_t cur, max; } r = {v, v};
		if (sc4(SYS_prlimit64, 0, l->resource, &r, 0) < 0)
			fail(S_RLIMITS, EPERM);
		applied |= 1u << l->resource;
	}
#ifndef VRTG_LAUNCHER_TEST_BUILD
	/* 7 to 10: groups, gid, bounding set, uid. */
	if (sc2(SYS_setgroups, ngroups, &target_sgid) < 0)
		fail(S_GROUPS, EPERM);
	if (sc3(SYS_setresgid, target_gid, target_gid, target_gid) < 0)
		fail(S_GID, EPERM);
	for (int c = 0; c <= cs.last_cap; c++)
		if (sc2(SYS_prctl, VRTG_PR_CAPBSET_DROP, c) < 0)
			fail(S_BOUNDING, EPERM);
#endif
	if (sc5(SYS_prctl, VRTG_PR_CAP_AMBIENT, VRTG_PR_CAP_AMBIENT_CLEAR_ALL, 0, 0, 0) < 0)
		fail(S_BOUNDING, EPERM);
#ifndef VRTG_LAUNCHER_TEST_BUILD
	if (sc3(SYS_setresuid, target_uid, target_uid, target_uid) < 0)
		fail(S_UID, EPERM);
#endif
	/* 11: every capability set empty. */
	{
		struct vrtg_cap_header h = {VRTG_CAP_VERSION_3, 0};
		struct vrtg_cap_data d[2];
		memset(d, 0, sizeof d);
		if (sc2(SYS_capset, &h, d) < 0)
			fail(S_CAPS, EPERM);
	}
	/* 12: no new privileges. */
	if (sc5(SYS_prctl, VRTG_PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0) < 0)
		fail(S_NNP, EPERM);
	/* 13: Landlock. */
	if ((err = landlock(W, &ll_abi)) != 0)
		fail(S_LANDLOCK, err);
	/* 14: the ready report. */
	memset(&rep, 0, sizeof rep);
	rep.magic = VRTG_REPORT_MAGIC, rep.format = VRTG_REPORT_FORMAT, rep.kind = VRTG_REPORT_READY;
	rep.step = S_REPORT, rep.launcher_version = LAUNCHER_VERSION;
	rep.profile_id = P->id, rep.profile_version = P->version;
	memcpy(rep.filter_sha256, P->filter_sha256, 32);
	rep.landlock_abi = ll_abi, rep.uid = target_uid, rep.gid = target_gid, rep.ngroups = (uint32_t)ngroups;
	rep.sgid = ngroups > 0 ? target_sgid : 0, rep.nassets = (uint32_t)P->nassets;
	rep.rlimits_applied = applied, rep.cap_last_cap = (uint32_t)cs.last_cap, rep.nfds = P->nfds;
#ifdef VRTG_LAUNCHER_TEST_BUILD
	rep.flags |= VRTG_REPORT_FLAG_TEST_BUILD;
#endif
	put_record(&rep);
	/* 15: seccomp; from here on write is allowed on the report fd only. */
	{
		struct vrtg_sock_fprog prog = {P->filter_len, P->filter};
		long r = sc3(SYS_seccomp, VRTG_SECCOMP_SET_MODE_FILTER, 0, &prog);
		if (r < 0)
			fail(S_SECCOMP, (int)-r);
	}
	/* 16: outgoing layout. */
	if ((err = check_outgoing(probe_fd, bound, P->nfds + P->nassets)) != 0)
		fail(S_OUTGOING, err);
	/* 17: exec the verified fd. */
	{
		static char *const empty_env[1] = {NULL};
		/* The generated env arrays end with NULL. */
		char *const *envp = P->nenv > 0 ? (char *const *)P->env : empty_env;
		long r = sc5(SYS_execveat, W, "", wargv, envp, AT_EMPTY_PATH);
#ifndef VRTG_MUT_STEP17_REPORT
		fail(S_EXEC, (int)-r);
#else
		(void)r;
		_exit(127);
#endif
	}
}

#endif /* VRTG_LAUNCHER_UNIT */
