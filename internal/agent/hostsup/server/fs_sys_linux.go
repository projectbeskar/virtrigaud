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
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"unsafe"

	"golang.org/x/sys/unix"
)

// The kernel interfaces of the filesystem role.
const (
	// fsIocGetFSUUID is FS_IOC_GETFSUUID, _IOR(0x15, 0, struct fsuuid2):
	// { __u8 len; __u8 uuid[16]; }.
	fsIocGetFSUUID = 0x80111500
	// fsIocFSGetXattr and fsIocFSSetXattr are FS_IOC_FSGETXATTR and
	// FS_IOC_FSSETXATTR, _IOR/_IOW('X', 31/32, struct fsxattr).
	fsIocFSGetXattr = 0x801c581f
	fsIocFSSetXattr = 0x401c5820
	// xfsIocFSGeometryV1 is XFS_IOC_FSGEOMETRY_V1, _IOR('X', 100, struct
	// xfs_fsop_geom_v1) (112 bytes, the UUID at offset 64). It needs no
	// privilege and exists on every XFS kernel.
	xfsIocFSGeometryV1 = 0x80705864
	xfsGeomSize        = 112
	xfsGeomUUIDOffset  = 64
	// fsXflagProjinherit is FS_XFLAG_PROJINHERIT: new entries of the
	// directory take its project id.
	fsXflagProjinherit = 0x00000200
	// Filesystem magic numbers (statfs f_type).
	xfsSuperMagic  = 0x58465342
	ext4SuperMagic = 0xef53
	// quotaCmdXSetQLim is QCMD(Q_XSETQLIM, PRJQUOTA): Q_XSETQLIM is
	// XQM_CMD(4) = ('X' << 8) + 4, PRJQUOTA is 2.
	quotaCmdXSetQLim = (('X'<<8)+4)<<8 | 2
	// quotaCmdXGetQuota is QCMD(Q_XGETQUOTA, PRJQUOTA): Q_XGETQUOTA is
	// XQM_CMD(3).
	quotaCmdXGetQuota = (('X'<<8)+3)<<8 | 2
	// fs_disk_quota versions and flags.
	fsDquotVersion = 1
	fsProjQuota    = 2
	// fs_disk_quota field mask bits: inode soft and hard, block soft and
	// hard limits.
	fsDqISoft     = 1 << 0
	fsDqIHard     = 1 << 1
	fsDqBSoft     = 1 << 2
	fsDqBHard     = 1 << 3
	fsDqAllLimits = fsDqISoft | fsDqIHard | fsDqBSoft | fsDqBHard
	// xattrSELinux is the SELinux label attribute.
	xattrSELinux = "security.selinux"
	// maxLabelXattr bounds a label read back.
	maxLabelXattr = 4096
	// procSelfFD is where the helper reopens its own descriptors.
	procSelfFD = "/proc/self/fd/"
	// procSelfMountinfo is the helper's own mount table.
	procSelfMountinfo = "/proc/self/mountinfo"
	// maxMountinfo bounds the mount table read.
	maxMountinfo = 4 << 20
)

// fsxattr is struct fsxattr (28 bytes).
type fsxattr struct {
	Xflags     uint32
	Extsize    uint32
	Nextents   uint32
	Projid     uint32
	Cowextsize uint32
	Pad        [8]byte
}

// fsDiskQuota is struct fs_disk_quota (112 bytes).
type fsDiskQuota struct {
	Version      int8
	Flags        int8
	Fieldmask    uint16
	ID           uint32
	BlkHardlimit uint64
	BlkSoftlimit uint64
	InoHardlimit uint64
	InoSoftlimit uint64
	Bcount       uint64
	Icount       uint64
	Itimer       int32
	Btimer       int32
	Iwarns       uint16
	Bwarns       uint16
	ItimerHi     int8
	BtimerHi     int8
	RtbtimerHi   int8
	Padding2     int8
	RtbHardlimit uint64
	RtbSoftlimit uint64
	Rtbcount     uint64
	Rtbtimer     int32
	Rtbwarns     uint16
	Padding3     int16
	Padding4     [8]byte
}

// errIoctlUnsupported: the kernel or filesystem does not implement an
// ioctl.
var errIoctlUnsupported = errors.New("ioctl not supported")

