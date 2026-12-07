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
 * vrtg-launcher-selftest (development builds only, never in a release
 * artefact): the launcher's end-to-end probe. Run by the launcher under the
 * selftest profile, it reports on stdout, one "key value..." line each:
 * its argv, its ids, capability sets, NoNewPrivs and Seccomp_filters (from
 * /proc/self/status), its own fd table, signal dispositions and mask, its
 * session, rlimits, a Landlock-denied open, the reopen of each profile fd
 * through /proc/self/fd, and (mode "all") every golden call of the probe
 * table with the raw kernel result. Only raw system calls, no stdio.
 */
#include "sys.h"
#include "probes_gen.h"

static char out[1 << 16];
static size_t outn;

static void flush(void)
{
	size_t off = 0;
	while (off < outn) {
		long n = sc3(SYS_write, 1, out + off, outn - off);
		if (n == -EINTR)
			continue;
		if (n <= 0)
			break;
		off += (size_t)n;
	}
	outn = 0;
}

static void puts_(const char *s)
{
	size_t n = strlen(s);
	if (outn + n > sizeof out)
		flush();
	if (n > sizeof out)
		n = sizeof out;
	memcpy(out + outn, s, n);
	outn += n;
}

static void putdec(long v)
{
	char b[24], *e = b + sizeof b - 1;
	unsigned long x = v < 0 ? 0UL - (unsigned long)v : (unsigned long)v;
	*e = '\0';
	do
		*--e = (char)('0' + x % 10);
	while ((x /= 10) != 0);
	if (v < 0)
		*--e = '-';
	puts_(e);
}

static void puthex(uint64_t v)
{
	char b[17];
	for (int i = 15; i >= 0; i--, v >>= 4)
		b[i] = "0123456789abcdef"[v & 15];
	b[16] = '\0';
	puts_(b);
}

static void status_lines(void)
{
	static const char *const keys[] = {"Uid:", "Gid:", "Groups:", "CapInh:", "CapPrm:", "CapEff:", "CapBnd:",
					   "CapAmb:", "NoNewPrivs:", "Seccomp:", "Seccomp_filters:", "SigBlk:",
					   "SigIgn:", "SigCgt:"};
	static char buf[8192];
	size_t n = 0;
	long fd = sc4(SYS_openat, AT_FDCWD, "/proc/self/status", O_RDONLY | O_CLOEXEC, 0);
	if (fd < 0) {
		puts_("status_error ");
		putdec(fd);
		puts_("\n");
		return;
	}
	for (;;) {
		long r = sc3(SYS_read, fd, buf + n, sizeof buf - 1 - n);
		if (r <= 0)
			break;
		n += (size_t)r;
	}
	sc1(SYS_close, fd);
	buf[n] = '\0';
	for (char *line = buf; *line != '\0';) {
		char *nl = strchr(line, '\n');
		if (nl != NULL)
			*nl = '\0';
		for (size_t k = 0; k < sizeof keys / sizeof keys[0]; k++)
			if (strncmp(line, keys[k], strlen(keys[k])) == 0) {
				puts_("status ");
				for (char *c = line; *c != '\0'; c++)
					if (*c == '\t')
						*c = ' ';
				puts_(line);
				puts_("\n");
			}
		if (nl == NULL)
			break;
		line = nl + 1;
	}
}

static void result(long r)
{
	if (r >= 0)
		puts_("ok");
	else
		putdec(r);
}

