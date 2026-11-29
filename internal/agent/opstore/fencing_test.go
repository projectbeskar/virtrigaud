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

	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal/journaltest"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
)

// The host-scoped fencing state of the operation store.

const testFloor = 100

// testInstall is the installation of the fencing harness's enrolments.
var testInstall = bytes.Repeat([]byte{0x1a}, 16)

// holderOf is a 16-byte holder filled with b.
func holderOf(b byte) []byte { return bytes.Repeat([]byte{b}, 16) }

// zeroH is the all-zero holder of an epoch initialised at enrolment.
func zeroH() []byte { return make([]byte, 16) }

// fencingHarness is an enrolled fencing-mode store (fencing floor
// testFloor), attested once at its initial epoch, without the ledger gate.
func fencingHarness(t *testing.T) (*harness, []byte) {
	t.Helper()
	h := newHarness(t)
	h.opts = func(o *opstore.Options) { o.Fencing = true }
	h.boot()
	if err := h.s.Enrol(t.Context(), opstore.Enrolment{HostID: "host-1", ID: h.enrol, ProviderUID: h.provider, InstallID: testInstall,
		StartEpoch: h.start, FenceFloor: testFloor}); err != nil {
		t.Fatalf("enrol: %v", err)
	}
	return h, fencingAttest(t, h, nil)
}

// fencingAttest attests h at its current fencing state and returns the
// session; edit adjusts the request first.
func fencingAttest(t *testing.T, h *harness, edit func(*opstore.AttestRequest)) []byte {
	t.Helper()
	st, ok, err := h.s.Fencing(t.Context())
	if err != nil || !ok {
		t.Fatalf("fencing state: %v %v", ok, err)
	}
	c := session()
	_, reattest := h.s.Attestation()
	r := opstore.AttestRequest{Session: c, Ledger: h.s.Position(), Reattest: reattest, Fencing: &opstore.AttestFencing{
		Grant:       grant(h, st.HW.Counter, st.HW.Holder, max(st.MinGeneration, 1), 1),
		IssuedFloor: st.HW.Counter, HWAcked: st.HW,
	}}
	if st.EALPosition != nil {
		r.Fencing.Grant.Generation, r.Fencing.Grant.EALSeq = st.EALPosition.Generation, st.EALPosition.Seq
	}
	if edit != nil {
		edit(&r)
	}
	res, err := h.s.Attest(t.Context(), r)
	if err != nil || res.Quarantined != "" {
		t.Fatalf("attest: %+v %v", res, err)
	}
	return c
}

// grant is an authority grant of h's enrolment at epoch (counter, holder),
// generation gen and log sequence seq; its evidence bytes name all four.
func grant(h *harness, counter uint64, holder []byte, gen, seq uint64) opstore.AuthorityGrant {
	return opstore.AuthorityGrant{EnrolmentID: h.enrol, Epoch: opstore.Epoch{Counter: counter, Holder: holder}, Generation: gen,
		EALSeq: seq, Grant: []byte(fmt.Sprintf("grant %d %x %d %d", counter, holder, gen, seq))}
}

// activate applies an activation of g in session c.
func activate(t *testing.T, h *harness, c []byte, g opstore.AuthorityGrant) (opstore.ActivateResult, error) {
	t.Helper()
	return h.s.Activate(t.Context(), opstore.ActivateRequest{Session: c, Grant: g})
}

// wantFencingRefusal asserts err is the fencing refusal reason.
func wantFencingRefusal(t *testing.T, err error, reason string) {
	t.Helper()
	if got := opstore.FencingReason(err); got != reason {
		t.Fatalf("err = %v (reason %q), want %s", err, got, reason)
	}
}

// fencingState reads the active enrolment's fencing state.
func fencingState(t *testing.T, h *harness) opstore.FencingState {
	t.Helper()
	st, ok, err := h.s.Fencing(t.Context())
	if err != nil || !ok {
		t.Fatalf("fencing state: %v %v", ok, err)
	}
	return st
}

// fencedReq is h.req carrying the fencing epoch and session.
func fencedReq(h *harness, vm string, e opstore.Epoch, c []byte) opstore.Request {
	r := h.req(vm, rid(), kCreate, 1)
	r.FencingEpoch, r.Session, r.FencingGeneration = &e, c, 1
	return r
}

