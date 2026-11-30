//go:build virtrigaud_dev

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
	"crypto/rand"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/agent/answer"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	"github.com/projectbeskar/virtrigaud/internal/agent/trust/trusttest"
	"github.com/projectbeskar/virtrigaud/internal/fencing"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
	"github.com/projectbeskar/virtrigaud/internal/operation"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// fakeActivator is a Provider client whose Activate is answered by a
// fencing-mode host signing with the agent's answer code: pages of inherited
// operations after each cursor. Call n (from 1) fails with no answer when
// fail[n], and answers an empty truncated page when empty[n].
type fakeActivator struct {
	contracts.HostAuthorityCaller
	t      *testing.T
	p      *trusttest.PKI
	cert   []byte
	hw     opstore.Epoch
	pages  [][]opstore.InheritedOp
	fail   map[int]bool
	empty  map[int]bool
	orders []contracts.ActivateOrder
	// adopted are op_ids the host adopted: no longer listed.
	adopted map[string]bool
	// pos and posGrant are the authority log position the host reports and
	// the grant that set it (nil: none).
	pos      *opstore.EALPosition
	posGrant []byte
}

func (f *fakeActivator) Activate(_ context.Context, o contracts.ActivateOrder) (contracts.AuthorityRead, error) {
	f.orders = append(f.orders, o)
	n := len(f.orders)
	if f.fail[n] {
		return contracts.AuthorityRead{}, errors.New("the host is unavailable")
	}
	page := 0
	if len(o.AfterOpID) != 0 {
		for i, pg := range f.pages {
			if len(pg) > 0 && bytes.Equal(pg[len(pg)-1].View.Ref.OpID, o.AfterOpID) {
				page = i + 1
			}
		}
	}
	nonce := make([]byte, 16)
	_, _ = rand.Read(nonce)
	v := opstore.HostView{Enrolment: &opstore.ActiveEnrolment{ProviderUID: trusttest.ProviderUID, HostID: trusttest.HostName,
		StartEpoch: 1, ID: f.p.Record.EnrolmentID, InstallID: f.p.Record.InstallID}, Position: journal.Position{Seq: 7}}
	v.Position.StoreID[0], v.Position.Head[0] = 1, 2
	h := answer.Host{Nonce: nonce, View: v, HostID: trusttest.HostName, Record: f.p.Record, State: providerv1.AgentState_AGENT_STATE_READY,
		AgentVersion: "test", JournalSchemaVersion: 4, ClockFloor: time.Unix(1700000000, 0), Now: time.Now()}
	var inherited []opstore.InheritedOp
	truncated := page < len(f.pages)-1
	if f.empty[n] {
		truncated = true
	} else if page < len(f.pages) {
		for _, op := range f.pages[page] {
			if !f.adopted[hex.EncodeToString(op.View.Ref.OpID)] {
				inherited = append(inherited, op)
			}
		}
	}
	digest := bytes.Repeat([]byte{7}, 32)
	a, err := answer.AuthorityAnswer(answer.Authority{Host: h, GrantKind: providerv1.GrantKind_GRANT_KIND_ACTIVATE, GrantDigest: digest,
		Outcome: providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_APPLIED, Fencing: &opstore.FencingState{HW: f.hw, MinGeneration: 1, EALPosition: f.pos, EALGrant: f.posGrant},
		Inherited: inherited, Truncated: truncated, AfterOpID: o.AfterOpID})
	require.NoError(f.t, err)
	blob, err := answer.SignAs(f.p.HostKey, f.cert, f.p.Record, a)
	require.NoError(f.t, err)
	return contracts.AuthorityRead{SignedRead: contracts.SignedRead{Nonce: nonce, Answer: &contracts.SignedAnswer{BodyType: blob.GetBodyType(),
		Body: blob.GetBody(), Signature: blob.GetSignature(), SignerCertificate: blob.GetSignerCertificate()}}, GrantDigest: digest}, nil
}

