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
	"crypto/elliptic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/projectbeskar/virtrigaud/internal/operation/grantverify"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// Administrative grants at grant version 3 (guards verify-admin-*).

const (
	adminMethod    = providerv1.HostAuthority_Admin_FullMethodName
	adminRequestID = "req-admin"
	adminCounter   = 9
)

var (
	adminStore = bytesOf(0x5E, IDLen)
	adminSpec  = bytesOf(0x5D, 32)
)

// adminBody is a valid quarantine body at ceremonyGen.
func adminBody(pki *testPKI) *providerv1.GrantBody {
	return &providerv1.GrantBody{
		GrantVersion: grantverify.FencingGrantVersion, GrantKind: providerv1.GrantKind_GRANT_KIND_ADMIN,
		InstallId: pki.installID, ProviderUid: testProviderUID, HostId: testHostID, EnrolmentId: testEnrolment,
		AuthorityGeneration: ceremonyGen, Epoch: &providerv1.Epoch{Counter: adminCounter, Holder: bytesOf(0xC9, IDLen)},
		TargetNamespace: "tenant-a", RequestUid: adminRequestID, Action: grantverify.AdminActionQuarantine,
		SpecDigest: adminSpec, SingleUseNonce: bytesOf(0x24, IDLen),
		Precondition: &providerv1.GrantPrecondition{StoreId: adminStore}, EalSeq: 7,
		IssuedAt: timestamppb.New(testEpoch), NotAfter: timestamppb.New(testEpoch.Add(DefaultGrantLifetime)),
	}
}

// jumpRecord is the host action record of a jump approval of the test host
// to adminCounter.
func jumpRecord(pki *testPKI) *providerv1.EALRecord {
	return &providerv1.EALRecord{RecordVersion: AuthorityRecordVersion, InstallId: pki.installID, ProviderUid: testProviderUID,
		Incarnation: ceremonyGen, Seq: 7, PrevDigest: bytesOf(9, 32), Kind: providerv1.EALRecordKind_EAL_RECORD_KIND_HOST_ACTION,
		AuthorityGeneration: ceremonyGen, TermNonce: bytesOf(3, 16), HostId: testHostID, EnrolmentId: testEnrolment,
		RequestUid: adminRequestID, SpecDigest: adminSpec,
		Payload: &providerv1.EALRecord_HostAction{HostAction: &providerv1.HostAction{Action: grantverify.AdminActionJumpApproval,
			StoreId: adminStore, TargetCounter: adminCounter}}}
}

// adminCall signs adminBody edited by edit as an AdminRequest carrying blob.
func adminCall(t testing.TB, pki *testPKI, blob *providerv1.SignedBlob, edit func(*providerv1.GrantBody)) *providerv1.AdminRequest {
	t.Helper()
	b := adminBody(pki)
	if edit != nil {
		edit(b)
	}
	return &providerv1.AdminRequest{TargetHostId: testHostID, AnswerNonce: bytesOf(0x11, 16), Grant: signBody(t, pki, b),
		AuthorityRecord: blob}
}

// jumpCall is a jump approval naming and carrying blob.
func jumpCall(t testing.TB, pki *testPKI, blob *providerv1.SignedBlob, edit func(*providerv1.GrantBody)) *providerv1.AdminRequest {
	t.Helper()
	return adminCall(t, pki, blob, func(b *providerv1.GrantBody) {
		b.Action, b.CeremonyRecordDigest = grantverify.AdminActionJumpApproval, digestOf(blob)
		if edit != nil {
			edit(b)
		}
	})
}

