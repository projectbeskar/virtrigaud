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

package opstore_test

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	"github.com/projectbeskar/virtrigaud/internal/operation/grantverify"
)

// The clock-floor reset at the store: the pins an enrolment takes, a reset
// applied once in one commit with its clock floor, its refusals, and the
// clock probation it starts, which only an independent time proof ends
// (guards reset-*, probation-*).

// resetWallNow is the wall clock of the reset tests.
var resetWallNow = time.Date(2026, 12, 15, 11, 0, 0, 0, time.UTC)

// testResetPins and testTimePins are the pins of the reset harness: one
// reset issuer, time sources a, b and c.
var (
	testResetPins = []grantverify.ClockPin{{Key: bytes.Repeat([]byte{0xA1}, 32), NotAfter: resetWallNow.Add(24 * time.Hour)}}
	testTimePins  = []grantverify.ClockPin{
		{Name: "src-a", Key: bytes.Repeat([]byte{0xB1}, 32), NotAfter: resetWallNow.Add(24 * time.Hour)},
		{Name: "src-b", Key: bytes.Repeat([]byte{0xB2}, 32), NotAfter: resetWallNow.Add(24 * time.Hour)},
		{Name: "src-c", Key: bytes.Repeat([]byte{0xB3}, 32), NotAfter: resetWallNow.Add(24 * time.Hour)},
	}
)

// resetHarness is an enrolled fencing-mode store that took pins, attested
// once, activated at generation 3 (log position 3/1).
func resetHarness(t *testing.T, reset, timePins []grantverify.ClockPin) (*harness, []byte) {
	t.Helper()
	h := newHarness(t)
	h.opts = func(o *opstore.Options) { o.Fencing = true }
	h.boot()
	if err := h.s.Enrol(t.Context(), opstore.Enrolment{HostID: "host-1", ID: h.enrol, ProviderUID: h.provider, InstallID: testInstall,
		StartEpoch: h.start, FenceFloor: testFloor, ResetPins: reset, TimePins: timePins}); err != nil {
		t.Fatalf("enrol: %v", err)
	}
	c := fencingAttest(t, h, nil)
	atGeneration(t, h, c, 3, 1)
	return h, c
}

// sourceKeyDigests are the digests of the keys testTimePins pin for
// sources.
func sourceKeyDigests(sources []string) [][]byte {
	out := make([][]byte, 0, len(sources))
	for _, n := range sources {
		for _, p := range testTimePins {
			if p.Name == n {
				d := sha256.Sum256(p.Key)
				out = append(out, d[:])
			}
		}
	}
	return out
}

// resetReq is a reset of request uid to generation gen at log sequence seq
// from sources (the keys testTimePins pin for them), at the activated
// epoch, writing the clock floor rec.
func resetReq(h *harness, gen, seq uint64, uid string, sources []string, rec string) opstore.ClockResetRequest {
	return opstore.ClockResetRequest{EnrolmentID: h.enrol, Epoch: opstore.Epoch{Counter: testFloor + 1, Holder: holderOf(1)},
		Generation: gen, GenerationFloor: gen - 1, EALSeq: seq, RequestUID: uid, RecordDigest: digestFor("reset " + uid),
		CustodySources: sources, CustodyKeyDigests: sourceKeyDigests(sources), Wall: resetWallNow, FloorBefore: resetWallNow.Add(365 * 24 * time.Hour), ResetFloor: resetWallNow,
		ClockFloor: floorRecord(rec, nil)}
}

