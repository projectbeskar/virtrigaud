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

// Package golden holds the launcher's golden files (development builds
// only, through its users): for every profile, the compiled seccomp program
// exactly as the C header carries it, its SHA-256 and filter id, and the
// golden table of calls with their expected verdicts and real-kernel
// results. The generator (internal/agent/launcher/codegen) writes them; the
// BPF VM tests and the real-kernel tests read them.
package golden

import (
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"sort"
	"strings"
)

// Instruction is one struct sock_filter.
type Instruction struct {
	// Code is the opcode.
	Code uint16 `json:"code"`
	// Jt and Jf are the conditional jump offsets.
	Jt uint8 `json:"jt"`
	Jf uint8 `json:"jf"`
	// K is the constant.
	K uint32 `json:"k"`
}

// Probe is one golden call.
type Probe struct {
	// Name labels the call.
	Name string `json:"name"`
	// Syscall and NR name the call (NR includes any x32 bit).
	Syscall string `json:"syscall"`
	NR      uint32 `json:"nr"`
	// Arch is the architecture in seccomp_data.
	Arch uint32 `json:"arch"`
	// Args are the arguments, hex.
	Args [6]string `json:"args"`
	// Want is the expected verdict and WantRet its seccomp return value.
	Want    string `json:"want"`
	WantRet uint32 `json:"want_ret"`
	// Run is the expected real-kernel result ("ok" or an errno name), or
	// empty when the selftest program does not make the call.
	Run string `json:"run,omitempty"`
}

// File is one profile's golden file.
type File struct {
	// Profile, Version and ID key the profile.
	Profile string `json:"profile"`
	Version uint16 `json:"version"`
	ID      uint16 `json:"id"`
	// TestOnly marks a profile of the unprivileged test build only.
	TestOnly bool `json:"test_only,omitempty"`
	// FilterID and SHA256 identify the program.
	FilterID string `json:"filter_id"`
	SHA256   string `json:"sha256"`
	// Program is the compiled filter.
	Program []Instruction `json:"program"`
	// Probes are the golden calls.
	Probes []Probe `json:"probes"`
}

// FileName is the golden file name of a profile.
func FileName(profile string, version uint16) string {
	return fmt.Sprintf("%s-v%d.json", profile, version)
}

//go:embed *.json
var files embed.FS

// All returns every golden file, sorted by name.
func All() ([]*File, error) {
	names, err := fs.Glob(files, "*.json")
	if err != nil {
		return nil, err
	}
	sort.Strings(names)
	var out []*File
	for _, n := range names {
		f, err := Load(strings.TrimSuffix(n, ".json"))
		if err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, nil
}

// Load reads the golden file of base name name (without ".json").
func Load(name string) (*File, error) {
	b, err := files.ReadFile(name + ".json")
	if err != nil {
		return nil, fmt.Errorf("golden %s: %w", name, err)
	}
	var f File
	if err := json.Unmarshal(b, &f); err != nil {
		return nil, fmt.Errorf("golden %s: %w", name, err)
	}
	return &f, nil
}
