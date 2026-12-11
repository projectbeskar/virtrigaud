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
	"reflect"
	"strconv"
	"strings"
	"testing"
)

// chProfile returns the compiled-in cloud-hypervisor profile.
func chProfile(t *testing.T, name string) Profile {
	t.Helper()
	for _, p := range All() {
		if p.Name == name {
			return p
		}
	}
	t.Fatalf("no profile %s", name)
	return Profile{}
}

// renderArgv renders an argv template as the launcher does.
func renderArgv(p Profile, vals map[string]string) []string {
	var out []string
	for _, a := range p.Argv {
		s := a.Literal
		if a.Slot != "" {
			s += vals[a.Slot] + a.Suffix
		}
		out = append(out, s)
	}
	return out
}

// TestCloudHypervisorProfileShape: the VMM runs the build-pinned static
// release as the VM's uid with the kvm group, the API socket, root disk and
// seed descriptors and the launcher-verified firmware, Landlock required
// with /dev/kvm and /dev/urandom its only paths, its own filters stacked,
// and no network device.
func TestCloudHypervisorProfileShape(t *testing.T) {
	p := chProfile(t, "cloud-hypervisor")
	if p.TestOnly || !p.Dev || p.ID != IDCloudHypervisor || p.UIDSource != UIDVM || p.Group != GroupKVM || len(p.Groups) != 0 ||
		len(p.Caps) != 0 || len(p.Env) != 0 || p.StackedFilter == "" || !p.Landlock.Required {
		t.Fatalf("profile fields %+v", p)
	}
	if !reflect.DeepEqual(p.Workload, Workload{Path: CloudHypervisorPath, BuildDigest: CloudHypervisorBuildDigest}) {
		t.Fatalf("workload %+v", p.Workload)
	}
	wantFDs := []FD{
		{Kind: FDSocket, Access: AccessReadWrite},
		{Kind: FDDirectory, Access: AccessRead, Landlock: RightReadFile | RightWriteFile},
	}
	if !reflect.DeepEqual(p.FDs, wantFDs) {
		t.Fatalf("fds %+v", p.FDs)
	}
	if len(p.Assets) != 1 || p.Assets[0].Path != CloudHypervisorFirmwarePath || p.Assets[0].BuildDigest != CloudHypervisorFirmwareBuildDigest ||
		p.Assets[0].Landlock != RightReadFile || FirstProfileFD+len(p.FDs) != CloudHypervisorFirmwareFD {
		t.Fatalf("assets %+v", p.Assets)
	}
	wantPaths := []PathRule{{Path: "/dev/kvm", Rights: RightReadFile | RightWriteFile | RightIoctlDev}, {Path: "/dev/urandom", Rights: RightReadFile}}
	if !reflect.DeepEqual(p.Landlock.Paths, wantPaths) {
		t.Fatalf("Landlock paths %+v", p.Landlock.Paths)
	}
	got := strings.Join(renderArgv(p, map[string]string{"vcpus": "2", "memory-mib": "2048"}), " ")
	// The VM is configured through the API: the command line names the
	// API socket descriptor and nothing else.
	want := "cloud-hypervisor --api-socket fd=3"
	if got != want {
		t.Fatalf("argv\n got %s\nwant %s", got, want)
	}
	if strings.Contains(got, "--net") || strings.Contains(got, "tap") {
		t.Fatal("the profile names a network device")
	}
}

// TestCloudHypervisorRlimits: the limits as the launcher computes them,
// including the slot-derived ones, and no CPU limit.
func TestCloudHypervisorRlimits(t *testing.T) {
	p := chProfile(t, "cloud-hypervisor")
	slots := map[string]uint64{"vcpus": 4, "memory-mib": 2048}
	got := map[Resource]uint64{}
	for _, r := range p.Rlimits {
		v, ok := RlimitValue(r, slots[r.Slot])
		if !ok {
			t.Fatalf("rlimit %d overflows", r.Resource)
		}
		got[r.Resource] = v
	}
	want := map[Resource]uint64{
		RlimitFSIZE: MaxCloudHypervisorFileBytes, RlimitCORE: 0, RlimitNPROC: 4 + CloudHypervisorNPROCOverhead,
		RlimitNOFILE: CloudHypervisorNOFILE, RlimitMEMLOCK: 0, RlimitAS: 2048<<20 + CloudHypervisorASOverhead,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("rlimits %v, want %v", got, want)
	}
	for _, r := range p.Rlimits {
		if s := slotNamed(p, r.Slot); r.Slot != "" {
			if _, ok := RlimitValue(r, s.Max); !ok {
				t.Fatalf("rlimit %d overflows at the slot's maximum", r.Resource)
			}
		}
	}
}

