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

package fsverb

import (
	"errors"
	"math"
	"strings"
	"testing"

	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/config"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/label"
)

const (
	b32  = "0123456789abcdef0123456789abcdef"
	op32 = "fedcba9876543210fedcba9876543210"
)

var staging = "staging/vm-1." + b32 + "." + op32

// TestFSPathGrammar: each verb accepts exactly its paths and kinds.
func TestFSPathGrammar(t *testing.T) {
	type c struct {
		rel  string
		kind uint32
	}
	setOK := []c{{staging, KindDir}, {"vms/vm-1/" + b32, KindDir}}
	setBad := []c{
		{staging, KindFile}, {"vms/vm-1", KindDir}, {"vms", KindDir}, {"trash/" + op32, KindDir}, {staging + "/disk.raw", KindFile},
		{"vms/vm-1/" + b32 + "/disk.raw", KindDir}, {"vms/../etc", KindDir}, {"/vms/vm-1/" + b32, KindDir}, {"vms/VM/" + b32, KindDir},
		{"vms/vm-1/" + b32 + "/", KindDir}, {"vms/vm-1//" + b32, KindDir}, {"staging/vm.1." + b32 + "." + op32, KindDir}, {"", KindDir},
	}
	for _, x := range setOK {
		if err := CheckSetQuota(x.rel, x.kind); err != nil {
			t.Errorf("set %q: %v", x.rel, err)
		}
	}
	for _, x := range setBad {
		if err := CheckSetQuota(x.rel, x.kind); !errors.Is(err, ErrGrammar) {
			t.Errorf("set %q kind %d: %v", x.rel, x.kind, err)
		}
	}
	clearOK := []c{{"trash/" + op32, KindDir}, {"trash/" + op32 + "/" + b32, KindDir}, {staging, KindDir}}
	clearBad := []c{{"trash", KindDir}, {"trash/" + op32, KindFile}, {"vms/vm-1/" + b32, KindDir}, {"trash/" + op32 + "/" + b32 + "/x", KindDir}}
	for _, x := range clearOK {
		if err := CheckClearQuota(x.rel, x.kind); err != nil {
			t.Errorf("clear %q: %v", x.rel, err)
		}
	}
	for _, x := range clearBad {
		if err := CheckClearQuota(x.rel, x.kind); !errors.Is(err, ErrGrammar) {
			t.Errorf("clear %q kind %d: %v", x.rel, x.kind, err)
		}
	}
	for _, rel := range []string{"disk.raw", "disk.raw.part", "seed.iso", "seed.iso.part", "data-logs.raw", "data-a-1.raw.part"} {
		if err := CheckRelabel(staging+"/"+rel, KindFile, label.TypeVMImage); err != nil {
			t.Errorf("relabel %q: %v", rel, err)
		}
	}
	if err := CheckRelabel(staging, KindDir, label.TypeVMDir); err != nil {
		t.Errorf("relabel the staging directory: %v", err)
	}
	for _, x := range []c{
		{"vms/vm-1/" + b32, KindDir}, {"vms/vm-1/" + b32 + "/disk.raw", KindFile}, {staging + "/READY", KindFile},
		{staging + "/disk.raw", KindDir}, {staging, KindFile}, {staging + "/data-.raw", KindFile}, {staging + "/disk.raw.part.part", KindFile},
		{"trash/" + op32, KindDir}, {staging + "/../x", KindFile},
	} {
		typ := label.TypeVMImage
		if x.kind == KindDir {
			typ = label.TypeVMDir
		}
		if err := CheckRelabel(x.rel, x.kind, typ); !errors.Is(err, ErrGrammar) {
			t.Errorf("relabel %q kind %d: %v", x.rel, x.kind, err)
		}
	}
}

// TestFSLabelTypeFitsKind: a directory only takes the VM directory type and
// a file only the VM image type.
func TestFSLabelTypeFitsKind(t *testing.T) {
	for _, x := range []struct {
		rel  string
		kind uint32
		typ  label.Type
	}{
		{staging, KindDir, label.TypeVMImage}, {staging + "/disk.raw", KindFile, label.TypeVMDir},
		{staging, KindDir, label.TypeUnspecified}, {staging + "/disk.raw", KindFile, label.TypeUnspecified},
	} {
		if err := CheckRelabel(x.rel, x.kind, x.typ); !errors.Is(err, ErrGrammar) {
			t.Errorf("relabel %q kind %d type %s: %v", x.rel, x.kind, x.typ, err)
		}
	}
}