// inheritedOp is an inherited operation of the VM vmUID with op_id id.
func inheritedOp(p *trusttest.PKI, id []byte, vmUID string) opstore.InheritedOp {
	return opstore.InheritedOp{View: opstore.OpView{Ref: opstore.OpRef{EnrolmentID: p.Record.EnrolmentID, OpID: id}, VMUID: vmUID,
		BindingID: bytes.Repeat([]byte{2}, 16), Kind: providerv1.OperationKind_OPERATION_KIND_CREATE, Attempt: 1,
		State: opstore.StateAccepted}}
}

// activationFixture is a host in fencing mode, its trust, the term's epoch,
// a VM whose open marker names opOpen, and a HostAnswers driving it.
type activationFixture struct {
	p        *trusttest.PKI
	cert     []byte
	term     operation.Epoch
	provider *infravirtrigaudiov1beta1.Provider
	tr       HostTrust
	rec      *HostLedgerRecord
	h        *HostAnswers
	opOpen   []byte
	now      time.Time
}

func newActivationFixture(t *testing.T) *activationFixture {
	t.Helper()
	p := trusttest.NewWithRecord(t, func(r *hostidentity.Record) { r.Mode, r.FenceFloor = hostidentity.ModeFencing, 9 })
	block, _ := pem.Decode(p.HostCertPEM)
	pin, err := hostidentity.SPKIPin(&p.HostKey.PublicKey)
	require.NoError(t, err)
	f := &activationFixture{p: p, cert: block.Bytes, term: operation.Epoch{Counter: 12, Holder: bytes.Repeat([]byte{0xE7}, 16)},
		provider: &infravirtrigaudiov1beta1.Provider{ObjectMeta: metav1.ObjectMeta{Name: "ch", Namespace: "ns", UID: trusttest.ProviderUID}},
		rec:      &HostLedgerRecord{AttestationID: [16]byte{5}, StoreID: [16]byte{1}}, opOpen: bytes.Repeat([]byte{0x0a}, 16)}
	vm := &infravirtrigaudiov1beta1.VirtualMachine{ObjectMeta: metav1.ObjectMeta{Name: "vm", Namespace: "ns", UID: "vm-uid"},
		Status: infravirtrigaudiov1beta1.VirtualMachineStatus{OperationAttempts: []infravirtrigaudiov1beta1.OperationAttempt{
			{OpID: hex.EncodeToString(f.opOpen), Kind: infravirtrigaudiov1beta1.OperationAttemptKindCreate, Attempt: 1,
				BindingID: hex.EncodeToString(bytes.Repeat([]byte{2}, 16)), Phase: infravirtrigaudiov1beta1.OperationAttemptPhaseAccepted}}}}
	c := fake.NewClientBuilder().WithScheme(cloudInitScheme(t)).WithObjects(vm).WithStatusSubresource(vm).Build()
	f.now = time.Now()
	f.h = &HostAnswers{VMs: c, Fencing: &fakeFencingAuthority{epochs: map[string]operation.Epoch{trusttest.ProviderUID: f.term},
		head: fencing.LogPosition{Incarnation: 1, Seq: 4}}, Now: func() time.Time { return f.now }}
	f.tr = HostTrust{Enrolment: operation.Enrolment{EnrolmentID: p.Record.EnrolmentID, Epoch: f.term}, InstallID: p.Record.InstallID,
		Pins: []string{pin}, Anchors: p.HostCAPool(), HostURI: p.HostURI, HostName: trusttest.HostName, FencingMode: true, FenceFloor: 9}
	return f
}

func (f *activationFixture) activator(t *testing.T, pages ...[]opstore.InheritedOp) *fakeActivator {
	return &fakeActivator{t: t, p: f.p, cert: f.cert, hw: opstore.Epoch{Counter: f.term.Counter, Holder: f.term.Holder}, pages: pages,
		fail: map[int]bool{}, empty: map[int]bool{}, adopted: map[string]bool{}}
}

// later moves the fixture's clock past any drive pacing.
func (f *activationFixture) later() { f.now = f.now.Add(activationRetryMax + time.Second) }

func (f *activationFixture) activate(act *fakeActivator) error {
	return f.h.activate(context.Background(), f.provider, act, trusttest.HostName, f.tr, f.rec)
}

func (f *activationFixture) ready() bool {
	return f.h.readyAtTerm(f.provider, trusttest.HostName, f.p.Record.EnrolmentID)
}

