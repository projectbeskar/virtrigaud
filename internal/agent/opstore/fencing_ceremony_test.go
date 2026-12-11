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
	"fmt"
	"testing"

	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	"github.com/projectbeskar/virtrigaud/internal/operation/grantverify"
)

// Host-scoped fencing across a restore ceremony: a verified ceremony record
// beside an attestation or activation raises the jump bounds once, its
// request is journalled with the fencing state it sets, and nothing is ever
// lowered (guards ceremony-*).

// advance is a verified generation advance record of request uid to gen;
// verified reports that its ceremony took no margin.
func advance(gen uint64, uid string, verified bool) *grantverify.CeremonyRecord {
	return &grantverify.CeremonyRecord{Kind: grantverify.CeremonyAdvance, Digest: digestFor(fmt.Sprintf("advance %d %s", gen, uid)),
		ProviderUID: "provider-uid-1", Generation: gen, RequestUID: uid, VerifiedCurrent: verified}
}

// restore is a verified restore record of request uid opening incarnation
// gen with counter floor floor and old head (oldGen, oldSeq).
func restore(gen uint64, uid string, floor, oldGen, oldSeq uint64) *grantverify.CeremonyRecord {
	return &grantverify.CeremonyRecord{Kind: grantverify.CeremonyRestore, Digest: digestFor(fmt.Sprintf("restore %d %s", gen, uid)),
		ProviderUID: "provider-uid-1", Generation: gen, RequestUID: uid, CounterFloor: floor, OldHeadGeneration: oldGen,
		OldHeadSeq: oldSeq}
}

// digestFor is a 32-byte digest derived from s.
func digestFor(s string) []byte {
	d := make([]byte, 32)
	copy(d, s)
	d[31] = byte(len(s))
	return d
}

// withCeremony is g carrying c.
func withCeremony(g opstore.AuthorityGrant, c *grantverify.CeremonyRecord) opstore.AuthorityGrant {
	g.Ceremony = c
	return g
}

// atGeneration activates h at generation gen (no record), log position seq.
func atGeneration(t *testing.T, h *harness, c []byte, gen, seq uint64) {
	t.Helper()
	if _, err := activate(t, h, c, grant(h, testFloor+1, holderOf(1), gen, seq)); err != nil {
		t.Fatalf("activate at generation %d: %v", gen, err)
	}
}

// TestFencingCeremony_GenerationJump: without a record the generation moves
// by at most GenerationJumpBound; a record whose ceremony took the margin
// allows up to CeremonyGenerationJumpBound, one that verified its head
// current only the ordinary bound.
func TestFencingCeremony_GenerationJump(t *testing.T) {
	h, c := fencingHarness(t)
	atGeneration(t, h, c, 3, 1)
	far := 3 + opstore.GenerationJumpBound + 1
	_, err := activate(t, h, c, grant(h, testFloor+1, holderOf(1), far, 1))
	wantFencingRefusal(t, err, opstore.ReasonJumpTooLarge)
	_, err = activate(t, h, c, withCeremony(grant(h, testFloor+1, holderOf(1), far, 1), advance(far, "req-v", true)))
	wantFencingRefusal(t, err, opstore.ReasonJumpTooLarge)
	beyond := 3 + opstore.CeremonyGenerationJumpBound + 1
	_, err = activate(t, h, c, withCeremony(grant(h, testFloor+1, holderOf(1), beyond, 1), advance(beyond, "req-m", false)))
	wantFencingRefusal(t, err, opstore.ReasonJumpTooLarge)
	if st := fencingState(t, h); st.MinGeneration != 3 || st.ConsumedRequests != 0 {
		t.Fatalf("a refused record changed the state: %+v", st)
	}
	edge := 3 + opstore.CeremonyGenerationJumpBound
	res, err := activate(t, h, c, withCeremony(grant(h, testFloor+1, holderOf(1), edge, 1), advance(edge, "req-m", false)))
	if err != nil || res.Outcome != opstore.ActivateAlreadyApplied {
		t.Fatalf("at the margin bound: %+v %v", res, err)
	}
	st := fencingState(t, h)
	if st.MinGeneration != edge || st.ConsumedRequests != 1 || !bytes.Equal(st.AppliedCeremonyDigest, advance(edge, "req-m", false).Digest) {
		t.Fatalf("after the record: %+v", st)
	}
	if opstore.CeremonyGenerationJumpBound != 256+1+16 {
		t.Fatalf("margin bound %d", opstore.CeremonyGenerationJumpBound)
	}
}

