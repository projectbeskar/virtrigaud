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
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/projectbeskar/virtrigaud/internal/agent/answer"
	"github.com/projectbeskar/virtrigaud/internal/agent/attest"
	"github.com/projectbeskar/virtrigaud/internal/agent/clockfloor"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	"github.com/projectbeskar/virtrigaud/internal/agent/server"
	"github.com/projectbeskar/virtrigaud/internal/agent/trust/trusttest"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
	"github.com/projectbeskar/virtrigaud/internal/operation/grantverify"
	"github.com/projectbeskar/virtrigaud/internal/operation/signtest"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// Host-scoped fencing at the agent's server (development builds): a host
// whose certificate carries a fencing-mode enrolment record.

const serverFloor = 50

// newFencingEnv is an attestation environment whose host is enrolled in
// fencing mode at fencing floor serverFloor, with a clock floor under the
// corroborated rules on the challenge clock.
func newFencingEnv(t *testing.T, mods ...withOptions) *authEnv {
	t.Helper()
	return newFencingEnvFloor(t, &clockfloor.MemStore{}, mods...)
}

// newFencingEnvFloor is newFencingEnv with the clock floor kept in fs.
func newFencingEnvFloor(t *testing.T, fs clockfloor.Store, mods ...withOptions) *authEnv {
	t.Helper()
	p := trusttest.NewWithRecord(t, func(r *hostidentity.Record) { r.Mode, r.FenceFloor = hostidentity.ModeFencing, serverFloor })
	off := &atomic.Int64{}
	var floor *clockfloor.Floor
	withFloor := func(o *server.Options) {
		var err error
		floor, err = clockfloor.Open(context.Background(), clockfloor.Config{Store: fs, FirstUse: true,
			Corroborated: true, Raw: rawOf{o.ChallengeClock}, BootID: fixedBoot{}, TimeNS: noTimeNS{},
			Wall: grantverify.ClockFunc(func() time.Time { return time.Now().Add(time.Duration(off.Load())) })})
		require.NoError(t, err)
		o.Clock = floor
	}
	e := newAuthEnvPKI(t, p, func(o *opstore.Options) { o.Fencing = true }, append([]withOptions{withFloor}, mods...)...)
	e.floor, e.wallOff = floor, off
	return e
}

// rawOf reads the raw clock from a challenge clock.
type rawOf struct{ c attest.Clock }

func (r rawOf) RawTime() (time.Duration, error) { return r.c.Now(), nil }

// fixedBoot is a boot_id that never changes.
type fixedBoot struct{}

func (fixedBoot) BootID() (string, error) { return "boot-test", nil }

// noTimeNS accepts the process's time namespace.
type noTimeNS struct{}

func (noTimeNS) CheckTimeNamespace() error { return nil }

// termEpoch is the epoch of the manager term that drew the record: the
// fencing floor with a term's holder.
func termEpoch() *providerv1.Epoch {
	return &providerv1.Epoch{Counter: serverFloor, Holder: nonce(0x0e)}
}

// floorEpoch is the epoch a fencing-mode enrolment starts at (all-zero
// holder): acknowledged in ledger_hw_acked, never a grant's epoch.
func floorEpoch() *providerv1.Epoch {
	return &providerv1.Epoch{Counter: serverFloor, Holder: make([]byte, 16)}
}

// signV3 signs body b with the environment's grant signer.
func signV3(t *testing.T, e *authEnv, b *providerv1.GrantBody) *providerv1.OperationGrant {
	t.Helper()
	raw, err := proto.MarshalOptions{Deterministic: true}.Marshal(b)
	require.NoError(t, err)
	sig, err := e.grants.Sign(context.Background(), raw, b.GetNotAfter().AsTime())
	require.NoError(t, err)
	return &providerv1.OperationGrant{Body: raw, Signature: sig.Signature, SignerCertChain: sig.Chain}
}

