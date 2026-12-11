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
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// TestMain runs the whole package's tests twice: once with openat2 resolving
// every path, then with the component walk resolving every path (the
// resolver the packaged unit gets from its seccomp filter). A failure in
// either run fails the package.
func TestMain(m *testing.M) {
	if code := m.Run(); code != 0 {
		os.Exit(code)
	}
	forceWalk.Store(true)
	fmt.Fprintln(os.Stderr, "fsx: running the whole suite again with the component walk")
	os.Exit(m.Run())
}

// withWalk forces the component walk for roots opened (and strict paths
// resolved) while the test runs, whatever mode the package run is in.
func withWalk(t *testing.T) {
	t.Helper()
	prev := forceWalk.Swap(true)
	t.Cleanup(func() { forceWalk.Store(prev) })
}

// withOpenat2 forces openat2 while the test runs.
func withOpenat2(t *testing.T) {
	t.Helper()
	prev := forceWalk.Swap(false)
	t.Cleanup(func() { forceWalk.Store(prev) })
}

// openFDs counts the descriptors of the process.
func openFDs(t *testing.T) int {
	t.Helper()
	ents, err := os.ReadDir("/proc/self/fd")
	require.NoError(t, err)
	return len(ents)
}

// rootDirFD opens dir as a plain O_PATH descriptor the test owns.
func rootDirFD(t *testing.T, dir string) int {
	t.Helper()
	fd, err := unix.Open(dir, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	require.NoError(t, err)
	t.Cleanup(func() { _ = unix.Close(fd) })
	return fd
}

func closeIf(fd int, err error) {
	if err == nil {
		_ = unix.Close(fd)
	}
}

// tree builds a directory with files, directories and symbolic links of every
// kind the resolvers must tell apart, and returns it with a directory outside
// it holding a secret.
func tree(t *testing.T) (dir, outside string) {
	t.Helper()
	dir, outside = t.TempDir(), t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "a", "b", "c"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "a", "b", "c", "leaf"), []byte("inside"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "plain"), []byte("p"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(outside, "secret"), []byte("outside"), 0o600))
	require.NoError(t, os.Symlink("plain", filepath.Join(dir, "lfile")))
	require.NoError(t, os.Symlink("a", filepath.Join(dir, "ldir")))
	require.NoError(t, os.Symlink(outside, filepath.Join(dir, "out")))
	require.NoError(t, os.Symlink("../../..", filepath.Join(dir, "a", "up")))
	require.NoError(t, os.Symlink("c", filepath.Join(dir, "a", "b", "lc")))
	require.NoError(t, os.Symlink(outside, filepath.Join(dir, "a", "b", "c", "out")))
	return dir, outside
}

// bothRoots opens dir once with openat2 and once with the walk.
func bothRoots(t *testing.T, dir string) (std, walk *Root) {
	t.Helper()
	withOpenat2(t)
	std, err := OpenRoot(dir, Options{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = std.Close() })
	withWalk(t)
	walk, err = OpenRoot(dir, Options{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = walk.Close() })
	require.False(t, std.res.walking.Load())
	require.True(t, walk.res.walking.Load())
	return std, walk
}

// outcome summarises one open: the error text and sentinels, or the identity
// and type of the opened inode.
func outcome(t *testing.T, r *Root, rel string, flags int, mode uint32) string {
	t.Helper()
	fd, err := r.openAtRoot(rel, flags, mode)
	if err != nil {
		return fmt.Sprintf("err=%v escape=%t nosys=%t unsup=%t", err,
			errors.Is(err, ErrEscape), errors.Is(err, ErrNoOpenat2), errors.Is(err, ErrUnsupported))
	}
	defer func() { _ = unix.Close(fd) }()
	var st unix.Stat_t
	require.NoError(t, unix.Fstat(fd, &st))
	return fmt.Sprintf("ok dev=%d ino=%d type=%o", st.Dev, st.Ino, st.Mode&unix.S_IFMT)
}

