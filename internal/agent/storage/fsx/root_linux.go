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
	"path/filepath"
	"strings"
	"sync"

	"golang.org/x/sys/unix"

	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
)

// resolveFlags are the openat2 resolution restrictions applied to every
// lookup. NO_SYMLINKS also covers magic links; NO_MAGICLINKS is listed
// anyway so the intent survives a future relaxation of the former.
const resolveFlags = unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_MAGICLINKS | unix.RESOLVE_NO_XDEV

// Event is one traced operation, delivered to Options.Trace. Fd-based inode
// operations carry no path; entry operations (openat2, mkdirat, renameat2,
// unlinkat) are relative to a directory fd and carry the relative name.
type Event struct {
	// Op is the operation name, for example "fchmod" or "openat2".
	Op string
	// Rel is the name relative to a directory fd, empty for fd operations.
	Rel string
}

// Options configure a Root.
type Options struct {
	// Latch is the pool's fsync-fault latch. A fresh one is used when nil.
	Latch *Latch
	// Trace, when non-nil, is called for every system call this package
	// issues on the pool, before the call.
	Trace func(Event)
	// StrictPath resolves the root's own path with openat2 from "/" with
	// RESOLVE_NO_SYMLINKS and RESOLVE_NO_MAGICLINKS: no component of the
	// path may be a symbolic link. The path must be absolute and clean.
	StrictPath bool
}

// syscalls are the system calls tests replace to inject faults.
type syscalls struct {
	openat2   func(dirfd int, path string, how *unix.OpenHow) (int, error)
	fsync     func(fd int) error
	fdatasync func(fd int) error
	ftruncate func(fd int, size int64) error
	unlinkat  func(dirfd int, path string, flags int) error
	renameat2 func(olddirfd int, oldpath string, newdirfd int, newpath string, flags uint) error
	statx     func(dirfd int, path string, flags, mask int, st *unix.Statx_t) error
	fallocate func(fd int, mode uint32, off, length int64) error
	pwrite    func(fd int, p []byte, off int64) (int, error)
	mkdirat   func(dirfd int, path string, mode uint32) error
}

func realSyscalls() syscalls {
	return syscalls{
		openat2: unix.Openat2, fsync: unix.Fsync, fdatasync: unix.Fdatasync,
		ftruncate: unix.Ftruncate, unlinkat: unix.Unlinkat, renameat2: unix.Renameat2,
		statx: unix.Statx, fallocate: unix.Fallocate, pwrite: unix.Pwrite, mkdirat: unix.Mkdirat,
	}
}

// Root is a directory (a pool root or the agent's state directory) under
// which every path is resolved with openat2 and the BENEATH, NO_SYMLINKS,
// NO_MAGICLINKS and NO_XDEV restrictions, or, when openat2 answers ENOSYS
// (a seccomp filter such as systemd's RestrictSUIDSGID), with the equivalent
// component walk (see resolver). No other resolver exists, and no other
// error from openat2 selects the walk.
type Root struct {
	mu    sync.RWMutex
	fd    int
	path  string
	latch *Latch
	trace func(Event)
	sys   syscalls
	res   *resolver

	// afterCopyChunk, when non-nil, runs after each chunk CopySparse writes
	// (a test hook that lets a source change mid-copy).
	afterCopyChunk func()
}

// OpenRoot opens path (the only path-based open of the package) as an
// O_PATH directory fd, without following a final symlink, and probes that
// paths can be resolved under it: with openat2, or with the equivalent
// component walk when openat2 answers ENOSYS. A kernel that can do neither
// (no mount ids from statx) yields ErrNoOpenat2.
func OpenRoot(path string, opts Options) (*Root, error) {
	return openRoot(path, opts, realSyscalls())
}