// commonV3 is the common part (1 to 8, 30, 31) of a version 3 grant of kind
// for the environment's host at epoch.
func commonV3(e *authEnv, kind providerv1.GrantKind, epoch *providerv1.Epoch) *providerv1.GrantBody {
	now := time.Now()
	return &providerv1.GrantBody{GrantVersion: grantverify.FencingGrantVersion, GrantKind: kind, InstallId: e.grants.InstallID(),
		ProviderUid: e.pki.Record.ProviderUID, HostId: trusttest.HostName, EnrolmentId: e.pki.Record.EnrolmentID,
		AuthorityGeneration: e.grants.AuthorityGeneration(), Epoch: epoch,
		IssuedAt: timestamppb.New(now), NotAfter: timestamppb.New(now.Add(10 * time.Minute))}
}

// attestV3 attests the host at its position with a version 3 attestation
// grant at epoch, issued floor and acknowledged epoch, after a challenge of
// purpose; it returns the answer and the session (the challenge nonce).
func (e *authEnv) attestV3(t *testing.T, purpose providerv1.ChallengePurpose, epoch *providerv1.Epoch, seq uint64,
	edit func(*providerv1.GrantBody)) (*providerv1.AuthorityAnswer, []byte) {
	t.Helper()
	c := e.challenge(t, purpose).GetChallengeNonce()
	require.Len(t, c, 16)
	l := e.store.Position()
	b := commonV3(e, providerv1.GrantKind_GRANT_KIND_ATTEST, epoch)
	b.SingleUseNonce = c
	b.Ledger = &providerv1.LedgerPosition{StoreId: l.StoreID[:], Seq: l.Seq, Head: l.Head[:]}
	b.EalSeq, b.IssuedFloor, b.LedgerHwAcked = seq, serverFloor, floorEpoch()
	if edit != nil {
		edit(b)
	}
	a := e.attest(t, signV3(t, e, b))
	e.syncView()
	return a, c
}

// activateV3 sends an activation at epoch in session c with log position
// seq and cursor after.
func (e *authEnv) activateV3(t *testing.T, c []byte, epoch *providerv1.Epoch, seq uint64, after []byte) *providerv1.AuthorityAnswer {
	t.Helper()
	b := commonV3(e, providerv1.GrantKind_GRANT_KIND_ACTIVATE, epoch)
	b.EalSeq, b.AttestationId = seq, c
	resp, err := e.ha.Activate(ctx(t), &providerv1.ActivateRequest{TargetHostId: trusttest.HostName, AnswerNonce: nonce(0x33),
		Grant: signV3(t, e, b), AfterOpId: after})
	require.NoError(t, err)
	a := &providerv1.AuthorityAnswer{}
	verifyBlob(t, e.opsEnv, resp.GetHostAnswer(), answer.BodyTypeAuthorityAnswer, a)
	assert.Equal(t, after, a.GetAfterOpIdEcho())
	e.syncView()
	return a
}

// sendV3 sends o under a version 3 operation grant at epoch in session c.
func (e *authEnv) sendV3(t *testing.T, o *op, epoch *providerv1.Epoch, c []byte) error {
	t.Helper()
	g := e.grant(o, time.Now(), 0)
	b := &providerv1.GrantBody{}
	require.NoError(t, proto.Unmarshal(g.GetBody(), b))
	b.GrantVersion, b.Epoch, b.AttestationId = grantverify.FencingGrantVersion, epoch, c
	_, err := e.sendEnvelope(o.method, &providerv1.OperationEnvelope{Request: o.request, Grant: signV3(t, e, b)}, nil)
	return err
}

