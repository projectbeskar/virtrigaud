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
 * launcher. A host helper starts it as root, in a fresh leaf cgroup, with a
 * fixed fd layout; it drops to the profile's uid with no capability, no new
 * privileges, Landlock and a seccomp filter, and executes the verified
 * workload. It is static, single-threaded and takes no input beyond argv
 * and the inherited descriptors; every profile is compiled in.
 *
 * Incoming fds: 0 /dev/null, 1 stdout, 2 stderr, 3 the report pipe (write
 * end), 4 the launcher's own image, 5 .. 4+n the profile's n descriptors.
 *
 * argv: --profile=<name> --version=<n> --uid=<n> --gid=<n> [--p-<slot>=<v>]...
 *
 * Steps, in this order; a failing step writes an error record {step, errno}
 * to the report pipe and exits 127:
 *   0 self-check (argv shape, credentials, the incoming fd layout)
 *   1 profile lookup        2 typed parameters and the workload's argv
 *   3 workload open and verify (path walk, owner, mode 0711, SHA-256)
 *   4 signals unblocked and default, own session, no parent-death signal
 *   5 fd renumbering        6 rlimits      7 groups      8 gid
 *   9 bounding and ambient sets cleared   10 uid       11 capabilities 0
 *  12 no new privileges    13 Landlock    14 ready report
 *  15 seccomp              16 outgoing fd layout       17 exec of the fd
 *
 * The unprivileged test build (VRTG_LAUNCHER_TEST_BUILD) skips only what
 * needs root (the root credential check, ownership checks, steps 7 to 10
 * except the ambient clear) and runs workloads from a compiled test
 * directory; the shipped build refuses that macro and every mutation macro.
 */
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
#define INCOMING_FIXED 5 /* 0, 1, 2, report, image */

#if defined(VRTG_LAUNCHER_SHIPPED) && (defined(VRTG_LAUNCHER_TEST_BUILD) || defined(VRTG_MUTATION))
#error "the shipped launcher build never carries the test build or a mutation"
#endif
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
	const char *profile, *version, *uid, *gid;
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
 * nothing above is open up to bound, and count >= 5. */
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
 * close-on-exec); the report and workload fds are open and close-on-exec;
 * every other open fd is close-on-exec. */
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
	    (want->kind == VRTG_FD_PIPE && !S_ISFIFO(st.st_mode)))
		return EBADF;
	if ((fl & O_ACCMODE) != want->access)
		return EACCES;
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
static uint32_t target_uid, target_gid;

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
		const char *val = "";
		size_t ll = strlen(t->literal), vl;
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
		if (used + ll + vl + 1 > sizeof argv_buf)
			return E2BIG;
		wargv[i] = argv_buf + used;
		memcpy(argv_buf + used, t->literal, ll);
		memcpy(argv_buf + used + ll, val, vl + 1);
		used += ll + vl + 1;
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

/* open_workload walks the compiled path component by component without
 * following any symlink, checks every directory (root-owned, not group or
 * other writable), and opens the file O_RDONLY|O_NOFOLLOW|O_CLOEXEC. */
static int open_workload(int *wfd)
{
	static char path[512];
	const char *src = P->workload;
#ifdef VRTG_LAUNCHER_TEST_BUILD
	static char tpath[512];
	size_t dl = strlen(VRTG_TEST_WORKLOAD_DIR), bl = strlen(P->workload_base);
	if (dl + bl + 2 > sizeof tpath)
		return ENAMETOOLONG;
	memcpy(tpath, VRTG_TEST_WORKLOAD_DIR, dl);
	tpath[dl] = '/';
	memcpy(tpath + dl + 1, P->workload_base, bl + 1);
	src = tpath;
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

static int verify_workload(int fd)
{
	struct stat st;
	struct vrtg_sha256 h;
	static uint8_t buf[65536];
	uint8_t sum[32];
	uint64_t off = 0;

	if (sc2(SYS_fstat, fd, &st) < 0 || !S_ISREG(st.st_mode))
		return EPERM;
	if ((st.st_mode & 07777) != 0711)
		return EPERM;
#ifndef VRTG_LAUNCHER_TEST_BUILD
	if (st.st_uid != 0)
		return EPERM;
#endif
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
#ifndef VRTG_MUT_STEP3_DIGEST
	for (int i = 0; i < P->ndigests; i++)
		if (memcmp(sum, P->digests[i], 32) == 0)
			return 0;
	return EBADMSG;
#else
	return 0;
#endif
}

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
	if (sc1(SYS_close, 3) < 0 || sc1(SYS_close, 4) < 0 || sc1(SYS_close, wfd) < 0)
		return EBADF;
	for (int k = 0; k < P->nfds; k++)
		if (sc3(SYS_dup3, 5 + k, 3 + k, 0) != 3 + k)
			return EBADF;
#ifndef VRTG_MUT_STEP5_CLOEXEC
	if (sc3(SYS_close_range, 3 + P->nfds, ~0U, CLOSE_RANGE_CLOEXEC) < 0)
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

int main(int argc, char **argv)
{
	struct args a;
	struct cred_state cs;
	struct vrtg_report rep;
	int err, count = 0, wfd = -1, R, W, bound;
	uint32_t applied = 0, ll_abi = 0;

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

	/* 1: profile lookup. */
	uint64_t ver;
	if (parse_dec(a.version, &ver) != 0 || ver == 0 || ver > 0xffff)
		fail(S_PROFILE, EINVAL);
	for (size_t i = 0; i < VRTG_NPROFILES; i++)
		if (strcmp(vrtg_profiles[i].name, a.profile) == 0 && vrtg_profiles[i].version == ver)
			P = &vrtg_profiles[i];
	if (P == NULL)
		fail(S_PROFILE, ENOENT);

	/* 0, completed: exactly 5+n fds, of the declared kinds. */
#ifndef VRTG_MUT_STEP0_FDS
	if (count != INCOMING_FIXED + P->nfds)
		fail(S_SELF, EBADF);
	{
		static const struct vrtg_fd report_pipe = {VRTG_FD_PIPE, O_WRONLY, 0}, image = {VRTG_FD_REGULAR, O_RDONLY, 0};
		if (check_fd_kind(3, &report_pipe) != 0 || check_fd_kind(4, &image) != 0)
			fail(S_SELF, EBADF);
	}
	for (int k = 0; k < P->nfds; k++)
		if ((err = check_fd_kind(5 + k, &P->fds[k])) != 0)
			fail(S_SELF, err);
#endif

	/* 2: typed parameters, workload argv. */
	if ((err = typed_params(&a)) != 0)
		fail(S_PARAMS, err);
	/* 3: workload open and verify. */
	if ((err = open_workload(&wfd)) != 0 || (err = verify_workload(wfd)) != 0)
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
		uint64_t v = l->slot >= 0 ? slot_num[l->slot] : l->value;
		struct { uint64_t cur, max; } r = {v, v};
		if (sc4(SYS_prlimit64, 0, l->resource, &r, 0) < 0)
			fail(S_RLIMITS, EPERM);
		applied |= 1u << l->resource;
	}
#ifndef VRTG_LAUNCHER_TEST_BUILD
	/* 7 to 10: groups, gid, bounding set, uid. */
	if (sc2(SYS_setgroups, 0, 0) < 0)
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
	rep.landlock_abi = ll_abi, rep.uid = target_uid, rep.gid = target_gid, rep.ngroups = 0;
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
	if ((err = check_outgoing(probe_fd, bound, P->nfds)) != 0)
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
