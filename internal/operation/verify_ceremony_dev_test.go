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
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/projectbeskar/virtrigaud/internal/operation/grantverify"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// Ceremony records beside version 3 attestation and activation grants
// (guards verify-ceremony-*).

// ceremonyGen is the authority generation of the ceremony tests: a margin
// restore's generation.
const ceremonyGen = 260

// ceremonyIssuer is an issuer carrying both roles, as the ceremony principal
// certifies one.
func ceremonyIssuer(t testing.TB) certOpts {
	t.Helper()
	o := defaultIssuer()
	roles, err := grantverify.IssuerRolePolicies(grantverify.IssuerRoleGrantIssuer, grantverify.IssuerRoleEAL)
	require.NoError(t, err)
	o.policies = roles
	return o
}

// ceremonyPKI is a PKI at ceremonyGen whose issuer carries both roles.
func ceremonyPKI(t testing.TB) *testPKI {
	t.Helper()
	return newTestPKIAt(t, ceremonyGen, ceremonyIssuer(t), defaultLeaf())
}

// ceremonyVerifier verifies for pki at grant version 3.
func ceremonyVerifier(t testing.TB, pki *testPKI) *Verifier {
	t.Helper()
	return fencingVerifier(t, pki)
}

// restoreRecord is a restore record of the test Provider opening incarnation
// ceremonyGen.
func restoreRecord(pki *testPKI) *providerv1.EALRecord {
	g := uint64(ceremonyGen)
	return &providerv1.EALRecord{RecordVersion: AuthorityRecordVersion, InstallId: pki.installID, ProviderUid: testProviderUID,
		Incarnation: g, Seq: 1, PrevDigest: bytesOf(9, 32), Kind: providerv1.EALRecordKind_EAL_RECORD_KIND_CEREMONY,
		AuthorityGeneration: g, TermNonce: bytesOf(3, 16), RequestUid: "req-restore", SpecDigest: bytesOf(4, 32),
		Payload: &providerv1.EALRecord_AuthorityRestore{AuthorityRestore: &providerv1.AuthorityRestore{
			Action: "authority_restore", CounterFloor: g<<40 + 5, OldHead: &providerv1.EALPosition{Generation: 3, Seq: 10},
			OldHeadGeneration: 5,
			IssuerCertDigest:  bytesOf(5, 32),
			AcknowledgedTails: []*providerv1.EALAcknowledgedTail{{Generation: 3, AfterSeq: 10, LastSeq: 13, Seqs: []uint64{11, 13},
				RevokedEnrolmentIds: [][]byte{bytesOf(6, 16)}, AfterGeneration: 5, MaxGeneration: 5}},
		}}}
}

// advanceRecord is a generation advance of the test Provider's log to
// ceremonyGen.
func advanceRecord(pki *testPKI) *providerv1.EALRecord {
	g := uint64(ceremonyGen)
	return &providerv1.EALRecord{RecordVersion: AuthorityRecordVersion, InstallId: pki.installID, ProviderUid: testProviderUID,
		Incarnation: 2, Seq: 40, PrevDigest: bytesOf(9, 32), Kind: providerv1.EALRecordKind_EAL_RECORD_KIND_GENERATION_ADVANCE,
		AuthorityGeneration: g, TermNonce: bytesOf(3, 16),
		Payload: &providerv1.EALRecord_GenerationAdvance{GenerationAdvance: &providerv1.GenerationAdvance{Generation: g,
			Cause: "authority_restore", CauseRequestUid: "req-restore", IssuerCertDigest: bytesOf(5, 32)}}}
}

// sealWith signs m's body with key, naming cert as the signer.
func sealWith(t testing.TB, m *providerv1.EALRecord, key *ecdsa.PrivateKey, certDER []byte) *providerv1.SignedBlob {
	t.Helper()
	body, err := proto.MarshalOptions{Deterministic: true}.Marshal(m)
	require.NoError(t, err)
	in, err := AuthorityRecordSignatureInput(body)
	require.NoError(t, err)
	require.Equal(t, grantverify.CeremonyRecordSignatureInput(body), in, "one framing for the record signer and the verifier")
	d := sha256.Sum256(in)
	sig, err := ecdsa.SignASN1(rand.Reader, key, d[:])
	require.NoError(t, err)
	sig, err = grantverify.NormalizeLowS(sig, elliptic.P256())
	require.NoError(t, err)
	return &providerv1.SignedBlob{Body: body, Signature: sig, SignerCertificate: certDER, BodyType: BodyTypeEALRecord}
}

// seal signs m with pki's issuer.
func seal(t testing.TB, pki *testPKI, m *providerv1.EALRecord) *providerv1.SignedBlob {
	t.Helper()
	return sealWith(t, m, pki.issuerKey, pki.issuer.Raw)
}