// TestFencingManager_ActivationPages: the driver activates the term's epoch
// at a host in fencing mode, verifies each signed answer (with the cursor
// it sent), records the activated epoch and pages through the inherited
// operations: one a matching open marker names is adopted, the others hold
// their VM; the run is complete after its last page.
func TestFencingManager_ActivationPages(t *testing.T) {
	f := newActivationFixture(t)
	orphan1, orphan2 := bytes.Repeat([]byte{0x0b}, 16), bytes.Repeat([]byte{0x0c}, 16)
	act := f.activator(t, []opstore.InheritedOp{inheritedOp(f.p, f.opOpen, "vm-uid")},
		[]opstore.InheritedOp{inheritedOp(f.p, orphan1, "vm-uid"), inheritedOp(f.p, orphan2, "other")})
	require.NoError(t, f.activate(act))
	require.Len(t, act.orders, 2, "two pages")
	assert.Empty(t, act.orders[0].AfterOpID)
	assert.Equal(t, f.opOpen, act.orders[1].AfterOpID, "the cursor is the last op_id of the page")
	for _, o := range act.orders {
		assert.Equal(t, f.term.Counter, o.Epoch.Counter)
		assert.Equal(t, uint64(4), o.EALSeq)
		assert.Equal(t, f.rec.AttestationID[:], o.AttestationID)
	}
	assert.True(t, f.ready())
	assert.True(t, f.h.adoptionPending(f.provider, trusttest.HostName, hex.EncodeToString(f.opOpen)))
	assert.Equal(t, []string{hex.EncodeToString(orphan1)}, f.h.orphanHold(f.provider, trusttest.HostName, "vm-uid"))
	assert.Equal(t, []string{hex.EncodeToString(orphan2)}, f.h.orphanHold(f.provider, trusttest.HostName, "other"))

	// A host that reports another activated epoch is not recorded.
	g := newActivationFixture(t)
	act = g.activator(t)
	act.hw = opstore.Epoch{Counter: g.term.Counter - 1, Holder: g.term.Holder}
	require.Error(t, g.activate(act))
	assert.False(t, g.h.activatedAtTerm(g.provider, trusttest.HostName, g.p.Record.EnrolmentID))

	// Held: nothing is sent.
	g.h.Fencing, act.orders = &fakeFencingAuthority{}, nil
	require.Error(t, g.activate(act))
	assert.Empty(t, act.orders)
}

// TestFencingManager_ActivationEmptyTruncatedPage: an empty page that says
// more follows ("ask again") is not the end: the host is activated but not
// ready, the same cursor is asked again at the next drive, and the run
// completes then (guard activation-run-complete).
func TestFencingManager_ActivationEmptyTruncatedPage(t *testing.T) {
	f := newActivationFixture(t)
	orphan := bytes.Repeat([]byte{0x0b}, 16)
	act := f.activator(t, []opstore.InheritedOp{inheritedOp(f.p, f.opOpen, "vm-uid")}, []opstore.InheritedOp{inheritedOp(f.p, orphan, "vm-uid")})
	act.empty[2] = true
	require.NoError(t, f.activate(act))
	require.Len(t, act.orders, 2)
	assert.True(t, f.h.activatedAtTerm(f.provider, trusttest.HostName, f.p.Record.EnrolmentID))
	assert.False(t, f.ready(), "an empty truncated page is not the end")
	assert.Empty(t, f.h.orphanHold(f.provider, trusttest.HostName, "vm-uid"), "orphans count only once the run is complete")
	require.Error(t, f.activate(act), "the next drive is paced")
	require.Len(t, act.orders, 2, "nothing sent while paced")
	f.later()
	require.NoError(t, f.activate(act))
	require.Len(t, act.orders, 3)
	assert.Equal(t, f.opOpen, act.orders[2].AfterOpID, "the same cursor is asked again")
	assert.True(t, f.ready())
	assert.Equal(t, []string{hex.EncodeToString(orphan)}, f.h.orphanHold(f.provider, trusttest.HostName, "vm-uid"))
}

