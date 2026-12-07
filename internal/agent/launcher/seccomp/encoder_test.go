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
	"strings"
	"testing"

	"golang.org/x/net/bpf"

	"github.com/projectbeskar/virtrigaud/internal/agent/launcher/profile"
)

// bigPolicy has enough conditional entries that the dispatch jumps to the
// later blocks exceed 255 instructions.
func bigPolicy(n int) []profile.Entry {
	var out []profile.Entry
	for i := 0; i < n; i++ {
		alts := []profile.Match{}
		for j := 0; j < 4; j++ {
			alts = append(alts, profile.Match{{Arg: uint8(j % 6), Value: uint64(i*10 + j)}})
		}
		out = append(out, profile.Entry{Syscall: "x", NR: uint32(1000 + i), AnyOf: alts, Else: profile.Errno(profile.EPERM)})
	}
	return out
}

// TestLongJumpsAreChained: a program longer than 255 instructions between
// a dispatch and its block assembles, every conditional jump fits in 8
// bits, at least one BPF_JA carries a long offset, and the program still
// means what the reference says.
func TestLongJumpsAreChained(t *testing.T) {
	pol := bigPolicy(60)
	prog, err := Compile(pol)
	if err != nil {
		t.Fatal(err)
	}
	if len(prog.Raw) < 600 {
		t.Fatalf("program of %d instructions is too short to need chaining", len(prog.Raw))
	}
	longJA := false
	for _, r := range prog.Raw {
		if r.Op == clsJMP|jmpJA && r.K > MaxJump {
			longJA = true
		}
	}
	if !longJA {
		t.Fatal("no chained jump in a long program")
	}
	insns, _ := bpf.Disassemble(prog.Raw)
	vm, err := bpf.NewVM(insns)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 60; i++ {
		for j := 0; j < 5; j++ {
			var args [6]uint64
			args[j%6] = uint64(i*10 + j)
			nr := uint32(1000 + i)
			want := profile.Evaluate(pol, profile.Arch, nr, args).Ret()
			got, err := vm.Run(Data(nr, profile.Arch, 0, args))
			if err != nil || uint32(got) != want {
				t.Fatalf("nr %d args %v: VM %#x (%v), reference %#x", nr, args, got, err, want)
			}
		}
	}
}

// TestCompileIsDeterministic: the same policy compiles to the same bytes.
func TestCompileIsDeterministic(t *testing.T) {
	ps := profile.All()
	pol, err := profile.Policy(&ps[0])
	if err != nil {
		t.Fatal(err)
	}
	a, err := Compile(pol)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		b, err := Compile(pol)
		if err != nil || b.SHA256 != a.SHA256 {
			t.Fatalf("compile %d: %v, %s != %s", i, err, b.SHA256, a.SHA256)
		}
	}
	raw, err := Decode(a.Bytes)
	if err != nil || len(raw) != len(a.Raw) {
		t.Fatalf("decode: %v", err)
	}
	for i := range raw {
		if raw[i] != a.Raw[i] {
			t.Fatalf("instruction %d does not round-trip", i)
		}
	}
}

// TestValidateRefusesOutsideTheSeccompSubset: every opcode or operand the
// kernel's seccomp checker refuses is refused.
func TestValidateRefusesOutsideTheSeccompSubset(t *testing.T) {
	ret := bpf.RawInstruction{Op: clsRET, K: profile.RetAllow}
	cases := []struct {
		name string
		prog []bpf.RawInstruction
		want string
	}{
		{"empty", nil, "length"},
		{"too long", make([]bpf.RawInstruction, MaxInstructions+1), "length"},
		{"byte load", []bpf.RawInstruction{{Op: 0x30, K: 0}, ret}, "opcode"},
		{"half-word load", []bpf.RawInstruction{{Op: 0x28, K: 0}, ret}, "opcode"},
		{"indirect load", []bpf.RawInstruction{{Op: 0x40, K: 0}, ret}, "opcode"},
		{"load mem shift", []bpf.RawInstruction{{Op: 0xb1, K: 0}, ret}, "opcode"},
		{"scratch load", []bpf.RawInstruction{{Op: 0x60, K: 0}, ret}, "opcode"},
		{"modulo", []bpf.RawInstruction{{Op: 0x94, K: 3}, ret}, "opcode"},
		{"unaligned load", []bpf.RawInstruction{{Op: 0x20, K: 2}, ret}, "aligned"},
		{"load past seccomp_data", []bpf.RawInstruction{{Op: 0x20, K: 64}, ret}, "aligned"},
		{"extension load", []bpf.RawInstruction{{Op: 0x20, K: 0xfffff000}, ret}, "aligned"},
		{"division by zero", []bpf.RawInstruction{{Op: 0x34, K: 0}, ret}, "division"},
		{"shift by 32", []bpf.RawInstruction{{Op: 0x64, K: 32}, ret}, "shift"},
		{"jump past the end", []bpf.RawInstruction{{Op: 0x05, K: 1}, ret}, "past the end"},
		{"conditional jump past the end", []bpf.RawInstruction{{Op: 0x15, Jt: 1}, ret}, "past the end"},
		{"no final return", []bpf.RawInstruction{ret, {Op: 0x20, K: 0}}, "return"},
	}
	for _, tc := range cases {
		err := Validate(tc.prog)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want an error containing %q", tc.name, err, tc.want)
		}
	}
	ok := []bpf.RawInstruction{{Op: 0x20, K: 4}, {Op: 0x15, K: 1, Jt: 0, Jf: 1}, ret, {Op: clsRET, K: profile.RetKillProcess}}
	if err := Validate(ok); err != nil {
		t.Fatalf("a valid program: %v", err)
	}
}
