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

package helper

import (
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/client"
	"github.com/projectbeskar/virtrigaud/internal/agent/launcher/profile"
	"github.com/projectbeskar/virtrigaud/internal/agent/launcher/report"
)

// envLauncherTestDir names the launcher's unprivileged test build
// (hack/launcher.sh test), which carries the static qemu-img when it was
// built.
const envLauncherTestDir = "VRTG_LAUNCHER_TEST_DIR"

// launcherSpawn is a stand-in for the vmm helper's SPAWN that runs the
// launcher's unprivileged test build, as the developer's own uid, with the
// helper's incoming layout (0 /dev/null, 1 and 2 the given pipes, 3 the
// report pipe, 4 the launcher image, then the profile descriptors), on the
// test-only copy of the requested qemu-img profile (the same filter and
// Landlock rules; see profile.QemuImgTestSuffix).
func launcherSpawn(t *testing.T, dir string) func(r client.SpawnRequest) (chan int32, error) {
	return func(r client.SpawnRequest) (chan int32, error) {
		var prof *profile.Profile
		for _, p := range profile.All() {
			if uint32(p.ID) == uint32(r.Profile) && !p.TestOnly {
				prof = &p
			}
		}
		if prof == nil {
			return nil, fmt.Errorf("no profile %v", r.Profile)
		}
		var rl syscall.Rlimit
		if err := syscall.Getrlimit(6, &rl); err != nil { // RLIMIT_NPROC
			return nil, err
		}
		args := []string{"--profile=" + prof.Name + profile.QemuImgTestSuffix, "--version=" + strconv.Itoa(int(prof.Version)),
			"--uid=" + strconv.Itoa(os.Getuid()), "--gid=" + strconv.Itoa(os.Getgid())}
		for _, p := range r.Params {
			s := prof.Slots[p.Slot]
			v := strconv.FormatUint(p.Number, 10)
			if p.IsEnum {
				v = s.Values[p.Enum]
			}
			args = append(args, "--p-"+s.Name+"="+v)
		}
		args = append(args, "--p-nproc="+strconv.FormatUint(min(rl.Max, 1<<32), 10))
		dup := func(fd int) *os.File {
			n, err := unix.Dup(fd)
			if err != nil {
				t.Fatal(err)
			}
			return os.NewFile(uintptr(n), "dup")
		}
		bin := filepath.Join(dir, "vrtg-launcher")
		img, err := os.Open(bin) // #nosec G304 -- the test build's own launcher
		if err != nil {
			return nil, err
		}
		rr, rw, err := os.Pipe()
		if err != nil {
			return nil, err
		}
		cmd := exec.Command(bin) // #nosec G204 -- the test build
		cmd.Args = append([]string{"vrtg-launcher"}, args...)
		cmd.Env = []string{}
		childOut, childErr := dup(r.Stdout), dup(r.Stderr)
		cmd.Stdout, cmd.Stderr = childOut, childErr
		cmd.ExtraFiles = []*os.File{rw, img}
		for _, fd := range r.Files {
			cmd.ExtraFiles = append(cmd.ExtraFiles, dup(fd))
		}
		// The launcher refuses descriptors it was not given: those the test
		// process inherited without close-on-exec must not reach it (the
		// ones above are placed by the exec itself).
		closeOnExecAbove2(t)
		err = cmd.Start()
		for _, f := range append(cmd.ExtraFiles, childOut, childErr) {
			_ = f.Close()
		}
		if err != nil {
			_ = rr.Close()
			return nil, err
		}
		exit := make(chan int32, 1)
		go func() {
			raw, _ := io.ReadAll(rr)
			_ = rr.Close()
			if recs, err := report.Decode(raw); err == nil {
				if _, err := report.ExecAttempted(recs); err != nil {
					t.Logf("launcher: %v", err)
				}
			}
			_ = cmd.Wait()
			code := int32(cmd.ProcessState.ExitCode())
			if ws, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
				code = 128 + int32(ws.Signal())
			}
			exit <- code
		}()
		return exit, nil
	}
}

// closeOnExecAbove2 sets FD_CLOEXEC on every open descriptor above stderr.
func closeOnExecAbove2(t *testing.T) {
	t.Helper()
	names, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range names {
		if fd, err := strconv.Atoi(n.Name()); err == nil && fd > 2 {
			syscall.CloseOnExec(fd)
		}
	}
}