func TestFencing_EnrolmentStartsAtFloor(t *testing.T) {
	h, _ := fencingHarness(t)
	st := fencingState(t, h)
	if st.HW.Counter != testFloor || !bytes.Equal(st.HW.Holder, zeroH()) || st.HWGrant != nil || st.FenceFloor != testFloor {
		t.Fatalf("initial state %+v", st)
	}
	v, err := h.s.HostView(t.Context(), 0)
	if err != nil || v.Fencing == nil || v.Fencing.HW.Counter != testFloor {
		t.Fatalf("host view fencing %+v %v", v.Fencing, err)
	}
	info, err := h.s.Journal().Schema(t.Context())
	if err != nil || info.SchemaVersion != journal.SchemaFencing || info.MinReaderVersion != journal.SchemaFencing {
		t.Fatalf("schema %+v %v, want %d with min reader %d", info, err, journal.SchemaFencing, journal.SchemaFencing)
	}
}

// TestFencing_MinReaderRaisedByFencingEnrolment: a store with fencing that
// holds only identity-mode enrolments stays readable by an older agent; the
// first fencing-mode enrolment raises min_reader_version in its own
// transaction, and an agent without fencing then refuses the store.
func TestFencing_MinReaderRaisedByFencingEnrolment(t *testing.T) {
	h := newHarness(t)
	h.opts = func(o *opstore.Options) { o.Fencing = true }
	h.fresh() // identity mode
	info, err := h.s.Journal().Schema(t.Context())
	if err != nil || info.SchemaVersion != journal.SchemaFencing || info.MinReaderVersion != journal.MinReaderVersion {
		t.Fatalf("identity-mode store: %+v %v", info, err)
	}
	if err := h.s.Reenrol(t.Context(), opstore.Enrolment{HostID: "host-1", ID: rid(), ProviderUID: h.provider, InstallID: rid(),
		StartEpoch: h.start + 1, FenceFloor: 7}); err != nil {
		t.Fatal(err)
	}
	if info, err := h.s.Journal().Schema(t.Context()); err != nil || info.MinReaderVersion != journal.SchemaFencing {
		t.Fatalf("after a fencing-mode enrolment: %+v %v", info, err)
	}
	_ = h.s.Close()
	h.s = nil
	o := h.options()
	o.Fencing = false
	if s, err := opstore.Open(t.Context(), o); !errors.Is(err, journal.ErrSchemaTooNew) {
		if s != nil {
			_ = s.Close()
		}
		t.Fatalf("an agent without fencing: %v, want ErrSchemaTooNew", err)
	}
}

// TestFencing_MinGenerationCarriedToNewEnrolment: a new fencing-mode
// enrolment of the same Provider starts at the minimum generation its
// predecessor reached, never lower.
func TestFencing_MinGenerationCarriedToNewEnrolment(t *testing.T) {
	h, c := fencingHarness(t)
	if _, err := activate(t, h, c, grant(h, testFloor+1, holderOf(1), 6, 2)); err != nil {
		t.Fatal(err)
	}
	reenrol := func(install []byte, floor uint64) {
		t.Helper()
		next := rid()
		if err := h.s.Reenrol(t.Context(), opstore.Enrolment{HostID: "host-1", ID: next, ProviderUID: h.provider, InstallID: install,
			StartEpoch: h.start + floor - testFloor, FenceFloor: floor}); err != nil {
			t.Fatal(err)
		}
		h.enrol = next
	}
	// The same installation: the minimum generation is carried.
	reenrol(testInstall, testFloor+1)
	if st := fencingState(t, h); st.MinGeneration != 6 || st.HW.Counter != testFloor+1 {
		t.Fatalf("same installation %+v, want minimum generation 6", st)
	}
	// A reinstalled manager (a new installation, whose generations start
	// again at 1) for the same Provider: nothing is carried, and the new
	// installation's generation 1 activates.
	reenrol(bytes.Repeat([]byte{0x2b}, 16), testFloor+2)
	if st := fencingState(t, h); st.MinGeneration != 0 {
		t.Fatalf("new installation %+v, want no minimum generation", st)
	}
	c = fencingAttest(t, h, nil)
	if _, err := activate(t, h, c, grant(h, testFloor+3, holderOf(3), 1, 2)); err != nil {
		t.Fatalf("generation 1 of the new installation: %v", err)
	}
}

