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

package controller

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/fencing"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
	"github.com/projectbeskar/virtrigaud/internal/operation"
	"github.com/projectbeskar/virtrigaud/internal/operation/grantverify"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// fakeFencingAuthority is a FencingAuthority with a fixed term epoch per Provider.
type fakeFencingAuthority struct {
	epochs      map[string]operation.Epoch
	head        fencing.LogPosition
	floor       uint64
	current     uint64
	err         error
	evaluations int
}

func (f *fakeFencingAuthority) Evaluate(_ context.Context, uid string) fencing.State {
	f.evaluations++
	e, ok := f.epochs[uid]
	if !ok {
		return fencing.State{Held: true, Reason: fencing.HeldNotLeader}
	}
	return fencing.State{Epoch: e, LogHead: f.head, IssuedFloor: e.Counter, TermNonce: "n"}
}

func (f *fakeFencingAuthority) DrawFloor(context.Context, string) (uint64, error) {
	return f.floor, f.err
}

func (f *fakeFencingAuthority) CurrentFloor(context.Context, string) (uint64, error) {
	return f.current, f.err
}

func (f *fakeFencingAuthority) TermEpoch(uid string) (operation.Epoch, fencing.LogPosition, bool) {
	e, ok := f.epochs[uid]
	return e, f.head, ok
}

// fid is a 16-byte id filled with b.
func fid(b byte) []byte { return bytes.Repeat([]byte{b}, 16) }

// fencingRecordOf is a fencing-mode pinned enrolment of enrolment id e with
// start epoch start and fencing floor floor.
func fencingRecordOf(e []byte, start, floor uint64) *currentEnrolment {
	return &currentEnrolment{Record: enrolmentRecord{EnrolmentID: hex.EncodeToString(e), ProviderUID: "p-uid",
		InstallID: hex.EncodeToString(fid(0x1a)), StartEpoch: start, Mode: hostidentity.ModeFencing, FenceFloor: floor}}
}

// TestFencingManager_SameTermRekey: in fencing mode the grant epoch is
// the term's epoch E and the mint epoch the enrolment's start epoch, never
// the higher of the two (guard mint-epoch-is-start-epoch): a host re-keyed
// several times on a fresh Provider has a start epoch above E, and a re-key
// in the same term moves the mint epoch, not the grant epoch. An attempt
// minted under the earlier enrolment of the same term is not the current
// enrolment's.
func TestFencingManager_SameTermRekey(t *testing.T) {
	term := operation.Epoch{Counter: 2, Holder: fid(0xE1)}
	p := &PinsHostTrust{Epoch: operation.Epoch{Counter: 1, Holder: fid(0x1a)},
		Fencing: &fakeFencingAuthority{epochs: map[string]operation.Epoch{"p-uid": term}}}
	e1, e2 := fid(0x01), fid(0x02)
	en1 := p.enrolment("p-uid", hostidentity.Record{EnrolmentID: e1}, fencingRecordOf(e1, 4, 2))
	assert.Equal(t, term, en1.Epoch, "the grant epoch is the term's")
	assert.Equal(t, uint64(4), en1.Mint().Counter, "the mint epoch is the start epoch, above the term's counter")
	assert.Equal(t, e1, en1.Mint().Holder)

	en2 := p.enrolment("p-uid", hostidentity.Record{EnrolmentID: e2}, fencingRecordOf(e2, 5, 2))
	assert.Equal(t, term, en2.Epoch, "a re-key in the same term keeps the term's epoch")
	assert.Equal(t, uint64(5), en2.Mint().Counter)

	minted := contracts.OperationAttemptIdentity{EnrolmentID: e1, Epoch: contracts.OperationEpoch{Counter: term.Counter, Holder: term.Holder},
		MintEpoch: contracts.OperationEpoch{Counter: en1.Mint().Counter, Holder: en1.Mint().Holder}}
	assert.True(t, intentEnrolmentCurrent(HostTrust{Enrolment: en1, FencingMode: true}, minted))
	assert.False(t, intentEnrolmentCurrent(HostTrust{Enrolment: en2, FencingMode: true}, minted),
		"an attempt minted under the earlier enrolment of the term is not the current enrolment's")

	// Identity mode keeps one counter for both.
	idm := p.enrolment("p-uid", hostidentity.Record{EnrolmentID: e1}, &currentEnrolment{Record: enrolmentRecord{StartEpoch: 4}})
	assert.Equal(t, uint64(4), idm.Epoch.Counter)
	assert.Equal(t, idm.Epoch, idm.Mint())
}

