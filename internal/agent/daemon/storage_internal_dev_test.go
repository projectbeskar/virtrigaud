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

package daemon

import (
	"context"
	"errors"
	"testing"

	"github.com/projectbeskar/virtrigaud/internal/agent/storage/cache"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/pool"
)

type fakePoolRecovery struct {
	failed    map[string]string
	recovered []string
	// pass is the verification pass request the pool owes, 0 when none;
	// finished records the requests ended, finishErr fails the end.
	pass      uint64
	finished  []uint64
	finishErr error
	events    []string
}

func (f *fakePoolRecovery) MarkRecoveryFailed(name, detail string) { f.failed[name] = detail }
func (f *fakePoolRecovery) MarkRecovered(name string) {
	f.recovered = append(f.recovered, name)
	f.events = append(f.events, "recovered")
}
func (f *fakePoolRecovery) VerifyPass(string) (uint64, bool) { return f.pass, f.pass != 0 }
func (f *fakePoolRecovery) FinishVerifyPass(_ context.Context, _ string, request uint64) error {
	f.events = append(f.events, "finish")
	if f.finishErr != nil {
		return f.finishErr
	}
	f.finished = append(f.finished, request)
	return nil
}

type fakeScrubber struct {
	err    error
	calls  int
	events *[]string
}

func (f *fakeScrubber) PassScrub(context.Context, string) (cache.ScrubResult, error) {
	f.calls++
	if f.events != nil {
		*f.events = append(*f.events, "scrub")
	}
	return cache.ScrubResult{}, f.err
}

type fakeRecoverer struct {
	err   error
	calls int
}

func (f *fakeRecoverer) Recover(context.Context, string) error { f.calls++; return f.err }

// A pool whose image cache or binding recovery fails is kept not ready with
// the failing layer named; a failed cache recovery skips the bindings'; a
// recovery that succeeds marks the pool recovered (guard
// storage-recovery-failure-holds-pool).
func TestRecoverPoolFailureKeepsPoolNotReady(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name          string
		cacheErr      error
		bindErr       error
		detail        string
		bindingsCalls int
	}{
		{"cache fails", errors.New("cache"), nil, recoveryFailedCache, 0},
		{"bindings fail", nil, errors.New("unresolved"), recoveryFailedBindings, 1},
		{"both succeed", nil, nil, "", 1},
	} {
		pm := &fakePoolRecovery{failed: map[string]string{}}
		cr, br := &fakeRecoverer{err: c.cacheErr}, &fakeRecoverer{err: c.bindErr}
		sc := &fakeScrubber{}
		err := recoverPool(ctx, pm, cr, sc, br, "pool-a")
		if (err != nil) != (c.detail != "") {
			t.Errorf("%s: err %v", c.name, err)
		}
		if pm.failed["pool-a"] != c.detail {
			t.Errorf("%s: marked failed %q, want %q", c.name, pm.failed["pool-a"], c.detail)
		}
		if br.calls != c.bindingsCalls {
			t.Errorf("%s: bindings recovered %d times", c.name, br.calls)
		}
		if (len(pm.recovered) == 1) != (c.detail == "") {
			t.Errorf("%s: recovered %v", c.name, pm.recovered)
		}
		if sc.calls != 0 || len(pm.finished) != 0 {
			t.Errorf("%s: a pool owing no pass was scrubbed (%d) or its pass ended (%v)", c.name, sc.calls, pm.finished)
		}
	}
}

