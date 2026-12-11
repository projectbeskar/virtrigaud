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

package vmmfence

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/cgroupfs"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/layout"
)

func fakeCgroup2(_ int, st *unix.Statfs_t) error {
	st.Type = unix.CGROUP2_SUPER_MAGIC
	return nil
}

// source is a fixed scope watcher.
type source struct {
	gen uint64
	ok  bool
}

func (s *source) VerifiedScope() (uint64, bool) { return s.gen, s.ok }

// fakeVMM records kills; it empties the leaf unless told not to.
type fakeVMM struct {
	scope   string
	gens    []uint64
	err     error
	noEmpty bool
}

func setEvents(t testing.TB, dir string, populated bool) {
	v := "populated 0\n"
	if populated {
		v = "populated 1\n"
	}
	if err := os.WriteFile(filepath.Join(dir, layout.FileEvents), []byte(v), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (f *fakeVMM) empty(dir string) {
	if !f.noEmpty {
		_ = os.WriteFile(filepath.Join(dir, layout.FileEvents), []byte("populated 0\n"), 0o600)
	}
}

func (f *fakeVMM) KillLeaf(_ context.Context, gen uint64, k layout.Kind, name string) error {
	f.gens = append(f.gens, gen)
	if f.err != nil {
		return f.err
	}
	parent, _ := layout.Parent(k)
	f.empty(filepath.Join(f.scope, parent, name))
	return nil
}

func (f *fakeVMM) KillHelpers(_ context.Context, gen uint64, op []byte) error {
	f.gens = append(f.gens, gen)
	if f.err != nil {
		return f.err
	}
	if op == nil {
		f.empty(filepath.Join(f.scope, layout.HelpersDir))
		return nil
	}
	n, _ := layout.HelperLeafName(op)
	f.empty(filepath.Join(f.scope, layout.HelpersDir, n))
	return nil
}

type fenceHarness struct {
	scope string
	src   *source
	vmm   *fakeVMM
	f     *Scope
}

func newFence(t *testing.T) *fenceHarness {
	t.Helper()
	scope := filepath.Join(t.TempDir(), layout.ScopeUnit)
	for _, d := range []string{scope, filepath.Join(scope, layout.VMsDir), filepath.Join(scope, layout.HelpersDir),
		filepath.Join(scope, layout.VMsDir, "vm-1"), filepath.Join(scope, layout.HelpersDir, "0123456789abcdef0123456789abcdef")} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
		setEvents(t, d, false)
	}
	var st unix.Stat_t
	if err := unix.Stat(scope, &st); err != nil {
		t.Fatal(err)
	}
	h := &fenceHarness{scope: scope, src: &source{gen: st.Ino, ok: true}, vmm: &fakeVMM{scope: scope}}
	f, err := NewScope(ScopeOptions{VMM: h.vmm, Source: h.src, Wait: -1,
		OpenScope: func() (cgroupfs.Dir, error) { return cgroupfs.Open(scope, cgroupfs.Options{Statfs: fakeCgroup2}) }})
	if err != nil {
		t.Fatal(err)
	}
	h.f = f
	return h
}

// TestScopeAbsent: absent for a missing or unpopulated leaf of the verified
// scope; present for a populated one; unknown otherwise.
func TestScopeAbsent(t *testing.T) {
	h := newFence(t)
	ctx := context.Background()
	for vm, want := range map[string]bool{"vm-1": true, "vm-2": true} {
		if got, err := h.f.Absent(ctx, vm); err != nil || got != want {
			t.Errorf("%s: %v, %v", vm, got, err)
		}
	}
	setEvents(t, filepath.Join(h.scope, layout.VMsDir, "vm-1"), true)
	if got, err := h.f.Absent(ctx, "vm-1"); err != nil || got {
		t.Errorf("populated: %v, %v", got, err)
	}
	if _, err := h.f.Absent(ctx, "../helpers"); !errors.Is(err, ErrUnknown) {
		t.Errorf("bad vm uid: %v", err)
	}
	h.src.ok = false
	if _, err := h.f.Absent(ctx, "vm-2"); !errors.Is(err, ErrUnknown) {
		t.Errorf("unverified scope: %v", err)
	}
	h.src.ok, h.src.gen = true, h.src.gen+1
	if _, err := h.f.Absent(ctx, "vm-2"); !errors.Is(err, ErrUnknown) {
		t.Errorf("another generation: %v", err)
	}
	h2 := newFence(t)
	if err := os.WriteFile(filepath.Join(h2.scope, layout.VMsDir, "vm-1", layout.FileEvents), []byte("garbage"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := h2.f.Absent(ctx, "vm-1"); !errors.Is(err, ErrUnknown) {
		t.Errorf("unreadable leaf: %v", err)
	}
	if err := os.RemoveAll(filepath.Join(h2.scope, layout.VMsDir)); err != nil {
		t.Fatal(err)
	}
	if _, err := h2.f.Absent(ctx, "vm-2"); !errors.Is(err, ErrUnknown) {
		t.Errorf("without vms/: %v", err)
	}
}

// TestScopeKillAndWait: the helper kills with the verified generation and
// the agent reads the leaf again itself.
func TestScopeKillAndWait(t *testing.T) {
	h := newFence(t)
	ctx := context.Background()
	setEvents(t, filepath.Join(h.scope, layout.VMsDir, "vm-1"), true)
	if err := h.f.KillAndWait(ctx, "vm-1"); err != nil {
		t.Fatal(err)
	}
	if len(h.vmm.gens) != 1 || h.vmm.gens[0] != h.src.gen {
		t.Errorf("generations %v", h.vmm.gens)
	}
	// The helper said done but the leaf is still populated: unknown.
	h.vmm.noEmpty = true
	setEvents(t, filepath.Join(h.scope, layout.VMsDir, "vm-1"), true)
	if err := h.f.KillAndWait(ctx, "vm-1"); !errors.Is(err, ErrUnknown) {
		t.Errorf("populated after the kill: %v", err)
	}
	h.vmm.err = errors.New("helper unreachable")
	if err := h.f.KillAndWait(ctx, "vm-1"); !errors.Is(err, ErrUnknown) {
		t.Errorf("helper error: %v", err)
	}
	h.vmm.err = nil
	h.src.ok = false
	if err := h.f.KillAndWait(ctx, "vm-1"); !errors.Is(err, ErrUnknown) {
		t.Errorf("unverified: %v", err)
	}
}

// TestScopeKillHelpers: one operation's leaf or all of helpers/, re-read
// by the agent.
func TestScopeKillHelpers(t *testing.T) {
	h := newFence(t)
	ctx := context.Background()
	op := []byte{0x01, 0x23, 0x45, 0x67, 0x89, 0xab, 0xcd, 0xef, 0x01, 0x23, 0x45, 0x67, 0x89, 0xab, 0xcd, 0xef}
	leaf := filepath.Join(h.scope, layout.HelpersDir, "0123456789abcdef0123456789abcdef")
	setEvents(t, leaf, true)
	if err := h.f.KillHelpers(ctx, op); err != nil {
		t.Fatal(err)
	}
	setEvents(t, filepath.Join(h.scope, layout.HelpersDir), true)
	if err := h.f.KillHelpers(ctx, nil); err != nil {
		t.Fatal(err)
	}
	h.vmm.noEmpty = true
	setEvents(t, leaf, true)
	if err := h.f.KillHelpers(ctx, op); !errors.Is(err, ErrUnknown) {
		t.Errorf("populated after the kill: %v", err)
	}
	if err := h.f.KillHelpers(ctx, []byte{1}); !errors.Is(err, ErrUnknown) {
		t.Errorf("short op id: %v", err)
	}
}

// TestScopeQuiet: quiet while vms/ and helpers/ are unpopulated.
func TestScopeQuiet(t *testing.T) {
	h := newFence(t)
	if q, err := h.f.ScopeQuiet(context.Background()); err != nil || !q {
		t.Errorf("quiet: %v, %v", q, err)
	}
	setEvents(t, filepath.Join(h.scope, layout.HelpersDir), true)
	if q, err := h.f.ScopeQuiet(context.Background()); err != nil || q {
		t.Errorf("a populated helper leaf: %v, %v", q, err)
	}
	setEvents(t, filepath.Join(h.scope, layout.HelpersDir), false)
	setEvents(t, filepath.Join(h.scope, layout.VMsDir), true)
	if q, err := h.f.ScopeQuiet(context.Background()); err != nil || q {
		t.Errorf("populated: %v, %v", q, err)
	}
	if _, err := NewScope(ScopeOptions{}); err == nil {
		t.Error("a fence without a helper")
	}
}

// TestZeroScopeUnknown: a Scope not built by NewScope answers unknown and
// never panics.
func TestZeroScopeUnknown(t *testing.T) {
	var z Scope
	ctx := context.Background()
	if _, err := z.Absent(ctx, "vm-1"); !errors.Is(err, ErrUnknown) {
		t.Errorf("Absent: %v", err)
	}
	if err := z.KillAndWait(ctx, "vm-1"); !errors.Is(err, ErrUnknown) {
		t.Errorf("KillAndWait: %v", err)
	}
	if err := z.KillHelpers(ctx, nil); !errors.Is(err, ErrUnknown) {
		t.Errorf("KillHelpers: %v", err)
	}
	if z.Valid() || (*Scope)(nil).Valid() {
		t.Error("a zero Scope is valid")
	}
}

// TestScopeGeneration: the generation is the watcher's while the scope is
// verified; unverified, or a Scope not built by NewScope, is unknown.
func TestScopeGeneration(t *testing.T) {
	h := newFence(t)
	if gen, err := h.f.Generation(context.Background()); err != nil || gen != h.src.gen {
		t.Fatalf("verified: %d, %v", gen, err)
	}
	h.src.ok = false
	if _, err := h.f.Generation(context.Background()); !errors.Is(err, ErrUnknown) {
		t.Errorf("unverified: %v", err)
	}
	var z Scope
	if _, err := z.Generation(context.Background()); !errors.Is(err, ErrUnknown) {
		t.Errorf("zero Scope: %v", err)
	}
}

// laterSource reports the scope verified from its n-th read on.
type laterSource struct {
	gen   uint64
	n     int64
	reads atomic.Int64
}

func (s *laterSource) VerifiedScope() (uint64, bool) {
	if s.reads.Add(1) >= s.n {
		return s.gen, true
	}
	return 0, false
}

// TestScopeWaitsForVerified: a scope that is not verified when the fence is
// asked (a watcher pass slow for a moment) is waited for, and the step
// goes on once it is verified again; never verified, the answer is unknown
// after the wait, or as soon as the caller's context ends. The wait never
// answers for a scope the source did not report verified.
func TestScopeWaitsForVerified(t *testing.T) {
	h := newFence(t)
	open := func() (cgroupfs.Dir, error) { return cgroupfs.Open(h.scope, cgroupfs.Options{Statfs: fakeCgroup2}) }
	build := func(src ScopeSource, wait time.Duration) *Scope {
		t.Helper()
		f, err := NewScope(ScopeOptions{VMM: h.vmm, Source: src, OpenScope: open, Wait: wait, Poll: time.Millisecond})
		if err != nil {
			t.Fatal(err)
		}
		return f
	}
	ctx := context.Background()

	later := &laterSource{gen: h.src.gen, n: 5}
	f := build(later, 5*time.Second)
	if absent, err := f.Absent(ctx, "vm-1"); err != nil || !absent {
		t.Fatalf("absent after the wait: %v, %v", absent, err)
	}
	if later.reads.Load() < 5 {
		t.Errorf("answered after %d reads", later.reads.Load())
	}
	later = &laterSource{gen: h.src.gen, n: 5}
	if gen, err := build(later, 5*time.Second).Generation(ctx); err != nil || gen != h.src.gen {
		t.Errorf("generation after the wait: %d, %v", gen, err)
	}
	later = &laterSource{gen: h.src.gen, n: 5}
	if err := build(later, 5*time.Second).KillAndWait(ctx, "vm-1"); err != nil {
		t.Errorf("kill after the wait: %v", err)
	}

	never := &source{gen: h.src.gen}
	start := time.Now()
	if _, err := build(never, 50*time.Millisecond).Absent(ctx, "vm-1"); !errors.Is(err, ErrUnknown) {
		t.Errorf("never verified: %v", err)
	}
	if d := time.Since(start); d < 50*time.Millisecond {
		t.Errorf("answered unknown after %v, before the wait ended", d)
	}
	cctx, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancel()
	start = time.Now()
	if _, err := build(never, time.Hour).Generation(cctx); !errors.Is(err, ErrUnknown) {
		t.Errorf("context ended: %v", err)
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Errorf("the wait outlived the context: %v", d)
	}
	if _, err := build(never, -1).Generation(ctx); !errors.Is(err, ErrUnknown) {
		t.Errorf("no wait: %v", err)
	}
}