func TestFencing_FenceFloorBound(t *testing.T) {
	for _, c := range []struct {
		floor uint64
		ok    bool
	}{{opstore.MaxFenceFloor, false}, {1<<64 - 1, false}, {opstore.MaxFenceFloor - 1, true}, {1, true}} {
		h := newHarness(t)
		h.opts = func(o *opstore.Options) { o.Fencing = true }
		h.boot()
		err := h.s.Enrol(t.Context(), opstore.Enrolment{HostID: "host-1", ID: h.enrol, ProviderUID: h.provider, InstallID: rid(),
			StartEpoch: h.start, FenceFloor: c.floor})
		if (err == nil) != c.ok || (err != nil && !errors.Is(err, opstore.ErrEnrolment)) {
			t.Fatalf("floor %d: %v, want ok=%v", c.floor, err, c.ok)
		}
	}
	// Without host-scoped fencing a fencing-mode enrolment is refused.
	h := newHarness(t)
	h.boot()
	if err := h.s.Enrol(t.Context(), opstore.Enrolment{HostID: "host-1", ID: h.enrol, ProviderUID: h.provider, InstallID: rid(),
		StartEpoch: h.start, FenceFloor: 5}); !errors.Is(err, opstore.ErrEnrolment) {
		t.Fatalf("fencing off: %v", err)
	}
}

func TestFencing_ActivateEpochRules(t *testing.T) {
	h, c := fencingHarness(t)
	// Below the floor: stale, nothing changes.
	_, err := activate(t, h, c, grant(h, testFloor-1, holderOf(9), 1, 2))
	wantFencingRefusal(t, err, opstore.ReasonStaleEpoch)
	// The floor itself (the enrolment's epoch) is already applied.
	res, err := activate(t, h, c, grant(h, testFloor, zeroH(), 1, 2))
	if err != nil || res.Outcome != opstore.ActivateAlreadyApplied {
		t.Fatalf("at the floor: %+v %v", res, err)
	}
	// Beyond the jump bound: refused.
	_, err = activate(t, h, c, grant(h, testFloor+opstore.ActivationJumpBound+1, holderOf(1), 1, 3))
	wantFencingRefusal(t, err, opstore.ReasonJumpTooLarge)
	// At the jump bound: applied and kept with its grant.
	g := grant(h, testFloor+opstore.ActivationJumpBound, holderOf(1), 1, 3)
	res, err = activate(t, h, c, g)
	if err != nil || res.Outcome != opstore.ActivateApplied {
		t.Fatalf("at the jump bound: %+v %v", res, err)
	}
	if st := fencingState(t, h); st.HW.Counter != g.Epoch.Counter || !bytes.Equal(st.HWGrant, g.Grant) {
		t.Fatalf("after the activation: %+v", st)
	}
	// The same counter with a lower holder is stale; the same epoch again is
	// already applied.
	_, err = activate(t, h, c, grant(h, g.Epoch.Counter, holderOf(0), 1, 3))
	wantFencingRefusal(t, err, opstore.ReasonStaleEpoch)
	if res, err := activate(t, h, c, g); err != nil || res.Outcome != opstore.ActivateAlreadyApplied {
		t.Fatalf("again: %+v %v", res, err)
	}
	// Durable: the state survives a restart.
	h.restart()
	if st := fencingState(t, h); st.HW.Counter != g.Epoch.Counter || !bytes.Equal(st.HWGrant, g.Grant) {
		t.Fatalf("after a restart: %+v", st)
	}
}

func TestFencing_ActivateSessionRules(t *testing.T) {
	h, c := fencingHarness(t)
	_, err := activate(t, h, session(), grant(h, testFloor+1, holderOf(1), 1, 2))
	if !errors.Is(err, opstore.ErrStaleAttestation) {
		t.Fatalf("another session: %v", err)
	}
	other := grant(h, testFloor+1, holderOf(1), 1, 2)
	other.EnrolmentID = rid()
	if _, err := activate(t, h, c, other); !errors.Is(err, opstore.ErrEnrolmentNotActive) {
		t.Fatalf("another enrolment: %v", err)
	}
	if st := fencingState(t, h); st.HW.Counter != testFloor {
		t.Fatalf("a refused activation changed the state: %+v", st)
	}
}

