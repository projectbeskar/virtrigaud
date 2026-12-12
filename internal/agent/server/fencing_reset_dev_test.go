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
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/projectbeskar/virtrigaud/internal/agent/answer"
	"github.com/projectbeskar/virtrigaud/internal/agent/clockfloor"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	"github.com/projectbeskar/virtrigaud/internal/agent/server"
	"github.com/projectbeskar/virtrigaud/internal/agent/trust"
	"github.com/projectbeskar/virtrigaud/internal/agent/trust/trusttest"
	"github.com/projectbeskar/virtrigaud/internal/operation"
	"github.com/projectbeskar/virtrigaud/internal/operation/grantverify"
	"github.com/projectbeskar/virtrigaud/internal/operation/signtest"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// The clock-floor reset at the agent's server (development builds): a host
// whose clock floor lies far ahead answers a RESET challenge with it,
// applies a RESET grant by its pinned reset issuer with the authority's
// reset record once, enters clock probation, and leaves it only on a time
// proof from an independent pinned source (guards reset-challenge-fresh,
// reset-precondition-floor, reset-floor-ahead, reset-floor-near-wall,
// time-proof-agrees).

const pReset = providerv1.ChallengePurpose_CHALLENGE_PURPOSE_RESET

// resetEnv is a fencing environment whose stored clock floor lies lead
// ahead of the wall clock, with the reset issuer and three time sources
// pinned at enrolment (src-a and src-b, the reset's; src-c, independent),
// and the batch generation's authority signer.
type resetEnv struct {
	*authEnv
	issuer *operation.DevResetIssuer
	gen    *signtest.Signer
	srcC   ed25519.PrivateKey
	// pubs are the pinned time sources' public keys, by name.
	pubs map[string]ed25519.PublicKey
}

// newResetEnv builds it.
func newResetEnv(t *testing.T, lead time.Duration) *resetEnv {
	t.Helper()
	pemBytes, err := operation.GenerateResetIssuer(time.Now())
	require.NoError(t, err)
	issuer, err := operation.ParseResetIssuer(pemBytes)
	require.NoError(t, err)
	until := time.Now().Add(365 * 24 * time.Hour)
	var timePins []grantverify.ClockPin
	var srcC ed25519.PrivateKey
	pubs := map[string]ed25519.PublicKey{}
	for _, name := range []string{"src-a", "src-b", "src-c"} {
		pub, key, err := ed25519.GenerateKey(rand.Reader)
		require.NoError(t, err)
		timePins = append(timePins, grantverify.ClockPin{Name: name, Key: pub, NotAfter: until})
		srcC, pubs[name] = key, pub
	}
	enrolClockPins = trust.ClockPins{Reset: []grantverify.ClockPin{{Key: issuer.IssuerPin(), NotAfter: until}}, Time: timePins}
	t.Cleanup(func() { enrolClockPins = trust.ClockPins{} })
	fs := &clockfloor.MemStore{}
	ahead := time.Now().Add(lead).UTC().Truncate(time.Millisecond)
	require.NoError(t, fs.Save(context.Background(), clockfloor.State{Corroborated: true, Set: true, BootID: "boot-test",
		Floor: ahead, AnchorFloor: ahead, AnchorRaw: time.Hour, AnchorWall: time.Now().UTC(), RefillRaw: time.Hour,
		CorrRaw: time.Hour, Seq: 1}))
	e := newFencingEnvFloor(t, fs, func(o *server.Options) { o.AnswersPerSecond, o.AnswerBurst = 1000, 1000 })
	re := &resetEnv{authEnv: e, issuer: issuer, gen: ceremonySigner(t, e, 2), srcC: srcC, pubs: pubs}
	re.followFloor()
	return re
}

// followFloor makes the fake agent report the real clock floor and its
// state, as the agent's own state does (its answers and its certificate
// checks follow the floor; a floor ahead falls back to the wall clock).
func (e *resetEnv) followFloor() {
	st := e.floor.Status()
	e.agent.floor.Store(st.Floor.Unix())
	e.agent.setFloorState(st.State)
}

// resetChallenge asks for a RESET challenge with the fencing state.
func (e *resetEnv) resetChallenge(t *testing.T) *providerv1.ChallengeAnswer {
	t.Helper()
	resp, err := e.ha.Challenge(ctx(t), &providerv1.ChallengeRequest{TargetHostId: trusttest.HostName, AnswerNonce: nonce(0x61),
		Purpose: pReset, FencingVersion: 1})
	require.NoError(t, err)
	a := &providerv1.ChallengeAnswer{}
	verifyBlob(t, e.opsEnv, resp.GetHostAnswer(), answer.BodyTypeChallengeAnswer, a)
	return a
}