// TestFencingManager_ActivationErrorOnSecondPage: a failed second page leaves
// the run incomplete (not ready) with its cursor; the next drive resumes it.
func TestFencingManager_ActivationErrorOnSecondPage(t *testing.T) {
	f := newActivationFixture(t)
	orphan := bytes.Repeat([]byte{0x0b}, 16)
	act := f.activator(t, []opstore.InheritedOp{inheritedOp(f.p, f.opOpen, "vm-uid")}, []opstore.InheritedOp{inheritedOp(f.p, orphan, "vm-uid")})
	act.fail[2] = true
	require.Error(t, f.activate(act))
	assert.False(t, f.ready())
	f.later()
	require.NoError(t, f.activate(act))
	require.Len(t, act.orders, 3)
	assert.Equal(t, f.opOpen, act.orders[2].AfterOpID, "resumed from the cursor")
	assert.True(t, f.ready())
	assert.Equal(t, []string{hex.EncodeToString(orphan)}, f.h.orphanHold(f.provider, trusttest.HostName, "vm-uid"))
}

// TestFencingManager_ActivationPageCap: a run longer than the page bound of
// one drive stays incomplete and resumes from its cursor.
func TestFencingManager_ActivationPageCap(t *testing.T) {
	saved := maxActivationPages
	maxActivationPages = 1
	t.Cleanup(func() { maxActivationPages = saved })
	f := newActivationFixture(t)
	orphan := bytes.Repeat([]byte{0x0b}, 16)
	act := f.activator(t, []opstore.InheritedOp{inheritedOp(f.p, f.opOpen, "vm-uid")}, []opstore.InheritedOp{inheritedOp(f.p, orphan, "vm-uid")})
	require.NoError(t, f.activate(act))
	assert.False(t, f.ready(), "one page read of two")
	f.later()
	require.NoError(t, f.activate(act))
	assert.Equal(t, f.opOpen, act.orders[1].AfterOpID)
	assert.True(t, f.ready())
}

// TestFencingManager_AdoptionVerified: after the activation, an operation a
// matching open marker names is to adopt; once re-sent (the VM controller's
// send records it) it is not sent again, and the next adoption check, an
// activation at the same epoch answered and signed by the host, decides:
// still listed (the re-send did not reach the host) makes it a request again;
// no longer listed (the host adopted it) clears it for good (guard
// adoption-until-verified).
func TestFencingManager_AdoptionVerified(t *testing.T) {
	f := newActivationFixture(t)
	act := f.activator(t, []opstore.InheritedOp{inheritedOp(f.p, f.opOpen, "vm-uid")})
	require.NoError(t, f.activate(act))
	require.True(t, f.ready())
	opID := hex.EncodeToString(f.opOpen)
	require.True(t, f.h.adoptionPending(f.provider, trusttest.HostName, opID))

	// The re-send is answered but never reached the host.
	f.h.adoptionSent(f.provider, trusttest.HostName, opID)
	assert.False(t, f.h.adoptionPending(f.provider, trusttest.HostName, opID), "not sent again before the check")
	require.NoError(t, f.h.verifyAdoptions(context.Background(), f.provider, act, trusttest.HostName, f.tr, f.rec))
	assert.True(t, f.h.adoptionPending(f.provider, trusttest.HostName, opID), "still listed: sent again")
	assert.False(t, f.h.adoptionsToVerify(f.provider, trusttest.HostName))

	// Sent again; the host adopts it.
	f.h.adoptionSent(f.provider, trusttest.HostName, opID)
	act.adopted[opID] = true
	before := len(act.orders)
	require.NoError(t, f.h.verifyAdoptions(context.Background(), f.provider, act, trusttest.HostName, f.tr, f.rec))
	assert.Len(t, act.orders, before+1, "one signed listing")
	assert.False(t, f.h.adoptionPending(f.provider, trusttest.HostName, opID), "adopted: never sent again")
	assert.False(t, f.h.adoptionsToVerify(f.provider, trusttest.HostName))
	assert.True(t, f.ready(), "the check does not reopen the run")

	// An incomplete listing changes nothing.
	f.h.updateFencing(f.provider, trusttest.HostName, func(st *hostFencingState) { st.sent = map[string]bool{opID: true} })
	act.empty[len(act.orders)+1] = true
	require.Error(t, f.h.verifyAdoptions(context.Background(), f.provider, act, trusttest.HostName, f.tr, f.rec))
	assert.True(t, f.h.adoptionsToVerify(f.provider, trusttest.HostName))
}

