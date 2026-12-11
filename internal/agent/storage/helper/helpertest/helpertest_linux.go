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

// Package helpertest holds test stand-ins for the storage helper runner
// (development builds only): a vmm helper whose SPAWN runs the launcher's
// unprivileged test build (with the static qemu-img), the real fence over a
// fake scope directory, and a pool gate. Tests of the runner and of the
// image cache's conversion use them; nothing else may.
package helpertest

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/cgroupfs"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/client"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/layout"
	"github.com/projectbeskar/virtrigaud/internal/agent/launcher/profile"
	"github.com/projectbeskar/virtrigaud/internal/agent/launcher/report"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/vmmfence"
)

// EnvLauncherTestDir names the launcher's unprivileged test build
// (hack/launcher.sh test), which carries the static qemu-img when it was
// built.
const EnvLauncherTestDir = "VRTG_LAUNCHER_TEST_DIR"

// EnvQemuImgRequired names the variable that, when set, turns a missing
// test build or a host without Landlock into a failure instead of a skip.
const EnvQemuImgRequired = "VRTG_QEMU_IMG_REQUIRED"

// SlotUID is the stand-in helper's slot uid (an ACL entry may name any uid;
// no privilege is needed to set it on one's own file). The test build runs
// the workload as the developer's own uid, which owns the files.
const SlotUID = 4242

// LauncherDir returns the launcher test build's directory when it carries
// the static qemu-img and the host has Landlock; otherwise the test is
// skipped, or failed when EnvQemuImgRequired is set.
func LauncherDir(t *testing.T) string {
	t.Helper()
	dir := os.Getenv(EnvLauncherTestDir)
	q := filepath.Join(dir, "w", "qemu-img")
	if _, err := os.Stat(q); dir == "" || err != nil {
		if os.Getenv(EnvQemuImgRequired) != "" {
			t.Fatalf("no launcher test build with the static qemu-img (%s=%q)", EnvLauncherTestDir, dir)
		}
		t.Skipf("no launcher test build with the static qemu-img (%s=%q)", EnvLauncherTestDir, dir)
	}
	abi, _, errno := syscall.Syscall(444, 0, 0, 1) // landlock_create_ruleset(NULL, 0, VERSION)
	if errno != 0 || abi == 0 {
		if os.Getenv(EnvQemuImgRequired) != "" {
			t.Fatalf("%s is set but this host has no Landlock: the qemu-img profiles cannot run", EnvQemuImgRequired)
		}
		t.Skip("the qemu-img profiles require Landlock")
	}
	return dir
}

// QemuImg returns the test build's static qemu-img (for making test images).
func QemuImg(dir string) string { return filepath.Join(dir, "w", "qemu-img") }

// LauncherSpawn is a stand-in for the vmm helper's SPAWN that runs the
// launcher's unprivileged test build, as the developer's own uid, with the
// helper's incoming layout (0 /dev/null, 1 and 2 the given pipes, 3 the
// report pipe, 4 the launcher image, 5 the gate, opened at once: this
// stand-in has no leaf to move it into, then the profile descriptors), on the
// test-only copy of the requested qemu-img profile (the same filter and
// Landlock rules; see profile.QemuImgTestSuffix). The returned channel
// carries the exit status (128+signal for a signal).
func LauncherSpawn(t *testing.T, dir string) func(r client.SpawnRequest) (chan int32, error) {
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
				t.Error(err)
				return nil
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
			_ = img.Close()
			return nil, err
		}
		cmd := exec.Command(bin) // #nosec G204 -- the test build
		cmd.Args = append([]string{"vrtg-launcher"}, args...)
		cmd.Env = []string{}
		childOut, childErr := dup(r.Stdout), dup(r.Stderr)
		cmd.Stdout, cmd.Stderr = childOut, childErr
		gr, gw, err := os.Pipe()
		if err != nil {
			_ = img.Close()
			_ = rr.Close()
			_ = rw.Close()
			return nil, err
		}
		cmd.ExtraFiles = []*os.File{rw, img, gr}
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
		if err == nil {
			_, err = gw.Write([]byte{1})
		}
		_ = gw.Close()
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
			code := int32(cmd.ProcessState.ExitCode()) // #nosec G115 -- an exit status
			if ws, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
				code = 128 + int32(ws.Signal()) // #nosec G115 -- a signal number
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
		t.Error(err)
		return
	}
	for _, n := range names {
		if fd, err := strconv.Atoi(n.Name()); err == nil && fd > 2 {
			syscall.CloseOnExec(fd)
		}
	}
}

// Helper is a stand-in vmm helper (the runner's Helper): RESERVE_SLOT gives
// SlotUID, SPAWN runs Start (LauncherSpawn), WAIT waits for that workload's
// exit, REMOVE_LEAF records the leaf. Calls are recorded in order.
type Helper struct {
	// Start starts a workload; nil fails every spawn.
	Start func(r client.SpawnRequest) (chan int32, error)

	mu     sync.Mutex
	exits  map[string]chan int32
	events []string
}

