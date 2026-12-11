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
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	"github.com/projectbeskar/virtrigaud/internal/agent/trust/trusttest"
	"github.com/projectbeskar/virtrigaud/internal/operation"
	"github.com/projectbeskar/virtrigaud/internal/operation/signtest"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// A host in fencing mode attested across a restore ceremony: the attestation
// at the new generation carries the ceremony record, which the agent
// verifies with the grant and judges against its fencing state.

// ceremonyGeneration is the generation the ceremony tests move to: a margin
// restore (above the ordinary generation jump).
const ceremonyGeneration = 1 + 256 + 1

// ceremonySigner is a signer of generation g under the environment's grant
// anchor whose issuer carries the authority log role.
func ceremonySigner(t *testing.T, e *authEnv, g uint64) *signtest.Signer {
	t.Helper()
	s, err := signtest.New(e.pki.GrantCA.Cert, e.pki.GrantCA.Key, e.pki.Record.InstallID, signtest.Options{Generation: g,
		IssuerRoles: true})
	require.NoError(t, err)
	return s
}

// sealRecord signs m with s as the custody signs a record of its generation.
func sealRecord(t *testing.T, s *signtest.Signer, m *providerv1.EALRecord) *providerv1.SignedBlob {
	t.Helper()
	body, err := proto.MarshalOptions{Deterministic: true}.Marshal(m)
	require.NoError(t, err)
	in, err := operation.AuthorityRecordSignatureInput(body)
	require.NoError(t, err)
	sig, issuer, err := s.SignAuthorityRecord(context.Background(), in)
	require.NoError(t, err)
	return &providerv1.SignedBlob{Body: body, Signature: sig, SignerCertificate: issuer, BodyType: operation.BodyTypeEALRecord}
}

// restoreRecordFor is the restore record of the environment's Provider
// opening incarnation g, chained to the old head (1, oldSeq), unverified.
func restoreRecordFor(e *authEnv, g, oldSeq uint64) *providerv1.EALRecord {
	return &providerv1.EALRecord{RecordVersion: operation.AuthorityRecordVersion, InstallId: e.pki.Record.InstallID,
		ProviderUid: e.pki.Record.ProviderUID, Incarnation: g, Seq: 1, PrevDigest: make([]byte, 32),
		Kind: providerv1.EALRecordKind_EAL_RECORD_KIND_CEREMONY, AuthorityGeneration: g, TermNonce: nonce(0x44),
		RequestUid: "req-restore", SpecDigest: make([]byte, 32),
		Payload: &providerv1.EALRecord_AuthorityRestore{AuthorityRestore: &providerv1.AuthorityRestore{
			Action: "authority_restore", CounterFloor: g << 40, OldHead: &providerv1.EALPosition{Generation: 1, Seq: oldSeq},
			OldHeadGeneration: 1,
			IssuerCertDigest:  make([]byte, 32)}}}
}

// ceremonyAttest re-attests the host with a version 3 attestation at
// generation g (signed by s) and epoch, carrying record, its grant naming
// digest (nil: the record's own digest); edit adjusts the body first.
func (e *authEnv) ceremonyAttest(t *testing.T, s *signtest.Signer, epoch *providerv1.Epoch, record *providerv1.SignedBlob,
	digest []byte, edit func(*providerv1.GrantBody)) *providerv1.AuthorityAnswer {
	t.Helper()
	c := e.challenge(t, pReattest).GetChallengeNonce()
	l := e.store.Position()
	b := commonV3(e, providerv1.GrantKind_GRANT_KIND_ATTEST, epoch)
	b.AuthorityGeneration = s.AuthorityGeneration()
	b.SingleUseNonce = c
	b.Ledger = &providerv1.LedgerPosition{StoreId: l.StoreID[:], Seq: l.Seq, Head: l.Head[:]}
	b.EalSeq, b.IssuedFloor, b.LedgerHwAcked = 2, epoch.GetCounter(), floorEpoch()
	if record != nil {
		if digest == nil {
			d := sha256.Sum256(record.GetBody())
			digest = d[:]
		}
		b.CeremonyRecordDigest = digest
	}
	if edit != nil {
		edit(b)
	}
	raw, err := proto.MarshalOptions{Deterministic: true}.Marshal(b)
	require.NoError(t, err)
	sig, err := s.Sign(context.Background(), raw, b.GetNotAfter().AsTime())
	require.NoError(t, err)
	resp, err := e.ha.Attest(ctx(t), &providerv1.AttestRequest{TargetHostId: trusttest.HostName, AnswerNonce: nonce(0x36),
		Grant: &providerv1.OperationGrant{Body: raw, Signature: sig.Signature, SignerCertChain: sig.Chain}, AuthorityRecord: record})
	require.NoError(t, err)
	a := &providerv1.AuthorityAnswer{}
	verifyBlob(t, e.opsEnv, resp.GetHostAnswer(), answer.BodyTypeAuthorityAnswer, a)
	e.syncView()
	return a
}