func TestWalkEqualsOpenat2(t *testing.T) {
	dir, _ := tree(t)
	std, walk := bothRoots(t, dir)
	long := strings.Repeat("a/", 3000) + "a"
	tests := []struct {
		name  string
		rel   string
		flags int
		mode  uint32
	}{
		{"file", "plain", unix.O_RDONLY, 0},
		{"directory", "a", unix.O_RDONLY | unix.O_DIRECTORY, 0},
		{"dot", ".", unix.O_RDONLY | unix.O_DIRECTORY, 0},
		{"dot O_PATH", ".", unix.O_PATH | unix.O_DIRECTORY, 0},
		{"deep leaf", "a/b/c/leaf", unix.O_RDONLY, 0},
		{"dot components", "a/./b/./c/leaf", unix.O_RDONLY, 0},
		{"missing", "nope", unix.O_RDONLY, 0},
		{"missing deep", "a/b/zzz/leaf", unix.O_RDONLY, 0},
		{"file as directory", "plain/x", unix.O_RDONLY, 0},
		{"file opened as directory", "plain", unix.O_RDONLY | unix.O_DIRECTORY, 0},
		{"final symlink to file", "lfile", unix.O_RDONLY, 0},
		{"final symlink to directory", "ldir", unix.O_RDONLY | unix.O_DIRECTORY, 0},
		{"final symlink O_PATH", "lfile", unix.O_PATH, 0},
		{"final symlink O_PATH directory", "ldir", unix.O_PATH | unix.O_DIRECTORY, 0},
		{"symlink at depth 1", "ldir/b", unix.O_RDONLY | unix.O_DIRECTORY, 0},
		{"symlink at depth 2", "a/up/x", unix.O_RDONLY, 0},
		{"symlink at depth 3", "a/b/lc/leaf", unix.O_RDONLY, 0},
		{"symlink at depth 4", "a/b/c/out/secret", unix.O_RDONLY, 0},
		{"symlink out of the root", "out/secret", unix.O_RDONLY, 0},
		{"dot-dot", "a/../plain", unix.O_RDONLY, 0},
		{"leading dot-dot", "../x", unix.O_RDONLY, 0},
		{"only dot-dot", "..", unix.O_RDONLY | unix.O_DIRECTORY, 0},
		{"absolute", filepath.Join(dir, "plain"), unix.O_RDONLY, 0},
		{"root slash", "/", unix.O_RDONLY, 0},
		{"empty", "", unix.O_RDONLY, 0},
		{"NUL", "pl\x00ain", unix.O_RDONLY, 0},
		{"double slash", "a//b", unix.O_RDONLY | unix.O_DIRECTORY, 0},
		{"trailing slash", "a/", unix.O_RDONLY | unix.O_DIRECTORY, 0},
		{"too long a path", long, unix.O_RDONLY, 0},
		{"too long a name", strings.Repeat("n", 300), unix.O_RDONLY, 0},
		{"create new", "a/new", unix.O_RDWR | unix.O_CREAT | unix.O_EXCL, 0o600},
		{"create existing", "plain", unix.O_RDWR | unix.O_CREAT | unix.O_EXCL, 0o600},
		{"create through a symlink", "ldir/x", unix.O_RDWR | unix.O_CREAT | unix.O_EXCL, 0o600},
		{"create over a symlink", "lfile", unix.O_RDWR | unix.O_CREAT | unix.O_EXCL, 0o600},
		{"create in a missing directory", "zz/x", unix.O_RDWR | unix.O_CREAT | unix.O_EXCL, 0o600},
		{"mode without create", "plain", unix.O_RDONLY, 0o600},
		{"mode too wide", "a/wide", unix.O_RDWR | unix.O_CREAT | unix.O_EXCL, 0o17777},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			want := outcome(t, std, tt.rel, tt.flags, tt.mode)
			if tt.name == "create new" {
				// Each resolver creates the file; compare the creations.
				require.True(t, strings.HasPrefix(want, "ok "), want)
				require.NoError(t, os.Remove(filepath.Join(dir, tt.rel)))
			}
			got := outcome(t, walk, tt.rel, tt.flags, tt.mode)
			if tt.name == "create new" {
				require.NoError(t, os.Remove(filepath.Join(dir, tt.rel)))
				want, got = inoRE.ReplaceAllString(want, "ino=N"), inoRE.ReplaceAllString(got, "ino=N")
			}
			assert.Equal(t, want, got, "the walk and openat2 must give the same answer")
		})
	}
}