// TestFencingManager_ActivationMarkersReadOnce: one drive reads the attempt
// markers once, whatever number of pages it classifies.
func TestFencingManager_ActivationMarkersReadOnce(t *testing.T) {
	f := newActivationFixture(t)
	counting := &markerListCounter{Reader: f.h.VMs}
	f.h.VMs = counting
	act := f.activator(t, []opstore.InheritedOp{inheritedOp(f.p, f.opOpen, "vm-uid")},
		[]opstore.InheritedOp{inheritedOp(f.p, bytes.Repeat([]byte{0x0b}, 16), "vm-uid")},
		[]opstore.InheritedOp{inheritedOp(f.p, bytes.Repeat([]byte{0x0c}, 16), "vm-uid")})
	require.NoError(t, f.activate(act))
	require.True(t, f.ready())
	assert.Len(t, act.orders, 3)
	assert.Equal(t, 1, counting.lists)
}

// markerListCounter counts List calls.
type markerListCounter struct {
	client.Reader
	lists int
}

func (c *markerListCounter) List(ctx context.Context, l client.ObjectList, o ...client.ListOption) error {
	c.lists++
	return c.Reader.List(ctx, l, o...)
}

// TestFencingManager_PacingAtTerm: a run completed at an earlier epoch does
// not count after a term change: a failed drive at the new epoch is paced
// and counted as incomplete from then (guard activation-pacing-at-term).
func TestFencingManager_PacingAtTerm(t *testing.T) {
	f := newActivationFixture(t)
	act := f.activator(t)
	require.NoError(t, f.activate(act))
	require.True(t, f.ready())
	next := operation.Epoch{Counter: f.term.Counter + 1, Holder: bytes.Repeat([]byte{0xE8}, 16)}
	f.h.Fencing = &fakeFencingAuthority{epochs: map[string]operation.Epoch{trusttest.ProviderUID: next}, head: fencing.LogPosition{Incarnation: 1, Seq: 4}}
	act.fail[len(act.orders)+1] = true
	require.Error(t, f.activate(act))
	st := f.h.fencingOf(f.provider, trusttest.HostName)
	assert.False(t, st.retryAt.IsZero(), "the next drive is paced")
	assert.False(t, st.incompleteSince.IsZero(), "incomplete from the first failed drive at the new epoch")
	sent := len(act.orders)
	require.Error(t, f.activate(act))
	assert.Len(t, act.orders, sent, "nothing sent while paced")
}

// TestFencingManager_AdoptionCheckAtActivated: an adoption check runs only at
// the term's epoch the host activated, read without evaluating: after a term
// change it is skipped, nothing is sent and nothing is acquired (guard
// adoption-check-at-activated).
func TestFencingManager_AdoptionCheckAtActivated(t *testing.T) {
	f := newActivationFixture(t)
	act := f.activator(t, []opstore.InheritedOp{inheritedOp(f.p, f.opOpen, "vm-uid")})
	require.NoError(t, f.activate(act))
	opID := hex.EncodeToString(f.opOpen)
	f.h.adoptionSent(f.provider, trusttest.HostName, opID)
	auth := &fakeFencingAuthority{epochs: map[string]operation.Epoch{trusttest.ProviderUID: {Counter: f.term.Counter + 1,
		Holder: bytes.Repeat([]byte{0xE8}, 16)}}, head: fencing.LogPosition{Incarnation: 1, Seq: 4}}
	f.h.Fencing = auth
	sent := len(act.orders)
	require.Error(t, f.h.verifyAdoptions(context.Background(), f.provider, act, trusttest.HostName, f.tr, f.rec))
	assert.Len(t, act.orders, sent, "nothing sent")
	assert.Zero(t, auth.evaluations, "nothing evaluated (no acquisition)")
	assert.True(t, f.h.adoptionsToVerify(f.provider, trusttest.HostName), "the request waits for a check at the activated epoch")
	assert.Equal(t, f.term, f.h.fencingOf(f.provider, trusttest.HostName).activated, "the activated epoch is unchanged")
}
