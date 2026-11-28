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
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"
)

// File is an open inode, a regular file or a directory. Every check and
// every mutation of the inode goes through its one fd (verify and mutate on
// one fd); no method takes a path to an inode. Methods are safe for
// concurrent use; Close waits for calls in flight.
type File struct {
	r   *Root
	rel string

	mu     sync.RWMutex
	fd     int
	closed bool

	syncMu sync.Mutex // serialises check, fsync and record

	baseModeSet atomic.Bool
	aclSet      atomic.Bool
	prealloc    atomic.Int64
}

// Stat is the subset of statx the pool logic uses.
type Stat struct {
	// Mode is st_mode including the file type bits.
	Mode uint32
	// UID and GID are the owner.
	UID, GID uint32
	// Nlink is the link count.
	Nlink uint32
	// Ino is the inode number.
	Ino uint64
	// DevMajor and DevMinor identify the filesystem device.
	DevMajor, DevMinor uint32
	// Size is the apparent size in bytes.
	Size int64
	// Blocks is the allocation in 512-byte units.
	Blocks int64
	// Btime is the birth time; the zero Time when not reported.
	Btime time.Time
	// Mtime is the modification time.
	Mtime time.Time
}

// IsRegular reports whether the inode is a regular file.
func (s Stat) IsRegular() bool { return s.Mode&unix.S_IFMT == unix.S_IFREG }

// IsDir reports whether the inode is a directory.
func (s Stat) IsDir() bool { return s.Mode&unix.S_IFMT == unix.S_IFDIR }

// Perm returns the permission bits of Mode (with an extended ACL, the group
// bits are the ACL mask).
func (s Stat) Perm() uint32 { return s.Mode & 0o7777 }

func (f *File) use() (int, func(), error) {
	f.mu.RLock()
	if f.closed {
		f.mu.RUnlock()
		return -1, nil, ErrClosed
	}
	return f.fd, f.mu.RUnlock, nil
}

// Close closes the fd, which also drops any lock taken through the handle.
func (f *File) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return nil
	}
	f.closed = true
	if err := unix.Close(f.fd); err != nil {
		return fmt.Errorf("close %q: %w", f.rel, err)
	}
	return nil
}

func (f *File) requireType(typ uint32) error {
	st, err := f.Stat()
	if err != nil {
		return err
	}
	if st.Mode&unix.S_IFMT != typ {
		return fmt.Errorf("%w: %q has type %#o", ErrNotRegular, f.rel, st.Mode&unix.S_IFMT)
	}
	return nil
}

// Stat returns fstat of the fd.
func (f *File) Stat() (Stat, error) {
	fd, done, err := f.use()
	if err != nil {
		return Stat{}, err
	}
	defer done()
	f.r.note("fstat", "")
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return Stat{}, fmt.Errorf("fstat %q: %w", f.rel, err)
	}
	return Stat{
		Mode: st.Mode, UID: st.Uid, GID: st.Gid, Nlink: uint32(st.Nlink), Ino: st.Ino,
		DevMajor: unix.Major(st.Dev), DevMinor: unix.Minor(st.Dev),
		Size: st.Size, Blocks: st.Blocks,
		Mtime: time.Unix(st.Mtim.Sec, st.Mtim.Nsec),
	}, nil
}

// Statx returns statx of the fd with STATX_BTIME mandatory. When the
// filesystem does not return a birth time the filled Stat is returned with
// an error wrapping ErrNoBtime: the inode identity cannot be verified.
func (f *File) Statx() (Stat, error) {
	fd, done, err := f.use()
	if err != nil {
		return Stat{}, err
	}
	defer done()
	f.r.note("statx", "")
	var sx unix.Statx_t
	if err := f.r.sys.statx(fd, "", unix.AT_EMPTY_PATH, unix.STATX_BASIC_STATS|unix.STATX_BTIME, &sx); err != nil {
		return Stat{}, fmt.Errorf("statx %q: %w", f.rel, err)
	}
	st := Stat{
		Mode: uint32(sx.Mode), UID: sx.Uid, GID: sx.Gid, Nlink: sx.Nlink, Ino: sx.Ino,
		DevMajor: sx.Dev_major, DevMinor: sx.Dev_minor,
		Size: int64(sx.Size), Blocks: int64(sx.Blocks),
		Mtime: time.Unix(sx.Mtime.Sec, int64(sx.Mtime.Nsec)),
	}
	if sx.Mask&unix.STATX_BTIME == 0 {
		return st, fmt.Errorf("%w: %q", ErrNoBtime, f.rel)
	}
	st.Btime = time.Unix(sx.Btime.Sec, int64(sx.Btime.Nsec))
	return st, nil
}

