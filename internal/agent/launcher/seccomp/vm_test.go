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

package seccomp

import (
	"math/rand"
	"strconv"
	"testing"

	"golang.org/x/net/bpf"

	"github.com/projectbeskar/virtrigaud/internal/agent/launcher/golden"
	"github.com/projectbeskar/virtrigaud/internal/agent/launcher/profile"
)

// vmFor builds an x/net/bpf VM from the golden program bytes (the exact
// instructions the C header carries).
func vmFor(t *testing.T, g *golden.File) *bpf.VM {
	t.Helper()
	raw := make([]bpf.RawInstruction, 0, len(g.Program))
	for _, in := range g.Program {
		raw = append(raw, bpf.RawInstruction{Op: in.Code, Jt: in.Jt, Jf: in.Jf, K: in.K})
	}
	if err := Validate(raw); err != nil {
		t.Fatalf("%s: %v", g.Profile, err)
	}
	insns, ok := bpf.Disassemble(raw)
	if !ok {
		t.Fatalf("%s: the program does not disassemble", g.Profile)
	}
	vm, err := bpf.NewVM(insns)
	if err != nil {
		t.Fatalf("%s: NewVM: %v", g.Profile, err)
	}
	return vm
}

// run evaluates one call. Any Run error, or a return of 0 (which no
// program of this encoder returns: it is what a VM gives for an
// out-of-bounds load), fails the test: an error never counts as a kill.
func run(t *testing.T, vm *bpf.VM, nr, arch uint32, args [6]uint64) uint32 {
	t.Helper()
	ret, err := vm.Run(Data(nr, arch, 0x7fff00001234, args))
	if err != nil {
		t.Fatalf("VM run nr %d arch %#x: %v", nr, arch, err)
	}
	if ret == 0 {
		t.Fatalf("VM run nr %d arch %#x returned 0", nr, arch)
	}
	return uint32(ret)
}

func parseArgs(t *testing.T, p golden.Probe) [6]uint64 {
	t.Helper()
	var a [6]uint64
	for i, s := range p.Args {
		v, err := strconv.ParseUint(s, 0, 64)
		if err != nil {
			t.Fatalf("probe %s arg %d: %v", p.Name, i, err)
		}
		a[i] = v
	}
	return a
}

// TestGoldenTable runs every golden probe of every profile through the VM
// on the golden program and compares the verdict.
func TestGoldenTable(t *testing.T) {
	files, err := golden.All()
	if err != nil {
		t.Fatal(err)
	}
	if len(files) == 0 {
		t.Fatal("no golden files")
	}
	for _, g := range files {
		vm := vmFor(t, g)
		if len(g.Probes) < 40 {
			t.Fatalf("%s: only %d golden probes", g.Profile, len(g.Probes))
		}
		for _, p := range g.Probes {
			if got := run(t, vm, p.NR, p.Arch, parseArgs(t, p)); got != p.WantRet {
				t.Errorf("%s probe %s: VM %#x, golden %s (%#x)", g.Profile, p.Name, got, p.Want, p.WantRet)
			}
		}
	}
}

// TestGoldenCoversTheRequiredCases: the golden table holds a wrong
// architecture, the x32 bit, an ioctl with high-bit padding, clone without
// CLONE_THREAD, and write on the report fd versus another fd.
func TestGoldenCoversTheRequiredCases(t *testing.T) {
	g, err := golden.Load("selftest-v1")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"wrong-arch-i386":               "kill",
		"x32-bit":                       "kill",
		"ioctl-tiocgwinsz-high-padding": "allow",
		"clone-no-thread":               "errno(1)",
		"clone3":                        "errno(38)",
		"write-report-fd":               "allow",
		"write-stderr":                  "errno(1)",
		"openat-creat":                  "errno(1)",
		"openat2":                       "errno(38)",
		"execve":                        "errno(1)",
		"execveat-workload-fd":          "allow",
		"execveat-other-fd":             "errno(1)",
		"execveat-no-empty-path":        "errno(1)",
		"memfd-create-unlisted":         "errno(38)",
		"uname-unlisted":                "errno(38)",
	}
	for _, p := range g.Probes {
		if w, ok := want[p.Name]; ok {
			if p.Want != w {
				t.Errorf("probe %s: golden %s, want %s", p.Name, p.Want, w)
			}
			delete(want, p.Name)
		}
	}
	for name := range want {
		t.Errorf("golden table lacks %s", name)
	}
}

// TestProgramMatchesReferenceOnRandomCalls compares the compiled program
// with the policy's reference meaning on random calls, arguments and
// padding, for every profile.
func TestProgramMatchesReferenceOnRandomCalls(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	nrs := []uint32{}
	for _, nr := range profile.Syscalls {
		nrs = append(nrs, nr)
	}
	nrs = append(nrs, 500, 1000, 0xffff)
	interesting := []uint64{0, 1, 2, 3, profile.ReportFD, profile.CloneThread, profile.OCreat, profile.OTmpfileBit,
		profile.FGetFD, profile.FGetFL, profile.TIOCGWINSZ, profile.PRSetName, profile.ArchSetFS, ^uint64(0)}
	for _, p := range profile.All() {
		pol, err := profile.Policy(&p)
		if err != nil {
			t.Fatal(err)
		}
		prog, err := Compile(pol)
		if err != nil {
			t.Fatal(err)
		}
		insns, _ := bpf.Disassemble(prog.Raw)
		vm, err := bpf.NewVM(insns)
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 20000; i++ {
			nr := nrs[rng.Intn(len(nrs))]
			arch := profile.Arch
			switch rng.Intn(40) {
			case 0:
				arch = 0x40000003
			case 1:
				nr |= profile.X32Bit
			}
			var args [6]uint64
			for j := range args {
				v := interesting[rng.Intn(len(interesting))]
				switch rng.Intn(4) {
				case 0:
					v |= uint64(rng.Uint32()) << 32 // padding in the high word
				case 1:
					v = rng.Uint64()
				}
				args[j] = v
			}
			want := profile.Evaluate(pol, arch, nr, args).Ret()
			if got := run(t, vm, nr, arch, args); got != want {
				t.Fatalf("%s: nr %d arch %#x args %#x: VM %#x, reference %#x", p.Key(), nr, arch, args, got, want)
			}
		}
	}
}

// TestDataLayout documents the serialisation: each 32-bit word of
// seccomp_data is written big-endian at its little-endian kernel offset,
// the low word of a u64 first.
func TestDataLayout(t *testing.T) {
	d := Data(0x01020304, 0xc000003e, 0x1122334455667788, [6]uint64{0xaabbccdd00112233})
	check := func(off int, want []byte) {
		t.Helper()
		for i, b := range want {
			if d[off+i] != b {
				t.Fatalf("offset %d: % x, want % x", off, d[off:off+len(want)], want)
			}
		}
	}
	check(OffNR, []byte{1, 2, 3, 4})
	check(OffArch, []byte{0xc0, 0, 0, 0x3e})
	check(OffIP, []byte{0x55, 0x66, 0x77, 0x88, 0x11, 0x22, 0x33, 0x44})
	check(int(ArgLow(0)), []byte{0x00, 0x11, 0x22, 0x33})
	check(int(ArgHigh(0)), []byte{0xaa, 0xbb, 0xcc, 0xdd})
	if len(d) != DataSize || ArgLow(5) != 56 || ArgHigh(5) != 60 {
		t.Fatal("seccomp_data layout")
	}
}