// digestOf is the SHA-256 digest of blob's body.
func digestOf(blob *providerv1.SignedBlob) []byte {
	d := sha256.Sum256(blob.GetBody())
	return d[:]
}

// ceremonyAttest is a version 3 attestation at ceremonyGen carrying blob,
// its grant naming digest.
func ceremonyAttest(t testing.TB, pki *testPKI, blob *providerv1.SignedBlob, digest []byte) *providerv1.AttestRequest {
	t.Helper()
	req := attestCall(t, pki, func(b *providerv1.GrantBody) {
		attestV3(b)
		b.AuthorityGeneration, b.CeremonyRecordDigest = ceremonyGen, digest
	})
	req.AuthorityRecord = blob
	return req
}

// TestCeremonyRecord_Verifies: a restore record and a generation advance
// verify beside an attestation, and a restore record beside an activation;
// the verified record carries what the host judges.
func TestCeremonyRecord_Verifies(t *testing.T) {
	pki := ceremonyPKI(t)
	v := ceremonyVerifier(t, pki)
	attest := providerv1.HostAuthority_Attest_FullMethodName

	blob := seal(t, pki, restoreRecord(pki))
	got, err := v.VerifyAuthority(attest, ceremonyAttest(t, pki, blob, digestOf(blob)), nil)
	require.NoError(t, err)
	c := got.Ceremony
	require.NotNil(t, c)
	assert.Equal(t, grantverify.CeremonyRestore, c.Kind)
	assert.Equal(t, digestOf(blob), c.Digest)
	assert.Equal(t, uint64(ceremonyGen), c.Generation)
	assert.Equal(t, "req-restore", c.RequestUID)
	assert.Equal(t, uint64(ceremonyGen)<<40+5, c.CounterFloor)
	assert.False(t, c.VerifiedCurrent)
	require.Len(t, c.Tails, 1)
	assert.Equal(t, []uint64{11, 13}, c.Tails[0].Seqs)
	assert.Equal(t, [][]byte{bytesOf(6, 16)}, c.Tails[0].RevokedEnrolmentIDs)
	assert.Equal(t, uint64(3), c.OldHeadIncarnation)
	assert.Equal(t, uint64(10), c.OldHeadSeq)
	assert.Equal(t, uint64(5), c.OldHeadGeneration, "the old head's authority generation, past its incarnation")
	assert.Equal(t, uint64(5), c.Tails[0].AfterGeneration)
	assert.Equal(t, uint64(5), c.Tails[0].MaxGeneration)

	adv := seal(t, pki, advanceRecord(pki))
	got, err = v.VerifyAuthority(attest, ceremonyAttest(t, pki, adv, digestOf(adv)), nil)
	require.NoError(t, err)
	require.NotNil(t, got.Ceremony)
	assert.Equal(t, grantverify.CeremonyAdvance, got.Ceremony.Kind)
	assert.Equal(t, "req-restore", got.Ceremony.RequestUID)
	assert.Zero(t, got.Ceremony.CounterFloor)

	act := activateCall(t, pki, func(b *providerv1.GrantBody) {
		b.AuthorityGeneration, b.CeremonyRecordDigest = ceremonyGen, digestOf(blob)
	})
	act.AuthorityRecord = blob
	got, err = v.VerifyAuthority(providerv1.HostAuthority_Activate_FullMethodName, act, nil)
	require.NoError(t, err)
	require.NotNil(t, got.Ceremony)

	// No record, no digest: an ordinary grant.
	got, err = v.VerifyAuthority(attest, attestCall(t, pki, func(b *providerv1.GrantBody) {
		attestV3(b)
		b.AuthorityGeneration = ceremonyGen
	}), nil)
	require.NoError(t, err)
	assert.Nil(t, got.Ceremony)
}