// TestFencingManager_EpochIsE: the grant epoch of a fencing-mode enrolment is
// exactly the term's epoch (guard grant-epoch-is-term-epoch), never the start
// epoch: the agent runs an operation only at the epoch it activated, which
// is E. Without a term epoch (held, deposed, no authority) the epoch is
// zero, so nothing can be minted.
func TestFencingManager_EpochIsE(t *testing.T) {
	term := operation.Epoch{Counter: 9, Holder: fid(0xE2)}
	p := &PinsHostTrust{Fencing: &fakeFencingAuthority{epochs: map[string]operation.Epoch{"p-uid": term}}}
	e1 := fid(0x01)
	en := p.enrolment("p-uid", hostidentity.Record{EnrolmentID: e1}, fencingRecordOf(e1, 3, 9))
	require.Equal(t, uint64(9), en.Epoch.Counter)
	assert.Equal(t, term.Holder, en.Epoch.Holder)

	held := &PinsHostTrust{Fencing: &fakeFencingAuthority{}}
	en = held.enrolment("p-uid", hostidentity.Record{EnrolmentID: e1}, fencingRecordOf(e1, 3, 9))
	assert.Zero(t, en.Epoch.Counter, "no term epoch, nothing to mint at")
	none := &PinsHostTrust{}
	en = none.enrolment("p-uid", hostidentity.Record{EnrolmentID: e1}, fencingRecordOf(e1, 3, 9))
	assert.Zero(t, en.Epoch.Counter, "no fencing authority, nothing to mint at")
}

// TestFencingManager_IntentCheckMintEpoch: in fencing mode a stored attempt
// is the current enrolment's when its enrolment and mint epoch match, under
// any grant epoch (a re-send under a newer term), and not when its mint
// epoch differs (guard intent-check-mint-epoch).
func TestFencingManager_IntentCheckMintEpoch(t *testing.T) {
	e1 := fid(0x01)
	trust := HostTrust{FencingMode: true, Enrolment: operation.Enrolment{EnrolmentID: e1,
		Epoch: operation.Epoch{Counter: 30, Holder: fid(0xE3)}, MintEpoch: operation.Epoch{Counter: 4, Holder: e1}}}
	id := contracts.OperationAttemptIdentity{EnrolmentID: e1, Epoch: contracts.OperationEpoch{Counter: 7, Holder: fid(0xE0)},
		MintEpoch: contracts.OperationEpoch{Counter: 4, Holder: e1}}
	assert.True(t, intentEnrolmentCurrent(trust, id), "a re-send under a newer term")
	id.MintEpoch.Counter = 3
	assert.False(t, intentEnrolmentCurrent(trust, id), "another mint epoch")
	id.MintEpoch.Counter, id.MintEpoch.Holder = 4, fid(0x09)
	assert.False(t, intentEnrolmentCurrent(trust, id), "another mint holder")
}

// TestFencingManager_HWAckedResetOnReenrolment pins the contract of
// ledger_hw_acked: the acknowledgement is for the grant's enrolment only. The
// ledger's acknowledgement is used for that enrolment; a new enrolment starts
// acknowledged at its fencing floor with the all-zero holder (guard
// hw-acked-reset-on-reenrolment), even when the earlier enrolment's
// acknowledgement has the same counter.
func TestFencingManager_HWAckedResetOnReenrolment(t *testing.T) {
	e1, e2 := fid(0x01), fid(0x02)
	rec := &HostLedgerRecord{}
	assert.Equal(t, operation.Epoch{Counter: 5, Holder: make([]byte, 16)}, hwAckedFor(rec, e1, 5), "nothing acknowledged yet")
	require.NoError(t, rec.setHWAcked(HostLedgerHWAcked{EnrolmentID: e1, Epoch: operation.Epoch{Counter: 7, Holder: fid(0xA7)}}))
	got, ok := rec.HWAcked()
	require.True(t, ok)
	assert.Equal(t, e1, got.EnrolmentID)
	assert.Equal(t, operation.Epoch{Counter: 7, Holder: fid(0xA7)}, hwAckedFor(rec, e1, 5), "the enrolment's own acknowledgement")
	assert.Equal(t, operation.Epoch{Counter: 7, Holder: make([]byte, 16)}, hwAckedFor(rec, e2, 7),
		"a new enrolment starts at its floor with the all-zero holder, though the earlier one was acknowledged at the same counter")
	assert.Equal(t, operation.Epoch{Counter: 9, Holder: make([]byte, 16)}, hwAckedFor(rec, e2, 9))
	assert.Equal(t, operation.Epoch{Counter: 9, Holder: make([]byte, 16)}, hwAckedFor(nil, e2, 9))

	// The member is copied, never shared with a clone.
	c := rec.clone()
	require.NoError(t, c.setHWAcked(HostLedgerHWAcked{EnrolmentID: e2, Epoch: operation.Epoch{Counter: 8, Holder: fid(0xA8)}}))
	got, _ = rec.HWAcked()
	assert.Equal(t, e1, got.EnrolmentID, "the original record is unchanged")
	// It is covered by the ledger tag like any member.
	assert.Contains(t, string(c.tagInput()), ledgerMemberHWAcked)
}

