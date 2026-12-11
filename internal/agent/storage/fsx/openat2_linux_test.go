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
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func filteredKernel(int, string, *unix.OpenHow) (int, error) { return -1, unix.ENOSYS }

// TestNewOpenat2MatchesTheKernel: the drop-in for unix.Openat2 gives the
// kernel's own answers when the kernel works, and, with the kernel call
// answering ENOSYS, the same answers (the same unwrapped errnos) from the
// walk, for the resolve sets and flags of the helpers' call sites.
func TestNewOpenat2MatchesTheKernel(t *testing.T) {
	withOpenat2(t)
	dir, _ := tree(t)
	dfd := rootDirFD(t, dir)
	std := NewOpenat2(unix.Openat2)
	walk := NewOpenat2(filteredKernel)

	strictResolve := uint64(unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_MAGICLINKS)
	hows := []struct {
		name    string
		flags   int
		resolve uint64
	}{
		{"pool path", unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC, strictResolve},
		{"target", unix.O_PATH | unix.O_NOFOLLOW | unix.O_CLOEXEC, resolveFlags},
		{"strict without O_NOFOLLOW", unix.O_PATH | unix.O_DIRECTORY | unix.O_CLOEXEC, strictResolve},
		{"strict O_PATH without O_NOFOLLOW", unix.O_PATH | unix.O_CLOEXEC, strictResolve},
	}
	rels := []string{
		"plain", "a", ".", "a/b/c/leaf", "a/b/c", "lfile", "ldir", "ldir/b", "a/up/x", "a/b/lc/leaf", "out/secret",
		"missing", "plain/x", "a/b/zz/leaf", "/etc", "../x", "a/../plain", "", "pl\x00ain",
	}
	describe := func(fd int, err error) string {
		if err != nil {
			return "err: " + err.Error()
		}
		defer func() { _ = unix.Close(fd) }()
		var st unix.Stat_t
		if e := unix.Fstat(fd, &st); e != nil {
			return "fstat: " + e.Error()
		}
		return fmt.Sprintf("ok ino=%d type=%o", st.Ino, st.Mode&unix.S_IFMT)
	}
	for _, h := range hows {
		for _, rel := range rels {
			t.Run(h.name+"/"+rel, func(t *testing.T) {
				how := unix.OpenHow{Flags: uint64(h.flags), Resolve: h.resolve}
				kfd, kerr := unix.Openat2(dfd, rel, &how)
				want := describe(kfd, kerr)
				sfd, serr := std(dfd, rel, &how)
				assert.Equal(t, want, describe(sfd, serr), "with the kernel working, the function is the kernel call")
				before := openFDs(t)
				wfd, werr := walk(dfd, rel, &how)
				got := describe(wfd, werr)
				assert.Equal(t, before, openFDs(t))
				if rel == "a/../plain" || (h.resolve == strictResolve && (rel == "/etc" || rel == "../x")) {
					// Without RESOLVE_BENEATH the kernel follows a dot-dot
					// that stays inside, and an absolute path or a dot-dot that leaves; the walk refuses them, which is
					// stricter and never looser.
					assert.True(t, strings.HasPrefix(got, "err: "), got)
					return
				}
				assert.Equal(t, want, got, "the walk and the kernel must give the same answer")
			})
		}
	}
}

func TestNewOpenat2OnlyENOSYSSelectsTheWalk(t *testing.T) {
	withOpenat2(t)
	dir, _ := tree(t)
	dfd := rootDirFD(t, dir)
	for _, e := range []unix.Errno{unix.EPERM, unix.EINVAL, unix.E2BIG, unix.EACCES} {
		var calls atomic.Int32
		f := NewOpenat2(func(int, string, *unix.OpenHow) (int, error) { calls.Add(1); return -1, e })
		how := unix.OpenHow{Flags: unix.O_RDWR | unix.O_CREAT | unix.O_EXCL | unix.O_CLOEXEC, Mode: 0o600, Resolve: resolveFlags}
		_, err := f(dfd, "created", &how)
		require.ErrorIs(t, err, e)
		_, err = f(dfd, "created", &how)
		require.ErrorIs(t, err, e)
		assert.EqualValues(t, 2, calls.Load(), "the kernel call is tried every time")
		_, statErr := os.Lstat(filepath.Join(dir, "created"))
		assert.True(t, errors.Is(statErr, fs.ErrNotExist), "no walk created the file for %v", e)
	}
	// One ENOSYS is remembered.
	var calls atomic.Int32
	f := NewOpenat2(func(int, string, *unix.OpenHow) (int, error) { calls.Add(1); return -1, unix.ENOSYS })
	how := unix.OpenHow{Flags: unix.O_RDONLY | unix.O_NOFOLLOW | unix.O_CLOEXEC, Resolve: resolveFlags}
	for i := 0; i < 3; i++ {
		fd, err := f(dfd, "plain", &how)
		closeIf(fd, err)
		require.NoError(t, err)
	}
	assert.EqualValues(t, 1, calls.Load())
}

func TestNewOpenat2RefusesAResolveSetItCannotEnforce(t *testing.T) {
	withOpenat2(t)
	dir, _ := tree(t)
	dfd := rootDirFD(t, dir)
	f := NewOpenat2(filteredKernel)
	for name, resolve := range map[string]uint64{
		"none":         0,
		"beneath only": unix.RESOLVE_BENEATH,
		"in root":      unix.RESOLVE_IN_ROOT | unix.RESOLVE_NO_SYMLINKS,
		"cached":       0x20 | unix.RESOLVE_NO_SYMLINKS, // RESOLVE_CACHED,
		"no xdev only": unix.RESOLVE_NO_XDEV,
	} {
		t.Run(name, func(t *testing.T) {
			before := openFDs(t)
			how := unix.OpenHow{Flags: unix.O_RDONLY | unix.O_NOFOLLOW | unix.O_CLOEXEC, Resolve: resolve}
			fd, err := f(dfd, "plain", &how)
			closeIf(fd, err)
			require.ErrorIs(t, err, ErrNoOpenat2)
			require.ErrorIs(t, err, unix.ENOSYS, "a helper maps it as an unsupported host")
			assert.Equal(t, before, openFDs(t))
		})
	}
}