// fsOps are the system calls of the filesystem role; tests replace the ones
// that need privilege or a particular filesystem.
type fsOps struct {
	// openPool opens a pool's mount point as a directory, refusing a
	// symbolic link anywhere in the path.
	openPool func(mount string) (int, error)
	// openat2 resolves a path under a directory descriptor.
	openat2 func(dirfd int, path string, how *unix.OpenHow) (int, error)
	// statx reads a descriptor's status, birth time included.
	statx func(fd int, st *unix.Statx_t) error
	// fstat reads a descriptor's status.
	fstat func(fd int, st *unix.Stat_t) error
	// reopen opens the helper's own descriptor again with flags, through
	// /proc/self/fd.
	reopen func(fd, flags int) (int, error)
	// read reads from a descriptor.
	read func(fd int, p []byte) (int, error)
	// statfs reads the filesystem of a descriptor.
	statfs func(fd int, st *unix.Statfs_t) error
	// fsUUID reads FS_IOC_GETFSUUID; errIoctlUnsupported when absent.
	fsUUID func(fd int) ([16]byte, error)
	// xfsUUID reads the UUID from XFS_IOC_FSGEOMETRY_V1.
	xfsUUID func(fd int) ([16]byte, error)
	// getProject and setProject read and write FS_IOC_FS{GET,SET}XATTR.
	getProject func(fd int) (fsxattr, error)
	setProject func(fd int, a fsxattr) error
	// setQuota runs quotactl_fd(Q_XSETQLIM, PRJQUOTA) on the pool root.
	setQuota func(poolFD int, q *fsDiskQuota) error
	// getQuota runs quotactl_fd(Q_XGETQUOTA, PRJQUOTA) on the pool root:
	// the id's limits and usage (ENOENT when the filesystem has no record
	// of the id).
	getQuota func(poolFD int, id uint32) (fsDiskQuota, error)
	// setLabel and getLabel write and read security.selinux.
	setLabel func(fd int, value []byte) error
	getLabel func(fd int) ([]byte, error)
	// fsync flushes a descriptor.
	fsync func(fd int) error
	// mountOf returns the id of the mount a descriptor is reached through
	// and whether the descriptor is that mount's root.
	mountOf func(fd int) (id uint64, isRoot bool, err error)
	// mountinfo reads the helper's mount table.
	mountinfo func() ([]byte, error)
}

// realFSOps are the system's.
func realFSOps() *fsOps {
	return &fsOps{
		openPool: openPool,
		openat2:  unix.Openat2,
		statx: func(fd int, st *unix.Statx_t) error {
			return unix.Statx(fd, "", unix.AT_EMPTY_PATH|unix.AT_SYMLINK_NOFOLLOW, unix.STATX_BASIC_STATS|unix.STATX_BTIME, st)
		},
		fstat: unix.Fstat,
		reopen: func(fd, flags int) (int, error) {
			return unix.Open(procSelfFD+strconv.Itoa(fd), flags, 0)
		},
		read:       unix.Read,
		statfs:     unix.Fstatfs,
		fsUUID:     getFSUUID,
		xfsUUID:    getXFSUUID,
		getProject: getProject,
		setProject: setProject,
		setQuota: func(poolFD int, q *fsDiskQuota) error {
			// #nosec G103 -- the kernel reads the fs_disk_quota structure
			_, _, e := unix.Syscall6(unix.SYS_QUOTACTL_FD, uintptr(poolFD), quotaCmdXSetQLim, uintptr(q.ID), uintptr(unsafe.Pointer(q)), 0, 0)
			if e != 0 {
				return fmt.Errorf("quotactl_fd Q_XSETQLIM: %w", e)
			}
			return nil
		},
		getQuota: func(poolFD int, id uint32) (fsDiskQuota, error) {
			var q fsDiskQuota
			// #nosec G103 -- the kernel fills the fs_disk_quota structure
			_, _, e := unix.Syscall6(unix.SYS_QUOTACTL_FD, uintptr(poolFD), quotaCmdXGetQuota, uintptr(id), uintptr(unsafe.Pointer(&q)), 0, 0)
			if e != 0 {
				return q, fmt.Errorf("quotactl_fd Q_XGETQUOTA: %w", e)
			}
			return q, nil
		},
		setLabel: func(fd int, value []byte) error { return unix.Fsetxattr(fd, xattrSELinux, value, 0) },
		getLabel: func(fd int) ([]byte, error) {
			buf := make([]byte, maxLabelXattr)
			n, err := unix.Fgetxattr(fd, xattrSELinux, buf)
			if err != nil {
				return nil, err
			}
			return buf[:n], nil
		},
		fsync:     unix.Fsync,
		mountOf:   mountOf,
		mountinfo: readMountinfo,
	}
}

