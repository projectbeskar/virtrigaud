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
	"strings"
	"testing"
)

// byName returns the profile called name.
func byName(t *testing.T, name string) Profile {
	t.Helper()
	for _, p := range All() {
		if p.Name == name {
			return p
		}
	}
	t.Fatalf("no profile %s", name)
	return Profile{}
}

// TestQemuImgProfilesShape: the qemu-img profiles run the pinned static
// qemu-img as a slot uid with no group, require Landlock, key Landlock READ
// on fd 3 and READ, WRITE and TRUNCATE on fd 4 (convert), take the output
// size as RLIMIT_FSIZE and info a zero RLIMIT_FSIZE, and fix the format by
// the image options.
func TestQemuImgProfilesShape(t *testing.T) {
	info, conv := byName(t, "qemu-img-info"), byName(t, "qemu-img-convert")
	for _, p := range []Profile{info, conv} {
		if p.TestOnly || !p.Dev || p.Workload.Path != QemuImgPath || p.Workload.BuildDigest != QemuImgBuildDigest {
			t.Errorf("%s: workload %+v dev %v test-only %v", p.Key(), p.Workload, p.Dev, p.TestOnly)
		}
		if !p.Landlock.Required || p.Landlock.OptOut != "" || len(p.Landlock.Paths) != 0 {
			t.Errorf("%s: Landlock %+v, want required with fd rules only", p.Key(), p.Landlock)
		}
		if p.UIDSource != UIDHelperSlot || len(p.Groups) != 0 || len(p.Caps) != 0 || len(p.Env) != 0 {
			t.Errorf("%s: uid source %d, groups %v, caps %v, env %v", p.Key(), p.UIDSource, p.Groups, p.Caps, p.Env)
		}
		if got := p.FDs[0]; got.Kind != FDRegular || got.Access != AccessRead || got.Landlock != RightReadFile {
			t.Errorf("%s: fd 3 %+v, want regular, O_RDONLY, READ_FILE", p.Key(), got)
		}
		src := ""
		for _, a := range p.Argv {
			if a.Slot == "format" {
				src = a.Literal
			}
		}
		if !strings.Contains(src, "file.filename=/proc/self/fd/3") || !strings.Contains(src, "file.locking=off") || !strings.HasSuffix(src, ",driver=") {
			t.Errorf("%s: source options %q", p.Key(), src)
		}
		if p.Slots[0].Name != "format" || strings.Join(p.Slots[0].Values, ",") != "qcow2" {
			t.Errorf("%s: format slot %+v", p.Key(), p.Slots[0])
		}
	}
	for _, a := range conv.Argv {
		if a.Slot == "format" && !strings.Contains(a.Literal, ",backing=,") {
			t.Errorf("convert source options %q do not disable the backing chain", a.Literal)
		}
	}
	for _, a := range info.Argv {
		if strings.Contains(a.Literal, "backing") {
			t.Errorf("info source options %q name the backing chain (info refuses the option)", a.Literal)
		}
	}
	if uint16(len(info.FDs)) != 1 || len(conv.FDs) != 2 {
		t.Fatalf("fd counts %d, %d", len(info.FDs), len(conv.FDs))
	}
	if got := conv.FDs[1]; got.Kind != FDRegular || got.Access != AccessReadWrite ||
		got.Landlock != RightReadFile|RightWriteFile {
		t.Errorf("convert fd 4 %+v, want regular, O_RDWR, READ_FILE|WRITE_FILE (no TRUNCATE)", got)
	}
	rl := func(p Profile, r Resource) Rlimit {
		for _, x := range p.Rlimits {
			if x.Resource == r {
				return x
			}
		}
		t.Fatalf("%s: no rlimit %d", p.Key(), r)
		return Rlimit{}
	}
	if r := rl(info, RlimitFSIZE); r.Slot != "" || r.Value != 0 {
		t.Errorf("info RLIMIT_FSIZE %+v, want 0", r)
	}
	if r := rl(conv, RlimitFSIZE); r.Slot != "size" {
		t.Errorf("convert RLIMIT_FSIZE %+v, want the size slot", r)
	}
	if r := rl(conv, RlimitNOFILE); r.Value != qemuImgNOFILE || qemuImgFDMask != ^uint64(qemuImgNOFILE-1) {
		t.Errorf("RLIMIT_NOFILE %+v and the write mask disagree", r)
	}
	if r := rl(conv, RlimitCORE); r.Value != 0 {
		t.Errorf("RLIMIT_CORE %+v", r)
	}
	argv := ""
	for _, a := range conv.Argv {
		argv += a.Literal + a.Slot + " "
	}
	if !strings.Contains(argv, " -n ") || !strings.Contains(argv, "--target-image-opts driver=raw,file.driver=file,file.filename=/proc/self/fd/4") {
		t.Errorf("convert argv %q", argv)
	}
	if info.ID != IDQemuImgInfo || conv.ID != IDQemuImgConvert {
		t.Errorf("ids %d, %d", info.ID, conv.ID)
	}
}

