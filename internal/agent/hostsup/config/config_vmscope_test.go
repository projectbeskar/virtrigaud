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
	"errors"
	"testing"
)

// TestConfigVMScope: the VM scope section is optional; when present its
// mount point is a clean absolute path outside /run and its UUID is
// well-formed; a UUID without a mount point is refused.
func TestConfigVMScope(t *testing.T) {
	c, err := Parse(sample(t))
	if err != nil {
		t.Fatal(err)
	}
	if c.VMScope.StateMount != "/" {
		t.Errorf("the sample's state mount is %q", c.VMScope.StateMount)
	}
	without := edited(t, func(m map[string]any) { delete(m, "vmScope") })
	if c2, err := Parse(without); err != nil || c2.VMScope.StateMount != "" {
		t.Errorf("a configuration without vmScope: %v", err)
	}
	for name, v := range map[string]map[string]any{
		"relative":    {"stateMount": "var/lib", "stateFSUUID": ""},
		"unclean":     {"stateMount": "/var/lib/", "stateFSUUID": ""},
		"under run":   {"stateMount": "/run/state", "stateFSUUID": ""},
		"bad uuid":    {"stateMount": "/var/lib", "stateFSUUID": "ABC"},
		"uuid alone":  {"stateMount": "", "stateFSUUID": "01234567-89ab-cdef-0123-456789abcdef"},
		"unknown key": {"stateMount": "/", "other": 1},
	} {
		b := edited(t, func(m map[string]any) { m["vmScope"] = v })
		if _, err := Parse(b); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
	good := edited(t, func(m map[string]any) {
		m["vmScope"] = map[string]any{"stateMount": "/var/lib/virtrigaud-agent", "stateFSUUID": "01234567-89ab-cdef-0123-456789abcdef"}
	})
	c3, err := Parse(good)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(c3.Digest(), c.Digest()) {
		t.Error("the digest ignores the VM scope section")
	}
}

// TestConfigHiddenMounts: a pool or state mount under a directory the
// helpers' units hide or replace is refused with a clear reason.
func TestConfigHiddenMounts(t *testing.T) {
	for _, m := range []string{"/home/pool", "/root/x", "/tmp/pool", "/var/tmp/pool", "/home"} {
		b := edited(t, func(mm map[string]any) {
			pools, _ := mm["pools"].([]any)
			p, _ := pools[0].(map[string]any)
			p["mount"] = m
		})
		if _, err := Parse(b); !errors.Is(err, ErrInvalid) {
			t.Errorf("pool at %s accepted: %v", m, err)
		}
		b = edited(t, func(mm map[string]any) {
			mm["vmScope"] = map[string]any{"stateMount": m, "stateFSUUID": ""}
		})
		if _, err := Parse(b); !errors.Is(err, ErrInvalid) {
			t.Errorf("state mount at %s accepted: %v", m, err)
		}
	}
	b := edited(t, func(mm map[string]any) {
		mm["vmScope"] = map[string]any{"stateMount": "/homes", "stateFSUUID": ""}
	})
	if _, err := Parse(b); err != nil {
		t.Errorf("/homes refused: %v", err)
	}
}
