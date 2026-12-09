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

// Package bindingtest holds test doubles for the disk bindings: a pool layer
// over one directory with the pool layout, standing in for the real pool
// manager (whose registration needs a mounted filesystem), and a lock
// directory. Only tests import it; it is part of the development build
// only.
package bindingtest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/fsx"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/pool"
)

// Names of the test pool.
const (
	// PoolName is the test pool's name.
	PoolName = "pool-a"
	// PoolUUID is the test pool's identifier.
	PoolUUID = "0123456789abcdef0123456789abcdef"
)

// ErrCrashed is returned by a bump that simulates a crash after the marker
// was written and before the terminal committed.
var ErrCrashed = errors.New("bindingtest: simulated crash at the terminal")

// Pools is one pool directory with the pool layout: ready or recovering, a
// fault latch, a marker bump that commits the terminal (or fails as an fsync
// fault or a crash would), and a forward repair.
type Pools struct {
	t   testing.TB
	dir string
	j   *journal.Store
	rec func(string)

	mu  sync.Mutex // the pool mutex
	smu sync.Mutex // guards the fields below

	root       *fsx.Root
	ready      bool
	recovering bool
	free       uint64
	faults     []error
	repair     *pool.RepairRef
	bumps      int
	bumpFault  error
	bumpCrash  bool
	repairs    int
	quota      bool
	unenforced bool
}

// NewPools creates the pool directory under a test temporary directory.
// rec, when non-nil, receives "fs:<op>:<rel>" for every system call on the
// pool and "bump" for every bump. It skips the test when the filesystem
// lacks a birth time, user xattrs or POSIX ACLs.
func NewPools(t testing.TB, rec func(string)) *Pools {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "pool")
	if err := os.Mkdir(dir, 0o711); err != nil {
		t.Fatal(err)
	}
	for _, d := range []struct {
		n string
		m os.FileMode
	}{{"cache", 0o700}, {"cache/tmp", 0o700}, {"cache/sha256", 0o700}, {"cache/trash", 0o700}, {"staging", 0o700}, {"vms", 0o711}, {"trash", 0o700}} {
		if err := os.Mkdir(filepath.Join(dir, d.n), d.m); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(filepath.Join(dir, d.n), d.m); err != nil {
			t.Fatal(err)
		}
	}
	p := &Pools{t: t, dir: dir, rec: rec, ready: true, free: 1 << 40}
	p.Reopen()
	skipWithoutFeatures(t, p.root)
	return p
}

// SetJournal sets the store the bumps and repairs commit to.
func (p *Pools) SetJournal(j *journal.Store) { p.j = j }

// Dir is the pool's directory.
func (p *Pools) Dir() string { return p.dir }

// Reopen opens a fresh root with a fresh latch (a restart).
func (p *Pools) Reopen() {
	p.smu.Lock()
	defer p.smu.Unlock()
	if p.root != nil {
		_ = p.root.Close()
	}
	r, err := fsx.OpenRoot(p.dir, fsx.Options{Trace: func(e fsx.Event) {
		if p.rec != nil && e.Rel != "" {
			p.rec("fs:" + e.Op + ":" + e.Rel)
		}
	}})
	if err != nil {
		p.t.Fatal(err)
	}
	p.root = r
	p.t.Cleanup(func() { _ = r.Close() })
}

// SetState sets whether the pool is ready, or recovering.
func (p *Pools) SetState(ready, recovering bool) {
	p.smu.Lock()
	defer p.smu.Unlock()
	p.ready, p.recovering = ready, recovering
}

// SetQuota sets whether the pool reports per-binding project quotas.
func (p *Pools) SetQuota(on bool) {
	p.smu.Lock()
	defer p.smu.Unlock()
	p.quota = on
}

// SetUnenforced makes QuotaEnforced report false (a remount without
// enforced project quotas since start).
func (p *Pools) SetUnenforced(on bool) {
	p.smu.Lock()
	defer p.smu.Unlock()
	p.unenforced = on
}

// QuotaEnforced reports whether the pool reports quotas and its mount was
// not made unenforced.
func (p *Pools) QuotaEnforced(string) (bool, error) {
	p.smu.Lock()
	defer p.smu.Unlock()
	return p.quota && !p.unenforced, nil
}

// SetFree sets the free space Space reports.
func (p *Pools) SetFree(n uint64) {
	p.smu.Lock()
	defer p.smu.Unlock()
	p.free = n
}

// SetBumpFault makes every bump fail as an fsync fault (nil: succeed).
func (p *Pools) SetBumpFault(err error) {
	p.smu.Lock()
	defer p.smu.Unlock()
	p.bumpFault = err
}

// SetBumpCrash makes every bump simulate a crash between the marker and the
// terminal: the next start repairs that operation forward.
func (p *Pools) SetBumpCrash(on bool) {
	p.smu.Lock()
	defer p.smu.Unlock()
	p.bumpCrash = on
}

// Faults returns the number of faults recorded.
func (p *Pools) Faults() int {
	p.smu.Lock()
	defer p.smu.Unlock()
	return len(p.faults)
}

// Repairs returns the number of forward repairs committed.
func (p *Pools) Repairs() int {
	p.smu.Lock()
	defer p.smu.Unlock()
	return p.repairs
}