func TestFencingServer_StateInAnswers(t *testing.T) {
	e := newFencingEnv(t)
	resp, err := e.ha.Challenge(ctx(t), &providerv1.ChallengeRequest{TargetHostId: trusttest.HostName, AnswerNonce: nonce(0x41),
		Purpose: pAttest, FencingVersion: 1})
	require.NoError(t, err)
	ch := &providerv1.ChallengeAnswer{}
	verifyBlob(t, e.opsEnv, resp.GetHostAnswer(), answer.BodyTypeChallengeAnswer, ch)
	require.NotNil(t, ch.GetFencing())
	assert.Equal(t, uint32(1), ch.GetContext().GetFencingVersionEcho())
	assert.Equal(t, uint64(serverFloor), ch.GetFencing().GetHw().GetCounter())
	assert.Equal(t, make([]byte, 16), ch.GetFencing().GetHw().GetHolder())
	assert.Nil(t, ch.GetFencing().GetEalPosition())
	assert.Nil(t, e.challenge(t, pAttest).GetFencing(), "no state to a challenge that asked for none")

	pc := e.client()
	for _, v := range []uint32{0, 1, 7} {
		info, err := pc.GetHostInfo(ctx(t), &providerv1.GetHostInfoRequest{AnswerNonce: nonce(7), FencingVersion: v})
		require.NoError(t, err)
		a := verifyAnswer(t, e.env, info.GetHostAnswer())
		assert.Equal(t, providerv1.AgentMode_AGENT_MODE_FENCING, a.GetMode())
		assert.Equal(t, []uint32{grantverify.FencingGrantVersion}, a.GetGrantVersions())
		assert.Equal(t, v, a.GetContext().GetFencingVersionEcho())
		if v == 0 {
			assert.Nil(t, a.GetFencing(), "no state to a request that asked for none")
			continue
		}
		require.NotNil(t, a.GetFencing(), "fencing_version %d", v)
		assert.Equal(t, v, a.GetFencing().GetRequestedVersion())
		assert.Equal(t, answer.FencingStateVersion, a.GetFencing().GetVersion())
	}
}

