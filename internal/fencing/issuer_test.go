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

package fencing

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/pem"
	"math/big"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/projectbeskar/virtrigaud/internal/operation/grantverify"
)

// issuerCert certifies generation g's issuer under a for install, with both
// roles, valid around now; mutate adjusts the template first.
func issuerCert(t *testing.T, a *testAnchor, install []byte, g uint64, mutate func(*x509.Certificate)) *x509.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	u, err := grantverify.AuthorityIssuerURI(testAuthorityTD, install, g)
	require.NoError(t, err)
	roles, err := grantverify.IssuerRolePolicies(grantverify.IssuerRoleGrantIssuer, grantverify.IssuerRoleEAL)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(int64(g) + 1000), Subject: pkix.Name{CommonName: "issuer"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageCertSign, BasicConstraintsValid: true, IsCA: true, MaxPathLen: 0, MaxPathLenZero: true,
		URIs: []*url.URL{u}, Policies: roles,
	}
	if mutate != nil {
		mutate(tmpl)
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, a.cert, &key.PublicKey, a.key)
	require.NoError(t, err)
	c, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return c
}

// Issuer certificates verify only when anchor-signed, path length 0 CAs
// naming the install's authority at the generation, with both roles, and
// valid now (guards fencing-issuer-cert-anchor, -path-len, -san, -roles and
// -validity).
func TestVerifyIssuerCertificate(t *testing.T) {
	a := newTestAnchor(t)
	now := time.Now()
	good := issuerCert(t, a, testInstallID, 5, nil)
	ic, err := VerifyIssuerCertificate(good, anchorsOf(a), testAuthorityTD, testInstallID, 5, now)
	require.NoError(t, err)
	assert.Equal(t, CertDigest(good), ic.Digest)
	assert.Equal(t, uint64(5), ic.Generation)

	other := newTestAnchor(t)
	for name, tc := range map[string]struct {
		cert *x509.Certificate
		g    uint64
		td   string
		now  time.Time
	}{
		"another anchor": {cert: issuerCert(t, other, testInstallID, 5, nil), g: 5},
		"path length 1": {cert: issuerCert(t, a, testInstallID, 5, func(c *x509.Certificate) {
			c.MaxPathLen, c.MaxPathLenZero = 1, false
		}), g: 5},
		"not a CA": {cert: issuerCert(t, a, testInstallID, 5, func(c *x509.Certificate) {
			c.IsCA, c.MaxPathLenZero, c.KeyUsage = false, false, x509.KeyUsageDigitalSignature
		}), g: 5},
		"another generation":   {cert: good, g: 6},
		"another install":      {cert: issuerCert(t, a, []byte("another-install!"), 5, nil), g: 5},
		"another trust domain": {cert: good, g: 5, td: "other.test"},
		"no record role": {cert: issuerCert(t, a, testInstallID, 5, func(c *x509.Certificate) {
			c.Policies, _ = grantverify.IssuerRolePolicies(grantverify.IssuerRoleGrantIssuer)
		}), g: 5},
		"no roles": {cert: issuerCert(t, a, testInstallID, 5, func(c *x509.Certificate) { c.Policies = nil }), g: 5},
		"server auth only": {cert: issuerCert(t, a, testInstallID, 5, func(c *x509.Certificate) {
			c.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
		}), g: 5},
		"unknown extended key usage": {cert: issuerCert(t, a, testInstallID, 5, func(c *x509.Certificate) {
			c.UnknownExtKeyUsage = []asn1.ObjectIdentifier{{1, 3, 6, 1, 4, 1, 99999, 7}}
		}), g: 5},
		"unhandled critical extension": {cert: issuerCert(t, a, testInstallID, 5, func(c *x509.Certificate) {
			c.ExtraExtensions = []pkix.Extension{{Id: asn1.ObjectIdentifier{1, 3, 6, 1, 4, 1, 99999, 8}, Critical: true, Value: []byte{5, 0}}}
		}), g: 5},
		"empty trust domain": {cert: good, g: 5, td: "-"},
		"expired":            {cert: good, g: 5, now: now.Add(2 * time.Hour)},
		"not yet":            {cert: good, g: 5, now: now.Add(-2 * time.Hour)},
	} {
		at := now
		if !tc.now.IsZero() {
			at = tc.now
		}
		td := testAuthorityTD
		switch tc.td {
		case "":
		case "-":
			td = ""
		default:
			td = tc.td
		}
		_, err := VerifyIssuerCertificate(tc.cert, anchorsOf(a), td, testInstallID, tc.g, at)
		assert.ErrorIs(t, err, errIssuerCert, name)
	}
}

