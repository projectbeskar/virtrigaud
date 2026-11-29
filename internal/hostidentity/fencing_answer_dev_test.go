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

package hostidentity_test

import (
	"bytes"
	"crypto/rand"
	"encoding/pem"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/projectbeskar/virtrigaud/internal/agent/answer"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	"github.com/projectbeskar/virtrigaud/internal/agent/trust/trusttest"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// fencingFixture is answerFixture for a host enrolled in fencing mode.
func fencingFixture(t *testing.T) *answerFixture {
	t.Helper()
	p := trusttest.NewWithRecord(t, func(r *hostidentity.Record) { r.Mode, r.FenceFloor = hostidentity.ModeFencing, 9 })
	block, _ := pem.Decode(p.HostCertPEM)
	pin, err := hostidentity.SPKIPin(&p.HostKey.PublicKey)
	require.NoError(t, err)
	n := make([]byte, 16)
	_, _ = rand.Read(n)
	return &answerFixture{pki: p, cert: block.Bytes, nonce: n, pin: pin}
}

// signFencing signs body as the fencing-mode host of f does.
func (f *answerFixture) signFencing(t *testing.T, body proto.Message) *providerv1.SignedBlob {
	t.Helper()
	blob, err := answer.SignAs(f.pki.HostKey, f.cert, f.pki.Record, body)
	require.NoError(t, err)
	return blob
}

// activationAnswer is an activation answer of the host of f echoing cursor.
func (f *answerFixture) activationAnswer(cursor []byte) *providerv1.AuthorityAnswer {
	return &providerv1.AuthorityAnswer{
		Context: f.ctx(), GrantKind: int32(providerv1.GrantKind_GRANT_KIND_ACTIVATE), GrantDigest: bytes.Repeat([]byte{7}, 32),
		Outcome: providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_APPLIED,
		Hw:      &providerv1.FencingEpoch{Counter: 12, Holder: bytes.Repeat([]byte{4}, 16)}, MinGeneration: 1,
		Inherited: []*providerv1.InheritedOperation{{OpId: bytes.Repeat([]byte{1}, 16), Kind: int32(providerv1.OperationKind_OPERATION_KIND_CREATE),
			Attempt: 1, VmUid: "vm-1", BindingId: bytes.Repeat([]byte{2}, 16),
			State: providerv1.OperationRecordState_OPERATION_RECORD_STATE_EXECUTING}},
		AfterOpIdEcho: cursor,
	}
}

// TestFencingAnswer_ManagerVerifies: the manager verifies the fencing fields
// of a host in fencing mode against the rules the agent signs under, and
// refuses an answer whose certificate mode is not the mode the manager holds
// for the host (both ways), a fencing version echo other than the request's,
// and an activation answer that echoes another cursor.
func TestFencingAnswer_ManagerVerifies(t *testing.T) {
	f := fencingFixture(t)
	exp := func(bodyType string) hostidentity.AnswerExpectation {
		e := f.exp(bodyType)
		e.FencingMode = true
		return e
	}

	// An activation answer verifies, cursor included.
	cursor := bytes.Repeat([]byte{9}, 16)
	e := exp(hostidentity.BodyTypeAuthorityAnswer)
	e.GrantKind, e.GrantDigest, e.AfterOpID = providerv1.GrantKind_GRANT_KIND_ACTIVATE, bytes.Repeat([]byte{7}, 32), cursor
	blob := f.signFencing(t, f.activationAnswer(cursor))
	got, err := hostidentity.VerifyAnswer(blob, e)
	require.NoError(t, err)
	require.Equal(t, uint64(12), got.Authority.GetHw().GetCounter())
	require.Equal(t, hostidentity.ModeFencing, got.Record.Mode)

	// Another cursor echoed: refused (guard answer-cursor-echo).
	e.AfterOpID = nil
	_, err = hostidentity.VerifyAnswer(blob, e)
	require.ErrorIs(t, err, hostidentity.ErrAnswer)

	// The manager holds the host in identity mode: a fencing certificate is
	// refused (guard answer-fencing-mode).
	e.AfterOpID, e.FencingMode = cursor, false
	_, err = hostidentity.VerifyAnswer(blob, e)
	require.ErrorIs(t, err, hostidentity.ErrAnswer)

	// A host answer: the fencing state comes exactly with the echo of the
	// requested version (guard answer-fencing-echo).
	v := opstore.HostView{
		Enrolment: &opstore.ActiveEnrolment{ProviderUID: trusttest.ProviderUID, HostID: trusttest.HostName, StartEpoch: 1,
			ID: f.pki.Record.EnrolmentID, InstallID: f.pki.Record.InstallID},
		Position: journal.Position{Seq: 7},
		Fencing:  &opstore.FencingState{HW: opstore.Epoch{Counter: 9, Holder: make([]byte, 16)}, MinGeneration: 1},
	}
	v.Position.StoreID[0], v.Position.Head[0] = 1, 2
	ha, err := answer.HostAnswer(answer.Host{Nonce: f.nonce, View: v, HostID: trusttest.HostName, Record: f.pki.Record,
		State: providerv1.AgentState_AGENT_STATE_READY, AgentVersion: "test", JournalSchemaVersion: 4,
		ClockFloor: time.Unix(1700000000, 0), Now: time.Now(), FencingRequested: 1})
	require.NoError(t, err)
	hb := f.signFencing(t, ha)
	eh := exp(hostidentity.BodyTypeHostAnswer)
	eh.FencingVersion = 1
	_, err = hostidentity.VerifyAnswer(hb, eh)
	require.NoError(t, err)
	eh.FencingVersion = 0
	_, err = hostidentity.VerifyAnswer(hb, eh)
	require.ErrorIs(t, err, hostidentity.ErrAnswer, "an echo the request did not ask for")
}

// TestFencingAnswer_IdentityCertificateRefusedInFencingMode: a host the
// manager holds in fencing mode that answers with an identity-mode
// certificate is refused, even with no fencing field in the answer.
func TestFencingAnswer_IdentityCertificateRefusedInFencingMode(t *testing.T) {
	f := newAnswerFixture(t)
	e := f.exp(hostidentity.BodyTypeOperationAnswer)
	blob := f.sign(t, f.opAnswer())
	_, err := hostidentity.VerifyAnswer(blob, e)
	require.NoError(t, err)
	e.FencingMode = true
	e.Now = time.Now()
	_, err = hostidentity.VerifyAnswer(blob, e)
	require.ErrorIs(t, err, hostidentity.ErrAnswer)
}

// TestFencingAnswer_StateComesWithEcho: a host answer of a host in fencing
// mode that echoes a fencing version must carry its fencing state (guard
// answer-fencing-state-presence).
func TestFencingAnswer_StateComesWithEcho(t *testing.T) {
	f := fencingFixture(t)
	v := opstore.HostView{
		Enrolment: &opstore.ActiveEnrolment{ProviderUID: trusttest.ProviderUID, HostID: trusttest.HostName, StartEpoch: 1,
			ID: f.pki.Record.EnrolmentID, InstallID: f.pki.Record.InstallID},
		Position: journal.Position{Seq: 7},
	}
	v.Position.StoreID[0], v.Position.Head[0] = 1, 2
	ha, err := answer.HostAnswer(answer.Host{Nonce: f.nonce, View: v, HostID: trusttest.HostName, Record: f.pki.Record,
		State: providerv1.AgentState_AGENT_STATE_READY, AgentVersion: "test", JournalSchemaVersion: 4,
		ClockFloor: time.Unix(1700000000, 0), Now: time.Now(), FencingRequested: 1})
	require.NoError(t, err)
	ha.Fencing = nil
	ha.Context.FencingVersionEcho = 1
	raw, err := proto.MarshalOptions{Deterministic: true}.Marshal(ha)
	require.NoError(t, err)
	blob := signRaw(t, f.pki.HostKey, f.cert, hostidentity.BodyTypeHostAnswer, raw)
	e := f.exp(hostidentity.BodyTypeHostAnswer)
	e.FencingMode, e.FencingVersion = true, 1
	_, err = hostidentity.VerifyAnswer(blob, e)
	require.ErrorIs(t, err, hostidentity.ErrAnswer)
}
