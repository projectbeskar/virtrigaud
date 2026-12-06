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
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/role"
)

// status renders a /proc/self/status fixture.
func status(inh, prm, eff, bnd, amb uint64, nnp, seccomp int) string {
	return fmt.Sprintf("Name:\tvrtg-helper\nUid:\t0\t0\t0\t0\nCapInh:\t%016x\nCapPrm:\t%016x\nCapEff:\t%016x\nCapBnd:\t%016x\nCapAmb:\t%016x\nNoNewPrivs:\t%d\nSeccomp:\t%d\nSeccomp_filters:\t1\n",
		inh, prm, eff, bnd, amb, nnp, seccomp)
}

// fakeKernel simulates the privilege state SelfCheck reads and changes.
type fakeKernel struct {
	t          *testing.T
	want       uint64
	cur        CapState
	dumpErr    error
	clearErr   error
	afterClear func(*CapState)
	threads    uint64
	cleared    bool
}

func (k *fakeKernel) ops() SelfCheckOps {
	return SelfCheckOps{
		Read: func() (CapState, error) { return k.cur, nil },
		NotDumpable: func() error {
			if k.dumpErr != nil {
				return k.dumpErr
			}
			k.cur.Dumpable = 0
			return nil
		},
		Clear: func(prm uint64) error {
			if prm != k.want {
				k.t.Errorf("clear asked to keep %#x, want %#x", prm, k.want)
			}
			if k.clearErr != nil {
				return k.clearErr
			}
			k.cleared = true
			k.cur.Eff = 0
			if k.afterClear != nil {
				k.afterClear(&k.cur)
			}
			return nil
		},
		ThreadsEffective: func() (uint64, error) { return k.threads, nil },
	}
}

// TestCapCheck: for each role, a helper starts only with bounding =
// permitted = its set, nothing inheritable or ambient, no securebits, root,
// no-new-privileges, a seccomp filter and not dumpable; the scope and vmm
// roles clear their effective set and check it again on every thread, the
// filesystem role keeps it.
func TestCapCheck(t *testing.T) {
	for _, r := range role.All() {
		want := role.CapMask(r)
		exact := func() CapState {
			s, err := ParseStatus([]byte(status(0, want, want, want, 0, 1, 2)))
			if err != nil {
				t.Fatal(err)
			}
			s.Dumpable = 1 // what a fresh process reports before SetNotDumpable
			return s
		}
		run := func(k *fakeKernel) error {
			k.t, k.want = t, want
			_, err := SelfCheck(r, k.ops())
			if err == nil && k.cleared == role.KeepsEffective(r) {
				t.Errorf("%s: cleared = %v", r, k.cleared)
			}
			return err
		}
		if err := run(&fakeKernel{cur: exact()}); err != nil {
			t.Errorf("%s exact: %v", r, err)
		}
		for _, tc := range []struct {
			name string
			mod  func(*CapState)
		}{
			{"extra cap in bounding", func(s *CapState) { s.Bnd |= 1 << 12 }},
			{"extra cap in permitted", func(s *CapState) { s.Prm |= 1 << 12; s.Eff |= 1 << 12 }},
			{"missing cap", func(s *CapState) { s.Bnd, s.Prm, s.Eff = s.Bnd&(s.Bnd-1), s.Prm&(s.Prm-1), s.Eff&(s.Eff-1) }},
			{"inheritable set", func(s *CapState) { s.Inh = 1 << 7 }},
			{"ambient set", func(s *CapState) { s.Amb = 1 << 7 }},
			{"securebits", func(s *CapState) { s.Securebits = 0x10 }},
			{"not root", func(s *CapState) { s.EUID = 564 }},
			{"no no-new-privileges", func(s *CapState) { s.NoNewPrivs = 0 }},
			{"no seccomp filter", func(s *CapState) { s.Seccomp = 0 }},
		} {
			s := exact()
			tc.mod(&s)
			if err := run(&fakeKernel{cur: s}); !errors.Is(err, ErrCapabilities) {
				t.Errorf("%s %s: %v, want ErrCapabilities", r, tc.name, err)
			}
		}
		if role.KeepsEffective(r) {
			s := exact()
			s.Eff = 0
			if err := run(&fakeKernel{cur: s}); !errors.Is(err, ErrCapabilities) {
				t.Errorf("%s: an empty effective set accepted: %v", r, err)
			}
			continue
		}
		if err := run(&fakeKernel{cur: exact(), clearErr: errors.New("EPERM")}); err == nil {
			t.Errorf("%s: a failed clear accepted", r)
		}
		if err := run(&fakeKernel{cur: exact(), afterClear: func(s *CapState) { s.Eff = want }}); !errors.Is(err, ErrCapabilities) {
			t.Errorf("%s: an effective set left after clearing accepted: %v", r, err)
		}
		if err := run(&fakeKernel{cur: exact(), threads: 1 << 7}); !errors.Is(err, ErrCapabilities) {
			t.Errorf("%s: a thread with an effective set accepted: %v", r, err)
		}
		if err := run(&fakeKernel{cur: exact(), afterClear: func(s *CapState) { s.Prm = 0 }}); !errors.Is(err, ErrCapabilities) {
			t.Errorf("%s: a permitted set lost while clearing accepted: %v", r, err)
		}
	}
	if _, err := SelfCheck(role.Unknown, (&fakeKernel{t: t}).ops()); err == nil {
		t.Error("unknown role accepted")
	}
}