// VerifyIssuerChain checks everything but the roles: an issuer from before
// roles existed passes it, and fails VerifyIssuerCertificate.
func TestVerifyIssuerChain(t *testing.T) {
	a := newTestAnchor(t)
	noRoles := issuerCert(t, a, testInstallID, 2, func(c *x509.Certificate) { c.Policies = nil })
	_, err := VerifyIssuerChain(noRoles, anchorsOf(a), testAuthorityTD, testInstallID, 2, time.Now())
	require.NoError(t, err)
	_, err = VerifyIssuerCertificate(noRoles, anchorsOf(a), testAuthorityTD, testInstallID, 2, time.Now())
	require.ErrorIs(t, err, errIssuerCert)
	_, err = VerifyIssuerChain(noRoles, anchorsOf(newTestAnchor(t)), testAuthorityTD, testInstallID, 2, time.Now())
	require.ErrorIs(t, err, errIssuerCert)
}

// The issuer ConfigMap is read by name and must hold exactly one PEM
// certificate under its key.
func TestReadIssuerCertificate(t *testing.T) {
	ctx := context.Background()
	a := newTestAnchor(t)
	cert := issuerCert(t, a, testInstallID, 3, nil)
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw})
	cm := IssuerConfigMap("mgr", 3, pemBytes, "req-uid", hexDigest("spec"))
	assert.Equal(t, "virtrigaud-authority-issuer-g3", cm.Name)
	bad := IssuerConfigMap("mgr", 4, pemBytes, "req-uid", hexDigest("spec"))
	bad.Data["extra"] = "x"
	two := IssuerConfigMap("mgr", 5, append(append([]byte{}, pemBytes...), pemBytes...), "req-uid", hexDigest("spec"))
	cert7 := issuerCert(t, a, testInstallID, 7, nil)
	unbound := IssuerConfigMap("mgr", 7, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert7.Raw}), "", "")
	r := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(cm, bad, two, unbound).Build()
	v := IssuerVerifier{Anchors: anchorsOf(a), TrustDomain: testAuthorityTD, InstallID: testInstallID}
	ic, err := v.ReadIssuerCertificate(ctx, r, "mgr", 3, time.Now())
	require.NoError(t, err)
	assert.Equal(t, CertDigest(cert), ic.Digest)
	assert.Equal(t, "req-uid", ic.RequestUID)
	assert.Equal(t, hexDigest("spec"), ic.SpecDigest)
	_, err = v.ReadIssuerCertificate(ctx, r, "mgr", 7, time.Now())
	assert.ErrorIs(t, err, errIssuerCert, "a ConfigMap that names no request (guard fencing-issuer-configmap-binding)")
	_, err = IssuerVerifier{Anchors: anchorsOf(a), InstallID: testInstallID}.ReadIssuerCertificate(ctx, r, "mgr", 3, time.Now())
	assert.ErrorIs(t, err, errIssuerCert, "no trust domain is not any trust domain")
	_, err = v.ReadIssuerCertificate(ctx, r, "mgr", 4, time.Now())
	assert.ErrorIs(t, err, errIssuerCert)
	_, err = v.ReadIssuerCertificate(ctx, r, "mgr", 5, time.Now())
	assert.ErrorIs(t, err, errIssuerCert)
	_, err = v.ReadIssuerCertificate(ctx, r, "mgr", 6, time.Now())
	assert.True(t, apierrors.IsNotFound(err), "%v", err)
}

