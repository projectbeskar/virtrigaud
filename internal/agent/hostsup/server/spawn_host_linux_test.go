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

package server

import (
	"crypto/sha256"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/projectbeskar/virtrigaud/internal/agent/launcher/profile"
)

// The real-kernel halves of SPAWN that need no privilege: the launcher's
// verification, the helper's own binary, the slot sweep, a real child's
// pidfd, wait and kill, and the readiness sample.

// launcherTree is a launcher installed below a test-owned root.
type launcherTree struct {
	root, dir, path string
	pin             []byte
	owner           uint32
}

func newLauncherTree(t *testing.T) *launcherTree {
	t.Helper()
	root := t.TempDir()
	if err := os.Chmod(root, 0o755); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "usr", "lib")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(root, "usr"), 0o755); err != nil {
		t.Fatal(err)
	}
	content := []byte("a launcher image")
	path := filepath.Join(dir, "vrtg-launcher")
	if err := os.WriteFile(path, content, 0o755); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(content)
	return &launcherTree{root: root, dir: dir, path: path, pin: sum[:], owner: uint32(os.Getuid())} // #nosec G115 -- a uid
}

func (l *launcherTree) check() launcherCheck {
	return launcherCheck{path: l.path, pin: l.pin, owner: l.owner, chainRoot: l.root}
}

// TestLauncherCheck: the launcher verifies only when it is the pinned file,
// regular, not group- or other-writable, without set-id bits, below
// directories owned and writable by its owner only, reached without a
// symbolic link.
func TestLauncherCheck(t *testing.T) {
	l := newLauncherTree(t)
	f, err := l.check().open()
	if err != nil {
		t.Fatalf("a good launcher: %v", err)
	}
	_ = f.Close()
	for name, c := range map[string]func(t *testing.T, l *launcherTree) launcherCheck{
		"no pin":      func(_ *testing.T, l *launcherTree) launcherCheck { c := l.check(); c.pin = nil; return c },
		"other pin":   func(_ *testing.T, l *launcherTree) launcherCheck { c := l.check(); c.pin = make([]byte, 32); return c },
		"other owner": func(_ *testing.T, l *launcherTree) launcherCheck { c := l.check(); c.owner++; return c },
		"relative": func(_ *testing.T, l *launcherTree) launcherCheck {
			c := l.check()
			c.path = "usr/lib/vrtg-launcher"
			return c
		},
		"outside root": func(_ *testing.T, l *launcherTree) launcherCheck {
			c := l.check()
			c.chainRoot = filepath.Join(l.root, "usr", "lib", "x")
			return c
		},
		"group-writable file": func(t *testing.T, l *launcherTree) launcherCheck {
			if err := os.Chmod(l.path, 0o775); err != nil {
				t.Fatal(err)
			}
			return l.check()
		},
		"set-id file": func(t *testing.T, l *launcherTree) launcherCheck {
			if err := unix.Chmod(l.path, 0o4755); err != nil {
				t.Fatal(err)
			}
			return l.check()
		},
		"writable directory": func(t *testing.T, l *launcherTree) launcherCheck {
			if err := os.Chmod(l.dir, 0o777); err != nil {
				t.Fatal(err)
			}
			return l.check()
		},
		"writable root": func(t *testing.T, l *launcherTree) launcherCheck {
			if err := os.Chmod(l.root, 0o775); err != nil {
				t.Fatal(err)
			}
			return l.check()
		},
		"symlinked file": func(t *testing.T, l *launcherTree) launcherCheck {
			real := l.path + ".real"
			if err := os.Rename(l.path, real); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(real, l.path); err != nil {
				t.Fatal(err)
			}
			return l.check()
		},
		"symlinked directory": func(t *testing.T, l *launcherTree) launcherCheck {
			other := filepath.Join(l.root, "other")
			if err := os.Rename(l.dir, other); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(other, l.dir); err != nil {
				t.Fatal(err)
			}
			return l.check()
		},
		"not a file": func(t *testing.T, l *launcherTree) launcherCheck {
			if err := os.Remove(l.path); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(l.path, 0o755); err != nil {
				t.Fatal(err)
			}
			return l.check()
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := c(t, newLauncherTree(t))
			f, err := c.open()
			if err == nil {
				_ = f.Close()
				t.Fatal("verified")
			}
			if !errors.Is(err, ErrLauncherUnverified) {
				t.Errorf("%v does not wrap ErrLauncherUnverified", err)
			}
		})
	}
	// The exported check refuses a missing pin too.
	if err := VerifyLauncher(l.path, nil); !errors.Is(err, ErrLauncherUnverified) {
		t.Errorf("VerifyLauncher without a pin: %v", err)
	}
}

