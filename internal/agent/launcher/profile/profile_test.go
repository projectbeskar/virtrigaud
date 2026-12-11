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

package profile

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"testing"
)

func base() Profile { return All()[0] }

// TestGeneratorRefusals: a capability, an empty allow-list, a duplicate
// syscall and an allowed execve are refused, as are the other shapes the
// launcher must never be compiled with.
func TestGeneratorRefusals(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(p *Profile)
		want   error
		substr string
	}{
		{"capability", func(p *Profile) { p.Caps = []string{"CAP_SYS_ADMIN"} }, ErrCapability, ""},
		{"empty allow-list", func(p *Profile) { p.Allow = nil }, ErrEmptyAllowList, ""},
		{"duplicate syscall", func(p *Profile) { p.Allow = append(p.Allow, Rule{Syscall: "read"}) }, ErrDuplicateSyscall, ""},
		{"execve allowed", func(p *Profile) { p.Allow = append(p.Allow, Rule{Syscall: "execve"}) }, ErrExecveAllowed, ""},
		{"denied call allowed", func(p *Profile) { p.Allow = append(p.Allow, Rule{Syscall: "socket"}) }, nil, "denied"},
		{"clone3 listed", func(p *Profile) { p.Allow = append(p.Allow, Rule{Syscall: "clone3"}) }, nil, "ENOSYS"},
		{"unknown syscall", func(p *Profile) { p.Allow = append(p.Allow, Rule{Syscall: "frobnicate"}) }, nil, "unknown syscall"},
		{"unconditional write", func(p *Profile) {
			for i := range p.Allow {
				if p.Allow[i].Syscall == "write" {
					p.Allow[i].AnyOf = nil
				}
			}
		}, nil, "write must name"},
		{"conditional clone", func(p *Profile) {
			for i := range p.Allow {
				if p.Allow[i].Syscall == "clone" {
					p.Allow[i].AnyOf = []Match{{{Arg: 0, Value: 0}}}
				}
			}
		}, nil, "no conditions"},
		{"argument index", func(p *Profile) {
			p.Allow = append(p.Allow, Rule{Syscall: "lseek", AnyOf: []Match{{{Arg: 6}}}})
		}, nil, "argument index"},
		{"low32 value with high bits", func(p *Profile) {
			p.Allow = append(p.Allow, Rule{Syscall: "lseek", AnyOf: []Match{{{Arg: 0, Value: 1 << 33, Low32: true}}}})
		}, nil, "outside its mask"},
		{"no digest", func(p *Profile) { p.Workload = Workload{Path: "/usr/bin/x"} }, nil, "digest"},
		{"bad digest", func(p *Profile) { p.Workload = Workload{Path: "/usr/bin/x", Digests: []string{"abc"}} }, nil, "SHA-256"},
		{"relative path", func(p *Profile) { p.Workload.Path = "bin/x" }, nil, "absolute"},
		{"build digest in a release profile", func(p *Profile) { p.Dev, p.TestOnly = false, false }, nil, "development"},
		{"unknown build digest", func(p *Profile) { p.Workload.BuildDigest = "nope" }, nil, "unknown build-supplied digest"},
		{"groups", func(p *Profile) { p.Groups = []uint32{36} }, nil, "groups"},
		{"Landlock on a pipe", func(p *Profile) { p.FDs = []FD{{Kind: FDPipe, Landlock: RightReadFile}} }, nil, "regular files"},
		{"Landlock dir right on a file", func(p *Profile) { p.FDs = []FD{{Kind: FDRegular, Landlock: RightReadDir}} }, nil, "regular files"},
		{"too many fds", func(p *Profile) { p.FDs = make([]FD, MaxProfileFDs+1) }, nil, "at most"},
		{"argv slot unknown", func(p *Profile) { p.Argv = append(p.Argv, Arg{Slot: "nope"}) }, nil, "unknown slot"},
		{"rlimit from an enum", func(p *Profile) { p.Rlimits = []Rlimit{{Resource: RlimitAS, Slot: "mode"}} }, nil, "decimal slot"},
		{"reserved slot name", func(p *Profile) { p.Slots = append(p.Slots, Slot{Name: "profile", Type: SlotDecimal}) }, nil, "slot name"},
		{"execveat listed", func(p *Profile) { p.Allow = append(p.Allow, Rule{Syscall: "execveat"}) }, nil, "execveat may not"},
		{"memfd_create without a justification", func(p *Profile) { p.Allow = append(p.Allow, Rule{Syscall: "memfd_create"}) }, ErrMemfdCreate, ""},
		{"no Landlock in a release profile", func(p *Profile) {
			p.Dev, p.TestOnly = false, false
			p.Workload = Workload{Path: "/usr/bin/x", Digests: []string{strings.Repeat("00", 32)}}
		}, ErrLandlockRequired, ""},
		{"no Landlock without a reason", func(p *Profile) { p.Landlock.OptOut = "" }, ErrLandlockRequired, ""},
		{"argv longer than the launcher holds", func(p *Profile) {
			for len(p.Argv) <= MaxArgv {
				p.Argv = append(p.Argv, Arg{Literal: "x"})
			}
		}, nil, "argv template"},
		{"more slots than the launcher holds", func(p *Profile) {
			for i := len(p.Slots); i <= MaxSlots; i++ {
				p.Slots = append(p.Slots, Slot{Name: fmt.Sprintf("s%d", i), Type: SlotDecimal, Max: 1})
			}
		}, nil, "slots"},
		{"argv overflowing the buffer", func(p *Profile) { p.Argv = append(p.Argv, Arg{Literal: strings.Repeat("a", MaxArgvBytes)}) }, nil, "bytes"},
		{"env truncating its count", func(p *Profile) {
			for len(p.Env) < MaxTableCount {
				p.Env = append(p.Env, "A=1")
			}
		}, nil, "env entries"},
		{"digests truncating their count", func(p *Profile) {
			p.Workload = Workload{Path: "/usr/bin/x"}
			for len(p.Workload.Digests) <= MaxTableCount {
				p.Workload.Digests = append(p.Workload.Digests, strings.Repeat("00", 32))
			}
		}, nil, "digests"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := base()
			tc.mutate(&p)
			err := Validate(&p)
			if err == nil {
				t.Fatal("accepted")
			}
			if tc.want != nil && !errors.Is(err, tc.want) {
				t.Fatalf("%v, want %v", err, tc.want)
			}
			if tc.substr != "" && !strings.Contains(err.Error(), tc.substr) {
				t.Fatalf("%v, want %q", err, tc.substr)
			}
			if _, perr := Policy(&p); perr == nil {
				t.Fatal("Policy accepted a refused profile")
			}
		})
	}
}

