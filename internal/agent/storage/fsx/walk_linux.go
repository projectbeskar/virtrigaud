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
	"strings"
	"sync/atomic"

	"golang.org/x/sys/unix"

	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
)

// forceWalk makes every resolver start in the component walk instead of
// trying openat2. Only tests set it.
var forceWalk atomic.Bool

// ForceWalk makes every Root opened afterwards, and every NewOpenat2
// function made afterwards, resolve with the component walk from the start
// instead of trying openat2 first, and returns the previous setting. It is
// for tests of packages that use fsx, which run their suites a second time
// with the resolver the packaged unit gets from its seccomp filter. The walk
// enforces the same refusals as openat2, so forcing it weakens nothing.
func ForceWalk(on bool) (previous bool) { return forceWalk.Swap(on) }

// resolver opens a relative path under a directory descriptor: with openat2
// while the kernel call works, and with the equivalent component walk once
// openat2 has answered ENOSYS. ENOSYS is what a seccomp filter such as
// systemd's RestrictSUIDSGID answers to every openat2 (the filter cannot read
// the mode inside the how struct), so the kernel call cannot be reached at
// all and the walk is not a degraded mode: it enforces the same refusals. No
// other error from openat2 (EPERM, EINVAL, E2BIG, ...) selects the walk.
//
// The answer is remembered for the life of the resolver: a seccomp filter
// does not change.
type resolver struct {
	walking atomic.Bool
}

// newResolver returns a resolver that has not yet probed openat2.
func newResolver() *resolver {
	rv := &resolver{}
	rv.walking.Store(forceWalk.Load())
	return rv
}

// walkOpts select the restrictions a walk enforces besides the ones every
// walk enforces (no symbolic link at any component, nothing above the start
// directory).
type walkOpts struct {
	// xdev refuses a component on another mount than the start directory
	// (RESOLVE_NO_XDEV).
	xdev bool
	// strict refuses a symbolic link as the final component with ELOOP even
	// when the flags say O_DIRECTORY (RESOLVE_NO_SYMLINKS without
	// O_NOFOLLOW, as the strict root path is resolved).
	strict bool
	// hook, when non-nil, is called at the points of the walk where a
	// concurrent change can matter: ("step", i) once intermediate component i
	// is open and checked, ("final", 0) just before the final component is
	// opened (after the containment check of a create), and ("opened", 0)
	// right after it is. Only tests set it.
	hook func(stage string, i int)
}

// at calls the test hook, if any.
func (o walkOpts) at(stage string, i int) {
	if o.hook != nil {
		o.hook(stage, i)
	}
}

// climbSlack is how many ascents beyond the number of path components the
// containment check allows before it counts the directory as outside.
const climbSlack = 4

// open resolves rel under dirfd with openat2 (flags and mode are those of the
// final component, resolve is the restriction set), or, once openat2 has
// answered ENOSYS, with walk, which the caller builds to enforce the same
// restrictions.
func (rv *resolver) open(sys syscalls, dirfd int, rel string, flags int, mode uint32, resolve uint64, walk func() (int, error)) (int, error) {
	if !rv.walking.Load() {
		how := unix.OpenHow{Flags: uint64(flags), Mode: uint64(mode), Resolve: resolve}
		fd, err := retryInt(func() (int, error) { return sys.openat2(dirfd, rel, &how) })
		if err == nil {
			return fd, nil
		}
		if !errors.Is(err, unix.ENOSYS) && !guard.Off(guard.FsxWalkOnlyENOSYS) {
			return -1, err
		}
		rv.walking.Store(true)
	}
	return walk()
}

// Openat2Func is the signature of unix.Openat2.
type Openat2Func = func(dirfd int, path string, how *unix.OpenHow) (int, error)

// walkResolveMask are the openat2 resolve flags the walk enforces:
// RESOLVE_BENEATH always (it never leaves the start directory), the symbolic
// link and magic link refusals always, and RESOLVE_NO_XDEV when asked.
const walkResolveMask = unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_MAGICLINKS | unix.RESOLVE_NO_XDEV