// TestFencingManager_FenceFloorRecheck: a fencing-mode record is approved
// only while its fencing floor is not below the counters read at approval
// (guard fence-floor-recheck-at-approval); without the authority, or when
// the counters cannot be read, nothing is approved.
func TestFencingManager_FenceFloorRecheck(t *testing.T) {
	ctx := context.Background()
	rec := &enrolmentRecord{EnrolmentID: hex.EncodeToString(fid(1)), ProviderUID: "p-uid", Mode: hostidentity.ModeFencing, FenceFloor: 4}
	r := &HostEnrolmentRequestReconciler{Fencing: &fakeFencingAuthority{current: 4}}
	stale, err := r.fenceFloorStale(ctx, rec)
	require.NoError(t, err)
	assert.False(t, stale)
	r.Fencing = &fakeFencingAuthority{current: 5}
	stale, err = r.fenceFloorStale(ctx, rec)
	require.NoError(t, err)
	assert.True(t, stale, "a term committed or reserved since the draw")
	r.Fencing = &fakeFencingAuthority{err: fencing.ErrFloorUnavailable}
	_, err = r.fenceFloorStale(ctx, rec)
	require.ErrorIs(t, err, fencing.ErrFloorUnavailable)
	r.Fencing = nil
	_, err = r.fenceFloorStale(ctx, rec)
	require.Error(t, err)
}

// TestFencingManager_RecordMode: a fencing-mode record carries its mode and
// floor into the enrolment record (in a development build) and two records
// differing only in them are not the same.
func TestFencingManager_RecordMode(t *testing.T) {
	a := enrolmentRecord{EnrolmentID: hex.EncodeToString(fid(1)), ProviderUID: "0f9e5a52-3c1b-4c55-9e43-6a3b1f0c2d11", InstallID: hex.EncodeToString(fid(0x1a)),
		Mode: hostidentity.ModeFencing, FenceFloor: 3}
	b := a
	b.FenceFloor = 4
	assert.False(t, a.same(b))
	rec, err := a.toRecord()
	if !hostidentity.FencingRecordsCompiled {
		require.Error(t, err, "a release build has no fencing-mode record")
		return
	}
	require.NoError(t, err)
	assert.Equal(t, hostidentity.ModeFencing, rec.Mode)
	assert.Equal(t, uint64(3), rec.FenceFloor)
}

// readyFencingHost records that the host activated e under enrolment, its run
// complete.
func readyFencingHost(h *HostAnswers, provider *infravirtrigaudiov1beta1.Provider, host string, enrolment []byte, e operation.Epoch) {
	h.updateFencing(provider, host, func(st *hostFencingState) {
		st.scopeTo(enrolment)
		st.activated, st.complete = e, true
	})
}

// failingReader is a client.Reader whose List fails.
type failingReader struct{ client.Reader }

func (failingReader) List(context.Context, client.ObjectList, ...client.ListOption) error {
	return errors.New("the API server is unreachable")
}

