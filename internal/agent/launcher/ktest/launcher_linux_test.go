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
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/projectbeskar/virtrigaud/internal/agent/launcher/golden"
	"github.com/projectbeskar/virtrigaud/internal/agent/launcher/profile"
	"github.com/projectbeskar/virtrigaud/internal/agent/launcher/report"
)

const testFsize = 1 << 20

// landlockABI is the host's Landlock ABI (0: none).
func landlockABI() uint32 {
	abi, _, errno := syscall.Syscall(444, 0, 0, 1) // landlock_create_ruleset(NULL, 0, VERSION)
	if errno != 0 {
		return 0
	}
	return uint32(abi)
}

// TestUnitChecks runs the launcher's C unit test (the root credential
// assertion and the fd-layout assertions on fixtures).
func TestUnitChecks(t *testing.T) {
	out, err := exec.Command(filepath.Join(testDir(t), "unittest")).CombinedOutput() // #nosec G204 -- the test build
	if err != nil {
		t.Fatalf("unittest: %v\n%s", err, out)
	}
}

// TestSelftestFDPlan: for n = 0 to 3 profile fds, the workload sees exactly
// fds 0 .. 3+n-1, none close-on-exec, the profile fds with their declared
// access modes; the report pipe, the launcher image, the workload fd and
// the original profile fd numbers are gone. Observed by the selftest
// program itself, through the harness.
func TestSelftestFDPlan(t *testing.T) {
	for n := 0; n <= 3; n++ {
		name := fdplanProfiles[n]
		gf, err := golden.Load(name + "-v1")
		if err != nil {
			t.Fatal(err)
		}
		t.Run(fmt.Sprintf("n=%d", n), func(t *testing.T) {
			r := launch(t, spec{args: selftestArgs(name, "report", testFsize), fds: profileFDs(t, n), harness: true})
			rec := succeed(t, r)
			if rec.NFDs != uint32(n) || rec.ProfileID != gf.ID || rec.Flags&report.FlagTestBuild == 0 {
				t.Fatalf("ready record %+v", rec)
			}
			if hex.EncodeToString(rec.FilterSHA256[:]) != gf.SHA256 {
				t.Fatalf("filter %x, golden %s", rec.FilterSHA256, gf.SHA256)
			}
			o := observe(t, r.stdout)
			wantAcc := []string{"0", "1", "1", "0", "2", "1"} // stdin r, stdout w, stderr w, then the profile fds
			var want []string
			for fd := 0; fd < 3+n; fd++ {
				want = append(want, fmt.Sprintf("%d cloexec 0 acc %s", fd, wantAcc[fd]))
			}
			got := append([]string{}, o["fd"]...)
			sort.Strings(got)
			sort.Strings(want)
			if strings.Join(got, "|") != strings.Join(want, "|") {
				t.Fatalf("selftest fd table:\n got %q\nwant %q", got, want)
			}
		})
	}
}

// TestSelftestSignalsAndSession: the harness ignores SIGPIPE and SIGHUP and
// blocks SIGUSR1 and SIGUSR2, which all survive an exec; the workload sees
// every signal at its default disposition, none blocked, and leads its own
// session.
func TestSelftestSignalsAndSession(t *testing.T) {
	r := launch(t, spec{args: selftestArgs("selftest", "report", testFsize), fds: profileFDs(t, 2), harness: true})
	succeed(t, r)
	o := observe(t, r.stdout)
	for _, f := range []string{"SigBlk", "SigIgn", "SigCgt"} {
		if v := o.status(f); v != "0000000000000000" {
			t.Errorf("%s = %q", f, v)
		}
	}
	if len(o["sigaction"]) != 0 {
		t.Errorf("non-default dispositions: %q", o["sigaction"])
	}
	if v := o.one(t, "sigmask"); v != "0000000000000000" {
		t.Errorf("sigmask %s", v)
	}
	var sid, pid int
	if _, err := fmt.Sscanf(o.one(t, "sid"), "%d pid %d", &sid, &pid); err != nil || sid != pid || sid <= 0 {
		t.Errorf("session %q: the workload does not lead its own session", o.one(t, "sid"))
	}
}

