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
	"os"
	"testing"

	"golang.org/x/sys/unix"
)

// testGatePool is the pool every test request names; hs0Gate allows only it.
const testGatePool = "pool-a"

// poolGate allows the pools of its set; each pool is on the device of the
// test temporary directory unless dev names another.
type poolGate struct {
	allowed map[string]bool
	dev     map[string]uint64
}

func (g poolGate) SpawnAllowed(pool string) error {
	if g.allowed[pool] {
		return nil
	}
	return errors.New("the VM scope is not ordered after " + pool)
}

func (g poolGate) PoolDevice(pool string) (uint64, error) {
	if d, ok := g.dev[pool]; ok {
		return d, nil
	}
	var st unix.Stat_t
	if err := unix.Stat(os.TempDir(), &st); err != nil {
		return 0, err
	}
	return st.Dev, nil
}

var hs0Gate = poolGate{allowed: map[string]bool{testGatePool: true}}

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

// TestRunnerRefusesFilesOffThePool: the named pool is not trusted: a file
// on another device than the pool's is refused before anything reaches the
// helper (guard runner-pool-device).
func TestRunnerRefusesFilesOffThePool(t *testing.T) {
	hs := newHarness(t)
	hs.h.run = convert
	r, err := newRunner(hs.h, poolGate{allowed: map[string]bool{"pool-b": true}, dev: map[string]uint64{"pool-b": 1}}, hs.r.fence, osFileOps())
	if err != nil {
		t.Fatal(err)
	}
	n := len(hs.ev.list())
	req := hs.convertRequest()
	req.Pool = "pool-b"
	if _, err := r.Run(context.Background(), req); !errors.Is(err, ErrPoolMismatch) {
		t.Fatalf("%v, want ErrPoolMismatch", err)
	}
	if got := hs.ev.list(); len(got) != n {
		t.Errorf("a refused workload reached the helper: %v", got[n:])
	}
}