// TestQemuImgFilterDeniesFileCreation: the qemu-img filters refuse O_CREAT
// and O_TMPFILE on open and openat with EPERM, fail openat2 with ENOSYS, and
// refuse every call that creates, links, renames or removes a file, so a
// compromised converter creates nothing even where Landlock is absent; they
// never allow executable memory.
func TestQemuImgFilterDeniesFileCreation(t *testing.T) {
	for _, name := range []string{"qemu-img-info", "qemu-img-convert"} {
		p := byName(t, name)
		pol, err := Policy(&p)
		if err != nil {
			t.Fatal(err)
		}
		ev := func(sys string, args ...uint64) Verdict {
			var a [6]uint64
			copy(a[:], args)
			return Evaluate(pol, Arch, Syscalls[sys], a)
		}
		for _, c := range []struct {
			sys  string
			args []uint64
		}{
			{"open", []uint64{0, OCreat}}, {"open", []uint64{0, OTmpfileBit | 2}},
			{"openat", []uint64{atFDCWD, 0, OCreat | 2}}, {"openat", []uint64{atFDCWD, 0, OTmpfileBit | 0x10000 | 2}},
			{"creat", nil}, {"mknod", nil}, {"mknodat", nil}, {"mkdir", nil}, {"mkdirat", nil}, {"link", nil},
			{"linkat", nil}, {"symlink", nil}, {"symlinkat", nil}, {"rename", nil}, {"renameat", nil},
			{"renameat2", nil}, {"unlink", nil}, {"unlinkat", nil},
			{"mmap", []uint64{0, 4096, 7}}, {"mprotect", []uint64{0, 4096, 5}},
			{"open", []uint64{0, OTrunc | 2}}, {"openat", []uint64{atFDCWD, 0, OTrunc | 2}},
			{"open", []uint64{0, OPath}}, {"openat", []uint64{atFDCWD, 0, OPath}},
			{"fallocate", []uint64{4, 0, 0, 4096}}, {"fallocate", []uint64{4, 0x01, 1 << 40, 4096}},
			{"fallocate", []uint64{4, 0x08, 0, 4096}}, {"fallocate", []uint64{4, 0x10, 0, 4096}},
			{"fallocate", []uint64{4, 0x20, 0, 4096}}, {"fallocate", []uint64{4, 0x02, 0, 4096}},
			{"socket", nil}, {"ptrace", nil}, {"process_vm_writev", nil}, {"pidfd_getfd", nil}, {"kcmp", nil},
		} {
			if v := ev(c.sys, c.args...); v != Errno(EPERM) {
				t.Errorf("%s: %s%v is %v, want EPERM", name, c.sys, c.args, v)
			}
		}
		if v := ev("openat2"); v != Errno(ENOSYS) {
			t.Errorf("%s: openat2 is %v", name, v)
		}
		if v := ev("open", 0, 2); v != Allow {
			t.Errorf("%s: the /proc/self/fd reopen O_RDWR is %v", name, v)
		}
		if v := ev("fallocate", 4, FallocPunchHoleKeepSize, 0, 4096); v != Allow {
			t.Errorf("%s: the hole punch is %v", name, v)
		}
	}
}