// launcherHelper is fakeHelper with the launcher stand-in as its spawn.
type launcherHelper struct {
	*fakeHelper
	spawn func(r client.SpawnRequest) (chan int32, error)
}

func (l *launcherHelper) Spawn(_ context.Context, r client.SpawnRequest) (client.Started, error) {
	l.ev.add("spawn")
	exit, err := l.spawn(r)
	if err != nil {
		return client.Started{}, err
	}
	l.exit = exit
	return client.Started{PID: 1, SlotUID: slotUID, PidFD: -1}, nil
}

// TestRunQemuImgEndToEnd: the runner, with a stand-in helper that spawns the
// launcher's test build, converts a qcow2 image with the static qemu-img
// under the qemu-img-convert profile's filter and Landlock rules, through
// the slot ACL lifecycle, and returns the files to agent-only access. It
// runs when the launcher test build with the static qemu-img is present
// (make verify-qemu-img test-launcher), and skips otherwise.
func TestRunQemuImgEndToEnd(t *testing.T) {
	dir := os.Getenv(envLauncherTestDir)
	q := filepath.Join(dir, "w", "qemu-img")
	if _, err := os.Stat(q); dir == "" || err != nil {
		if os.Getenv("VRTG_QEMU_IMG_REQUIRED") != "" {
			t.Fatalf("no launcher test build with the static qemu-img (%s=%q)", envLauncherTestDir, dir)
		}
		t.Skipf("no launcher test build with the static qemu-img (%s=%q)", envLauncherTestDir, dir)
	}
	abi, _, errno := syscall.Syscall(444, 0, 0, 1) // landlock_create_ruleset(NULL, 0, VERSION)
	if errno != 0 || abi == 0 {
		if os.Getenv("VRTG_QEMU_IMG_REQUIRED") != "" {
			t.Fatal("VRTG_QEMU_IMG_REQUIRED is set but this host has no Landlock: the qemu-img profiles cannot run")
		}
		t.Skip("the qemu-img profiles require Landlock")
	}
	hs := newHarness(t)
	work := t.TempDir()
	raw, qcow2 := filepath.Join(work, "in.raw"), filepath.Join(work, "src.qcow2")
	data := make([]byte, 4<<20)
	if _, err := rand.Read(data[:3<<20]); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(raw, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(q, "convert", "-q", "-f", "raw", "-O", "qcow2", raw, qcow2).CombinedOutput(); err != nil { // #nosec G204 -- the test build's qemu-img
		t.Fatalf("make the source: %v\n%s", err, out)
	}
	if err := os.Chmod(qcow2, 0o600); err != nil {
		t.Fatal(err)
	}
	src, err := os.Open(qcow2) // #nosec G304 -- a test file
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	outPath := filepath.Join(work, "out.raw")
	out, err := os.OpenFile(outPath, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600) // #nosec G304 -- a test file
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	if err := out.Truncate(int64(len(data))); err != nil {
		t.Fatal(err)
	}
	hs.vmm.files = []string{qcow2, outPath}
	lh := &launcherHelper{fakeHelper: hs.h, spawn: launcherSpawn(t, dir)}
	r, err := newRunner(lh, hs0Gate, hs.r.fence, osFileOps())
	if err != nil {
		t.Fatal(err)
	}
	res, err := r.Run(context.Background(), Request{OpID: [16]byte{0xe2, 0xe}, Pool: testGatePool, Workload: QemuImgConvert, Format: "qcow2",
		Source: src, Output: out, OutputSize: uint64(len(data))})
	if err != nil {
		t.Fatalf("%v\nstderr:\n%s", err, res.Stderr)
	}
	got, err := os.ReadFile(outPath) // #nosec G304 -- a test file
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, data) {
		t.Fatal("the converted output differs from the source's data")
	}
	assertAgentOnly(t, src)
	assertAgentOnly(t, out)
	if hs.ev.index("kill revoked") < 0 {
		t.Errorf("events %v: the leaf released before the ACLs were removed", hs.ev.list())
	}

	// The same through info: qemu-img's JSON on stdout.
	res, err = r.Run(context.Background(), Request{OpID: [16]byte{0xe2, 0xf}, Pool: testGatePool, Workload: QemuImgInfo, Format: "qcow2", Source: src})
	if err != nil || !bytes.Contains(res.Stdout, []byte(`"virtual-size": 4194304`)) {
		t.Fatalf("info: %v\nstdout:\n%s\nstderr:\n%s", err, res.Stdout, res.Stderr)
	}
	assertAgentOnly(t, src)
}
