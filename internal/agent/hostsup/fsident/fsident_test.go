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
)

const want = "0123abcd-4567-89ef-0011-223344556677"

func mustUUID(t *testing.T, s string) [16]byte {
	t.Helper()
	u, err := ParseUUID(s)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

var errNo = errors.New("not available")

func noUUID(int) ([16]byte, error) { return [16]byte{}, errNo }

func statfsOf(magic int64, fsid [2]int32) func(int) (int64, [2]int32, error) {
	return func(int) (int64, [2]int32, error) { return magic, fsid, nil }
}

// TestVerifyChain: each route in order, mismatches, and refusal of anything
// else.
func TestVerifyChain(t *testing.T) {
	w := mustUUID(t, want)
	other := mustUUID(t, "ffffffff-4567-89ef-0011-223344556677")
	for _, tc := range []struct {
		name   string
		fsType string
		ops    Ops
		method Method
		err    error
	}{
		{"getfsuuid", "btrfs", Ops{GetFSUUID: func(int) ([16]byte, error) { return w, nil }}, MethodGetFSUUID, nil},
		{"getfsuuid mismatch", "xfs", Ops{GetFSUUID: func(int) ([16]byte, error) { return other, nil },
			XFSGeometryUUID: func(int) ([16]byte, error) { return w, nil }, Statfs: statfsOf(MagicXFS, [2]int32{})}, MethodGetFSUUID, ErrMismatch},
		{"xfs geometry", "xfs", Ops{GetFSUUID: noUUID, XFSGeometryUUID: func(int) ([16]byte, error) { return w, nil },
			Statfs: statfsOf(MagicXFS, [2]int32{})}, MethodXFSGeometry, nil},
		{"xfs geometry mismatch", "xfs", Ops{GetFSUUID: noUUID, XFSGeometryUUID: func(int) ([16]byte, error) { return other, nil },
			Statfs: statfsOf(MagicXFS, [2]int32{})}, MethodXFSGeometry, ErrMismatch},
		{"xfs geometry unreadable", "xfs", Ops{GetFSUUID: noUUID, XFSGeometryUUID: noUUID, Statfs: statfsOf(MagicXFS, [2]int32{})}, MethodNone, ErrUnsupported},
		{"ext4 fsid", "ext4", Ops{GetFSUUID: noUUID, Statfs: statfsOf(MagicExt4, Ext4Fsid(w))}, MethodExt4Fsid, nil},
		{"ext4 fsid mismatch", "ext4", Ops{GetFSUUID: noUUID, Statfs: statfsOf(MagicExt4, Ext4Fsid(other))}, MethodExt4Fsid, ErrMismatch},
		{"ext3 refused", "ext3", Ops{GetFSUUID: noUUID, Statfs: statfsOf(MagicExt4, Ext4Fsid(w))}, MethodNone, ErrUnsupported},
		{"tmpfs refused", "tmpfs", Ops{GetFSUUID: noUUID, Statfs: statfsOf(0x01021994, [2]int32{1, 2})}, MethodNone, ErrUnsupported},
		{"magic and type disagree", "xfs", Ops{GetFSUUID: noUUID, XFSGeometryUUID: func(int) ([16]byte, error) { return w, nil },
			Statfs: statfsOf(MagicExt4, Ext4Fsid(w))}, MethodNone, ErrUnsupported},
		{"no routes", "ext4", Ops{}, MethodNone, ErrUnsupported},
	} {
		m, err := Verify(3, tc.fsType, want, tc.ops)
		if m != tc.method || (tc.err == nil) != (err == nil) || (tc.err != nil && !errors.Is(err, tc.err)) {
			t.Errorf("%s: %s, %v; want %s, %v", tc.name, m, err, tc.method, tc.err)
		}
	}
	if _, err := Verify(3, "ext4", "nope", Ops{}); err == nil {
		t.Error("a malformed UUID accepted")
	}
}

// TestExt4Fsid: the kernel's derivation, worked by hand for one UUID.
func TestExt4Fsid(t *testing.T) {
	// le64(01 23 ab cd 45 67 89 ef) = 0xef8967 45cdab2301
	// le64(00 11 22 33 44 55 66 77) = 0x7766554433221100
	// xor = 0x98ef3201 89ab0f01 ... computed below by parts.
	u := mustUUID(t, want)
	lo := uint64(0xef896745cdab2301) ^ uint64(0x7766554433221100)
	got := Ext4Fsid(u)
	if uint32(got[0]) != uint32(lo) || uint32(got[1]) != uint32(lo>>32) {
		t.Errorf("Ext4Fsid = %x, want %x", got, lo)
	}
}

// TestParseUUID accepts the 36-character form only.
func TestParseUUID(t *testing.T) {
	for _, bad := range []string{"", "0123abcd4567-89ef-0011-223344556677", "0123abcd-4567-89ef-0011-2233445566zz", want + "0"} {
		if _, err := ParseUUID(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	if _, err := ParseUUID("0123ABCD-4567-89EF-0011-223344556677"); err != nil {
		t.Error(err)
	}
}

// TestVerifyRefusesZeroUUID: an all-zero UUID is refused before any read,
// even where a route would read zeros.
func TestVerifyRefusesZeroUUID(t *testing.T) {
	zero := func(int) ([16]byte, error) { return [16]byte{}, nil }
	ops := Ops{GetFSUUID: zero, XFSGeometryUUID: zero, Statfs: func(int) (int64, [2]int32, error) { return MagicExt4, [2]int32{}, nil }}
	m, err := Verify(3, FSTypeExt4, "00000000-0000-0000-0000-000000000000", ops)
	if err == nil || m != MethodNone || errors.Is(err, ErrMismatch) || errors.Is(err, ErrUnsupported) {
		t.Errorf("Verify(zero) = %v, %v", m, err)
	}
}
