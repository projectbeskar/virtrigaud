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

// Package fsident proves that a mounted file system carries an expected
// filesystem UUID, read from the mounted file system itself through an open
// directory, never from a userspace cache. One chain, shared by every helper
// role that checks a mount's identity:
//
//  1. FS_IOC_GETFSUUID (any file system that reports its UUID; Linux 6.8+);
//  2. else, on XFS, the UUID of the file system geometry (XFS_IOC_FSGEOMETRY);
//  3. else, on ext4 only (by the mount table's type), statfs's f_fsid, which
//     ext4 derives from its UUID: the two 64-bit little-endian halves of the
//     UUID XORed, low 32 bits first;
//  4. anything else is refused.
//
// Step 3 proves a 64-bit fold of the UUID, not the full 128-bit UUID: a
// file system whose UUID has the same fold passes. It relies on an attacker
// not having mount privilege (to mount such a file system at the
// configured path).
package fsident

import (
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
)

// Method names the route that proved the identity.
type Method uint8

// The routes.
const (
	// MethodNone: no route.
	MethodNone Method = iota
	// MethodGetFSUUID: FS_IOC_GETFSUUID.
	MethodGetFSUUID
	// MethodXFSGeometry: the XFS geometry UUID.
	MethodXFSGeometry
	// MethodExt4Fsid: ext4's UUID-derived f_fsid.
	MethodExt4Fsid
)

// String names the route.
func (m Method) String() string {
	return [...]string{"none", "getfsuuid", "xfs_geometry", "ext4_fsid"}[m]
}

// File system types and magics.
const (
	// FSTypeXFS and FSTypeExt4 are the mount table's type names.
	FSTypeXFS  = "xfs"
	FSTypeExt4 = "ext4"
	// MagicXFS and MagicExt4 are statfs f_type values.
	MagicXFS  = 0x58465342
	MagicExt4 = 0xef53
)

// Errors.
var (
	// ErrMismatch: the file system carries another identity.
	ErrMismatch = errors.New("the file system does not carry the expected UUID")
	// ErrUnsupported: no route of the chain could read or derive the
	// identity of this file system.
	ErrUnsupported = errors.New("the file system's UUID cannot be proved")
)

// ParseUUID parses a lower-case or upper-case UUID in its 36-character form.
func ParseUUID(s string) ([16]byte, error) {
	var out [16]byte
	if len(s) != 36 || s[8] != '-' || s[13] != '-' || s[18] != '-' || s[23] != '-' {
		return out, fmt.Errorf("malformed UUID %q", s)
	}
	b, err := hex.DecodeString(strings.ReplaceAll(s, "-", ""))
	if err != nil || len(b) != 16 {
		return out, fmt.Errorf("malformed UUID %q", s)
	}
	copy(out[:], b)
	return out, nil
}

// Ext4Fsid returns the f_fsid ext4 reports for a file system with UUID u:
// fsid = le64(u[0:8]) ^ le64(u[8:16]); val[0] is its low 32 bits, val[1]
// its high 32 bits.
func Ext4Fsid(u [16]byte) [2]int32 {
	f := binary.LittleEndian.Uint64(u[0:8]) ^ binary.LittleEndian.Uint64(u[8:16])
	return [2]int32{int32(uint32(f)), int32(uint32(f >> 32))} // #nosec G115 -- the kernel's bit-for-bit split of the 64-bit fsid
}

// Ops are the kernel reads of the chain, one per route.
type Ops struct {
	// GetFSUUID reads FS_IOC_GETFSUUID on fd; an error means the route is
	// unavailable.
	GetFSUUID func(fd int) ([16]byte, error)
	// XFSGeometryUUID reads the XFS geometry UUID on fd.
	XFSGeometryUUID func(fd int) ([16]byte, error)
	// Statfs returns fd's f_type and f_fsid.
	Statfs func(fd int) (fsType int64, fsid [2]int32, err error)
}

// Verify proves that the file system of the open directory fd, mounted with
// the mount table type fsType, carries the UUID want. It returns the route
// that proved it, ErrMismatch when a route read another identity, or
// ErrUnsupported when no route could decide; a malformed or all-zero want is
// an error of neither kind.
func Verify(fd int, fsType, want string, ops Ops) (Method, error) {
	w, err := ParseUUID(want)
	if err != nil {
		return MethodNone, err
	}
	// A cleared UUID (tune2fs -U clear) reads as all zeros on every route:
	// it identifies nothing.
	if w == ([16]byte{}) {
		return MethodNone, fmt.Errorf("an all-zero UUID %q identifies no file system", want)
	}
	if ops.GetFSUUID != nil {
		if got, err := ops.GetFSUUID(fd); err == nil {
			if got != w {
				return MethodGetFSUUID, fmt.Errorf("%w (%s)", ErrMismatch, MethodGetFSUUID)
			}
			return MethodGetFSUUID, nil
		}
	}
	if ops.Statfs == nil {
		return MethodNone, ErrUnsupported
	}
	magic, fsid, err := ops.Statfs(fd)
	if err != nil {
		return MethodNone, fmt.Errorf("%w: statfs: %v", ErrUnsupported, err)
	}
	switch {
	case magic == MagicXFS && fsType == FSTypeXFS && ops.XFSGeometryUUID != nil:
		got, err := ops.XFSGeometryUUID(fd)
		if err != nil {
			return MethodNone, fmt.Errorf("%w: XFS geometry: %v", ErrUnsupported, err)
		}
		if got != w {
			return MethodXFSGeometry, fmt.Errorf("%w (%s)", ErrMismatch, MethodXFSGeometry)
		}
		return MethodXFSGeometry, nil
	case magic == MagicExt4 && (fsType == FSTypeExt4 || guard.Off(guard.MountIdentityExt4Only)):
		if fsid != Ext4Fsid(w) {
			return MethodExt4Fsid, fmt.Errorf("%w (%s)", ErrMismatch, MethodExt4Fsid)
		}
		return MethodExt4Fsid, nil
	}
	return MethodNone, fmt.Errorf("%w: file system type %q", ErrUnsupported, fsType)
}
