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
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"errors"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/projectbeskar/virtrigaud/internal/operation/grantverify"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// The RESET grant of a clock-floor reset: minted by the reset custody from
// the stored reset record only, verified at the host against its reset
// pins, the record's authority and every shared field (guards
// verify-reset-*).

// resetGen is the batch generation of the reset tests.
const resetGen = 5

// The reset tests' times: the custody's authenticated time, the poisoned
// floor the host reported, and the host's clocks at verification.
var (
	resetCustody = testEpoch
	resetPre     = testEpoch.Add(30 * 24 * time.Hour)
	resetWall    = testEpoch.Add(2 * time.Minute)
	resetFeff    = resetPre.Add(2 * time.Minute)
)

// resetFixture is a reset record of generation resetGen signed by pki's
// issuer (both roles), and a development reset issuer.
type resetFixture struct {
	pki    *testPKI
	issuer *DevResetIssuer
	rec    *providerv1.EALRecord
}

// newResetFixture builds the fixture.
func newResetFixture(t testing.TB) *resetFixture {
	t.Helper()
	pki := newTestPKIAt(t, resetGen, ceremonyIssuer(t), defaultLeaf())
	pem, err := GenerateResetIssuer(testEpoch)
	require.NoError(t, err)
	issuer, err := ParseResetIssuer(pem)
	require.NoError(t, err)
	d := sha256.Sum256(pki.issuer.Raw)
	rec := &providerv1.EALRecord{RecordVersion: AuthorityRecordVersion, InstallId: pki.installID, ProviderUid: testProviderUID,
		Incarnation: 1, Seq: 12, PrevDigest: bytesOf(9, 32), Kind: providerv1.EALRecordKind_EAL_RECORD_KIND_CEREMONY,
		AuthorityGeneration: resetGen, TermNonce: bytesOf(3, 16), HostId: testHostID, EnrolmentId: testEnrolment,
		RequestUid: "req-reset", SpecDigest: bytesOf(4, 32),
		Approvals: []*providerv1.EALApproval{
			{ApprovalUid: "req-reset", ApprovalDigest: bytesOf(4, 32), IdentityDigest: bytesOf(0x0A, 32)},
			{ApprovalUid: "appr", ApprovalDigest: bytesOf(5, 32), IdentityDigest: bytesOf(0x0B, 32)}},
		Payload: &providerv1.EALRecord_ClockFloorReset{ClockFloorReset: &providerv1.ClockFloorReset{
			ChallengeNonce: bytesOf(0xC1, 16), PreconditionFloor: timestamppb.New(resetPre),
			ResetFloor: timestamppb.New(resetCustody), GenerationFloor: resetGen - 1, CustodySource: "hsm-b,roughtime-a",
			IssuerCertDigest: d[:], CustodySourceKeyDigests: [][]byte{bytesOf(0xD1, 32), bytesOf(0xD2, 32)}}}}
	return &resetFixture{pki: pki, issuer: issuer, rec: rec}
}

// sealed is the stored form of m signed by the fixture's authority issuer.
func (f *resetFixture) sealed(t testing.TB, m *providerv1.EALRecord) (*providerv1.SignedBlob, []byte) {
	t.Helper()
	blob := seal(t, f.pki, m)
	raw, err := proto.MarshalOptions{Deterministic: true}.Marshal(blob)
	require.NoError(t, err)
	return blob, raw
}

// mint mints the RESET grant of m.
func (f *resetFixture) mint(t testing.TB, m *providerv1.EALRecord) (*providerv1.AdminRequest, error) {
	t.Helper()
	blob, raw := f.sealed(t, m)
	g, err := MintResetGrant(context.Background(), f.issuer, ResetMintRequest{Record: raw, TargetNamespace: "tenant",
		Epoch: Epoch{Counter: 7, Holder: bytesOf(0x77, 16)}, HostWall: resetCustody.Add(time.Minute), CustodyTime: resetCustody})
	if err != nil {
		return nil, err
	}
	return &providerv1.AdminRequest{TargetHostId: testHostID, AnswerNonce: bytesOf(1, 16), Grant: g, AuthorityRecord: blob}, nil
}

