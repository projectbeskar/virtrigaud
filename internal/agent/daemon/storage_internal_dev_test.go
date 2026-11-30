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
)

type fakePoolRecovery struct {
	failed    map[string]string
	recovered []string
}

func (f *fakePoolRecovery) MarkRecoveryFailed(name, detail string) { f.failed[name] = detail }
func (f *fakePoolRecovery) MarkRecovered(name string)              { f.recovered = append(f.recovered, name) }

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
		err := recoverPool(ctx, pm, cr, br, "pool-a")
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
	}
}
