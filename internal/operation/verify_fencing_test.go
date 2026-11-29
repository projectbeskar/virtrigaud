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

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/projectbeskar/virtrigaud/internal/operation/grantverify"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// The wire shape of host-scoped fencing is reserved and not implemented:
// grant_version 3, GrantBody fields 35 and 36, and the fencing shapes of
// the host authority requests. These tests pin that every verifier path
// refuses each of them, so a reserved field is never read as if it were
// absent.

// notYetImplemented is the phrase every fencing refusal carries.
const notYetImplemented = "not yet implemented"

// fencingBodyEdits set each reserved GrantBody field on its own. Presence
// counts: an empty Epoch is set.
var fencingBodyEdits = map[string]func(*providerv1.GrantBody){
	"issued_floor": func(b *providerv1.GrantBody) { b.IssuedFloor = 1 },
	"ledger_hw_acked": func(b *providerv1.GrantBody) {
		b.LedgerHwAcked = &providerv1.Epoch{Counter: 1, Holder: bytesOf(1, IDLen)}
	},
	"ledger_hw_acked empty": func(b *providerv1.GrantBody) { b.LedgerHwAcked = &providerv1.Epoch{} },
}

// assertFencingRefusal asserts that err is a refusal by rule that says the
// fencing shape is not yet implemented.
func assertFencingRefusal(t *testing.T, err error, rule Rule, name string) {
	t.Helper()
	require.Error(t, err, name)
	assert.Equal(t, rule, ruleOf(t, err), name)
	assert.Contains(t, err.Error(), notYetImplemented, name)
}

// TestFencing_NewVerifierRefusesVersion3: a release build configures no
// verifier at grant_version 3; a development build does (host-scoped fencing
// at the agent, verify_fencing_v3_test.go).
func TestFencing_NewVerifierRefusesVersion3(t *testing.T) {
	pki := validPKI(t)
	_, err := NewVerifier(VerifierConfig{Anchors: []*x509.Certificate{pki.anchor}, InstallID: pki.installID,
		ProviderUID: testProviderUID, HostID: testHostID, EnrolmentID: testEnrolment, GrantVersion: grantverify.FencingGrantVersion})
	if grantverify.FencingCompiled {
		require.NoError(t, err)
		return
	}
	require.Error(t, err)
	assert.Contains(t, err.Error(), "reserved for host-scoped fencing")
	assert.Contains(t, err.Error(), notYetImplemented)
}

// TestFencing_OperationGrantRefusals: an operation grant at either
// implemented version that sets a reserved fencing field is refused by the
// verifier of that version, and a version 3 operation grant by both.
func TestFencing_OperationGrantRefusals(t *testing.T) {
	pki := validPKI(t)
	kind := providerv1.OperationKind_OPERATION_KIND_CREATE
	for _, version := range []uint32{GrantVersion, LedgerGrantVersion} {
		v := testVerifier(t, pki)
		if version == LedgerGrantVersion {
			v = ledgerVerifier(t, pki)
		}
		for name, set := range fencingBodyEdits {
			c := newCall(t, pki, kind)
			c.body.GrantVersion = version
			set(c.body)
			_, err := v.Verify(c.method, c.outer(t, pki))
			assertFencingRefusal(t, err, RuleFencingReserved, name)
		}
		c := newCall(t, pki, kind)
		c.body.GrantVersion = grantverify.FencingGrantVersion
		c.body.AttestationId = bytesOf(3, 16) // required at version 3
		_, err := v.Verify(c.method, c.outer(t, pki))
		assertFencingRefusal(t, err, RuleGrantVersion, "version 3")
	}
}