// TestFencingManager_InheritedOrphanHold: an inherited operation an open
// attempt marker names with the same kind, attempt and binding is adopted
// (guard inherited-marker-identity); one no matching open marker names, or
// a closed marker, holds its VM (guard inherited-orphan-hold). A run's
// orphans replace the previous run's; markers that cannot be read fail the
// page (guard inherited-marker-list-fail-closed).
func TestFencingManager_InheritedOrphanHold(t *testing.T) {
	ctx := context.Background()
	scheme := cloudInitScheme(t)
	opOpen, opClosed, opNone, opOther := fid(0x0a), fid(0x0b), fid(0x0c), fid(0x0d)
	binding := fid(2)
	vm := &infravirtrigaudiov1beta1.VirtualMachine{ObjectMeta: metav1.ObjectMeta{Name: "vm", Namespace: "ns", UID: types.UID("vm-uid")},
		Status: infravirtrigaudiov1beta1.VirtualMachineStatus{OperationAttempts: []infravirtrigaudiov1beta1.OperationAttempt{
			{OpID: hex.EncodeToString(opOpen), Kind: infravirtrigaudiov1beta1.OperationAttemptKindCreate, Attempt: 1,
				BindingID: hex.EncodeToString(binding), Phase: infravirtrigaudiov1beta1.OperationAttemptPhaseSent},
			{OpID: hex.EncodeToString(opOther), Kind: infravirtrigaudiov1beta1.OperationAttemptKindCreate, Attempt: 2,
				BindingID: hex.EncodeToString(binding), Phase: infravirtrigaudiov1beta1.OperationAttemptPhaseSent},
			{OpID: hex.EncodeToString(opClosed), Kind: infravirtrigaudiov1beta1.OperationAttemptKindCreate, Attempt: 1,
				BindingID: hex.EncodeToString(binding), Phase: infravirtrigaudiov1beta1.OperationAttemptPhaseTerminal},
		}}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(vm).WithStatusSubresource(vm).Build()
	provider := &infravirtrigaudiov1beta1.Provider{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "ns", UID: "p-uid"}}
	h := &HostAnswers{VMs: c, Fencing: &fakeFencingAuthority{}}
	op := func(id []byte) *providerv1.InheritedOperation {
		return &providerv1.InheritedOperation{OpId: id, VmUid: "vm-uid", Attempt: 1, BindingId: binding,
			Kind: int32(providerv1.OperationKind_OPERATION_KIND_CREATE)}
	}
	run := func(ops ...*providerv1.InheritedOperation) {
		h.updateFencing(provider, "h1", func(st *hostFencingState) { st.runOrphans, st.runAdopt = nil, nil })
		require.NoError(t, h.classifyInherited(ctx, provider, "h1", ops, nil))
		h.updateFencing(provider, "h1", func(st *hostFencingState) { st.orphans, st.adopt = st.runOrphans, st.runAdopt })
	}
	run(op(opOpen), op(opClosed), op(opNone), op(opOther))
	assert.ElementsMatch(t, []string{hex.EncodeToString(opClosed), hex.EncodeToString(opNone), hex.EncodeToString(opOther)},
		h.orphanHold(provider, "h1", "vm-uid"), "a closed marker, no marker, or a marker of another attempt holds the VM")
	assert.True(t, h.adoptionPending(provider, "h1", hex.EncodeToString(opOpen)))
	assert.Empty(t, h.orphanHold(provider, "h1", "other-vm"))

	run(op(opOpen))
	assert.Empty(t, h.orphanHold(provider, "h1", "vm-uid"), "a later run's orphans replace the earlier run's")

	assert.Equal(t, inheritedOrphan, judgeInherited(op(opNone), nil))
	assert.Equal(t, inheritedOrphan, judgeInherited(op(opOpen), &openMarker{kind: providerv1.OperationKind_OPERATION_KIND_DELETE,
		attempt: 1, binding: hex.EncodeToString(binding)}), "another kind")

	hf := &HostAnswers{VMs: failingReader{}, Fencing: &fakeFencingAuthority{}}
	require.Error(t, hf.classifyInherited(ctx, provider, "h1", []*providerv1.InheritedOperation{op(opOpen)}, nil))
	assert.Empty(t, hf.fencingOf(provider, "h1").runOrphans, "nothing is classified without the markers")
}

// TestFencingManager_AdoptionSent: a re-sent adoption request is no longer
// pending (not sent again) and waits for an adoption check (guard
// adoption-until-verified); a send of an operation that was not to adopt
// changes nothing.
func TestFencingManager_AdoptionSent(t *testing.T) {
	provider := &infravirtrigaudiov1beta1.Provider{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "ns", UID: "p-uid"}}
	h := &HostAnswers{Fencing: &fakeFencingAuthority{}}
	h.updateFencing(provider, "h1", func(st *hostFencingState) { st.adopt = map[string]bool{"op": true} })
	assert.True(t, h.adoptionPending(provider, "h1", "op"), "checking does not change it")
	assert.False(t, h.adoptionsToVerify(provider, "h1"))
	h.adoptionSent(provider, "h1", "other")
	assert.False(t, h.adoptionsToVerify(provider, "h1"), "not an adoption request")
	h.adoptionSent(provider, "h1", "op")
	assert.False(t, h.adoptionPending(provider, "h1", "op"), "not sent again on the next reconcile")
	assert.True(t, h.adoptionsToVerify(provider, "h1"), "waits for an adoption check")
}