// config is the host's verification of the fixture's grants.
func (f *resetFixture) config() grantverify.ResetVerifyConfig {
	return grantverify.ResetVerifyConfig{InstallID: f.pki.installID, ProviderUID: testProviderUID, HostID: testHostID,
		EnrolmentID: testEnrolment, Anchors: []*x509.Certificate{f.pki.anchor},
		ResetPins: []grantverify.ClockPin{{Key: f.issuer.IssuerPin(), NotAfter: testEpoch.Add(300 * 24 * time.Hour)}},
		Wall:      resetWall}
}

// verifyAt verifies req with cfg and then its leaf window at the host's
// floor feff, as a host about to apply it does.
func verifyAt(req *providerv1.AdminRequest, cfg grantverify.ResetVerifyConfig, feff time.Time) (*grantverify.VerifiedReset, error) {
	v, err := grantverify.VerifyReset(req, cfg)
	if err != nil {
		return nil, err
	}
	if r := grantverify.CheckResetWindow(v, feff); r != nil {
		return nil, r
	}
	return v, nil
}

// resign replaces req's grant with one whose body edit changed, signed by
// issuer over the window [nb, na].
func resign(t testing.TB, issuer *DevResetIssuer, req *providerv1.AdminRequest, nb, na time.Time, edit func(*providerv1.GrantBody)) {
	t.Helper()
	b := &providerv1.GrantBody{}
	require.NoError(t, proto.Unmarshal(req.GetGrant().GetBody(), b))
	if edit != nil {
		edit(b)
	}
	raw, err := proto.MarshalOptions{Deterministic: true}.Marshal(b)
	require.NoError(t, err)
	sig, err := issuer.SignReset(context.Background(), raw, nb, na)
	require.NoError(t, err)
	req.Grant = &providerv1.OperationGrant{Body: raw, Signature: sig.Signature, SignerCertChain: sig.Chain}
}

// TestReset_MintsAndVerifies: a RESET grant minted from the stored record
// verifies at the host and carries the record's fields.
func TestReset_MintsAndVerifies(t *testing.T) {
	f := newResetFixture(t)
	req, err := f.mint(t, f.rec)
	require.NoError(t, err)
	got, err := verifyAt(req, f.config(), resetFeff)
	require.NoError(t, err)
	assert.Equal(t, "req-reset", got.RequestUID)
	assert.Equal(t, uint64(resetGen), got.Generation)
	assert.Equal(t, uint64(resetGen-1), got.GenerationFloor)
	assert.Equal(t, uint64(12), got.EALSeq)
	assert.Equal(t, bytesOf(0xC1, 16), got.ChallengeNonce)
	assert.True(t, got.PreconditionFloor.Equal(resetPre))
	assert.True(t, got.ResetFloor.Equal(resetCustody))
	assert.Equal(t, []string{"hsm-b", "roughtime-a"}, got.CustodySources)
	assert.Equal(t, [][]byte{bytesOf(0xD1, 32), bytesOf(0xD2, 32)}, got.CustodyKeyDigests)
	assert.Equal(t, digestOf(req.GetAuthorityRecord()), got.RecordDigest)
	assert.Equal(t, grantverify.AdminActionClockFloorReset, got.Body.GetAction())
	assert.Equal(t, "tenant", got.Body.GetTargetNamespace())

	leaf, err := x509.ParseCertificate(req.GetGrant().GetSignerCertChain()[0])
	require.NoError(t, err)
	nb, na := ResetWindow(resetPre, resetCustody)
	assert.True(t, leaf.NotBefore.Equal(nb.Truncate(time.Second)) && leaf.NotAfter.Equal(na.Truncate(time.Second)),
		"the leaf's window is the reported floor plus or minus min(1 h, half the lead)")
	assert.Equal(t, 2*time.Hour, na.Sub(nb))

	// The ordinary verifier refuses the RESET grant: its action is not one
	// an authority-signed administrative grant may carry, and its chain
	// does not reach a grant anchor.
	v := fencingVerifier(t, f.pki)
	_, err = v.VerifyAuthority(providerv1.HostAuthority_Admin_FullMethodName, req, nil)
	require.Error(t, err)
}