// NewOpenat2 returns a drop-in for unix.Openat2 (kernel is the real call,
// unix.Openat2) for code outside this package that resolves paths with
// openat2 and must keep working when a seccomp filter answers ENOSYS to it
// (systemd's RestrictSUIDSGID does).
//
// While kernel works, the returned function is kernel: same arguments, same
// results, no lexical check, nothing added. After kernel has answered ENOSYS
// (and only then; no other error selects the walk) it resolves with the
// component walk this package uses for its own roots, and remembers that. The
// walk enforces RESOLVE_NO_SYMLINKS (required in how.Resolve; it is the only
// one of the two symbolic link flags the walk checks for: it opens every
// component with O_NOFOLLOW, so a magic link is refused whether or not the
// caller also set RESOLVE_NO_MAGICLINKS, and a caller that did not set it
// gets that refusal too), RESOLVE_NO_XDEV when how.Resolve has it, and always
// stays beneath dirfd, which it verifies after the walk like openat2's own
// final check (see walkOpen): it refuses absolute paths, dot-dot, empty components and
// NUL bytes before any system call, which is at least as strict as a resolve
// set without RESOLVE_BENEATH for the clean relative paths such callers
// pass. The errors are the errnos openat2 returns (ELOOP, EXDEV, ENOTDIR,
// ENOENT, EEXIST, EINVAL for a bad mode), unwrapped, so callers that match
// them keep matching. A resolve set the walk cannot enforce (IN_ROOT,
// CACHED, or no NO_SYMLINKS), a kernel that reports no mount ids when
// NO_XDEV is asked for, or a filtered statx, gives an error wrapping both
// ErrNoOpenat2 and ENOSYS: the path is refused, never resolved with fewer
// restrictions.
func NewOpenat2(kernel Openat2Func) Openat2Func {
	sys := realSyscalls()
	sys.openat2 = kernel
	rv := newResolver()
	return func(dirfd int, path string, how *unix.OpenHow) (int, error) {
		return rv.open(sys, dirfd, path, int(how.Flags), uint32(how.Mode), how.Resolve, func() (int, error) { //nolint:gosec // flags and mode are the caller's openat2 arguments
			return walkHow(sys, dirfd, path, how)
		})
	}
}

// walkHow is the walk for the arguments of an openat2 call.
func walkHow(sys syscalls, dirfd int, path string, how *unix.OpenHow) (int, error) {
	if (how.Resolve&^walkResolveMask != 0 || how.Resolve&unix.RESOLVE_NO_SYMLINKS == 0) && !guard.Off(guard.FsxOpenat2ResolveSupported) {
		return -1, fmt.Errorf("%w: resolve flags %#x cannot be enforced by the walk: %w", ErrNoOpenat2, how.Resolve, unix.ENOSYS)
	}
	if err := checkRel(path); err != nil {
		switch {
		case strings.IndexByte(path, 0) >= 0:
			return -1, unix.EINVAL
		case path == "":
			return -1, unix.ENOENT
		}
		return -1, unix.EXDEV
	}
	return walkOpen(sys, dirfd, path, int(how.Flags), uint32(how.Mode), walkOpts{ //nolint:gosec // the caller's openat2 arguments
		xdev:   how.Resolve&unix.RESOLVE_NO_XDEV != 0,
		strict: how.Flags&unix.O_NOFOLLOW == 0,
	})
}

