//go:build virtrigaud_dev && linux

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

package ktest

import (
	"bytes"
	"errors"
	"strings"
	"syscall"
	"testing"

	"github.com/projectbeskar/virtrigaud/internal/agent/launcher/report"
)

// replace returns args with the argument starting with prefix replaced by
// with (dropped when with is empty).
func replace(args []string, prefix, with string) []string {
	var out []string
	for _, a := range args {
		if strings.HasPrefix(a, prefix) {
			if with != "" {
				out = append(out, with)
			}
			continue
		}
		out = append(out, a)
	}
	return out
}

// TestArgvAndTypedParameters: the argv grammar (step 0), the profile key
// (step 1) and the typed parameters (step 2) refuse every malformed input
// with the step's error record.
func TestArgvAndTypedParameters(t *testing.T) {
	base := selftestArgs("selftest", "report", testFsize)
	many := append([]string{}, base...)
	for len(many) < 33 {
		many = append(many, "--p-mode=report")
	}
	cases := []struct {
		name  string
		args  []string
		step  uint32
		errno syscall.Errno
	}{
		{"no arguments", nil, 0, syscall.EINVAL},
		{"missing profile", replace(base, "--profile=", ""), 0, syscall.EINVAL},
		{"missing uid", replace(base, "--uid=", ""), 0, syscall.EINVAL},
		{"unknown key", append(append([]string{}, base...), "--foo=1"), 0, syscall.EINVAL},
		{"no equals sign", replace(base, "--uid=", "--uid"), 0, syscall.EINVAL},
		{"empty value", replace(base, "--gid=", "--gid="), 0, syscall.EINVAL},
		{"single dash", replace(base, "--gid=", "-gid=1"), 0, syscall.EINVAL},
		{"upper-case key", replace(base, "--gid=", "--GID=1"), 0, syscall.EINVAL},
		{"duplicate key", append(append([]string{}, base...), "--version=1"), 0, syscall.EINVAL},
		{"duplicate slot", append(append([]string{}, base...), "--p-mode=all"), 0, syscall.EINVAL},
		{"too many arguments", many, 0, syscall.E2BIG},
		{"over-long argument", replace(base, "--p-mode=", "--p-mode="+strings.Repeat("a", 300)), 0, syscall.EINVAL},
		{"unknown profile", replace(base, "--profile=", "--profile=qemu-img"), 1, syscall.ENOENT},
		{"unknown version", replace(base, "--version=", "--version=2"), 1, syscall.ENOENT},
		{"non-canonical version", replace(base, "--version=", "--version=01"), 1, syscall.EINVAL},
		{"version zero", replace(base, "--version=", "--version=0"), 1, syscall.EINVAL},
		{"uid zero", replace(base, "--uid=", "--uid=0"), 2, syscall.EINVAL},
		{"uid -1", replace(base, "--uid=", "--uid=4294967295"), 2, syscall.EINVAL},
		{"gid not a number", replace(base, "--gid=", "--gid=abc"), 2, syscall.EINVAL},
		{"missing slot", replace(base, "--p-fsize=", ""), 2, syscall.EINVAL},
		{"unknown slot", replace(base, "--p-fsize=", "--p-size=4096"), 2, syscall.EINVAL},
		{"enum value", replace(base, "--p-mode=", "--p-mode=ALL"), 2, syscall.EINVAL},
		{"enum prefix", replace(base, "--p-mode=", "--p-mode=al"), 2, syscall.EINVAL},
		{"decimal below range", replace(base, "--p-fsize=", "--p-fsize=4095"), 2, syscall.ERANGE},
		{"decimal above range", replace(base, "--p-fsize=", "--p-fsize=1099511627777"), 2, syscall.ERANGE},
		{"decimal leading zero", replace(base, "--p-fsize=", "--p-fsize=04096"), 2, syscall.EINVAL},
		{"decimal sign", replace(base, "--p-fsize=", "--p-fsize=+4096"), 2, syscall.EINVAL},
		{"decimal overflow", replace(base, "--p-fsize=", "--p-fsize=18446744073709551616"), 2, syscall.EINVAL},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			refused(t, launch(t, spec{args: tc.args, fds: profileFDs(t, 2)}), tc.step, tc.errno)
		})
	}
	t.Run("bounds accepted", func(t *testing.T) {
		for _, v := range []string{"4096", "1099511627776"} {
			succeed(t, launch(t, spec{args: replace(base, "--p-fsize=", "--p-fsize="+v), fds: profileFDs(t, 2)}))
		}
	})
}

// FuzzLauncherArgv drives the test build with arbitrary argv: whatever the
// input, the launcher either runs the workload (exit 0 after one ready
// record) or refuses at step 0, 1 or 2 with an error record and exit 127;
// it never dies of a signal, never exits otherwise, and never runs the
// workload after an error record. Arguments are NUL-separated.
func FuzzLauncherArgv(f *testing.F) {
	f.Add([]byte(strings.Join(selftestArgs("selftest", "report", testFsize), "\x00")))
	f.Add([]byte(strings.Join(selftestArgs("selftest", "all", 4096), "\x00")))
	f.Add([]byte("--profile=selftest\x00--version=1"))
	f.Add([]byte("--p-=\x00--=\x00--profile==\x00--version=99999999999999999999999"))
	f.Add([]byte(strings.Repeat("--p-a=1\x00", 40)))
	f.Fuzz(func(t *testing.T, in []byte) {
		if len(in) > 4096 || bytes.IndexByte(in, 0) < 0 && len(in) > 512 {
			return
		}
		args := strings.Split(string(in), "\x00")
		if len(args) > 40 {
			args = args[:40]
		}
		r := launch(t, spec{args: args, fds: profileFDs(t, 2)})
		if r.signaled {
			t.Fatalf("launcher died of a signal on %q", args)
		}
		switch r.exit {
		case 0:
			if _, err := report.ExecAttempted(r.records); err != nil {
				t.Fatalf("exit 0 without a clean ready record on %q: %v", args, err)
			}
		case 127:
			_, err := report.ExecAttempted(r.records)
			var se *report.StepError
			if !errors.As(err, &se) || se.Step > 2 || r.stdout != "" {
				t.Fatalf("exit 127 on %q: outcome %v, stdout %q", args, err, r.stdout)
			}
		default:
			t.Fatalf("exit %d on %q", r.exit, args)
		}
	})
}
