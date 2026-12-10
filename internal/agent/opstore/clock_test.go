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
	"errors"
	"testing"

	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
)

// The clock floor catch-ups of host-scoped fencing: written in the same
// transaction as the attestation or time synchronisation they belong to,
// and never by a refused one.

// floorRecord returns an update that writes rec and records what was stored.
func floorRecord(rec string, seen *[]byte) opstore.ClockFloorUpdate {
	return func(stored []byte) ([]byte, error) {
		if seen != nil {
			*seen = bytes.Clone(stored)
		}
		return []byte(rec), nil
	}
}

// storedFloor reads the clock floor record.
func storedFloor(t *testing.T, h *harness) string {
	t.Helper()
	rec, _, err := h.s.LoadClockFloor(t.Context())
	if err != nil {
		t.Fatalf("load clock floor: %v", err)
	}
	return string(rec)
}

func TestFencingClock_AttestCommitsCatchUp(t *testing.T) {
	h, _ := fencingHarness(t)
	// A re-attestation that changes no fencing state still commits its
	// catch-up.
	fencingAttest(t, h, func(r *opstore.AttestRequest) { r.Fencing.ClockFloor = floorRecord("first", nil) })
	if got := storedFloor(t, h); got != "first" {
		t.Fatalf("stored floor %q, want the catch-up", got)
	}
	// A refused attestation writes nothing.
	_, reattest := h.s.Attestation()
	st := fencingState(t, h)
	r := opstore.AttestRequest{Session: session(), Ledger: h.s.Position(), Reattest: reattest, Fencing: &opstore.AttestFencing{
		Grant: grant(h, st.HW.Counter, st.HW.Holder, 1, 1), IssuedFloor: st.HW.Counter + 1, HWAcked: st.HW,
		ClockFloor: floorRecord("refused", nil)}}
	res, err := h.s.Attest(t.Context(), r)
	if opstore.FencingReason(err) != opstore.ReasonStaleIssued || res.ClockFloorWritten {
		t.Fatalf("stale issued: %+v %v", res, err)
	}
	if got := storedFloor(t, h); got != "first" {
		t.Fatalf("a refused attestation wrote the floor: %q", got)
	}
	// An attestation that raises the epoch commits the catch-up with it, and
	// the update sees the stored record.
	var seen []byte
	r.Fencing.Grant, r.Fencing.IssuedFloor = grant(h, st.HW.Counter+2, holderOf(2), 1, 2), st.HW.Counter+2
	r.Fencing.ClockFloor = floorRecord("second", &seen)
	res, err = h.s.Attest(t.Context(), r)
	if err != nil || !res.Raised || !res.ClockFloorWritten {
		t.Fatalf("attest: %+v %v", res, err)
	}
	if got := storedFloor(t, h); got != "second" || string(seen) != "first" {
		t.Fatalf("stored %q, update saw %q", got, seen)
	}
	// An update that fails aborts the attestation: nothing changes.
	before := h.s.Position()
	r.Session, r.Fencing.Grant, r.Fencing.IssuedFloor = session(), grant(h, st.HW.Counter+3, holderOf(3), 1, 3), st.HW.Counter+3
	r.Fencing.ClockFloor = func([]byte) ([]byte, error) { return nil, errors.New("refused by the floor") }
	if _, err := h.s.Attest(t.Context(), r); err == nil {
		t.Fatal("a failing catch-up did not fail the attestation")
	}
	if fencingState(t, h).HW.Counter != st.HW.Counter+2 || h.s.Position() != before {
		t.Fatal("a failed attestation changed the store")
	}
}

func TestFencingClock_TimeSync(t *testing.T) {
	h, _ := fencingHarness(t)
	hw := fencingState(t, h).HW
	req := func(e opstore.Epoch, gen uint64, rec string) opstore.TimeSyncRequest {
		return opstore.TimeSyncRequest{EnrolmentID: h.enrol, Epoch: e, Generation: gen, ClockFloor: floorRecord(rec, nil)}
	}
	// At another epoch: refused, nothing written.
	_, err := h.s.TimeSync(t.Context(), req(opstore.Epoch{Counter: hw.Counter + 1, Holder: holderOf(1)}, 1, "ahead"))
	wantFencingRefusal(t, err, opstore.ReasonEpochNotActivated)
	_, err = h.s.TimeSync(t.Context(), req(opstore.Epoch{Counter: hw.Counter - 1, Holder: holderOf(1)}, 1, "stale"))
	wantFencingRefusal(t, err, opstore.ReasonStaleEpoch)
	if got := storedFloor(t, h); got == "ahead" || got == "stale" {
		t.Fatalf("a refused time synchronisation wrote the floor: %q", got)
	}
	// Another enrolment: refused.
	bad := req(hw, 1, "other")
	bad.EnrolmentID = rid()
	if _, err := h.s.TimeSync(t.Context(), bad); !errors.Is(err, opstore.ErrEnrolmentNotActive) {
		t.Fatalf("another enrolment: %v", err)
	}
	// At the activated epoch: the catch-up is written.
	res, err := h.s.TimeSync(t.Context(), req(hw, 1, "synced"))
	if err != nil || !res.ClockFloorWritten || storedFloor(t, h) != "synced" {
		t.Fatalf("time sync: %+v %v %q", res, err, storedFloor(t, h))
	}
	// Without a catch-up: only checked.
	plain := req(hw, 1, "")
	plain.ClockFloor = nil
	if res, err := h.s.TimeSync(t.Context(), plain); err != nil || res.ClockFloorWritten {
		t.Fatalf("check only: %+v %v", res, err)
	}
	// A generation below the minimum is refused.
	fencingAttest(t, h, func(r *opstore.AttestRequest) { r.Fencing.Grant.Generation = 3 })
	if _, err := h.s.TimeSync(t.Context(), req(hw, 2, "old")); !errors.Is(err, opstore.ErrGenerationBelowMinimum) {
		t.Fatalf("below the minimum generation: %v", err)
	}
}

func TestFencingClock_TimeSyncNeedsAttestedFencingStore(t *testing.T) {
	h := newHarness(t)
	h.opts = func(o *opstore.Options) { o.Fencing = true }
	h.boot()
	if err := h.s.Enrol(t.Context(), opstore.Enrolment{HostID: "host-1", ID: h.enrol, ProviderUID: h.provider, InstallID: testInstall,
		StartEpoch: h.start, FenceFloor: testFloor}); err != nil {
		t.Fatalf("enrol: %v", err)
	}
	hw := opstore.Epoch{Counter: testFloor, Holder: zeroH()}
	if _, err := h.s.TimeSync(t.Context(), opstore.TimeSyncRequest{EnrolmentID: h.enrol, Epoch: hw, Generation: 1}); !errors.Is(err, opstore.ErrAttestState) {
		t.Fatalf("not attested: %v", err)
	}
	h.s.Journal().Quarantine(journal.LostIOError, "test")
	if _, err := h.s.TimeSync(t.Context(), opstore.TimeSyncRequest{EnrolmentID: h.enrol, Epoch: hw, Generation: 1}); !errors.Is(err, journal.ErrLost) {
		t.Fatalf("lost: %v", err)
	}
}
