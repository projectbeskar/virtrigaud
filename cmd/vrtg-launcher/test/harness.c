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
 * harness (tests only): prepares the state a launcher must clean up and
 * execs it. The Go tests start it with the incoming fd layout already in
 * place; it then ignores SIGPIPE and SIGHUP, blocks SIGUSR1 and SIGUSR2
 * (both survive an exec), optionally opens /dev/null at an extra fd number
 * or closes one, and execs the program after "--".
 *
 *   harness [--extra-fd=N] [--close-fd=N] -- program args...
 */
#include "../sys.h"

#include <signal.h>
#include <stdlib.h>

int main(int argc, char **argv)
{
	int i = 1;
	struct sigaction ign;
	sigset_t block;

	memset(&ign, 0, sizeof ign);
	ign.sa_handler = SIG_IGN;
	sigaction(SIGPIPE, &ign, NULL);
	sigaction(SIGHUP, &ign, NULL);
	sigemptyset(&block);
	sigaddset(&block, SIGUSR1);
	sigaddset(&block, SIGUSR2);
	sigprocmask(SIG_BLOCK, &block, NULL);

	for (; i < argc && strcmp(argv[i], "--") != 0; i++) {
		if (strncmp(argv[i], "--extra-fd=", 11) == 0) {
			int fd = atoi(argv[i] + 11);
			int n = open("/dev/null", O_RDONLY);
			if (n < 0 || dup2(n, fd) != fd)
				return 2;
			if (n != fd)
				close(n);
		} else if (strncmp(argv[i], "--close-fd=", 11) == 0) {
			close(atoi(argv[i] + 11));
		} else {
			return 2;
		}
	}
	if (i + 1 >= argc)
		return 2;
	execv(argv[i + 1], argv + i + 1);
	return 3;
}
