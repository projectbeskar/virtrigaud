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

package label

import (
	"errors"
	"slices"
	"testing"
)

func testMap() Map {
	return Map{User: "system_u", Role: "object_r", Sensitivity: "s0", VMImage: "vrtg_vm_image_t", VMDir: "vrtg_vm_dir_t", CatMin: 0, CatMax: 1023}
}

// TestRender: one canonical spelling, a range for adjacent categories and
// a list otherwise.
func TestRender(t *testing.T) {
	m := testMap()
	for _, c := range []struct {
		k    Key
		want string
	}{
		{Key{TypeVMImage, 5, 6}, "system_u:object_r:vrtg_vm_image_t:s0:c5.c6"},
		{Key{TypeVMImage, 5, 9}, "system_u:object_r:vrtg_vm_image_t:s0:c5,c9"},
		{Key{TypeVMDir, 0, 1023}, "system_u:object_r:vrtg_vm_dir_t:s0:c0,c1023"},
	} {
		got, err := c.k.Render(m)
		if err != nil || got != c.want {
			t.Errorf("Render(%v) = %q, %v; want %q", c.k, got, err, c.want)
		}
	}
}

// TestCheck: unknown types, unordered or out-of-range categories and an
// unconfigured map are refused.
func TestCheck(t *testing.T) {
	m := testMap()
	m.CatMin, m.CatMax = 10, 20
	for _, c := range []struct {
		k    Key
		want error
	}{
		{Key{TypeVMImage, 10, 20}, nil},
		{Key{TypeUnspecified, 10, 11}, ErrInvalid},
		{Key{Type(9), 10, 11}, ErrInvalid},
		{Key{TypeVMImage, 12, 12}, ErrInvalid},
		{Key{TypeVMImage, 13, 12}, ErrInvalid},
		{Key{TypeVMImage, 9, 12}, ErrOutOfRange},
		{Key{TypeVMImage, 12, 21}, ErrOutOfRange},
	} {
		err := c.k.Check(m)
		if (c.want == nil) != (err == nil) || (c.want != nil && !errors.Is(err, c.want)) {
			t.Errorf("Check(%v) = %v, want %v", c.k, err, c.want)
		}
	}
	for _, bad := range []func(*Map){
		func(m *Map) { m.User = "" }, func(m *Map) { m.Role = "" }, func(m *Map) { m.Sensitivity = "" },
		func(m *Map) { m.VMImage = "" }, func(m *Map) { m.VMDir = "" }, func(m *Map) { m.Sensitivity = "s0-s1" },
		func(m *Map) { m.CatMin, m.CatMax = 5, 4 }, func(m *Map) { m.CatMax = 1024 },
	} {
		mm := testMap()
		bad(&mm)
		if err := (Key{TypeVMImage, 1, 2}).Check(mm); !errors.Is(err, ErrUnconfigured) {
			t.Errorf("Check with %+v = %v, want ErrUnconfigured", mm, err)
		}
	}
}

// TestParse covers the category spellings and the refusals.
func TestParse(t *testing.T) {
	for in, want := range map[string][]uint16{
		"u:r:t:s0":                nil,
		"u:r:t:s0:c5,c6":          {5, 6},
		"u:r:t:s0:c5.c6":          {5, 6},
		"u:r:t:s0:c1.c3,c7":       {1, 2, 3, 7},
		"u:r:t:s0:c0,c1023\x00":   {0, 1023},
		"u:r:t:s15:c2,c4.c5,c900": {2, 4, 5, 900},
	} {
		c, err := Parse(in)
		if err != nil || !slices.Equal(c.Categories, want) || c.User != "u" || c.Type != "t" {
			t.Errorf("Parse(%q) = %+v, %v; want categories %v", in, c, err, want)
		}
	}
	for _, in := range []string{
		"", "u:r:t", "u:r:t:s0-s0:c1", "u:r:t:s0:c1,c1", "u:r:t:s0:c2,c1", "u:r:t:s0:c1.c1",
		"u:r:t:s0:c1.c3,c2", "u:r:t:s0:c1024", "u:r:t:s0:c", "u:r:t:s0:c1,", "U:r:t:s0", "u:r:t:x0", "u::t:s0",
		"u:r:t:s0:c01x",
	} {
		if _, err := Parse(in); !errors.Is(err, ErrInvalid) {
			t.Errorf("Parse(%q) = %v, want ErrInvalid", in, err)
		}
	}
}

// TestMatchAdjacentCategories: a pair of adjacent categories matches
// whichever spelling the kernel reports, which a string comparison of the
// rendered label would not.
func TestMatchAdjacentCategories(t *testing.T) {
	m := testMap()
	k := Key{TypeVMImage, 5, 6}
	for _, got := range []string{
		"system_u:object_r:vrtg_vm_image_t:s0:c5,c6",
		"system_u:object_r:vrtg_vm_image_t:s0:c5.c6",
		"system_u:object_r:vrtg_vm_image_t:s0:c5,c6\x00",
	} {
		if err := k.Match(m, got); err != nil {
			t.Errorf("Match(%q) = %v", got, err)
		}
	}
}

// TestMatchRefuses: every other part or category set is a mismatch.
func TestMatchRefuses(t *testing.T) {
	m := testMap()
	k := Key{TypeVMImage, 5, 9}
	for _, got := range []string{
		"staff_u:object_r:vrtg_vm_image_t:s0:c5,c9",
		"system_u:system_r:vrtg_vm_image_t:s0:c5,c9",
		"system_u:object_r:vrtg_vm_dir_t:s0:c5,c9",
		"system_u:object_r:vrtg_vm_image_t:s1:c5,c9",
		"system_u:object_r:vrtg_vm_image_t:s0:c5,c8",
		"system_u:object_r:vrtg_vm_image_t:s0:c5.c9",
		"system_u:object_r:vrtg_vm_image_t:s0:c5",
		"system_u:object_r:vrtg_vm_image_t:s0",
		"system_u:object_r:vrtg_vm_image_t:s0:c5,c9,c10",
		"garbage",
	} {
		if err := k.Match(m, got); !errors.Is(err, ErrMismatch) {
			t.Errorf("Match(%q) = %v, want ErrMismatch", got, err)
		}
	}
	if err := (Key{TypeVMImage, 9, 5}).Match(m, "system_u:object_r:vrtg_vm_image_t:s0:c5,c9"); err == nil {
		t.Error("a key with unordered categories matched")
	}
}

// FuzzParse: Parse never panics, and what it accepts has sorted, unique
// categories within range.
func FuzzParse(f *testing.F) {
	for _, s := range []string{"u:r:t:s0:c1.c3,c7", "u:r:t:s0", "u:r:t:s0:c1023", "a:b:c:s1:c0.c1023"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		c, err := Parse(s)
		if err != nil {
			return
		}
		for i, v := range c.Categories {
			if v > MaxCategory || (i > 0 && c.Categories[i-1] >= v) {
				t.Fatalf("Parse(%q) categories %v", s, c.Categories)
			}
		}
	})
}