func TestFencing_GenerationRules(t *testing.T) {
	h, c := fencingHarness(t)
	if _, err := activate(t, h, c, grant(h, testFloor+1, holderOf(1), 3, 1)); err != nil {
		t.Fatal(err)
	}
	if st := fencingState(t, h); st.MinGeneration != 3 {
		t.Fatalf("min generation %d", st.MinGeneration)
	}
	_, err := activate(t, h, c, grant(h, testFloor+2, holderOf(1), 2, 5))
	if !errors.Is(err, opstore.ErrGenerationBelowMinimum) {
		t.Fatalf("below the minimum: %v", err)
	}
	_, err = activate(t, h, c, grant(h, testFloor+2, holderOf(1), 3+opstore.GenerationJumpBound+1, 1))
	wantFencingRefusal(t, err, opstore.ReasonJumpTooLarge)
	if _, err := activate(t, h, c, grant(h, testFloor+2, holderOf(1), 3+opstore.GenerationJumpBound, 1)); err != nil {
		t.Fatalf("at the generation bound: %v", err)
	}
}

func TestFencing_EALPositionRules(t *testing.T) {
	h, c := fencingHarness(t)
	g := grant(h, testFloor+1, holderOf(1), 2, 10)
	if _, err := activate(t, h, c, g); err != nil {
		t.Fatal(err)
	}
	st := fencingState(t, h)
	if st.EALPosition == nil || *st.EALPosition != (opstore.EALPosition{Generation: 2, Seq: 10}) || !bytes.Equal(st.EALGrant, g.Grant) {
		t.Fatalf("position %+v grant %q", st.EALPosition, st.EALGrant)
	}
	_, err := activate(t, h, c, grant(h, testFloor+2, holderOf(1), 2, 9))
	wantFencingRefusal(t, err, opstore.ReasonEALBehind)
	// The same epoch at a higher position: the position and its grant rise.
	g2 := grant(h, testFloor+1, holderOf(1), 2, 11)
	if res, err := activate(t, h, c, g2); err != nil || res.Outcome != opstore.ActivateAlreadyApplied {
		t.Fatalf("higher position: %+v %v", res, err)
	}
	st = fencingState(t, h)
	if st.EALPosition.Seq != 11 || !bytes.Equal(st.EALGrant, g2.Grant) || !bytes.Equal(st.HWGrant, g.Grant) {
		t.Fatalf("after a higher position: %+v", st)
	}
}

func TestFencing_OperationEpochAndSession(t *testing.T) {
	h, c := fencingHarness(t)
	hw := opstore.Epoch{Counter: testFloor, Holder: zeroH()}
	for name, e := range map[string]opstore.Epoch{
		"below": {Counter: testFloor - 1, Holder: holderOf(1)},
		"above": {Counter: testFloor + 1, Holder: holderOf(1)},
	} {
		d := h.admit(fencedReq(h, "vm-"+name, e, c))
		want := opstore.RefusalStaleEpoch
		if name == "above" {
			want = opstore.RefusalEpochNotActivated
		}
		if !d.IsRefusal(want) || d.Refusal.DefiniteNotPerformed() {
			t.Fatalf("%s: %+v", name, d)
		}
	}
	none := fencedReq(h, "vm-none", hw, c)
	none.FencingEpoch = nil
	if d := h.admit(none); !d.IsRefusal(opstore.RefusalStaleEpoch) {
		t.Fatalf("no epoch: %+v", d)
	}
	if d := h.admit(fencedReq(h, "vm-s", hw, session())); !d.IsRefusal(opstore.RefusalStaleAttestation) || !d.Refusal.DefiniteNotPerformed() {
		t.Fatalf("another session: %+v", d)
	}
	r := fencedReq(h, "vm-ok", hw, c)
	h.do(r)
	// A known operation is answered whatever the session.
	r.Session = session()
	if d := h.admit(r); d.Outcome != opstore.OutcomeKnown {
		t.Fatalf("known: %+v", d)
	}
}

