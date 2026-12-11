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
	"context"
	"testing"

	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	"github.com/projectbeskar/virtrigaud/internal/operation/grantverify"
)

// Restored mode after a site restore (guards site-restore-*).

// siteRestore is restore(...) of a site restore.
func siteRestore(gen uint64, uid string, floor, oldInc, oldSeq uint64) *grantverify.CeremonyRecord {
	c := restore(gen, uid, floor, oldInc, oldSeq)
	c.SiteRestore = true
	return c
}

// TestFencingSite_ActivationEntersRestoredMode: an activation carrying a
// site restore's record puts the enrolment into restored mode in its
// commit (guard site-restore-mode): every operation that was open is
// OutcomeUnknown{site_restore} (guard site-restore-marks-ops), a terminal
// one is untouched, and a retire-if-unknown of an operation minted before
// the site restore is refused SITE_RESTORED (guard
// site-restore-retire-refused), while one minted at the new epoch is not. An
// authority restore's record does none of this.
func TestFencingSite_ActivationEntersRestoredMode(t *testing.T) {
	for _, site := range []bool{false, true} {
		h, c := fencingHarness(t)
		hw := opstore.Epoch{Counter: testFloor, Holder: zeroH()}
		open := fencedReq(h, "vm-open", hw, c)
		h.mustAccept(open)
		done := fencedReq(h, "vm-done", hw, c)
		h.do(done)
		const g = 3
		floor := uint64(g) << 40
		rec := restore(g, "req-site", floor, 1, 1)
		rec.SiteRestore = site
		e := grant(h, floor+1, holderOf(2), g, 2)
		if _, err := activate(t, h, c, withCeremony(e, rec)); err != nil {
			t.Fatalf("site %v: activate with the record: %v", site, err)
		}
		v, _ := h.lookup(open)
		st := fencingState(t, h)
		if !site {
			if v.State != opstore.StateAccepted || st.SiteRestored != nil {
				t.Fatalf("an authority restore changed the open operation or entered restored mode: %+v %+v", v, st.SiteRestored)
			}
			continue
		}
		if v.State != opstore.StateOutcomeUnknown || v.Reason != opstore.ReasonSiteRestore {
			t.Fatalf("the open operation after a site restore: %+v", v)
		}
		if v, _ := h.lookup(done); v.State != opstore.StateCompleted {
			t.Fatalf("a terminal operation changed: %+v", v)
		}
		if st.SiteRestored == nil || st.SiteRestored.RequestUID != "req-site" || st.SiteRestored.Epoch.Counter != floor+1 {
			t.Fatalf("restored mode: %+v", st.SiteRestored)
		}
		old := h.req("vm-r", rid(), kCreate, 1)
		_, err := h.s.RetireIfUnknown(t.Context(), opstore.RetireRequest{Session: c, Op: old, Epoch: &e.Epoch, Generation: g})
		wantFencingRefusal(t, err, opstore.ReasonSiteRestored)
		fresh := h.req("vm-f", rid(), kCreate, 1)
		fresh.MintEpoch = e.Epoch
		_, err = h.s.RetireIfUnknown(t.Context(), opstore.RetireRequest{Session: c, Op: fresh, Epoch: &e.Epoch, Generation: g})
		if opstore.FencingReason(err) == opstore.ReasonSiteRestored {
			t.Fatalf("an operation minted after the site restore was refused: %v", err)
		}
		// The same record again changes nothing more.
		if _, err := activate(t, h, c, withCeremony(e, rec)); err != nil {
			t.Fatalf("the record again: %v", err)
		}
	}
}

// TestFencingSite_AttestationEntersRestoredMode: a version 3 attestation
// carrying a site restore's record enters restored mode in the
// attestation's commit, and survives a restart.
func TestFencingSite_AttestationEntersRestoredMode(t *testing.T) {
	h, c := fencingHarness(t)
	open := fencedReq(h, "vm-open", opstore.Epoch{Counter: testFloor, Holder: zeroH()}, c)
	h.mustAccept(open)
	floor := uint64(4) << 40
	e := opstore.Epoch{Counter: floor + 1, Holder: holderOf(7)}
	_, reattest := h.s.Attestation()
	r := opstore.AttestRequest{Session: session(), Ledger: h.s.Position(), Reattest: reattest, Fencing: &opstore.AttestFencing{
		Grant: grant(h, e.Counter, e.Holder, 4, 2), IssuedFloor: floor, HWAcked: opstore.Epoch{Counter: testFloor, Holder: zeroH()}}}
	r.Fencing.Grant.Ceremony = siteRestore(4, "req-site", floor, 1, 1)
	res, err := h.s.Attest(t.Context(), r)
	if err != nil || res.Quarantined != "" || res.Fencing == nil || res.Fencing.SiteRestored == nil {
		t.Fatalf("attest with the record: %+v %v", res, err)
	}
	h.restart()
	if v, _ := h.lookup(open); v.State != opstore.StateOutcomeUnknown || v.Reason != opstore.ReasonSiteRestore {
		t.Fatalf("after a restart: %+v", v)
	}
	if st := fencingState(t, h); st.SiteRestored == nil || st.SiteRestored.Epoch.Counter != e.Counter ||
		!bytes.Equal(st.SiteRestored.Epoch.Holder, e.Holder) {
		t.Fatalf("restored mode after a restart: %+v", st.SiteRestored)
	}
}