// TestCeremonyRecord_Refusals: every rule refuses on its own.
func TestCeremonyRecord_Refusals(t *testing.T) {
	pki := ceremonyPKI(t)
	v := ceremonyVerifier(t, pki)
	attest := providerv1.HostAuthority_Attest_FullMethodName
	refused := func(name string, req *providerv1.AttestRequest) {
		t.Helper()
		_, err := v.VerifyAuthority(attest, req, nil)
		require.Error(t, err, name)
		assert.Equal(t, grantverify.RuleCeremonyRecord, ruleOf(t, err), name)
	}
	blob := seal(t, pki, restoreRecord(pki))

	// Pairing.
	refused("record without digest", ceremonyAttest(t, pki, blob, nil))
	refused("digest without record", ceremonyAttest(t, pki, nil, digestOf(blob)))
	// The digest.
	refused("another record's digest", ceremonyAttest(t, pki, blob, bytesOf(1, 32)))
	// The Provider.
	other := restoreRecord(pki)
	other.ProviderUid = "provider-uid-2"
	o := seal(t, pki, other)
	refused("another Provider", ceremonyAttest(t, pki, o, digestOf(o)))
	// The generation: signed under another, moving to another, opening
	// another incarnation.
	for name, edit := range map[string]func(*providerv1.EALRecord){
		"signed under another generation": func(m *providerv1.EALRecord) { m.AuthorityGeneration = ceremonyGen - 1 },
		"another incarnation":             func(m *providerv1.EALRecord) { m.Incarnation = ceremonyGen - 1 },
		"not sequence 1":                  func(m *providerv1.EALRecord) { m.Seq = 2 },
	} {
		m := restoreRecord(pki)
		edit(m)
		b := seal(t, pki, m)
		refused(name, ceremonyAttest(t, pki, b, digestOf(b)))
	}
	am := advanceRecord(pki)
	am.GetGenerationAdvance().Generation = ceremonyGen - 1
	ab := seal(t, pki, am)
	refused("an advance to another generation", ceremonyAttest(t, pki, ab, digestOf(ab)))
	// The signer: another issuer of the same generation and roles, under
	// the same anchor.
	twinIssuerKey := mustKey(t, elliptic.P256())
	twinOpts := ceremonyIssuer(t)
	twinOpts.uris = pki.issuer.URIs
	twinIssuer := mustCert(t, "twin-issuer", twinOpts, &twinIssuerKey.PublicKey, pki.anchor, pki.anchorKey)
	tb := sealWith(t, restoreRecord(pki), twinIssuerKey, twinIssuer.Raw)
	refused("signed by another issuer", ceremonyAttest(t, pki, tb, digestOf(tb)))
	// The signature.
	bad := proto.CloneOf(blob)
	bad.Signature = append([]byte(nil), blob.GetSignature()...)
	bad.Signature[len(bad.Signature)-1] ^= 0x01
	refused("a broken signature", ceremonyAttest(t, pki, bad, digestOf(bad)))
	// The shape of the acknowledged tails.
	for name, edit := range map[string]func(*providerv1.EALAcknowledgedTail){
		"no keys":        func(tl *providerv1.EALAcknowledgedTail) { tl.Seqs = nil },
		"key past range": func(tl *providerv1.EALAcknowledgedTail) { tl.Seqs = []uint64{11, 12} },
		"empty range":    func(tl *providerv1.EALAcknowledgedTail) { tl.LastSeq, tl.Seqs = 10, []uint64{10} },
		"keys unordered": func(tl *providerv1.EALAcknowledgedTail) { tl.Seqs = []uint64{13, 11, 13} },
		"same incarnation": func(tl *providerv1.EALAcknowledgedTail) {
			tl.Generation = ceremonyGen
		},
	} {
		m := restoreRecord(pki)
		edit(m.GetAuthorityRestore().GetAcknowledgedTails()[0])
		b := seal(t, pki, m)
		refused("tail: "+name, ceremonyAttest(t, pki, b, digestOf(b)))
	}
	// Kinds and payloads that are not a ceremony this build applies.
	for name, edit := range map[string]func(*providerv1.EALRecord){
		"another restore action": func(m *providerv1.EALRecord) { m.GetAuthorityRestore().Action = "wkey_rotate" },
		"a floor in another region": func(m *providerv1.EALRecord) {
			m.GetAuthorityRestore().CounterFloor = 5
		},
		"an old head in the same incarnation": func(m *providerv1.EALRecord) {
			m.GetAuthorityRestore().OldHead.Generation = ceremonyGen
		},
		"no request":             func(m *providerv1.EALRecord) { m.RequestUid = "" },
		"no old head generation": func(m *providerv1.EALRecord) { m.GetAuthorityRestore().OldHeadGeneration = 0 },
		"an old head generation below its incarnation": func(m *providerv1.EALRecord) {
			m.GetAuthorityRestore().OldHeadGeneration = 2
		},
		"an old head generation at the new one": func(m *providerv1.EALRecord) {
			m.GetAuthorityRestore().OldHeadGeneration = ceremonyGen
		},
		"a tail generation at the new one": func(m *providerv1.EALRecord) {
			m.GetAuthorityRestore().GetAcknowledgedTails()[0].MaxGeneration = ceremonyGen
		},
		"a reservation": func(m *providerv1.EALRecord) {
			m.Kind, m.Payload = providerv1.EALRecordKind_EAL_RECORD_KIND_RESERVE, nil
		},
		"another install": func(m *providerv1.EALRecord) { m.InstallId = bytesOf(0xB2, 16) },
		"record version":  func(m *providerv1.EALRecord) { m.RecordVersion = 2 },
	} {
		m := restoreRecord(pki)
		edit(m)
		b := seal(t, pki, m)
		refused(name, ceremonyAttest(t, pki, b, digestOf(b)))
	}
	wrongType := proto.CloneOf(blob)
	wrongType.BodyType = "provider.v1.HostAnswer"
	refused("another body type", ceremonyAttest(t, pki, wrongType, digestOf(wrongType)))
}