// TestAdminGrant_Verifies: a quarantine and a jump approval verify, and the
// verified grant carries what the host acts on.
func TestAdminGrant_Verifies(t *testing.T) {
	pki := ceremonyPKI(t)
	v := ceremonyVerifier(t, pki)
	got, err := v.VerifyAuthority(adminMethod, adminCall(t, pki, nil, nil), nil)
	require.NoError(t, err)
	a := got.Admin
	require.NotNil(t, a)
	assert.Equal(t, grantverify.AdminActionQuarantine, a.Action)
	assert.Equal(t, adminRequestID, a.RequestUID)
	assert.Equal(t, adminSpec, a.SpecDigest)
	assert.Equal(t, adminStore, a.StoreID)
	assert.Equal(t, bytesOf(0x24, IDLen), a.SingleUseNonce)
	assert.Zero(t, a.TargetCounter)
	assert.Nil(t, a.RecordDigest)
	assert.Nil(t, got.Ceremony)

	blob := seal(t, pki, jumpRecord(pki))
	got, err = v.VerifyAuthority(adminMethod, jumpCall(t, pki, blob, nil), nil)
	require.NoError(t, err)
	require.NotNil(t, got.Admin)
	assert.Equal(t, grantverify.AdminActionJumpApproval, got.Admin.Action)
	assert.Equal(t, uint64(adminCounter), got.Admin.TargetCounter)
	assert.Equal(t, digestOf(blob), got.Admin.RecordDigest)

	// The request shape is served at version 3 and reserved below it.
	require.NoError(t, grantverify.CheckStrictRequestAt(jumpCall(t, pki, blob, nil), grantverify.FencingGrantVersion))
	assert.Equal(t, RuleFencingReserved, ruleOf(t, grantverify.CheckStrictRequestAt(jumpCall(t, pki, blob, nil), LedgerGrantVersion)))
}

// TestAdminGrant_BodyRefusals: every body rule refuses on its own.
func TestAdminGrant_BodyRefusals(t *testing.T) {
	pki := ceremonyPKI(t)
	v := ceremonyVerifier(t, pki)
	for name, tc := range map[string]struct {
		edit func(*providerv1.GrantBody)
		rule Rule
	}{
		"no namespace":          {func(b *providerv1.GrantBody) { b.TargetNamespace = "" }, RuleMalformedField},
		"long namespace":        {func(b *providerv1.GrantBody) { b.TargetNamespace = string(bytesOf('a', 64)) }, RuleMalformedField},
		"no request uid":        {func(b *providerv1.GrantBody) { b.RequestUid = "" }, RuleMalformedField},
		"long request uid":      {func(b *providerv1.GrantBody) { b.RequestUid = string(bytesOf('u', 254)) }, RuleMalformedField},
		"unknown action":        {func(b *providerv1.GrantBody) { b.Action = "fence" }, RuleFieldNotForKind},
		"short spec digest":     {func(b *providerv1.GrantBody) { b.SpecDigest = bytesOf(1, 31) }, RuleMalformedField},
		"no nonce":              {func(b *providerv1.GrantBody) { b.SingleUseNonce = nil }, RuleMalformedField},
		"short nonce":           {func(b *providerv1.GrantBody) { b.SingleUseNonce = bytesOf(1, 15) }, RuleMalformedField},
		"no log position":       {func(b *providerv1.GrantBody) { b.EalSeq = 0 }, RuleCounterZero},
		"no precondition":       {func(b *providerv1.GrantBody) { b.Precondition = nil }, RuleMalformedField},
		"short store":           {func(b *providerv1.GrantBody) { b.Precondition.StoreId = bytesOf(1, 15) }, RuleMalformedField},
		"precondition seq":      {func(b *providerv1.GrantBody) { b.Precondition.Seq = 3 }, RuleFieldNotForKind},
		"precondition head":     {func(b *providerv1.GrantBody) { b.Precondition.Head = bytesOf(1, 32) }, RuleFieldNotForKind},
		"precondition quarant.": {func(b *providerv1.GrantBody) { b.Precondition.QuarantineId = bytesOf(1, 16) }, RuleFieldNotForKind},
		"precondition clock":    {func(b *providerv1.GrantBody) { b.Precondition.ClockFloor = timestamppb.New(testEpoch) }, RuleFieldNotForKind},
		"quarantine with digest": {func(b *providerv1.GrantBody) { b.CeremonyRecordDigest = bytesOf(1, 32) },
			RuleFieldNotForKind},
		"jump without digest":  {func(b *providerv1.GrantBody) { b.Action = grantverify.AdminActionJumpApproval }, grantverify.RuleAdminRecord},
		"operation field":      {func(b *providerv1.GrantBody) { b.Attempt = 1 }, RuleFieldNotForKind},
		"reset floor":          {func(b *providerv1.GrantBody) { b.ResetFloor = timestamppb.New(testEpoch) }, RuleFieldNotForKind},
		"attestation id":       {func(b *providerv1.GrantBody) { b.AttestationId = bytesOf(1, 16) }, RuleFieldNotForKind},
		"issued floor":         {func(b *providerv1.GrantBody) { b.IssuedFloor = 4 }, RuleFieldNotForKind},
		"ledger":               {func(b *providerv1.GrantBody) { b.Ledger = &providerv1.LedgerPosition{} }, RuleFieldNotForKind},
		"zero holder":          {func(b *providerv1.GrantBody) { b.Epoch.Holder = make([]byte, IDLen) }, RuleMalformedField},
		"another kind of body": {func(b *providerv1.GrantBody) { b.GrantKind = providerv1.GrantKind_GRANT_KIND_ACTIVATE }, RuleGrantKind},
	} {
		_, err := v.VerifyAuthority(adminMethod, adminCall(t, pki, nil, tc.edit), nil)
		require.Error(t, err, name)
		assert.Equal(t, tc.rule, ruleOf(t, err), name)
	}
}