// ReadAt implements io.ReaderAt on the fd.
func (f *File) ReadAt(p []byte, off int64) (int, error) {
	fd, done, err := f.use()
	if err != nil {
		return 0, err
	}
	defer done()
	n := 0
	for n < len(p) {
		m, err := retryInt(func() (int, error) { return unix.Pread(fd, p[n:], off+int64(n)) })
		if err != nil {
			return n, fmt.Errorf("pread %q: %w", f.rel, err)
		}
		if m == 0 {
			return n, io.EOF
		}
		n += m
	}
	return n, nil
}

// WriteAt implements io.WriterAt on the fd.
func (f *File) WriteAt(p []byte, off int64) (int, error) {
	fd, done, err := f.use()
	if err != nil {
		return 0, err
	}
	defer done()
	f.r.note("pwrite", "")
	n, err := writeFull(f.r, fd, p, off)
	if err != nil {
		return n, f.ioErr("pwrite", err)
	}
	return n, nil
}

// Truncate sets the size with ftruncate on the fd. An I/O fault (EIO,
// EUCLEAN, EROFS) latches the pool.
func (f *File) Truncate(size int64) error {
	fd, done, err := f.use()
	if err != nil {
		return err
	}
	defer done()
	f.r.note("ftruncate", "")
	if err := f.r.sys.ftruncate(fd, size); err != nil {
		return f.ioErr("ftruncate", err)
	}
	return nil
}

// Allocate reserves space with fallocate. With keepSize the apparent size is
// unchanged.
func (f *File) Allocate(off, length int64, keepSize bool) error {
	fd, done, err := f.use()
	if err != nil {
		return err
	}
	defer done()
	f.r.note("fallocate", "")
	mode := uint32(0)
	if keepSize {
		mode = unix.FALLOC_FL_KEEP_SIZE
	}
	if err := f.r.sys.fallocate(fd, mode, off, length); err != nil {
		return f.ioErr("fallocate", err)
	}
	return nil
}

func (f *File) ioErr(op string, err error) error {
	if isIOFault(err) {
		fault := f.r.latch.Record(op, f.rel, err)
		return fmt.Errorf("%w: %w", ErrFaulted, fault)
	}
	return fmt.Errorf("%s %q: %w", op, f.rel, err)
}

// Chmod sets the permission bits with fchmod on the fd. It is the model-A
// step 2 and is refused (ErrChmodAfterACL) once the inode carries an
// extended ACL, where it would rewrite the mask from the group bits.
func (f *File) Chmod(mode uint32) error {
	fd, done, err := f.use()
	if err != nil {
		return err
	}
	defer done()
	if f.aclSet.Load() {
		return fmt.Errorf("%w: %q", ErrChmodAfterACL, f.rel)
	}
	if _, err := fgetxattr(f.r, fd, XattrACLAccess); err == nil {
		return fmt.Errorf("%w: %q already has an access ACL", ErrChmodAfterACL, f.rel)
	} else if !errors.Is(err, ErrNoAttr) && !errors.Is(err, ErrUnsupported) {
		return fmt.Errorf("probe ACL of %q before chmod: %w", f.rel, err)
	}
	f.r.note("fchmod", "")
	if err := unix.Fchmod(fd, mode&0o777); err != nil {
		return fmt.Errorf("fchmod %q: %w", f.rel, err)
	}
	f.baseModeSet.Store(true)
	return nil
}

// Sync fsyncs the fd. It makes durable the writes made through this handle:
// Linux reports a writeback error to the descriptions that were open when it
// happened, so callers must fsync the handle they wrote with, never a
// re-opened one. Any error latches the pool and is returned wrapped in
// ErrFaulted; once latched, no fsync is issued again through this package.
func (f *File) Sync() error {
	return f.sync("fsync", func(r *Root, fd int) error { return r.sys.fsync(fd) })
}