func TestFencingServer_AttestActivateOperate(t *testing.T) {
	e := newFencingEnv(t)
	// An attestation at version 2 is refused: a host in fencing mode
	// verifies version 3 only.
	c2 := e.challenge(t, pAttest).GetChallengeNonce()
	wantOutcome(t, e.attest(t, e.attestGrant(t, c2, e.store.Position(), nil)), providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_REFUSED,
		answer.ReasonGrantInvalid)

	a, c := e.attestV3(t, pAttest, termEpoch(), 1, nil)
	wantOutcome(t, a, providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_APPLIED, "")
	assert.Equal(t, uint64(serverFloor), a.GetHw().GetCounter())
	assert.Equal(t, uint64(1), a.GetEalPosition().GetSeq())
	require.NotEmpty(t, a.GetEalGrant(), "the grant that set the position is reported")

	// An operation at version 2, or at another epoch, or into another
	// session, is refused; under the activated epoch in the session it is
	// accepted (and parked by the ledger gate).
	o := e.newOp(kCreate, "vm-1", randID(), 1, createReq("vm-1", nil))
	_, err := e.send(o)
	assert.Equal(t, grantverify.ReasonGrantMismatch, reasonOf(err), "version 2: %v", err)
	err = e.sendV3(t, o, &providerv1.Epoch{Counter: serverFloor + 1, Holder: nonce(9)}, c)
	assert.Equal(t, opstore.ReasonEpochNotActivated, reasonOf(err), "%v", err)
	err = e.sendV3(t, o, termEpoch(), nonce(0x77))
	assert.Equal(t, grantverify.ReasonGrantMismatch, reasonOf(err), "%v", err)
	assert.Contains(t, err.Error(), "attestation session")
	require.NoError(t, e.sendV3(t, o, termEpoch(), c))

	// An activation raises the epoch and lists the operation it has not
	// adopted; a stale one is refused; another session too.
	e2 := &providerv1.Epoch{Counter: serverFloor + 9, Holder: nonce(2)}
	act := e.activateV3(t, c, e2, 2, nil)
	wantOutcome(t, act, providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_APPLIED, "")
	assert.True(t, proto.Equal(&providerv1.FencingEpoch{Counter: e2.GetCounter(), Holder: e2.GetHolder()}, act.GetHw()))
	require.NotEmpty(t, act.GetHwGrant())
	require.Len(t, act.GetInherited(), 1)
	assert.Equal(t, o.id.OpID, act.GetInherited()[0].GetOpId())
	assert.Equal(t, int32(kCreate), act.GetInherited()[0].GetKind())
	assert.False(t, act.GetInheritedTruncated())
	assert.Empty(t, e.activateV3(t, c, e2, 2, o.id.OpID).GetInherited(), "the next page")
	wantOutcome(t, e.activateV3(t, c, e2, 2, nil), providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_ALREADY_APPLIED, "")
	wantOutcome(t, e.activateV3(t, c, &providerv1.Epoch{Counter: serverFloor, Holder: nonce(0x01)}, 3, nil), providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_REFUSED, opstore.ReasonStaleEpoch)
	wantOutcome(t, e.activateV3(t, c, e2, 1, nil), providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_REFUSED, opstore.ReasonEALBehind)
	wantOutcome(t, e.activateV3(t, nonce(0x55), e2, 3, nil), providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_REFUSED,
		answer.ReasonStaleAttestation)

	// The old epoch is now stale for the operation; the new one adopts it.
	err = e.sendV3(t, o, termEpoch(), c)
	assert.Equal(t, opstore.ReasonStaleEpoch, reasonOf(err), "%v", err)
	require.NoError(t, e.sendV3(t, o, e2, c))
	res, err := e.store.Activate(t.Context(), opstore.ActivateRequest{Session: c, Grant: opstore.AuthorityGrant{EnrolmentID: e.pki.Record.EnrolmentID,
		Epoch: opstore.Epoch{Counter: e2.GetCounter(), Holder: e2.GetHolder()}, Generation: 1, EALSeq: 2, Grant: []byte("x")}})
	require.NoError(t, err)
	assert.Empty(t, res.Inherited, "the re-delivery adopted the operation")

	// A ledger mark under a stale epoch is refused.
	l := e.store.Position()
	mb := commonV3(e, providerv1.GrantKind_GRANT_KIND_LEDGER_MARK, termEpoch())
	mb.Ledger, mb.AttestationId = &providerv1.LedgerPosition{StoreId: l.StoreID[:], Seq: l.Seq, Head: l.Head[:]}, c
	mresp, err := e.ha.LedgerMark(ctx(t), &providerv1.LedgerMarkRequest{TargetHostId: trusttest.HostName, AnswerNonce: nonce(0x34),
		Grant: signV3(t, e, mb)})
	require.NoError(t, err)
	ma := &providerv1.AuthorityAnswer{}
	verifyBlob(t, e.opsEnv, mresp.GetHostAnswer(), answer.BodyTypeAuthorityAnswer, ma)
	wantOutcome(t, ma, providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_REFUSED, opstore.ReasonStaleEpoch)
}

func TestFencingServer_AttestAuthorityHalf(t *testing.T) {
	e := newFencingEnv(t)
	_, c := e.attestV3(t, pAttest, termEpoch(), 1, nil)
	// A re-attestation below the issued floor is refused; one at a higher
	// epoch activates it.
	a, _ := e.attestV3(t, pReattest, &providerv1.Epoch{Counter: serverFloor + 2, Holder: nonce(3)}, 2,
		func(b *providerv1.GrantBody) { b.IssuedFloor = serverFloor + 3 })
	wantOutcome(t, a, providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_REFUSED, opstore.ReasonStaleIssued)
	a, c2 := e.attestV3(t, pReattest, &providerv1.Epoch{Counter: serverFloor + 2, Holder: nonce(3)}, 2, nil)
	wantOutcome(t, a, providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_APPLIED, answer.ReasonSessionReplaced)
	assert.Equal(t, uint64(serverFloor+2), a.GetHw().GetCounter())
	assert.NotEqual(t, c, c2)
	// An acknowledged epoch above the host's quarantines it.
	a, _ = e.attestV3(t, pReattest, &providerv1.Epoch{Counter: serverFloor + 4, Holder: nonce(4)}, 3,
		func(b *providerv1.GrantBody) {
			b.LedgerHwAcked = &providerv1.Epoch{Counter: serverFloor + 4, Holder: nonce(4)}
		})
	wantOutcome(t, a, providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_QUARANTINED, opstore.ReasonHWRegressed)
	st, why := e.store.Journal().State()
	assert.Equal(t, journal.StateLost, st)
	assert.Equal(t, journal.LostHWRegressed, why)
}

