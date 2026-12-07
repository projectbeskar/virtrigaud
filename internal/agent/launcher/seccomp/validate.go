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
	"errors"
	"fmt"

	"golang.org/x/net/bpf"
)

// MaxInstructions is the kernel's limit on a classic BPF program
// (BPF_MAXINSNS).
const MaxInstructions = 4096

// Classic BPF opcode parts.
const (
	clsLD   = 0x00
	clsLDX  = 0x01
	clsALU  = 0x04
	clsJMP  = 0x05
	clsRET  = 0x06
	clsMISC = 0x07

	modeABS = 0x20
	modeLEN = 0x80

	srcX = 0x08

	aluNEG = 0x80
	aluDIV = 0x30
	aluLSH = 0x60
	aluRSH = 0x70

	jmpJA = 0x00

	retA = 0x10
)

// accepted are the opcodes the kernel's seccomp checker accepts
// (seccomp_check_filter), less the scratch-memory loads and stores, which
// this encoder never emits and which the kernel accepts only after a data
// flow check this validator does not repeat: so the set here is a subset of
// the kernel's, never a superset.
var accepted = func() map[uint16]bool {
	m := map[uint16]bool{
		clsLD | modeABS:  true, // BPF_LD|BPF_W|BPF_ABS (offset checked below)
		clsLD | modeLEN:  true, // BPF_LD|BPF_W|BPF_LEN
		clsLDX | modeLEN: true, // BPF_LDX|BPF_W|BPF_LEN
		clsRET:           true, // BPF_RET|BPF_K
		clsRET | retA:    true, // BPF_RET|BPF_A
		clsLD:            true, // BPF_LD|BPF_IMM
		clsLDX:           true, // BPF_LDX|BPF_IMM
		clsMISC:          true, // BPF_MISC|BPF_TAX
		clsMISC | 0x80:   true, // BPF_MISC|BPF_TXA
		clsALU | aluNEG:  true, // BPF_ALU|BPF_NEG
		clsJMP | jmpJA:   true, // BPF_JMP|BPF_JA
	}
	// BPF_ALU ADD SUB MUL DIV OR AND LSH RSH XOR, K and X.
	for _, op := range []uint16{0x00, 0x10, 0x20, 0x30, 0x40, 0x50, 0x60, 0x70, 0xa0} {
		m[clsALU|op] = true
		m[clsALU|op|srcX] = true
	}
	// BPF_JMP JEQ JGT JGE JSET, K and X.
	for _, op := range []uint16{0x10, 0x20, 0x30, 0x40} {
		m[clsJMP|op] = true
		m[clsJMP|op|srcX] = true
	}
	return m
}()

// Validate refuses a program outside what the kernel's seccomp checker
// accepts: an unknown or excluded opcode (BPF_LD with a byte or half-word
// size, BPF_IND, BPF_MSH, BPF_MOD, extensions), an unaligned or
// out-of-bounds load from seccomp_data, a jump past the end, a division by
// a constant zero or a shift by 32 or more, a program that does not end
// with a return, and an empty or over-long program.
func Validate(raw []bpf.RawInstruction) error {
	n := len(raw)
	if n == 0 || n > MaxInstructions {
		return fmt.Errorf("program length %d outside 1..%d", n, MaxInstructions)
	}
	for pc, r := range raw {
		if !accepted[r.Op] {
			return fmt.Errorf("instruction %d: opcode %#04x is not accepted by the seccomp checker", pc, r.Op)
		}
		switch {
		case r.Op == clsLD|modeABS:
			if r.K%4 != 0 || r.K >= DataSize {
				return fmt.Errorf("instruction %d: load offset %d is not an aligned offset inside seccomp_data", pc, r.K)
			}
		case r.Op&0x07 == clsALU && r.Op&srcX == 0:
			op := r.Op & 0xf0
			if op == aluDIV && r.K == 0 {
				return fmt.Errorf("instruction %d: division by zero", pc)
			}
			if (op == aluLSH || op == aluRSH) && r.K >= 32 {
				return fmt.Errorf("instruction %d: shift by %d", pc, r.K)
			}
		case r.Op == clsJMP|jmpJA:
			if uint64(pc)+uint64(r.K)+1 >= uint64(n) {
				return fmt.Errorf("instruction %d: jump past the end", pc)
			}
		case r.Op&0x07 == clsJMP:
			if pc+int(r.Jt)+1 >= n || pc+int(r.Jf)+1 >= n {
				return fmt.Errorf("instruction %d: conditional jump past the end", pc)
			}
		}
	}
	if raw[n-1].Op&0x07 != clsRET {
		return errors.New("the program does not end with a return")
	}
	return nil
}
