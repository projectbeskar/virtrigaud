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

	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/fsident"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/fsx"
)

// The kernel interfaces of the filesystem role.
const (
	// fsIocFSGetXattr and fsIocFSSetXattr are FS_IOC_FSGETXATTR and
	// FS_IOC_FSSETXATTR, _IOR/_IOW('X', 31/32, struct fsxattr).
	fsIocFSGetXattr = 0x801c581f
	fsIocFSSetXattr = 0x401c5820
	// fsXflagProjinherit is FS_XFLAG_PROJINHERIT: new entries of the
	// directory take its project id.
	fsXflagProjinherit = 0x00000200
	// quotaCmdXSetQLim is QCMD(Q_XSETQLIM, PRJQUOTA): Q_XSETQLIM is
	// XQM_CMD(4) = ('X' << 8) + 4, PRJQUOTA is 2.
	quotaCmdXSetQLim = (('X'<<8)+4)<<8 | 2
	// quotaCmdXGetQuota is QCMD(Q_XGETQUOTA, PRJQUOTA): Q_XGETQUOTA is
	// XQM_CMD(3).
	quotaCmdXGetQuota = (('X'<<8)+3)<<8 | 2
	// quotaCmdXGetQStatV is QCMD(Q_XGETQSTATV, PRJQUOTA): Q_XGETQSTATV is
	// XQM_CMD(8). It needs no privilege.
	quotaCmdXGetQStatV = (('X'<<8)+8)<<8 | 2
	// fsQStatVVersion1 is FS_QSTATV_VERSION1, set by the caller.
	fsQStatVVersion1 = 1
	// fsQuotaPDQEnfd is FS_QUOTA_PDQ_ENFD in fs_quota_statv.qs_flags:
	// project quota limits are enforced.
	fsQuotaPDQEnfd = 1 << 5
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
	// openPoolPath opens it the same way as a path descriptor (O_PATH),
	// which needs search permission only: the vmm role, which holds no
	// capability to read a registered pool's root (the agent's, mode
	// 0711), checks the pool's mount and device through it.
	openPoolPath func(mount string) (int, error)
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
	// ident reads the filesystem identity of a descriptor (fsident's
	// chain).
	ident fsident.Ops
	// getProject and setProject read and write FS_IOC_FS{GET,SET}XATTR.
	getProject func(fd int) (fsxattr, error)
	setProject func(fd int, a fsxattr) error
	// setQuota runs quotactl_fd(Q_XSETQLIM, PRJQUOTA) on the pool root.
	setQuota func(poolFD int, q *fsDiskQuota) error
	// quotaState runs quotactl_fd(Q_XGETQSTATV) on the pool root and
	// reports whether the filesystem enforces project quota limits now.
	quotaState func(poolFD int) (bool, error)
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
		openPool:     openPool,
		openPoolPath: openPoolPath,
		openat2:      openat2,
		statx: func(fd int, st *unix.Statx_t) error {
			return unix.Statx(fd, "", unix.AT_EMPTY_PATH|unix.AT_SYMLINK_NOFOLLOW, unix.STATX_BASIC_STATS|unix.STATX_BTIME, st)
		},
		fstat: unix.Fstat,
		reopen: func(fd, flags int) (int, error) {
			return unix.Open(procSelfFD+strconv.Itoa(fd), flags, 0)
		},
		read:       unix.Read,
		ident:      fsident.HostOps(),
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
		quotaState: func(poolFD int) (bool, error) {
			s := fsQuotaStatV{Version: fsQStatVVersion1}
			// #nosec G103 -- the kernel fills the fs_quota_statv structure
			_, _, e := unix.Syscall6(unix.SYS_QUOTACTL_FD, uintptr(poolFD), quotaCmdXGetQStatV, 0, uintptr(unsafe.Pointer(&s)), 0, 0)
			if e != 0 {
				return false, fmt.Errorf("quotactl_fd Q_XGETQSTATV: %w", e)
			}
			return s.Flags&fsQuotaPDQEnfd != 0, nil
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

// openat2 is the helper's only path resolver: unix.Openat2, with fsx's
// component walk when the unit's seccomp filter (RestrictSUIDSGID) answers
// ENOSYS to it. Tests replace it to force the walk.
var openat2 = fsx.NewOpenat2(unix.Openat2)

// openPool opens the clean absolute path mount from "/" with openat2 (or the
// equivalent walk when it is filtered), refusing a symbolic or magic link in
// any component.
func openPool(mount string) (int, error) {
	return openPoolFlags(mount, unix.O_RDONLY)
}

// openPoolPath is openPool for a path descriptor (O_PATH).
func openPoolPath(mount string) (int, error) {
	return openPoolFlags(mount, unix.O_PATH)
}

// openPoolFlags opens mount as openPool does, with the access flags flags.
func openPoolFlags(mount string, flags int) (int, error) {
	slash, err := unix.Open("/", unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, fmt.Errorf("open /: %w", err)
	}
	defer func() { _ = unix.Close(slash) }()
	how := unix.OpenHow{
		Flags:   uint64(flags) | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC, // #nosec G115 -- open flags
		Resolve: unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_MAGICLINKS,
	}
	fd, err := openat2(slash, strings.TrimPrefix(mount, "/"), &how)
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

// fsQuotaStatV is struct fs_quota_statv (include/uapi/linux/dqblk_xfs.h),
// 160 bytes: the quota state of a filesystem.
type fsQuotaStatV struct {
	Version   int8
	Pad1      uint8
	Flags     uint16
	Incoredqs uint32
	// UQuota, GQuota and PQuota are struct fs_qfilestatv (24 bytes each).
	UQuota, GQuota, PQuota               [24]byte
	BTimeLimit, ITimeLimit, RTBTimeLimit int32
	BWarnLimit, IWarnLimit, RTBWarnLimit uint16
	Pad3                                 uint16
	Pad4                                 uint32
	Pad2                                 [7]uint64
}
