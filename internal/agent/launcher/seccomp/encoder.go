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

// Package seccomp compiles a launcher profile's policy into a classic BPF
// seccomp program, with golang.org/x/net/bpf as the assembler, and checks
// that the result uses only what the kernel's seccomp checker accepts.
//
// # Layout of struct seccomp_data
//
// The program reads struct seccomp_data at the kernel's offsets:
//
//	offset  0  u32 nr
//	offset  4  u32 arch
//	offset  8  u64 instruction_pointer
//	offset 16  u64 args[6]
//
// Every load is a 32-bit BPF_LD|BPF_W|BPF_ABS, which the kernel performs in
// the machine's byte order. On x86_64 (little-endian) the low 32-bit word of
// args[i] is at 16+8*i and the high word at 16+8*i+4 (ArgLow, ArgHigh). A
// comparison of a full 64-bit argument checks both words; a Low32
// comparison checks only the low word, for arguments the kernel truncates
// to 32 bits (ioctl requests, clone flags, open flags), so that a caller
// that sign-extends or pads the high word gets the verdict of the value the
// kernel uses.
//
// # Program shape
//
//	ld arch; jeq AUDIT_ARCH_X86_64 else kill
//	ld nr;   jset x32 bit then kill
//	jeq nr_1 -> block_1 ... jeq nr_k -> block_k
//	ret ERRNO(ENOSYS)                       default
//	block_i: argument checks, ret ALLOW or the entry's verdict
//
// A conditional jump reaches at most 255 instructions; a longer one is
// chained through an unconditional BPF_JA, whose offset is 32 bits.
package seccomp

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"

	"golang.org/x/net/bpf"

	"github.com/projectbeskar/virtrigaud/internal/agent/launcher/profile"
)

// Offsets in struct seccomp_data.
const (
	// OffNR is the offset of nr.
	OffNR = 0
	// OffArch is the offset of arch.
	OffArch = 4
	// OffIP is the offset of instruction_pointer.
	OffIP = 8
	// OffArgs is the offset of args[0].
	OffArgs = 16
	// DataSize is sizeof(struct seccomp_data).
	DataSize = 64
)

// ArgLow is the offset of the low 32-bit word of args[i] (little-endian).
func ArgLow(i uint8) uint32 { return OffArgs + 8*uint32(i) }

// ArgHigh is the offset of the high 32-bit word of args[i] (little-endian).
func ArgHigh(i uint8) uint32 { return ArgLow(i) + 4 }

// MaxJump is the longest conditional jump of classic BPF.
const MaxJump = 255

// Program is a compiled filter.
type Program struct {
	// Raw are the instructions.
	Raw []bpf.RawInstruction
	// Bytes are the instructions as the kernel's struct sock_filter array
	// on x86_64: u16 code, u8 jt, u8 jf, u32 k, little-endian.
	Bytes []byte
	// SHA256 is the hex SHA-256 of Bytes.
	SHA256 string
}

type nodeKind uint8

const (
	nLabel nodeKind = iota
	nLoad
	nAnd
	nJeq
	nJset
	nJa
	nRet
)

type label int

type node struct {
	kind nodeKind
	k    uint32
	t, f label // conditional targets; t is the JA target
	l    label // nLabel
}

type asm struct {
	nodes  []node
	labels int
}

func (a *asm) newLabel() label { a.labels++; return label(a.labels) }
func (a *asm) mark(l label)    { a.nodes = append(a.nodes, node{kind: nLabel, l: l}) }
func (a *asm) load(off uint32) { a.nodes = append(a.nodes, node{kind: nLoad, k: off}) }
func (a *asm) and(k uint32)    { a.nodes = append(a.nodes, node{kind: nAnd, k: k}) }
func (a *asm) ja(t label)      { a.nodes = append(a.nodes, node{kind: nJa, t: t}) }
func (a *asm) ret(k uint32)    { a.nodes = append(a.nodes, node{kind: nRet, k: k}) }
func (a *asm) jeq(k uint32, t, f label) {
	a.nodes = append(a.nodes, node{kind: nJeq, k: k, t: t, f: f})
}
func (a *asm) jset(k uint32, t, f label) {
	a.nodes = append(a.nodes, node{kind: nJset, k: k, t: t, f: f})
}