// TestReset_CustodyPolicy: the reset custody mints nothing for a floor less
// than two epsilons ahead of its time, a host wall clock that disagrees
// with its time, a reset floor after its time, or a record that is not a
// clock-floor reset; and nothing without a reset signer.
func TestReset_CustodyPolicy(t *testing.T) {
	f := newResetFixture(t)
	_, raw := f.sealed(t, f.rec)
	base := ResetMintRequest{Record: raw, TargetNamespace: "tenant", Epoch: Epoch{Counter: 7, Holder: bytesOf(0x77, 16)},
		HostWall: resetCustody, CustodyTime: resetCustody}
	for name, edit := range map[string]func(*ResetMintRequest){
		"floor barely ahead":  func(r *ResetMintRequest) { r.CustodyTime, r.HostWall = resetPre.Add(-ResetEpsilon), resetPre },
		"host wall disagrees": func(r *ResetMintRequest) { r.HostWall = resetCustody.Add(ResetEpsilon + time.Second) },
		"reset floor later":   func(r *ResetMintRequest) { r.CustodyTime, r.HostWall = resetCustody.Add(-time.Minute), resetCustody },
	} {
		t.Run(name, func(t *testing.T) {
			r := base
			edit(&r)
			_, err := MintResetGrant(context.Background(), f.issuer, r)
			require.ErrorIs(t, err, ErrResetPolicy)
		})
	}
	other := proto.CloneOf(f.rec)
	other.Kind = providerv1.EALRecordKind_EAL_RECORD_KIND_HOST_ACTION
	other.Payload = &providerv1.EALRecord_HostAction{HostAction: &providerv1.HostAction{Action: "quarantine", StoreId: bytesOf(1, 16)}}
	_, rawOther := f.sealed(t, other)
	r := base
	r.Record = rawOther
	_, err := MintResetGrant(context.Background(), f.issuer, r)
	require.ErrorContains(t, err, "not a clock-floor reset record")
	_, err = MintResetGrant(context.Background(), nil, base)
	require.ErrorIs(t, err, ErrNoSigner)
}