// TestClockReset_AppliedOnceIntoProbation: an enrolment keeps the pins it
// took; a reset raises the minimum generation, journals its request and
// record, writes the clock floor in the same commit and starts probation;
// the same record again is already applied, nothing changed (guards
// reset-pins-at-enrolment, reset-already-applied, reset-enters-probation).
func TestClockReset_AppliedOnceIntoProbation(t *testing.T) {
	h, _ := resetHarness(t, testResetPins, testTimePins)
	reset, timePins, ok, err := h.s.ClockPins(t.Context())
	if err != nil || !ok || len(reset) != 1 || len(timePins) != 3 || !bytes.Equal(reset[0].Key, testResetPins[0].Key) ||
		!timePins[2].NotAfter.Equal(testTimePins[2].NotAfter) {
		t.Fatalf("pins: %+v %+v %v %v", reset, timePins, ok, err)
	}
	r := resetReq(h, 4, 5, "req-r", []string{"src-a", "src-b"}, "reset-floor")
	res, err := h.s.ClockReset(t.Context(), r)
	if err != nil || res.Outcome != opstore.ClockResetApplied {
		t.Fatalf("reset: %+v %v", res, err)
	}
	st := fencingState(t, h)
	if st.MinGeneration != 4 || !st.Probation || !slices.Equal(st.ProbationSources, []string{"src-a", "src-b"}) || st.ClockResets != 1 ||
		st.ConsumedRequests != 1 || !bytes.Equal(st.AppliedCeremonyDigest, r.RecordDigest) {
		t.Fatalf("after the reset: %+v", st)
	}
	if got := storedFloor(t, h); got != "reset-floor" {
		t.Fatalf("the clock floor was not written with the reset: %q", got)
	}
	if applied, err := h.s.ClockResetApplied(t.Context(), r.RecordDigest); err != nil || !applied {
		t.Fatalf("applied: %v %v", applied, err)
	}
	r.ClockFloor = floorRecord("again", nil)
	res, err = h.s.ClockReset(t.Context(), r)
	if err != nil || res.Outcome != opstore.ClockResetAlreadyApplied || storedFloor(t, h) != "reset-floor" {
		t.Fatalf("again: %+v %v %q", res, err, storedFloor(t, h))
	}
	if st := fencingState(t, h); st.ClockResets != 1 || st.ConsumedRequests != 1 {
		t.Fatalf("the same record applied twice: %+v", st)
	}
}