// Compile encodes a policy (profile.Policy's entries) as a program.
func Compile(entries []profile.Entry) (*Program, error) {
	a := &asm{}
	rets := map[uint32]label{}
	retLabel := func(v profile.Verdict) label {
		k := v.Ret()
		if l, ok := rets[k]; ok {
			return l
		}
		l := a.newLabel()
		rets[k] = l
		return l
	}
	kill := retLabel(profile.Kill)

	lNR := a.newLabel()
	a.load(OffArch)
	a.jeq(profile.Arch, lNR, kill)
	a.mark(lNR)
	a.load(OffNR)
	lDispatch := a.newLabel()
	a.jset(profile.X32Bit, kill, lDispatch)
	a.mark(lDispatch)

	blocks := make([]label, len(entries))
	for i, e := range entries {
		if len(e.AnyOf) == 0 {
			blocks[i] = retLabel(e.Verdict)
		} else {
			blocks[i] = a.newLabel()
		}
		next := a.newLabel()
		a.jeq(e.NR, blocks[i], next)
		a.mark(next)
	}
	a.ret(profile.Errno(profile.ENOSYS).Ret())

	allow := retLabel(profile.Allow)
	for i, e := range entries {
		if len(e.AnyOf) == 0 {
			continue
		}
		a.mark(blocks[i])
		for j, m := range e.AnyOf {
			var nextAlt label
			if j == len(e.AnyOf)-1 {
				nextAlt = retLabel(e.Else)
			} else {
				nextAlt = a.newLabel()
			}
			for _, c := range m {
				a.cmp(c, nextAlt)
			}
			a.ja(allow)
			if j != len(e.AnyOf)-1 {
				a.mark(nextAlt)
			}
		}
	}
	// Return blocks, in a fixed order so the output is deterministic.
	for _, v := range []uint32{profile.RetAllow, profile.RetKillProcess} {
		if l, ok := rets[v]; ok {
			a.mark(l)
			a.ret(v)
			delete(rets, v)
		}
	}
	for _, k := range sortedKeys(rets) {
		a.mark(rets[k])
		a.ret(k)
	}
	return a.assemble()
}

// cmp emits one comparison; a mismatch jumps to fail.
func (a *asm) cmp(c profile.Cmp, fail label) {
	mask := c.Mask
	if mask == 0 {
		mask = ^uint64(0)
	}
	words := []struct {
		off        uint32
		mask, want uint32
	}{{ArgLow(c.Arg), uint32(mask), uint32(c.Value)}} // #nosec G115 -- low-word compare: truncation is the intent
	if !c.Low32 {
		words = append([]struct {
			off        uint32
			mask, want uint32
		}{{ArgHigh(c.Arg), uint32(mask >> 32), uint32(c.Value >> 32)}}, words...)
	}
	for _, w := range words {
		a.load(w.off)
		if w.mask != 0xffffffff {
			a.and(w.mask)
		}
		ok := a.newLabel()
		a.jeq(w.want, ok, fail)
		a.mark(ok)
	}
}

func sortedKeys(m map[uint32]label) []uint32 {
	out := make([]uint32, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j] < out[j-1]; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}

// positions returns each label's instruction index and each node's index.
func (a *asm) positions() (map[label]int, []int) {
	lpos := map[label]int{}
	npos := make([]int, len(a.nodes))
	pc := 0
	for i, n := range a.nodes {
		npos[i] = pc
		if n.kind == nLabel {
			lpos[n.l] = pc
			continue
		}
		pc++
	}
	return lpos, npos
}

// chain rewrites every conditional jump longer than MaxJump through a BPF_JA
// placed right after it, until none is left (each rewrite only lengthens
// other jumps, so this terminates).
func (a *asm) chain() error {
	for {
		lpos, npos := a.positions()
		changed := false
		for i := 0; i < len(a.nodes); i++ {
			n := a.nodes[i]
			if n.kind != nJeq && n.kind != nJset {
				continue
			}
			dt, df := lpos[n.t]-npos[i]-1, lpos[n.f]-npos[i]-1
			if dt < 0 || df < 0 {
				return fmt.Errorf("backward jump at instruction %d", npos[i])
			}
			if dt <= MaxJump && df <= MaxJump {
				continue
			}
			var ins []node
			if dt > MaxJump {
				l := a.newLabel()
				ins = append(ins, node{kind: nLabel, l: l}, node{kind: nJa, t: n.t})
				a.nodes[i].t = l
			}
			if df > MaxJump {
				l := a.newLabel()
				ins = append(ins, node{kind: nLabel, l: l}, node{kind: nJa, t: n.f})
				a.nodes[i].f = l
			}
			rest := append(ins, a.nodes[i+1:]...)
			a.nodes = append(a.nodes[:i+1], rest...)
			changed = true
			break
		}
		if !changed {
			return nil
		}
	}
}