// walkOpen is the component walk: the equivalent of
// openat2(dirfd, rel, flags|O_NOFOLLOW, mode, BENEATH|NO_SYMLINKS|
// NO_MAGICLINKS[|NO_XDEV]) built from openat and statx.
//
// rel must have passed checkRel (or be a clean absolute path with its
// leading slash removed, for the strict root path): it has no empty,
// dot-dot or NUL-containing component, so nothing here can leave dirfd. The
// refusals are lexical before the first system call.
//
// Every intermediate component is opened with O_PATH|O_DIRECTORY|O_NOFOLLOW
// and checked with statx on the new descriptor: a symbolic link gives ELOOP,
// another type ENOTDIR, a mount other than the start directory's (xdev) EXDEV.
// The final component is opened with the caller's flags plus O_NOFOLLOW, so
// O_CREAT and O_EXCL act exactly as in openat2, and then checked for the
// mount. The errors are the errnos openat2 returns; the caller wraps them.
// Every descriptor opened here is closed on every path except the one
// returned.
func walkOpen(sys syscalls, dirfd int, rel string, flags int, mode uint32, o walkOpts) (int, error) {
	// What openat2 refuses in its how struct before it looks at the path.
	if !guard.Off(guard.FsxWalkModeChecked) &&
		(mode&^0o7777 != 0 || (mode != 0 && flags&(unix.O_CREAT|unix.O_TMPFILE) == 0)) {
		return -1, unix.EINVAL
	}
	if len(rel) >= unix.PathMax {
		return -1, unix.ENAMETOOLONG
	}
	var want uint64
	if o.xdev {
		id, idErr := mountID(sys, dirfd)
		if idErr != nil {
			return -1, idErr
		}
		want = id
	}
	comps := strings.Split(rel, "/")
	last := len(comps) - 1
	cur := dirfd
	// release closes the current directory descriptor unless it is the
	// caller's.
	release := func() {
		if cur != dirfd {
			_ = unix.Close(cur)
		}
	}
	fail := func(err error) (int, error) {
		if !guard.Off(guard.FsxWalkCloseOnError) {
			release()
		}
		return -1, err
	}

	for i, c := range comps[:last] {
		nfd, err := retryInt(func() (int, error) {
			return unix.Openat(cur, c, unix.O_PATH|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		})
		if err != nil {
			if errors.Is(err, unix.ENOTDIR) && !guard.Off(guard.FsxWalkSymlinkRefused) && isSymlink(sys, cur, c) {
				err = unix.ELOOP
			}
			return fail(err)
		}
		if stepErr := checkStep(sys, nfd, want, o.xdev); stepErr != nil {
			if !guard.Off(guard.FsxWalkCloseOnError) {
				_ = unix.Close(nfd)
			}
			return fail(stepErr)
		}
		if !guard.Off(guard.FsxWalkCloseIntermediate) {
			release()
		}
		cur = nfd
		o.at("step", i)
	}

	name := comps[last]
	create := flags&(unix.O_CREAT|unix.O_TMPFILE) != 0
	checked := cur != dirfd
	if checked && create && !guard.Off(guard.FsxWalkContainedBeforeCreate) {
		// Nothing is created in a directory that has been moved out of the
		// start directory since the walk entered it.
		if cerr := checkContained(sys, dirfd, cur, len(comps)); cerr != nil {
			return fail(cerr)
		}
	}
	o.at("final", 0)
	fflags := flags | unix.O_CLOEXEC
	if !guard.Off(guard.FsxWalkNoFollowFinal) {
		fflags |= unix.O_NOFOLLOW
	}
	fd, err := retryInt(func() (int, error) { return unix.Openat(cur, name, fflags, mode) })
	if err != nil {
		switch {
		case o.strict && errors.Is(err, unix.ENOTDIR) && flags&unix.O_DIRECTORY != 0 &&
			!guard.Off(guard.FsxWalkStrictFinalSymlink) && isSymlink(sys, cur, name):
			err = unix.ELOOP
		case o.xdev && errors.Is(err, unix.EEXIST) && flags&unix.O_CREAT != 0 &&
			!guard.Off(guard.FsxWalkXdevExisting) && coveredByOtherMount(sys, cur, name, want):
			// The name exists as a mount point: openat2 refuses the crossing
			// before it looks at O_EXCL.
			err = unix.EXDEV
		}
		return fail(err)
	}
	o.at("opened", 0)
	if o.strict && flags&unix.O_PATH != 0 && !guard.Off(guard.FsxWalkStrictFinalSymlink) {
		// An O_PATH open of a symbolic link succeeds; openat2 with
		// RESOLVE_NO_SYMLINKS and no O_NOFOLLOW refuses it. A descriptor
		// whose type cannot be read is refused too, never assumed not to be
		// a link.
		link, linkErr := fdIsSymlink(sys, fd)
		if linkErr != nil && guard.Off(guard.FsxWalkStrictStatxFailClosed) {
			linkErr = nil
		}
		if link || linkErr != nil {
			if !guard.Off(guard.FsxWalkCloseOnError) {
				_ = unix.Close(fd)
			}
			if linkErr != nil {
				return fail(linkErr)
			}
			return fail(unix.ELOOP)
		}
	}
	if o.xdev && !guard.Off(guard.FsxWalkXdevFinal) {
		id, idErr := mountID(sys, fd)
		if idErr == nil && id != want {
			idErr = unix.EXDEV
		}
		if idErr != nil {
			if !guard.Off(guard.FsxWalkCloseOnError) {
				_ = unix.Close(fd)
			}
			return fail(idErr)
		}
	}
	if checked && !guard.Off(guard.FsxWalkContained) {
		// The final check of openat2's RESOLVE_BENEATH (path_is_under): the
		// directory the final component was opened in is still beneath the
		// start directory.
		if cerr := checkContained(sys, dirfd, cur, len(comps)); cerr != nil {
			_ = unix.Close(fd)
			if flags&unix.O_CREAT != 0 && flags&unix.O_EXCL != 0 && !guard.Off(guard.FsxWalkUnlinkEscapedCreate) {
				// The exclusive create made this entry, so it is ours to
				// take back.
				_ = sys.unlinkat(cur, name, 0)
			}
			return fail(cerr)
		}
	}
	if !guard.Off(guard.FsxWalkCloseIntermediate) {
		release()
	}
	return fd, nil
}

// dirID is the identity of a directory: its device and inode.
type dirID struct{ dev, ino uint64 }

// idOf returns the identity of the directory descriptor fd.
func idOf(sys syscalls, fd int) (dirID, error) {
	var st unix.Statx_t
	if err := sys.statx(fd, ".", unix.AT_SYMLINK_NOFOLLOW|unix.AT_NO_AUTOMOUNT, unix.STATX_INO, &st); err != nil {
		return dirID{}, walkStatxError(err)
	}
	if st.Mask&unix.STATX_INO == 0 {
		return dirID{}, fmt.Errorf("%w: the walk needs the inode number from statx: %w", ErrNoOpenat2, unix.ENOSYS)
	}
	return dirID{dev: unix.Mkdev(st.Dev_major, st.Dev_minor), ino: st.Ino}, nil
}

// checkContained returns EXDEV unless the directory descriptor dir is the
// start directory root or beneath it. It climbs from dir with
// openat(fd, "..", O_PATH|O_DIRECTORY|O_NOFOLLOW), comparing (device, inode)
// with root's at each step. It stops with success at root, and with EXDEV at
// a directory that is its own parent (the top of its filesystem: the walk
// left root) or after comps+climbSlack ascents (a directory that cannot
// reach root in that many steps is not beneath it at a depth the path can
// have). A failure to climb or to identify a directory is an error, never
// success.
//
// The check is a snapshot: a rename completing after it returns is not seen.
// That is the window openat2's own final check (path_is_under) has too, once
// the walk it follows has finished.
func checkContained(sys syscalls, root, dir, comps int) error {
	want, err := idOf(sys, root)
	if err != nil {
		return err
	}
	limit := comps + climbSlack
	cur := dir
	defer func() {
		if cur != dir {
			_ = unix.Close(cur)
		}
	}()
	for i := 0; ; i++ {
		id, idErr := idOf(sys, cur)
		if idErr != nil {
			return idErr
		}
		if id == want {
			return nil
		}
		if i >= limit && !guard.Off(guard.FsxWalkClimbBounded) {
			return unix.EXDEV
		}
		up, upErr := retryInt(func() (int, error) {
			return unix.Openat(cur, "..", unix.O_PATH|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		})
		if upErr != nil {
			return fmt.Errorf("climb to the start directory: %w", upErr)
		}
		upID, upIDErr := idOf(sys, up)
		if upIDErr != nil {
			_ = unix.Close(up)
			return upIDErr
		}
		if upID == id {
			_ = unix.Close(up)
			return unix.EXDEV
		}
		if cur != dir {
			_ = unix.Close(cur)
		}
		cur = up
	}
}

// checkStep checks the descriptor of an intermediate component: a directory,
// not a symbolic link, and (xdev) on the mount of the start directory.
func checkStep(sys syscalls, fd int, want uint64, xdev bool) error {
	var st unix.Statx_t
	if err := sys.statx(fd, "", unix.AT_EMPTY_PATH, unix.STATX_TYPE|unix.STATX_MNT_ID, &st); err != nil {
		return walkStatxError(err)
	}
	if st.Mask&unix.STATX_TYPE == 0 {
		return fmt.Errorf("%w: the walk needs the file type from statx: %w", ErrNoOpenat2, unix.ENOSYS)
	}
	switch st.Mode & unix.S_IFMT {
	case unix.S_IFDIR:
	case unix.S_IFLNK:
		if !guard.Off(guard.FsxWalkSymlinkRefused) {
			return unix.ELOOP
		}
	default:
		return unix.ENOTDIR
	}
	if xdev && !guard.Off(guard.FsxWalkXdevStep) {
		if st.Mask&unix.STATX_MNT_ID == 0 && !guard.Off(guard.FsxWalkMountIDRequired) {
			return fmt.Errorf("%w: the kernel does not report mount ids: %w", ErrNoOpenat2, unix.ENOSYS)
		}
		if st.Mnt_id != want {
			return unix.EXDEV
		}
	}
	return nil
}

// mountID returns the mount id of the descriptor's mount. A kernel that does
// not report mount ids (before 5.8) cannot enforce the mount rule, so the
// walk is refused with ErrNoOpenat2 rather than run without it.
func mountID(sys syscalls, fd int) (uint64, error) {
	var st unix.Statx_t
	if err := sys.statx(fd, "", unix.AT_EMPTY_PATH, unix.STATX_MNT_ID, &st); err != nil {
		return 0, walkStatxError(err)
	}
	if st.Mask&unix.STATX_MNT_ID == 0 && !guard.Off(guard.FsxWalkMountIDRequired) {
		return 0, fmt.Errorf("%w: the kernel does not report mount ids: %w", ErrNoOpenat2, unix.ENOSYS)
	}
	return st.Mnt_id, nil
}

// coveredByOtherMount reports whether name under dirfd resolves, mounts
// followed, to a mount other than want.
func coveredByOtherMount(sys syscalls, dirfd int, name string, want uint64) bool {
	var st unix.Statx_t
	if err := sys.statx(dirfd, name, unix.AT_SYMLINK_NOFOLLOW|unix.AT_NO_AUTOMOUNT, unix.STATX_MNT_ID, &st); err != nil {
		return false
	}
	return st.Mask&unix.STATX_MNT_ID != 0 && st.Mnt_id != want
}

// fdIsSymlink reports whether the descriptor is a symbolic link (an O_PATH
// descriptor of one). When its type cannot be read it returns an error, never
// false: the caller refuses.
func fdIsSymlink(sys syscalls, fd int) (bool, error) {
	var st unix.Statx_t
	if err := sys.statx(fd, "", unix.AT_EMPTY_PATH, unix.STATX_TYPE, &st); err != nil {
		return false, walkStatxError(err)
	}
	if st.Mask&unix.STATX_TYPE == 0 {
		return false, fmt.Errorf("%w: the walk needs the file type from statx: %w", ErrNoOpenat2, unix.ENOSYS)
	}
	return st.Mode&unix.S_IFMT == unix.S_IFLNK, nil
}

// isSymlink reports whether name under dirfd is a symbolic link (not
// followed).
func isSymlink(sys syscalls, dirfd int, name string) bool {
	var st unix.Statx_t
	if err := sys.statx(dirfd, name, unix.AT_SYMLINK_NOFOLLOW|unix.AT_NO_AUTOMOUNT, unix.STATX_TYPE, &st); err != nil {
		return false
	}
	return st.Mask&unix.STATX_TYPE != 0 && st.Mode&unix.S_IFMT == unix.S_IFLNK
}

// walkStatxError maps a statx failure inside the walk: ENOSYS (the call is
// filtered too) means neither resolver can run, which is ErrNoOpenat2.
func walkStatxError(err error) error {
	if errors.Is(err, unix.ENOSYS) {
		return fmt.Errorf("%w: statx is not available: %w", ErrNoOpenat2, err)
	}
	return fmt.Errorf("statx: %w", err)
}
