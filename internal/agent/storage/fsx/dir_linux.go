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
	"os"
	"sort"
	"unsafe"

	"golang.org/x/sys/unix"
)

// ReadDirNames returns the names in the directory handle f, sorted, without
// "." and "..". It reads through a new open file description of the same
// directory (openat2 of "." below f), so the handle's own offset is never
// moved and concurrent readers cannot interfere.
func (f *File) ReadDirNames() ([]string, error) {
	fd, done, err := f.use()
	if err != nil {
		return nil, err
	}
	defer done()
	nfd, err := f.r.openAt(fd, ".", unix.O_RDONLY|unix.O_DIRECTORY, 0)
	if err != nil {
		return nil, fmt.Errorf("read directory %q: %w", f.rel, err)
	}
	d := os.NewFile(uintptr(nfd), f.rel)
	if d == nil {
		_ = unix.Close(nfd)
		return nil, fmt.Errorf("read directory %q: invalid descriptor", f.rel)
	}
	defer func() { _ = d.Close() }()
	f.r.note("getdents", "")
	names, err := d.Readdirnames(-1)
	if err != nil {
		return nil, fmt.Errorf("read directory %q: %w", f.rel, err)
	}
	sort.Strings(names)
	return names, nil
}

// fsIocGetFSUUID is FS_IOC_GETFSUUID, _IOR(0x15, 0, struct fsuuid2), where
// struct fsuuid2 is { __u8 len; __u8 uuid[16]; } (17 bytes).
const fsIocGetFSUUID = 0x80111500

// fsIocFSGetXattr is FS_IOC_FSGETXATTR, _IOR('X', 31, struct fsxattr), where
// struct fsxattr is 28 bytes.
const fsIocFSGetXattr = 0x801c581f

// FSUUID returns the filesystem UUID through the FS_IOC_GETFSUUID ioctl on
// the fd. Kernels or filesystems that do not implement it give an error
// wrapping ErrUnsupported (ENOTTY, EOPNOTSUPP, EINVAL or ENOSYS); the caller
// then falls back to udev's database. Only a 16-byte UUID is accepted.
func (f *File) FSUUID() ([16]byte, error) {
	var out [16]byte
	fd, done, err := f.use()
	if err != nil {
		return out, err
	}
	defer done()
	var buf [17]byte
	f.r.note("ioctl-getfsuuid", "")
	if _, _, e := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), fsIocGetFSUUID, uintptr(unsafe.Pointer(&buf[0]))); e != 0 {
		if unsupportedIoctl(e) {
			return out, fmt.Errorf("%w: FS_IOC_GETFSUUID: %w", ErrUnsupported, e)
		}
		return out, fmt.Errorf("FS_IOC_GETFSUUID on %q: %w", f.rel, e)
	}
	if buf[0] != 16 {
		return out, fmt.Errorf("%w: FS_IOC_GETFSUUID returned a %d byte identifier", ErrUnsupported, buf[0])
	}
	copy(out[:], buf[1:])
	return out, nil
}

// ProjectID returns the project identifier of the inode through the
// FS_IOC_FSGETXATTR ioctl (a read; it needs no privilege). A filesystem that
// does not implement the ioctl gives an error wrapping ErrUnsupported.
func (f *File) ProjectID() (uint32, error) {
	id, _, err := f.ProjectAttr()
	return id, err
}

// fsXflagProjinherit is FS_XFLAG_PROJINHERIT.
const fsXflagProjinherit = 0x200

// ProjectAttr returns the project identifier of the inode and whether it
// carries the project inheritance flag, through FS_IOC_FSGETXATTR (a read;
// it needs no privilege). A filesystem that does not implement the ioctl
// gives an error wrapping ErrUnsupported.
func (f *File) ProjectAttr() (uint32, bool, error) {
	fd, done, err := f.use()
	if err != nil {
		return 0, false, err
	}
	defer done()
	// struct fsxattr: fsx_xflags, fsx_extsize, fsx_nextents, fsx_projid,
	// fsx_cowextsize (all __u32), then 8 bytes of padding.
	var buf [28]byte
	f.r.note("ioctl-fsgetxattr", "")
	if _, _, e := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), fsIocFSGetXattr, uintptr(unsafe.Pointer(&buf[0]))); e != 0 {
		if unsupportedIoctl(e) {
			return 0, false, fmt.Errorf("%w: FS_IOC_FSGETXATTR: %w", ErrUnsupported, e)
		}
		return 0, false, fmt.Errorf("FS_IOC_FSGETXATTR on %q: %w", f.rel, e)
	}
	le := func(i int) uint32 {
		return uint32(buf[i]) | uint32(buf[i+1])<<8 | uint32(buf[i+2])<<16 | uint32(buf[i+3])<<24
	}
	return le(12), le(0)&fsXflagProjinherit != 0, nil
}

// unsupportedIoctl reports whether e says that the ioctl is not implemented.
func unsupportedIoctl(e unix.Errno) bool {
	return errors.Is(e, unix.ENOTTY) || errors.Is(e, unix.EOPNOTSUPP) || errors.Is(e, unix.EINVAL) || errors.Is(e, unix.ENOSYS)
}

// Latch returns the fsync-fault latch of the pool the handle belongs to.
func (f *File) Latch() *Latch { return f.r.latch }

// MountRoot reports whether the inode is the root of a mount
// (STATX_ATTR_MOUNT_ROOT). A kernel that does not report the attribute gives
// an error wrapping ErrUnsupported.
func (f *File) MountRoot() (bool, error) {
	fd, done, err := f.use()
	if err != nil {
		return false, err
	}
	defer done()
	f.r.note("statx", "")
	var st unix.Statx_t
	if err := unix.Statx(fd, "", unix.AT_EMPTY_PATH, unix.STATX_BASIC_STATS, &st); err != nil {
		return false, fmt.Errorf("statx %q: %w", f.rel, err)
	}
	if st.Attributes_mask&unix.STATX_ATTR_MOUNT_ROOT == 0 {
		return false, fmt.Errorf("%w: STATX_ATTR_MOUNT_ROOT is not reported", ErrUnsupported)
	}
	return st.Attributes&unix.STATX_ATTR_MOUNT_ROOT != 0, nil
}

// Space reports the filesystem's free space available to the agent and its
// total size, in bytes (fstatfs on the handle).
func (f *File) Space() (free, total uint64, err error) {
	fd, done, err := f.use()
	if err != nil {
		return 0, 0, err
	}
	defer done()
	f.r.note("fstatfs", "")
	var st unix.Statfs_t
	if err := unix.Fstatfs(fd, &st); err != nil {
		return 0, 0, fmt.Errorf("fstatfs %q: %w", f.rel, err)
	}
	bs := uint64(st.Bsize) // #nosec G115 -- a block size is positive
	return st.Bavail * bs, st.Blocks * bs, nil
}