var inoRE = regexp.MustCompile(`ino=\d+`)

func TestWalkCreateExclMatchesOpenat2(t *testing.T) {
	dir, _ := tree(t)
	_, walk := bothRoots(t, dir)

	f, err := walk.CreateFile("fresh", 0o640)
	require.NoError(t, err)
	st, err := f.Stat()
	require.NoError(t, err)
	assert.Equal(t, uint32(0o640), st.Perm(), "mode set on the created descriptor")
	require.NoError(t, f.Close())

	_, err = walk.CreateFile("fresh", 0o600)
	require.ErrorIs(t, err, unix.EEXIST, "O_EXCL on an existing name")
	_, err = walk.CreateFile("lfile", 0o600)
	require.ErrorIs(t, err, unix.EEXIST, "O_EXCL on a dangling or live symlink name creates nothing")
	b, err := os.ReadFile(filepath.Join(dir, "plain"))
	require.NoError(t, err)
	assert.Equal(t, "p", string(b), "a symlink target is never written")
	_, err = walk.CreateFile("ldir/x", 0o600)
	require.ErrorIs(t, err, ErrName, "a name with a slash is refused before any call")
	_, err = walk.openAtRoot("ldir/x", unix.O_RDWR|unix.O_CREAT|unix.O_EXCL, 0o600)
	require.ErrorIs(t, err, ErrEscape)
	_, statErr := os.Lstat(filepath.Join(dir, "a", "x"))
	assert.True(t, errors.Is(statErr, fs.ErrNotExist), "nothing created through a symlinked directory")
}

func TestWalkRefusesSymlinkAtEveryDepth(t *testing.T) {
	for depth := 1; depth <= 4; depth++ {
		t.Run(fmt.Sprintf("depth %d", depth), func(t *testing.T) {
			dir, outside := t.TempDir(), t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(outside, "leaf"), []byte("outside"), 0o600))
			// Build d1/d2/d3/d4/leaf, then replace the directory at depth by
			// a symlink to the outside directory.
			parts := []string{"d1", "d2", "d3", "d4"}
			require.NoError(t, os.MkdirAll(filepath.Join(append([]string{dir}, parts...)...), 0o700))
			require.NoError(t, os.WriteFile(filepath.Join(append([]string{dir}, append(parts, "leaf")...)...), []byte("inside"), 0o600))
			victim := filepath.Join(append([]string{dir}, parts[:depth]...)...)
			require.NoError(t, os.RemoveAll(victim))
			require.NoError(t, os.Symlink(outside, victim))
			_, walk := bothRoots(t, dir)
			f, err := walk.OpenFile("d1/d2/d3/d4/leaf", unix.O_RDONLY)
			if f != nil {
				_ = f.Close()
			}
			require.Error(t, err)
			assert.ErrorIs(t, err, ErrEscape)
			assert.ErrorIs(t, err, unix.ELOOP)
		})
	}
}