// TestFencingManager_StateScopedToEnrolment: a host's activation, orphans
// and adoptions do not carry over to a new enrolment (guard
// fencing-state-enrolment-scope).
func TestFencingManager_StateScopedToEnrolment(t *testing.T) {
	provider := &infravirtrigaudiov1beta1.Provider{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "ns", UID: "p-uid"}}
	term := operation.Epoch{Counter: 11, Holder: fid(0xE5)}
	h := &HostAnswers{Fencing: &fakeFencingAuthority{epochs: map[string]operation.Epoch{"p-uid": term}}}
	readyFencingHost(h, provider, "h1", fid(1), term)
	h.updateFencing(provider, "h1", func(st *hostFencingState) {
		st.orphans, st.adopt, st.sent = map[string][]string{"vm": {"op"}}, map[string]bool{"op2": true}, map[string]bool{"op3": true}
	})
	require.True(t, h.readyAtTerm(provider, "h1", fid(1)))
	h.updateFencing(provider, "h1", func(st *hostFencingState) { st.scopeTo(fid(2)) })
	st := h.fencingOf(provider, "h1")
	assert.Zero(t, st.activated.Counter)
	assert.False(t, st.complete)
	assert.Empty(t, st.orphans)
	assert.Empty(t, st.adopt)
	assert.Empty(t, st.sent)
	assert.False(t, h.readyAtTerm(provider, "h1", fid(2)))
	assert.False(t, h.readyAtTerm(provider, "h1", fid(1)))
	h.forgetFencing(provider, "h1")
	assert.Empty(t, h.fencingOf(provider, "h1").enrolment)
}

// TestFencingManager_AckRules: an acknowledgement is never lowered within an
// enrolment (guard ack-never-lowered) and only the host's current enrolment
// is acknowledged (guard ack-current-enrolment).
func TestFencingManager_AckRules(t *testing.T) {
	rec := &HostLedgerRecord{}
	_, err := ackActivation(rec, fid(1), operation.Epoch{Counter: 7, Holder: fid(0xA7)})
	require.NoError(t, err)
	changed, err := ackActivation(rec, fid(1), operation.Epoch{Counter: 6, Holder: fid(0xA9)})
	require.NoError(t, err)
	assert.False(t, changed)
	got, _ := rec.HWAcked()
	assert.Equal(t, uint64(7), got.Epoch.Counter, "never lowered")
	changed, err = ackActivation(rec, fid(1), operation.Epoch{Counter: 7, Holder: fid(0xA8)})
	require.NoError(t, err)
	assert.True(t, changed, "raised by the holder at the same counter")
	assert.True(t, ackEnrolmentCurrent(fid(1), fid(1)))
	assert.False(t, ackEnrolmentCurrent(fid(2), fid(1)), "an answer of a replaced enrolment")
}

// TestFencingManager_OperationSession: an operation grant to a host in
// fencing mode is prepared only once the host has completed its activation
// of the term's epoch under the attempt's enrolment; it then names the
// ledger's adopted session (guard operation-grant-session) and the term's
// epoch, whatever epoch the attempt was minted under.
func TestFencingManager_OperationSession(t *testing.T) {
	provider := &infravirtrigaudiov1beta1.Provider{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "ns", UID: "p-uid"}}
	term := operation.Epoch{Counter: 11, Holder: fid(0xE5)}
	h := &HostAnswers{Fencing: &fakeFencingAuthority{epochs: map[string]operation.Epoch{"p-uid": term}}}
	session := [16]byte{1, 2, 3}
	h.updateLedger(provider, "h1", func(st *hostLedgerState) { st.ready, st.session = true, session })
	p := &contracts.PreparedOperation{Identity: contracts.OperationAttemptIdentity{EnrolmentID: fid(1), Epoch: contracts.OperationEpoch{Counter: 3,
		Holder: fid(0xE0)}, MintEpoch: contracts.OperationEpoch{Counter: 2, Holder: fid(1)}}}
	require.ErrorIs(t, h.prepareFencingSend(provider, "h1", p), errLedgerNotAttested, "not activated")
	readyFencingHost(h, provider, "h1", fid(1), operation.Epoch{Counter: 10, Holder: fid(0xE4)})
	require.ErrorIs(t, h.prepareFencingSend(provider, "h1", p), errLedgerNotAttested, "activated at an older epoch")
	readyFencingHost(h, provider, "h1", fid(1), term)
	h.updateFencing(provider, "h1", func(st *hostFencingState) { st.complete = false })
	require.ErrorIs(t, h.prepareFencingSend(provider, "h1", p), errLedgerNotAttested, "the activation run is incomplete")
	h.updateFencing(provider, "h1", func(st *hostFencingState) { st.complete = true })
	require.NoError(t, h.prepareFencingSend(provider, "h1", p))
	assert.Equal(t, session[:], p.AttestationID)
	assert.Equal(t, contracts.OperationEpoch{Counter: 11, Holder: fid(0xE5)}, p.Identity.Epoch)
	assert.Equal(t, uint64(2), p.Identity.MintEpoch.Counter, "the mint epoch is kept")
	p.Identity.EnrolmentID = fid(2)
	require.ErrorIs(t, h.prepareFencingSend(provider, "h1", p), errLedgerNotAttested, "another enrolment")
}