// TestFencingSite_RunningOperationEndsUnknown: an operation minted before a
// site restore and running (mid-step, a runner holding it) when the record
// is applied is skipped by the marking, and then ends its step
// OutcomeUnknown{site_restore} in the commit that ends the step (guard
// site-restore-runner-exit): its next step never runs and it does not stay
// executing.
func TestFencingSite_RunningOperationEndsUnknown(t *testing.T) {
	h, c := fencingHarness(t)
	hw := opstore.Epoch{Counter: testFloor, Holder: zeroH()}
	r := fencedReq(h, "vm-run", hw, c)
	h.mustAccept(r)
	block, started := make(chan struct{}), make(chan struct{}, 1)
	h.exec.mu.Lock()
	h.exec.block, h.exec.started = block, started
	h.exec.mu.Unlock()
	type result struct {
		v   opstore.OpView
		err error
	}
	done := make(chan result, 1)
	go func() {
		v, err := h.s.Execute(context.Background(), ref(r), nil)
		done <- result{v, err}
	}()
	<-started
	const g = 3
	floor := uint64(g) << 40
	rec := siteRestore(g, "req-site", floor, 1, 1)
	if _, err := activate(t, h, c, withCeremony(grant(h, floor+1, holderOf(2), g, 2), rec)); err != nil {
		t.Fatalf("activate with the site restore's record: %v", err)
	}
	if v, _ := h.lookup(r); v.State != opstore.StateExecuting {
		t.Fatalf("the running operation was marked under its runner: %+v", v)
	}
	h.exec.mu.Lock()
	h.exec.block = nil
	h.exec.mu.Unlock()
	close(block)
	res := <-done
	if res.err != nil {
		t.Fatalf("execute: %v", res.err)
	}
	v, _ := h.lookup(r)
	if v.State != opstore.StateOutcomeUnknown || v.Reason != opstore.ReasonSiteRestore {
		t.Fatalf("after its step: %+v", v)
	}
	if n := h.exec.effects(r.OpID, "start"); n != 0 {
		t.Fatalf("the next step ran %d times", n)
	}
}

// TestFencingSite_SecondSiteRestoreWidens: a second, different site
// restore replaces the restored mode's epoch, so the retire-if-unknown
// refusal widens to operations minted before the second.
func TestFencingSite_SecondSiteRestoreWidens(t *testing.T) {
	h, c := fencingHarness(t)
	floor3 := uint64(3) << 40
	e3 := grant(h, floor3+1, holderOf(2), 3, 2)
	if _, err := activate(t, h, c, withCeremony(e3, siteRestore(3, "req-site-1", floor3, 1, 1))); err != nil {
		t.Fatalf("first site restore: %v", err)
	}
	between := h.req("vm-b", rid(), kCreate, 1)
	between.MintEpoch = e3.Epoch
	_, err := h.s.RetireIfUnknown(t.Context(), opstore.RetireRequest{Session: c, Op: between, Epoch: &e3.Epoch, Generation: 3})
	if opstore.FencingReason(err) == opstore.ReasonSiteRestored {
		t.Fatalf("an operation minted at the first site restore's epoch was refused: %v", err)
	}
	floor5 := uint64(5) << 40
	e5 := grant(h, floor5+1, holderOf(3), 5, 2)
	if _, err := activate(t, h, c, withCeremony(e5, siteRestore(5, "req-site-2", floor5, 3, 2))); err != nil {
		t.Fatalf("second site restore: %v", err)
	}
	st := fencingState(t, h)
	if st.SiteRestored == nil || st.SiteRestored.RequestUID != "req-site-2" || st.SiteRestored.Epoch.Counter != floor5+1 {
		t.Fatalf("the second site restore did not replace the mode: %+v", st.SiteRestored)
	}
	again := h.req("vm-a", rid(), kCreate, 1)
	again.MintEpoch = e3.Epoch
	_, err = h.s.RetireIfUnknown(t.Context(), opstore.RetireRequest{Session: c, Op: again, Epoch: &e5.Epoch, Generation: 5})
	wantFencingRefusal(t, err, opstore.ReasonSiteRestored)
}
