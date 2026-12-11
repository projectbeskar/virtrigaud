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

package fsx

import (
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// movedOutTree builds base/root/a/b/c/leaf and an empty base/outside on the
// same filesystem.
func movedOutTree(t *testing.T) (root, outside string) {
	t.Helper()
	base := t.TempDir()
	root, outside = filepath.Join(base, "root"), filepath.Join(base, "outside")
	require.NoError(t, os.MkdirAll(filepath.Join(root, "a", "b", "c"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(root, "a", "b", "c", "leaf"), []byte("x"), 0o600))
	require.NoError(t, os.MkdirAll(outside, 0o700))
	return root, outside
}

// moveOnce returns a hook that moves root/a/b to outside/b the first time it
// is called with stage at index i (the attacker owns b and renames it away
// while the walk holds it), recording every stage it sees.
func moveOnce(t *testing.T, root, outside, stage string, i int, seen *[]string) func(string, int) {
	t.Helper()
	moved := false
	return func(st string, n int) {
		*seen = append(*seen, st)
		if st == stage && n == i && !moved {
			moved = true
			require.NoError(t, os.Rename(filepath.Join(root, "a", "b"), filepath.Join(outside, "b")))
		}
	}
}

// TestWalkDeepPathIsContained: a deep path whose directories stay where they
// are opens and creates as before, and leaks nothing.
func TestWalkDeepPathIsContained(t *testing.T) {
	root, _ := movedOutTree(t)
	dfd := rootDirFD(t, root)
	before := openFDs(t)
	for _, tt := range []struct {
		rel   string
		flags int
		mode  uint32
	}{
		{"a/b/c/leaf", unix.O_RDONLY, 0},
		{"a/b/c/new", unix.O_RDWR | unix.O_CREAT | unix.O_EXCL, 0o600},
		{"a/b/c", unix.O_PATH | unix.O_DIRECTORY, 0},
		{"a", unix.O_PATH | unix.O_DIRECTORY, 0},
	} {
		fd, err := walkOpen(realSyscalls(), dfd, tt.rel, tt.flags|unix.O_CLOEXEC, tt.mode, walkOpts{xdev: true})
		require.NoError(t, err, tt.rel)
		_ = unix.Close(fd)
	}
	assert.Equal(t, before, openFDs(t))
}

// TestWalkRefusesDirectoryMovedOut: an intermediate directory renamed out of
// the start directory while the walk holds it must not be used.
func TestWalkRefusesDirectoryMovedOut(t *testing.T) {
	tests := []struct {
		name  string
		rel   string
		flags int
		mode  uint32
		stage string
		at    int
		// never is a stage the walk must not reach (the check came first).
		never string
		// created: the walk created the file before it noticed.
		created bool
	}{
		{"read after the move", "a/b/c/leaf", unix.O_RDONLY, 0, "step", 1, "", false},
		{"read after the last directory", "a/b/c/leaf", unix.O_RDONLY, 0, "step", 2, "", false},
		{"create refused before it is made", "a/b/c/new", unix.O_RDWR | unix.O_CREAT | unix.O_EXCL, 0o600, "step", 1, "opened", false},
		{"create moved out after the first check", "a/b/c/new", unix.O_RDWR | unix.O_CREAT | unix.O_EXCL, 0o600, "final", 0, "", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root, outside := movedOutTree(t)
			dfd := rootDirFD(t, root)
			var seen []string
			hook := moveOnce(t, root, outside, tt.stage, tt.at, &seen)
			createdOutside := false
			wrapped := func(st string, n int) {
				hook(st, n)
				if st == "opened" {
					_, err := os.Lstat(filepath.Join(outside, "b", "c", "new"))
					createdOutside = err == nil
				}
			}
			before := openFDs(t)
			fd, err := walkOpen(realSyscalls(), dfd, tt.rel, tt.flags|unix.O_CLOEXEC, tt.mode, walkOpts{xdev: true, hook: wrapped})
			closeIf(fd, err)
			require.ErrorIs(t, err, unix.EXDEV)
			assert.Equal(t, before, openFDs(t), "no descriptor leaked on the refusal")
			if tt.never != "" {
				assert.NotContains(t, seen, tt.never, "the create must be refused before it is made")
			}
			assert.Equal(t, tt.created, createdOutside)
			_, statErr := os.Lstat(filepath.Join(outside, "b", "c", "new"))
			assert.ErrorIs(t, statErr, os.ErrNotExist, "no file may be left outside the start directory")
		})
	}
}

// TestWalkMovedOutIsExdev: the walk of a Root's descriptor refuses with the
// errno openat2 returns, which the Root maps to ErrEscape.
func TestWalkMovedOutIsExdev(t *testing.T) {
	withWalk(t)
	root, outside := movedOutTree(t)
	r, err := OpenRoot(root, Options{})
	require.NoError(t, err)
	defer func() { _ = r.Close() }()
	var seen []string
	hook := moveOnce(t, root, outside, "step", 1, &seen)
	fd, err := walkOpen(r.sys, r.fd, "a/b/c/leaf", unix.O_RDONLY|unix.O_CLOEXEC, 0, walkOpts{xdev: true, hook: hook})
	closeIf(fd, err)
	require.ErrorIs(t, err, unix.EXDEV)
}

// TestCheckContainedClimb: the climb stops at a directory that is its own
// parent, and is bounded by the number of components plus the slack.
func TestCheckContainedClimb(t *testing.T) {
	root, outside := movedOutTree(t)
	rfd := rootDirFD(t, root)
	ofd := rootDirFD(t, outside)
	slash, err := unix.Open("/", unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	require.NoError(t, err)
	defer func() { _ = unix.Close(slash) }()

	require.NoError(t, checkContained(realSyscalls(), rfd, rfd, 1), "the start directory is contained in itself")
	deep := rootDirFD(t, filepath.Join(root, "a", "b", "c"))
	require.NoError(t, checkContained(realSyscalls(), rfd, deep, 4))
	require.ErrorIs(t, checkContained(realSyscalls(), rfd, ofd, 100), unix.EXDEV, "a sibling directory is outside")

	// The top of the filesystem is its own parent: refused at once, however
	// many components the path had.
	var calls atomic.Int32
	sys := realSyscalls()
	sys.statx = func(d int, p string, f, m int, st *unix.Statx_t) error {
		calls.Add(1)
		return unix.Statx(d, p, f, m, st)
	}
	require.ErrorIs(t, checkContained(sys, rfd, slash, 1000), unix.EXDEV)
	assert.LessOrEqual(t, calls.Load(), int32(6), "the climb ends at the top of the filesystem")

	// A directory whose ancestors never include the root and never end is
	// given up on after comps+slack ascents; without the bound this fake
	// "matches" the root after a thousand calls and reports it contained.
	calls.Store(0)
	endless := realSyscalls()
	endless.statx = func(_ int, _ string, _, _ int, st *unix.Statx_t) error {
		n := calls.Add(1)
		st.Mask = unix.STATX_INO
		st.Ino = uint64(n) //nolint:gosec // a small counter
		if n == 1 || n > 1000 {
			st.Ino = 1 << 40
		}
		return nil
	}
	before := openFDs(t)
	require.ErrorIs(t, checkContained(endless, rfd, deep, 3), unix.EXDEV)
	assert.LessOrEqual(t, calls.Load(), int32(2*(3+climbSlack)+4), "the climb is bounded")
	assert.Equal(t, before, openFDs(t))
}

// TestWalkStrictStatxFailureRefuses: the strict resolution of an O_PATH final
// component asks statx whether it is a symbolic link; when statx cannot
// answer, the path is refused.
func TestWalkStrictStatxFailureRefuses(t *testing.T) {
	root, _ := movedOutTree(t)
	dfd := rootDirFD(t, root)
	typeOnly := func(err error, drop bool) func(int, string, int, int, *unix.Statx_t) error {
		return func(d int, p string, f, m int, st *unix.Statx_t) error {
			if p == "" && m == unix.STATX_TYPE { // fdIsSymlink's call
				if err != nil {
					return err
				}
				if drop {
					st.Mask = 0
					return nil
				}
			}
			return unix.Statx(d, p, f, m, st)
		}
	}
	flags := unix.O_PATH | unix.O_DIRECTORY | unix.O_CLOEXEC
	fd, err := walkOpen(realSyscalls(), dfd, "a/b", flags, 0, walkOpts{strict: true})
	closeIf(fd, err)
	require.NoError(t, err, "control: the walk works with a working statx")

	for _, tt := range []struct {
		name string
		err  error
		drop bool
		want error
	}{
		{"statx fails", unix.EIO, false, unix.EIO},
		{"statx filtered", unix.ENOSYS, false, ErrNoOpenat2},
		{"statx reports no type", nil, true, ErrNoOpenat2},
	} {
		t.Run(tt.name, func(t *testing.T) {
			sys := realSyscalls()
			sys.statx = typeOnly(tt.err, tt.drop)
			before := openFDs(t)
			fd, err := walkOpen(sys, dfd, "a/b", flags, 0, walkOpts{strict: true})
			closeIf(fd, err)
			require.ErrorIs(t, err, tt.want)
			assert.Equal(t, before, openFDs(t))
		})
	}
	t.Run("through openStrict", func(t *testing.T) {
		withWalk(t)
		sys := realSyscalls()
		sys.statx = typeOnly(unix.EIO, false)
		fd, err := openStrict(root, sys)
		closeIf(fd, err)
		require.Error(t, err)
	})
}