// TestSelftestLandlock: the report names the host's Landlock ABI, and a
// read of a file no rule grants is refused with EACCES.
func TestSelftestLandlock(t *testing.T) {
	abi := landlockABI()
	if abi == 0 {
		t.Skip("the host has no Landlock (ABI 0)")
	}
	r := launch(t, spec{args: selftestArgs("selftest", "report", testFsize), fds: profileFDs(t, 2), harness: true})
	rec := succeed(t, r)
	if rec.LandlockABI != abi {
		t.Fatalf("report Landlock ABI %d, host %d", rec.LandlockABI, abi)
	}
	o := observe(t, r.stdout)
	if v := o.one(t, "landlock_denied_open"); v != strconv.Itoa(-int(syscall.EACCES)) {
		t.Fatalf("Landlock-denied open: %s, want -EACCES", v)
	}
	// The profile fds' own files stay reachable through /proc/self/fd.
	for _, v := range o["reopen"] {
		t.Logf("reopen through /proc/self/fd: %s", v)
	}
}

// TestSelftestCredentials: no capability, no new privileges, a seccomp
// filter, the compiled argv with the typed parameters, the rlimits.
func TestSelftestCredentials(t *testing.T) {
	r := launch(t, spec{args: selftestArgs("selftest", "report", 123456), fds: profileFDs(t, 2), harness: true})
	rec := succeed(t, r)
	o := observe(t, r.stdout)
	for _, f := range []string{"CapInh", "CapPrm", "CapEff", "CapAmb"} {
		if v := o.status(f); v != "0000000000000000" {
			t.Errorf("%s = %q", f, v)
		}
	}
	if o.status("NoNewPrivs") != "1" || o.status("Seccomp") != "2" {
		t.Errorf("NoNewPrivs %q Seccomp %q", o.status("NoNewPrivs"), o.status("Seccomp"))
	}
	if n, err := strconv.Atoi(o.status("Seccomp_filters")); err != nil || n < 1 {
		t.Errorf("Seccomp_filters %q", o.status("Seccomp_filters"))
	}
	wantArgv := []string{"0 vrtg-launcher-selftest", "1 --fsize=123456", "2 report"}
	if strings.Join(o["argv"], "|") != strings.Join(wantArgv, "|") {
		t.Errorf("argv %q, want %q", o["argv"], wantArgv)
	}
	for _, l := range []string{"fsize 123456 123456", "core 0 0", "nofile 64 64", "nproc 64 64", "as 268435456 268435456"} {
		found := false
		for _, v := range o["rlimit"] {
			found = found || v == l
		}
		if !found {
			t.Errorf("rlimit %q not reported: %q", l, o["rlimit"])
		}
	}
	wantMask := uint32(1<<0 | 1<<1 | 1<<4 | 1<<6 | 1<<7 | 1<<8 | 1<<9)
	if rec.RlimitsApplied != wantMask || rec.UID != uint32(os.Getuid()) {
		t.Errorf("ready record %+v", rec)
	}
}

// TestSelftestProbes: every golden call the selftest program makes gets
// the golden table's real-kernel result under the generated filter.
func TestSelftestProbes(t *testing.T) {
	gf, err := golden.Load("selftest-v1")
	if err != nil {
		t.Fatal(err)
	}
	r := launch(t, spec{args: selftestArgs("selftest", "all", testFsize), fds: profileFDs(t, 2), harness: true})
	succeed(t, r)
	o := observe(t, r.stdout)
	got := map[string]string{}
	for _, v := range o["probe"] {
		name, res, _ := strings.Cut(v, " ")
		got[name] = res
	}
	n := 0
	for _, p := range gf.Probes {
		if p.Run == "" {
			continue
		}
		n++
		want := "ok"
		if p.Run != "ok" {
			e, ok := profile.Errnos[p.Run]
			if !ok {
				t.Fatalf("probe %s: unknown errno %s", p.Name, p.Run)
			}
			want = strconv.Itoa(-int(e))
		}
		if got[p.Name] != want {
			t.Errorf("probe %s (%s): kernel gave %q, golden %q (%s)", p.Name, p.Syscall, got[p.Name], want, p.Run)
		}
	}
	if n < 40 || len(got) != n {
		t.Fatalf("%d probes run, %d golden", len(got), n)
	}
}

