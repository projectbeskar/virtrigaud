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

package replay_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/projectbeskar/virtrigaud/test/agent-lab/harness"
	"github.com/projectbeskar/virtrigaud/test/agent-lab/storage/check"
	"github.com/projectbeskar/virtrigaud/test/agent-lab/storage/jcorrupt"
	"github.com/projectbeskar/virtrigaud/test/agent-lab/storage/replay"
)

var pristine struct {
	once sync.Once
	dir  string
	err  error
}

// fixture returns the shared initialised harness.
func fixture(t *testing.T) *harness.Fixture {
	t.Helper()
	if os.Getuid() == 0 {
		if os.Getenv("CI") != "" {
			t.Fatal("running as root on CI: the in-process agent refuses root")
		}
		t.Skip("the in-process agent and signer refuse root; run as an unprivileged user")
	}
	pristine.once.Do(func() {
		root, err := os.MkdirTemp("", "replay-test-")
		if err != nil {
			pristine.err = err
			return
		}
		pristine.dir = filepath.Join(root, "h")
		_, pristine.err = harness.Init(context.Background(), pristine.dir, harness.InitOptions{})
	})
	if pristine.err != nil {
		t.Fatalf("init: %v", pristine.err)
	}
	f, err := harness.Load(pristine.dir)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func TestMain(m *testing.M) {
	code := m.Run()
	if pristine.dir != "" {
		_ = os.RemoveAll(filepath.Dir(pristine.dir))
	}
	os.Exit(code)
}

// crashImage copies the pristine state and pool: the image of a crash right
// after the start mark.
func crashImage(t *testing.T, f *harness.Fixture) (state, pool string) {
	t.Helper()
	dir := t.TempDir()
	state, pool = filepath.Join(dir, "state"), filepath.Join(dir, "pool")
	if err := replay.CopyTree(f.StateDir(), state); err != nil {
		t.Fatal(err)
	}
	if err := replay.CopyTree(f.PoolDir(), pool); err != nil {
		t.Fatal(err)
	}
	return state, pool
}

func ctx(t *testing.T) context.Context {
	c, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	t.Cleanup(cancel)
	return c
}

// emptyRecord is the record of a workload that crashed before its first
// operation.
func emptyRecord() *check.Record {
	return &check.Record{Version: check.RecordVersion, Topology: "two-device", Image: check.Image{Seed: 1, Size: 4096},
		Marks: []string{check.MarkStart}}
}

// The in-process end-to-end path of one case: the real agent starts on the
// image through the harness, reaches READY, its journal scrubs clean, and
// the classification passes.
func TestObserveAnIntactImagePasses(t *testing.T) {
	f := fixture(t)
	state, pool := crashImage(t, f)
	rec := emptyRecord()
	obs, err := replay.Observe(ctx(t), f, rec, replay.ObserveOptions{StateDir: state, PoolDir: pool,
		Ledger: &check.Position{StoreID: f.Manifest.Pristine.StoreID, Seq: f.Manifest.Pristine.Seq, Head: f.Manifest.Pristine.Head}})
	if err != nil {
		t.Fatal(err)
	}
	if obs.Event != harness.EventStarted || obs.State != harness.StateReady || obs.PostScrub != check.ScrubPassed || obs.PreScrub != "" {
		t.Fatalf("observation %+v", obs)
	}
	if c := check.Classify(rec, 0, "", obs); c.Verdict != check.VerdictPass {
		t.Fatalf("classification %+v", c)
	}
}

// A ledger position the image does not hold (a store that lost a position
// a manager saw) is a FAIL: the agent quarantines it.
func TestObserveALostLedgerPositionFails(t *testing.T) {
	f := fixture(t)
	state, pool := crashImage(t, f)
	p := f.Manifest.Pristine
	obs, err := replay.Observe(ctx(t), f, emptyRecord(), replay.ObserveOptions{StateDir: state, PoolDir: pool,
		Ledger: &check.Position{StoreID: p.StoreID, Seq: p.Seq + 5, Head: p.Head}})
	if err != nil {
		t.Fatal(err)
	}
	if c := check.Classify(emptyRecord(), 0, "", obs); c.Verdict != check.VerdictFail || obs.State == harness.StateReady {
		t.Fatalf("observation %+v, classification %+v", obs, c)
	}
}

// A ledger quarantine is answered rolled_back to the harness's Hello (a
// request that is not ledger-aware), but the agent's own reason is a ledger
// reason: as the outcome of a corrupted case it must FAIL, never pass as a
// journal rollback.
func TestALedgerRefusalAnsweredRolledBackIsNotAJournalReason(t *testing.T) {
	f := fixture(t)
	state, pool := crashImage(t, f)
	p := f.Manifest.Pristine
	obs, err := replay.Observe(ctx(t), f, emptyRecord(), replay.ObserveOptions{StateDir: state, PoolDir: pool,
		Ledger: &check.Position{StoreID: p.StoreID, Seq: p.Seq + 5, Head: p.Head}})
	if err != nil {
		t.Fatal(err)
	}
	if obs.Reason != "rolled_back" || !strings.HasPrefix(obs.RawReason, "ledger_") {
		t.Fatalf("answered %q, raw %q: want rolled_back and a ledger reason", obs.Reason, obs.RawReason)
	}
	obs.PreScrub = check.ScrubFailed // judge it as the outcome of a corrupted case
	if c := check.Classify(emptyRecord(), 0, "stale-page", obs); c.Verdict != check.VerdictFail {
		t.Fatalf("classification %+v", c)
	}
}

// Every corruption shape of the journal is detected: before the run by a
// scrub of a copy, and by the agent at start-up, which quarantines or refuses
// the store for a journal-corruption reason.
func TestObserveACorruptedJournalIsNotAccepted(t *testing.T) {
	f := fixture(t)
	for _, shape := range jcorrupt.Shapes {
		t.Run(string(shape), func(t *testing.T) {
			state, pool := crashImage(t, f)
			if shape == jcorrupt.StalePage {
				// The image's store must differ from the pristine one: run
				// the agent once on it so that it commits.
				if _, err := replay.Observe(ctx(t), f, emptyRecord(), replay.ObserveOptions{StateDir: state, PoolDir: pool}); err != nil {
					t.Fatal(err)
				}
			}
			obs, err := replay.Observe(ctx(t), f, emptyRecord(), replay.ObserveOptions{StateDir: state, PoolDir: pool, Corruption: shape, CorruptSeed: 1})
			if err != nil {
				t.Fatal(err)
			}
			c := check.Classify(emptyRecord(), 0, string(shape), obs)
			t.Logf("%s: %+v -> %s %v %v", shape, obs, c.Verdict, c.Failures, c.Notes)
			if obs.PreScrub != check.ScrubFailed {
				t.Errorf("the scrub before the run did not find the damage: %q", obs.PreScrub)
			}
			if c.Verdict != check.VerdictPass {
				t.Errorf("classification %+v", c)
			}
		})
	}
}
