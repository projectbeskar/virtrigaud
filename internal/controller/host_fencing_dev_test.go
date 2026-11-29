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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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
// operations after each cursor.
type fakeActivator struct {
	contracts.HostAuthorityCaller
	t      *testing.T
	p      *trusttest.PKI
	cert   []byte
	hw     opstore.Epoch
	pages  [][]opstore.InheritedOp
	orders []contracts.ActivateOrder
}

func (f *fakeActivator) Activate(_ context.Context, o contracts.ActivateOrder) (contracts.AuthorityRead, error) {
	f.orders = append(f.orders, o)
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
	if page < len(f.pages) {
		inherited = f.pages[page]
	}
	digest := bytes.Repeat([]byte{7}, 32)
	a, err := answer.AuthorityAnswer(answer.Authority{Host: h, GrantKind: providerv1.GrantKind_GRANT_KIND_ACTIVATE, GrantDigest: digest,
		Outcome: providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_APPLIED, Fencing: &opstore.FencingState{HW: f.hw, MinGeneration: 1},
		Inherited: inherited, Truncated: page < len(f.pages)-1, AfterOpID: o.AfterOpID})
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

// TestFencingManager_ActivationPages: the driver activates the term's epoch
// at a host in fencing mode, verifies each signed answer (with the cursor
// it sent), records the activated epoch and pages through the inherited
// operations: one an open marker names is adopted, the others hold their VM.
func TestFencingManager_ActivationPages(t *testing.T) {
	p := trusttest.NewWithRecord(t, func(r *hostidentity.Record) { r.Mode, r.FenceFloor = hostidentity.ModeFencing, 9 })
	block, _ := pem.Decode(p.HostCertPEM)
	pin, err := hostidentity.SPKIPin(&p.HostKey.PublicKey)
	require.NoError(t, err)
	term := operation.Epoch{Counter: 12, Holder: bytes.Repeat([]byte{0xE7}, 16)}
	provider := &infravirtrigaudiov1beta1.Provider{ObjectMeta: metav1.ObjectMeta{Name: "ch", Namespace: "ns", UID: trusttest.ProviderUID}}
	open1, orphan1, orphan2 := bytes.Repeat([]byte{0x0a}, 16), bytes.Repeat([]byte{0x0b}, 16), bytes.Repeat([]byte{0x0c}, 16)
	vm := &infravirtrigaudiov1beta1.VirtualMachine{ObjectMeta: metav1.ObjectMeta{Name: "vm", Namespace: "ns", UID: "vm-uid"},
		Status: infravirtrigaudiov1beta1.VirtualMachineStatus{OperationAttempts: []infravirtrigaudiov1beta1.OperationAttempt{
			{OpID: hex.EncodeToString(open1), Phase: infravirtrigaudiov1beta1.OperationAttemptPhaseAccepted}}}}
	c := fake.NewClientBuilder().WithScheme(cloudInitScheme(t)).WithObjects(vm).WithStatusSubresource(vm).Build()
	h := &HostAnswers{VMs: c, Fencing: &fakeFencingAuthority{epochs: map[string]operation.Epoch{trusttest.ProviderUID: term},
		head: fencing.LogPosition{Incarnation: 1, Seq: 4}}}
	tr := HostTrust{Enrolment: operation.Enrolment{EnrolmentID: p.Record.EnrolmentID, Epoch: term}, InstallID: p.Record.InstallID,
		Pins: []string{pin}, Anchors: p.HostCAPool(), HostURI: p.HostURI, HostName: trusttest.HostName, FencingMode: true, FenceFloor: 9}
	act := &fakeActivator{t: t, p: p, cert: block.Bytes, hw: opstore.Epoch{Counter: term.Counter, Holder: term.Holder},
		pages: [][]opstore.InheritedOp{{inheritedOp(p, open1, "vm-uid")}, {inheritedOp(p, orphan1, "vm-uid"), inheritedOp(p, orphan2, "other")}}}
	rec := &HostLedgerRecord{AttestationID: [16]byte{5}, StoreID: [16]byte{1}}
	require.NoError(t, h.activate(context.Background(), provider, act, trusttest.HostName, tr, rec))

	require.Len(t, act.orders, 2, "two pages")
	assert.Empty(t, act.orders[0].AfterOpID)
	assert.Equal(t, open1, act.orders[1].AfterOpID, "the cursor is the last op_id of the page")
	for _, o := range act.orders {
		assert.Equal(t, term.Counter, o.Epoch.Counter)
		assert.Equal(t, uint64(4), o.EALSeq)
		assert.Equal(t, rec.AttestationID[:], o.AttestationID)
	}
	assert.True(t, h.activatedAtTerm(provider, trusttest.HostName))
	assert.True(t, h.takeAdoption(provider, trusttest.HostName, hex.EncodeToString(open1)))
	assert.Equal(t, []string{hex.EncodeToString(orphan1)}, h.orphanHold(provider, trusttest.HostName, "vm-uid"))
	assert.Equal(t, []string{hex.EncodeToString(orphan2)}, h.orphanHold(provider, trusttest.HostName, "other"))

	// A host that reports another activated epoch is not recorded.
	h2 := &HostAnswers{VMs: c, Fencing: h.Fencing}
	act.hw, act.orders = opstore.Epoch{Counter: term.Counter - 1, Holder: term.Holder}, nil
	require.Error(t, h2.activate(context.Background(), provider, act, trusttest.HostName, tr, rec))
	assert.False(t, h2.activatedAtTerm(provider, trusttest.HostName))

	// Held: nothing is sent.
	h3 := &HostAnswers{VMs: c, Fencing: &fakeFencingAuthority{}}
	act.orders = nil
	require.Error(t, h3.activate(context.Background(), provider, act, trusttest.HostName, tr, rec))
	assert.Empty(t, act.orders)
}
