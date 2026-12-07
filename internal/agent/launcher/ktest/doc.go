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

// Package ktest holds the launcher's real-kernel tests (development builds
// only). They run the unprivileged test build of cmd/vrtg-launcher (built
// by hack/launcher.sh test, named by VRTG_LAUNCHER_TEST_DIR) as a normal
// user: the launcher sets no-new-privileges, applies Landlock when the host
// has it, loads the generated seccomp program and execs the selftest
// program, whose self-observation and probe results the tests compare with
// the profile and the golden table. Without VRTG_LAUNCHER_TEST_DIR the tests
// skip, unless VRTG_LAUNCHER_TEST_REQUIRED is set.
package ktest