// TestWalkSymlinkSwapRace swaps a directory for a symbolic link to an outside
// directory while the walk runs. Whatever the interleaving, the walk must
// never hand out the outside file: it holds a descriptor for each step, so a
// swap after a step cannot redirect it.
func TestWalkSymlinkSwapRace(t *testing.T) {
	dir, outside := t.TempDir(), t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "x", "y", "z"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "x", "y", "z", "leaf"), []byte("inside"), 0o600))
	require.NoError(t, os.MkdirAll(filepath.Join(outside, "z"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(outside, "z", "leaf"), []byte("outside"), 0o600))
	_, walk := bothRoots(t, dir)

	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		y, held, link := filepath.Join(dir, "x", "y"), filepath.Join(dir, "x", "y.held"), filepath.Join(dir, "x", "y.link")
		_ = os.Symlink(outside, link)
		for {
			select {
			case <-stop:
				return
			default:
			}
			// y becomes a symlink, then the directory again.
			if os.Rename(y, held) != nil {
				return
			}
			if os.Rename(link, y) != nil {
				_ = os.Rename(held, y)
				return
			}
			if os.Rename(y, link) != nil {
				return
			}
			if os.Rename(held, y) != nil {
				return
			}
		}
	}()

	var opened, refused int
	deadline := time.Now().Add(400 * time.Millisecond)
	for time.Now().Before(deadline) {
		f, err := walk.OpenFile("x/y/z/leaf", unix.O_RDONLY)
		if err != nil {
			refused++
			continue
		}
		b, rerr := io.ReadAll(io.NewSectionReader(f, 0, 64))
		_ = f.Close()
		require.NoError(t, rerr)
		require.Equal(t, "inside", string(b), "the walk must never reach the outside tree")
		opened++
	}
	close(stop)
	wg.Wait()
	t.Logf("opened %d, refused %d", opened, refused)
}

// failingStatx returns a statx that reports another mount id on the call
// numbered at (1 is the start directory, then one per intermediate component,
// then the final one), counting calls.
func failingStatx(at int, calls *atomic.Int32) func(int, string, int, int, *unix.Statx_t) error {
	return func(dirfd int, path string, flags, mask int, st *unix.Statx_t) error {
		if err := unix.Statx(dirfd, path, flags, mask, st); err != nil {
			return err
		}
		if path == "" && int(calls.Add(1)) == at {
			st.Mnt_id++
		}
		return nil
	}
}

func TestWalkRefusesMountCrossing(t *testing.T) {
	dir, _ := tree(t)
	dfd := rootDirFD(t, dir)
	// "a/b/c/leaf" is the start (1), a, b, c (2 to 4) and the final (5).
	for at := 2; at <= 5; at++ {
		t.Run(fmt.Sprintf("statx call %d", at), func(t *testing.T) {
			var calls atomic.Int32
			sys := realSyscalls()
			sys.statx = failingStatx(at, &calls)
			before := openFDs(t)
			fd, err := walkOpen(sys, dfd, "a/b/c/leaf", unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0, walkOpts{xdev: true})
			closeIf(fd, err)
			require.ErrorIs(t, err, unix.EXDEV)
			assert.Equal(t, before, openFDs(t), "no descriptor leaked on the refusal")
		})
	}
	t.Run("through a Root", func(t *testing.T) {
		withWalk(t)
		var calls atomic.Int32
		sys := realSyscalls()
		sys.statx = failingStatx(3, &calls)
		r, err := openRoot(dir, Options{}, sys)
		require.NoError(t, err)
		defer func() { _ = r.Close() }()
		calls.Store(0)
		f, err := r.OpenFile("a/b/c/leaf", unix.O_RDONLY)
		if f != nil {
			_ = f.Close()
		}
		require.ErrorIs(t, err, ErrEscape)
		assert.ErrorIs(t, err, unix.EXDEV)
	})
	t.Run("the strict path crosses mounts", func(t *testing.T) {
		withWalk(t)
		var calls atomic.Int32
		sys := realSyscalls()
		sys.statx = failingStatx(1, &calls)
		fd, err := openStrict(dir, sys)
		closeIf(fd, err)
		require.NoError(t, err, "RESOLVE_NO_XDEV is not part of the strict path resolution")
	})
}