// TestFSProjectIDRange: only ids inside the configured range, never 0.
func TestFSProjectIDRange(t *testing.T) {
	p := config.ProjectIDs{Base: 1000, Count: 10, MaxBytesPerBinding: 1 << 40}
	for _, id := range []uint32{1000, 1009} {
		if err := CheckProjectID(p, id); err != nil {
			t.Errorf("id %d: %v", id, err)
		}
	}
	for _, id := range []uint32{0, 999, 1010, math.MaxUint32} {
		if err := CheckProjectID(p, id); !errors.Is(err, ErrRange) {
			t.Errorf("id %d: %v", id, err)
		}
	}
	if err := CheckProjectID(config.ProjectIDs{}, 1); !errors.Is(err, ErrUnconfigured) {
		t.Errorf("no range: %v", err)
	}
}

// TestFSQuotaBlocks: limits are in 512-byte blocks rounded up; zero (the
// kernel's unlimited), above the maximum and overflowing limits are
// refused.
func TestFSQuotaBlocks(t *testing.T) {
	p := config.ProjectIDs{Base: 1, Count: 1, MaxBytesPerBinding: math.MaxUint64}
	for in, want := range map[uint64]uint64{
		1: 1, 511: 1, 512: 1, 513: 2, 1 << 30: 1 << 21, math.MaxUint64 - 1023: math.MaxUint64/512 - 1,
		math.MaxUint64 - 511: math.MaxUint64 / 512,
	} {
		got, err := QuotaBlocks(p, in)
		if err != nil || got != want {
			t.Errorf("QuotaBlocks(%d) = %d, %v; want %d", in, got, err, want)
		}
	}
	for _, in := range []uint64{0, math.MaxUint64 - 510, math.MaxUint64} {
		if _, err := QuotaBlocks(p, in); !errors.Is(err, ErrRange) {
			t.Errorf("QuotaBlocks(%d): %v", in, err)
		}
	}
	p.MaxBytesPerBinding = 1 << 30
	if _, err := QuotaBlocks(p, 1<<30+1); !errors.Is(err, ErrRange) {
		t.Errorf("above the maximum: %v", err)
	}
	p.MaxBytesPerBinding = 0
	if _, err := QuotaBlocks(p, 1); !errors.Is(err, ErrUnconfigured) {
		t.Errorf("no maximum: %v", err)
	}
}

// TestFSParseUUID covers both spellings and the refusals.
func TestFSParseUUID(t *testing.T) {
	a, err := ParseUUID("01234567-89ab-cdef-0123-456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	b, err := ParseUUID("0123456789abcdef0123456789abcdef")
	if err != nil || a != b || a[0] != 0x01 || a[15] != 0xef {
		t.Fatalf("%x %x %v", a, b, err)
	}
	for _, s := range []string{"", "01234567-89ab-cdef-0123-456789abcdeF", "0123456789abcdef0123456789abcde", "01234567089ab-cdef-0123-456789abcdef",
		strings.Repeat("g", 32)} {
		if _, err := ParseUUID(s); err == nil {
			t.Errorf("ParseUUID(%q) accepted", s)
		}
	}
	if _, _, err := PoolIdentity(config.Pool{Name: "p", FSUUID: "01234567-89ab-cdef-0123-456789abcdef"}); !errors.Is(err, ErrUnconfigured) {
		t.Errorf("a pool without a marker UUID: %v", err)
	}
	if _, _, err := PoolIdentity(config.Pool{Name: "p", PoolUUID: b32}); !errors.Is(err, ErrUnconfigured) {
		t.Errorf("a pool without a filesystem UUID: %v", err)
	}
	fs, mk, err := PoolIdentity(config.Pool{Name: "p", FSUUID: "01234567-89ab-cdef-0123-456789abcdef", PoolUUID: op32})
	if err != nil || fs != a || mk == a {
		t.Errorf("PoolIdentity: %x %x %v", fs, mk, err)
	}
}

// TestFSLabelMap: the configuration's label parts become the label map.
func TestFSLabelMap(t *testing.T) {
	m := LabelMap(config.SELinux{User: "system_u", Role: "object_r", Sensitivity: "s0",
		Types: config.SELinuxTypes{VMImage: "img_t", VMDir: "dir_t"}, Categories: config.CategoryRange{Min: 3, Max: 900}})
	if !m.Configured() || m.CatMin != 3 || m.CatMax != 900 || m.VMDir != "dir_t" {
		t.Errorf("LabelMap = %+v", m)
	}
	if LabelMap(config.SELinux{Categories: config.CategoryRange{Max: 5000}}).Configured() {
		t.Error("an out-of-range category bound was accepted")
	}
}

// TestFSPoolIdentityZero: an all-zero UUID never identifies a pool.
func TestFSPoolIdentityZero(t *testing.T) {
	for _, p := range []config.Pool{
		{Name: "p", FSUUID: "00000000-0000-0000-0000-000000000000", PoolUUID: b32},
		{Name: "p", FSUUID: "01234567-89ab-cdef-0123-456789abcdef", PoolUUID: strings.Repeat("0", 32)},
	} {
		if _, _, err := PoolIdentity(p); !errors.Is(err, ErrUnconfigured) {
			t.Errorf("%+v: %v", p, err)
		}
	}
}
