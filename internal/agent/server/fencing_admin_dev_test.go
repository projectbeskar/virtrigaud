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

package server_test

import (
	"context"
	"crypto/sha256"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/projectbeskar/virtrigaud/internal/agent/answer"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	"github.com/projectbeskar/virtrigaud/internal/agent/trust/trusttest"
	"github.com/projectbeskar/virtrigaud/internal/operation"
	"github.com/projectbeskar/virtrigaud/internal/operation/grantverify"
	"github.com/projectbeskar/virtrigaud/internal/operation/signtest"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// Administrative grants at the agent's server (development builds): an
// approved quarantine and an approved jump approval, delivered by
// HostAuthority Admin to a host in fencing mode.

// jumpApprovalRecord is the host action record of a jump approval of the
// environment's host to counter, for request uid.
func jumpApprovalRecord(e *authEnv, s *signtest.Signer, uid string, store []byte, counter uint64) *providerv1.EALRecord {
	return &providerv1.EALRecord{RecordVersion: operation.AuthorityRecordVersion, InstallId: e.pki.Record.InstallID,
		ProviderUid: e.pki.Record.ProviderUID, Incarnation: 1, Seq: 5, PrevDigest: make([]byte, 32),
		Kind: providerv1.EALRecordKind_EAL_RECORD_KIND_HOST_ACTION, AuthorityGeneration: s.AuthorityGeneration(),
		TermNonce: nonce(0x44), HostId: trusttest.HostName, EnrolmentId: e.pki.Record.EnrolmentID, RequestUid: uid,
		SpecDigest: make([]byte, 32),
		Payload: &providerv1.EALRecord_HostAction{HostAction: &providerv1.HostAction{Action: grantverify.AdminActionJumpApproval,
			StoreId: store, TargetCounter: counter}}}
}

// adminV3 sends an administrative grant of action for request uid at epoch,
// signed by s, naming store and carrying record (its digest named by the
// grant); edit adjusts the body first.
func (e *authEnv) adminV3(t *testing.T, s *signtest.Signer, action, uid string, epoch *providerv1.Epoch, store []byte,
	record *providerv1.SignedBlob, edit func(*providerv1.GrantBody)) *providerv1.AuthorityAnswer {
	t.Helper()
	b := commonV3(e, providerv1.GrantKind_GRANT_KIND_ADMIN, epoch)
	b.AuthorityGeneration = s.AuthorityGeneration()
	b.TargetNamespace, b.RequestUid, b.Action, b.SpecDigest = "tenant-a", uid, action, make([]byte, 32)
	b.SingleUseNonce, b.Precondition, b.EalSeq = nonce(0x24), &providerv1.GrantPrecondition{StoreId: store}, 5
	if record != nil {
		d := sha256.Sum256(record.GetBody())
		b.CeremonyRecordDigest = d[:]
	}
	if edit != nil {
		edit(b)
	}
	raw, err := proto.MarshalOptions{Deterministic: true}.Marshal(b)
	require.NoError(t, err)
	sig, err := s.Sign(context.Background(), raw, b.GetNotAfter().AsTime())
	require.NoError(t, err)
	resp, err := e.ha.Admin(ctx(t), &providerv1.AdminRequest{TargetHostId: trusttest.HostName, AnswerNonce: nonce(0x37),
		Grant: &providerv1.OperationGrant{Body: raw, Signature: sig.Signature, SignerCertChain: sig.Chain}, AuthorityRecord: record})
	require.NoError(t, err)
	a := &providerv1.AuthorityAnswer{}
	verifyBlob(t, e.opsEnv, resp.GetHostAnswer(), answer.BodyTypeAuthorityAnswer, a)
	assert.Equal(t, int32(providerv1.GrantKind_GRANT_KIND_ADMIN), a.GetGrantKind())
	e.syncView()
	return a
}

// TestFencingServer_AdminJumpApproval: an activation beyond the jump bound is
// refused until an approved jump approval for exactly its epoch arrives; a
// repeated approval is already applied; a mismatched record or another store
// is refused; the approved activation then goes through.
func TestFencingServer_AdminJumpApproval(t *testing.T) {
	e := newFencingEnv(t)
	_, c := e.attestV3(t, pAttest, termEpoch(), 1, nil)
	s := ceremonySigner(t, e, e.grants.AuthorityGeneration())
	l := e.store.Position()
	store := l.StoreID[:]
	far := &providerv1.Epoch{Counter: serverFloor + opstore.ActivationJumpBound + 10, Holder: nonce(2)}
	refused := providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_REFUSED
	wantOutcome(t, e.activateV3(t, c, far, 2, nil), refused, opstore.ReasonJumpTooLarge)

	rec := sealRecord(t, s, jumpApprovalRecord(e, s, "req-jump", store, far.GetCounter()))
	// The record names another target counter than the grant's epoch.
	other := sealRecord(t, s, jumpApprovalRecord(e, s, "req-jump", store, far.GetCounter()+1))
	wantOutcome(t, e.adminV3(t, s, grantverify.AdminActionJumpApproval, "req-jump", far, store, other, nil), refused,
		answer.ReasonGrantInvalid)
	// Another store.
	otherStore := nonce(0x99)
	os := sealRecord(t, s, jumpApprovalRecord(e, s, "req-jump", otherStore, far.GetCounter()))
	wantOutcome(t, e.adminV3(t, s, grantverify.AdminActionJumpApproval, "req-jump", far, otherStore, os, nil), refused,
		opstore.ReasonPreconditionFailed)

	a := e.adminV3(t, s, grantverify.AdminActionJumpApproval, "req-jump", far, store, rec, nil)
	wantOutcome(t, a, providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_APPLIED, "")
	wantOutcome(t, e.adminV3(t, s, grantverify.AdminActionJumpApproval, "req-jump", far, store, rec, nil),
		providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_ALREADY_APPLIED, "")
	st, ok, err := e.store.Fencing(t.Context())
	require.NoError(t, err)
	require.True(t, ok)
	require.NotNil(t, st.JumpApproval)
	assert.Equal(t, far.GetCounter(), st.JumpApproval.Counter)

	wantOutcome(t, e.activateV3(t, c, far, 2, nil), providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_APPLIED, "")
	st, _, err = e.store.Fencing(t.Context())
	require.NoError(t, err)
	assert.Nil(t, st.JumpApproval, "the approval is used once")
}

// TestFencingServer_AdminQuarantine: an approved quarantine naming the
// host's store quarantines it durably; the answer is QUARANTINED, and every
// later grant meets a quarantined store.
func TestFencingServer_AdminQuarantine(t *testing.T) {
	e := newFencingEnv(t)
	e.attestV3(t, pAttest, termEpoch(), 1, nil)
	s := ceremonySigner(t, e, e.grants.AuthorityGeneration())
	l := e.store.Position()
	epoch := &providerv1.Epoch{Counter: serverFloor + 1, Holder: nonce(3)}
	// A quarantine carrying a record is refused by the verifier.
	rec := sealRecord(t, s, jumpApprovalRecord(e, s, "req-q", l.StoreID[:], epoch.GetCounter()))
	wantOutcome(t, e.adminV3(t, s, grantverify.AdminActionQuarantine, "req-q", epoch, l.StoreID[:], rec, nil),
		providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_REFUSED, answer.ReasonGrantInvalid)
	// A stale epoch is refused.
	wantOutcome(t, e.adminV3(t, s, grantverify.AdminActionQuarantine, "req-q", &providerv1.Epoch{Counter: serverFloor - 1,
		Holder: nonce(3)}, l.StoreID[:], nil, nil), providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_REFUSED, opstore.ReasonStaleEpoch)
	st, _ := e.store.Journal().State()
	require.NotEqual(t, journal.StateLost, st)

	a := e.adminV3(t, s, grantverify.AdminActionQuarantine, "req-q", epoch, l.StoreID[:], nil, nil)
	wantOutcome(t, a, providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_QUARANTINED, "")
	st, why := e.store.Journal().State()
	assert.Equal(t, journal.StateLost, st)
	assert.Equal(t, journal.LostAdminQuarantine, why)
	wantOutcome(t, e.adminV3(t, s, grantverify.AdminActionQuarantine, "req-q2", epoch, l.StoreID[:], nil, nil),
		providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_QUARANTINED, "")
}