// TestFencingManager_SendVersion: a host the manager holds in fencing mode
// is sent nothing until its agent accepts grant version 3, it is attested in
// the ledger's session and it has completed its activation of the term's
// epoch, then grant version 3 (guard activation-run-complete); a release
// build never sends grant version 3.
func TestFencingManager_SendVersion(t *testing.T) {
	provider := &infravirtrigaudiov1beta1.Provider{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "ns", UID: "p-uid"}}
	term := operation.Epoch{Counter: 11, Holder: fid(0xE5)}
	h := &HostAnswers{Fencing: &fakeFencingAuthority{epochs: map[string]operation.Epoch{"p-uid": term}}, Ledger: &HostLedger{}}
	session, store := [16]byte{1}, [16]byte{2}
	hs := &hostAnswerState{hostGrantVersions: []uint32{grantverify.LedgerGrantVersion}, fencingMode: true,
		hostAPIVersion: ledgerAgentAPIVersion, hostSession: session, hostAnswerStore: store, hostAnswerEnrol: fid(1)}
	h.hosts = map[string]*hostAnswerState{hostAnswerKey(provider, "h1"): hs}
	v, ok := h.sendVersion(provider, "h1")
	if !grantverify.FencingCompiled {
		assert.NotEqual(t, grantverify.FencingGrantVersion, v, "a release build never sends grant version 3")
		return
	}
	assert.False(t, ok, "the agent does not accept grant version 3: nothing is sent")
	hs.hostGrantVersions = []uint32{grantverify.FencingGrantVersion}
	_, ok = h.sendVersion(provider, "h1")
	assert.False(t, ok, "not attested")
	h.updateLedger(provider, "h1", func(st *hostLedgerState) { st.ready, st.session, st.store = true, session, store })
	_, ok = h.sendVersion(provider, "h1")
	assert.False(t, ok, "attested, not activated")
	readyFencingHost(h, provider, "h1", fid(1), term)
	h.updateFencing(provider, "h1", func(st *hostFencingState) { st.complete = false })
	_, ok = h.sendVersion(provider, "h1")
	assert.False(t, ok, "activated, run incomplete")
	h.updateFencing(provider, "h1", func(st *hostFencingState) { st.complete = true })
	v, ok = h.sendVersion(provider, "h1")
	assert.True(t, ok)
	assert.Equal(t, grantverify.FencingGrantVersion, v)
	h.Fencing = &fakeFencingAuthority{}
	_, ok = h.sendVersion(provider, "h1")
	assert.False(t, ok, "held: nothing is sent")
}

// recordingAuthority records the orders of the grants it was asked for.
type recordingAuthority struct {
	countingAuthority
	markOrders   []contracts.LedgerMarkOrder
	retireOrders []contracts.RetireOrder
}

func (r *recordingAuthority) LedgerMark(_ context.Context, o contracts.LedgerMarkOrder) (contracts.AuthorityRead, error) {
	r.markOrders = append(r.markOrders, o)
	return contracts.AuthorityRead{}, nil
}

func (r *recordingAuthority) RetireIfUnknown(_ context.Context, o contracts.RetireOrder) (contracts.AuthorityRead, error) {
	r.retireOrders = append(r.retireOrders, o)
	return contracts.AuthorityRead{}, nil
}