// TestStep0Refusals: an unexpected extra fd, a missing fd, a surplus
// profile fd, and a profile fd of the wrong type or access mode are all
// refused at step 0, before anything runs.
func TestStep0Refusals(t *testing.T) {
	args := selftestArgs("selftest", "report", testFsize)
	t.Run("extra fd above the layout", func(t *testing.T) {
		refused(t, launch(t, spec{args: args, fds: profileFDs(t, 2), harness: true, harnessArgs: []string{"--extra-fd=9"}}), 0, syscall.EBADF)
	})
	t.Run("extra fd far above the layout", func(t *testing.T) {
		refused(t, launch(t, spec{args: args, fds: profileFDs(t, 2), harness: true, harnessArgs: []string{"--extra-fd=1000"}}), 0, syscall.EBADF)
	})
	t.Run("missing profile fd", func(t *testing.T) {
		refused(t, launch(t, spec{args: args, fds: profileFDs(t, 1)}), 0, syscall.EBADF)
	})
	t.Run("surplus profile fd", func(t *testing.T) {
		refused(t, launch(t, spec{args: args, fds: profileFDs(t, 3)}), 0, syscall.EBADF)
	})
	t.Run("missing stdin", func(t *testing.T) {
		refused(t, launch(t, spec{args: args, fds: profileFDs(t, 2), harness: true, harnessArgs: []string{"--close-fd=0"}}), 0, syscall.EBADF)
	})
	t.Run("pipe where a regular file is declared", func(t *testing.T) {
		refused(t, launch(t, spec{args: args, fds: []*os.File{pipeWriter(t), tempFile(t, os.O_RDWR)}}), 0, syscall.EBADF)
	})
	t.Run("read-write where read-only is declared", func(t *testing.T) {
		refused(t, launch(t, spec{args: args, fds: []*os.File{tempFile(t, os.O_RDWR), tempFile(t, os.O_RDWR)}}), 0, syscall.EACCES)
	})
}

// writeExecFail installs the exec-failure workload with content and mode.
func writeExecFail(t *testing.T, content string, mode os.FileMode) {
	t.Helper()
	p := filepath.Join(testDir(t), "w", filepath.Base(profile.ExecFailPath))
	_ = os.Remove(p)
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(p) })
}

// TestExecFailure: a workload that passes verification but cannot be
// executed gives the ready record, then an error record for step 17 with
// the exec's errno, and exit 127: the filter lets write through on the
// report fd.
func TestExecFailure(t *testing.T) {
	writeExecFail(t, profile.ExecFailContent, 0o711)
	r := launch(t, spec{args: selftestArgs("execfail", "report", testFsize)})
	if r.exit != 127 || r.signaled {
		t.Fatalf("exit %d signaled %v", r.exit, r.signaled)
	}
	if len(r.records) != 2 || r.records[0].Kind != report.KindReady || r.records[1].Kind != report.KindError ||
		r.records[1].Step != report.StepExec || r.records[1].Errno != int32(syscall.ENOEXEC) {
		t.Fatalf("records %+v, want ready then {17, ENOEXEC}", r.records)
	}
	if _, err := report.ExecAttempted(r.records); err == nil {
		t.Fatal("an exec failure reads as success")
	}
}

// TestWorkloadVerification: a workload whose digest is not in the
// profile's set, or whose mode is not 0711, is refused at step 3.
func TestWorkloadVerification(t *testing.T) {
	t.Run("digest", func(t *testing.T) {
		writeExecFail(t, profile.ExecFailContent+"tampered", 0o711)
		refused(t, launch(t, spec{args: selftestArgs("execfail", "report", testFsize)}), 3, syscall.EBADMSG)
	})
	t.Run("mode", func(t *testing.T) {
		writeExecFail(t, profile.ExecFailContent, 0o755)
		refused(t, launch(t, spec{args: selftestArgs("execfail", "report", testFsize)}), 3, syscall.EPERM)
	})
	t.Run("missing", func(t *testing.T) {
		refused(t, launch(t, spec{args: selftestArgs("execfail", "report", testFsize)}), 3, syscall.ENOENT)
	})
}
