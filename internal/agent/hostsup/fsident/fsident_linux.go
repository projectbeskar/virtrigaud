//go:build linux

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

package fsident

import (
	"fmt"
	"unsafe"

	"golang.org/x/sys/unix"
)

// Ioctl numbers.
const (
	// fsIocGetFSUUID is FS_IOC_GETFSUUID, _IOR(0x15, 0, struct fsuuid2)
	// with a 17-byte struct { u8 len; u8 uuid[16]; }.
	fsIocGetFSUUID = 0x80111500
	// xfsIocFSGeometry is XFS_IOC_FSGEOMETRY, _IOR('X', 126, struct
	// xfs_fsop_geom) (256 bytes).
	xfsIocFSGeometry = 0x8100587e
	// xfsIocFSGeometryV4 is XFS_IOC_FSGEOMETRY_V4, _IOR('X', 124, struct
	// xfs_fsop_geom_v4) (112 bytes), for older kernels.
	xfsIocFSGeometryV4 = 0x8070587c
	// xfsGeomUUIDOffset is the uuid's offset in every geometry version:
	// eight 32-bit and four 64-bit fields precede it.
	xfsGeomUUIDOffset = 64
)

// HostOps are the real kernel reads.
func HostOps() Ops {
	return Ops{GetFSUUID: getFSUUID, XFSGeometryUUID: xfsGeometryUUID, Statfs: statfs}
}

// PathOps are the real kernel reads that work on a path descriptor
// (O_PATH): fstatfs only, since an ioctl needs a readable descriptor. Only
// ext4's UUID-derived f_fsid can prove an identity through them, and only
// as far as a 64-bit fold of the UUID (ext4 XORs its two halves), not the
// full UUID: a file system with the same fold would pass. Mounting one at
// the configured path needs mount privilege, which the proof assumes an
// attacker does not have.
func PathOps() Ops {
	return Ops{Statfs: statfs}
}

// ioctl runs one read ioctl into buf.
func ioctl(fd int, req uintptr, buf []byte) error {
	// #nosec G103 -- the ioctl writes into buf, which outlives the call.
	if _, _, e := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), req, uintptr(unsafe.Pointer(&buf[0]))); e != 0 {
		return e
	}
	return nil
}

func getFSUUID(fd int) ([16]byte, error) {
	var out [16]byte
	var buf [17]byte
	if err := ioctl(fd, fsIocGetFSUUID, buf[:]); err != nil {
		return out, fmt.Errorf("FS_IOC_GETFSUUID: %w", err)
	}
	if buf[0] != 16 {
		return out, fmt.Errorf("FS_IOC_GETFSUUID: a %d byte identifier", buf[0])
	}
	copy(out[:], buf[1:17])
	return out, nil
}

func xfsGeometryUUID(fd int) ([16]byte, error) {
	var out [16]byte
	buf := make([]byte, 256)
	err := ioctl(fd, xfsIocFSGeometry, buf)
	if err != nil {
		buf = make([]byte, 112)
		if err = ioctl(fd, xfsIocFSGeometryV4, buf); err != nil {
			return out, fmt.Errorf("XFS_IOC_FSGEOMETRY: %w", err)
		}
	}
	copy(out[:], buf[xfsGeomUUIDOffset:xfsGeomUUIDOffset+16])
	return out, nil
}

func statfs(fd int) (int64, [2]int32, error) {
	var st unix.Statfs_t
	if err := unix.Fstatfs(fd, &st); err != nil {
		return 0, [2]int32{}, err
	}
	return st.Type, st.Fsid.Val, nil
}