// TestReset_HostRefusals: every check of the host's verification refuses
// on its own.
func TestReset_HostRefusals(t *testing.T) {
	f := newResetFixture(t)
	nb, na := ResetWindow(resetPre, resetCustody)
	other := newResetFixture(t)
	for name, tc := range map[string]struct {
		rec  func(*providerv1.EALRecord)
		req  func(*testing.T, *providerv1.AdminRequest)
		cfg  func(*grantverify.ResetVerifyConfig)
		feff time.Time
		rule grantverify.Rule
	}{
		"unpinned issuer": {cfg: func(c *grantverify.ResetVerifyConfig) { c.ResetPins[0].Key = bytesOf(1, 32) },
			rule: grantverify.RuleReset},
		"pin out of its cryptoperiod": {cfg: func(c *grantverify.ResetVerifyConfig) { c.ResetPins[0].NotAfter = resetWall },
			rule: grantverify.RuleReset},
		"floor outside the leaf window": {feff: resetPre.Add(2 * time.Hour), rule: grantverify.RuleReset},
		"leaf valid at the reset floor": {req: func(t *testing.T, r *providerv1.AdminRequest) {
			resign(t, f.issuer, r, resetCustody.Add(-time.Minute), resetCustody.Add(time.Hour), nil)
		}, feff: resetCustody.Add(30 * time.Minute), rule: grantverify.RuleReset},
		"another issuer's leaf": {req: func(t *testing.T, r *providerv1.AdminRequest) {
			resign(t, other.issuer, r, nb, na, nil)
		}, rule: grantverify.RuleReset},
		"expired at the host wall": {cfg: func(c *grantverify.ResetVerifyConfig) { c.Wall = resetCustody.Add(time.Hour) },
			rule: grantverify.RuleValidity},
		"another host": {cfg: func(c *grantverify.ResetVerifyConfig) { c.HostID = "host-b" }, rule: grantverify.RuleBinding},
		"another record": {req: func(t *testing.T, r *providerv1.AdminRequest) {
			m := proto.CloneOf(f.rec)
			m.PrevDigest = bytesOf(8, 32)
			r.AuthorityRecord, _ = f.sealed(t, m)
		}, rule: grantverify.RuleReset},
		"record signed by another generation's authority": {req: func(t *testing.T, r *providerv1.AdminRequest) {
			o := ceremonyIssuer(t)
			u, err := AuthorityIssuerURI(testTrustDomain, f.pki.installID, resetGen+1)
			require.NoError(t, err)
			o.uris = []*url.URL{u}
			key := mustKey(t, elliptic.P256())
			cert := mustCert(t, "test-issuer-6", o, &key.PublicKey, f.pki.anchor, f.pki.anchorKey)
			blob := sealWith(t, namingSigner(f.rec, cert), key, cert.Raw)
			r.AuthorityRecord = blob
			resign(t, f.issuer, r, nb, na, func(b *providerv1.GrantBody) { b.CeremonyRecordDigest = digestOf(blob) })
		}, rule: grantverify.RuleReset},
		"record signed by an issuer of no pinned anchor": {req: func(t *testing.T, r *providerv1.AdminRequest) {
			blob := seal(t, other.pki, namingSigner(f.rec, other.pki.issuer))
			r.AuthorityRecord = blob
			resign(t, f.issuer, r, nb, na, func(b *providerv1.GrantBody) { b.CeremonyRecordDigest = digestOf(blob) })
		}, rule: grantverify.RuleReset},
		"generation floor not one below": {rec: func(m *providerv1.EALRecord) {
			m.GetClockFloorReset().GenerationFloor = resetGen - 2
		}, rule: grantverify.RuleReset},
		"record of another host": {req: func(t *testing.T, r *providerv1.AdminRequest) {
			m := proto.CloneOf(f.rec)
			m.HostId = "host-b"
			blob, _ := f.sealed(t, m)
			r.AuthorityRecord = blob
			resign(t, f.issuer, r, nb, na, func(b *providerv1.GrantBody) { b.CeremonyRecordDigest = digestOf(blob) })
		}, rule: grantverify.RuleReset},
		"record of another challenge": {req: func(t *testing.T, r *providerv1.AdminRequest) {
			m := proto.CloneOf(f.rec)
			m.GetClockFloorReset().ChallengeNonce = bytesOf(0xC2, 16)
			blob, _ := f.sealed(t, m)
			r.AuthorityRecord = blob
			resign(t, f.issuer, r, nb, na, func(b *providerv1.GrantBody) { b.CeremonyRecordDigest = digestOf(blob) })
		}, rule: grantverify.RuleReset},
		"one approver": {rec: func(m *providerv1.EALRecord) {
			m.Approvals[1].IdentityDigest = m.Approvals[0].IdentityDigest
		}, rule: grantverify.RuleReset},
		"malformed custody source": {rec: func(m *providerv1.EALRecord) {
			m.GetClockFloorReset().CustodySource = "a,a"
		}, rule: grantverify.RuleReset},
		"no custody source key digests": {rec: func(m *providerv1.EALRecord) {
			m.GetClockFloorReset().CustodySourceKeyDigests = nil
		}, rule: grantverify.RuleReset},
		"one key digest for two custody sources": {rec: func(m *providerv1.EALRecord) {
			m.GetClockFloorReset().CustodySourceKeyDigests = [][]byte{bytesOf(0xD1, 32)}
		}, rule: grantverify.RuleReset},
		"one key for two custody sources": {rec: func(m *providerv1.EALRecord) {
			m.GetClockFloorReset().CustodySourceKeyDigests = [][]byte{bytesOf(0xD1, 32), bytesOf(0xD1, 32)}
		}, rule: grantverify.RuleReset},
		"a short key digest": {rec: func(m *providerv1.EALRecord) {
			m.GetClockFloorReset().CustodySourceKeyDigests = [][]byte{bytesOf(0xD1, 32), bytesOf(0xD2, 31)}
		}, rule: grantverify.RuleReset},
		"no record": {req: func(_ *testing.T, r *providerv1.AdminRequest) { r.AuthorityRecord = nil }, rule: grantverify.RuleReset},
	} {
		t.Run(name, func(t *testing.T) {
			m := proto.CloneOf(f.rec)
			if tc.rec != nil {
				tc.rec(m)
			}
			req, err := f.mint(t, m)
			require.NoError(t, err)
			if tc.req != nil {
				tc.req(t, req)
			}
			cfg := f.config()
			if tc.cfg != nil {
				tc.cfg(&cfg)
			}
			feff := resetFeff
			if !tc.feff.IsZero() {
				feff = tc.feff
			}
			_, err = verifyAt(req, cfg, feff)
			r, ok := grantverify.AsRefusal(err)
			require.True(t, ok, "%v", err)
			assert.Equal(t, tc.rule, r.Rule, r.Error())
		})
	}
}