// TestSelfBinaryChanged: the helper notices the file its executable path
// names being replaced or removed, not merely touched.
func TestSelfBinaryChanged(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "vrtg-helper")
	if err := os.WriteFile(bin, []byte("v1"), 0o755); err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(dir, "exe")
	if err := os.Symlink(bin, exe); err != nil {
		t.Fatal(err)
	}
	self, err := readSelf(exe)
	if err != nil {
		t.Fatal(err)
	}
	if self.changed() {
		t.Fatal("changed at start")
	}
	if err := os.Chtimes(bin, time.Unix(0, 0), time.Unix(0, 0)); err != nil {
		t.Fatal(err)
	}
	if self.changed() {
		t.Error("a touched binary counts as changed")
	}
	next := bin + ".new"
	if err := os.WriteFile(next, []byte("v2"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(next, bin); err != nil {
		t.Fatal(err)
	}
	if !self.changed() {
		t.Error("a replaced binary is not noticed")
	}
	if err := os.Remove(bin); err != nil {
		t.Fatal(err)
	}
	if !self.changed() {
		t.Error("a removed binary is not noticed")
	}
	gone := filepath.Join(dir, "gone")
	if err := os.Symlink("/usr/lib/virtrigaud/vrtg-helper (deleted)", gone); err != nil {
		t.Fatal(err)
	}
	if _, err := readSelf(gone); err == nil {
		t.Error("a deleted executable read as on disk")
	}
	// The running test binary reads.
	if _, err := readSelf("/proc/self/exe"); err != nil {
		t.Errorf("own executable: %v", err)
	}
}

// TestSweepOwned: the sweep removes every entry the slot uid owns, below
// directories of any owner, removes a slot directory once emptied, never
// follows a symbolic link (the link goes, its target stays), leaves other
// uids' entries alone, and fails past its bounds.
func TestSweepOwned(t *testing.T) {
	uid := uint32(os.Getuid()) // #nosec G115 -- a uid
	tmp, shm, outside := t.TempDir(), t.TempDir(), t.TempDir()
	target := filepath.Join(outside, "precious")
	if err := os.WriteFile(target, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"a/b/c"} {
		if err := os.MkdirAll(filepath.Join(tmp, p), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{filepath.Join(tmp, "x"), filepath.Join(tmp, "a/b/c/y"), filepath.Join(shm, "seg")} {
		if err := os.WriteFile(f, []byte("z"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(target, filepath.Join(tmp, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(tmp, "dirlink")); err != nil {
		t.Fatal(err)
	}
	// Another uid owns nothing here: nothing goes.
	if err := sweepOwned([]string{tmp, shm, filepath.Join(tmp, "missing")}, uid+1); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(tmp, "a/b/c/y")); err != nil {
		t.Fatalf("another uid's sweep removed a file: %v", err)
	}
	if err := sweepOwned([]string{tmp, shm}, uid); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{tmp, shm} {
		ents, _ := os.ReadDir(d)
		if len(ents) != 0 {
			t.Errorf("%s still holds %v", d, ents)
		}
	}
	if b, err := os.ReadFile(target); err != nil || string(b) != "keep" {
		t.Errorf("the link's target: %q %v", b, err)
	}
	// Past the depth bound.
	deep := tmp
	for range maxSweepDepth + 2 {
		deep = filepath.Join(deep, "d")
	}
	if err := os.MkdirAll(deep, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := sweepOwned([]string{tmp}, uid); !errors.Is(err, errSweepBound) {
		t.Errorf("past the depth bound: %v", err)
	}
}

// TestProcessStarterRealChild: a real child started with a pidfd is
// peeked without reaping, reaped through the poller with its exit status or
// signal, killed through its pidfd, and its pidfd duplicated.
func TestProcessStarterRealChild(t *testing.T) {
	null, err := os.Open(devNull)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = null.Close() }()
	start := func(script string) child {
		t.Helper()
		c, err := processStarter{}.start(&startSpec{path: "/bin/sh", argv: []string{"sh", "-c", script},
			files: []*os.File{null, null, null, null, null}})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	c := start("exit 7")
	waitFor(t, "the exit", func() bool { r, err := c.Peek(); return err == nil && r != nil })
	r, _ := c.Peek()
	if !r.GetExited() || r.GetExitCode() != 7 {
		t.Errorf("peek %v", r)
	}
	if r2, _ := c.Peek(); r2.GetExitCode() != 7 {
		t.Error("peek reaped")
	}
	if r, err := c.Reap(); err != nil || r.GetExitCode() != 7 || r.GetSignal() != 0 {
		t.Errorf("reap %v %v", r, err)
	}
	c.Release()

	c = start("exec sleep 30")
	if r, err := c.Peek(); err != nil || r != nil {
		t.Errorf("running peek %v %v", r, err)
	}
	d, err := c.DupPidFD()
	if err != nil {
		t.Fatal(err)
	}
	if err := unix.PidfdSendSignal(d, 0, nil, 0); err != nil {
		t.Errorf("the duplicate is not the child's pidfd: %v", err)
	}
	_ = unix.Close(d)
	// A running child fails the readiness sample on what it is (an
	// ordinary process), not as gone.
	if _, err := sampleReadiness(defaultProc, readinessExpect{pid: c.PID(), uid: 1, gid: 1}); !errors.Is(err, errReadiness) {
		t.Errorf("sample of a running child: %v", err)
	}
	if err := c.Kill(); err != nil {
		t.Fatal(err)
	}
	if r, err := c.Reap(); err != nil || r.GetSignal() != int32(unix.SIGKILL) || r.GetExitCode() != 0 {
		t.Errorf("reap killed %v %v", r, err)
	}
	if err := c.Kill(); err != nil {
		t.Errorf("killing a reaped child: %v", err)
	}
	pid := c.PID()
	c.Release()
	if _, err := sampleReadiness(defaultProc, readinessExpect{pid: pid}); !errors.Is(err, errNotSampled) && !errors.Is(err, errReadiness) {
		t.Errorf("sample of a reaped child: %v", err)
	}
}

// TestSampleReadiness: every property of the sample is checked, on every
// thread; a missing entry is "not sampled", never a pass.
func TestSampleReadiness(t *testing.T) {
	k := newFakeCgroupTree(t)
	l := newFakeLauncher(t, k)
	rl := map[profile.Resource]uint64{profile.RlimitCPU: 30, profile.RlimitFSIZE: testFSize, profile.RlimitCORE: 0,
		profile.RlimitNPROC: 64, profile.RlimitNOFILE: 64, profile.RlimitMEMLOCK: 0, profile.RlimitAS: 256 << 20}
	exp := readinessExpect{pid: 500, uid: 3000000, gid: 3000000, minFilters: 2, cgroup: "/vrtg.slice/vrtg-vms.scope/helpers/" + testOp, rlimits: rl}
	good := func() *procState {
		st := &procState{uid: "3000000", gid: "3000000", caps: map[string]string{}, nnp: "1", seccomp: "2", filters: "2",
			cgroup: exp.cgroup, limits: map[string][2]string{}, startTime: 99}
		for _, f := range capFields {
			st.caps[f] = "0000000000000000"
		}
		for res, v := range rl {
			st.limits[limitNames[res]] = [2]string{itoa(v), itoa(v)}
		}
		return st
	}
	l.writeProc(500, good())
	s, err := sampleReadiness(l.proc, exp)
	if err != nil || s.startTime != 99 {
		t.Fatalf("good: %v %v", s, err)
	}
	for name, mod := range map[string]func(*procState){
		"uid":            func(s *procState) { s.uid = "0" },
		"gid":            func(s *procState) { s.gid = "3000001" },
		"groups":         func(s *procState) { s.groups = "36" },
		"effective":      func(s *procState) { s.caps["CapEff:"] = "0000000000000080" },
		"permitted":      func(s *procState) { s.caps["CapPrm:"] = "0000000000000001" },
		"inheritable":    func(s *procState) { s.caps["CapInh:"] = "0000000000000001" },
		"bounding":       func(s *procState) { s.caps["CapBnd:"] = "000001ffffffffff" },
		"ambient":        func(s *procState) { s.caps["CapAmb:"] = "0000000000000001" },
		"no nnp":         func(s *procState) { s.nnp = "0" },
		"no seccomp":     func(s *procState) { s.seccomp = "0" },
		"strict seccomp": func(s *procState) { s.seccomp = "1" },
		"few filters":    func(s *procState) { s.filters = "1" },
		"cgroup":         func(s *procState) { s.cgroup = "/system.slice/x.service" },
		"soft limit":     func(s *procState) { s.limits["Max address space"] = [2]string{"unlimited", itoa(256 << 20)} },
		"hard limit":     func(s *procState) { s.limits["Max cpu time"] = [2]string{"30", "unlimited"} },
		"missing limit":  func(s *procState) { delete(s.limits, "Max file size") },
	} {
		st := good()
		mod(st)
		l.writeProc(600, st)
		e := exp
		e.pid = 600
		if _, err := sampleReadiness(l.proc, e); !errors.Is(err, errReadiness) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// A second thread that differs fails the sample.
	l.writeProc(700, good())
	bad := good()
	bad.caps["CapEff:"] = "0000000000000001"
	l.writeProc(701, bad)
	if err := os.Rename(filepath.Join(l.proc, "701", "task", "701"), filepath.Join(l.proc, "700", "task", "701")); err != nil {
		t.Fatal(err)
	}
	e := exp
	e.pid = 700
	if _, err := sampleReadiness(l.proc, e); !errors.Is(err, errReadiness) || !strings.Contains(err.Error(), "thread 701") {
		t.Errorf("a differing thread: %v", err)
	}
	e.pid = 800
	if _, err := sampleReadiness(l.proc, e); !errors.Is(err, errNotSampled) {
		t.Errorf("gone: %v", err)
	}
}

// TestProcessStarterGate: a real child gets the gate at fd 5 and reads
// nothing from it until it is admitted (one byte, then end of file); a child
// released without admission reads end of file at once; fewer descriptors
// than the gate's position are refused.
func TestProcessStarterGate(t *testing.T) {
	null, err := os.Open(devNull)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = null.Close() }()
	start := func() child {
		t.Helper()
		// Exit 9 when the gate gives one byte, 8 on end of file at once.
		c, err := processStarter{}.start(&startSpec{path: "/bin/sh", argv: []string{"sh", "-c",
			`b=$(head -c1 <&5 | od -An -tu1 | tr -d ' '); [ "$b" = 1 ] && exit 9; exit 8`},
			files: []*os.File{null, null, null, null, null}})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	c := start()
	time.Sleep(200 * time.Millisecond) // nothing to wait for: the child must still be held
	if r, err := c.Peek(); err != nil || r != nil {
		t.Fatalf("the child ran past its gate before its admission: %v %v", r, err)
	}
	if err := c.Admit(); err != nil {
		t.Fatal(err)
	}
	if err := c.Admit(); err == nil {
		t.Error("a second admission opened the gate again")
	}
	if r, err := c.Reap(); err != nil || r.GetExitCode() != 9 {
		t.Errorf("admitted child: %v %v", r, err)
	}
	c.Release()

	c = start()
	pc, ok := c.(*procChild)
	if !ok {
		t.Fatalf("a real start gave %T", c)
	}
	_ = pc.gate.Close() // never admitted: the gate closes without its byte
	pc.gate = nil
	if r, err := c.Reap(); err != nil || r.GetExitCode() != 8 {
		t.Errorf("released child: %v %v", r, err)
	}
	c.Release()
	if _, err := (processStarter{}).start(&startSpec{path: "/bin/true", argv: []string{"true"}, files: []*os.File{null, null, null}}); err == nil {
		t.Error("a start without room for the gate accepted")
	}
}

// TestPoolDevices: a pool names its device only when its path is the root
// of a mount showing its file system's root; an unmounted pool directory or
// a bind of a sub-directory names none.
func TestPoolDevices(t *testing.T) {
	dir := t.TempDir()
	var st unix.Stat_t
	if err := unix.Stat(dir, &st); err != nil {
		t.Fatal(err)
	}
	ops := func(isRoot bool, root string) *fsOps {
		o := realFSOps()
		o.openPool = func(string) (int, error) { return -1, errors.New("the vmm role never opens a pool for reading") }
		o.openPoolPath = func(string) (int, error) {
			return unix.Open(dir, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
		}
		o.mountOf = func(int) (uint64, bool, error) { return 42, isRoot, nil }
		o.mountinfo = func() ([]byte, error) {
			return []byte("1 0 8:1 / / rw - ext4 /dev/sda1 rw\n42 1 8:2 " + root + " /srv/pool rw - xfs /dev/sdb rw\n"), nil
		}
		return o
	}
	devs, err := poolDevices([]string{"/srv/pool"}, ops(true, "/"))
	if err != nil || !devs[st.Dev] || len(devs) != 1 {
		t.Fatalf("mounted pool: %v %v", devs, err)
	}
	if _, err := poolDevices([]string{"/srv/pool"}, ops(false, "/")); err == nil {
		t.Error("an unmounted pool directory named a device")
	}
	if _, err := poolDevices([]string{"/srv/pool"}, ops(true, "/sub")); err == nil {
		t.Error("a bind of a sub-directory named a device")
	}
	broken := ops(true, "/")
	broken.openPoolPath = func(string) (int, error) { return -1, errFake }
	if _, err := poolDevices([]string{"/srv/pool"}, broken); err == nil {
		t.Error("an unopenable pool named a device")
	}
}

// TestOpenPoolPathSearchOnly: on the real kernel, a pool root the caller
// may search but not read (a registered pool's root is the agent's, mode
// 0711, and the vmm role holds no capability) opens as a path descriptor,
// and not for reading.
func TestOpenPoolPathSearchOnly(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every directory")
	}
	dir := filepath.Join(t.TempDir(), "pool")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o100); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	fd, err := openPoolPath(dir)
	if err != nil {
		t.Fatalf("a search-only pool root as a path descriptor: %v", err)
	}
	_ = unix.Close(fd)
	if fd, err := openPool(dir); err == nil {
		_ = unix.Close(fd)
		t.Error("a search-only pool root opened for reading")
	}
}

// itoa renders a limit.
func itoa(v uint64) string { return strconv.FormatUint(v, 10) }

// TestWaitPidfdBadDescriptor: a wait on no pidfd is an error, never a
// status.
func TestWaitPidfdBadDescriptor(t *testing.T) {
	if r, err := waitPidfd(-1, unix.WEXITED|unix.WNOHANG); err == nil || r != nil {
		t.Errorf("a bad descriptor waited: %v %v", r, err)
	}
}