func slotNamed(p Profile, name string) Slot {
	for _, s := range p.Slots {
		if s.Name == name {
			return s
		}
	}
	return Slot{}
}

// TestRlimitValue: the limit arithmetic never wraps.
func TestRlimitValue(t *testing.T) {
	cases := []struct {
		r    Rlimit
		slot uint64
		want uint64
		ok   bool
	}{
		{Rlimit{Value: 7}, 99, 7, true},
		{Rlimit{Slot: "s"}, 5, 5, true},
		{Rlimit{Slot: "s", Value: 3}, 5, 8, true},
		{Rlimit{Slot: "s", Shift: 20, Value: 1}, 2, 2<<20 + 1, true},
		{Rlimit{Slot: "s", Shift: 1}, 1 << 63, 0, false},
		{Rlimit{Slot: "s", Value: 2}, ^uint64(0) - 1, 0, false},
		{Rlimit{Slot: "s", Shift: MaxRlimitShift + 1}, 1, 0, false},
	}
	for i, c := range cases {
		got, ok := RlimitValue(c.r, c.slot)
		if got != c.want || ok != c.ok {
			t.Errorf("case %d: %d %v, want %d %v", i, got, ok, c.want, c.ok)
		}
	}
}

// TestCloudHypervisorTestCopy: the test-only copy has the profile's filter
// policy, slots, argv, limits and descriptors; only its workload, firmware
// and /dev/kvm rule differ (it never runs a VMM).
func TestCloudHypervisorTestCopy(t *testing.T) {
	p, c := chProfile(t, "cloud-hypervisor"), chProfile(t, "cloud-hypervisor"+CloudHypervisorTestSuffix)
	if !c.TestOnly || c.Workload.Path != ExecFailPath {
		t.Fatalf("test copy %+v", c)
	}
	pp, err := Policy(&p)
	if err != nil {
		t.Fatal(err)
	}
	cp, err := Policy(&c)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(pp, cp) {
		t.Fatal("the test copy's filter policy differs from the profile's")
	}
	if !reflect.DeepEqual(p.FDs, c.FDs) || !reflect.DeepEqual(p.Slots, c.Slots) || !reflect.DeepEqual(p.Argv, c.Argv) ||
		!reflect.DeepEqual(p.Rlimits, c.Rlimits) || p.Group != c.Group || p.UIDSource != c.UIDSource {
		t.Fatal("the test copy differs beyond its workload, firmware and /dev/kvm rule")
	}
	sum := sha256.Sum256([]byte(CloudHypervisorTestFirmware))
	if hex.EncodeToString(sum[:]) != CloudHypervisorTestFirmwareSHA256 {
		t.Fatal("CloudHypervisorTestFirmwareSHA256 does not match its content")
	}
	for _, d := range []string{CloudHypervisorReleaseSHA256, CloudHypervisorFirmwareSHA256} {
		if b, err := hex.DecodeString(d); err != nil || len(b) != 32 {
			t.Fatalf("pin %q is not a SHA-256", d)
		}
	}
}