// TestFencingCeremony_EpochJump: only a restore record lets the activated
// epoch jump beyond ActivationJumpBound, and only to just above its counter
// floor; a generation advance never does.
func TestFencingCeremony_EpochJump(t *testing.T) {
	h, c := fencingHarness(t)
	atGeneration(t, h, c, 3, 1)
	floor := uint64(4) << 40
	e := floor + 1
	_, err := activate(t, h, c, grant(h, e, holderOf(2), 4, 2))
	wantFencingRefusal(t, err, opstore.ReasonJumpTooLarge)
	_, err = activate(t, h, c, withCeremony(grant(h, e, holderOf(2), 4, 2), advance(4, "req-a", true)))
	wantFencingRefusal(t, err, opstore.ReasonJumpTooLarge)
	_, err = activate(t, h, c, withCeremony(grant(h, floor+opstore.ActivationJumpBound+1, holderOf(2), 4, 2), restore(4, "req-r", floor, 3, 1)))
	wantFencingRefusal(t, err, opstore.ReasonJumpTooLarge)
	_, err = activate(t, h, c, withCeremony(grant(h, floor, holderOf(2), 4, 2), restore(4, "req-r", floor, 3, 1)))
	wantFencingRefusal(t, err, opstore.ReasonJumpTooLarge)
	res, err := activate(t, h, c, withCeremony(grant(h, e, holderOf(2), 4, 2), restore(4, "req-r", floor, 3, 1)))
	if err != nil || res.Outcome != opstore.ActivateApplied {
		t.Fatalf("restore record: %+v %v", res, err)
	}
	st := fencingState(t, h)
	if st.HW.Counter != e || st.MinGeneration != 4 || st.EALPosition == nil || *st.EALPosition != (opstore.EALPosition{Generation: 4, Seq: 2}) {
		t.Fatalf("after the restore: %+v", st)
	}
	// The next term within the generation moves by the ordinary bound.
	if _, err := activate(t, h, c, grant(h, e+1, holderOf(3), 4, 3)); err != nil {
		t.Fatalf("the next term: %v", err)
	}
}

// TestFencingCeremony_Replay: the record last applied may come again and
// changes nothing; a record of an executed request with another digest is
// refused; a record below the minimum generation is refused; a record that
// needs a new entry in a full journal is refused. None changes anything.
func TestFencingCeremony_Replay(t *testing.T) {
	h, c := fencingHarness(t)
	atGeneration(t, h, c, 3, 1)
	a := advance(4, "req-1", true)
	if _, err := activate(t, h, c, withCeremony(grant(h, testFloor+1, holderOf(1), 4, 2), a)); err != nil {
		t.Fatal(err)
	}
	before := fencingState(t, h)
	res, err := activate(t, h, c, withCeremony(grant(h, testFloor+1, holderOf(1), 4, 2), a))
	if err != nil || res.Outcome != opstore.ActivateAlreadyApplied {
		t.Fatalf("the same record again: %+v %v", res, err)
	}
	if st := fencingState(t, h); st.ConsumedRequests != before.ConsumedRequests {
		t.Fatalf("a repeated record journalled its request twice: %+v", st)
	}
	other := advance(4, "req-1", true)
	other.Digest = digestFor("another record of req-1")
	_, err = activate(t, h, c, withCeremony(grant(h, testFloor+1, holderOf(1), 4, 3), other))
	wantFencingRefusal(t, err, opstore.ReasonRequestConsumed)

	if _, err := activate(t, h, c, withCeremony(grant(h, testFloor+1, holderOf(1), 5, 1), advance(5, "req-2", true))); err != nil {
		t.Fatal(err)
	}
	_, err = activate(t, h, c, withCeremony(grant(h, testFloor+1, holderOf(1), 4, 9), a))
	if !errors.Is(err, opstore.ErrGenerationBelowMinimum) {
		t.Fatalf("an older record replayed: %v", err)
	}
	after := fencingState(t, h)
	if after.MinGeneration != 5 || !bytes.Equal(after.AppliedCeremonyDigest, advance(5, "req-2", true).Digest) {
		t.Fatalf("a replay changed the state: %+v", after)
	}

	for i := after.ConsumedRequests; i < opstore.MaxConsumedRequests; i++ {
		if err := h.s.ConsumeRequest(t.Context(), fmt.Sprintf("fill-%d", i)); err != nil {
			t.Fatal(err)
		}
	}
	_, err = activate(t, h, c, withCeremony(grant(h, testFloor+1, holderOf(1), 6, 1), advance(6, "req-3", true)))
	wantFencingRefusal(t, err, opstore.ReasonRequestJournalFull)
	if st := fencingState(t, h); st.MinGeneration != 5 {
		t.Fatalf("a refused record raised the minimum: %+v", st)
	}
}

