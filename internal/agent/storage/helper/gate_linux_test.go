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

package helper

import (
	"context"
	"errors"
	"testing"
)

// testGatePool is the pool every test request names; hs0Gate allows only it.
const testGatePool = "pool-a"

// poolGate allows the pools of its set.
type poolGate map[string]bool

func (g poolGate) SpawnAllowed(pool string) error {
	if g[pool] {
		return nil
	}
	return errors.New("the VM scope is not ordered after " + pool)
}

var hs0Gate = poolGate{testGatePool: true}

// TestRunnerRefusesUncoveredPool: a workload onto a pool the VM scope is not
// ordered after (the gate refuses it) is refused before anything reaches the
// helper or changes a file's access; a request without a pool is malformed
// (guard runner-mount-order-gate).
func TestRunnerRefusesUncoveredPool(t *testing.T) {
	hs := newHarness(t)
	hs.h.run = convert
	n := len(hs.ev.list())
	req := hs.convertRequest()
	req.Pool = "pool-new"
	if _, err := hs.r.Run(context.Background(), req); !errors.Is(err, ErrPoolNotCovered) {
		t.Fatalf("%v, want ErrPoolNotCovered", err)
	}
	if got := hs.ev.list(); len(got) != n {
		t.Errorf("a refused workload reached the helper: %v", got[n:])
	}
	assertAgentOnly(t, hs.src)
	assertAgentOnly(t, hs.out)

	req.Pool = ""
	if _, err := hs.r.Run(context.Background(), req); !errors.Is(err, ErrBadRequest) {
		t.Fatalf("%v, want ErrBadRequest", err)
	}

	req.Pool = testGatePool
	if _, err := hs.r.Run(context.Background(), req); err != nil {
		t.Fatalf("the covered pool: %v", err)
	}
}
