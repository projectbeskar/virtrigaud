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
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/projectbeskar/virtrigaud/internal/agent/launcher/report"
)

// Environment of the tests: the directory of an unprivileged test build
// (hack/launcher.sh test), and whether a missing one fails instead of
// skipping.
const (
	envDir      = "VRTG_LAUNCHER_TEST_DIR"
	envRequired = "VRTG_LAUNCHER_TEST_REQUIRED"
)

// testDir returns the test build's directory or skips.
func testDir(t testing.TB) string {
	t.Helper()
	d := os.Getenv(envDir)
	if d == "" {
		if os.Getenv(envRequired) != "" {
			t.Fatalf("%s is not set", envDir)
		}
		t.Skipf("%s is not set: run hack/launcher.sh test (make test-launcher)", envDir)
	}
	return d
}

// spec is one launch.
type spec struct {
	// args are the launcher's arguments after argv[0].
	args []string
	// fds are the profile fds (6, 7, ... in the launcher).
	fds []*os.File
	// gateShut closes the gate (fd 5) without its byte, as a helper does
	// with a launcher it refused; by default the byte is written.
	gateShut bool
	// gateHold delays the gate's byte (or its closing); held records
	// whether the launcher was still running and had written nothing to
	// its report pipe at the end of the hold.
	gateHold time.Duration
	// harness runs the launcher through the C harness, which ignores and
	// blocks signals first; harnessArgs are its options.
	harness     bool
	harnessArgs []string
}

// result is what a launch produced.
type result struct {
	exit     int
	signaled bool
	records  []report.Record
	rawLen   int
	stdout   string
	stderr   string
	// heldQuiet: at the end of the gate's hold the launcher still ran and
	// its report pipe was empty.
	heldQuiet bool
}

// launch runs the test-build launcher with the incoming layout of the
// helper: 0 /dev/null, 1 and 2 pipes, 3 the report pipe, 4 the launcher's
// image, 5 the gate, then the profile fds.
func launch(t testing.TB, s spec) result {
	t.Helper()
	dir := testDir(t)
	bin := filepath.Join(dir, "vrtg-launcher")
	img, err := os.Open(bin) // #nosec G304 -- the test build's own launcher
	if err != nil {
		t.Fatal(err)
	}
	defer img.Close()
	rr, rw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer rr.Close()
	gr, gw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer gw.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	var cmd *exec.Cmd
	if s.harness {
		// The harness execs the program after "--" with that path as its
		// argv[0].
		hargs := append(append(append([]string{}, s.harnessArgs...), "--", bin), s.args...)
		cmd = exec.CommandContext(ctx, filepath.Join(dir, "harness"), hargs...) // #nosec G204 -- the test build
	} else {
		cmd = exec.CommandContext(ctx, bin) // #nosec G204 -- the test build
		cmd.Args = append([]string{"vrtg-launcher"}, s.args...)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	cmd.Env = []string{}
	cmd.ExtraFiles = append([]*os.File{rw, img, gr}, s.fds...)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	rw.Close()
	gr.Close()
	heldQuiet := false
	if s.gateHold > 0 {
		time.Sleep(s.gateHold) // the launcher must do nothing meanwhile: there is no event to wait for
		heldQuiet = running(cmd.Process.Pid) && pipeEmpty(t, rr)
	}
	if !s.gateShut {
		if _, err := gw.Write([]byte{1}); err != nil {
			t.Fatalf("open the gate: %v", err)
		}
	}
	gw.Close()
	raw, _ := io.ReadAll(rr)
	werr := cmd.Wait()
	res := result{rawLen: len(raw), stdout: stdout.String(), stderr: stderr.String(), heldQuiet: heldQuiet}
	if ws, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); ok {
		res.signaled = ws.Signaled()
		res.exit = ws.ExitStatus()
	}
	var ee *exec.ExitError
	if werr != nil && !errors.As(werr, &ee) {
		t.Fatalf("launch: %v", werr)
	}
	recs, err := report.Decode(raw)
	if err != nil {
		t.Fatalf("decode report (%d bytes): %v", len(raw), err)
	}
	res.records = recs
	return res
}