// TestFencing_AuthorityGrantRefusals: every authority grant kind refuses a
// body that sets a reserved fencing field, and a version 3 body.
func TestFencing_AuthorityGrantRefusals(t *testing.T) {
	pki := validPKI(t)
	v := ledgerVerifier(t, pki)
	calls := map[string]struct {
		method string
		req    func(edit func(*providerv1.GrantBody)) proto.Message
	}{
		"attest": {providerv1.HostAuthority_Attest_FullMethodName,
			func(e func(*providerv1.GrantBody)) proto.Message { return attestCall(t, pki, e) }},
		"ledger mark": {providerv1.HostAuthority_LedgerMark_FullMethodName,
			func(e func(*providerv1.GrantBody)) proto.Message { return ledgerMarkCall(t, pki, e) }},
		"retire": {providerv1.HostAuthority_RetireIfUnknown_FullMethodName,
			func(e func(*providerv1.GrantBody)) proto.Message { return retireCall(t, pki, e) }},
	}
	for kind, c := range calls {
		_, err := v.VerifyAuthority(c.method, c.req(nil), nil)
		require.NoError(t, err, "%s: the unedited grant verifies", kind)
		for name, set := range fencingBodyEdits {
			_, err := v.VerifyAuthority(c.method, c.req(set), nil)
			assertFencingRefusal(t, err, RuleFencingReserved, kind+": "+name)
		}
		_, err = v.VerifyAuthority(c.method, c.req(func(b *providerv1.GrantBody) { b.GrantVersion = grantverify.FencingGrantVersion }), nil)
		assertFencingRefusal(t, err, RuleGrantVersion, kind+": version 3")
	}
	// An activation grant at version 3 on the attestation method is refused
	// on its version before its kind is read.
	req := attestCall(t, pki, func(b *providerv1.GrantBody) {
		b.GrantVersion, b.GrantKind = grantverify.FencingGrantVersion, providerv1.GrantKind_GRANT_KIND_ACTIVATE
		b.EalSeq = 1
	})
	_, err := v.VerifyAuthority(providerv1.HostAuthority_Attest_FullMethodName, req, nil)
	assertFencingRefusal(t, err, RuleGrantVersion, "activate at version 3")
}

// TestFencing_AuthorityRequestRefusals: a host authority request that uses a
// reserved fencing shape is refused by the strict request check (the
// agent's first step) and by VerifyAuthority, even with a valid grant; the
// three reserved methods carry no grant this verifier accepts.
func TestFencing_AuthorityRequestRefusals(t *testing.T) {
	pki := validPKI(t)
	v := ledgerVerifier(t, pki)
	nonce := bytesOf(0x11, 16)
	record := &providerv1.SignedBlob{Body: []byte{1}, Signature: []byte{2}, SignerCertificate: []byte{3}, BodyType: "provider.v1.EALRecord"}

	withRecord := attestCall(t, pki, nil)
	withRecord.AuthorityRecord = record
	_, err := v.VerifyAuthority(providerv1.HostAuthority_Attest_FullMethodName, withRecord, nil)
	assertFencingRefusal(t, err, RuleFencingReserved, "attest with authority_record")

	challenge := func(edit func(*providerv1.ChallengeRequest)) *providerv1.ChallengeRequest {
		r := &providerv1.ChallengeRequest{TargetHostId: testHostID, AnswerNonce: nonce, Purpose: providerv1.ChallengePurpose_CHALLENGE_PURPOSE_ATTEST}
		edit(r)
		return r
	}
	grant := attestCall(t, pki, nil).GetGrant()
	for name, req := range map[string]proto.Message{
		"challenge fencing_version": challenge(func(r *providerv1.ChallengeRequest) { r.FencingVersion = 1 }),
		"challenge purpose TIME":    challenge(func(r *providerv1.ChallengeRequest) { r.Purpose = providerv1.ChallengePurpose_CHALLENGE_PURPOSE_TIME }),
		"challenge purpose RESET":   challenge(func(r *providerv1.ChallengeRequest) { r.Purpose = providerv1.ChallengePurpose_CHALLENGE_PURPOSE_RESET }),
		"attest authority_record":   withRecord,
		"attest empty record":       &providerv1.AttestRequest{TargetHostId: testHostID, AnswerNonce: nonce, Grant: grant, AuthorityRecord: &providerv1.SignedBlob{}},
		"activate":                  &providerv1.ActivateRequest{TargetHostId: testHostID, AnswerNonce: nonce, Grant: grant},
		"activate empty":            &providerv1.ActivateRequest{},
		"admin":                     &providerv1.AdminRequest{TargetHostId: testHostID, AnswerNonce: nonce, Grant: grant},
		"time sync":                 &providerv1.TimeSyncRequest{TargetHostId: testHostID, AnswerNonce: nonce, Grant: grant},
	} {
		assertFencingRefusal(t, grantverify.CheckStrictRequest(req), RuleFencingReserved, name)
	}
	// The requests without the reserved shapes still pass.
	require.NoError(t, grantverify.CheckStrictRequest(challenge(func(*providerv1.ChallengeRequest) {})))
	require.NoError(t, grantverify.CheckStrictRequest(attestCall(t, pki, nil)))

	for _, m := range []struct {
		method string
		req    proto.Message
	}{
		{providerv1.HostAuthority_Activate_FullMethodName, &providerv1.ActivateRequest{TargetHostId: testHostID, AnswerNonce: nonce, Grant: grant}},
		{providerv1.HostAuthority_Admin_FullMethodName, &providerv1.AdminRequest{TargetHostId: testHostID, AnswerNonce: nonce, Grant: grant}},
		{providerv1.HostAuthority_TimeSync_FullMethodName, &providerv1.TimeSyncRequest{TargetHostId: testHostID, AnswerNonce: nonce, Grant: grant}},
	} {
		_, err := v.VerifyAuthority(m.method, m.req, nil)
		assert.Equal(t, RuleWrongRPC, ruleOf(t, err), "%s carries no grant this verifier accepts", m.method)
	}
}