// A pool that owes a verification pass: its recovery verifies the bindings,
// then deep-scrubs the cache, then ends the very request it started under,
// and only then marks the pool recovered. A scrub or an end that fails keeps
// the pool not ready and ends nothing (guards storage-verify-pass-scrubs,
// storage-verify-pass-ends).
func TestRecoverPoolRunsVerificationPass(t *testing.T) {
	ctx := context.Background()
	pm := &fakePoolRecovery{failed: map[string]string{}, pass: 7}
	sc := &fakeScrubber{events: &pm.events}
	if err := recoverPool(ctx, pm, &fakeRecoverer{}, sc, &fakeRecoverer{}, "pool-a"); err != nil {
		t.Fatalf("pass: %v", err)
	}
	if want := []string{"scrub", "finish", "recovered"}; len(pm.events) != len(want) || pm.events[0] != want[0] || pm.events[1] != want[1] || pm.events[2] != want[2] {
		t.Errorf("events %v, want %v", pm.events, want)
	}
	if len(pm.finished) != 1 || pm.finished[0] != 7 {
		t.Errorf("ended %v, want the request 7", pm.finished)
	}

	pm = &fakePoolRecovery{failed: map[string]string{}, pass: 7}
	sc = &fakeScrubber{err: errors.New("EIO"), events: &pm.events}
	if err := recoverPool(ctx, pm, &fakeRecoverer{}, sc, &fakeRecoverer{}, "pool-a"); err == nil {
		t.Fatal("a failed scrub fails the pass")
	}
	if pm.failed["pool-a"] != recoveryFailedScrub || len(pm.finished) != 0 || len(pm.recovered) != 0 {
		t.Errorf("failed scrub: failed %q, ended %v, recovered %v", pm.failed["pool-a"], pm.finished, pm.recovered)
	}

	pm = &fakePoolRecovery{failed: map[string]string{}, pass: 7, finishErr: errors.New("newer request")}
	if err := recoverPool(ctx, pm, &fakeRecoverer{}, &fakeScrubber{}, &fakeRecoverer{}, "pool-a"); err == nil {
		t.Fatal("a pass that cannot end fails")
	}
	if pm.failed["pool-a"] != recoveryFailedPass || len(pm.recovered) != 0 {
		t.Errorf("failed end: failed %q, recovered %v", pm.failed["pool-a"], pm.recovered)
	}

	pm = &fakePoolRecovery{failed: map[string]string{}, pass: 7}
	sc = &fakeScrubber{}
	if err := recoverPool(ctx, pm, &fakeRecoverer{}, sc, &fakeRecoverer{err: errors.New("journal")}, "pool-a"); err == nil {
		t.Fatal("a failed binding pass fails")
	}
	if sc.calls != 0 || len(pm.finished) != 0 {
		t.Errorf("failed bindings: scrubbed %d, ended %v", sc.calls, pm.finished)
	}
}

// The storage loop runs the recovery of a pool whose recovery failed, and
// of a pool that owes a verification pass, never of a ready one.
func TestOwesRecovery(t *testing.T) {
	for _, c := range []struct {
		st   pool.Status
		want bool
	}{
		{pool.Status{Reason: pool.ReasonRecoveryFailed}, true},
		{pool.Status{Reason: pool.ReasonRecovering, VerifyPass: true}, true},
		{pool.Status{Reason: pool.ReasonRecoveryFailed, VerifyPass: true}, true},
		{pool.Status{Reason: pool.ReasonRecovering}, false},
		{pool.Status{Reason: pool.ReasonReady, Ready: true}, false},
		{pool.Status{Reason: pool.ReasonFsyncFault, VerifyPass: true}, false},
	} {
		if got := owesRecovery(c.st); got != c.want {
			t.Errorf("%+v: owes recovery %t, want %t", c.st, got, c.want)
		}
	}
}

// A requested pass runs at once on a pool that owes one, also when its last
// pass failed or was superseded (RECOVERY_FAILED), never on a pool whose
// checks fail or that owes none.
func TestPassDue(t *testing.T) {
	for _, c := range []struct {
		st   pool.Status
		want bool
	}{
		{pool.Status{Reason: pool.ReasonRecovering, VerifyPass: true}, true},
		{pool.Status{Reason: pool.ReasonRecoveryFailed, VerifyPass: true}, true},
		{pool.Status{Reason: pool.ReasonRecoveryFailed}, false},
		{pool.Status{Reason: pool.ReasonRecovering}, false},
		{pool.Status{Reason: pool.ReasonFsyncFault, VerifyPass: true}, false},
		{pool.Status{Reason: pool.ReasonReady, Ready: true}, false},
	} {
		if got := passDue(c.st); got != c.want {
			t.Errorf("%+v: pass due %t, want %t", c.st, got, c.want)
		}
	}
}
