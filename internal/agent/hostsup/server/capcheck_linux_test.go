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
	"testing"

	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/role"
)

// status renders a /proc/self/status fixture.
func status(inh, prm, eff, bnd, amb uint64, nnp, seccomp int) string {
	return fmt.Sprintf("Name:\tvrtg-helper\nUid:\t0\t0\t0\t0\nCapInh:\t%016x\nCapPrm:\t%016x\nCapEff:\t%016x\nCapBnd:\t%016x\nCapAmb:\t%016x\nNoNewPrivs:\t%d\nSeccomp:\t%d\nSeccomp_filters:\t1\n",
		inh, prm, eff, bnd, amb, nnp, seccomp)
}

// TestCapCheck: for each role, a helper starts only with bounding =
// permitted = its set, nothing inheritable or ambient, no securebits, root,
// no-new-privileges and a seccomp filter; the scope and vmm roles clear
// their effective set (checked again), the filesystem role keeps it.
func TestCapCheck(t *testing.T) {
	for _, r := range role.All() {
		want := role.CapMask(r)
		exact := func() CapState {
			s, err := ParseStatus([]byte(status(0, want, want, want, 0, 1, 2)))
			if err != nil {
				t.Fatal(err)
			}
			return s
		}
		// cleared simulates the kernel: clear() empties the effective set.
		run := func(start CapState, clearErr error, afterClear func(*CapState)) error {
			cur := start
			cleared := false
			_, err := SelfCheck(r,
				func() (CapState, error) { return cur, nil },
				func(prm uint64) error {
					if prm != want {
						t.Errorf("%s: clear asked to keep %#x", r, prm)
					}
					if clearErr != nil {
						return clearErr
					}
					cleared = true
					cur.Eff = 0
					if afterClear != nil {
						afterClear(&cur)
					}
					return nil
				})
			if err == nil && cleared == role.KeepsEffective(r) {
				t.Errorf("%s: cleared = %v", r, cleared)
			}
			return err
		}
		if err := run(exact(), nil, nil); err != nil {
			t.Errorf("%s exact: %v", r, err)
		}
		for _, tc := range []struct {
			name string
			mod  func(*CapState)
		}{
			{"extra cap in bounding", func(s *CapState) { s.Bnd |= 1 << 12 }},
			{"extra cap in permitted", func(s *CapState) { s.Prm |= 1 << 12; s.Eff |= 1 << 12 }},
			{"missing cap", func(s *CapState) { s.Bnd, s.Prm, s.Eff = s.Bnd&(s.Bnd-1), s.Prm&(s.Prm-1), s.Eff&(s.Eff-1) }},
			{"inheritable set", func(s *CapState) { s.Inh = 1 << 7 }},
			{"ambient set", func(s *CapState) { s.Amb = 1 << 7 }},
			{"securebits", func(s *CapState) { s.Securebits = 0x10 }},
			{"not root", func(s *CapState) { s.EUID = 564 }},
			{"no no-new-privileges", func(s *CapState) { s.NoNewPrivs = 0 }},
			{"no seccomp filter", func(s *CapState) { s.Seccomp = 0 }},
		} {
			s := exact()
			tc.mod(&s)
			if err := run(s, nil, nil); !errors.Is(err, ErrCapabilities) {
				t.Errorf("%s %s: %v, want ErrCapabilities", r, tc.name, err)
			}
		}
		if role.KeepsEffective(r) {
			s := exact()
			s.Eff = 0
			if err := run(s, nil, nil); !errors.Is(err, ErrCapabilities) {
				t.Errorf("%s: an empty effective set accepted: %v", r, err)
			}
			continue
		}
		if err := run(exact(), errors.New("EPERM"), nil); err == nil {
			t.Errorf("%s: a failed clear accepted", r)
		}
		if err := run(exact(), nil, func(s *CapState) { s.Eff = want }); !errors.Is(err, ErrCapabilities) {
			t.Errorf("%s: an effective set left after clearing accepted: %v", r, err)
		}
		if err := run(exact(), nil, func(s *CapState) { s.Prm = 0 }); !errors.Is(err, ErrCapabilities) {
			t.Errorf("%s: a permitted set lost while clearing accepted: %v", r, err)
		}
	}
	if _, err := SelfCheck(role.Unknown, func() (CapState, error) { return CapState{}, nil }, nil); err == nil {
		t.Error("unknown role accepted")
	}
}

// TestParseStatus refuses a status without a capability line.
func TestParseStatus(t *testing.T) {
	if _, err := ParseStatus([]byte("CapInh:\t0\n")); err == nil {
		t.Error("partial status accepted")
	}
	if _, err := ParseStatus([]byte(status(0, 1, 1, 1, 0, 1, 2) + "CapAmb:\tzz\n")); err == nil {
		t.Error("malformed status accepted")
	}
	s, err := ParseStatus([]byte(status(1, 2, 3, 4, 5, 1, 2)))
	if err != nil || s.Inh != 1 || s.Prm != 2 || s.Eff != 3 || s.Bnd != 4 || s.Amb != 5 || s.NoNewPrivs != 1 || s.Seccomp != 2 || s.SeccompFilters != 1 {
		t.Errorf("ParseStatus = %+v, %v", s, err)
	}
	// This process's own state is readable.
	if _, err := ReadCapState(); err != nil {
		t.Errorf("ReadCapState: %v", err)
	}
}