func TestFencing_StepWaitsForAdoption(t *testing.T) {
	h, c := fencingHarness(t)
	e1 := opstore.Epoch{Counter: testFloor, Holder: zeroH()}
	r := fencedReq(h, "vm-1", e1, c)
	h.mustAccept(r)
	e2 := grant(h, testFloor+5, holderOf(2), 1, 2)
	res, err := activate(t, h, c, e2)
	if err != nil || res.Outcome != opstore.ActivateApplied {
		t.Fatalf("activate: %+v %v", res, err)
	}
	if len(res.Inherited) != 1 || !bytes.Equal(res.Inherited[0].View.Ref.OpID, r.OpID) || res.Truncated {
		t.Fatalf("inherited %+v truncated %v", res.Inherited, res.Truncated)
	}
	if _, err := h.s.Execute(t.Context(), ref(r), nil); !errors.Is(err, opstore.ErrAwaitingEpoch) {
		t.Fatalf("execute before the adoption: %v", err)
	}
	if v, _ := h.lookup(r); v.State != opstore.StateAccepted {
		t.Fatalf("a waiting operation changed: %+v", v)
	}
	// A re-delivery under the old epoch is stale; under the new one it
	// adopts the operation, which then runs.
	if d := h.admit(r); !d.IsRefusal(opstore.RefusalStaleEpoch) {
		t.Fatalf("re-delivery at the old epoch: %+v", d)
	}
	r.FencingEpoch = &e2.Epoch
	if d := h.admit(r); d.Outcome != opstore.OutcomeKnown {
		t.Fatalf("re-delivery at the new epoch: %+v", d)
	}
	if v := h.run(r); v.State != opstore.StateCompleted {
		t.Fatalf("after the adoption: %+v", v)
	}
	// The next page after the operation is empty.
	res, err = h.s.Activate(t.Context(), opstore.ActivateRequest{Session: c, Grant: e2, AfterOpID: r.OpID})
	if err != nil || len(res.Inherited) != 0 {
		t.Fatalf("next page: %+v %v", res, err)
	}
}

func TestFencing_AttestAuthorityHalf(t *testing.T) {
	h, c := fencingHarness(t)
	// An attestation whose epoch is below the issued floor is refused.
	_, reattest := h.s.Attestation()
	base := func() opstore.AttestRequest {
		return opstore.AttestRequest{Session: session(), Ledger: h.s.Position(), Reattest: reattest, Fencing: &opstore.AttestFencing{
			Grant: grant(h, testFloor+3, holderOf(3), 1, 2), IssuedFloor: testFloor + 3, HWAcked: opstore.Epoch{Counter: testFloor, Holder: zeroH()}}}
	}
	r := base()
	r.Fencing.IssuedFloor = testFloor + 4
	if _, err := h.s.Attest(t.Context(), r); opstore.FencingReason(err) != opstore.ReasonStaleIssued {
		t.Fatalf("below the issued floor: %v", err)
	}
	if a, _ := h.s.Attestation(); !bytes.Equal(a.Session, c) {
		t.Fatal("a refused attestation replaced the session")
	}
	// An attestation above the activated epoch activates it in the same
	// commit.
	res, err := h.s.Attest(t.Context(), base())
	if err != nil || res.Quarantined != "" || !res.Raised || res.Fencing == nil || res.Fencing.HW.Counter != testFloor+3 {
		t.Fatalf("attest: %+v %v", res, err)
	}
	// An acknowledged epoch above the store's quarantines it.
	r = base()
	r.Fencing.HWAcked = opstore.Epoch{Counter: testFloor + 4, Holder: holderOf(4)}
	r.Fencing.Grant = grant(h, testFloor+4, holderOf(4), 1, 3)
	r.Fencing.IssuedFloor = testFloor + 4
	res, err = h.s.Attest(t.Context(), r)
	if err != nil || res.Quarantined != journal.LostHWRegressed {
		t.Fatalf("acknowledged above: %+v %v", res, err)
	}
	if st, why := h.s.Journal().State(); st != journal.StateLost || why != journal.LostHWRegressed {
		t.Fatalf("journal %v{%s}", st, why)
	}
}

func TestFencing_LedgerMarkAndRetireEpoch(t *testing.T) {
	h, c := fencingHarness(t)
	stale := opstore.Epoch{Counter: testFloor - 1, Holder: holderOf(1)}
	_, err := h.s.LedgerMark(t.Context(), opstore.LedgerMarkRequest{Session: c, Ledger: h.s.Position(), Epoch: &stale, Generation: 1})
	wantFencingRefusal(t, err, opstore.ReasonStaleEpoch)
	hw := opstore.Epoch{Counter: testFloor, Holder: zeroH()}
	if _, err := h.s.LedgerMark(t.Context(), opstore.LedgerMarkRequest{Session: c, Ledger: h.s.Position(), Epoch: &hw, Generation: 1}); err != nil {
		t.Fatalf("ledger mark at the activated epoch: %v", err)
	}
	ahead := opstore.Epoch{Counter: testFloor + 1, Holder: holderOf(1)}
	_, err = h.s.RetireIfUnknown(t.Context(), opstore.RetireRequest{Session: c, Op: h.req("vm-r", rid(), kCreate, 1), Epoch: &ahead, Generation: 1})
	wantFencingRefusal(t, err, opstore.ReasonEpochNotActivated)
}