// TestFencing_BodyChecksRefuse: the shared body checks the manager's minters
// run on every body they build refuse the reserved fields and version 3, so
// no minter can issue one; MintOperationGrant refuses version 3.
func TestFencing_BodyChecksRefuse(t *testing.T) {
	pki := validPKI(t)
	ctx := context.Background()
	decode := func(g *providerv1.OperationGrant) *providerv1.GrantBody {
		b := &providerv1.GrantBody{}
		require.NoError(t, proto.Unmarshal(g.GetBody(), b))
		return b
	}
	att, err := MintAttestGrant(ctx, pki, testAttestMint())
	require.NoError(t, err)
	mark, err := MintLedgerMarkGrant(ctx, pki, testLedgerMarkMint())
	require.NoError(t, err)
	ret, err := MintRetireGrant(ctx, pki, testRetireMint())
	require.NoError(t, err)
	op := newCall(t, pki, providerv1.OperationKind_OPERATION_KIND_CREATE).body
	op.IntentDigest = bytesOf(1, DigestLen)
	require.Nil(t, grantverify.CheckOperationBody(op))

	checks := map[string]struct {
		body  *providerv1.GrantBody
		check func(*providerv1.GrantBody) *grantverify.Refusal
	}{
		"operation":   {op, grantverify.CheckOperationBody},
		"attest":      {decode(att), grantverify.CheckAttestBody},
		"ledger mark": {decode(mark), grantverify.CheckLedgerMarkBody},
		"retire":      {decode(ret), grantverify.CheckRetireBody},
	}
	for kind, c := range checks {
		require.Nil(t, c.check(c.body), kind)
		for name, set := range fencingBodyEdits {
			b := proto.CloneOf(c.body)
			set(b)
			assertFencingRefusal(t, c.check(b), RuleFencingReserved, kind+": "+name)
		}
		b := proto.CloneOf(c.body)
		b.GrantVersion = grantverify.FencingGrantVersion
		assertFencingRefusal(t, c.check(b), RuleGrantVersion, kind+": version 3")
	}

	kind := providerv1.OperationKind_OPERATION_KIND_CREATE
	reqBytes, err := proto.Marshal(testRequest(kind))
	require.NoError(t, err)
	_, err = MintOperationGrant(ctx, pki, MintRequest{Identity: testIdentity(kind), DigestSalt: bytesOf(0x5A, SaltLen),
		Request: reqBytes, IssuedAt: testEpoch, GrantVersion: grantverify.FencingGrantVersion})
	require.Error(t, err)
	if !grantverify.FencingCompiled {
		assert.Contains(t, err.Error(), notYetImplemented)
	}
}

// TestFencing_ExplicitZeroScalarAccepted pins the one difference from when
// the reserved fields were unknown: a fencing_version encoded explicitly as
// 0 decodes as unset, so the strict request check accepts it (it grants
// nothing), while an empty authority_record is still refused on presence.
func TestFencing_ExplicitZeroScalarAccepted(t *testing.T) {
	base := &providerv1.ChallengeRequest{TargetHostId: testHostID, AnswerNonce: bytesOf(1, 16),
		Purpose: providerv1.ChallengePurpose_CHALLENGE_PURPOSE_ATTEST}
	raw, err := proto.Marshal(base)
	require.NoError(t, err)
	raw = protowire.AppendVarint(protowire.AppendTag(raw, 4, protowire.VarintType), 0)
	got := &providerv1.ChallengeRequest{}
	require.NoError(t, proto.Unmarshal(raw, got))
	assert.Zero(t, got.GetFencingVersion())
	require.NoError(t, grantverify.CheckStrictRequest(got))

	raw, err = proto.Marshal(&providerv1.AttestRequest{TargetHostId: testHostID, AnswerNonce: bytesOf(1, 16)})
	require.NoError(t, err)
	raw = protowire.AppendBytes(protowire.AppendTag(raw, 4, protowire.BytesType), nil)
	att := &providerv1.AttestRequest{}
	require.NoError(t, proto.Unmarshal(raw, att))
	assertFencingRefusal(t, grantverify.CheckStrictRequest(att), RuleFencingReserved, "empty authority_record")
}