func openRoot(path string, opts Options, sys syscalls) (*Root, error) {
	var fd int
	var err error
	if opts.StrictPath {
		fd, err = openStrict(path, sys)
	} else {
		fd, err = retryInt(func() (int, error) {
			return unix.Open(path, unix.O_PATH|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		})
	}
	if err != nil {
		return nil, fmt.Errorf("open root %q: %w", path, err)
	}
	r := &Root{fd: fd, path: path, latch: opts.Latch, trace: opts.Trace, sys: sys, res: newResolver()}
	if r.latch == nil {
		r.latch = NewLatch(nil)
	}
	probe, err := r.openAt(fd, ".", unix.O_PATH|unix.O_DIRECTORY, 0)
	if err != nil {
		_ = unix.Close(fd)
		return nil, fmt.Errorf("probe openat2 on %q: %w", path, err)
	}
	_ = unix.Close(probe)
	return r, nil
}

// openStrict opens the absolute, clean path as an O_PATH directory with
// openat2 from "/", refusing a symbolic link (or magic link) anywhere in it.
// When openat2 answers ENOSYS the same restrictions are enforced by the
// component walk.
func openStrict(path string, sys syscalls) (int, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return -1, fmt.Errorf("%w: %q is not a clean absolute path", ErrEscape, path)
	}
	slash, err := retryInt(func() (int, error) {
		return unix.Open("/", unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	})
	if err != nil {
		return -1, err
	}
	defer func() { _ = unix.Close(slash) }()
	rel := strings.TrimPrefix(path, "/")
	if rel == "" {
		rel = "."
	}
	flags := unix.O_PATH | unix.O_DIRECTORY | unix.O_CLOEXEC
	fd, err := newResolver().open(sys, slash, rel, flags, 0, unix.RESOLVE_NO_SYMLINKS|unix.RESOLVE_NO_MAGICLINKS,
		func() (int, error) { return walkOpen(sys, slash, rel, flags, 0, walkOpts{strict: true}) })
	switch {
	case errors.Is(err, ErrNoOpenat2):
		return -1, err
	case errors.Is(err, unix.ELOOP):
		return -1, fmt.Errorf("%w: a component of %q is a symbolic link: %w", ErrEscape, path, err)
	}
	return fd, err
}

// Close closes the root fd. Handles opened from it stay valid until closed.
func (r *Root) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.fd < 0 {
		return nil
	}
	fd := r.fd
	r.fd = -1
	if err := unix.Close(fd); err != nil {
		return fmt.Errorf("close root %q: %w", r.path, err)
	}
	return nil
}

// Latch returns the pool's fsync-fault latch.
func (r *Root) Latch() *Latch { return r.latch }

// Dir opens the root directory itself as a handle that supports fsync and
// the directory operations.
func (r *Root) Dir() (*File, error) { return r.OpenDir(".") }

// OpenDir opens the directory rel (relative to the root) read-only.
func (r *Root) OpenDir(rel string) (*File, error) {
	return r.openFile(rel, unix.O_RDONLY|unix.O_DIRECTORY, 0)
}

// OpenFile opens the existing file rel with flags (O_CLOEXEC and O_NOFOLLOW
// are always added; O_CREAT is refused, use CreateFile).
func (r *Root) OpenFile(rel string, flags int) (*File, error) {
	if err := checkOpenFlags(flags); err != nil {
		return nil, err
	}
	return r.openFile(rel, flags, 0)
}

// CreateFile creates the new regular file name under the root directory,
// exclusively, then sets its base mode with fchmod on the same fd. It is
// step 1 and 2 of the model-A order; the ACL, if any, comes next and fchmod
// is never allowed again.
func (r *Root) CreateFile(name string, mode uint32) (*File, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.fd < 0 {
		return nil, ErrClosed
	}
	return r.createFile(r.fd, name, mode)
}

// openAtRoot is openAt relative to the root fd. The read lock is held across
// the system call so Close cannot close the fd, and let the number be reused,
// while it is in use.
func (r *Root) openAtRoot(rel string, flags int, mode uint32) (int, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.fd < 0 {
		return -1, ErrClosed
	}
	return r.openAt(r.fd, rel, flags, mode)
}

func (r *Root) openFile(rel string, flags int, mode uint32) (*File, error) {
	fd, err := r.openAtRoot(rel, flags, mode)
	if err != nil {
		return nil, err
	}
	return r.wrap(fd, rel), nil
}

// checkOpenFlags refuses flags that would change an existing inode or that
// yield an fd the package cannot use for verify-and-mutate.
func checkOpenFlags(flags int) error {
	if flags&unix.O_CREAT != 0 {
		return errors.New("open file: O_CREAT is refused; use CreateFile")
	}
	if flags&unix.O_TRUNC != 0 {
		return errors.New("open file: O_TRUNC is refused; use Truncate")
	}
	if flags&unix.O_PATH != 0 {
		return errors.New("open file: O_PATH is refused")
	}
	return nil
}