func TestFencing_ConsumedRequests(t *testing.T) {
	h, _ := fencingHarness(t)
	if err := h.s.ConsumeRequest(t.Context(), "req-0"); err != nil {
		t.Fatal(err)
	}
	if err := h.s.ConsumeRequest(t.Context(), "req-0"); !errors.Is(err, opstore.ErrRequestConsumed) {
		t.Fatalf("again: %v", err)
	}
	for i := 1; i < opstore.MaxConsumedRequests; i++ {
		if err := h.s.ConsumeRequest(t.Context(), fmt.Sprintf("req-%d", i)); err != nil {
			t.Fatalf("request %d: %v", i, err)
		}
	}
	if err := h.s.ConsumeRequest(t.Context(), "one-more"); !errors.Is(err, opstore.ErrRequestJournalFull) {
		t.Fatalf("full: %v", err)
	}
	if st := fencingState(t, h); st.ConsumedRequests != opstore.MaxConsumedRequests {
		t.Fatalf("consumed %d", st.ConsumedRequests)
	}
	// An identity-mode store has no fencing state.
	id := newHarness(t)
	id.opts = func(o *opstore.Options) { o.Fencing = true }
	id.fresh()
	if err := id.s.ConsumeRequest(t.Context(), "x"); !errors.Is(err, opstore.ErrNotFencing) {
		t.Fatalf("identity mode: %v", err)
	}
}

// TestFencing_ResumedStepWaitsForAdoption: a step whose intent was recorded
// before a restart does not run again until the operation is adopted under
// the epoch a newer term activated after the restart.
func TestFencing_ResumedStepWaitsForAdoption(t *testing.T) {
	h, c := fencingHarness(t)
	e1 := opstore.Epoch{Counter: testFloor, Holder: zeroH()}
	r := fencedReq(h, "vm-1", e1, c)
	h.mustAccept(r)
	h.crash = &journaltest.Crasher{Point: opstore.PointAfterIntent, N: 1}
	if _, err := h.s.Execute(t.Context(), ref(r), nil); err == nil {
		t.Fatal("the crash point did not fire")
	}
	// Restart without running the recovered operations.
	_ = h.s.Close()
	h.mem.Crash()
	h.crash = nil
	s := h.open()
	if err := s.EstablishContinuity(t.Context()); err != nil {
		t.Fatal(err)
	}
	refs, err := s.Recover(t.Context())
	if err != nil || len(refs) != 1 {
		t.Fatalf("recover: %v %v", refs, err)
	}
	c = fencingAttest(t, h, nil)
	e2 := grant(h, testFloor+3, holderOf(3), 1, 2)
	if _, err := activate(t, h, c, e2); err != nil {
		t.Fatal(err)
	}
	if _, err := h.s.Execute(t.Context(), ref(r), nil); !errors.Is(err, opstore.ErrAwaitingEpoch) {
		t.Fatalf("resumed step before the adoption: %v", err)
	}
	if v, _ := h.lookup(r); v.State != opstore.StateExecuting {
		t.Fatalf("a waiting operation changed: %+v", v)
	}
	first := testPlans[kCreate][0].Name
	if n := h.exec.effects(r.OpID, first); n != 0 {
		t.Fatalf("the resumed step %s ran %d times before the adoption", first, n)
	}
	r.FencingEpoch, r.Session = &e2.Epoch, c
	if d := h.admit(r); d.Outcome != opstore.OutcomeKnown {
		t.Fatalf("re-delivery at the new epoch: %+v", d)
	}
	if v := h.run(r); v.State != opstore.StateCompleted {
		t.Fatalf("after the adoption: %+v", v)
	}
}

