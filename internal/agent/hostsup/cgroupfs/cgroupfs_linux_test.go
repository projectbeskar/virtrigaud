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

package cgroupfs

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/layout"
)

// fakeCgroup2 reports every file system as cgroup v2.
func fakeCgroup2(_ int, st *unix.Statfs_t) error {
	st.Type = unix.CGROUP2_SUPER_MAGIC
	return nil
}

func write(t *testing.T, path, data string) {
	t.Helper()
	// Atomically, as the kernel's control files read: a reader never sees
	// a half-written file.
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
}

// TestOpenRefusesOtherFS: a directory not on cgroup v2 is refused.
func TestOpenRefusesOtherFS(t *testing.T) {
	if _, err := Open(t.TempDir(), Options{}); !errors.Is(err, ErrNotCgroup2) {
		t.Fatalf("a tmpfs directory was accepted: %v", err)
	}
	d, err := Open(t.TempDir(), Options{Statfs: fakeCgroup2})
	if err != nil {
		t.Fatal(err)
	}
	_ = d.Close()
}

// TestOpenRefusesSymlink: the directory and its children are never reached
// through a symbolic link.
func TestOpenRefusesSymlink(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "real"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("real", filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(filepath.Join(root, "link"), Options{Statfs: fakeCgroup2}); err == nil {
		t.Error("a symbolic link was opened")
	}
	d, err := Open(root, Options{Statfs: fakeCgroup2})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Close() }()
	if _, err := d.Open("link"); err == nil {
		t.Error("a child symbolic link was opened")
	}
	for _, bad := range []string{"", ".", "..", "real/x", "a\x00"} {
		if _, err := d.Open(bad); !errors.Is(err, ErrNotAllowed) {
			t.Errorf("Open(%q): %v", bad, err)
		}
		if err := d.Mkdir(bad); !errors.Is(err, ErrNotAllowed) {
			t.Errorf("Mkdir(%q): %v", bad, err)
		}
	}
}

// TestWriteAllowList: only the allow-listed control files are written.
func TestWriteAllowList(t *testing.T) {
	root := t.TempDir()
	for _, f := range []string{layout.FileKill, "cgroup.freeze", "memory.oom.group", layout.FileEvents} {
		write(t, filepath.Join(root, f), "0")
	}
	d, err := Open(root, Options{Statfs: fakeCgroup2})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Close() }()
	if err := d.Write(layout.FileKill, "1"); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"cgroup.freeze", "memory.oom.group", layout.FileEvents} {
		if err := d.Write(f, "1"); !errors.Is(err, ErrNotAllowed) {
			t.Errorf("write %s: %v", f, err)
		}
		if b, _ := os.ReadFile(filepath.Join(root, f)); string(b) != "0" {
			t.Errorf("%s was written: %q", f, b)
		}
	}
	if _, err := d.Read("io.stat"); !errors.Is(err, ErrNotAllowed) {
		t.Errorf("read io.stat: %v", err)
	}
}

// TestMkdirModeIgnoresUmask: a created cgroup directory is 0755 even under
// the helpers' UMask=0077, so the agent can read its cgroup.events.
func TestMkdirModeIgnoresUmask(t *testing.T) {
	root := t.TempDir()
	d, err := Open(root, Options{Statfs: fakeCgroup2})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Close() }()
	old := unix.Umask(0o077)
	err = d.Mkdir("leaf")
	unix.Umask(old)
	if err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(filepath.Join(root, "leaf"))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o755 {
		t.Errorf("a created cgroup is %v, want 0755", fi.Mode().Perm())
	}
}

// TestRepairMode: an existing cgroup directory left 0700 (created under a
// umask before the mode was set explicitly) is reported and, with repair,
// set to 0755.
func TestRepairMode(t *testing.T) {
	root := t.TempDir()
	d, err := Open(root, Options{Statfs: fakeCgroup2})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Close() }()
	if err := os.Mkdir(filepath.Join(root, "vms"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(root, "vms"), 0o700); err != nil {
		t.Fatal(err)
	}
	if ok, err := d.RepairMode("vms", false); err != nil || ok {
		t.Errorf("a 0700 cgroup reads right: %v, %v", ok, err)
	}
	if ok, err := d.RepairMode("vms", true); err != nil || !ok {
		t.Fatalf("repair: %v, %v", ok, err)
	}
	fi, err := os.Stat(filepath.Join(root, "vms"))
	if err != nil || fi.Mode().Perm() != 0o755 {
		t.Errorf("after the repair: %v, %v", fi.Mode().Perm(), err)
	}
	if ok, err := d.RepairMode("vms", false); err != nil || !ok {
		t.Errorf("a 0755 cgroup reads wrong: %v, %v", ok, err)
	}
	if _, err := d.RepairMode("../x", true); !errors.Is(err, ErrNotAllowed) {
		t.Errorf("a path outside the directory: %v", err)
	}
}

