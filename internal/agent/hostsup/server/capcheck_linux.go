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
	"os"
	"strconv"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/role"
	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
)

// ErrCapabilities is wrapped by every refusal of the capability self-check.
var ErrCapabilities = errors.New("the helper's privileges are not its role's")

// seccompFilterMode is the Seccomp: value of a process under a filter.
const seccompFilterMode = 2

// CapState is a process's privilege state, as /proc/self/status, prctl and
// geteuid report it.
type CapState struct {
	// Inh, Prm, Eff, Bnd and Amb are the capability sets.
	Inh, Prm, Eff, Bnd, Amb uint64
	// NoNewPrivs is the no-new-privileges flag.
	NoNewPrivs int
	// Seccomp is the seccomp mode (2: filter).
	Seccomp int
	// SeccompFilters counts the installed filters.
	SeccompFilters int
	// Securebits are the securebits flags.
	Securebits int
	// EUID is the effective uid.
	EUID int
}

// ParseStatus fills the capability sets, the no-new-privileges flag and the
// seccomp fields of a /proc/<pid>/status file. A missing capability or
// flag line is an error.
func ParseStatus(b []byte) (CapState, error) {
	var s CapState
	hex := map[string]*uint64{"CapInh": &s.Inh, "CapPrm": &s.Prm, "CapEff": &s.Eff, "CapBnd": &s.Bnd, "CapAmb": &s.Amb}
	dec := map[string]*int{"NoNewPrivs": &s.NoNewPrivs, "Seccomp": &s.Seccomp, "Seccomp_filters": &s.SeccompFilters}
	seen := map[string]bool{}
	for _, line := range strings.Split(string(b), "\n") {
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		v = strings.TrimSpace(v)
		if p, ok := hex[k]; ok {
			n, err := strconv.ParseUint(v, 16, 64)
			if err != nil {
				return CapState{}, fmt.Errorf("parse status %s: %w", k, err)
			}
			*p, seen[k] = n, true
		}
		if p, ok := dec[k]; ok {
			n, err := strconv.Atoi(v)
			if err != nil {
				return CapState{}, fmt.Errorf("parse status %s: %w", k, err)
			}
			*p, seen[k] = n, true
		}
	}
	for _, k := range []string{"CapInh", "CapPrm", "CapEff", "CapBnd", "CapAmb", "NoNewPrivs", "Seccomp"} {
		if !seen[k] {
			return CapState{}, fmt.Errorf("parse status: no %s line", k)
		}
	}
	return s, nil
}

// ReadCapState reads this process's privilege state.
func ReadCapState() (CapState, error) {
	b, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return CapState{}, fmt.Errorf("read capability state: %w", err)
	}
	s, err := ParseStatus(b)
	if err != nil {
		return CapState{}, err
	}
	bits, err := unix.PrctlRetInt(unix.PR_GET_SECUREBITS, 0, 0, 0, 0)
	if err != nil {
		return CapState{}, fmt.Errorf("read securebits: %w", err)
	}
	s.Securebits = bits
	s.EUID = os.Geteuid()
	return s, nil
}

// checkStart checks the state a helper of role r must start in: root,
// no-new-privileges, a seccomp filter, bounding = permitted = the role's set,
// nothing inheritable or ambient, no securebits, and for a role that keeps
// its capabilities effective, effective = permitted.
func checkStart(r role.Role, s CapState) error {
	want := role.CapMask(r)
	switch {
	case r == role.Unknown:
		return fmt.Errorf("%w: unknown role", ErrCapabilities)
	case s.EUID != 0:
		return fmt.Errorf("%w: effective uid %d, not 0", ErrCapabilities, s.EUID)
	case s.NoNewPrivs != 1:
		return fmt.Errorf("%w: no-new-privileges is not set", ErrCapabilities)
	case s.Seccomp != seccompFilterMode:
		return fmt.Errorf("%w: no seccomp filter (mode %d)", ErrCapabilities, s.Seccomp)
	}
	// The comparison of the sets is what the unit's bounding set cannot
	// prove by itself: a unit edited to grant more, or ambient or
	// inheritable capabilities, is refused here.
	if guard.Off(guard.HelperCapsetSelfCheck) {
		return nil
	}
	switch {
	case s.Bnd != want:
		return fmt.Errorf("%w: bounding set %#x, want %#x", ErrCapabilities, s.Bnd, want)
	case s.Prm != want:
		return fmt.Errorf("%w: permitted set %#x, want %#x", ErrCapabilities, s.Prm, want)
	case s.Inh != 0:
		return fmt.Errorf("%w: inheritable set %#x, want none", ErrCapabilities, s.Inh)
	case s.Amb != 0:
		return fmt.Errorf("%w: ambient set %#x, want none", ErrCapabilities, s.Amb)
	case s.Securebits != 0:
		return fmt.Errorf("%w: securebits %#x, want 0", ErrCapabilities, s.Securebits)
	case role.KeepsEffective(r) && s.Eff != want:
		return fmt.Errorf("%w: effective set %#x, want %#x", ErrCapabilities, s.Eff, want)
	}
	return nil
}

// checkCleared checks the state after a role that does not keep its
// capabilities effective cleared them: effective empty, permitted unchanged.
func checkCleared(r role.Role, s CapState) error {
	if guard.Off(guard.HelperCapsetSelfCheck) {
		return nil
	}
	if s.Eff != 0 {
		return fmt.Errorf("%w: effective set %#x after clearing it", ErrCapabilities, s.Eff)
	}
	if s.Prm != role.CapMask(r) {
		return fmt.Errorf("%w: permitted set %#x after clearing the effective set", ErrCapabilities, s.Prm)
	}
	return nil
}

// SelfCheck checks the helper's privilege state for role r, clears the
// effective set of a role that does not keep it (process-wide, every
// thread), and checks again. read reads the state; clear clears the
// effective set keeping the given permitted set. It returns the state the
// helper serves with; any error means the helper must exit with status 2.
func SelfCheck(r role.Role, read func() (CapState, error), clear func(permitted uint64) error) (CapState, error) {
	s, err := read()
	if err != nil {
		return CapState{}, err
	}
	if err := checkStart(r, s); err != nil {
		return s, err
	}
	if role.KeepsEffective(r) {
		return s, nil
	}
	if err := clear(s.Prm); err != nil {
		return s, fmt.Errorf("clear the effective capability set: %w", err)
	}
	after, err := read()
	if err != nil {
		return s, err
	}
	if err := checkCleared(r, after); err != nil {
		return after, err
	}
	return after, nil
}

// ClearEffective clears the effective and inheritable capability sets of
// every thread of the process, keeping permitted. The helper is built
// without cgo (CGO_ENABLED=0), which syscall.AllThreadsSyscall needs.
func ClearEffective(permitted uint64) error {
	hdr := unix.CapUserHeader{Version: unix.LINUX_CAPABILITY_VERSION_3}
	data := [2]unix.CapUserData{
		{Permitted: uint32(permitted)},       // #nosec G115 -- the low 32 capability bits
		{Permitted: uint32(permitted >> 32)}, // #nosec G115 -- the high 32 capability bits
	}
	// #nosec G103 -- capset(2) takes pointers to its header and data; both outlive the call.
	_, _, errno := syscall.AllThreadsSyscall(unix.SYS_CAPSET, uintptr(unsafe.Pointer(&hdr)), uintptr(unsafe.Pointer(&data[0])), 0)
	if errno != 0 {
		return fmt.Errorf("capset: %w", errno)
	}
	return nil
}