// TestAdminGrant_RecordRefusals: every rule of the host action record
// refuses on its own.
func TestAdminGrant_RecordRefusals(t *testing.T) {
	pki := ceremonyPKI(t)
	v := ceremonyVerifier(t, pki)
	refused := func(name string, req *providerv1.AdminRequest) {
		t.Helper()
		_, err := v.VerifyAuthority(adminMethod, req, nil)
		require.Error(t, err, name)
		assert.Equal(t, grantverify.RuleAdminRecord, ruleOf(t, err), name)
	}
	blob := seal(t, pki, jumpRecord(pki))
	// Pairing.
	refused("a quarantine carrying a record", adminCall(t, pki, blob, nil))
	noRecord := jumpCall(t, pki, blob, nil)
	noRecord.AuthorityRecord = nil
	refused("a digest without the record", noRecord)
	refused("another record's digest", jumpCall(t, pki, blob, func(b *providerv1.GrantBody) { b.CeremonyRecordDigest = bytesOf(1, 32) }))
	wrongType := proto.CloneOf(blob)
	wrongType.BodyType = "provider.v1.Other"
	refused("another body type", jumpCall(t, pki, wrongType, nil))
	// The signer and signature.
	twinKey := mustKey(t, elliptic.P256())
	twinOpts := ceremonyIssuer(t)
	twinOpts.uris = pki.issuer.URIs
	twin := mustCert(t, "twin-issuer", twinOpts, &twinKey.PublicKey, pki.anchor, pki.anchorKey)
	tb := sealWith(t, jumpRecord(pki), twinKey, twin.Raw)
	refused("signed by another issuer", jumpCall(t, pki, tb, nil))
	bad := proto.CloneOf(blob)
	bad.Signature = append([]byte(nil), blob.GetSignature()...)
	bad.Signature[len(bad.Signature)-1] ^= 0x01
	refused("a broken signature", jumpCall(t, pki, bad, nil))
	// The record's content.
	for name, edit := range map[string]func(*providerv1.EALRecord){
		"another version":      func(m *providerv1.EALRecord) { m.RecordVersion = 2 },
		"another installation": func(m *providerv1.EALRecord) { m.InstallId = bytesOf(1, 16) },
		"another Provider":     func(m *providerv1.EALRecord) { m.ProviderUid = "provider-uid-2" },
		"another generation":   func(m *providerv1.EALRecord) { m.AuthorityGeneration = ceremonyGen - 1 },
		"another kind":         func(m *providerv1.EALRecord) { m.Kind = providerv1.EALRecordKind_EAL_RECORD_KIND_REENROL },
		"another action":       func(m *providerv1.EALRecord) { m.GetHostAction().Action = grantverify.AdminActionQuarantine },
		"no payload": func(m *providerv1.EALRecord) {
			m.Payload = nil
		},
		"another host":           func(m *providerv1.EALRecord) { m.HostId = "host-b" },
		"another enrolment":      func(m *providerv1.EALRecord) { m.EnrolmentId = bytesOf(2, 16) },
		"another request":        func(m *providerv1.EALRecord) { m.RequestUid = "req-other" },
		"another spec digest":    func(m *providerv1.EALRecord) { m.SpecDigest = bytesOf(2, 32) },
		"another store":          func(m *providerv1.EALRecord) { m.GetHostAction().StoreId = bytesOf(2, 16) },
		"another target counter": func(m *providerv1.EALRecord) { m.GetHostAction().TargetCounter = adminCounter + 1 },
	} {
		m := jumpRecord(pki)
		edit(m)
		b := seal(t, pki, m)
		refused(name, jumpCall(t, pki, b, nil))
	}
}