// record is the reset record of the environment's host at generation 2 for
// challenge nonce with precondition floor pre and reset floor rf.
func (e *resetEnv) record(nonceBytes []byte, pre, rf time.Time) *providerv1.EALRecord {
	d := sha256.Sum256(e.gen.Issuer().Raw)
	return &providerv1.EALRecord{RecordVersion: operation.AuthorityRecordVersion, InstallId: e.pki.Record.InstallID,
		ProviderUid: e.pki.Record.ProviderUID, Incarnation: 1, Seq: 9, PrevDigest: make([]byte, 32),
		Kind: providerv1.EALRecordKind_EAL_RECORD_KIND_CEREMONY, AuthorityGeneration: 2, TermNonce: nonce(0x44),
		HostId: trusttest.HostName, EnrolmentId: e.pki.Record.EnrolmentID, RequestUid: "req-reset", SpecDigest: make([]byte, 32),
		Approvals: []*providerv1.EALApproval{{ApprovalUid: "req-reset", ApprovalDigest: make([]byte, 32), IdentityDigest: nonce32(1)},
			{ApprovalUid: "appr", ApprovalDigest: make([]byte, 32), IdentityDigest: nonce32(2)}},
		Payload: &providerv1.EALRecord_ClockFloorReset{ClockFloorReset: &providerv1.ClockFloorReset{ChallengeNonce: nonceBytes,
			PreconditionFloor: timestamppb.New(pre), ResetFloor: timestamppb.New(rf), GenerationFloor: 1,
			CustodySource: "src-a,src-b", IssuerCertDigest: d[:], CustodySourceKeyDigests: e.keyDigests("src-a", "src-b")}}}
}

// keyDigests are the SHA-256 digests of the named sources' public keys.
func (e *resetEnv) keyDigests(names ...string) [][]byte {
	out := make([][]byte, 0, len(names))
	for _, n := range names {
		d := sha256.Sum256(e.pubs[n])
		out = append(out, d[:])
	}
	return out
}

// nonce32 is a 32-byte value filled with b.
func nonce32(b byte) []byte { return bytes.Repeat([]byte{b}, 32) }

// reset delivers the RESET grant the reset custody mints for m.
func (e *resetEnv) reset(t *testing.T, m *providerv1.EALRecord) *providerv1.AuthorityAnswer {
	t.Helper()
	blob := sealRecord(t, e.gen, m)
	raw, err := proto.MarshalOptions{Deterministic: true}.Marshal(blob)
	require.NoError(t, err)
	g, err := operation.MintResetGrant(context.Background(), e.issuer, operation.ResetMintRequest{Record: raw, TargetNamespace: "tenant-a",
		Epoch: operation.Epoch{Counter: termEpoch().GetCounter(), Holder: termEpoch().GetHolder()}, HostWall: time.Now(),
		CustodyTime: time.Now()})
	require.NoError(t, err)
	return e.deliver(t, g, blob)
}

// deliver sends the RESET grant g with its record blob.
func (e *resetEnv) deliver(t *testing.T, g *providerv1.OperationGrant, blob *providerv1.SignedBlob) *providerv1.AuthorityAnswer {
	t.Helper()
	resp, err := e.ha.Admin(ctx(t), &providerv1.AdminRequest{TargetHostId: trusttest.HostName, AnswerNonce: nonce(0x62), Grant: g,
		AuthorityRecord: blob})
	require.NoError(t, err)
	a := &providerv1.AuthorityAnswer{}
	verifyBlob(t, e.opsEnv, resp.GetHostAnswer(), answer.BodyTypeAuthorityAnswer, a)
	e.syncView()
	return a
}

// proof is src-c's time proof for nonce at midpoint.
func (e *resetEnv) proof(name string, key ed25519.PrivateKey, n []byte, midpoint time.Time) *providerv1.TimeProof {
	p := &providerv1.TimeProof{Source: name, Nonce: n, Midpoint: timestamppb.New(midpoint), RadiusMs: 200}
	p.Signature = ed25519.Sign(key, grantverify.TimeProofSignatureInput(name, n, midpoint, 200))
	return p
}