// TestFencingCeremony_MinGenerationNeverLowered: once a record raised the
// minimum generation, no grant below it applies, with or without a record,
// and the minimum survives a restart.
func TestFencingCeremony_MinGenerationNeverLowered(t *testing.T) {
	h, c := fencingHarness(t)
	atGeneration(t, h, c, 3, 1)
	g := 3 + opstore.CeremonyGenerationJumpBound
	if _, err := activate(t, h, c, withCeremony(grant(h, testFloor+1, holderOf(1), g, 1), advance(g, "req-m", false))); err != nil {
		t.Fatal(err)
	}
	for _, low := range []opstore.AuthorityGrant{
		grant(h, testFloor+1, holderOf(1), 3, 9),
		withCeremony(grant(h, testFloor+1, holderOf(1), 4, 9), advance(4, "req-x", false)),
	} {
		if _, err := activate(t, h, c, low); !errors.Is(err, opstore.ErrGenerationBelowMinimum) {
			t.Fatalf("below the minimum: %v", err)
		}
	}
	h.restart()
	st := fencingState(t, h)
	if st.MinGeneration != g || st.ConsumedRequests != 1 || !bytes.Equal(st.AppliedCeremonyDigest, advance(g, "req-m", false).Digest) {
		t.Fatalf("after a restart: %+v", st)
	}
}

// TestFencingCeremony_HostPosition: the host's log position in an older
// incarnation must lie at or before the restore record's old head, or on a
// key the record acknowledges exactly; a position in a gap of an
// acknowledged tail, or past an old head without a tail, refuses the record
// (EAL_BEHIND), keeping the host's evidence.
func TestFencingCeremony_HostPosition(t *testing.T) {
	floor := uint64(4) << 40
	tail := grantverify.CeremonyTail{Generation: 3, AfterSeq: 10, LastSeq: 13, Seqs: []uint64{11, 13}}
	for name, tc := range map[string]struct {
		seq     uint64
		oldSeq  uint64
		tails   []grantverify.CeremonyTail
		refused bool
	}{
		"at the old head":            {seq: 10, oldSeq: 10},
		"before the old head":        {seq: 7, oldSeq: 10},
		"past the old head, no tail": {seq: 12, oldSeq: 10, refused: true},
		"on an acknowledged key":     {seq: 13, oldSeq: 10, tails: []grantverify.CeremonyTail{tail}},
		"in a gap of the tail":       {seq: 12, oldSeq: 10, tails: []grantverify.CeremonyTail{tail}, refused: true},
		"past the tail":              {seq: 14, oldSeq: 10, tails: []grantverify.CeremonyTail{tail}, refused: true},
	} {
		t.Run(name, func(t *testing.T) {
			h, c := fencingHarness(t)
			atGeneration(t, h, c, 3, tc.seq)
			r := restore(4, "req-r", floor, 3, tc.oldSeq)
			r.Tails = tc.tails
			_, err := activate(t, h, c, withCeremony(grant(h, floor+1, holderOf(2), 4, 2), r))
			if tc.refused {
				wantFencingRefusal(t, err, opstore.ReasonEALBehind)
				if st := fencingState(t, h); st.EALPosition.Seq != tc.seq || st.MinGeneration != 3 {
					t.Fatalf("a refused record changed the state: %+v", st)
				}
				return
			}
			if err != nil {
				t.Fatalf("accepted position: %v", err)
			}
		})
	}
}

// TestFencingCeremony_Attest: a version 3 attestation carrying a restore
// record activates across the ceremony in the attestation's commit, and the
// record's request is journalled with it.
func TestFencingCeremony_Attest(t *testing.T) {
	h, _ := fencingHarness(t)
	floor := uint64(4) << 40
	e := opstore.Epoch{Counter: floor + 1, Holder: holderOf(7)}
	_, reattest := h.s.Attestation()
	r := opstore.AttestRequest{Session: session(), Ledger: h.s.Position(), Reattest: reattest, Fencing: &opstore.AttestFencing{
		Grant: grant(h, e.Counter, e.Holder, 4, 2), IssuedFloor: floor, HWAcked: opstore.Epoch{Counter: testFloor, Holder: zeroH()}}}
	if _, err := h.s.Attest(t.Context(), r); opstore.FencingReason(err) != opstore.ReasonJumpTooLarge {
		t.Fatalf("without the record: %v", err)
	}
	r.Session = session()
	r.Fencing.Grant.Ceremony = restore(4, "req-r", floor, 1, 1)
	res, err := h.s.Attest(t.Context(), r)
	if err != nil || res.Quarantined != "" || !res.Raised || res.Fencing == nil {
		t.Fatalf("with the record: %+v %v", res, err)
	}
	if res.Fencing.HW.Counter != e.Counter || res.Fencing.MinGeneration != 4 || res.Fencing.ConsumedRequests != 1 {
		t.Fatalf("fencing state: %+v", res.Fencing)
	}
}