func (h *Helper) add(ev string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.events = append(h.events, ev)
}

// Events returns the calls so far ("reserve", "spawn <profile>", "wait",
// "remove <leaf>").
func (h *Helper) Events() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.events...)
}

// ReserveSlot implements the runner's Helper.
func (h *Helper) ReserveSlot(_ context.Context, _ []byte) (client.Slot, error) {
	h.add("reserve")
	return client.Slot{UID: SlotUID, ReservationID: make([]byte, 16), Expires: time.Now().Add(10 * time.Minute)}, nil
}

// Spawn implements the runner's Helper.
func (h *Helper) Spawn(_ context.Context, r client.SpawnRequest) (client.Started, error) {
	h.add("spawn " + r.Profile.String())
	if h.Start == nil {
		return client.Started{}, fmt.Errorf("the stand-in helper spawns nothing")
	}
	exit, err := h.Start(r)
	if err != nil {
		return client.Started{}, err
	}
	h.mu.Lock()
	if h.exits == nil {
		h.exits = map[string]chan int32{}
	}
	h.exits[string(r.Op)] = exit
	h.mu.Unlock()
	return client.Started{PID: 1, SlotUID: SlotUID, PidFD: -1}, nil
}

// Wait implements the runner's Helper.
func (h *Helper) Wait(ctx context.Context, op []byte, _ time.Duration) (client.WaitResult, error) {
	h.add("wait")
	h.mu.Lock()
	exit := h.exits[string(op)]
	h.mu.Unlock()
	if exit == nil {
		return client.WaitResult{}, fmt.Errorf("no workload of the operation")
	}
	select {
	case code := <-exit:
		h.mu.Lock()
		delete(h.exits, string(op))
		h.mu.Unlock()
		return client.WaitResult{Exited: true, ExitCode: code}, nil
	case <-ctx.Done():
		return client.WaitResult{}, ctx.Err()
	}
}

// RemoveLeaf implements the runner's Helper.
func (h *Helper) RemoveLeaf(_ context.Context, _ uint64, _ layout.Kind, name string) error {
	h.add("remove " + name)
	return nil
}

// VMM is the fence's stand-in kill verbs: it records each helper kill
// (with the operation id in hex, or "all") and fails with Err when set.
type VMM struct {
	mu    sync.Mutex
	kills []string
	// Err fails every kill.
	Err error
}

// KillLeaf implements vmmfence.VMM.
func (v *VMM) KillLeaf(context.Context, uint64, layout.Kind, string) error { return v.Err }

// KillHelpers implements vmmfence.VMM.
func (v *VMM) KillHelpers(_ context.Context, _ uint64, op []byte) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	name := "all"
	if op != nil {
		name, _ = layout.HelperLeafName(op)
	}
	v.kills = append(v.kills, name)
	return v.Err
}

// Kills returns the helper kills so far.
func (v *VMM) Kills() []string {
	v.mu.Lock()
	defer v.mu.Unlock()
	return append([]string(nil), v.kills...)
}

type source struct{ gen uint64 }

func (s source) VerifiedScope() (uint64, bool) { return s.gen, true }

func fakeCgroup2(_ int, st *unix.Statfs_t) error {
	st.Type = unix.CGROUP2_SUPER_MAGIC
	return nil
}

// Fence returns the real fence over a fake, verified scope directory whose
// helpers/ is unpopulated, with v as its kill verbs.
func Fence(t *testing.T, v *VMM) *vmmfence.Scope {
	t.Helper()
	scope := filepath.Join(t.TempDir(), layout.ScopeUnit)
	for _, d := range []string{scope, filepath.Join(scope, layout.HelpersDir)} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, layout.FileEvents), []byte("populated 0\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var st unix.Stat_t
	if err := unix.Stat(scope, &st); err != nil {
		t.Fatal(err)
	}
	f, err := vmmfence.NewScope(vmmfence.ScopeOptions{VMM: v, Source: source{gen: st.Ino},
		OpenScope: func() (cgroupfs.Dir, error) { return cgroupfs.Open(scope, cgroupfs.Options{Statfs: fakeCgroup2}) }})
	if err != nil {
		t.Fatal(err)
	}
	return f
}

// Gate is a pool gate that allows the pools it names, each on the device of
// its directory.
type Gate map[string]string

// SpawnAllowed implements the runner's PoolGate.
func (g Gate) SpawnAllowed(pool string) error {
	if _, ok := g[pool]; !ok {
		return fmt.Errorf("pool %q is not covered", pool)
	}
	return nil
}

// PoolDevice implements the runner's PoolGate.
func (g Gate) PoolDevice(pool string) (uint64, error) {
	dir, ok := g[pool]
	if !ok {
		return 0, fmt.Errorf("pool %q is not configured", pool)
	}
	var st unix.Stat_t
	if err := unix.Stat(dir, &st); err != nil {
		return 0, err
	}
	return st.Dev, nil
}