// TestFencingReset_AppliedIntoProbation: the RESET challenge reports the
// floor; the RESET grant resets it once (again: already applied), the host
// answers its probation and the record it applied; in probation an
// attestation at the batch generation goes through; a time
// synchronisation's proofs from the reset's own source, or disagreeing
// with the host's clocks, leave probation on, and an independent agreeing
// one ends it.
func TestFencingReset_AppliedIntoProbation(t *testing.T) {
	e := newResetEnv(t, 365*24*time.Hour)
	require.Equal(t, clockfloor.StateClockFloorAhead, e.floor.Status().State)
	ch := e.resetChallenge(t)
	require.Empty(t, ch.GetNotIssuedReason())
	reported := ch.GetFencing().GetClockFloor().AsTime()
	require.WithinDuration(t, time.Now().Add(365*24*time.Hour), reported, time.Minute)

	rf := time.Now().Add(-time.Second)
	m := e.record(ch.GetChallengeNonce(), reported, rf)
	a := e.reset(t, m)
	wantOutcome(t, a, providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_APPLIED, "")
	st := e.floor.Status()
	require.Equal(t, clockfloor.StateOK, st.State, "the floor is no longer ahead")
	e.followFloor()
	assert.WithinDuration(t, rf, st.Floor, 2*time.Second)
	fs, ok, err := e.store.Fencing(ctx(t))
	require.NoError(t, err)
	require.True(t, ok)
	assert.True(t, fs.Probation)
	assert.Equal(t, uint64(2), fs.MinGeneration)
	ch2 := e.resetChallenge(t)
	assert.True(t, ch2.GetFencing().GetClockProbation(), "the host answers its probation")
	d := sha256.Sum256(sealRecord(t, e.gen, m).GetBody())
	assert.Equal(t, d[:], ch2.GetFencing().GetAppliedCeremonyDigest())

	// The same record again (a manager that resumed): already applied,
	// whatever the floor is now.
	wantOutcome(t, e.reset(t, m), providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_ALREADY_APPLIED, "")

	// In probation the host is attested at the batch generation.
	e.grants = e.gen
	at, _ := e.attestV3(t, pAttest, termEpoch(), 10, nil)
	wantOutcome(t, at, providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_APPLIED, "")

	probation := func() bool {
		fs, _, err := e.store.Fencing(ctx(t))
		require.NoError(t, err)
		return fs.Probation
	}
	// A proof signed by a source the host does not pin for that name.
	c := e.timeChallengeNonce(t)
	wrong := e.proof("src-b", e.srcC, c, time.Now())
	wantOutcome(t, e.timeSyncWith(t, c, wrong), providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_APPLIED, "")
	assert.True(t, probation(), "a proof that does not verify ends nothing")
	// An independent source whose time disagrees with the host's clocks.
	c = e.timeChallengeNonce(t)
	far := e.proof("src-c", e.srcC, c, time.Now().Add(time.Hour))
	wantOutcome(t, e.timeSyncWith(t, c, far), providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_APPLIED, "")
	assert.True(t, probation(), "a disagreeing proof ends nothing")
	// An independent, agreeing proof ends it.
	c = e.timeChallengeNonce(t)
	good := e.proof("src-c", e.srcC, c, time.Now())
	wantOutcome(t, e.timeSyncWith(t, c, good), providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_APPLIED, "")
	assert.False(t, probation(), "an independent proof ends probation")
}

// timeChallengeNonce asks for a time challenge and returns its nonce.
func (e *resetEnv) timeChallengeNonce(t *testing.T) []byte {
	t.Helper()
	c := e.timeChallenge(t).GetChallengeNonce()
	require.Len(t, c, 16)
	return c
}

// timeSyncWith delivers a time synchronisation for challenge c at the
// term's epoch carrying proofs.
func (e *resetEnv) timeSyncWith(t *testing.T, c []byte, proofs ...*providerv1.TimeProof) *providerv1.AuthorityAnswer {
	t.Helper()
	b := commonV3(e.authEnv, providerv1.GrantKind_GRANT_KIND_TIME_SYNC, termEpoch())
	b.SingleUseNonce = c
	resp, err := e.ha.TimeSync(ctx(t), &providerv1.TimeSyncRequest{TargetHostId: trusttest.HostName, AnswerNonce: nonce(0x63),
		Grant: signV3(t, e.authEnv, b), TimeProofs: proofs})
	require.NoError(t, err)
	a := &providerv1.AuthorityAnswer{}
	verifyBlob(t, e.opsEnv, resp.GetHostAnswer(), answer.BodyTypeAuthorityAnswer, a)
	return a
}