// TestFencing_GenerationOnEveryGrant: operation, ledger mark and retirement
// grants pass the minimum generation and its jump bound too, before the
// op_id is looked up (neither refusal is definite).
func TestFencing_GenerationOnEveryGrant(t *testing.T) {
	h, c := fencingHarness(t)
	g := grant(h, testFloor+1, holderOf(1), 5, 1)
	if _, err := activate(t, h, c, g); err != nil {
		t.Fatal(err)
	}
	hw := g.Epoch
	op := func(gen uint64) opstore.Decision {
		r := fencedReq(h, "vm-g", hw, c)
		r.FencingGeneration = gen
		return h.admit(r)
	}
	if d := op(4); !d.IsRefusal(opstore.RefusalGenerationBelowMinimum) || d.Refusal.DefiniteNotPerformed() ||
		d.Refusal.Reason() != opstore.ReasonStaleEpoch {
		t.Fatalf("operation below the minimum: %+v", d)
	}
	if d := op(5 + opstore.GenerationJumpBound + 1); !d.IsRefusal(opstore.RefusalGenerationJump) || d.Refusal.DefiniteNotPerformed() {
		t.Fatalf("operation beyond the jump: %+v", d)
	}
	r := fencedReq(h, "vm-ok", hw, c)
	r.FencingGeneration = 5
	h.do(r)
	// A known operation is refused on its generation too (the rule comes
	// before the lookup).
	r.FencingGeneration = 4
	if d := h.admit(r); !d.IsRefusal(opstore.RefusalGenerationBelowMinimum) {
		t.Fatalf("known operation below the minimum: %+v", d)
	}
	_, err := h.s.LedgerMark(t.Context(), opstore.LedgerMarkRequest{Session: c, Ledger: h.s.Position(), Epoch: &hw, Generation: 4})
	if !errors.Is(err, opstore.ErrGenerationBelowMinimum) {
		t.Fatalf("ledger mark below the minimum: %v", err)
	}
	_, err = h.s.LedgerMark(t.Context(), opstore.LedgerMarkRequest{Session: c, Ledger: h.s.Position(), Epoch: &hw,
		Generation: 5 + opstore.GenerationJumpBound + 1})
	wantFencingRefusal(t, err, opstore.ReasonJumpTooLarge)
	_, err = h.s.RetireIfUnknown(t.Context(), opstore.RetireRequest{Session: c, Op: h.req("vm-r", rid(), kCreate, 1), Epoch: &hw, Generation: 4})
	if !errors.Is(err, opstore.ErrGenerationBelowMinimum) {
		t.Fatalf("retirement below the minimum: %v", err)
	}
}

// TestFencing_InheritedPagesBySize: a page of inherited operations is bounded
// by its encoded size with the two grants the answer carries, and the
// cursor walks every operation.
func TestFencing_InheritedPagesBySize(t *testing.T) {
	h, c := fencingHarness(t)
	e1 := opstore.Epoch{Counter: testFloor, Holder: zeroH()}
	const n = 30
	want := map[string]bool{}
	for i := 0; i < n; i++ {
		vm := fmt.Sprintf("%04d-%s", i, bytes.Repeat([]byte("v"), 1000))
		r := fencedReq(h, vm, e1, c)
		h.mustAccept(r)
		want[string(r.OpID)] = true
	}
	g := grant(h, testFloor+1, holderOf(1), 1, 2)
	g.Grant = bytes.Repeat([]byte{7}, 20<<10)
	res, err := activate(t, h, c, g)
	if err != nil {
		t.Fatal(err)
	}
	budget := opstore.MaxInheritedBytes - 2*len(g.Grant)
	got := map[string]bool{}
	pages := 0
	for {
		used := 0
		for _, op := range res.Inherited {
			used += opstore.InheritedEntrySize(op.View)
			got[string(op.View.Ref.OpID)] = true
		}
		if used > budget {
			t.Fatalf("page %d: %d bytes of entries, budget %d", pages, used, budget)
		}
		pages++
		if !res.Truncated {
			break
		}
		if len(res.Inherited) == 0 || pages > n {
			t.Fatalf("page %d made no progress", pages)
		}
		last := res.Inherited[len(res.Inherited)-1].View.Ref.OpID
		if res, err = h.s.Activate(t.Context(), opstore.ActivateRequest{Session: c, Grant: g, AfterOpID: last}); err != nil {
			t.Fatal(err)
		}
	}
	if len(got) != n || pages < 4 {
		t.Fatalf("%d operations in %d pages, want %d in several", len(got), pages, n)
	}
}

// TestFencing_InheritedScanCap: a page scans a bounded number of VM records
// and says truncated beyond them.
func TestFencing_InheritedScanCap(t *testing.T) {
	h, c := fencingHarness(t)
	e1 := opstore.Epoch{Counter: testFloor, Holder: zeroH()}
	for i := 0; i < 3; i++ {
		h.mustAccept(fencedReq(h, fmt.Sprintf("vm-%d", i), e1, c))
	}
	opstore.SetInheritedScanCap(t, 2)
	res, err := activate(t, h, c, grant(h, testFloor+1, holderOf(1), 1, 2))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Inherited) != 2 || !res.Truncated {
		t.Fatalf("inherited %d truncated %v, want 2 and truncated", len(res.Inherited), res.Truncated)
	}
}