// TestFencingServer_CeremonyAttest: a margin restore moves the host to the
// new generation and epoch only with the restore record of its own Provider,
// named by the grant; every refusal leaves the host where it was.
func TestFencingServer_CeremonyAttest(t *testing.T) {
	e := newFencingEnv(t)
	_, _ = e.attestV3(t, pAttest, termEpoch(), 1, nil)
	g := uint64(ceremonyGeneration)
	s := ceremonySigner(t, e, g)
	epoch := &providerv1.Epoch{Counter: g<<40 + 1, Holder: nonce(0x5e)}
	rec := sealRecord(t, s, restoreRecordFor(e, g, 1))
	refused := providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_REFUSED

	// Without the record: the generation jump is too large.
	wantOutcome(t, e.ceremonyAttest(t, s, epoch, nil, nil, nil), refused, opstore.ReasonJumpTooLarge)
	// A record whose digest the grant does not name.
	wantOutcome(t, e.ceremonyAttest(t, s, epoch, rec, make([]byte, 32), nil), refused, answer.ReasonGrantInvalid)
	// Another Provider's record.
	other := restoreRecordFor(e, g, 1)
	other.ProviderUid = "another-provider"
	wantOutcome(t, e.ceremonyAttest(t, s, epoch, sealRecord(t, s, other), nil, nil), refused, answer.ReasonGrantInvalid)
	// A record of another generation than the grant's.
	g2 := ceremonySigner(t, e, g-1)
	wantOutcome(t, e.ceremonyAttest(t, s, epoch, sealRecord(t, g2, restoreRecordFor(e, g-1, 1)), nil, nil), refused,
		answer.ReasonGrantInvalid)
	// An old head below the host's position (1, 1) is fine; above the
	// ordinary epoch bound past the record's floor is not.
	wantOutcome(t, e.ceremonyAttest(t, s, &providerv1.Epoch{Counter: g<<40 + opstore.ActivationJumpBound + 1, Holder: nonce(0x5e)}, rec,
		nil, nil), refused, opstore.ReasonJumpTooLarge)
	st, ok, err := e.store.Fencing(t.Context())
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, uint64(1), st.MinGeneration, "no refusal moved the host")
	require.Equal(t, uint64(serverFloor), st.HW.Counter)

	a := e.ceremonyAttest(t, s, epoch, rec, nil, nil)
	wantOutcome(t, a, providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_APPLIED, answer.ReasonSessionReplaced)
	assert.Equal(t, g, a.GetMinGeneration())
	assert.Equal(t, epoch.GetCounter(), a.GetHw().GetCounter())
	st, _, err = e.store.Fencing(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, st.ConsumedRequests, "the record's request is journalled")
	// The same record again (a retried attestation) applies nothing new.
	a = e.ceremonyAttest(t, s, epoch, rec, nil, nil)
	wantOutcome(t, a, providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_APPLIED, answer.ReasonSessionReplaced)
	assert.Equal(t, g, a.GetMinGeneration())
	// Another record of the same request: a replay.
	again := restoreRecordFor(e, g, 1)
	again.TermNonce = nonce(0x45)
	wantOutcome(t, e.ceremonyAttest(t, s, epoch, sealRecord(t, s, again), nil, nil), refused, opstore.ReasonRequestConsumed)
}
