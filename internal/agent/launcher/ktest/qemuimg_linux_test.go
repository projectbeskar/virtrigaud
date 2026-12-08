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
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/projectbeskar/virtrigaud/internal/agent/launcher/golden"
	"github.com/projectbeskar/virtrigaud/internal/agent/launcher/profile"
)

// envQemuImgRequired fails the qemu-img tests instead of skipping when the
// test build carries no static qemu-img (the CI development job builds it).
const envQemuImgRequired = "VRTG_QEMU_IMG_REQUIRED"

// qemuImgImageBytes is the test image's virtual size.
const qemuImgImageBytes = 4 << 20

// qemuImg returns the test build's static qemu-img (hack/launcher.sh test
// installs it next to the selftest program when it was built) or skips.
func qemuImg(t *testing.T) string {
	t.Helper()
	p := filepath.Join(testDir(t), "w", "qemu-img")
	if _, err := os.Stat(p); err != nil {
		if os.Getenv(envQemuImgRequired) != "" {
			t.Fatalf("%s: %v", p, err)
		}
		t.Skipf("no static qemu-img in the test build (%v): run hack/qemu-img-static.sh build first", err)
	}
	return p
}

// qcow2Source writes a raw image (random data, then zeros) and its qcow2
// conversion, made by running qemu-img directly; it returns both paths.
func qcow2Source(t *testing.T, q string) (raw, qcow2 string) {
	t.Helper()
	dir := t.TempDir()
	raw, qcow2 = filepath.Join(dir, "in.raw"), filepath.Join(dir, "src.qcow2")
	data := make([]byte, qemuImgImageBytes)
	if _, err := rand.Read(data[:3<<20]); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(raw, data, 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(q, "convert", "-q", "-f", "raw", "-O", "qcow2", raw, qcow2).CombinedOutput() // #nosec G204 -- the test build's qemu-img
	if err != nil {
		t.Fatalf("make the qcow2 source: %v\n%s", err, out)
	}
	return raw, qcow2
}

// qemuImgArgs are the launcher arguments of the test-only copy of a qemu-img
// profile (the same filter, Landlock rules and limits, but an RLIMIT_NPROC
// that counts the developer's own processes).
func qemuImgArgs(t *testing.T, name string, extra ...string) []string {
	t.Helper()
	var rl syscall.Rlimit
	if err := syscall.Getrlimit(rlimitNPROC, &rl); err != nil {
		t.Fatal(err)
	}
	nproc := min(rl.Max, 1<<32)
	return append([]string{"--profile=" + name + profile.QemuImgTestSuffix, "--version=1", "--uid=" + strconv.Itoa(os.Getuid()),
		"--gid=" + strconv.Itoa(os.Getgid()), "--p-format=qcow2"}, append(extra, "--p-nproc="+strconv.FormatUint(nproc, 10))...)
}

// rlimitNPROC is RLIMIT_NPROC.
const rlimitNPROC = 6

// requireLandlock skips a test that needs Landlock on a host without it, or
// fails it when the qemu-img tests are required (a CI host without Landlock
// must not pass them by skipping).
func requireLandlock(t *testing.T) {
	t.Helper()
	if landlockABI() != 0 {
		return
	}
	if os.Getenv(envQemuImgRequired) != "" {
		t.Fatalf("%s is set but this host has no Landlock: the qemu-img profiles cannot run", envQemuImgRequired)
	}
	t.Skip("the qemu-img profiles require Landlock")
}

// TestQemuImgConvert: the launcher runs the static qemu-img under the
// qemu-img-convert profile's filter, Landlock rules and limits; qemu-img
// reopens the passed source and output through /proc/self/fd/3 and
// /proc/self/fd/4 and converts the qcow2 source into the pre-sized raw
// output exactly. Without Landlock on the host the profile refuses at step
// 13, since it requires Landlock.
func TestQemuImgConvert(t *testing.T) {
	q := qemuImg(t)
	raw, src := qcow2Source(t, q)
	in, err := os.Open(src) // #nosec G304 -- a test file
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	outPath := filepath.Join(t.TempDir(), "out.raw")
	out, err := os.OpenFile(outPath, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600) // #nosec G304 -- a test file
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	if err := out.Truncate(qemuImgImageBytes); err != nil {
		t.Fatal(err)
	}
	r := launch(t, spec{args: qemuImgArgs(t, "qemu-img-convert", "--p-size="+strconv.Itoa(qemuImgImageBytes)), fds: []*os.File{in, out}})
	if landlockABI() == 0 {
		refused(t, r, 13, syscall.EOPNOTSUPP)
		requireLandlock(t)
		return
	}
	rec := succeed(t, r)
	if rec.LandlockABI == 0 {
		t.Fatalf("record %+v", rec)
	}
	sameFilter(t, rec.FilterSHA256, "qemu-img-convert")
	want, err := os.ReadFile(raw) // #nosec G304 -- a test file
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(outPath) // #nosec G304 -- a test file
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("the converted output differs from the source's raw data (%d and %d bytes)\nstderr:\n%s", len(got), len(want), r.stderr)
	}
}