func TestWalkRefusesExclusiveCreateOverMountPoint(t *testing.T) {
	dir, _ := tree(t)
	dfd := rootDirFD(t, dir)
	sys := realSyscalls()
	// The name resolves (mounts followed) to another mount's file.
	sys.statx = func(d int, path string, flags, mask int, st *unix.Statx_t) error {
		if err := unix.Statx(d, path, flags, mask, st); err != nil {
			return err
		}
		if path == "plain" {
			st.Mnt_id++
		}
		return nil
	}
	before := openFDs(t)
	fd, err := walkOpen(sys, dfd, "plain", unix.O_RDWR|unix.O_CREAT|unix.O_EXCL|unix.O_CLOEXEC, 0o600, walkOpts{xdev: true})
	closeIf(fd, err)
	require.ErrorIs(t, err, unix.EXDEV, "openat2 refuses the crossing before it looks at O_EXCL")
	assert.Equal(t, before, openFDs(t))

	fd, err = walkOpen(realSyscalls(), dfd, "plain", unix.O_RDWR|unix.O_CREAT|unix.O_EXCL|unix.O_CLOEXEC, 0o600, walkOpts{xdev: true})
	closeIf(fd, err)
	require.ErrorIs(t, err, unix.EEXIST, "on one mount it is an ordinary EEXIST")
}

func TestWalkNeedsMountIDs(t *testing.T) {
	dir, _ := tree(t)
	dfd := rootDirFD(t, dir)
	noID := func(d int, path string, flags, mask int, st *unix.Statx_t) error {
		if err := unix.Statx(d, path, flags, mask, st); err != nil {
			return err
		}
		st.Mask &^= unix.STATX_MNT_ID
		st.Mnt_id = 0
		return nil
	}
	for _, rel := range []string{"plain", "a/b/c/leaf"} {
		sys := realSyscalls()
		sys.statx = noID
		before := openFDs(t)
		fd, err := walkOpen(sys, dfd, rel, unix.O_RDONLY|unix.O_CLOEXEC, 0, walkOpts{xdev: true})
		closeIf(fd, err)
		require.ErrorIs(t, err, ErrNoOpenat2, rel)
		require.ErrorIs(t, err, ErrUnsupported, rel)
		assert.Equal(t, before, openFDs(t))
	}
	// The strict path needs no mount id.
	sys := realSyscalls()
	sys.statx = noID
	fd, err := walkOpen(sys, dfd, "a/b", unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0, walkOpts{strict: true})
	closeIf(fd, err)
	require.NoError(t, err)

	// A filtered statx (ENOSYS) cannot be walked either.
	sys = realSyscalls()
	sys.statx = func(int, string, int, int, *unix.Statx_t) error { return unix.ENOSYS }
	fd, err = walkOpen(sys, dfd, "a/b", unix.O_RDONLY|unix.O_CLOEXEC, 0, walkOpts{xdev: true})
	closeIf(fd, err)
	require.ErrorIs(t, err, ErrNoOpenat2)
}

func TestWalkLeaksNoDescriptor(t *testing.T) {
	dir, _ := tree(t)
	dfd := rootDirFD(t, dir)
	sys := realSyscalls()
	var calls atomic.Int32
	crossAt3 := realSyscalls()
	crossAt3.statx = failingStatx(3, &calls)
	crossFinal := realSyscalls()
	var finalCalls atomic.Int32
	crossFinal.statx = failingStatx(5, &finalCalls)
	tests := []struct {
		name  string
		sys   syscalls
		rel   string
		flags int
		mode  uint32
		ok    bool
	}{
		{"success depth 4", sys, "a/b/c/leaf", unix.O_RDONLY, 0, true},
		{"success depth 1", sys, "plain", unix.O_RDONLY, 0, true},
		{"symlink at depth 2", sys, "a/up/x", unix.O_RDONLY, 0, false},
		{"symlink at depth 3", sys, "a/b/lc/leaf", unix.O_RDONLY, 0, false},
		{"missing at depth 3", sys, "a/b/zz/leaf", unix.O_RDONLY, 0, false},
		{"file in the middle", sys, "a/b/c/leaf/x", unix.O_RDONLY, 0, false},
		{"missing final", sys, "a/b/c/none", unix.O_RDONLY, 0, false},
		{"exclusive create exists", sys, "a/b/c/leaf", unix.O_RDWR | unix.O_CREAT | unix.O_EXCL, 0o600, false},
		{"mount at step 3", crossAt3, "a/b/c/leaf", unix.O_RDONLY, 0, false},
		{"mount at the final", crossFinal, "a/b/c/leaf", unix.O_RDONLY, 0, false},
		{"bad mode", sys, "a/b/c/leaf", unix.O_RDONLY, 0o600, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			calls.Store(0)
			finalCalls.Store(0)
			before := openFDs(t)
			for i := 0; i < 20; i++ {
				calls.Store(0)
				finalCalls.Store(0)
				fd, err := walkOpen(tt.sys, dfd, tt.rel, tt.flags|unix.O_CLOEXEC, tt.mode, walkOpts{xdev: true})
				require.Equal(t, tt.ok, err == nil, "%v", err)
				closeIf(fd, err)
			}
			assert.Equal(t, before, openFDs(t), "the walk must close every descriptor it opened, on every path")
		})
	}
}

