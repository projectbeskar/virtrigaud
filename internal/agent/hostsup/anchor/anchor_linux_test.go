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

package anchor

import (
	"errors"
	"os"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// TestMain runs this test binary as the anchor when it is started as one
// (by TestSpawn*), with no-new-privileges set on the calling thread when the
// test binary has cgo (AllThreadsSyscall then refuses).
func TestMain(m *testing.M) {
	if len(os.Args) == 2 && os.Args[1] == Command {
		lifeline, err := Lifeline()
		if err != nil {
			os.Exit(ExitRefused)
		}
		os.Exit(Run(lifeline, RunOptions{SetNoNewPrivs: func() error {
			if err := SetNoNewPrivs(); err == nil || !errors.Is(err, syscall.ENOTSUP) {
				return err
			}
			return unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0)
		}}))
	}
	os.Exit(m.Run())
}

func pipe(t *testing.T) (*os.File, *os.File) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close(); _ = w.Close() })
	return r, w
}

func nonRoot() int                { return 1000 }
func nnpOK() error                { return nil }
func pauseRecorder(p *int) func() { return func() { *p++ } }

// TestRunEOFReleases: end of file on the lifeline ends the anchor without
// pausing.
func TestRunEOFReleases(t *testing.T) {
	r, w := pipe(t)
	_ = w.Close()
	paused := 0
	if got := Run(r, RunOptions{Getuid: nonRoot, SetNoNewPrivs: nnpOK, Pause: pauseRecorder(&paused)}); got != ExitReleased || paused != 0 {
		t.Errorf("Run = %d, paused %d", got, paused)
	}
}

// TestRunAnchoredPauses: the Anchored byte makes the anchor close the
// lifeline and pause.
func TestRunAnchoredPauses(t *testing.T) {
	r, w := pipe(t)
	if _, err := w.Write([]byte{Anchored}); err != nil {
		t.Fatal(err)
	}
	paused := 0
	if got := Run(r, RunOptions{Getuid: nonRoot, SetNoNewPrivs: nnpOK, Pause: pauseRecorder(&paused)}); got != ExitReleased || paused != 1 {
		t.Errorf("Run = %d, paused %d", got, paused)
	}
	// The anchor closed its end: a write now fails.
	if _, err := w.Write([]byte{Anchored}); !errors.Is(err, syscall.EPIPE) {
		t.Errorf("the lifeline is still open: %v", err)
	}
}

// TestRunRefuses: as root, without no-new-privileges, or without a
// lifeline, the anchor refuses; another byte releases it.
func TestRunRefuses(t *testing.T) {
	r, w := pipe(t)
	paused := 0
	if got := Run(r, RunOptions{Getuid: func() int { return 0 }, SetNoNewPrivs: nnpOK, Pause: pauseRecorder(&paused)}); got != ExitRefused {
		t.Errorf("as root: %d", got)
	}
	r2, _ := pipe(t)
	if got := Run(r2, RunOptions{Getuid: nonRoot, SetNoNewPrivs: func() error { return errors.New("no") }, Pause: pauseRecorder(&paused)}); got != ExitRefused {
		t.Errorf("without NNP: %d", got)
	}
	if got := Run(nil, RunOptions{}); got != ExitRefused {
		t.Errorf("without a lifeline: %d", got)
	}
	r3, w3 := pipe(t)
	_, _ = w3.Write([]byte{'x'})
	if got := Run(r3, RunOptions{Getuid: nonRoot, SetNoNewPrivs: nnpOK, Pause: pauseRecorder(&paused)}); got != ExitReleased || paused != 0 {
		t.Errorf("another byte: %d, paused %d", got, paused)
	}
	_ = w
}

func testSpawner(t *testing.T) ExecSpawner {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return ExecSpawner{Path: exe, sameCredential: true}
}

// TestSpawnReleaseLeavesNoProcess: a released anchor exits; nothing is left.
func TestSpawnReleaseLeavesNoProcess(t *testing.T) {
	h, err := testSpawner(t).Spawn(-1)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = h.Close() }()
	if h.PID() <= 0 {
		t.Fatalf("pid %d", h.PID())
	}
	if !h.Release(10 * time.Second) {
		t.Fatal("the released anchor did not exit")
	}
	if h.Alive() {
		t.Error("the released anchor is reported alive")
	}
	if err := unix.Kill(h.PID(), 0); !errors.Is(err, unix.ESRCH) {
		t.Errorf("the anchor's pid still exists: %v", err)
	}
}

// TestSpawnAnchoredStays: an anchored anchor keeps running after its
// lifeline is closed.
func TestSpawnAnchoredStays(t *testing.T) {
	h, err := testSpawner(t).Spawn(-1)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if h.PidFD() >= 0 {
			_ = unix.PidfdSendSignal(h.PidFD(), unix.SIGKILL, nil, 0)
		}
		h.Release(10 * time.Second)
		_ = h.Close()
	})
	if err := h.Anchor(); err != nil {
		t.Fatal(err)
	}
	if err := h.Anchor(); err == nil {
		t.Error("a second Anchor succeeded")
	}
	// Released now, it must not exit: the lifeline is already done.
	if h.Release(300 * time.Millisecond) {
		t.Error("the anchored anchor exited")
	}
	if !h.Alive() {
		t.Error("the anchored anchor is not alive")
	}
}

// TestSpawnRefusesRoot: the spawner never runs the anchor as root.
func TestSpawnRefusesRoot(t *testing.T) {
	if _, err := (ExecSpawner{UID: 0, GID: 566}).Spawn(-1); err == nil {
		t.Error("uid 0 accepted")
	}
	if _, err := (ExecSpawner{UID: 566, GID: 0}).Spawn(-1); err == nil {
		t.Error("gid 0 accepted")
	}
}

// TestProbeAliveEPERM: a pidfd whose process may not be signalled (EPERM:
// the scope helper has no CAP_KILL and the anchor runs under another uid)
// is alive; one whose process is gone (ESRCH) or any other error is not.
func TestProbeAliveEPERM(t *testing.T) {
	old := pidfdSendSignal
	t.Cleanup(func() { pidfdSendSignal = old })
	for errno, want := range map[error]bool{nil: true, unix.EPERM: true, unix.ESRCH: false, unix.EBADF: false} {
		pidfdSendSignal = func(int, unix.Signal, *unix.Siginfo, int) error { return errno }
		if got := probeAlive(3); got != want {
			t.Errorf("signal 0 answered %v: alive %v, want %v", errno, got, want)
		}
	}
}