func (a *asm) assemble() (*Program, error) {
	if err := a.chain(); err != nil {
		return nil, err
	}
	lpos, npos := a.positions()
	var insns []bpf.Instruction
	for i, n := range a.nodes {
		pc := npos[i]
		switch n.kind {
		case nLabel:
			continue
		case nLoad:
			insns = append(insns, bpf.LoadAbsolute{Off: n.k, Size: 4})
		case nAnd:
			insns = append(insns, bpf.ALUOpConstant{Op: bpf.ALUOpAnd, Val: n.k})
		case nJeq, nJset:
			cond := bpf.JumpEqual
			if n.kind == nJset {
				cond = bpf.JumpBitsSet
			}
			insns = append(insns, bpf.JumpIf{Cond: cond, Val: n.k,
				SkipTrue: uint8(lpos[n.t] - pc - 1), SkipFalse: uint8(lpos[n.f] - pc - 1)}) // #nosec G115 -- distances checked to be at most 255 above
		case nJa:
			d := lpos[n.t] - pc - 1
			if d < 0 {
				return nil, fmt.Errorf("backward jump at instruction %d", pc)
			}
			insns = append(insns, bpf.Jump{Skip: uint32(d)}) // #nosec G115 -- program length is capped far below 4 GiB
		case nRet:
			insns = append(insns, bpf.RetConstant{Val: n.k})
		}
	}
	raw, err := bpf.Assemble(insns)
	if err != nil {
		return nil, fmt.Errorf("assemble: %w", err)
	}
	if err := Validate(raw); err != nil {
		return nil, err
	}
	return newProgram(raw), nil
}

func newProgram(raw []bpf.RawInstruction) *Program {
	b := make([]byte, 0, 8*len(raw))
	for _, r := range raw {
		b = binary.LittleEndian.AppendUint16(b, r.Op)
		b = append(b, r.Jt, r.Jf)
		b = binary.LittleEndian.AppendUint32(b, r.K)
	}
	sum := sha256.Sum256(b)
	return &Program{Raw: raw, Bytes: b, SHA256: hex.EncodeToString(sum[:])}
}

// Decode parses a struct sock_filter byte array (as Program.Bytes).
func Decode(b []byte) ([]bpf.RawInstruction, error) {
	if len(b)%8 != 0 {
		return nil, fmt.Errorf("program length %d is not a multiple of 8", len(b))
	}
	out := make([]bpf.RawInstruction, 0, len(b)/8)
	for i := 0; i < len(b); i += 8 {
		out = append(out, bpf.RawInstruction{
			Op: binary.LittleEndian.Uint16(b[i:]), Jt: b[i+2], Jf: b[i+3], K: binary.LittleEndian.Uint32(b[i+4:]),
		})
	}
	return out, nil
}

// Data serialises a struct seccomp_data for golang.org/x/net/bpf's VM.
//
// The kernel loads each 32-bit word of seccomp_data in the machine's byte
// order: on x86_64 the word at offset o is the little-endian u32 there, and
// a u64 field contributes its low word at o and its high word at o+4. The
// VM's LoadAbsolute instead reads big-endian. So each 32-bit word is written
// big-endian at its kernel offset: the VM then loads exactly the value the
// kernel loads, word by word, with the low word of every u64 first.
func Data(nr, arch uint32, ip uint64, args [6]uint64) []byte {
	b := make([]byte, DataSize)
	put := func(off uint32, v uint32) { binary.BigEndian.PutUint32(b[off:], v) }
	put(OffNR, nr)
	put(OffArch, arch)
	put(OffIP, uint32(ip)) // #nosec G115 -- seccomp_data.instruction_pointer halves
	put(OffIP+4, uint32(ip>>32))
	for i := uint8(0); i < 6; i++ {
		put(ArgLow(i), uint32(args[i])) // #nosec G115 -- seccomp_data argument low word
		put(ArgHigh(i), uint32(args[i]>>32))
	}
	return b
}