// TestStackedFilterPolicy: only a profile with StackedFilter may install a
// filter of its own, and then only SECCOMP_SET_MODE_FILTER with no flags,
// with the prctl calls that go with it; every other profile keeps seccomp
// denied and prctl limited to PR_SET_NAME.
func TestStackedFilterPolicy(t *testing.T) {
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
		stacked := p.StackedFilter != ""
		allowIf := func(cond bool) Verdict {
			if cond {
				return Allow
			}
			return Errno(EPERM)
		}
		checks := []struct {
			name string
			got  Verdict
			want Verdict
		}{
			{"seccomp filter", ev("seccomp", SeccompSetModeFilter, 0, 0), allowIf(stacked)},
			{"seccomp tsync", ev("seccomp", SeccompSetModeFilter, 1, 0), Errno(EPERM)},
			{"seccomp listener", ev("seccomp", SeccompSetModeFilter, 8, 0), Errno(EPERM)},
			{"seccomp log", ev("seccomp", SeccompSetModeFilter, 2, 0), Errno(EPERM)},
			{"seccomp strict", ev("seccomp", 0, 0, 0), Errno(EPERM)},
			{"seccomp notif sizes", ev("seccomp", 3, 0, 0), Errno(EPERM)},
			{"prctl nnp", ev("prctl", PRSetNoNewPrivs, 1), allowIf(stacked)},
			{"prctl nnp 0", ev("prctl", PRSetNoNewPrivs, 0), Errno(EPERM)},
			{"prctl get nnp", ev("prctl", PRGetNoNewPrivs), allowIf(stacked)},
			{"prctl get name", ev("prctl", PRGetName), allowIf(stacked)},
			{"prctl seccomp", ev("prctl", 22, 2), Errno(EPERM)},
		}
		for _, c := range checks {
			// A profile that lists no prctl and stacks nothing still denies
			// it (the Denied set).
			if c.got != c.want {
				t.Errorf("%s: %s is %v, want %v", p.Key(), c.name, c.got, c.want)
			}
		}
	}
}

// TestValidateCloudHypervisorRefusals: what the generator refuses of the
// new profile fields.
func TestValidateCloudHypervisorRefusals(t *testing.T) {
	cases := []struct {
		name   string
		mod    func(p *Profile)
		substr string
	}{
		{"kvm group on a slot workload", func(p *Profile) { p.UIDSource = UIDHelperSlot; p.StackedFilter = "" }, "kvm group"},
		{"unknown group source", func(p *Profile) { p.Group = 9 }, "group source"},
		{"literal group", func(p *Profile) { p.Groups = []uint32{36} }, "literal"},
		{"socket with Landlock", func(p *Profile) { p.FDs[0].Landlock = RightReadFile }, "socket"},
		{"read-only socket", func(p *Profile) { p.FDs[0].Access = AccessRead }, "socket"},
		{"writable directory", func(p *Profile) { p.FDs[1].Access = AccessReadWrite }, "directory"},
		{"directory rule that creates", func(p *Profile) { p.FDs[1].Landlock |= 1 << 8 }, "directory"},
		{"directory rule that truncates", func(p *Profile) { p.FDs[1].Landlock |= RightTruncate }, "directory"},
		{"directory rule that executes", func(p *Profile) { p.FDs[1].Landlock |= RightExecute }, "directory"},
		{"directory rule that lists", func(p *Profile) { p.FDs[1].Landlock |= RightReadDir }, "directory"},
		{"unknown fd kind", func(p *Profile) { p.FDs[0].Kind = 9 }, "unknown kind"},
		{"asset without digest", func(p *Profile) { p.Assets[0].BuildDigest = "" }, "digest"},
		{"asset with both digests", func(p *Profile) { p.Assets[0].Digests = []string{strings.Repeat("00", 32)} }, "digest"},
		{"asset bad digest", func(p *Profile) {
			p.Assets[0] = Asset{Name: "f", Path: "/x", Digests: []string{"ab"}, Landlock: RightReadFile}
		}, "SHA-256"},
		{"asset unknown build digest", func(p *Profile) { p.Assets[0].BuildDigest = "nope" }, "unknown build-supplied"},
		{"asset writable", func(p *Profile) { p.Assets[0].Landlock |= RightWriteFile }, "read only"},
		{"asset without rule", func(p *Profile) { p.Assets[0].Landlock = 0 }, "read only"},
		{"asset relative path", func(p *Profile) { p.Assets[0].Path = "x" }, "absolute"},
		{"asset duplicate name", func(p *Profile) { p.Assets = append(p.Assets, p.Assets[0]) }, "asset name"},
		{"too many assets", func(p *Profile) {
			for i := 0; i <= MaxAssets; i++ {
				p.Assets = append(p.Assets, Asset{Name: "a" + strconv.Itoa(i), Path: "/x", BuildDigest: CloudHypervisorFirmwareBuildDigest, Landlock: RightReadFile})
			}
		}, "at most"},
		{"asset build digest in a release profile", func(p *Profile) {
			p.Dev = false
			p.Workload = Workload{Path: "/usr/bin/x", Digests: []string{strings.Repeat("00", 32)}}
		}, "development"},
		{"fds and assets over the bound", func(p *Profile) {
			for len(p.FDs) < MaxProfileFDs {
				p.FDs = append(p.FDs, FD{Kind: FDPipe, Access: AccessWrite})
			}
		}, "at most"},
		{"suffix without slot", func(p *Profile) { p.Argv = append(p.Argv, Arg{Literal: "x", Suffix: "M"}) }, "suffix"},
		{"suffix not a unit", func(p *Profile) { p.Argv = append(p.Argv, Arg{Literal: "x=", Slot: "vcpus", Suffix: ",a"}) }, "suffix"},
		{"shift without slot", func(p *Profile) { p.Rlimits[0].Shift = 1 }, "shift without a slot"},
		{"rlimit overflow at the slot maximum", func(p *Profile) {
			p.Rlimits = append(p.Rlimits, Rlimit{Resource: RlimitCPU, Slot: "memory-mib", Shift: 40, Value: ^uint64(0) - 1})
		}, "overflows"},
		{"stacked filter on a slot workload", func(p *Profile) { p.UIDSource = UIDHelperSlot; p.Group = GroupNone }, "stacks"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := cloudHypervisorProfile()
			tc.mod(&p)
			err := Validate(&p)
			if err == nil || !strings.Contains(err.Error(), tc.substr) {
				t.Fatalf("%v, want %q", err, tc.substr)
			}
		})
	}
	if p := cloudHypervisorProfile(); Validate(&p) != nil {
		t.Fatal("the profile itself is refused")
	}
}