// TestAdminGrant_Mint: a minted quarantine and a minted jump approval verify,
// each with a fresh nonce; a malformed request is refused by the minter.
func TestAdminGrant_Mint(t *testing.T) {
	ctx := context.Background()
	pki := ceremonyPKI(t)
	v := ceremonyVerifier(t, pki)
	r := AdminMintRequest{ProviderUID: testProviderUID, TargetNamespace: "tenant-a", HostID: testHostID, EnrolmentID: testEnrolment,
		Epoch: Epoch{Counter: adminCounter, Holder: bytesOf(0xC9, IDLen)}, EALSeq: 7, Action: grantverify.AdminActionQuarantine,
		RequestUID: adminRequestID, SpecDigest: adminSpec, StoreID: adminStore, IssuedAt: testEpoch}
	g1, err := MintAdminGrant(ctx, pki, r)
	require.NoError(t, err)
	got, err := v.VerifyAuthority(adminMethod, &providerv1.AdminRequest{TargetHostId: testHostID, AnswerNonce: bytesOf(1, 16), Grant: g1}, nil)
	require.NoError(t, err)
	g2, err := MintAdminGrant(ctx, pki, r)
	require.NoError(t, err)
	got2, err := v.VerifyAuthority(adminMethod, &providerv1.AdminRequest{TargetHostId: testHostID, AnswerNonce: bytesOf(1, 16), Grant: g2}, nil)
	require.NoError(t, err)
	assert.NotEqual(t, got.Admin.SingleUseNonce, got2.Admin.SingleUseNonce, "each grant draws its own nonce")

	blob := seal(t, pki, jumpRecord(pki))
	j := r
	j.Action, j.RecordDigest = grantverify.AdminActionJumpApproval, digestOf(blob)
	g3, err := MintAdminGrant(ctx, pki, j)
	require.NoError(t, err)
	got, err = v.VerifyAuthority(adminMethod, &providerv1.AdminRequest{TargetHostId: testHostID, AnswerNonce: bytesOf(1, 16), Grant: g3,
		AuthorityRecord: blob}, nil)
	require.NoError(t, err)
	assert.Equal(t, uint64(adminCounter), got.Admin.TargetCounter)

	bad := r
	bad.StoreID = nil
	_, err = MintAdminGrant(ctx, pki, bad)
	require.Error(t, err, "a grant without a store")
	_, err = MintAdminGrant(ctx, nil, r)
	require.ErrorIs(t, err, ErrNoSigner)
}