// TestReset_BodyRules: the body rules of a RESET grant (guard
// verify-reset-body-floor-below).
func TestReset_BodyRules(t *testing.T) {
	f := newResetFixture(t)
	req, err := f.mint(t, f.rec)
	require.NoError(t, err)
	body := func() *providerv1.GrantBody {
		b := &providerv1.GrantBody{}
		require.NoError(t, proto.Unmarshal(req.GetGrant().GetBody(), b))
		return b
	}
	require.Nil(t, grantverify.CheckResetBody(body()))
	for name, edit := range map[string]func(*providerv1.GrantBody){
		"reset floor not below": func(b *providerv1.GrantBody) { b.ResetFloor = b.GetPrecondition().GetClockFloor() },
		"no precondition floor": func(b *providerv1.GrantBody) { b.Precondition = &providerv1.GrantPrecondition{} },
		"a store precondition": func(b *providerv1.GrantBody) {
			b.Precondition.StoreId = bytesOf(1, 16)
		},
		"no record digest":  func(b *providerv1.GrantBody) { b.CeremonyRecordDigest = nil },
		"no eal_seq":        func(b *providerv1.GrantBody) { b.EalSeq = 0 },
		"another action":    func(b *providerv1.GrantBody) { b.Action = grantverify.AdminActionQuarantine },
		"too long":          func(b *providerv1.GrantBody) { b.NotAfter = timestamppb.New(b.GetIssuedAt().AsTime().Add(time.Hour)) },
		"an attestation id": func(b *providerv1.GrantBody) { b.AttestationId = bytesOf(1, 16) },
	} {
		t.Run(name, func(t *testing.T) {
			b := body()
			edit(b)
			assert.NotNil(t, grantverify.CheckResetBody(b))
		})
	}
}

// TestReset_OrdinaryChainWithResetKey: an ordinary grant whose chain
// carries a pinned reset issuer's key is refused (guard
// verify-reset-key-refused).
func TestReset_OrdinaryChainWithResetKey(t *testing.T) {
	pki := newTestPKIAt(t, 1, defaultIssuer(), defaultLeaf())
	cfg := VerifierConfig{Anchors: []*x509.Certificate{pki.anchor}, InstallID: pki.installID, ProviderUID: testProviderUID,
		HostID: testHostID, EnrolmentID: testEnrolment, Now: func() time.Time { return testEpoch },
		GrantVersion: grantverify.FencingGrantVersion}
	call := attestCall(t, pki, attestV3)
	v, err := NewVerifier(cfg)
	require.NoError(t, err)
	_, err = v.VerifyAuthority(providerv1.HostAuthority_Attest_FullMethodName, call, nil)
	require.NoError(t, err, "verifies without the pin")
	cfg.ResetPins = []grantverify.ClockPin{{Key: grantverify.SPKIDigest(pki.issuer), NotAfter: testEpoch}}
	v, err = NewVerifier(cfg)
	require.NoError(t, err)
	_, err = v.VerifyAuthority(providerv1.HostAuthority_Attest_FullMethodName, call, nil)
	r, ok := grantverify.AsRefusal(err)
	require.True(t, ok, "%v", err)
	assert.Equal(t, grantverify.RuleChain, r.Rule)
	assert.True(t, errors.Is(err, err))
}

