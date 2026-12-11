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
 * unittest (tests only): the launcher's pure checks against fixtures, for
 * the parts an unprivileged process cannot reach for real: the root
 * credential assertion of step 0, and the fd-layout assertions of steps 0
 * and 16 on layouts a correct launcher never produces. Built from
 * launcher.c itself (VRTG_LAUNCHER_UNIT leaves out main), so a mutation
 * build of the launcher is a mutation build of these checks too.
 */
#define VRTG_LAUNCHER_UNIT
#include "../launcher.c"

#include <stdio.h>

static int failures;

#define EXPECT(cond, what)                                                    \
	do {                                                                  \
		if (!(cond)) {                                                \
			printf("FAIL %s:%d %s\n", __FILE__, __LINE__, what); \
			failures++;                                           \
		}                                                             \
	} while (0)

/* An fd table fixture: flags[fd] = -1 closed, else F_GETFD flags. */
static long table[256];
static long fixture(int fd) { return fd < 256 ? table[fd] : -1; }
static void layout(const int *open_fds, int n, const int *cloexec, int nc)
{
	for (int i = 0; i < 256; i++)
		table[i] = -1;
	for (int i = 0; i < n; i++)
		table[open_fds[i]] = 0;
	for (int i = 0; i < nc; i++)
		table[cloexec[i]] = FD_CLOEXEC;
}

static void test_creds(void)
{
	struct cred_state good = {0, 0, 0, 0, HELPER_CAPS, HELPER_CAPS, 0, HELPER_CAPS, 0, 40}, s;
	EXPECT(check_creds(&good) == 0, "the helper's credentials pass");
	s = good, s.ruid = 1000;
	EXPECT(check_creds(&s) == EPERM, "a non-root real uid is refused");
	s = good, s.euid = 1;
	EXPECT(check_creds(&s) == EPERM, "a non-root effective uid is refused");
	s = good, s.suid = 1;
	EXPECT(check_creds(&s) == EPERM, "a non-root saved uid is refused");
	s = good, s.securebits = 1;
	EXPECT(check_creds(&s) == EPERM, "securebits are refused");
	s = good, s.permitted |= CAPBIT(21);
	EXPECT(check_creds(&s) == EPERM, "an extra permitted capability is refused");
	s = good, s.permitted &= ~CAPBIT(VRTG_CAP_SETPCAP);
	EXPECT(check_creds(&s) == EPERM, "a missing permitted capability is refused");
	s = good, s.bounding |= CAPBIT(0);
	EXPECT(check_creds(&s) == EPERM, "an extra bounding capability is refused");
	s = good, s.inheritable = CAPBIT(0);
	EXPECT(check_creds(&s) == EPERM, "an inheritable capability is refused");
	s = good, s.ambient = CAPBIT(VRTG_CAP_SETUID);
	EXPECT(check_creds(&s) == EPERM, "an ambient capability is refused");
}

static void test_incoming(void)
{
	int count = 0;
	static const int ok[] = {0, 1, 2, 3, 4, 5, 6};
	layout(ok, 7, NULL, 0);
	EXPECT(check_incoming(fixture, 256, &count) == 0 && count == 7, "a contiguous layout passes");
	static const int nogate[] = {0, 1, 2, 3, 4};
	layout(nogate, 5, NULL, 0);
	EXPECT(check_incoming(fixture, 256, &count) == EBADF, "a missing gate fd is refused");
	layout(ok, 7, NULL, 0);
	EXPECT(check_incoming(fixture, 256, &count) == 0 && count == 7, "a contiguous layout passes");
	static const int gap[] = {0, 1, 2, 3, 4, 5, 6, 9};
	layout(gap, 8, NULL, 0);
	EXPECT(check_incoming(fixture, 256, &count) == EBADF, "an fd above a gap is refused");
	static const int high[] = {0, 1, 2, 3, 4, 255};
	layout(high, 6, NULL, 0);
	EXPECT(check_incoming(fixture, 256, &count) == EBADF, "an fd at the scan bound is refused");
	static const int few[] = {0, 1, 2, 3};
	layout(few, 4, NULL, 0);
	EXPECT(check_incoming(fixture, 256, &count) == EBADF, "a missing image fd is refused");
	static const int nostdin[] = {1, 2, 3, 4, 5};
	layout(nostdin, 5, NULL, 0);
	EXPECT(check_incoming(fixture, 256, &count) == EBADF, "a missing fd 0 is refused");
	static const int std[] = {0, 2, 3, 4}, stdce[] = {1};
	layout(std, 4, stdce, 1);
	EXPECT(check_incoming(fixture, 256, &count) == EBADF, "a close-on-exec stdout is refused");
}