// mountOf reads STATX_MNT_ID and STATX_ATTR_MOUNT_ROOT of fd; a kernel that
// reports either not is errIoctlUnsupported (the pool cannot be checked).
func mountOf(fd int) (uint64, bool, error) {
	var st unix.Statx_t
	if err := unix.Statx(fd, "", unix.AT_EMPTY_PATH, unix.STATX_BASIC_STATS|unix.STATX_MNT_ID, &st); err != nil {
		return 0, false, fmt.Errorf("statx the pool: %w", err)
	}
	if st.Mask&unix.STATX_MNT_ID == 0 || st.Attributes_mask&unix.STATX_ATTR_MOUNT_ROOT == 0 {
		return 0, false, fmt.Errorf("statx reports no mount id or mount root: %w", errIoctlUnsupported)
	}
	return st.Mnt_id, st.Attributes&unix.STATX_ATTR_MOUNT_ROOT != 0, nil
}

// readMountinfo reads /proc/self/mountinfo, at most maxMountinfo bytes.
func readMountinfo() ([]byte, error) {
	f, err := os.Open(procSelfMountinfo)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, maxMountinfo+1))
	if err != nil {
		return nil, err
	}
	if len(b) > maxMountinfo {
		return nil, fmt.Errorf("the mount table is larger than %d bytes", maxMountinfo)
	}
	return b, nil
}

// openPool opens the clean absolute path mount from "/" with openat2,
// refusing a symbolic or magic link in any component.
func openPool(mount string) (int, error) {
	slash, err := unix.Open("/", unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, fmt.Errorf("open /: %w", err)
	}
	defer func() { _ = unix.Close(slash) }()
	how := unix.OpenHow{
		Flags:   unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC,
		Resolve: unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_MAGICLINKS,
	}
	fd, err := unix.Openat2(slash, strings.TrimPrefix(mount, "/"), &how)
	if err != nil {
		return -1, fmt.Errorf("open pool %s: %w", mount, err)
	}
	return fd, nil
}

// unsupportedIoctl reports whether e says the ioctl is not implemented.
func unsupportedIoctl(e unix.Errno) bool {
	return e == unix.ENOTTY || e == unix.EOPNOTSUPP || e == unix.EINVAL || e == unix.ENOSYS
}

// ioctlPtr runs an ioctl whose argument is a pointer to buf.
func ioctlPtr(fd int, req uintptr, buf unsafe.Pointer) error {
	// #nosec G103 -- the kernel reads or fills the structure at buf
	if _, _, e := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), req, uintptr(buf)); e != 0 {
		if unsupportedIoctl(e) {
			return fmt.Errorf("%w: %w", errIoctlUnsupported, e)
		}
		return e
	}
	return nil
}

// getFSUUID reads FS_IOC_GETFSUUID; only a 16-byte UUID is accepted.
func getFSUUID(fd int) ([16]byte, error) {
	var out [16]byte
	var buf [17]byte
	if err := ioctlPtr(fd, fsIocGetFSUUID, unsafe.Pointer(&buf[0])); err != nil { // #nosec G103 -- struct fsuuid2
		return out, fmt.Errorf("FS_IOC_GETFSUUID: %w", err)
	}
	if buf[0] != 16 {
		return out, fmt.Errorf("FS_IOC_GETFSUUID: a %d byte identifier: %w", buf[0], errIoctlUnsupported)
	}
	copy(out[:], buf[1:])
	return out, nil
}

// getXFSUUID reads the filesystem UUID of an XFS filesystem from its
// geometry.
func getXFSUUID(fd int) ([16]byte, error) {
	var out [16]byte
	var buf [xfsGeomSize]byte
	if err := ioctlPtr(fd, xfsIocFSGeometryV1, unsafe.Pointer(&buf[0])); err != nil { // #nosec G103 -- struct xfs_fsop_geom_v1
		return out, fmt.Errorf("XFS_IOC_FSGEOMETRY_V1: %w", err)
	}
	copy(out[:], buf[xfsGeomUUIDOffset:xfsGeomUUIDOffset+16])
	return out, nil
}

// getProject reads struct fsxattr.
func getProject(fd int) (fsxattr, error) {
	var a fsxattr
	if err := ioctlPtr(fd, fsIocFSGetXattr, unsafe.Pointer(&a)); err != nil { // #nosec G103 -- struct fsxattr
		return a, fmt.Errorf("FS_IOC_FSGETXATTR: %w", err)
	}
	return a, nil
}

// setProject writes struct fsxattr.
func setProject(fd int, a fsxattr) error {
	if err := ioctlPtr(fd, fsIocFSSetXattr, unsafe.Pointer(&a)); err != nil { // #nosec G103 -- struct fsxattr
		return fmt.Errorf("FS_IOC_FSSETXATTR: %w", err)
	}
	return nil
}