// TestCapCheckNotDumpable: the helper makes itself non-dumpable before it
// serves; a failure to do so, or a dumpable flag read back before or after
// clearing the effective set, refuses. A dumpable root helper's
// /proc/<pid>/root would be reachable from another root process.
func TestCapCheckNotDumpable(t *testing.T) {
	for _, r := range role.All() {
		want := role.CapMask(r)
		base := func() CapState {
			s, _ := ParseStatus([]byte(status(0, want, want, want, 0, 1, 2)))
			s.Dumpable = 1
			return s
		}
		k := &fakeKernel{t: t, want: want, cur: base(), dumpErr: errors.New("EINVAL")}
		if _, err := SelfCheck(r, k.ops()); !errors.Is(err, ErrCapabilities) {
			t.Errorf("%s: a failed PR_SET_DUMPABLE accepted: %v", r, err)
		}
		// The flag does not stick (read back 1).
		k = &fakeKernel{t: t, want: want, cur: base()}
		ops := k.ops()
		ops.NotDumpable = func() error { return nil }
		if _, err := SelfCheck(r, ops); !errors.Is(err, ErrCapabilities) {
			t.Errorf("%s: a dumpable helper accepted: %v", r, err)
		}
		if role.KeepsEffective(r) {
			continue
		}
		// Clearing the set made it dumpable again.
		k = &fakeKernel{t: t, want: want, cur: base(), afterClear: func(s *CapState) { s.Dumpable = 1 }}
		if _, err := SelfCheck(r, k.ops()); !errors.Is(err, ErrCapabilities) {
			t.Errorf("%s: dumpable after clearing accepted: %v", r, err)
		}
	}
}

// dumpableChildEnv makes the test binary act as the child of
// TestSetNotDumpableReal.
const dumpableChildEnv = "VRTG_HELPER_TEST_NOT_DUMPABLE_CHILD"

// TestSetNotDumpableReal: the real PR_SET_DUMPABLE call takes effect and
// ReadCapState reads it back, in a child process (a non-dumpable test
// process could no longer list its own descriptors).
func TestSetNotDumpableReal(t *testing.T) {
	if os.Getenv(dumpableChildEnv) == "1" {
		if err := SetNotDumpable(); err != nil {
			fmt.Println("error", err)
			os.Exit(1)
		}
		s, err := ReadCapState()
		if err != nil {
			fmt.Println("error", err)
			os.Exit(1)
		}
		fmt.Printf("dumpable=%d\n", s.Dumpable)
		os.Exit(0)
	}
	if s, err := ReadCapState(); err != nil || s.Dumpable != 1 {
		t.Fatalf("this test process: dumpable %d, %v", s.Dumpable, err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestSetNotDumpableReal$") // #nosec G204 -- the test binary itself
	cmd.Env = append(os.Environ(), dumpableChildEnv+"=1")
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "dumpable=0") {
		t.Errorf("child: %v\n%s", err, out)
	}
}

// TestClearEffectiveUnprivileged runs the real ClearEffective in a build
// without cgo, as a non-root user: clearing an empty effective set over all
// threads succeeds, leaves every thread at effective 0 and permitted
// unchanged. With cgo the call must refuse instead.
func TestClearEffectiveUnprivileged(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("runs as a non-root user only: as root it would clear this test process's capabilities")
	}
	before, err := ReadCapState()
	if err != nil {
		t.Fatal(err)
	}
	if CgoEnabled {
		if err := ClearEffective(before.Prm); !errors.Is(err, ErrCgo) {
			t.Errorf("ClearEffective with cgo: %v, want ErrCgo", err)
		}
		t.Skip("the all-threads capset needs CGO_ENABLED=0 (make test-helper-nocgo)")
	}
	// Several threads, so that "every thread" means something.
	var wg sync.WaitGroup
	release := make(chan struct{})
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			runtime.LockOSThread()
			defer runtime.UnlockOSThread()
			<-release
		}()
	}
	defer func() { close(release); wg.Wait() }()
	if err := ClearEffective(before.Prm); err != nil {
		t.Fatalf("ClearEffective: %v", err)
	}
	after, err := ReadCapState()
	if err != nil {
		t.Fatal(err)
	}
	eff, err := ThreadsEffective()
	if err != nil {
		t.Fatal(err)
	}
	if after.Eff != 0 || eff != 0 || after.Prm != before.Prm {
		t.Errorf("after: effective %#x, threads %#x, permitted %#x (was %#x)", after.Eff, eff, after.Prm, before.Prm)
	}
	n, err := os.ReadDir("/proc/self/task")
	if err != nil || len(n) < 2 {
		t.Errorf("threads: %d, %v", len(n), err)
	}
	// Asking to keep a capability this process does not hold fails.
	if err := ClearEffective(before.Prm | 1<<unix.CAP_SYS_ADMIN); err == nil && before.Prm&(1<<unix.CAP_SYS_ADMIN) == 0 {
		t.Error("ClearEffective raised the permitted set")
	}
}

// TestParseStatus refuses a status without a capability line.
func TestParseStatus(t *testing.T) {
	if _, err := ParseStatus([]byte("CapInh:\t0\n")); err == nil {
		t.Error("partial status accepted")
	}
	if _, err := ParseStatus([]byte(status(0, 1, 1, 1, 0, 1, 2) + "CapAmb:\tzz\n")); err == nil {
		t.Error("malformed status accepted")
	}
	s, err := ParseStatus([]byte(status(1, 2, 3, 4, 5, 1, 2)))
	if err != nil || s.Inh != 1 || s.Prm != 2 || s.Eff != 3 || s.Bnd != 4 || s.Amb != 5 || s.NoNewPrivs != 1 || s.Seccomp != 2 || s.SeccompFilters != 1 {
		t.Errorf("ParseStatus = %+v, %v", s, err)
	}
	if _, err := ReadCapState(); err != nil {
		t.Errorf("ReadCapState: %v", err)
	}
	if _, err := ThreadsEffective(); err != nil {
		t.Errorf("ThreadsEffective: %v", err)
	}
}