// Datasync is Sync with fdatasync.
func (f *File) Datasync() error {
	return f.sync("fdatasync", func(r *Root, fd int) error { return r.sys.fdatasync(fd) })
}

// sync serialises check, fsync and record per handle, so a second caller
// cannot pass the latch check, then get a success from the kernel after the
// first caller's error (Linux reports a writeback error once per fd). The
// latch is checked again after a success: a fault recorded through another
// handle while this fsync ran still fails it.
func (f *File) sync(op string, fn func(*Root, int) error) error {
	fd, done, err := f.use()
	if err != nil {
		return err
	}
	defer done()
	f.syncMu.Lock()
	defer f.syncMu.Unlock()
	if err := f.r.latch.Check(); err != nil {
		return err
	}
	f.r.note(op, "")
	if err := fn(f.r, fd); err != nil {
		fault := f.r.latch.Record(op, f.rel, err)
		return fmt.Errorf("%w: %w", ErrFaulted, fault)
	}
	return f.r.latch.Check()
}

// GetXattr reads the attribute name with fgetxattr. ErrNoAttr is returned
// when it is not set.
func (f *File) GetXattr(name string) ([]byte, error) {
	fd, done, err := f.use()
	if err != nil {
		return nil, err
	}
	defer done()
	return fgetxattr(f.r, fd, name)
}

// SetXattr sets the attribute name with fsetxattr on the fd.
func (f *File) SetXattr(name string, value []byte) error {
	if strings.HasPrefix(name, "system.posix_acl_") {
		return fmt.Errorf("%w: %s (use ApplyACL)", ErrReservedXattr, name)
	}
	fd, done, err := f.use()
	if err != nil {
		return err
	}
	defer done()
	return fsetxattr(f.r, fd, f.rel, name, value)
}

func fgetxattr(r *Root, fd int, name string) ([]byte, error) {
	r.note("fgetxattr", "")
	for i := 0; i < 4; i++ {
		sz, err := unix.Fgetxattr(fd, name, nil)
		if err != nil {
			return nil, xattrErr("fgetxattr", name, err)
		}
		buf := make([]byte, sz)
		n, err := unix.Fgetxattr(fd, name, buf)
		if errors.Is(err, unix.ERANGE) {
			continue
		}
		if err != nil {
			return nil, xattrErr("fgetxattr", name, err)
		}
		return buf[:n], nil
	}
	return nil, fmt.Errorf("fgetxattr %s: value kept changing size", name)
}

func fsetxattr(r *Root, fd int, rel, name string, value []byte) error {
	r.note("fsetxattr", "")
	if err := unix.Fsetxattr(fd, name, value, 0); err != nil {
		return xattrErr("fsetxattr", name+" on "+rel, err)
	}
	return nil
}

func xattrErr(op, what string, err error) error {
	switch {
	case errors.Is(err, unix.ENODATA):
		return fmt.Errorf("%s %s: %w", op, what, ErrNoAttr)
	case errors.Is(err, unix.EOPNOTSUPP), errors.Is(err, unix.ENOTSUP):
		return fmt.Errorf("%s %s: %w: %w", op, what, ErrUnsupported, err)
	}
	return fmt.Errorf("%s %s: %w", op, what, err)
}

// Mkdir creates the directory name under the directory handle f, sets its
// base mode with fchmod on the new fd and returns it opened. name must be a
// single component.
func (f *File) Mkdir(name string, mode uint32) (*File, error) {
	if err := checkName(name); err != nil {
		return nil, err
	}
	fd, done, err := f.use()
	if err != nil {
		return nil, err
	}
	defer done()
	f.r.note("mkdirat", name)
	if err := f.r.sys.mkdirat(fd, name, 0o700); err != nil {
		return nil, f.ioErr("mkdirat", err)
	}
	cfd, err := f.r.openAt(fd, name, unix.O_RDONLY|unix.O_DIRECTORY, 0)
	if err != nil {
		return nil, fmt.Errorf("open new directory %q: %w", name, err)
	}
	d := f.r.wrap(cfd, name)
	if err := d.Chmod(mode); err != nil {
		_ = d.Close()
		return nil, err
	}
	return d, nil
}