static void test_outgoing(void)
{
	static const int keep2[] = {0, 1, 2, 3, 4}, ce[] = {100, 101}, ce5[] = {5, 6, 100, 101};
	layout(keep2, 5, ce, 2);
	EXPECT(check_outgoing(fixture, 256, 2) == 0, "the n=2 layout passes");
	layout(keep2, 5, ce5, 4);
	EXPECT(check_outgoing(fixture, 256, 2) == 0, "close-on-exec leftovers pass");
	static const int leak[] = {0, 1, 2, 3, 4, 5};
	layout(leak, 6, ce, 2);
	EXPECT(check_outgoing(fixture, 256, 2) == EBADF, "an inherited extra fd is refused");
	static const int noR[] = {101};
	layout(keep2, 5, noR, 1);
	EXPECT(check_outgoing(fixture, 256, 2) == EBADF, "a missing report fd is refused");
	static const int Ropen[] = {0, 1, 2, 3, 4, 100}, Wce[] = {101};
	layout(Ropen, 6, Wce, 1);
	EXPECT(check_outgoing(fixture, 256, 2) == EBADF, "a report fd that survives the exec is refused");
	static const int short1[] = {0, 1, 2, 3};
	layout(short1, 4, ce, 2);
	EXPECT(check_outgoing(fixture, 256, 2) == EBADF, "a missing profile fd is refused");
	static const int p3ce[] = {3, 100, 101}, rest[] = {0, 1, 2, 4};
	layout(rest, 4, p3ce, 3);
	EXPECT(check_outgoing(fixture, 256, 2) == EBADF, "a close-on-exec profile fd is refused");
}

static void test_parse(void)
{
	struct args a;
	uint64_t v;
	char *ok[] = {"l", "--profile=selftest", "--version=1", "--uid=1", "--gid=1", "--p-mode=all", NULL};
	EXPECT(parse_argv(6, ok, &a) == 0 && a.np == 1 && a.pklen[0] == 4, "a valid argv parses");
	char *dup[] = {"l", "--profile=a", "--profile=b", "--version=1", "--uid=1", "--gid=1", NULL};
	EXPECT(parse_argv(6, dup, &a) == EINVAL, "a duplicate key is refused");
	char *dupp[] = {"l", "--profile=a", "--version=1", "--uid=1", "--gid=1", "--p-x=1", "--p-x=2", NULL};
	EXPECT(parse_argv(7, dupp, &a) == EINVAL, "a duplicate slot is refused");
	EXPECT(parse_dec("0", &v) == 0 && v == 0, "0 parses");
	EXPECT(parse_dec("18446744073709551615", &v) == 0 && v == UINT64_MAX, "the largest decimal parses");
	EXPECT(parse_dec("18446744073709551616", &v) != 0, "an overflow is refused");
	EXPECT(parse_dec("01", &v) != 0 && parse_dec("+1", &v) != 0 && parse_dec("", &v) != 0, "non-canonical decimals are refused");
}

int main(void)
{
	test_creds();
	test_incoming();
	test_outgoing();
	test_parse();
	if (failures != 0) {
		printf("unittest: %d failure(s)\n", failures);
		return 1;
	}
	printf("unittest: ok\n");
	return 0;
}