// TestClockReset_Refusals: a reset of an enrolment without a reset pin, at a
// stale epoch, below the minimum generation or too far above it, at or
// in a generation a reset applied already, of a consumed request, or whose
// time sources leave no other current time pin, is refused and changes
// nothing; so is one whose only pin independent by name has the key of one
// of its time sources, and one without a key digest per time source
// (guards reset-pins-at-enrolment, reset-generation-bump, reset-replay,
// reset-independent-time-pin, reset-independent-time-pin-key).
func TestClockReset_Refusals(t *testing.T) {
	sources := []string{"src-a", "src-b"}
	// srcD pins src-a's key under another name.
	srcD := grantverify.ClockPin{Name: "src-d", Key: testTimePins[0].Key, NotAfter: resetWallNow.Add(24 * time.Hour)}
	for name, tc := range map[string]struct {
		reset  []grantverify.ClockPin
		pins   []grantverify.ClockPin
		before func(*testing.T, *harness, []byte)
		req    func(*harness) opstore.ClockResetRequest
		check  func(*testing.T, error)
	}{
		"no reset pin": {reset: []grantverify.ClockPin{}, req: func(h *harness) opstore.ClockResetRequest {
			return resetReq(h, 4, 5, "req-r", sources, "x")
		}, check: func(t *testing.T, err error) {
			if !errors.Is(err, opstore.ErrNoResetPins) {
				t.Fatalf("err = %v", err)
			}
		}},
		"stale epoch": {req: func(h *harness) opstore.ClockResetRequest {
			r := resetReq(h, 4, 5, "req-r", sources, "x")
			r.Epoch = opstore.Epoch{Counter: testFloor, Holder: holderOf(1)}
			return r
		}, check: func(t *testing.T, err error) { wantFencingRefusal(t, err, opstore.ReasonStaleEpoch) }},
		"generation floor below the minimum": {req: func(h *harness) opstore.ClockResetRequest {
			return resetReq(h, 3, 5, "req-r", sources, "x")
		}, check: func(t *testing.T, err error) {
			if !errors.Is(err, opstore.ErrGenerationBelowMinimum) {
				t.Fatalf("err = %v", err)
			}
		}},
		"generation too far above": {req: func(h *harness) opstore.ClockResetRequest {
			return resetReq(h, 3+opstore.GenerationJumpBound+1, 5, "req-r", sources, "x")
		}, check: func(t *testing.T, err error) { wantFencingRefusal(t, err, opstore.ReasonJumpTooLarge) }},
		"a second reset in the generation one applied": {before: func(t *testing.T, h *harness, _ []byte) {
			if _, err := h.s.ClockReset(t.Context(), resetReq(h, 4, 7, "req-first", sources, "first")); err != nil {
				t.Fatal(err)
			}
		}, req: func(h *harness) opstore.ClockResetRequest {
			return resetReq(h, 4, 8, "req-r", sources, "x")
		}, check: func(t *testing.T, err error) {
			if !errors.Is(err, opstore.ErrGenerationBelowMinimum) {
				t.Fatalf("err = %v", err)
			}
		}},
		"consumed request": {before: func(t *testing.T, h *harness, _ []byte) {
			if err := h.s.ConsumeRequest(t.Context(), "req-r"); err != nil {
				t.Fatal(err)
			}
		}, req: func(h *harness) opstore.ClockResetRequest {
			return resetReq(h, 4, 5, "req-r", sources, "x")
		}, check: func(t *testing.T, err error) { wantFencingRefusal(t, err, opstore.ReasonRequestConsumed) }},
		"no independent time pin": {req: func(h *harness) opstore.ClockResetRequest {
			return resetReq(h, 4, 5, "req-r", []string{"src-a", "src-b", "src-c"}, "x")
		}, check: func(t *testing.T, err error) {
			if !errors.Is(err, opstore.ErrNoIndependentTimePin) {
				t.Fatalf("err = %v", err)
			}
		}},
		"the only pin independent by name has a custody source's key": {pins: []grantverify.ClockPin{testTimePins[0], testTimePins[1], srcD},
			req: func(h *harness) opstore.ClockResetRequest {
				return resetReq(h, 4, 5, "req-r", sources, "x")
			}, check: func(t *testing.T, err error) {
				if !errors.Is(err, opstore.ErrNoIndependentTimePin) {
					t.Fatalf("err = %v", err)
				}
			}},
		"not one key digest per source": {req: func(h *harness) opstore.ClockResetRequest {
			r := resetReq(h, 4, 5, "req-r", sources, "x")
			r.CustodyKeyDigests = r.CustodyKeyDigests[:1]
			return r
		}, check: func(t *testing.T, err error) {
			if !errors.Is(err, opstore.ErrInvalidRequest) {
				t.Fatalf("err = %v", err)
			}
		}},
		"the independent pin's cryptoperiod ended": {req: func(h *harness) opstore.ClockResetRequest {
			r := resetReq(h, 4, 5, "req-r", sources, "x")
			r.Wall = resetWallNow.Add(25 * time.Hour)
			return r
		}, check: func(t *testing.T, err error) {
			if !errors.Is(err, opstore.ErrNoIndependentTimePin) {
				t.Fatalf("err = %v", err)
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			pins := testResetPins
			if tc.reset != nil {
				pins = tc.reset
			}
			timePins := testTimePins
			if tc.pins != nil {
				timePins = tc.pins
			}
			h, c := resetHarness(t, pins, timePins)
			if tc.before != nil {
				tc.before(t, h, c)
			}
			before := fencingState(t, h)
			floor := storedFloor(t, h)
			_, err := h.s.ClockReset(t.Context(), tc.req(h))
			tc.check(t, err)
			after := fencingState(t, h)
			if after.MinGeneration != before.MinGeneration || after.ClockResets != before.ClockResets || after.Probation != before.Probation ||
				storedFloor(t, h) != floor {
				t.Fatalf("a refused reset changed the store: %+v -> %+v", before, after)
			}
		})
	}
}

// TestClockReset_Probation: in probation an operation, a ledger mark and a
// jump approval are refused CLOCK_PROBATION while an activation and a
// quarantine are not; a time synchronisation with no proof, a proof from a
// source the reset used, or one from a source pinned under another name
// with the key of a source the reset used, leaves probation on; one from
// another source ends it, in the catch-up's commit, and operations run
// again (guards probation-refuses-grants, probation-ends-on-proof,
// probation-ends-on-proof-key).
func TestClockReset_Probation(t *testing.T) {
	// src-d pins src-a's key under another name.
	srcD := grantverify.ClockPin{Name: "src-d", Key: testTimePins[0].Key, NotAfter: resetWallNow.Add(24 * time.Hour)}
	h, c := resetHarness(t, testResetPins, append(slices.Clone(testTimePins), srcD))
	if _, err := h.s.ClockReset(t.Context(), resetReq(h, 4, 5, "req-r", []string{"src-a", "src-b"}, "reset")); err != nil {
		t.Fatal(err)
	}
	hw := fencingState(t, h).HW
	r := fencedReq(h, "vm-p", hw, c)
	r.FencingGeneration = 4
	if d := h.admit(r); !d.IsRefusal(opstore.RefusalClockProbation) || d.Refusal.DefiniteNotPerformed() ||
		d.Refusal.Reason() != opstore.ReasonClockProbation {
		t.Fatalf("an operation in probation: %+v", d)
	}
	_, err := h.s.Admin(t.Context(), opstore.AdminRequest{EnrolmentID: h.enrol, Epoch: opstore.Epoch{Counter: hw.Counter + 5, Holder: holderOf(2)},
		Generation: 4, Action: opstore.AdminActionJumpApproval, RequestUID: "req-j", StoreID: storeIDOf(h)})
	wantFencingRefusal(t, err, opstore.ReasonClockProbation)
	if _, err := activate(t, h, c, grant(h, hw.Counter+1, holderOf(1), 4, 6)); err != nil {
		t.Fatalf("an activation in probation: %v", err)
	}
	hw = fencingState(t, h).HW
	sync := func(rec string, sources ...string) opstore.TimeSyncResult {
		t.Helper()
		res, err := h.s.TimeSync(t.Context(), opstore.TimeSyncRequest{EnrolmentID: h.enrol, Epoch: hw, Generation: 4,
			ClockFloor: floorRecord(rec, nil), ProofSources: sources})
		if err != nil {
			t.Fatalf("time sync: %v", err)
		}
		return res
	}
	if res := sync("no-proof"); res.ProbationEnded || !fencingState(t, h).Probation {
		t.Fatal("a time synchronisation without a proof ended probation")
	}
	if res := sync("same-source", "src-b"); res.ProbationEnded || !fencingState(t, h).Probation {
		t.Fatal("a proof from a source the reset used ended probation")
	}
	if res := sync("same-key", "src-d"); res.ProbationEnded || !fencingState(t, h).Probation {
		t.Fatal("a proof from a reset source's key pinned under another name ended probation")
	}
	if res := sync("independent", "src-b", "src-c"); !res.ProbationEnded || fencingState(t, h).Probation {
		t.Fatal("an independent proof did not end probation")
	}
	if got := storedFloor(t, h); got != "independent" {
		t.Fatalf("the catch-up was not committed with the end of probation: %q", got)
	}
	r = fencedReq(h, "vm-after", hw, c)
	r.FencingGeneration = 4
	h.do(r)
}

// storeIDOf is the identifier of h's store.
func storeIDOf(h *harness) []byte {
	id := h.s.Position().StoreID
	return id[:]
}