func (r *Root) wrap(fd int, rel string) *File {
	return &File{r: r, fd: fd, rel: rel}
}

func (r *Root) note(op, rel string) {
	if r.trace != nil {
		r.trace(Event{Op: op, Rel: rel})
	}
}

// checkRel refuses paths that cannot be beneath a root before the kernel is
// asked: empty paths, absolute paths, NUL bytes, dot-dot components and empty
// components (a double or trailing slash). It runs before either resolver, so
// the component walk, which has no kernel to refuse a dot-dot, relies on it.
func checkRel(rel string) error {
	if rel == "" && !guard.Off(guard.FsxRelNotEmpty) {
		return fmt.Errorf("%w: empty path", ErrEscape)
	}
	if strings.HasPrefix(rel, "/") && !guard.Off(guard.FsxRelNotAbsolute) {
		return fmt.Errorf("%w: %q", ErrEscape, rel)
	}
	if strings.IndexByte(rel, 0) >= 0 && !guard.Off(guard.FsxRelNoNUL) {
		return fmt.Errorf("%w: %q", ErrEscape, rel)
	}
	for _, c := range strings.Split(rel, "/") {
		if c == ".." && !guard.Off(guard.FsxRelNoDotDot) {
			return fmt.Errorf("%w: %q has a dot-dot component", ErrEscape, rel)
		}
		if c == "" && rel != "" && !strings.HasPrefix(rel, "/") && !guard.Off(guard.FsxRelNoEmptyComponent) {
			return fmt.Errorf("%w: %q has an empty component", ErrEscape, rel)
		}
	}
	return nil
}

// checkName requires a single plain directory entry name.
func checkName(name string) error {
	if name == "" || name == "." || name == ".." || len(name) > 255 ||
		strings.ContainsAny(name, "/\x00") {
		return fmt.Errorf("%w: %q", ErrName, name)
	}
	return nil
}

// openAt is the only lookup primitive: openat2 relative to dirfd with the
// full restriction set, or the equivalent component walk once openat2 has
// answered ENOSYS. The kernel's escape errors (and the walk's, which are the
// same errnos) are mapped to ErrEscape.
func (r *Root) openAt(dirfd int, rel string, flags int, mode uint32) (int, error) {
	if err := checkRel(rel); err != nil {
		return -1, err
	}
	r.note("openat2", rel)
	flags |= unix.O_CLOEXEC | unix.O_NOFOLLOW
	fd, err := r.res.open(r.sys, dirfd, rel, flags, mode, resolveFlags,
		func() (int, error) { return walkOpen(r.sys, dirfd, rel, flags, mode, walkOpts{xdev: true}) })
	switch {
	case err == nil:
		return fd, nil
	case errors.Is(err, ErrNoOpenat2):
		return -1, err
	case errors.Is(err, unix.EXDEV), errors.Is(err, unix.ELOOP):
		return -1, fmt.Errorf("%w: %q: %w", ErrEscape, rel, err)
	}
	return -1, fmt.Errorf("openat2 %q: %w", rel, err)
}

func (r *Root) createFile(dirfd int, name string, mode uint32) (*File, error) {
	if err := checkName(name); err != nil {
		return nil, err
	}
	// Created 0600 (the process runs under umask 077); the base mode is
	// then set explicitly on the fd.
	fd, err := r.openAt(dirfd, name, unix.O_RDWR|unix.O_CREAT|unix.O_EXCL, 0o600)
	if err != nil {
		return nil, fmt.Errorf("create %q: %w", name, err)
	}
	f := r.wrap(fd, name)
	if err := f.requireType(unix.S_IFREG); err != nil {
		_ = f.Close()
		return nil, err
	}
	if err := f.Chmod(mode); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

func retryInt(fn func() (int, error)) (int, error) {
	for {
		n, err := fn()
		if !errors.Is(err, unix.EINTR) {
			return n, err
		}
	}
}

// isIOFault reports whether err is an errno that marks storage as faulted:
// EIO, EUCLEAN and EROFS (a filesystem that went read-only on error).
func isIOFault(err error) bool {
	return errors.Is(err, unix.EIO) || errors.Is(err, unix.EUCLEAN) || errors.Is(err, unix.EROFS)
}