// TestCeremonyRecord_IssuerRole: an issuer without the authority log role
// signs no ceremony record a host accepts.
func TestCeremonyRecord_IssuerRole(t *testing.T) {
	pki := newTestPKIAt(t, ceremonyGen, defaultIssuer(), defaultLeaf())
	v := ceremonyVerifier(t, pki)
	blob := seal(t, pki, restoreRecord(pki))
	_, err := v.VerifyAuthority(providerv1.HostAuthority_Attest_FullMethodName, ceremonyAttest(t, pki, blob, digestOf(blob)), nil)
	assert.Equal(t, grantverify.RuleCeremonyRecord, ruleOf(t, err))
}

// TestCeremonyRecord_TailAcknowledgesExactly: a tail acknowledges the keys
// it lists, never a gap between them.
func TestCeremonyRecord_TailAcknowledgesExactly(t *testing.T) {
	tl := grantverify.CeremonyTail{Generation: 3, AfterSeq: 10, LastSeq: 13, Seqs: []uint64{11, 13}}
	assert.True(t, tl.Acknowledges(11))
	assert.True(t, tl.Acknowledges(13))
	assert.False(t, tl.Acknowledges(12), "a gap")
	assert.False(t, tl.Acknowledges(10), "the head itself")
	assert.False(t, tl.Acknowledges(14))
}

// TestCeremonyRecord_Minted: the manager's attestation minter names the
// record's digest, and the minted grant verifies with the record beside it.
func TestCeremonyRecord_Minted(t *testing.T) {
	pki := ceremonyPKI(t)
	v := ceremonyVerifier(t, pki)
	blob := seal(t, pki, advanceRecord(pki))
	raw, err := proto.MarshalOptions{Deterministic: true}.Marshal(blob)
	require.NoError(t, err)
	r := testAttestMint()
	r.IssuedAt = testEpoch
	r.Fencing = &AttestFencing{EALSeq: 3, IssuedFloor: 7, HWAcked: Epoch{Counter: 7, Holder: make([]byte, IDLen)}, CeremonyRecord: raw}
	g, err := MintAttestGrant(context.Background(), pki, r)
	require.NoError(t, err)
	sb, digest, err := CeremonyRecordOf(raw)
	require.NoError(t, err)
	assert.Equal(t, digestOf(blob), digest)
	got, err := v.VerifyAuthority(providerv1.HostAuthority_Attest_FullMethodName, &providerv1.AttestRequest{TargetHostId: testHostID,
		AnswerNonce: bytesOf(0x11, 16), Grant: g, AuthorityRecord: sb}, nil)
	require.NoError(t, err)
	require.NotNil(t, got.Ceremony)
	assert.Equal(t, grantverify.CeremonyAdvance, got.Ceremony.Kind)

	r.Fencing.CeremonyRecord = []byte("not a record")
	_, err = MintAttestGrant(context.Background(), pki, r)
	require.Error(t, err)
}

// TestCeremonyRecord_SiteRestore: a restore record of a site restore
// verifies and is reported as one (guard verify-ceremony-site-restore), so
// the host enters restored mode; an authority restore is not; any other
// restore action is refused.
func TestCeremonyRecord_SiteRestore(t *testing.T) {
	pki := ceremonyPKI(t)
	v := ceremonyVerifier(t, pki)
	attest := providerv1.HostAuthority_Attest_FullMethodName

	plain := seal(t, pki, restoreRecord(pki))
	got, err := v.VerifyAuthority(attest, ceremonyAttest(t, pki, plain, digestOf(plain)), nil)
	require.NoError(t, err)
	assert.False(t, got.Ceremony.SiteRestore)

	m := restoreRecord(pki)
	m.GetAuthorityRestore().Action = "site_restore"
	site := seal(t, pki, m)
	got, err = v.VerifyAuthority(attest, ceremonyAttest(t, pki, site, digestOf(site)), nil)
	require.NoError(t, err)
	require.NotNil(t, got.Ceremony)
	assert.True(t, got.Ceremony.SiteRestore)
	assert.Equal(t, grantverify.CeremonyRestore, got.Ceremony.Kind)

	m = restoreRecord(pki)
	m.GetAuthorityRestore().Action = "clock_floor_reset"
	other := seal(t, pki, m)
	_, err = v.VerifyAuthority(attest, ceremonyAttest(t, pki, other, digestOf(other)), nil)
	require.Error(t, err)
}