// TestFencingReset_Refusals: a RESET grant for a challenge the host never
// issued, whose record leaves no pin independent by key or carries no key
// digests, with another precondition floor, of a reset floor far below the
// wall clock, or for a floor not ahead by more than the corroboration
// bound, changes nothing.
func TestFencingReset_Refusals(t *testing.T) {
	unchanged := func(t *testing.T, e *resetEnv) {
		t.Helper()
		fs, _, err := e.store.Fencing(ctx(t))
		require.NoError(t, err)
		assert.False(t, fs.Probation)
		assert.Zero(t, fs.ClockResets)
	}
	t.Run("challenge never issued", func(t *testing.T) {
		e := newResetEnv(t, 365*24*time.Hour)
		reported := e.resetChallenge(t).GetFencing().GetClockFloor().AsTime()
		a := e.reset(t, e.record(nonce(0x7e), reported, time.Now().Add(-time.Second)))
		wantOutcome(t, a, providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_REFUSED, answer.ReasonChallengeUnknown)
		unchanged(t, e)
	})
	t.Run("the independent pin's key is a custody source's", func(t *testing.T) {
		// src-c's key is the second custody source's: src-c is src-b
		// pinned under another name, and no pin is independent.
		e := newResetEnv(t, 365*24*time.Hour)
		ch := e.resetChallenge(t)
		reported := ch.GetFencing().GetClockFloor().AsTime()
		m := e.record(ch.GetChallengeNonce(), reported, time.Now().Add(-time.Second))
		m.GetClockFloorReset().CustodySourceKeyDigests = e.keyDigests("src-a", "src-c")
		wantOutcome(t, e.reset(t, m), providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_REFUSED, answer.ReasonGrantInvalid)
		unchanged(t, e)
	})
	t.Run("no key digests", func(t *testing.T) {
		e := newResetEnv(t, 365*24*time.Hour)
		ch := e.resetChallenge(t)
		reported := ch.GetFencing().GetClockFloor().AsTime()
		m := e.record(ch.GetChallengeNonce(), reported, time.Now().Add(-time.Second))
		m.GetClockFloorReset().CustodySourceKeyDigests = nil
		wantOutcome(t, e.reset(t, m), providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_REFUSED, answer.ReasonGrantInvalid)
		unchanged(t, e)
	})
	t.Run("another precondition floor", func(t *testing.T) {
		e := newResetEnv(t, 365*24*time.Hour)
		ch := e.resetChallenge(t)
		reported := ch.GetFencing().GetClockFloor().AsTime()
		a := e.reset(t, e.record(ch.GetChallengeNonce(), reported.Add(time.Millisecond), time.Now().Add(-time.Second)))
		wantOutcome(t, a, providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_REFUSED, opstore.ReasonPreconditionFailed)
		unchanged(t, e)
	})
	t.Run("reset floor far below the wall clock", func(t *testing.T) {
		e := newResetEnv(t, 365*24*time.Hour)
		ch := e.resetChallenge(t)
		reported := ch.GetFencing().GetClockFloor().AsTime()
		a := e.reset(t, e.record(ch.GetChallengeNonce(), reported, time.Now().Add(-10*time.Minute)))
		wantOutcome(t, a, providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_REFUSED, answer.ReasonGrantInvalid)
		unchanged(t, e)
	})
	t.Run("floor not ahead enough", func(t *testing.T) {
		e := newResetEnv(t, 3*time.Minute)
		ch := e.resetChallenge(t)
		reported := ch.GetFencing().GetClockFloor().AsTime()
		m := e.record(ch.GetChallengeNonce(), reported, time.Now().Add(-time.Second))
		blob := sealRecord(t, e.gen, m)
		// The custody's policy would refuse it: sign one past the policy.
		d := sha256.Sum256(blob.GetBody())
		now := time.Now()
		b := &providerv1.GrantBody{GrantVersion: grantverify.FencingGrantVersion, GrantKind: providerv1.GrantKind_GRANT_KIND_ADMIN,
			InstallId: e.pki.Record.InstallID, ProviderUid: e.pki.Record.ProviderUID, HostId: trusttest.HostName,
			EnrolmentId: e.pki.Record.EnrolmentID, AuthorityGeneration: 2, Epoch: termEpoch(), TargetNamespace: "tenant-a",
			RequestUid: "req-reset", Action: grantverify.AdminActionClockFloorReset, SpecDigest: make([]byte, 32),
			SingleUseNonce: ch.GetChallengeNonce(), Precondition: &providerv1.GrantPrecondition{ClockFloor: timestamppb.New(reported)},
			EalSeq: 9, ResetFloor: m.GetClockFloorReset().GetResetFloor(), CeremonyRecordDigest: d[:],
			IssuedAt: timestamppb.New(now), NotAfter: timestamppb.New(now.Add(5 * time.Minute))}
		raw, err := proto.MarshalOptions{Deterministic: true}.Marshal(b)
		require.NoError(t, err)
		sig, err := e.issuer.SignReset(context.Background(), raw, reported.Add(-time.Minute), reported.Add(time.Minute))
		require.NoError(t, err)
		a := e.deliver(t, &providerv1.OperationGrant{Body: raw, Signature: sig.Signature, SignerCertChain: sig.Chain}, blob)
		wantOutcome(t, a, providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_REFUSED, opstore.ReasonPreconditionFailed)
		unchanged(t, e)
	})
}