// TestDirOperations: mkdir, children, inode, rmdir, procs.
func TestDirOperations(t *testing.T) {
	root := t.TempDir()
	d, err := Open(root, Options{Statfs: fakeCgroup2})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Close() }()
	if err := d.Mkdir("a"); err != nil {
		t.Fatal(err)
	}
	if err := d.Mkdir("a"); !errors.Is(err, fs.ErrExist) {
		t.Errorf("second mkdir: %v", err)
	}
	write(t, filepath.Join(root, "file"), "")
	kids, err := d.Children()
	if err != nil || len(kids) != 1 || kids[0] != "a" {
		t.Errorf("Children = %v, %v", kids, err)
	}
	c, err := d.Open("a")
	if err != nil {
		t.Fatal(err)
	}
	var st unix.Stat_t
	if err := unix.Stat(filepath.Join(root, "a"), &st); err != nil {
		t.Fatal(err)
	}
	if ino, err := c.Ino(); err != nil || ino != st.Ino {
		t.Errorf("Ino = %d, %v, want %d", ino, err, st.Ino)
	}
	write(t, filepath.Join(root, "a", layout.FileProcs), "12\n34\n")
	if p, err := ReadProcs(c); err != nil || len(p) != 2 || p[0] != 12 || p[1] != 34 {
		t.Errorf("ReadProcs = %v, %v", p, err)
	}
	write(t, filepath.Join(root, "a", layout.FileProcs), "x\n")
	if _, err := ReadProcs(c); err == nil {
		t.Error("a malformed cgroup.procs was accepted")
	}
	_ = c.Close()
	if err := os.Remove(filepath.Join(root, "a", layout.FileProcs)); err != nil {
		t.Fatal(err)
	}
	if err := d.Rmdir("a"); err != nil {
		t.Fatal(err)
	}
}

// TestParseEvents: populated must be present and 0 or 1.
func TestParseEvents(t *testing.T) {
	for in, want := range map[string]bool{"populated 0\nfrozen 0\n": false, "frozen 0\npopulated 1\n": true} {
		ev, err := ParseEvents([]byte(in))
		if err != nil || ev.Populated != want {
			t.Errorf("ParseEvents(%q) = %v, %v", in, ev, err)
		}
	}
	for _, in := range []string{"", "frozen 0\n", "populated 2\n", "populated 0\npopulated 1\n", "populated\n"} {
		if _, err := ParseEvents([]byte(in)); err == nil {
			t.Errorf("ParseEvents(%q) accepted", in)
		}
	}
}

// TestWaitUnpopulated: the wait returns when cgroup.events turns to
// populated 0, at the deadline otherwise, and at once for a removed cgroup.
func TestWaitUnpopulated(t *testing.T) {
	root := t.TempDir()
	events := filepath.Join(root, layout.FileEvents)
	write(t, events, "populated 1\nfrozen 0\n")
	d, err := Open(root, Options{Statfs: fakeCgroup2})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Close() }()

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	err = WaitUnpopulated(ctx, d, WaitOptions{PollEvery: 20 * time.Millisecond})
	cancel()
	if !errors.Is(err, ErrTimeout) {
		t.Fatalf("populated leaf: %v", err)
	}

	done := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		done <- WaitUnpopulated(ctx, d, WaitOptions{PollEvery: time.Second})
	}()
	write(t, events, "populated 0\nfrozen 0\n")
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the wait did not notice the change")
	}

	if err := os.Remove(events); err != nil {
		t.Fatal(err)
	}
	if err := WaitUnpopulated(context.Background(), d, WaitOptions{}); err != nil {
		t.Errorf("removed cgroup: %v", err)
	}
	write(t, events, "garbage\n")
	if err := WaitUnpopulated(context.Background(), d, WaitOptions{}); err == nil {
		t.Error("malformed cgroup.events read as unpopulated")
	}
}

// TestRoleWriteAllowList: a directory opened with a role's list writes only
// that role's files, in its children too.
func TestRoleWriteAllowList(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "leaf"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{layout.FileProcs, layout.FileKill} {
		write(t, filepath.Join(root, "leaf", f), "")
	}
	d, err := Open(root, Options{Statfs: fakeCgroup2, Writable: layout.VMMWritable})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Close() }()
	leaf, err := d.Open("leaf")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = leaf.Close() }()
	if err := leaf.Write(layout.FileKill, "1"); err != nil {
		t.Errorf("vmm kill: %v", err)
	}
	// The vmm role moves a launcher it started, held at its gate, into the
	// leaf; it never writes a subtree's controllers or bounds.
	if err := leaf.Write(layout.FileProcs, "1"); err != nil {
		t.Errorf("vmm cgroup.procs: %v", err)
	}
	if err := leaf.Write(layout.FileSubtreeControl, "+pids"); !errors.Is(err, ErrNotAllowed) {
		t.Errorf("vmm wrote cgroup.subtree_control: %v", err)
	}
}