int main(int argc, char **argv)
{
	int all = argc >= 2 && strcmp(argv[argc - 1], "all") == 0;

	puts_("selftest 1\n");
	for (int i = 0; i < argc; i++) {
		puts_("argv ");
		putdec(i);
		puts_(" ");
		puts_(argv[i]);
		puts_("\n");
	}
	status_lines();
	{
		uint32_t r, e, s, g1, g2, g3;
		sc3(SYS_getresuid, &r, &e, &s);
		sc3(SYS_getresgid, &g1, &g2, &g3);
		puts_("ids ");
		putdec(r), puts_(" "), putdec(e), puts_(" "), putdec(s), puts_(" ");
		putdec(g1), puts_(" "), putdec(g2), puts_(" "), putdec(g3), puts_("\n");
		puts_("groups ");
		putdec(sc2(SYS_getgroups, 0, 0));
		puts_("\n");
	}
	{
		struct vrtg_cap_header h = {VRTG_CAP_VERSION_3, 0};
		struct vrtg_cap_data d[2];
		memset(d, 0, sizeof d);
		sc2(SYS_capget, &h, d);
		puts_("caps eff ");
		puthex(d[0].effective | (uint64_t)d[1].effective << 32);
		puts_(" prm ");
		puthex(d[0].permitted | (uint64_t)d[1].permitted << 32);
		puts_(" inh ");
		puthex(d[0].inheritable | (uint64_t)d[1].inheritable << 32);
		puts_("\n");
	}
	for (int fd = 0; fd < 1024; fd++) {
		long f = sc2(SYS_fcntl, fd, F_GETFD);
		if (f < 0)
			continue;
		puts_("fd ");
		putdec(fd);
		puts_(" cloexec ");
		putdec(f & FD_CLOEXEC);
		puts_(" acc ");
		putdec(sc2(SYS_fcntl, fd, F_GETFL) & O_ACCMODE);
		puts_("\n");
	}
	for (int sig = 1; sig <= 64; sig++) {
		struct vrtg_k_sigaction old;
		memset(&old, 0, sizeof old);
		if (sc4(SYS_rt_sigaction, sig, 0, &old, 8) == 0 && old.handler != 0) {
			puts_("sigaction ");
			putdec(sig);
			puts_(" ");
			puthex(old.handler);
			puts_("\n");
		}
	}
	{
		uint64_t mask = 0;
		sc4(SYS_rt_sigprocmask, 0 /* SIG_BLOCK */, 0, &mask, 8);
		puts_("sigmask ");
		puthex(mask);
		puts_("\nsid ");
		putdec(sc1(SYS_getsid, 0));
		puts_(" pid ");
		putdec(sc0(SYS_getpid));
		puts_("\n");
	}
	{
		static const struct {
			const char *name;
			int res;
		} lim[] = {{"cpu", 0}, {"fsize", 1}, {"core", 4}, {"nproc", 6}, {"nofile", 7}, {"memlock", 8}, {"as", 9}};
		for (size_t i = 0; i < sizeof lim / sizeof lim[0]; i++) {
			struct { uint64_t cur, max; } r = {0, 0};
			sc4(SYS_prlimit64, 0, lim[i].res, 0, &r);
			puts_("rlimit ");
			puts_(lim[i].name);
			puts_(" ");
			putdec((long)r.cur);
			puts_(" ");
			putdec((long)r.max);
			puts_("\n");
		}
	}
	{
		long fd = sc4(SYS_openat, AT_FDCWD, "/etc/passwd", O_RDONLY | O_CLOEXEC, 0);
		puts_("landlock_denied_open ");
		result(fd);
		puts_("\n");
		if (fd >= 0)
			sc1(SYS_close, fd);
	}
	for (int fd = 3; fd < 16; fd++) {
		char path[32] = "/proc/self/fd/";
		if (sc2(SYS_fcntl, fd, F_GETFD) < 0)
			continue;
		path[14] = (char)('0' + fd / 10);
		path[15] = (char)('0' + fd % 10);
		path[16] = '\0';
		if (fd < 10)
			path[14] = (char)('0' + fd), path[15] = '\0';
		long r = sc4(SYS_openat, AT_FDCWD, path, O_RDONLY | O_CLOEXEC, 0);
		puts_("reopen ");
		putdec(fd);
		puts_(" ");
		result(r);
		puts_("\n");
		if (r >= 0)
			sc1(SYS_close, r);
	}
	if (all) {
		flush();
		for (size_t i = 0; i < VRTG_NPROBES; i++) {
			const struct vrtg_probe *p = &vrtg_probes[i];
			long r = sc6(p->nr, (long)p->args[0], (long)p->args[1], (long)p->args[2], (long)p->args[3],
				     (long)p->args[4], (long)p->args[5]);
			puts_("probe ");
			puts_(p->name);
			puts_(" ");
			result(r);
			puts_("\n");
		}
	}
	puts_("end\n");
	flush();
	return 0;
}
