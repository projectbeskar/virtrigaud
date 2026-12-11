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

package operation

import (
	"context"
	"crypto/x509"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/projectbeskar/virtrigaud/internal/operation/grantverify"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// Grant version 3 (host-scoped fencing) in a development build: the field
// rules a verifier configured for it applies. The host state checks (epoch
// against the activated one, minimum generation, authority log position) are
// the agent's and are tested there.

// fencingVerifier verifies for pki at testEpoch at grant_version 3.
func fencingVerifier(t testing.TB, pki *testPKI) *Verifier {
	t.Helper()
	v, err := NewVerifier(VerifierConfig{
		Anchors: []*x509.Certificate{pki.anchor}, InstallID: pki.installID, ProviderUID: testProviderUID,
		HostID: testHostID, EnrolmentID: testEnrolment, Now: func() time.Time { return testEpoch },
		GrantVersion: grantverify.FencingGrantVersion,
	})
	require.NoError(t, err)
	return v
}

// signBody signs b with pki.
func signBody(t testing.TB, pki *testPKI, b *providerv1.GrantBody) *providerv1.OperationGrant {
	t.Helper()
	raw, err := proto.Marshal(b)
	require.NoError(t, err)
	sig, err := pki.Sign(context.Background(), raw, time.Time{})
	require.NoError(t, err)
	return &providerv1.OperationGrant{Body: raw, Signature: sig.Signature, SignerCertChain: sig.Chain}
}

// attestV3 is a valid version 3 attestation body edit.
func attestV3(b *providerv1.GrantBody) {
	b.GrantVersion = grantverify.FencingGrantVersion
	b.EalSeq, b.IssuedFloor = 5, 7
	b.LedgerHwAcked = &providerv1.Epoch{Counter: 7, Holder: make([]byte, IDLen)}
}

// activateBody is a valid activation body.
func activateBody() *providerv1.GrantBody {
	return &providerv1.GrantBody{
		GrantVersion: grantverify.FencingGrantVersion, GrantKind: providerv1.GrantKind_GRANT_KIND_ACTIVATE,
		InstallId: nil, ProviderUid: testProviderUID, HostId: testHostID, EnrolmentId: testEnrolment,
		AuthorityGeneration: 1, Epoch: &providerv1.Epoch{Counter: 9, Holder: bytesOf(0xC9, IDLen)},
		EalSeq: 3, AttestationId: bytesOf(0xA1, 16),
		IssuedAt: timestamppb.New(testEpoch), NotAfter: timestamppb.New(testEpoch.Add(DefaultGrantLifetime)),
	}
}

// activateCall signs b for pki as an ActivateRequest.
func activateCall(t testing.TB, pki *testPKI, edit func(*providerv1.GrantBody)) *providerv1.ActivateRequest {
	t.Helper()
	b := activateBody()
	b.InstallId = pki.installID
	if edit != nil {
		edit(b)
	}
	return &providerv1.ActivateRequest{TargetHostId: testHostID, AnswerNonce: bytesOf(0x11, 16), Grant: signBody(t, pki, b)}
}

func TestFencingV3_OperationGrant(t *testing.T) {
	pki := validPKI(t)
	v := fencingVerifier(t, pki)
	kind := providerv1.OperationKind_OPERATION_KIND_CREATE
	c := newCall(t, pki, kind)
	c.body.GrantVersion = grantverify.FencingGrantVersion
	c.body.AttestationId = bytesOf(3, 16)
	got, err := v.Verify(c.method, c.outer(t, pki))
	require.NoError(t, err)
	assert.Equal(t, bytesOf(3, 16), got.Body.GetAttestationId())

	for name, edit := range map[string]func(*providerv1.GrantBody){
		"no session":    func(b *providerv1.GrantBody) { b.AttestationId = nil },
		"short session": func(b *providerv1.GrantBody) { b.AttestationId = bytesOf(3, 8) },
	} {
		c := newCall(t, pki, kind)
		c.body.GrantVersion = grantverify.FencingGrantVersion
		c.body.AttestationId = bytesOf(3, 16)
		edit(c.body)
		_, err := v.Verify(c.method, c.outer(t, pki))
		assert.Equal(t, RuleMalformedField, ruleOf(t, err), name)
	}
	for name, edit := range map[string]func(*providerv1.GrantBody){
		"ledger":       func(b *providerv1.GrantBody) { b.Ledger = &providerv1.LedgerPosition{} },
		"issued_floor": func(b *providerv1.GrantBody) { b.IssuedFloor = 1 },
		"eal_seq":      func(b *providerv1.GrantBody) { b.EalSeq = 1 },
		"version 2":    func(b *providerv1.GrantBody) { b.GrantVersion = LedgerGrantVersion },
	} {
		c := newCall(t, pki, kind)
		c.body.GrantVersion = grantverify.FencingGrantVersion
		c.body.AttestationId = bytesOf(3, 16)
		edit(c.body)
		_, err := v.Verify(c.method, c.outer(t, pki))
		require.Error(t, err, name)
	}
	// A version 2 verifier (a host in identity mode) refuses version 3.
	c = newCall(t, pki, kind)
	c.body.GrantVersion = grantverify.FencingGrantVersion
	c.body.AttestationId = bytesOf(3, 16)
	_, err = ledgerVerifier(t, pki).Verify(c.method, c.outer(t, pki))
	assert.Equal(t, RuleGrantVersion, ruleOf(t, err))
}

func TestFencingV3_Attest(t *testing.T) {
	pki := validPKI(t)
	v := fencingVerifier(t, pki)
	attest := providerv1.HostAuthority_Attest_FullMethodName
	got, err := v.VerifyAuthority(attest, attestCall(t, pki, attestV3), nil)
	require.NoError(t, err)
	assert.Equal(t, uint64(7), got.Body.GetIssuedFloor())

	cases := map[string]struct {
		edit func(*providerv1.GrantBody)
		rule Rule
	}{
		"no eal_seq":           {func(b *providerv1.GrantBody) { b.EalSeq = 0 }, RuleCounterZero},
		"no issued_floor":      {func(b *providerv1.GrantBody) { b.IssuedFloor = 0 }, RuleCounterZero},
		"no ledger_hw_acked":   {func(b *providerv1.GrantBody) { b.LedgerHwAcked = nil }, RuleMalformedField},
		"hw_acked counter 0":   {func(b *providerv1.GrantBody) { b.LedgerHwAcked.Counter = 0 }, RuleCounterZero},
		"ceremony digest":      {func(b *providerv1.GrantBody) { b.CeremonyRecordDigest = bytesOf(1, 32) }, grantverify.RuleCeremonyRecord},
		"short digest":         {func(b *providerv1.GrantBody) { b.CeremonyRecordDigest = bytesOf(1, 8) }, RuleMalformedField},
		"reset floor":          {func(b *providerv1.GrantBody) { b.ResetFloor = timestamppb.New(testEpoch) }, RuleFieldNotForKind},
		"session":              {func(b *providerv1.GrantBody) { b.AttestationId = bytesOf(1, 16) }, RuleFieldNotForKind},
		"version 2 on v3 host": {func(b *providerv1.GrantBody) { b.GrantVersion = LedgerGrantVersion }, RuleGrantVersion},
	}
	for name, c := range cases {
		_, err := v.VerifyAuthority(attest, attestCall(t, pki, func(b *providerv1.GrantBody) { attestV3(b); c.edit(b) }), nil)
		assert.Equal(t, c.rule, ruleOf(t, err), name)
	}
	// A record carried beside a grant that names none is refused with the
	// grant; the request shape alone passes.
	req := attestCall(t, pki, attestV3)
	req.AuthorityRecord = &providerv1.SignedBlob{}
	_, err = v.VerifyAuthority(attest, req, nil)
	assert.Equal(t, grantverify.RuleCeremonyRecord, ruleOf(t, err))
	require.NoError(t, grantverify.CheckStrictRequestAt(req, grantverify.FencingGrantVersion))
}

func TestFencingV3_Activate(t *testing.T) {
	pki := validPKI(t)
	v := fencingVerifier(t, pki)
	activate := providerv1.HostAuthority_Activate_FullMethodName
	got, err := v.VerifyAuthority(activate, activateCall(t, pki, nil), nil)
	require.NoError(t, err)
	assert.Equal(t, providerv1.GrantKind_GRANT_KIND_ACTIVATE, got.Body.GetGrantKind())

	cases := map[string]struct {
		edit func(*providerv1.GrantBody)
		rule Rule
	}{
		"no eal_seq":      {func(b *providerv1.GrantBody) { b.EalSeq = 0 }, RuleCounterZero},
		"no session":      {func(b *providerv1.GrantBody) { b.AttestationId = nil }, RuleMalformedField},
		"nonce":           {func(b *providerv1.GrantBody) { b.SingleUseNonce = bytesOf(1, 16) }, RuleFieldNotForKind},
		"issued_floor":    {func(b *providerv1.GrantBody) { b.IssuedFloor = 1 }, RuleFieldNotForKind},
		"ledger":          {func(b *providerv1.GrantBody) { b.Ledger = &providerv1.LedgerPosition{} }, RuleFieldNotForKind},
		"ceremony digest": {func(b *providerv1.GrantBody) { b.CeremonyRecordDigest = bytesOf(1, 32) }, grantverify.RuleCeremonyRecord},
		"operation field": {func(b *providerv1.GrantBody) { b.VmUid = "x" }, RuleFieldNotForKind},
		"attest kind":     {func(b *providerv1.GrantBody) { b.GrantKind = providerv1.GrantKind_GRANT_KIND_ATTEST }, RuleGrantKind},
		"version 2":       {func(b *providerv1.GrantBody) { b.GrantVersion = LedgerGrantVersion }, RuleGrantVersion},
		"another host":    {func(b *providerv1.GrantBody) { b.HostId = "host-b" }, RuleBinding},
	}
	for name, c := range cases {
		_, err := v.VerifyAuthority(activate, activateCall(t, pki, c.edit), nil)
		assert.Equal(t, c.rule, ruleOf(t, err), name)
	}
	req := activateCall(t, pki, nil)
	req.AuthorityRecord = &providerv1.SignedBlob{}
	_, err = v.VerifyAuthority(activate, req, nil)
	assert.Equal(t, grantverify.RuleCeremonyRecord, ruleOf(t, err), "a record the grant does not name")
	req = activateCall(t, pki, nil)
	req.AfterOpId = bytesOf(1, 8)
	_, err = v.VerifyAuthority(activate, req, nil)
	assert.Equal(t, RuleMalformedField, ruleOf(t, err), "short cursor")
	req.AfterOpId = bytesOf(1, 16)
	_, err = v.VerifyAuthority(activate, req, nil)
	require.NoError(t, err, "a 16-byte cursor")

	// An identity-mode verifier carries no activation; an activation on the
	// attestation method is refused on its kind.
	_, err = ledgerVerifier(t, pki).VerifyAuthority(activate, activateCall(t, pki, nil), nil)
	assert.Equal(t, RuleWrongRPC, ruleOf(t, err))
	att := attestCall(t, pki, func(b *providerv1.GrantBody) { attestV3(b); b.GrantKind = providerv1.GrantKind_GRANT_KIND_ACTIVATE })
	_, err = v.VerifyAuthority(providerv1.HostAuthority_Attest_FullMethodName, att, nil)
	assert.Equal(t, RuleGrantKind, ruleOf(t, err))
}

// TestFencingV3_RequestShapes: the strict request check of a host in
// fencing mode accepts a challenge with a fencing_version, a time challenge,
// an activation and a time synchronisation, and still refuses the reset
// challenge and the administrative request; the identity-mode check refuses
// all of them as before.
func TestFencingV3_RequestShapes(t *testing.T) {
	nonce := bytesOf(0x11, 16)
	ch := &providerv1.ChallengeRequest{TargetHostId: testHostID, AnswerNonce: nonce,
		Purpose: providerv1.ChallengePurpose_CHALLENGE_PURPOSE_ATTEST, FencingVersion: 1}
	require.NoError(t, grantverify.CheckStrictRequestAt(ch, grantverify.FencingGrantVersion))
	assert.Equal(t, RuleFencingReserved, ruleOf(t, grantverify.CheckStrictRequestAt(ch, LedgerGrantVersion)))
	for name, m := range map[string]proto.Message{
		"activate":  &providerv1.ActivateRequest{TargetHostId: testHostID, AnswerNonce: nonce},
		"time":      &providerv1.ChallengeRequest{Purpose: providerv1.ChallengePurpose_CHALLENGE_PURPOSE_TIME},
		"time sync": &providerv1.TimeSyncRequest{TargetHostId: testHostID, AnswerNonce: nonce},
		"admin":     &providerv1.AdminRequest{TargetHostId: testHostID, AnswerNonce: nonce},
	} {
		require.NoError(t, grantverify.CheckStrictRequestAt(m, grantverify.FencingGrantVersion), name)
		assert.Equal(t, RuleFencingReserved, ruleOf(t, grantverify.CheckStrictRequestAt(m, LedgerGrantVersion)), name)
	}
	for name, m := range map[string]proto.Message{
		"reset": &providerv1.ChallengeRequest{Purpose: providerv1.ChallengePurpose_CHALLENGE_PURPOSE_RESET},
	} {
		assert.Equal(t, RuleFencingReserved, ruleOf(t, grantverify.CheckStrictRequestAt(m, grantverify.FencingGrantVersion)), name)
	}
}

// timeSyncCall signs a valid time synchronisation body for pki, edited by
// edit, as a TimeSyncRequest.
func timeSyncCall(t testing.TB, pki *testPKI, edit func(*providerv1.GrantBody)) *providerv1.TimeSyncRequest {
	t.Helper()
	b := &providerv1.GrantBody{
		GrantVersion: grantverify.FencingGrantVersion, GrantKind: providerv1.GrantKind_GRANT_KIND_TIME_SYNC,
		InstallId: pki.installID, ProviderUid: testProviderUID, HostId: testHostID, EnrolmentId: testEnrolment,
		AuthorityGeneration: 1, Epoch: &providerv1.Epoch{Counter: 9, Holder: bytesOf(0xC9, IDLen)},
		SingleUseNonce: bytesOf(0x22, 16),
		IssuedAt:       timestamppb.New(testEpoch), NotAfter: timestamppb.New(testEpoch.Add(DefaultGrantLifetime)),
	}
	if edit != nil {
		edit(b)
	}
	return &providerv1.TimeSyncRequest{TargetHostId: testHostID, AnswerNonce: bytesOf(0x11, 16), Grant: signBody(t, pki, b)}
}

// TestFencingV3_TimeSync: a time synchronisation grant carries the common
// fields and the time challenge nonce and nothing else; only a verifier at
// version 3 accepts it, on the TimeSync method only; the manager mints it.
func TestFencingV3_TimeSync(t *testing.T) {
	pki := validPKI(t)
	v := fencingVerifier(t, pki)
	method := providerv1.HostAuthority_TimeSync_FullMethodName
	got, err := v.VerifyAuthority(method, timeSyncCall(t, pki, nil), nil)
	require.NoError(t, err)
	assert.Equal(t, providerv1.GrantKind_GRANT_KIND_TIME_SYNC, got.Body.GetGrantKind())

	cases := map[string]struct {
		edit func(*providerv1.GrantBody)
		rule Rule
	}{
		"no nonce":        {func(b *providerv1.GrantBody) { b.SingleUseNonce = nil }, RuleMalformedField},
		"short nonce":     {func(b *providerv1.GrantBody) { b.SingleUseNonce = bytesOf(1, 8) }, RuleMalformedField},
		"eal_seq":         {func(b *providerv1.GrantBody) { b.EalSeq = 1 }, RuleFieldNotForKind},
		"session":         {func(b *providerv1.GrantBody) { b.AttestationId = bytesOf(1, 16) }, RuleFieldNotForKind},
		"issued_floor":    {func(b *providerv1.GrantBody) { b.IssuedFloor = 1 }, RuleFieldNotForKind},
		"ledger":          {func(b *providerv1.GrantBody) { b.Ledger = &providerv1.LedgerPosition{} }, RuleFieldNotForKind},
		"reset floor":     {func(b *providerv1.GrantBody) { b.ResetFloor = timestamppb.New(testEpoch) }, RuleFieldNotForKind},
		"ceremony digest": {func(b *providerv1.GrantBody) { b.CeremonyRecordDigest = bytesOf(1, 32) }, RuleFieldNotForKind},
		"operation field": {func(b *providerv1.GrantBody) { b.VmUid = "x" }, RuleFieldNotForKind},
		"zero holder":     {func(b *providerv1.GrantBody) { b.Epoch.Holder = make([]byte, IDLen) }, RuleMalformedField},
		"activate kind":   {func(b *providerv1.GrantBody) { b.GrantKind = providerv1.GrantKind_GRANT_KIND_ACTIVATE }, RuleGrantKind},
		"version 2":       {func(b *providerv1.GrantBody) { b.GrantVersion = LedgerGrantVersion }, RuleGrantVersion},
		"another host":    {func(b *providerv1.GrantBody) { b.HostId = "host-b" }, RuleBinding},
	}
	for name, c := range cases {
		_, err := v.VerifyAuthority(method, timeSyncCall(t, pki, c.edit), nil)
		assert.Equal(t, c.rule, ruleOf(t, err), name)
	}
	_, err = ledgerVerifier(t, pki).VerifyAuthority(method, timeSyncCall(t, pki, nil), nil)
	assert.Equal(t, RuleWrongRPC, ruleOf(t, err), "an identity-mode verifier carries no time synchronisation")
	_, err = v.VerifyAuthority(providerv1.HostAuthority_Activate_FullMethodName, timeSyncCall(t, pki, nil), nil)
	assert.Equal(t, RuleWrongRPC, ruleOf(t, err), "a time synchronisation request on another method")

	g, err := MintTimeSyncGrant(context.Background(), pki, TimeSyncMintRequest{ProviderUID: testProviderUID, HostID: testHostID,
		EnrolmentID: testEnrolment, Epoch: Epoch{Counter: 9, Holder: bytesOf(0xC9, IDLen)}, ChallengeNonce: bytesOf(0x22, 16),
		IssuedAt: testEpoch})
	require.NoError(t, err)
	_, err = v.VerifyAuthority(method, &providerv1.TimeSyncRequest{TargetHostId: testHostID, AnswerNonce: bytesOf(0x11, 16), Grant: g}, nil)
	require.NoError(t, err, "a minted time synchronisation grant verifies")
	_, err = MintTimeSyncGrant(context.Background(), pki, TimeSyncMintRequest{ProviderUID: testProviderUID, HostID: testHostID,
		EnrolmentID: testEnrolment, Epoch: Epoch{Counter: 9, Holder: bytesOf(0xC9, IDLen)}, IssuedAt: testEpoch})
	require.Error(t, err, "a time synchronisation grant without its challenge")
	_, err = MintTimeSyncGrant(context.Background(), nil, TimeSyncMintRequest{})
	require.ErrorIs(t, err, ErrNoSigner)
}

// TestFencingV3_MinterRefuses: the manager mints no version 3 grant yet.
// TestFencingV3_Minter: a development build mints every version 3 grant the
// manager sends to a host in fencing mode, and each one verifies at version
// 3: an operation grant names its attestation session (and is refused
// without one), an attestation carries the authority half, an activation
// carries the log position and the session, and ledger marks and
// retirements carry version 3.
func TestFencingV3_Minter(t *testing.T) {
	ctx := context.Background()
	pki := validPKI(t)
	v := fencingVerifier(t, pki)
	kind := providerv1.OperationKind_OPERATION_KIND_CREATE
	reqBytes, err := proto.Marshal(testRequest(kind))
	require.NoError(t, err)
	id := testIdentity(kind)
	id.Epoch.Holder = bytesOf(0xC1, IDLen)
	mr := MintRequest{Identity: id, DigestSalt: bytesOf(0x5A, SaltLen), Request: reqBytes, IssuedAt: testEpoch,
		GrantVersion: grantverify.FencingGrantVersion}
	_, err = MintOperationGrant(ctx, pki, mr)
	require.Error(t, err, "an operation grant without its session")
	assert.Contains(t, err.Error(), "attestation_id")
	mr.AttestationID = bytesOf(3, 16)
	g, err := MintOperationGrant(ctx, pki, mr)
	require.NoError(t, err)
	b := &providerv1.GrantBody{}
	require.NoError(t, proto.Unmarshal(g.GetBody(), b))
	assert.Equal(t, grantverify.FencingGrantVersion, b.GetGrantVersion())
	assert.Equal(t, bytesOf(3, 16), b.GetAttestationId())
	require.Nil(t, grantverify.CheckOperationBodyAt(b, grantverify.FencingGrantVersion))
	// A session is refused below version 3.
	mr.GrantVersion = grantverify.LedgerGrantVersion
	_, err = MintOperationGrant(ctx, pki, mr)
	require.Error(t, err, "a session in a version 2 operation grant")

	att, err := MintAttestGrant(ctx, pki, AttestMintRequest{ProviderUID: testProviderUID, HostID: testHostID, EnrolmentID: testEnrolment,
		Epoch: Epoch{Counter: 9, Holder: bytesOf(0xC9, IDLen)}, ChallengeNonce: bytesOf(0x22, 16),
		Ledger: LedgerPosition{StoreID: bytesOf(0x33, 16), Seq: 4, Head: bytesOf(0x44, 32)}, IssuedAt: testEpoch,
		Fencing: &AttestFencing{EALSeq: 5, IssuedFloor: 9, HWAcked: Epoch{Counter: 7, Holder: make([]byte, IDLen)}}})
	require.NoError(t, err)
	_, err = v.VerifyAuthority(providerv1.HostAuthority_Attest_FullMethodName,
		&providerv1.AttestRequest{TargetHostId: testHostID, AnswerNonce: bytesOf(0x11, 16), Grant: att}, nil)
	require.NoError(t, err, "a minted version 3 attestation verifies")

	act, err := MintActivateGrant(ctx, pki, ActivateMintRequest{ProviderUID: testProviderUID, HostID: testHostID,
		EnrolmentID: testEnrolment, Epoch: Epoch{Counter: 9, Holder: bytesOf(0xC9, IDLen)}, EALSeq: 5,
		AttestationID: bytesOf(0xA1, 16), IssuedAt: testEpoch})
	require.NoError(t, err)
	_, err = v.VerifyAuthority(providerv1.HostAuthority_Activate_FullMethodName,
		&providerv1.ActivateRequest{TargetHostId: testHostID, AnswerNonce: bytesOf(0x11, 16), Grant: act}, nil)
	require.NoError(t, err, "a minted activation verifies")
	_, err = MintActivateGrant(ctx, pki, ActivateMintRequest{ProviderUID: testProviderUID, HostID: testHostID,
		EnrolmentID: testEnrolment, Epoch: Epoch{Counter: 9, Holder: make([]byte, IDLen)}, EALSeq: 5,
		AttestationID: bytesOf(0xA1, 16), IssuedAt: testEpoch})
	require.Error(t, err, "an activation of the all-zero holder")

	lm, err := MintLedgerMarkGrant(ctx, pki, LedgerMarkMintRequest{ProviderUID: testProviderUID, HostID: testHostID,
		EnrolmentID: testEnrolment, Epoch: Epoch{Counter: 9, Holder: bytesOf(0xC9, IDLen)}, AttestationID: bytesOf(0xA1, 16),
		Ledger: LedgerPosition{StoreID: bytesOf(0x33, 16), Seq: 4, Head: bytesOf(0x44, 32)}, IssuedAt: testEpoch,
		GrantVersion: grantverify.FencingGrantVersion})
	require.NoError(t, err)
	_, err = v.VerifyAuthority(providerv1.HostAuthority_LedgerMark_FullMethodName,
		&providerv1.LedgerMarkRequest{TargetHostId: testHostID, AnswerNonce: bytesOf(0x11, 16), Grant: lm}, nil)
	require.NoError(t, err, "a minted version 3 ledger mark verifies")
}

// TestFencingV3_EpochHolderNotZero: at grant version 3 a grant's epoch may
// not have an all-zero holder (only the epoch a host initialises at
// enrolment has one); ledger_hw_acked may.
func TestFencingV3_EpochHolderNotZero(t *testing.T) {
	pki := validPKI(t)
	v := fencingVerifier(t, pki)
	zero := func(b *providerv1.GrantBody) { b.Epoch.Holder = make([]byte, IDLen) }

	c := newCall(t, pki, providerv1.OperationKind_OPERATION_KIND_CREATE)
	c.body.GrantVersion, c.body.AttestationId = grantverify.FencingGrantVersion, bytesOf(3, 16)
	zero(c.body)
	_, err := v.Verify(c.method, c.outer(t, pki))
	assert.Equal(t, RuleMalformedField, ruleOf(t, err), "operation")

	_, err = v.VerifyAuthority(providerv1.HostAuthority_Attest_FullMethodName, attestCall(t, pki, func(b *providerv1.GrantBody) {
		attestV3(b)
		zero(b)
	}), nil)
	assert.Equal(t, RuleMalformedField, ruleOf(t, err), "attestation")

	_, err = v.VerifyAuthority(providerv1.HostAuthority_Activate_FullMethodName, activateCall(t, pki, zero), nil)
	assert.Equal(t, RuleMalformedField, ruleOf(t, err), "activation")

	_, err = v.VerifyAuthority(providerv1.HostAuthority_LedgerMark_FullMethodName, ledgerMarkCall(t, pki, func(b *providerv1.GrantBody) {
		b.GrantVersion = grantverify.FencingGrantVersion
		zero(b)
	}), nil)
	assert.Equal(t, RuleMalformedField, ruleOf(t, err), "ledger mark")
	_, err = v.VerifyAuthority(providerv1.HostAuthority_LedgerMark_FullMethodName, ledgerMarkCall(t, pki, func(b *providerv1.GrantBody) {
		b.GrantVersion = grantverify.FencingGrantVersion
	}), nil)
	require.NoError(t, err, "a ledger mark at version 3 with a holder")

	_, err = v.VerifyAuthority(providerv1.HostAuthority_RetireIfUnknown_FullMethodName, retireCall(t, pki, func(b *providerv1.GrantBody) {
		b.GrantVersion = grantverify.FencingGrantVersion
		zero(b)
	}), nil)
	assert.Equal(t, RuleMalformedField, ruleOf(t, err), "retirement")

	// The acknowledged epoch may be the enrolment's initial one.
	_, err = v.VerifyAuthority(providerv1.HostAuthority_Attest_FullMethodName, attestCall(t, pki, attestV3), nil)
	require.NoError(t, err)
	// A version 2 verifier keeps accepting any holder (unchanged).
	_, err = ledgerVerifier(t, pki).VerifyAuthority(providerv1.HostAuthority_LedgerMark_FullMethodName, ledgerMarkCall(t, pki, zero), nil)
	require.NoError(t, err)
}
