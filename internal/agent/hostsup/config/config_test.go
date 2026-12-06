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

package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"strings"
	"testing"

	"github.com/projectbeskar/virtrigaud/internal/agent/hostcheck"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostcheck/hostchecktest"
)

// samplePath is the shipped development sample.
const samplePath = "../../../../packaging/helper/helper.json"

// sample returns the shipped sample's bytes.
func sample(t *testing.T) []byte {
	t.Helper()
	b, err := os.ReadFile(samplePath)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// edited returns the sample with f applied to its decoded JSON object.
func edited(t *testing.T, f func(m map[string]any)) []byte {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(sample(t), &m); err != nil {
		t.Fatal(err)
	}
	f(m)
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// obj returns the nested object at key (an empty one when it is not an
// object, which the test then notices).
func obj(m map[string]any, key string) map[string]any {
	o, ok := m[key].(map[string]any)
	if !ok {
		return map[string]any{}
	}
	return o
}

// pool0 returns the first pool object.
func pool0(m map[string]any) map[string]any {
	l, ok := m["pools"].([]any)
	if !ok || len(l) == 0 {
		return map[string]any{}
	}
	o, ok := l[0].(map[string]any)
	if !ok {
		return map[string]any{}
	}
	return o
}

// TestConfigSample: the shipped sample parses, with disjoint ranges.
func TestConfigSample(t *testing.T) {
	c, err := Parse(sample(t))
	if err != nil {
		t.Fatal(err)
	}
	if c.Agent.UID != 564 || c.SignerUID != 565 || c.AnchorUID != 566 || c.SlotUIDs.Count == 0 || c.VMUIDs.Count == 0 {
		t.Errorf("sample = %+v", c)
	}
}

// TestConfigDisjointRanges: any overlap among the agent, signer and anchor
// ids and the slot and VM ranges is refused, and so is a root id.
func TestConfigDisjointRanges(t *testing.T) {
	for _, tc := range []struct {
		name string
		f    func(m map[string]any)
	}{
		{"agent in slots", func(m map[string]any) { m["slotUIDs"] = map[string]any{"base": 560, "count": 10} }},
		{"signer in VMs", func(m map[string]any) { m["vmUIDs"] = map[string]any{"base": 565, "count": 1} }},
		{"anchor equals signer", func(m map[string]any) { m["anchorUID"] = 565 }},
		{"agent equals anchor", func(m map[string]any) { obj(m, "agent")["uid"] = 566 }},
		{"slots overlap VMs", func(m map[string]any) {
			m["slotUIDs"] = map[string]any{"base": 1000100, "count": 16}
		}},
		{"slots end inside VMs", func(m map[string]any) {
			m["slotUIDs"] = map[string]any{"base": 999990, "count": 11}
		}},
		{"agent root", func(m map[string]any) { obj(m, "agent")["uid"] = 0 }},
		{"anchor root", func(m map[string]any) { m["anchorUID"] = 0 }},
		{"range from root", func(m map[string]any) { m["slotUIDs"] = map[string]any{"base": 0, "count": 16} }},
		{"range past 2^32", func(m map[string]any) { m["vmUIDs"] = map[string]any{"base": 4294967290, "count": 16} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Parse(edited(t, tc.f)); !errors.Is(err, ErrInvalid) {
				t.Errorf("Parse = %v, want ErrInvalid", err)
			}
		})
	}
	// Adjacent ranges do not overlap; an empty range is no range.
	ok := edited(t, func(m map[string]any) {
		m["slotUIDs"] = map[string]any{"base": 1000000 - 16, "count": 16}
		m["vmUIDs"] = map[string]any{"base": 1000000, "count": 0}
	})
	if _, err := Parse(ok); err != nil {
		t.Errorf("adjacent ranges refused: %v", err)
	}
}

// TestConfigUnknownKeys: an unknown key at any depth, trailing data, a wrong
// protocol version and malformed values are refused.
func TestConfigUnknownKeys(t *testing.T) {
	for _, tc := range []struct {
		name string
		b    []byte
	}{
		{"top level", edited(t, func(m map[string]any) { m["extra"] = 1 })},
		{"nested", edited(t, func(m map[string]any) { obj(m, "agent")["extra"] = 1 })},
		{"in a list", edited(t, func(m map[string]any) {
			pool0(m)["extra"] = 1
		})},
		{"trailing", append(sample(t), []byte(`{}`)...)},
		{"protocol", edited(t, func(m map[string]any) { m["protocolVersion"] = 2 })},
		{"no units", edited(t, func(m map[string]any) { obj(obj(m, "agent"), "units")["default"] = []any{} })},
		{"unit with a path", edited(t, func(m map[string]any) {
			obj(obj(m, "agent"), "units")["default"] = []any{"../x.service"}
		})},
		{"template unit", edited(t, func(m map[string]any) {
			obj(obj(m, "agent"), "units")["default"] = []any{"vrtg-agent@x.service"}
		})},
		{"shutdown units before VMs", edited(t, func(m map[string]any) {
			obj(obj(m, "agent"), "units")["shutdownKill"] = []any{"vrtg-vm-shutdown.service"}
		})},
		{"label with a space", edited(t, func(m map[string]any) { obj(m, "agent")["selinuxLabel"] = "a b" })},
		{"bad pool name", edited(t, func(m map[string]any) { pool0(m)["name"] = "A/B" })},
		{"bad fs uuid", edited(t, func(m map[string]any) { pool0(m)["fsUUID"] = "x" })},
		{"zero leaves", edited(t, func(m map[string]any) { obj(m, "leaves")["pidsMax"] = 0 })},
		{"category range", edited(t, func(m map[string]any) { obj(obj(m, "selinux"), "categories")["max"] = 2000 })},
		{"too large", bytes.Repeat([]byte(" "), MaxBytes+1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Parse(tc.b); err == nil {
				t.Error("accepted")
			}
		})
	}
}

// TestConfigPoolUnderRunRefused: a pool under /run or /var/run (hidden from
// the helpers) is refused, as is a duplicate or unclean mount point.
func TestConfigPoolUnderRunRefused(t *testing.T) {
	for _, mount := range []string{"/run", "/run/pool", "/var/run/pool", "/", "relative", "/srv/../run/x"} {
		b := edited(t, func(m map[string]any) { pool0(m)["mount"] = mount })
		if _, err := Parse(b); !errors.Is(err, ErrInvalid) {
			t.Errorf("mount %q: %v", mount, err)
		}
	}
	dup := edited(t, func(m map[string]any) {
		p := pool0(m)
		m["pools"] = []any{p, map[string]any{"name": "other", "mount": p["mount"], "fsUUID": "", "poolUUID": ""}}
	})
	if _, err := Parse(dup); !errors.Is(err, ErrInvalid) {
		t.Errorf("duplicate mount: %v", err)
	}
	if _, err := Parse(edited(t, func(m map[string]any) {
		pool0(m)["mount"] = "/srv/runner"
	})); err != nil {
		t.Errorf("/srv/runner refused: %v", err)
	}
}

// TestConfigRootOwned: the file is loaded only when it and every directory
// above it are root-owned, not group or other writable and not symbolic
// links.
func TestConfigRootOwned(t *testing.T) {
	healthy := func() *hostchecktest.Fake {
		f := &hostchecktest.Fake{Files: map[string]hostcheck.FileInfo{
			"/":                     {Mode: fs.ModeDir | 0o755},
			"/etc":                  {Mode: fs.ModeDir | 0o755},
			"/etc/virtrigaud":       {Mode: fs.ModeDir | 0o755},
			EtcPath:                 {Mode: 0o644},
			"/usr":                  {Mode: fs.ModeDir | 0o755},
			"/usr/share":            {Mode: fs.ModeDir | 0o755},
			"/usr/share/virtrigaud": {Mode: fs.ModeDir | 0o755},
			ImagePath:               {Mode: 0o644},
		}, Content: map[string][]byte{EtcPath: sample(t), ImagePath: sample(t)}}
		return f
	}
	f := healthy()
	if _, err := Load(f, EtcPath); err != nil {
		t.Fatalf("healthy: %v", err)
	}
	for _, tc := range []struct {
		name string
		f    func(f *hostchecktest.Fake)
	}{
		{"file not root", func(f *hostchecktest.Fake) { f.Files[EtcPath] = hostcheck.FileInfo{Mode: 0o644, UID: 564} }},
		{"file group writable", func(f *hostchecktest.Fake) { f.Files[EtcPath] = hostcheck.FileInfo{Mode: 0o664} }},
		{"file a symbolic link", func(f *hostchecktest.Fake) { f.Files[EtcPath] = hostcheck.FileInfo{Mode: fs.ModeSymlink | 0o777} }},
		{"directory not root", func(f *hostchecktest.Fake) {
			f.Files["/etc/virtrigaud"] = hostcheck.FileInfo{Mode: fs.ModeDir | 0o755, UID: 564}
		}},
		{"ancestor other writable", func(f *hostchecktest.Fake) { f.Files["/etc"] = hostcheck.FileInfo{Mode: fs.ModeDir | 0o757} }},
		{"missing", func(f *hostchecktest.Fake) { delete(f.Files, EtcPath) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := healthy()
			tc.f(f)
			if _, err := Load(f, EtcPath); err == nil {
				t.Error("accepted")
			}
		})
	}
	// Find prefers /etc and falls back to the image only when /etc has none.
	if p, err := Find(f, DefaultPaths); err != nil || p != EtcPath {
		t.Errorf("Find = %q, %v", p, err)
	}
	delete(f.Files, EtcPath)
	if p, err := Find(f, DefaultPaths); err != nil || p != ImagePath {
		t.Errorf("Find without /etc = %q, %v", p, err)
	}
	delete(f.Files, ImagePath)
	if _, err := Find(f, DefaultPaths); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Find with none: %v", err)
	}
}

// TestConfigDigestStable: the digest does not depend on the pool order or
// on formatting, and changes with any field.
func TestConfigDigestStable(t *testing.T) {
	two := func(first, second string) []byte {
		return edited(t, func(m map[string]any) {
			m["pools"] = []any{
				map[string]any{"name": first, "mount": "/srv/" + first, "fsUUID": "", "poolUUID": ""},
				map[string]any{"name": second, "mount": "/srv/" + second, "fsUUID": "", "poolUUID": ""},
			}
		})
	}
	a, err := Parse(two("a", "b"))
	if err != nil {
		t.Fatal(err)
	}
	b, err := Parse(two("b", "a"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(a.Digest(), b.Digest()) || len(a.Digest()) != 32 {
		t.Error("digest depends on the pool order")
	}
	s1, _ := Parse(sample(t))
	s2, err := Parse([]byte(strings.ReplaceAll(string(sample(t)), "\n", "\n\n  ")))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(s1.Digest(), s2.Digest()) {
		t.Error("digest depends on formatting")
	}
	for _, f := range []func(m map[string]any){
		func(m map[string]any) { m["slots"] = 15 },
		func(m map[string]any) { obj(m, "helperLabels")["vmm"] = "x" },
		func(m map[string]any) { obj(m, "leaves")["pidsMax"] = 63 },
	} {
		c, err := Parse(edited(t, f))
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Equal(c.Digest(), s1.Digest()) {
			t.Error("a changed field kept the digest")
		}
	}
}

// TestConfigPoolUUIDForms: a pool's marker UUID is accepted as the marker
// writes it (32 hex digits) or as a dashed UUID, lower case only; the
// filesystem UUID is a dashed UUID.
func TestConfigPoolUUIDForms(t *testing.T) {
	for _, u := range []string{"0123456789abcdef0123456789abcdef", "01234567-89ab-cdef-0123-456789abcdef", ""} {
		if _, err := Parse(edited(t, func(m map[string]any) { pool0(m)["poolUUID"] = u })); err != nil {
			t.Errorf("poolUUID %q refused: %v", u, err)
		}
	}
	for _, u := range []string{"0123456789ABCDEF0123456789ABCDEF", "0123456789abcdef0123456789abcde", "x"} {
		if _, err := Parse(edited(t, func(m map[string]any) { pool0(m)["poolUUID"] = u })); !errors.Is(err, ErrInvalid) {
			t.Errorf("poolUUID %q: %v", u, err)
		}
	}
	if _, err := Parse(edited(t, func(m map[string]any) { pool0(m)["fsUUID"] = "0123456789abcdef0123456789abcdef" })); !errors.Is(err, ErrInvalid) {
		t.Errorf("an undashed fsUUID was accepted: %v", err)
	}
}

// TestConfigZeroUUIDRefused: an all-zero filesystem or marker UUID is a
// misconfiguration, never an identity.
func TestConfigZeroUUIDRefused(t *testing.T) {
	for key, u := range map[string]string{
		"fsUUID": "00000000-0000-0000-0000-000000000000", "poolUUID": "00000000000000000000000000000000",
	} {
		if _, err := Parse(edited(t, func(m map[string]any) { pool0(m)[key] = u })); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s %q: %v", key, u, err)
		}
	}
}

// TestConfigPoolHiddenDirsRefused: a pool under a directory the helper
// units hide or replace (home directories, temporary directories, the
// kernel file systems) is refused; similar names outside them are not.
func TestConfigPoolHiddenDirsRefused(t *testing.T) {
	for _, mount := range []string{"/home", "/home/pool", "/root/pool", "/tmp/pool", "/var/tmp/pool", "/proc/x", "/sys/fs/x", "/dev/shm/pool", "/run/user/1000/pool"} {
		if _, err := Parse(edited(t, func(m map[string]any) { pool0(m)["mount"] = mount })); !errors.Is(err, ErrInvalid) {
			t.Errorf("mount %q: %v", mount, err)
		}
	}
	for _, mount := range []string{"/homes/pool", "/srv/tmp", "/var/lib/vrtg/pool", "/devices"} {
		if _, err := Parse(edited(t, func(m map[string]any) { pool0(m)["mount"] = mount })); err != nil {
			t.Errorf("mount %q refused: %v", mount, err)
		}
	}
}

// TestConfigMaxBytesPerBindingCapped: the per-binding limit is at most
// 2^60 bytes, below what the kernel's quota formats accept.
func TestConfigMaxBytesPerBindingCapped(t *testing.T) {
	ok := edited(t, func(m map[string]any) { obj(m, "projectIDs")["maxBytesPerBinding"] = uint64(MaxBytesPerBinding) })
	if _, err := Parse(ok); err != nil {
		t.Errorf("2^60 refused: %v", err)
	}
	bad := edited(t, func(m map[string]any) { obj(m, "projectIDs")["maxBytesPerBinding"] = uint64(MaxBytesPerBinding) + 1 })
	if _, err := Parse(bad); !errors.Is(err, ErrInvalid) {
		t.Errorf("2^60+1: %v", err)
	}
}