// fencingHostAnswers is a HostAnswers holding host h1 of provider in
// fencing mode, attested and ready at term under enrolment.
func fencingHostAnswers(provider *infravirtrigaudiov1beta1.Provider, term operation.Epoch, enrolment []byte) *HostAnswers {
	h := &HostAnswers{Fencing: &fakeFencingAuthority{epochs: map[string]operation.Epoch{string(provider.UID): term},
		head: fencing.LogPosition{Incarnation: 1, Seq: 3}}, Ledger: &HostLedger{}}
	h.hosts = map[string]*hostAnswerState{hostAnswerKey(provider, "h1"): {fencingMode: true, hostAnswerEnrol: enrolment,
		hostGrantVersions: []uint32{grantverify.FencingGrantVersion}}}
	readyFencingHost(h, provider, "h1", enrolment, term)
	return h
}

// TestFencingManager_AuthorityGrantsV3: an attestation, a ledger mark and a
// retirement to a host in fencing mode go at grant version 3 under the
// term's epoch (guard fencing-authority-grants-v3); a ledger mark or a
// retirement is not sent before the host activated the term's epoch.
func TestFencingManager_AuthorityGrantsV3(t *testing.T) {
	ctx := context.Background()
	provider := &infravirtrigaudiov1beta1.Provider{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "ns", UID: "p-uid"}}
	term := operation.Epoch{Counter: 11, Holder: fid(0xE5)}
	enrol := fid(1)
	h := fencingHostAnswers(provider, term, enrol)
	tr := HostTrust{FencingMode: true, FenceFloor: 4, Enrolment: operation.Enrolment{EnrolmentID: enrol, Epoch: term}}

	rec := &HostLedgerRecord{StoreID: [16]byte{1}, Position: HostLedgerPosition{Seq: 9}}
	e, fo, err := h.attestEpoch(ctx, provider, tr, rec, nil)
	require.NoError(t, err)
	assert.Equal(t, term, e)
	require.NotNil(t, fo, "a version 3 attestation")
	assert.Equal(t, uint64(3), fo.EALSeq)
	assert.Equal(t, term.Counter, fo.IssuedFloor)
	assert.Equal(t, contracts.OperationEpoch{Counter: 4, Holder: make([]byte, 16)}, fo.HWAcked)
	held := fencingHostAnswers(provider, term, enrol)
	held.Fencing = &fakeFencingAuthority{}
	_, _, err = held.attestEpoch(ctx, provider, tr, rec, nil)
	require.ErrorIs(t, err, errNotAttestable, "held: no attestation")
	_, fo, err = h.attestEpoch(ctx, provider, HostTrust{Enrolment: tr.Enrolment}, rec, nil)
	require.NoError(t, err)
	assert.Nil(t, fo, "a host in identity mode: grant version 2")
	if !grantverify.FencingCompiled {
		// A release build never holds a host in fencing mode.
		return
	}

	auth := &recordingAuthority{}
	store := [16]byte{1}
	own := &HostLedgerRecord{StoreID: store, WriteCounter: 4, AttestationID: [16]byte{5},
		AttestationState: infravirtrigaudiov1beta1.HostAgentLedgerAttestationAttested, Position: HostLedgerPosition{Seq: 10}}
	h.Ledger.own = map[[16]byte]*HostLedgerRecord{store: own.clone()}
	_, err = h.sendLedgerMark(ctx, provider, auth, "h1", tr, own)
	require.NoError(t, err)
	require.Len(t, auth.markOrders, 1)
	assert.Equal(t, grantverify.FencingGrantVersion, auth.markOrders[0].GrantVersion)
	assert.Equal(t, term.Counter, auth.markOrders[0].Epoch.Counter)

	e2 := retireFixture()
	e2.prepared.Kind = contracts.OperationKindCreate
	e2.prepared.Identity.ProviderUID, e2.prepared.Identity.HostID, e2.prepared.Identity.EnrolmentID = "p-uid", "h1", enrol
	e2.ledger.GenerationEnrolments = append(e2.ledger.GenerationEnrolments, enrol)
	_, err = h.sendRetire(ctx, auth, e2.ledger, e2.prepared, retireSession)
	require.NoError(t, err)
	require.Len(t, auth.retireOrders, 1)
	assert.Equal(t, grantverify.FencingGrantVersion, auth.retireOrders[0].GrantVersion)
	assert.Equal(t, term.Counter, auth.retireOrders[0].Identity.Epoch.Counter)

	// Not activated at the term's epoch: neither is sent.
	h.updateFencing(provider, "h1", func(st *hostFencingState) { st.activated = operation.Epoch{} })
	_, err = h.sendLedgerMark(ctx, provider, auth, "h1", tr, own)
	require.ErrorIs(t, err, errNotMarkable)
	_, err = h.sendRetire(ctx, auth, e2.ledger, e2.prepared, retireSession)
	require.ErrorIs(t, err, errNotRetirable)
	assert.Len(t, auth.markOrders, 1)
	assert.Len(t, auth.retireOrders, 1)
}