// TestFencingServer_IdentityHostRefusesFencing: a host in identity mode
// still refuses activation (Unimplemented) and grant version 3, in a
// development build too.
func TestFencingServer_IdentityHostRefusesFencing(t *testing.T) {
	e := newAuthEnv(t)
	_, err := e.ha.Activate(ctx(t), &providerv1.ActivateRequest{TargetHostId: trusttest.HostName, AnswerNonce: nonce(1)})
	assert.Equal(t, codes.Unimplemented, status.Code(err))
	c := e.challenge(t, pAttest).GetChallengeNonce()
	l := e.store.Position()
	b := commonV3(e, providerv1.GrantKind_GRANT_KIND_ATTEST, termEpoch())
	b.SingleUseNonce, b.Ledger = c, &providerv1.LedgerPosition{StoreId: l.StoreID[:], Seq: l.Seq, Head: l.Head[:]}
	b.EalSeq, b.IssuedFloor, b.LedgerHwAcked = 1, 1, floorEpoch()
	wantOutcome(t, e.attest(t, signV3(t, e, b)), providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_REFUSED, answer.ReasonGrantInvalid)
	assert.Equal(t, hostidentity.ModeIdentity, e.pki.Record.Mode)
}

// TestFencingServer_GenerationOnOperations: after an activation at authority
// generation 2, an operation grant of generation 1 is refused STALE_EPOCH
// (not definite) with the cause generation_below_minimum.
func TestFencingServer_GenerationOnOperations(t *testing.T) {
	e := newFencingEnv(t)
	_, c := e.attestV3(t, pAttest, termEpoch(), 1, nil)
	g2, err := signtest.New(e.pki.GrantCA.Cert, e.pki.GrantCA.Key, e.pki.Record.InstallID, signtest.Options{Generation: 2})
	require.NoError(t, err)
	e2 := &providerv1.Epoch{Counter: serverFloor + 1, Holder: nonce(2)}
	b := commonV3(e, providerv1.GrantKind_GRANT_KIND_ACTIVATE, e2)
	b.AuthorityGeneration, b.EalSeq, b.AttestationId = 2, 1, c
	raw, err := proto.MarshalOptions{Deterministic: true}.Marshal(b)
	require.NoError(t, err)
	sig, err := g2.Sign(context.Background(), raw, b.GetNotAfter().AsTime())
	require.NoError(t, err)
	resp, err := e.ha.Activate(ctx(t), &providerv1.ActivateRequest{TargetHostId: trusttest.HostName, AnswerNonce: nonce(0x35),
		Grant: &providerv1.OperationGrant{Body: raw, Signature: sig.Signature, SignerCertChain: sig.Chain}})
	require.NoError(t, err)
	a := &providerv1.AuthorityAnswer{}
	verifyBlob(t, e.opsEnv, resp.GetHostAnswer(), answer.BodyTypeAuthorityAnswer, a)
	wantOutcome(t, a, providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_APPLIED, "")
	require.Equal(t, uint64(2), a.GetMinGeneration())

	o := e.newOp(kCreate, "vm-g", randID(), 1, createReq("vm-g", nil))
	err = e.sendV3(t, o, e2, c) // signed by the generation 1 signer
	assert.Equal(t, opstore.ReasonStaleEpoch, reasonOf(err), "%v", err)
	assert.Contains(t, err.Error(), "authority generation")
}