// CreateFile creates the new regular file name (exclusively) under the
// directory handle f and sets its base mode on the new fd.
func (f *File) CreateFile(name string, mode uint32) (*File, error) {
	fd, done, err := f.use()
	if err != nil {
		return nil, err
	}
	defer done()
	return f.r.createFile(fd, name, mode)
}

// OpenFile opens the existing entry rel below the directory handle f with
// flags (O_CREAT is refused).
func (f *File) OpenFile(rel string, flags int) (*File, error) {
	if err := checkOpenFlags(flags); err != nil {
		return nil, err
	}
	fd, done, err := f.use()
	if err != nil {
		return nil, err
	}
	defer done()
	nfd, err := f.r.openAt(fd, rel, flags, 0)
	if err != nil {
		return nil, err
	}
	return f.r.wrap(nfd, rel), nil
}

// OpenDir opens the directory rel below the directory handle f.
func (f *File) OpenDir(rel string) (*File, error) {
	return f.OpenFile(rel, unix.O_RDONLY|unix.O_DIRECTORY)
}

// Unlink removes the entry name from the directory handle f (a directory
// when isDir).
func (f *File) Unlink(name string, isDir bool) error {
	if err := checkName(name); err != nil {
		return err
	}
	fd, done, err := f.use()
	if err != nil {
		return err
	}
	defer done()
	f.r.note("unlinkat", name)
	flags := 0
	if isDir {
		flags = unix.AT_REMOVEDIR
	}
	if err := f.r.sys.unlinkat(fd, name, flags); err != nil {
		return f.ioErr("unlinkat", err)
	}
	return nil
}

// RenameFlags select the rename semantics.
type RenameFlags uint

const (
	// RenameReplace replaces an existing target (the READY rewrite).
	RenameReplace RenameFlags = 0
	// RenameNoReplace refuses an existing target with EEXIST; an existing
	// target is a hold, never overwritten.
	RenameNoReplace RenameFlags = unix.RENAME_NOREPLACE
)

// NotDurableError reports that a rename took effect but a directory fsync
// after it failed: the new name is visible but not known to survive a
// crash. The pool is latched.
type NotDurableError struct {
	// Err is the fsync error, wrapping ErrFaulted.
	Err error
}

// Error implements error.
func (e *NotDurableError) Error() string { return "rename done but not durable: " + e.Err.Error() }

// Unwrap returns the fsync error.
func (e *NotDurableError) Unwrap() error { return e.Err }

// Rename renames src in directory handle srcDir to dst in dstDir with
// renameat2. Names are single components.
func Rename(srcDir *File, src string, dstDir *File, dst string, flags RenameFlags) error {
	if err := checkName(src); err != nil {
		return err
	}
	if err := checkName(dst); err != nil {
		return err
	}
	sfd, sdone, err := srcDir.use()
	if err != nil {
		return err
	}
	defer sdone()
	dfd := sfd
	if dstDir != srcDir {
		var ddone func()
		dfd, ddone, err = dstDir.use()
		if err != nil {
			return err
		}
		defer ddone()
	}
	srcDir.r.note("renameat2", src)
	if err := srcDir.r.sys.renameat2(sfd, src, dfd, dst, uint(flags)); err != nil {
		// EINVAL under NOREPLACE usually means the filesystem lacks the
		// flag, but the kernel uses it for other causes too (a directory
		// moved into itself, for one); the original errno stays wrapped.
		if errors.Is(err, unix.EINVAL) && flags&RenameNoReplace != 0 {
			return fmt.Errorf("rename %q to %q: %w: renameat2 NOREPLACE: %w", src, dst, ErrUnsupported, err)
		}
		return srcDir.ioErr("renameat2", err)
	}
	return nil
}

// RenameDurable renames and then fsyncs the destination directory and, when
// it is a different handle, the source directory. When the rename succeeded
// but an fsync failed, the error is a *NotDurableError.
func RenameDurable(srcDir *File, src string, dstDir *File, dst string, flags RenameFlags) error {
	if err := srcDir.r.latch.Check(); err != nil {
		return err
	}
	if err := dstDir.r.latch.Check(); err != nil {
		return err
	}
	if err := Rename(srcDir, src, dstDir, dst, flags); err != nil {
		return err
	}
	if err := dstDir.Sync(); err != nil {
		return &NotDurableError{Err: err}
	}
	if dstDir != srcDir {
		if err := srcDir.Sync(); err != nil {
			return &NotDurableError{Err: err}
		}
	}
	return nil
}