// TestFencingManager_RekeyNoDowngrade: no identity-mode record is drawn for a
// host enrolled in fencing mode (guard rekey-no-mode-downgrade).
func TestFencingManager_RekeyNoDowngrade(t *testing.T) {
	fencingCur := fencingRecordOf(fid(1), 2, 5)
	assert.True(t, rekeyDowngradeRefused(fencingCur, false))
	assert.False(t, rekeyDowngradeRefused(fencingCur, true))
	assert.False(t, rekeyDowngradeRefused(&currentEnrolment{}, false), "identity to identity")
	assert.False(t, rekeyDowngradeRefused(nil, false), "a first enrolment")
}

// TestFencingManager_NoEpochHoldsVM: a VM on a host in fencing mode is held,
// with no attempt marker written, while the manager holds no epoch for the
// Provider (guard fencing-no-epoch-hold).
func TestFencingManager_NoEpochHoldsVM(t *testing.T) {
	ctx := context.Background()
	vm := &infravirtrigaudiov1beta1.VirtualMachine{ObjectMeta: metav1.ObjectMeta{Name: "vm", Namespace: "ns", UID: "vm-uid"}}
	c := fake.NewClientBuilder().WithScheme(cloudInitScheme(t)).WithObjects(vm).WithStatusSubresource(vm).Build()
	provider := &infravirtrigaudiov1beta1.Provider{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "ns", UID: "p-uid"}}
	trust := &staticTrust{trusts: map[string]HostTrust{"h1": {FencingMode: true, Enrolment: operation.Enrolment{EnrolmentID: fid(1)}}}}
	r := &VirtualMachineReconciler{Client: c, HostAnswers: &HostAnswers{Trust: trust}}
	got := &infravirtrigaudiov1beta1.VirtualMachine{}
	require.NoError(t, c.Get(ctx, types.NamespacedName{Namespace: "ns", Name: "vm"}, got))
	_, step, _, ok := r.grantEnrolment(ctx, got, identityAttempt{providerCR: provider}, "h1")
	require.False(t, ok)
	assert.Equal(t, stepHeld, step)
	cond := meta.FindStatusCondition(got.Status.Conditions, "Ready")
	require.NotNil(t, cond)
	assert.Contains(t, cond.Message, "fencing mode")
	assert.Empty(t, got.Status.OperationAttempts, "no marker")
}

// TestFencingManager_AdoptionRefusals: a refused re-send of an adoption
// request waits before the next (doubling), and after adoptionMaxRefusals
// refusals the request becomes an orphan hold of its VM (guard
// adoption-refusal-bound); a re-send that is answered clears the count.
func TestFencingManager_AdoptionRefusals(t *testing.T) {
	provider := &infravirtrigaudiov1beta1.Provider{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "ns", UID: "p-uid"}}
	now := time.Now()
	h := &HostAnswers{Fencing: &fakeFencingAuthority{}, Now: func() time.Time { return now }}
	h.updateFencing(provider, "h1", func(st *hostFencingState) { st.adopt = map[string]bool{"op": true, "op2": true} })
	for i := 1; i < adoptionMaxRefusals; i++ {
		require.True(t, h.adoptionPending(provider, "h1", "op"), "refusal %d", i)
		h.adoptionRefused(provider, "h1", "op", "vm-uid")
		assert.False(t, h.adoptionPending(provider, "h1", "op"), "waits after refusal %d", i)
		now = now.Add(adoptionRetryMax)
	}
	assert.Empty(t, h.orphanHold(provider, "h1", "vm-uid"))
	h.adoptionRefused(provider, "h1", "op", "vm-uid")
	assert.False(t, h.adoptionPending(provider, "h1", "op"))
	now = now.Add(adoptionRetryMax)
	assert.False(t, h.adoptionPending(provider, "h1", "op"), "no longer an adoption request")
	assert.Equal(t, []string{"op"}, h.orphanHold(provider, "h1", "vm-uid"), "the VM is held")

	h.adoptionRefused(provider, "h1", "op2", "vm-uid")
	now = now.Add(adoptionRetryMax)
	h.adoptionSent(provider, "h1", "op2")
	assert.Empty(t, h.fencingOf(provider, "h1").refusals["op2"], "an answered re-send clears the count")
}
