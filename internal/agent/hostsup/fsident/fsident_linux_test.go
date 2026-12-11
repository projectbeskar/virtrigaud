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
	"errors"
	"testing"
	"unsafe"

	"golang.org/x/sys/unix"
)

// TestHostOps: the real reads run on a test directory; an arbitrary UUID is
// never proved.
func TestHostOps(t *testing.T) {
	fd, err := unix.Open(t.TempDir(), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(fd) }()
	_, err = Verify(fd, "tmpfs", "00000000-0000-0000-0000-000000000001", HostOps())
	if err == nil {
		t.Fatal("a test directory proved an arbitrary UUID")
	}
	if !errors.Is(err, ErrMismatch) && !errors.Is(err, ErrUnsupported) {
		t.Errorf("unexpected error %v", err)
	}
}

// TestKernelLayouts: the ioctl numbers, computed as the kernel's _IOR from
// type, number and structure size, so a structure edit cannot leave them
// stale; the UUID offset in every XFS geometry version.
func TestKernelLayouts(t *testing.T) {
	const iocRead = 2
	ior := func(typ, nr, size uintptr) uintptr { return iocRead<<30 | size<<16 | typ<<8 | nr }
	for name, c := range map[string]struct{ got, want uintptr }{
		"FS_IOC_GETFSUUID":      {fsIocGetFSUUID, ior(0x15, 0, unsafe.Sizeof([17]byte{}))},
		"XFS_IOC_FSGEOMETRY":    {xfsIocFSGeometry, ior('X', 126, 256)},
		"XFS_IOC_FSGEOMETRY_V4": {xfsIocFSGeometryV4, ior('X', 124, 112)},
	} {
		if c.got != c.want {
			t.Errorf("%s = %#x, want %#x", name, c.got, c.want)
		}
	}
	// Eight 32-bit and four 64-bit fields precede the UUID.
	if xfsGeomUUIDOffset != 8*4+4*8 {
		t.Errorf("xfs geometry UUID offset %d, want 64", xfsGeomUUIDOffset)
	}
}

// TestPathOps: the path descriptor's reads carry no ioctl route (an ioctl
// needs a readable descriptor), so only ext4's f_fsid can prove an identity
// through them; an XFS mount is unprovable, never accepted.
func TestPathOps(t *testing.T) {
	ops := PathOps()
	if ops.GetFSUUID != nil || ops.XFSGeometryUUID != nil || ops.Statfs == nil {
		t.Fatal("the path descriptor's reads include an ioctl route, or no statfs")
	}
	const want = "0123abcd-0000-0000-0000-0000000000f5"
	u, err := ParseUUID(want)
	if err != nil {
		t.Fatal(err)
	}
	ops.Statfs = func(int) (int64, [2]int32, error) { return MagicXFS, [2]int32{1, 2}, nil }
	if _, err := Verify(3, FSTypeXFS, want, ops); !errors.Is(err, ErrUnsupported) {
		t.Errorf("xfs through a path descriptor: %v", err)
	}
	ops.Statfs = func(int) (int64, [2]int32, error) { return MagicExt4, Ext4Fsid(u), nil }
	if m, err := Verify(3, FSTypeExt4, want, ops); err != nil || m != MethodExt4Fsid {
		t.Errorf("ext4 through a path descriptor: %v, %v", m, err)
	}
	// The real statfs works on a path descriptor.
	fd, err := unix.Open(t.TempDir(), unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(fd) }()
	if _, _, err := PathOps().Statfs(fd); err != nil {
		t.Errorf("statfs of a path descriptor: %v", err)
	}
}