// Clone makes dst a reflink of src with FICLONE. When the filesystem or the
// pair of files cannot, ErrCloneUnsupported is returned (EOPNOTSUPP on
// ext4 is the degraded, copying mode).
func Clone(dst, src *File) error {
	dfd, ddone, err := dst.use()
	if err != nil {
		return err
	}
	defer ddone()
	sfd, sdone, err := src.use()
	if err != nil {
		return err
	}
	defer sdone()
	dst.r.note("ficlone", "")
	if err := unix.IoctlFileClone(dfd, sfd); err != nil {
		if errors.Is(err, unix.EOPNOTSUPP) || errors.Is(err, unix.EXDEV) ||
			errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ENOTTY) {
			return fmt.Errorf("%w: %w", ErrCloneUnsupported, err)
		}
		return dst.ioErr("ficlone", err)
	}
	return nil
}

const copyChunk = 1 << 20

// CopySparse copies src into dst preserving holes (SEEK_DATA and
// SEEK_HOLE) and sets dst to src's size. It checks ctx between chunks and
// returns the number of data bytes copied. dst is not synced.
func CopySparse(ctx context.Context, dst, src *File) (int64, error) {
	dfd, ddone, err := dst.use()
	if err != nil {
		return 0, err
	}
	defer ddone()
	sfd, sdone, err := src.use()
	if err != nil {
		return 0, err
	}
	defer sdone()
	var st unix.Stat_t
	if err := unix.Fstat(sfd, &st); err != nil {
		return 0, fmt.Errorf("fstat source %q: %w", src.rel, err)
	}
	size := st.Size
	buf := make([]byte, copyChunk)
	var copied int64
	for off := int64(0); off < size; {
		data, err := unix.Seek(sfd, off, unix.SEEK_DATA)
		if errors.Is(err, unix.ENXIO) {
			break // only a trailing hole is left
		}
		hole := size
		if err != nil { // SEEK_DATA unsupported: treat the rest as data
			data = off
		} else if h, herr := unix.Seek(sfd, data, unix.SEEK_HOLE); herr == nil {
			hole = h
		}
		// The source may grow while it is copied: never go past the size
		// measured at the start, or dst would be longer than its final
		// truncate says.
		// Data found past size gives an empty range here (pos >= hole), so
		// this one clamp covers both cases.
		if hole > size {
			hole = size
		}
		for pos := data; pos < hole; {
			if err := ctx.Err(); err != nil {
				return copied, fmt.Errorf("copy %q: %w", src.rel, err)
			}
			want := int64(len(buf))
			if hole-pos < want {
				want = hole - pos
			}
			n, err := retryInt(func() (int, error) { return unix.Pread(sfd, buf[:want], pos) })
			if err != nil {
				return copied, fmt.Errorf("pread %q: %w", src.rel, err)
			}
			if n == 0 {
				break
			}
			if _, err := writeFull(dst.r, dfd, buf[:n], pos); err != nil {
				return copied, dst.ioErr("pwrite", err)
			}
			pos += int64(n)
			copied += int64(n)
			if dst.r.afterCopyChunk != nil {
				dst.r.afterCopyChunk()
			}
		}
		off = hole
	}
	if err := dst.r.sys.ftruncate(dfd, size); err != nil {
		return copied, dst.ioErr("ftruncate", err)
	}
	return copied, nil
}

// writeFull writes all of p at off. A write that returns zero bytes without
// an error is io.ErrShortWrite, never a loop.
func writeFull(r *Root, fd int, p []byte, off int64) (int, error) {
	n := 0
	for n < len(p) {
		m, err := retryInt(func() (int, error) { return r.sys.pwrite(fd, p[n:], off+int64(n)) })
		if err != nil {
			return n, err
		}
		if m == 0 {
			return n, io.ErrShortWrite
		}
		n += m
	}
	return n, nil
}