// TestFencing_AckScopedToEnrolment pins the contract of the acknowledged
// epoch: it belongs to the grant's enrolment. A re-enrolment in the same
// term starts at (floor, zero holder); an acknowledgement carried over from
// the previous enrolment at the same counter, (floor, h), is above it and
// quarantines the store. The manager must reset the acknowledgement on
// re-enrolment; the acknowledgement of the new enrolment, (floor, zero
// holder), attests it.
func TestFencing_AckScopedToEnrolment(t *testing.T) {
	for _, carried := range []bool{false, true} {
		h, c := fencingHarness(t)
		prev := grant(h, testFloor, holderOf(4), 1, 2)
		if _, err := activate(t, h, c, prev); err != nil {
			t.Fatal(err)
		}
		next := rid()
		if err := h.s.Reenrol(t.Context(), opstore.Enrolment{HostID: "host-1", ID: next, ProviderUID: h.provider, InstallID: rid(),
			StartEpoch: h.start + 1, FenceFloor: testFloor}); err != nil {
			t.Fatal(err)
		}
		h.enrol = next
		ack := opstore.Epoch{Counter: testFloor, Holder: zeroH()}
		if carried {
			ack = prev.Epoch
		}
		_, reattest := h.s.Attestation()
		res, err := h.s.Attest(t.Context(), opstore.AttestRequest{Session: session(), Ledger: h.s.Position(), Reattest: reattest,
			Fencing: &opstore.AttestFencing{Grant: grant(h, testFloor, zeroH(), 1, 3), IssuedFloor: testFloor, HWAcked: ack}})
		switch {
		case err != nil:
			t.Fatalf("carried %v: %v", carried, err)
		case carried && res.Quarantined != journal.LostHWRegressed:
			t.Fatalf("a carried-over acknowledgement: %+v, want a hw_regressed quarantine", res)
		case !carried && res.Quarantined != "":
			t.Fatalf("the new enrolment's acknowledgement: %+v", res)
		}
	}
}

// TestFencing_PredecessorStateTrimmed: a re-enrolment trims the previous
// enrolment's fencing state to its Provider, installation and minimum
// generation (dropping the grant evidence and the consumed requests); the
// minimum generation is still carried forward from it once it is
// discarded.
func TestFencing_PredecessorStateTrimmed(t *testing.T) {
	h, c := fencingHarness(t)
	g := grant(h, testFloor+1, holderOf(1), 6, 2)
	g.Grant = bytes.Repeat([]byte{7}, 20<<10)
	if _, err := activate(t, h, c, g); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if err := h.s.ConsumeRequest(t.Context(), fmt.Sprintf("req-%d", i)); err != nil {
			t.Fatal(err)
		}
	}
	first := h.enrol
	reenrol := func(floor uint64) {
		t.Helper()
		next := rid()
		if err := h.s.Reenrol(t.Context(), opstore.Enrolment{HostID: "host-1", ID: next, ProviderUID: h.provider, InstallID: testInstall,
			StartEpoch: h.start + floor - testFloor, FenceFloor: floor}); err != nil {
			t.Fatal(err)
		}
		h.enrol = next
	}
	reenrol(testFloor + 2)
	prev, ok, err := opstore.FencingStateRecord(t.Context(), h.s, first)
	switch {
	case err != nil || !ok:
		t.Fatalf("predecessor state: %v %v", ok, err)
	case len(prev.GetHwGrant()) != 0 || len(prev.GetEalGrant()) != 0 || len(prev.GetConsumedRequestUids()) != 0 ||
		prev.GetHw() != nil || prev.GetEalPosition() != nil:
		t.Fatalf("predecessor state not trimmed: hw grant %d, log grant %d, consumed %d", len(prev.GetHwGrant()),
			len(prev.GetEalGrant()), len(prev.GetConsumedRequestUids()))
	case prev.GetMinGeneration() != 6 || !bytes.Equal(prev.GetInstallId(), testInstall) || prev.GetProviderUid() != h.provider:
		t.Fatalf("predecessor state lost what it keeps: %+v", prev)
	}
	// Discard the predecessor, then enrol again: the minimum generation is
	// still carried.
	if err := h.s.ConfirmFreeze(t.Context(), first); err != nil {
		t.Fatal(err)
	}
	reenrol(testFloor + 3)
	if st := fencingState(t, h); st.MinGeneration != 6 {
		t.Fatalf("after the discard and a new enrolment: %+v, want minimum generation 6", st)
	}
}