// TestWalkUsedOnlyForENOSYS: an error from openat2 other than ENOSYS is the
// answer, never a reason to walk.
func TestWalkUsedOnlyForENOSYS(t *testing.T) {
	withOpenat2(t)
	for _, e := range []unix.Errno{unix.EPERM, unix.EINVAL, unix.E2BIG, unix.EACCES, unix.ENOENT, unix.EXDEV, unix.ELOOP} {
		t.Run(e.Error(), func(t *testing.T) {
			dir, _ := tree(t)
			r, err := OpenRoot(dir, Options{})
			require.NoError(t, err)
			defer func() { _ = r.Close() }()
			var calls atomic.Int32
			r.sys.openat2 = func(int, string, *unix.OpenHow) (int, error) { calls.Add(1); return -1, e }
			_, err = r.CreateFile("g", 0o600)
			require.ErrorIs(t, err, e)
			require.NotErrorIs(t, err, ErrNoOpenat2)
			f, err := r.OpenFile("plain", unix.O_RDONLY)
			if f != nil {
				_ = f.Close()
			}
			require.ErrorIs(t, err, e)
			assert.False(t, r.res.walking.Load(), "the walk is not selected")
			assert.EqualValues(t, 2, calls.Load())
			_, statErr := os.Stat(filepath.Join(dir, "g"))
			assert.True(t, errors.Is(statErr, fs.ErrNotExist), "nothing was created by a walk")
		})
	}
}

// TestENOSYSSelectsTheWalk: the kernel call answers ENOSYS once; every later
// lookup of the root, and the root's own probe, are resolved by the walk with
// the same results.
func TestENOSYSSelectsTheWalk(t *testing.T) {
	withOpenat2(t)
	enosys := func(calls *atomic.Int32) func(int, string, *unix.OpenHow) (int, error) {
		return func(int, string, *unix.OpenHow) (int, error) { calls.Add(1); return -1, unix.ENOSYS }
	}

	t.Run("at open", func(t *testing.T) {
		dir, _ := tree(t)
		var calls atomic.Int32
		rec := &recorder{}
		sys := realSyscalls()
		sys.openat2 = enosys(&calls)
		r, err := openRoot(dir, Options{Trace: rec.add}, sys)
		require.NoError(t, err)
		defer func() { _ = r.Close() }()
		assert.EqualValues(t, 1, calls.Load(), "probed once")
		assert.True(t, r.res.walking.Load())
		f, err := r.OpenFile("a/b/c/leaf", unix.O_RDONLY)
		require.NoError(t, err)
		b, err := io.ReadAll(io.NewSectionReader(f, 0, 64))
		require.NoError(t, err)
		require.NoError(t, f.Close())
		assert.Equal(t, "inside", string(b))
		assert.EqualValues(t, 1, calls.Load(), "openat2 is not tried again")
		for _, op := range rec.ops() {
			assert.Equal(t, "openat2", op, "the walk traces as the lookup it replaces")
		}
	})

	t.Run("later", func(t *testing.T) {
		r, _, dir := newRoot(t)
		var calls atomic.Int32
		r.sys.openat2 = enosys(&calls)
		f, err := r.CreateFile("g", 0o600)
		require.NoError(t, err)
		require.NoError(t, f.Close())
		_, err = os.Stat(filepath.Join(dir, "g"))
		require.NoError(t, err)
		_, err = r.CreateFile("g", 0o600)
		require.ErrorIs(t, err, unix.EEXIST)
		_, err = r.OpenFile("../g", unix.O_RDONLY)
		require.ErrorIs(t, err, ErrEscape)
		assert.EqualValues(t, 1, calls.Load())
	})

	t.Run("the strict path", func(t *testing.T) {
		dir, _ := tree(t)
		var calls atomic.Int32
		sys := realSyscalls()
		sys.openat2 = enosys(&calls)
		r, err := openRoot(filepath.Join(dir, "a", "b"), Options{StrictPath: true}, sys)
		require.NoError(t, err)
		require.NoError(t, r.Close())
		_, err = openRoot(filepath.Join(dir, "ldir", "b"), Options{StrictPath: true}, sys)
		require.ErrorIs(t, err, ErrEscape, "a symlinked component is refused by the walk")
		_, err = openRoot(filepath.Join(dir, "ldir"), Options{StrictPath: true}, sys)
		require.ErrorIs(t, err, ErrEscape, "a symlinked final component is refused by the walk")
		require.ErrorIs(t, err, unix.ELOOP)
		_, err = openRoot(filepath.Join(dir, "out"), Options{StrictPath: true}, sys)
		require.ErrorIs(t, err, ErrEscape)
	})
}