// TestKVMIoctlsMatchKernelEncoding: every KVM request is a KVMIO (0xae)
// request, and none of the refused families slipped in.
func TestKVMIoctlsMatchKernelEncoding(t *testing.T) {
	refused := map[uint64]string{0x40a0ae49: "SET_USER_MEMORY_REGION2", 0xc040aed4: "CREATE_GUEST_MEMFD", 0x4010ae42: "GET_DIRTY_LOG",
		0xc00caee0: "CREATE_DEVICE", 0x4048ae9b: "SET_GUEST_DEBUG", 0xc008aeba: "MEMORY_ENCRYPT_OP", 0xc018ae85: "TRANSLATE"}
	for name, v := range KVMIoctls {
		if (v>>8)&0xff != 0xae {
			t.Errorf("%s %#x is not a KVMIO request", name, v)
		}
		if r, ok := refused[v]; ok {
			t.Errorf("%s is the refused %s", name, r)
		}
	}
}

// TestCloudHypervisorNoWritableLocation: Landlock is required and its rules
// grant writing only to existing files beneath the binding directory and to
// /dev/kvm; nothing anywhere may be created, removed, renamed, linked or
// truncated (no /tmp, no /dev/shm), the firmware and /dev/urandom are read
// only, and nothing but the workload may be executed.
func TestCloudHypervisorNoWritableLocation(t *testing.T) {
	p := chProfile(t, "cloud-hypervisor")
	if !p.Landlock.Required {
		t.Fatal("Landlock is optional")
	}
	const creating = Rights(1<<4 | 1<<5 | 1<<6 | 1<<7 | 1<<8 | 1<<9 | 1<<10 | 1<<11 | 1<<12 | 1<<13) // REMOVE_* .. REFER
	check := func(what string, r Rights, mayWrite bool) {
		if r&creating != 0 || r&RightTruncate != 0 || r&RightExecute != 0 || r&RightReadDir != 0 {
			t.Errorf("%s: rights %#x create, remove, truncate, execute or list", what, r)
		}
		if r&RightWriteFile != 0 && !mayWrite {
			t.Errorf("%s: rights %#x write", what, r)
		}
	}
	for i, fd := range p.FDs {
		check("fd "+strconv.Itoa(FirstProfileFD+i), fd.Landlock, fd.Kind == FDDirectory)
	}
	for _, a := range p.Assets {
		check("asset "+a.Name, a.Landlock, false)
	}
	for _, r := range p.Landlock.Paths {
		check(r.Path, r.Rights, r.Path == "/dev/kvm")
	}
	if len(p.Landlock.Paths) != 2 {
		t.Fatalf("path rules %+v", p.Landlock.Paths)
	}
}
