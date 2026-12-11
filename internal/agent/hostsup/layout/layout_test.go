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

package layout

import (
	"errors"
	"strings"
	"testing"
	"testing/quick"
)

// TestLeafPathAllowList: a leaf is named only as helpers/<op32> or
// vms/<vm-uid>; the scope root, the anchor, the parents themselves and any
// traversal are refused.
func TestLeafPathAllowList(t *testing.T) {
	good := []struct {
		k      Kind
		name   string
		parent string
	}{
		{KindHelper, "0123456789abcdef0123456789abcdef", HelpersDir},
		{KindVM, "vm-1", VMsDir},
		{KindVM, strings.Repeat("a", 128), VMsDir},
	}
	for _, g := range good {
		p, n, err := LeafPath(g.k, g.name)
		if err != nil || p != g.parent || n != g.name {
			t.Errorf("LeafPath(%s, %q) = %q, %q, %v", g.k, g.name, p, n, err)
		}
	}
	bad := []struct {
		k    Kind
		name string
	}{
		{KindHelper, ""}, {KindHelper, "anchor"}, {KindHelper, "0123456789ABCDEF0123456789abcdef"},
		{KindHelper, "../0123456789abcdef0123456789abcd"}, {KindVM, ""}, {KindVM, ".."}, {KindVM, "."},
		{KindVM, "a/b"}, {KindVM, "Vm"}, {KindVM, strings.Repeat("a", 129)}, {KindVM, "a\x00"},
		{KindUnknown, "vm-1"}, {Kind(9), "vm-1"},
	}
	for _, b := range bad {
		if _, _, err := LeafPath(b.k, b.name); !errors.Is(err, ErrName) {
			t.Errorf("LeafPath(%s, %q) accepted", b.k, b.name)
		}
	}
}

// TestLeafPathProperty: for any kind and any name, LeafPath either refuses
// or returns one of the two leaf parents and a single path component that
// is neither "." nor "..".
func TestLeafPathProperty(t *testing.T) {
	f := func(k uint8, name string) bool {
		p, n, err := LeafPath(Kind(k%4), name)
		if err != nil {
			return true
		}
		if p != HelpersDir && p != VMsDir {
			return false
		}
		return n == name && n != "" && n != "." && n != ".." && !strings.ContainsAny(n, "/\x00")
	}
	if err := quick.Check(f, &quick.Config{MaxCount: 20000}); err != nil {
		t.Error(err)
	}
}

// TestWritableAllowList: only the listed control files are writable.
func TestWritableAllowList(t *testing.T) {
	for _, f := range []string{FileProcs, FileKill, FileSubtreeControl, FileMaxDescendants, FileMemoryMax, FilePidsMax, FileCPUWeight} {
		if !Writable(f) {
			t.Errorf("%s not writable", f)
		}
	}
	for _, f := range []string{FileEvents, FileControllers, "cgroup.freeze", "memory.oom.group", "../cgroup.kill", "cgroup.type", ""} {
		if Writable(f) {
			t.Errorf("%s writable", f)
		}
	}
	if !Readable(FileEvents) || Readable("io.stat") {
		t.Error("readable allow-list")
	}
}

// TestHelperLeafName: 16 bytes only, lower-case hex.
func TestHelperLeafName(t *testing.T) {
	n, err := HelperLeafName([]byte{0xab, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 0xff})
	if err != nil || n != "ab0102030405060708090a0b0c0d0eff" || !ValidName(KindHelper, n) {
		t.Errorf("HelperLeafName = %q, %v", n, err)
	}
	for _, b := range [][]byte{nil, make([]byte, 15), make([]byte, 17)} {
		if _, err := HelperLeafName(b); err == nil {
			t.Errorf("HelperLeafName(%d bytes) accepted", len(b))
		}
	}
}

// TestEscapePath matches systemd-escape --path.
func TestEscapePath(t *testing.T) {
	for in, want := range map[string]string{
		"/":                          "-",
		"//":                         "-",
		"/srv/vrtg/default":          "srv-vrtg-default",
		"/var/lib/virtrigaud-agent/": `var-lib-virtrigaud\x2dagent`,
		"/mnt/a b":                   `mnt-a\x20b`,
		"/.hidden/x.y":               `\x2ehidden-x.y`,
		"/a//b":                      "a-b",
		"/srv/é":                     `srv-\xc3\xa9`,
	} {
		if got := EscapePath(in); got != want {
			t.Errorf("EscapePath(%q) = %q, want %q", in, got, want)
		}
	}
	if MountUnit("/") != "" || MountUnit("/srv/vrtg/default") != "srv-vrtg-default.mount" {
		t.Error("MountUnit")
	}
}

// TestRoleWritable: each role writes only its own control files.
func TestRoleWritable(t *testing.T) {
	for _, f := range []string{FileProcs, FileKill, FileMemoryMax, FilePidsMax, FileCPUWeight} {
		if !VMMWritable(f) {
			t.Errorf("vmm cannot write %s", f)
		}
	}
	for _, f := range []string{FileSubtreeControl, FileMaxDescendants, FileEvents} {
		if VMMWritable(f) {
			t.Errorf("vmm may write %s", f)
		}
	}
	for _, f := range []string{FileProcs, FileSubtreeControl, FileMaxDescendants, FileKill} {
		if !ScopeWritable(f) {
			t.Errorf("scope cannot write %s", f)
		}
	}
	// The scope role writes memory.max only for vms/ (the memory budget of
	// every VM together).
	for _, f := range []string{FilePidsMax, FileCPUWeight, FileCPUMax, FileMemorySwapMax, FileEvents} {
		if ScopeWritable(f) {
			t.Errorf("scope may write %s", f)
		}
	}
}