// TestQemuImgConvertSizeLimit: the output size slot is RLIMIT_FSIZE, so an
// image larger than the declared size cannot be written past it: the
// conversion fails.
func TestQemuImgConvertSizeLimit(t *testing.T) {
	q := qemuImg(t)
	requireLandlock(t)
	_, src := qcow2Source(t, q)
	in, err := os.Open(src) // #nosec G304 -- a test file
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	out := tempFile(t, os.O_RDWR)
	if err := out.Truncate(qemuImgImageBytes); err != nil {
		t.Fatal(err)
	}
	r := launch(t, spec{args: qemuImgArgs(t, "qemu-img-convert", "--p-size=4096"), fds: []*os.File{in, out}})
	ok := !r.signaled && r.exit == 0
	// A write past the limit raises SIGXFSZ: qemu dies of it, or reports
	// EFBIG ("File too large").
	limited := r.signaled || strings.Contains(r.stderr, "File too large")
	if ok || !limited {
		t.Fatalf("a conversion past RLIMIT_FSIZE: exit %d signaled %v\nstderr:\n%s", r.exit, r.signaled, r.stderr)
	}
}

// sameFilter fails unless the launcher loaded the shipped profile's filter
// (the test-only copy differs from it in RLIMIT_NPROC only).
func sameFilter(t *testing.T, got [32]byte, name string) {
	t.Helper()
	f, err := golden.Load(strings.TrimSuffix(golden.FileName(name, 1), ".json"))
	if err != nil {
		t.Fatal(err)
	}
	if hex.EncodeToString(got[:]) != f.SHA256 {
		t.Fatalf("the launcher loaded filter %x, not the %s profile's %s", got, name, f.SHA256)
	}
}

// TestQemuImgInfo: the qemu-img-info profile reports the passed qcow2
// source as JSON on stdout.
func TestQemuImgInfo(t *testing.T) {
	q := qemuImg(t)
	requireLandlock(t)
	_, src := qcow2Source(t, q)
	in, err := os.Open(src) // #nosec G304 -- a test file
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	r := launch(t, spec{args: qemuImgArgs(t, "qemu-img-info"), fds: []*os.File{in}})
	sameFilter(t, succeed(t, r).FilterSHA256, "qemu-img-info")
	var info struct {
		Format      string `json:"format"`
		VirtualSize int64  `json:"virtual-size"`
	}
	if err := json.Unmarshal([]byte(r.stdout), &info); err != nil {
		t.Fatalf("info output: %v\n%s", err, r.stdout)
	}
	if info.Format != "qcow2" || info.VirtualSize != qemuImgImageBytes {
		t.Fatalf("info %+v", info)
	}
}

// qemuImgOutput returns a pre-sized raw output, opened read-write.
func qemuImgOutput(t *testing.T) *os.File {
	t.Helper()
	out := tempFile(t, os.O_RDWR)
	if err := out.Truncate(qemuImgImageBytes); err != nil {
		t.Fatal(err)
	}
	return out
}

// qemuImgDirect runs the test build's qemu-img on its own (outside any
// profile).
func qemuImgDirect(t *testing.T, q string, args ...string) {
	t.Helper()
	if out, err := exec.Command(q, args...).CombinedOutput(); err != nil { // #nosec G204 -- the test build's qemu-img
		t.Fatalf("qemu-img %v: %v\n%s", args, err, out)
	}
}

// TestQemuImgLandlockConfinesOpens: Landlock grants the reopen of the passed
// descriptors and nothing else. A qcow2 source whose data lives in an
// external data file named by path converts when qemu-img runs on its own,
// and fails under the profile with EACCES, because no rule covers that file:
// qemu-img cannot open a file the agent did not pass. (The runner also
// refuses such a source before anything runs.)
func TestQemuImgLandlockConfinesOpens(t *testing.T) {
	q := qemuImg(t)
	requireLandlock(t)
	dir := t.TempDir()
	src := filepath.Join(dir, "external.qcow2")
	qemuImgDirect(t, q, "create", "-q", "-f", "qcow2", "-o", "data_file="+filepath.Join(dir, "data.raw"), src, strconv.Itoa(qemuImgImageBytes))
	qemuImgDirect(t, q, "convert", "-q", "-O", "raw", src, filepath.Join(dir, "direct.raw"))
	in, err := os.Open(src) // #nosec G304 -- a test file
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	r := launch(t, spec{args: qemuImgArgs(t, "qemu-img-convert", "--p-size="+strconv.Itoa(qemuImgImageBytes)),
		fds: []*os.File{in, qemuImgOutput(t)}})
	if !r.signaled && r.exit == 0 {
		t.Fatalf("qemu-img opened the external data file under the profile\nstderr:\n%s", r.stderr)
	}
	if !strings.Contains(r.stderr, "Permission denied") {
		t.Fatalf("the data file open failed, but not with EACCES: exit %d\nstderr:\n%s", r.exit, r.stderr)
	}
}

// TestQemuImgConvertIgnoresBacking: the convert profile's source options
// disable the backing chain, so an overlay converts on its own clusters
// only: its backing file (random data, readable as this user) is neither
// opened nor read, and the unallocated clusters convert as zeros.
func TestQemuImgConvertIgnoresBacking(t *testing.T) {
	q := qemuImg(t)
	requireLandlock(t)
	raw, _ := qcow2Source(t, q)
	overlay := filepath.Join(t.TempDir(), "overlay.qcow2")
	qemuImgDirect(t, q, "create", "-q", "-f", "qcow2", "-F", "raw", "-b", raw, overlay)
	in, err := os.Open(overlay) // #nosec G304 -- a test file
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	out := qemuImgOutput(t)
	r := launch(t, spec{args: qemuImgArgs(t, "qemu-img-convert", "--p-size="+strconv.Itoa(qemuImgImageBytes)), fds: []*os.File{in, out}})
	succeed(t, r)
	if strings.Contains(r.stderr, "Permission denied") {
		t.Fatalf("qemu-img tried to open the backing file:\n%s", r.stderr)
	}
	got, err := os.ReadFile(out.Name())
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, make([]byte, qemuImgImageBytes)) {
		t.Fatal("the output holds data from the backing file")
	}
}