func TestWalkStrictPathMatchesOpenat2(t *testing.T) {
	dir, _ := tree(t)
	paths := []string{
		filepath.Join(dir, "a", "b"), filepath.Join(dir, "ldir", "b"), filepath.Join(dir, "ldir"),
		filepath.Join(dir, "lfile"), filepath.Join(dir, "plain"), filepath.Join(dir, "missing"),
		filepath.Join(dir, "a", "up"), "/", "/proc",
	}
	run := func(walk bool) []string {
		if walk {
			withWalk(t)
		} else {
			withOpenat2(t)
		}
		var out []string
		for _, p := range paths {
			fd, err := openStrict(p, realSyscalls())
			closeIf(fd, err)
			out = append(out, fmt.Sprintf("%v escape=%t", err, errors.Is(err, ErrEscape)))
		}
		return out
	}
	assert.Equal(t, run(false), run(true))
}

// TestRelativeEmptyComponentRefused: a double or trailing slash is refused
// lexically, the same on both resolvers.
func TestRelativeEmptyComponentRefused(t *testing.T) {
	dir, _ := tree(t)
	std, walk := bothRoots(t, dir)
	for _, r := range []*Root{std, walk} {
		for _, rel := range []string{"a//b", "a/", "a/b//", "a//"} {
			_, err := r.openAtRoot(rel, unix.O_RDONLY|unix.O_DIRECTORY, 0)
			require.ErrorIs(t, err, ErrEscape, "%q", rel)
		}
	}
}

// TestWalkNeverIssuesAKernelRefusableCall: with a kernel that has no openat2,
// the walk never calls it again and the sentinels are those of the openat2
// path.
func TestWalkSentinelsMatch(t *testing.T) {
	dir, _ := tree(t)
	std, walk := bothRoots(t, dir)
	for _, rel := range []string{"lfile", "ldir/b", "a/up/x", "../x", "/abs", "", "a//b"} {
		_, e1 := std.openAtRoot(rel, unix.O_RDONLY, 0)
		_, e2 := walk.openAtRoot(rel, unix.O_RDONLY, 0)
		require.Error(t, e1, rel)
		require.Error(t, e2, rel)
		assert.Equal(t, errors.Is(e1, ErrEscape), errors.Is(e2, ErrEscape), rel)
		assert.Equal(t, errors.Is(e1, unix.ELOOP), errors.Is(e2, unix.ELOOP), rel)
		assert.Equal(t, e1.Error(), e2.Error(), rel)
	}
	_, e1 := std.OpenFile("lfile", unix.O_RDONLY)
	_, e2 := walk.OpenFile("lfile", unix.O_RDONLY)
	assert.Equal(t, e1.Error(), e2.Error())
}