// Only certified generations count: an issuer record entry without a
// certificate, a certificate the record lacks, a digest that differs from
// the logged one, and a jump beyond M + 1 are anomalies and ignored
// (guards fencing-issuer-record-certified-only, -log-digest and -margin).
func TestCertifiedGenerations(t *testing.T) {
	d := func(s string) string { return hexDigest(s) }
	res := CertifiedGenerations(IssuerRecordInput{Base: 2,
		Certificates: map[uint64]string{1: d("old"), 3: d("c3"), 4: d("c4"), 300: d("c300")},
		Logged:       map[uint64]string{4: d("other"), 5: d("c5")}})
	assert.Equal(t, []uint64{3, 5}, res.Certified, "a logged certification counts without its ConfigMap")
	assert.Equal(t, uint64(5), res.MaxCertified)
	require.Len(t, res.Anomalies, 2)
	assert.Equal(t, uint64(4), res.Anomalies[0].Generation)
	assert.Contains(t, res.Anomalies[0].Reason, "differs")
	assert.Equal(t, uint64(300), res.Anomalies[1].Generation)
	assert.Contains(t, res.Anomalies[1].Reason, "above the highest certified")

	// Within M + 1 counts; one more does not.
	res = CertifiedGenerations(IssuerRecordInput{Base: 1, Certificates: map[uint64]string{1 + GenerationMargin + 1: d("a")}})
	assert.Equal(t, uint64(1+GenerationMargin+1), res.MaxCertified)
	res = CertifiedGenerations(IssuerRecordInput{Base: 1, Certificates: map[uint64]string{1 + GenerationMargin + 2: d("a")}})
	assert.Equal(t, uint64(1), res.MaxCertified)

	// With an issuer record: an uncertified entry and a certificate the
	// record lacks are anomalies.
	res = CertifiedGenerations(IssuerRecordInput{Base: 1, HaveRecord: true, Record: []uint64{1, 2, 3},
		Certificates: map[uint64]string{2: d("c2"), 4: d("c4")}})
	assert.Equal(t, []uint64{2}, res.Certified)
	require.Len(t, res.Anomalies, 2)
	assert.Equal(t, uint64(3), res.Anomalies[0].Generation)
	assert.Contains(t, res.Anomalies[0].Reason, "no anchor certificate")
	assert.Equal(t, uint64(4), res.Anomalies[1].Generation)
	assert.Contains(t, res.Anomalies[1].Reason, "issuer record does not hold")

	st, msg := ReportIssuerRecord(res)
	assert.Equal(t, metav1.ConditionTrue, st)
	assert.Contains(t, msg, "generation 3")
	st, _ = ReportIssuerRecord(IssuerRecordResult{MaxCertified: 1})
	assert.Equal(t, metav1.ConditionFalse, st)
}

// A proposed generation must exceed every certified generation and lie at
// most M + 1 above the highest (guards fencing-proposed-above-certified and
// -within-margin).
func TestCheckProposedGeneration(t *testing.T) {
	res := IssuerRecordResult{MaxCertified: 4}
	require.NoError(t, CheckProposedGeneration(5, res))
	require.NoError(t, CheckProposedGeneration(4+GenerationMargin+1, res))
	assert.ErrorIs(t, CheckProposedGeneration(4, res), ErrProposedGeneration)
	assert.ErrorIs(t, CheckProposedGeneration(3, res), ErrProposedGeneration)
	assert.ErrorIs(t, CheckProposedGeneration(4+GenerationMargin+2, res), ErrProposedGeneration)
	assert.ErrorIs(t, CheckProposedGeneration(maxGeneration, IssuerRecordResult{MaxCertified: maxGeneration - 2}), ErrProposedGeneration)
}

// The ceremony principal's tool computes the least proposal itself (guards
// fencing-tool-counts-logs, fencing-tool-own-survey-margin): above the
// certified generations, the logs and the taken names; the margin when its
// own survey finds a hidden record or the manager says a head is not
// current; the manager's verdict never removes the margin. A proposal below
// it is refused; a higher one is left to the manager, which counts more.
func TestCheckRecomputedProposal(t *testing.T) {
	require.NoError(t, CheckRecomputedProposal(2, RecomputedProposal{MaxCertified: 1}))
	require.ErrorIs(t, CheckRecomputedProposal(2, RecomputedProposal{MaxCertified: 1, Logged: 3}), ErrProposedGeneration)
	require.NoError(t, CheckRecomputedProposal(4, RecomputedProposal{MaxCertified: 1, Logged: 3}))
	require.NoError(t, CheckRecomputedProposal(6, RecomputedProposal{MaxCertified: 1, Taken: 5}))
	require.ErrorIs(t, CheckRecomputedProposal(2, RecomputedProposal{MaxCertified: 1, HiddenRecord: true}), ErrProposedGeneration)
	require.NoError(t, CheckRecomputedProposal(1+GenerationMargin+1, RecomputedProposal{MaxCertified: 1, HiddenRecord: true}))
	require.NoError(t, CheckRecomputedProposal(1+GenerationMargin+1, RecomputedProposal{MaxCertified: 1, ManagerUnverified: true}))
	require.NoError(t, CheckRecomputedProposal(1+GenerationMargin+1, RecomputedProposal{MaxCertified: 1}), "the manager counted more")
	require.NoError(t, CheckRecomputedProposal(9, RecomputedProposal{MaxCertified: 1, Logged: 3}))
	require.ErrorIs(t, CheckRecomputedProposal(5, RecomputedProposal{MaxCertified: 1, Taken: 5}), ErrProposedGeneration)
	require.ErrorIs(t, CheckRecomputedProposal(1+GenerationMargin, RecomputedProposal{MaxCertified: 1, ManagerUnverified: true}),
		ErrProposedGeneration)
}