// running reports whether pid runs (is not a zombie).
func running(pid int) bool {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return false
	}
	i := bytes.LastIndexByte(b, ')')
	return i > 0 && i+2 < len(b) && b[i+2] != 'Z'
}

// pipeEmpty reports whether nothing can be read from r yet.
func pipeEmpty(t testing.TB, r *os.File) bool {
	t.Helper()
	n, err := unixFIONREAD(r)
	if err != nil {
		t.Fatal(err)
	}
	return n == 0
}

// tempFile returns a regular file opened with flag.
func tempFile(t testing.TB, flag int) *os.File {
	t.Helper()
	p := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(p, []byte("data\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(p, flag, 0) // #nosec G304 -- a test file
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return f
}

// pipeWriter returns the write end of a pipe.
func pipeWriter(t testing.TB) *os.File {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close(); w.Close() })
	return w
}

// profileFDs returns fds matching a profile's declared shapes: n = 0 to 3
// (fd 3 regular read-only, fd 4 regular read-write, fd 5 a pipe's write
// end).
func profileFDs(t testing.TB, n int) []*os.File {
	t.Helper()
	all := []*os.File{tempFile(t, os.O_RDONLY), tempFile(t, os.O_RDWR), pipeWriter(t)}
	return all[:n]
}

// fdplanProfiles are the profiles of each fd count.
var fdplanProfiles = map[int]string{0: "fdplan-0", 1: "fdplan-1", 2: "selftest", 3: "fdplan-3"}

// selftestArgs are valid launcher arguments for a selftest-shaped profile.
func selftestArgs(profile, mode string, fsize uint64) []string {
	return []string{"--profile=" + profile, "--version=1", "--uid=" + strconv.Itoa(os.Getuid()),
		"--gid=" + strconv.Itoa(os.Getgid()), "--p-mode=" + mode, "--p-fsize=" + strconv.FormatUint(fsize, 10)}
}

// observation is the selftest program's output, by key.
type observation map[string][]string

// observe parses the selftest program's output.
func observe(t testing.TB, out string) observation {
	t.Helper()
	o := observation{}
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	if len(lines) < 2 || lines[0] != "selftest 1" || lines[len(lines)-1] != "end" {
		t.Fatalf("selftest output is incomplete:\n%s", out)
	}
	for _, l := range lines {
		k, v, _ := strings.Cut(l, " ")
		o[k] = append(o[k], v)
	}
	return o
}

// status returns a /proc/self/status field the selftest program reported.
func (o observation) status(field string) string {
	for _, v := range o["status"] {
		if k, rest, ok := strings.Cut(v, ":"); ok && k == field {
			return strings.TrimSpace(rest)
		}
	}
	return ""
}

// one returns the single value of key.
func (o observation) one(t testing.TB, key string) string {
	t.Helper()
	if len(o[key]) != 1 {
		t.Fatalf("selftest reported %d %q lines, want 1", len(o[key]), key)
	}
	return o[key][0]
}

// succeed fails the test unless the launch exited 0 after one ready record.
func succeed(t testing.TB, r result) *report.Record {
	t.Helper()
	if r.signaled || r.exit != 0 {
		t.Fatalf("launch: exit %d signaled %v, records %+v\nstdout:\n%s\nstderr:\n%s", r.exit, r.signaled, r.records, r.stdout, r.stderr)
	}
	rec, err := report.ExecAttempted(r.records)
	if err != nil {
		t.Fatalf("launch: %v (records %+v)", err, r.records)
	}
	return rec
}

// refused fails the test unless the launch exited 127 with an error record
// for step and errno.
func refused(t testing.TB, r result, step uint32, errno syscall.Errno) {
	t.Helper()
	if r.signaled || r.exit != 127 {
		t.Fatalf("launch: exit %d signaled %v, want 127; records %+v\nstdout:\n%s", r.exit, r.signaled, r.records, r.stdout)
	}
	_, err := report.ExecAttempted(r.records)
	var se *report.StepError
	if !errors.As(err, &se) || se.Step != step || se.Errno != int32(errno) {
		t.Fatalf("launch: outcome %v, want step %d errno %d (%v); records %+v", err, step, errno, errno, r.records)
	}
	if r.stdout != "" {
		t.Fatalf("a refused launch ran the workload:\n%s", r.stdout)
	}
}