// Root implements the pool layer's Root.
func (p *Pools) Root(name string, recovery bool) (*fsx.Root, error) {
	p.smu.Lock()
	defer p.smu.Unlock()
	if name != PoolName {
		return nil, errors.New("no such pool")
	}
	if !p.ready && (!recovery || !p.recovering) {
		return nil, errors.New("pool not ready")
	}
	if err := p.root.Latch().Check(); err != nil {
		return nil, err
	}
	return p.root, nil
}

// Locked runs fn under the pool mutex.
func (p *Pools) Locked(_ string, fn func() error) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return fn()
}

// Space reports the free space set with SetFree.
func (p *Pools) Space(string) (uint64, uint64, error) {
	p.smu.Lock()
	defer p.smu.Unlock()
	return p.free, 4 << 40, nil
}

// RecordFault records the fault; the pool is then not ready.
func (p *Pools) RecordFault(_ context.Context, _ string, _ opstore.OpRef, cause error) error {
	p.smu.Lock()
	defer p.smu.Unlock()
	p.faults = append(p.faults, cause)
	p.ready = false
	return nil
}

// Bump commits the terminal (or fails as configured).
func (p *Pools) Bump(ctx context.Context, _ string, req pool.BumpRequest) (uint64, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.smu.Lock()
	usable := p.ready || (req.Recovery && p.recovering && p.repair == nil)
	fault, crash := p.bumpFault, p.bumpCrash
	p.smu.Unlock()
	if !usable {
		return 0, errors.New("pool not ready")
	}
	if crash {
		p.smu.Lock()
		p.repair = &pool.RepairRef{Ref: req.Ref, Step: req.Step}
		p.smu.Unlock()
		return 0, ErrCrashed
	}
	if fault != nil {
		if _, err := p.j.Update(ctx, func(tx *journal.Tx) error { return req.Hold(tx, pool.HoldFsyncError) }); err != nil {
			return 0, err
		}
		return 0, fmt.Errorf("%w: %w", pool.ErrInDoubt, fault)
	}
	if _, err := p.j.Update(ctx, req.Terminal); err != nil {
		return 0, err
	}
	p.smu.Lock()
	p.bumps++
	n := p.bumps
	p.smu.Unlock()
	if p.rec != nil {
		p.rec("bump")
	}
	return uint64(n), nil // #nosec G115 -- a count
}

// RepairPending names the operation a crashed bump left for repair.
func (p *Pools) RepairPending(string) (pool.RepairRef, bool) {
	p.smu.Lock()
	defer p.smu.Unlock()
	if p.repair == nil {
		return pool.RepairRef{}, false
	}
	return *p.repair, true
}

// CommitRepair commits that operation's first record.
func (p *Pools) CommitRepair(ctx context.Context, _ string, ref opstore.OpRef, step uint16, fn func(tx *journal.Tx) error) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.smu.Lock()
	r := p.repair
	p.smu.Unlock()
	if r == nil || !bytes.Equal(r.Ref.OpID, ref.OpID) || r.Step != step {
		return pool.ErrNoRepair
	}
	if _, err := p.j.Update(ctx, fn); err != nil {
		return err
	}
	p.smu.Lock()
	p.repair = nil
	p.repairs++
	p.smu.Unlock()
	return nil
}

// PoolStatus reports the pool's status.
func (p *Pools) PoolStatus(name string) (pool.Status, bool) {
	if name != PoolName {
		return pool.Status{}, false
	}
	p.smu.Lock()
	defer p.smu.Unlock()
	st := pool.Status{Name: PoolName, Path: p.dir, Ready: p.ready, Reason: pool.ReasonReady, PoolUUID: PoolUUID, Quota: p.quota}
	switch {
	case p.ready:
	case p.recovering:
		st.Reason = pool.ReasonRecovering
	default:
		st.Reason = pool.ReasonFsyncFault
	}
	return st, true
}

// Status reports the one pool.
func (p *Pools) Status() []pool.Status {
	st, _ := p.PoolStatus(PoolName)
	return []pool.Status{st}
}

// RecoveryDone makes a recovering pool ready.
func (p *Pools) RecoveryDone() {
	p.smu.Lock()
	defer p.smu.Unlock()
	if p.recovering {
		p.ready, p.recovering = true, false
	}
}

// skipWithoutFeatures skips when the filesystem lacks a birth time, user
// xattrs or POSIX ACLs (covered by the testbed runs).
func skipWithoutFeatures(t testing.TB, root *fsx.Root) {
	t.Helper()
	f, err := root.CreateFile(".feature-probe", 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = f.Close()
		if d, err := root.Dir(); err == nil {
			_ = d.Unlink(".feature-probe", false)
			_ = d.Close()
		}
	}()
	if _, err := f.Statx(); errors.Is(err, fsx.ErrNoBtime) {
		t.Skip("the runner's filesystem reports no birth time; covered by the testbed run")
	}
	if err := f.SetXattr("user.vrtg.t", []byte("1")); err != nil {
		t.Skipf("the runner's filesystem has no user xattrs (%v); covered by the testbed run", err)
	}
	if err := f.ApplyACL(fsx.ModelAFileACL(61234, fsx.PermR)); err != nil {
		t.Skipf("the runner's filesystem has no POSIX ACLs (%v); covered by the testbed run", err)
	}
}

// LockDir creates a state directory with the binding lock file and returns
// its root.
func LockDir(t testing.TB) *fsx.Root {
	t.Helper()
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "locks"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "locks", "bindings.lock"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	r, err := fsx.OpenRoot(dir, fsx.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	return r
}