// TestReset_ResetIssuerFile: a development reset issuer file round-trips,
// and a file with the wrong blocks is refused.
func TestReset_ResetIssuerFile(t *testing.T) {
	pem, err := GenerateResetIssuer(testEpoch)
	require.NoError(t, err)
	r, err := ParseResetIssuer(pem)
	require.NoError(t, err)
	assert.Len(t, r.IssuerPin(), grantverify.ClockPinKeyLen)
	assert.True(t, r.Certificate().IsCA)
	_, err = ParseResetIssuer(append(append([]byte(nil), pem...), pem...))
	require.Error(t, err, "repeated blocks")
	_, err = ParseResetIssuer(pem[:len(pem)/2])
	require.Error(t, err)
	_, err = r.SignReset(context.Background(), []byte("x"), testEpoch, testEpoch.Add(3*time.Hour))
	require.Error(t, err, "a window above two hours")
}

// namingSigner is a copy of m naming signer as its issuer certificate.
func namingSigner(m *providerv1.EALRecord, signer *x509.Certificate) *providerv1.EALRecord {
	c := proto.CloneOf(m)
	d := sha256.Sum256(signer.Raw)
	c.GetClockFloorReset().IssuerCertDigest = d[:]
	return c
}

// TestTimeProof_Verifies: a time proof verifies against the pinned source
// key for the challenge it names, and every other proof is refused.
func TestTimeProof_Verifies(t *testing.T) {
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	nonce := bytesOf(0x71, 16)
	pins := []grantverify.ClockPin{{Name: "roughtime-c", Key: pub, NotAfter: testEpoch.Add(time.Hour)}}
	proof := func(edit func(*providerv1.TimeProof)) *providerv1.TimeProof {
		p := &providerv1.TimeProof{Source: "roughtime-c", Nonce: nonce, Midpoint: timestamppb.New(testEpoch), RadiusMs: 500}
		if edit != nil {
			edit(p)
		}
		p.Signature = ed25519.Sign(key, grantverify.TimeProofSignatureInput(p.GetSource(), p.GetNonce(), p.GetMidpoint().AsTime(),
			p.GetRadiusMs()))
		return p
	}
	got, r := grantverify.VerifyTimeProof(proof(nil), pins, nonce, testEpoch)
	require.Nil(t, r)
	assert.Equal(t, "roughtime-c", got.Source)
	assert.Equal(t, 500*time.Millisecond, got.Radius)
	assert.True(t, got.Midpoint.Equal(testEpoch))

	bad := proof(nil)
	bad.RadiusMs = 400
	for name, tc := range map[string]struct {
		p    *providerv1.TimeProof
		wall time.Time
	}{
		"another challenge": {proof(func(p *providerv1.TimeProof) { p.Nonce = bytesOf(0x72, 16) }), testEpoch},
		"unpinned source":   {proof(func(p *providerv1.TimeProof) { p.Source = "hsm-b" }), testEpoch},
		"pin expired":       {proof(nil), testEpoch.Add(time.Hour)},
		"radius too large":  {proof(func(p *providerv1.TimeProof) { p.RadiusMs = 11000 }), testEpoch},
		"altered":           {bad, testEpoch},
		"no midpoint":       {proof(func(p *providerv1.TimeProof) { p.Midpoint = nil }), testEpoch},
	} {
		t.Run(name, func(t *testing.T) {
			_, r := grantverify.VerifyTimeProof(tc.p, pins, nonce, tc.wall)
			require.NotNil(t, r)
			assert.Equal(t, grantverify.RuleTimeProof, r.Rule)
		})
	}
}