// TestAllProfilesValid: every shipped and test profile validates, and only
// the selftest, qemu-img and cloud-hypervisor profiles outside the test
// build.
func TestAllProfilesValid(t *testing.T) {
	ids := map[uint16]bool{}
	for _, p := range All() {
		if err := Validate(&p); err != nil {
			t.Fatal(err)
		}
		if ids[p.ID] {
			t.Fatalf("duplicate id %d", p.ID)
		}
		ids[p.ID] = true
		if !p.TestOnly && p.Name != "selftest" && p.Name != "qemu-img-info" && p.Name != "qemu-img-convert" && p.Name != "cloud-hypervisor" {
			t.Fatalf("profile %s outside the test build", p.Key())
		}
		if !p.Dev {
			t.Fatalf("profile %s is not a development profile", p.Key())
		}
	}
}

// TestPolicyInvariants: whatever the profile, the merged policy denies the
// denied set, fails clone3 and openat2 with ENOSYS, allows execveat, and
// allows write on the report fd.
func TestPolicyInvariants(t *testing.T) {
	for _, p := range All() {
		pol, err := Policy(&p)
		if err != nil {
			t.Fatal(err)
		}
		ev := func(name string, args ...uint64) Verdict {
			var a [6]uint64
			copy(a[:], args)
			return Evaluate(pol, Arch, Syscalls[name], a)
		}
		for _, name := range Denied {
			if name == "prctl" {
				continue
			}
			if v := ev(name); v != Errno(EPERM) {
				t.Errorf("%s: %s is %v", p.Key(), name, v)
			}
		}
		if ev("clone3") != Errno(ENOSYS) || ev("openat2") != Errno(ENOSYS) {
			t.Errorf("%s: clone3/openat2", p.Key())
		}
		if ev("execveat", WorkloadFD, 0, 0, 0, ATEmptyPath) != Allow || ev("write", ReportFD) != Allow || ev("fcntl", 0, FGetFD) != Allow {
			t.Errorf("%s: launcher calls not allowed", p.Key())
		}
		if ev("execveat", 3, 0, 0, 0, ATEmptyPath) != Errno(EPERM) || ev("execveat", WorkloadFD) != Errno(EPERM) ||
			ev("execveat", minus1, 0, 0, 0, 0) != Errno(EPERM) {
			t.Errorf("%s: execveat other than the launcher's own exec", p.Key())
		}
		if ev("memfd_create") != Errno(ENOSYS) {
			t.Errorf("%s: memfd_create", p.Key())
		}
		if ev("prctl", 3) != Errno(EPERM) {
			t.Errorf("%s: prctl other than PR_SET_NAME", p.Key())
		}
		if Evaluate(pol, 0x40000003, Syscalls["read"], [6]uint64{}) != Kill ||
			Evaluate(pol, Arch, Syscalls["read"]|X32Bit, [6]uint64{}) != Kill {
			t.Errorf("%s: arch or x32 not killed", p.Key())
		}
	}
}

func TestExecFailDigest(t *testing.T) {
	sum := sha256.Sum256([]byte(ExecFailContent))
	if hex.EncodeToString(sum[:]) != ExecFailSHA256 {
		t.Fatal("ExecFailSHA256 does not match ExecFailContent")
	}
}
