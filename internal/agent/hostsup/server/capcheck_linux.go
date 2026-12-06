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
	"io/fs"
	"os"
	"path/filepath"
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
	// Dumpable is the process's dumpable flag (PR_GET_DUMPABLE): 0 once
	// the helper made itself non-dumpable.
	Dumpable int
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
	dumpable, err := unix.PrctlRetInt(unix.PR_GET_DUMPABLE, 0, 0, 0, 0)
	if err != nil {
		return CapState{}, fmt.Errorf("read the dumpable flag: %w", err)
	}
	s.Dumpable = dumpable
	s.EUID = os.Geteuid()
	return s, nil
}

// SetNotDumpable makes the process non-dumpable (PR_SET_DUMPABLE 0). Its
// /proc entries then belong to root and need CAP_SYS_PTRACE to reach, which
// no helper role holds. Without it, another root process whose effective
// set covers this helper's permitted set could open this helper's
// /proc/<pid>/root and, through the scope role's mount namespace, reach
// systemd's private socket from a role that is cut off from /run.
func SetNotDumpable() error {
	if err := unix.Prctl(unix.PR_SET_DUMPABLE, 0, 0, 0, 0); err != nil {
		return fmt.Errorf("set not dumpable: %w", err)
	}
	return nil
}

// checkNotDumpable refuses a dumpable helper.
func checkNotDumpable(s CapState) error {
	if s.Dumpable != 0 && !guard.Off(guard.HelperNotDumpable) {
		return fmt.Errorf("%w: the helper is dumpable (%d)", ErrCapabilities, s.Dumpable)
	}
	return nil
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
	if err := checkNotDumpable(s); err != nil {
		return err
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
func checkCleared(r role.Role, s CapState, threadsEff uint64) error {
	if err := checkNotDumpable(s); err != nil {
		return err
	}
	if guard.Off(guard.HelperCapsetSelfCheck) {
		return nil
	}
	if s.Eff != 0 || threadsEff != 0 {
		return fmt.Errorf("%w: effective set %#x (threads %#x) after clearing it", ErrCapabilities, s.Eff, threadsEff)
	}
	if s.Prm != role.CapMask(r) {
		return fmt.Errorf("%w: permitted set %#x after clearing the effective set", ErrCapabilities, s.Prm)
	}
	return nil
}

// SelfCheckOps are the reads and changes SelfCheck makes, replaceable in
// tests.
type SelfCheckOps struct {
	// Read reads the process's privilege state.
	Read func() (CapState, error)
	// NotDumpable makes the process non-dumpable.
	NotDumpable func() error
	// Clear clears the effective set on every thread, keeping permitted.
	Clear func(permitted uint64) error
	// ThreadsEffective returns the union of every thread's effective set.
	ThreadsEffective func() (uint64, error)
}

// DefaultSelfCheckOps are the real system calls.
func DefaultSelfCheckOps() SelfCheckOps {
	return SelfCheckOps{Read: ReadCapState, NotDumpable: SetNotDumpable, Clear: ClearEffective, ThreadsEffective: ThreadsEffective}
}

// SelfCheck makes the helper non-dumpable, checks its privilege state for
// role r, clears the effective set of a role that does not keep it (every
// thread), and checks again, every thread included. It returns the state
// the helper serves with; any error means the helper must exit with status
// 2.
func SelfCheck(r role.Role, ops SelfCheckOps) (CapState, error) {
	if err := ops.NotDumpable(); err != nil {
		return CapState{}, fmt.Errorf("%w: %v", ErrCapabilities, err)
	}
	s, err := ops.Read()
	if err != nil {
		return CapState{}, err
	}
	if err := checkStart(r, s); err != nil {
		return s, err
	}
	if role.KeepsEffective(r) {
		return s, nil
	}
	if err := ops.Clear(s.Prm); err != nil {
		return s, fmt.Errorf("clear the effective capability set: %w", err)
	}
	after, err := ops.Read()
	if err != nil {
		return s, err
	}
	threads, err := ops.ThreadsEffective()
	if err != nil {
		return after, fmt.Errorf("%w: %v", ErrCapabilities, err)
	}
	if err := checkCleared(r, after, threads); err != nil {
		return after, err
	}
	return after, nil
}

// ErrCgo is returned by ClearEffective in a build with cgo, where the
// effective set cannot be cleared on every thread.
var ErrCgo = errors.New("the host helper must be built with CGO_ENABLED=0")

// ClearEffective clears the effective and inheritable capability sets of
// every thread of the process, keeping permitted. It needs a build without
// cgo (CGO_ENABLED=0): syscall.AllThreadsSyscall refuses otherwise.
func ClearEffective(permitted uint64) error {
	if CgoEnabled {
		return ErrCgo
	}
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

// ThreadsEffective returns the union of the effective sets of every thread
// of the process (CapEff of each /proc/self/task/<tid>/status).
func ThreadsEffective() (uint64, error) {
	const dir = "/proc/self/task"
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0, fmt.Errorf("list threads: %w", err)
	}
	if len(entries) == 0 {
		return 0, errors.New("list threads: none")
	}
	var eff uint64
	for _, e := range entries {
		b, err := os.ReadFile(filepath.Join(dir, e.Name(), "status")) // #nosec G304 -- a /proc path of this process
		if err != nil {
			// A thread that exited since the listing has no set.
			if errors.Is(err, fs.ErrNotExist) || errors.Is(err, unix.ESRCH) {
				continue
			}
			return 0, fmt.Errorf("read thread %s: %w", e.Name(), err)
		}
		st, err := ParseStatus(b)
		if err != nil {
			return 0, fmt.Errorf("thread %s: %w", e.Name(), err)
		}
		eff |= st.Eff
	}
	return eff, nil
}
