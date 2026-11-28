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
	"crypto/x509"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// verifierAt verifies for pki at testEpoch with minimum generation minGen.
func verifierAt(t testing.TB, pki *testPKI, minGen uint64, version uint32) *Verifier {
	t.Helper()
	v, err := NewVerifier(VerifierConfig{
		Anchors:                []*x509.Certificate{pki.anchor},
		InstallID:              pki.installID,
		ProviderUID:            testProviderUID,
		HostID:                 testHostID,
		EnrolmentID:            testEnrolment,
		MinAuthorityGeneration: minGen,
		GrantVersion:           version,
		Now:                    func() time.Time { return testEpoch },
	})
	require.NoError(t, err)
	return v
}

// mustURI parses a URI for a certificate's subject alternative names.
func mustURI(t testing.TB, s string) *url.URL {
	t.Helper()
	u, err := url.Parse(s)
	require.NoError(t, err)
	return u
}

// TestVerify_GenerationBinding: a grant's authority_generation must be the
// generation its issuer names, so a minimum generation retires every older
// issuer's keys.
func TestVerify_GenerationBinding(t *testing.T) {
	del := providerv1.OperationKind_OPERATION_KIND_DELETE

	t.Run("a chain naming generation 5 verifies at minimum 5", func(t *testing.T) {
		pki := newTestPKIAt(t, 5, defaultIssuer(), defaultLeaf())
		c := newCall(t, pki, del)
		got, err := verifierAt(t, pki, 5, 0).Verify(c.method, c.outer(t, pki))
		require.NoError(t, err)
		assert.Equal(t, uint64(5), got.Body.GetAuthorityGeneration())
	})
	t.Run("an older issuer's leaf cannot claim a newer generation", func(t *testing.T) {
		// The key compromise case: whoever holds generation 1's grant key
		// signs a body that says generation 2.
		pki := newTestPKIAt(t, 1, defaultIssuer(), defaultLeaf())
		c := newCall(t, pki, del)
		c.body.AuthorityGeneration = 2
		_, err := verifierAt(t, pki, 2, 0).Verify(c.method, c.outer(t, pki))
		r, ok := AsRefusal(err)
		require.True(t, ok, "%v", err)
		assert.Equal(t, contracts.GrantUnauthenticatedReason, r.Reason)
		assert.Equal(t, RuleGenerationBinding, r.Rule)
	})
	t.Run("a body below its issuer's generation is refused", func(t *testing.T) {
		pki := newTestPKIAt(t, 3, defaultIssuer(), defaultLeaf())
		c := newCall(t, pki, del)
		c.body.AuthorityGeneration = 2
		_, err := verifierAt(t, pki, 1, 0).Verify(c.method, c.outer(t, pki))
		assert.Equal(t, RuleGenerationBinding, ruleOf(t, err))
	})
	t.Run("an honest older generation is below the minimum", func(t *testing.T) {
		pki := newTestPKIAt(t, 1, defaultIssuer(), defaultLeaf())
		c := newCall(t, pki, del)
		_, err := verifierAt(t, pki, 2, 0).Verify(c.method, c.outer(t, pki))
		assert.Equal(t, RuleAuthorityGeneration, ruleOf(t, err))
	})
	t.Run("authority grants are bound too", func(t *testing.T) {
		pki := newTestPKIAt(t, 1, defaultIssuer(), defaultLeaf())
		req := ledgerMarkCall(t, pki, func(b *providerv1.GrantBody) { b.AuthorityGeneration = 2 })
		v := verifierAt(t, pki, 2, LedgerGrantVersion)
		_, err := v.VerifyAuthority(providerv1.HostAuthority_LedgerMark_FullMethodName, req, nil)
		assert.Equal(t, RuleGenerationBinding, ruleOf(t, err))
		// And honest at generation 2 with a generation 2 chain.
		pki2 := newTestPKIAt(t, 2, defaultIssuer(), defaultLeaf())
		_, err = verifierAt(t, pki2, 2, LedgerGrantVersion).VerifyAuthority(
			providerv1.HostAuthority_LedgerMark_FullMethodName, ledgerMarkCall(t, pki2, nil), nil)
		require.NoError(t, err)
	})
}

// TestVerify_AuthorityNames: the issuer names exactly one authority, the
// leaf the same authority with the grant role; anything else is refused.
func TestVerify_AuthorityNames(t *testing.T) {
	install := bytesOf(0xA1, IDLen)
	other := bytesOf(0xB2, IDLen)
	issuerURI := func(td string, inst []byte, g uint64) *url.URL {
		u, err := AuthorityIssuerURI(td, inst, g)
		require.NoError(t, err)
		return u
	}
	leafURI := func(td string, inst []byte, g uint64) *url.URL {
		u, err := GrantLeafURI(td, inst, g)
		require.NoError(t, err)
		return u
	}
	withIssuer := func(uris ...*url.URL) certOpts {
		o := defaultIssuer()
		o.uris, o.noAuthority = uris, len(uris) == 0
		return o
	}
	withLeaf := func(uris ...*url.URL) certOpts {
		o := defaultLeaf()
		o.uris, o.noAuthority = uris, len(uris) == 0
		return o
	}
	issuerDNS := withIssuer(issuerURI(testTrustDomain, install, 1))
	issuerDNS.dnsNames = []string{"issuer.example"}
	g1 := issuerURI(testTrustDomain, install, 1)
	cases := map[string]struct{ issuer, leaf certOpts }{
		"issuer names nothing":                {withIssuer(), defaultLeaf()},
		"issuer names two authorities":        {withIssuer(g1, issuerURI(testTrustDomain, install, 2)), defaultLeaf()},
		"issuer also names a DNS name":        {issuerDNS, defaultLeaf()},
		"issuer names a leaf authority":       {withIssuer(leafURI(testTrustDomain, install, 1)), defaultLeaf()},
		"issuer names another installation":   {withIssuer(issuerURI(testTrustDomain, other, 1)), withLeaf(leafURI(testTrustDomain, other, 1))},
		"issuer generation with a leading 0":  {withIssuer(mustURI(t, "spiffe://test.virtrigaud/virtrigaud/authority/a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1/g01")), defaultLeaf()},
		"issuer generation above the cap":     {withIssuer(mustURI(t, "spiffe://test.virtrigaud/virtrigaud/authority/a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1/g8388608")), defaultLeaf()},
		"issuer install in upper case":        {withIssuer(mustURI(t, "spiffe://test.virtrigaud/virtrigaud/authority/A1A1A1A1A1A1A1A1A1A1A1A1A1A1A1A1/g1")), defaultLeaf()},
		"issuer name with a query":            {withIssuer(mustURI(t, "spiffe://test.virtrigaud/virtrigaud/authority/a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1/g1?x=1")), defaultLeaf()},
		"issuer name with a port":             {withIssuer(mustURI(t, "spiffe://test.virtrigaud:1/virtrigaud/authority/a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1/g1")), defaultLeaf()},
		"issuer name of another scheme":       {withIssuer(mustURI(t, "https://test.virtrigaud/virtrigaud/authority/a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1/g1")), defaultLeaf()},
		"issuer name with an escaped segment": {withIssuer(mustURI(t, "spiffe://test.virtrigaud/virtrigaud/authority/a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1/%671")), defaultLeaf()},
		"leaf name with an escaped role":      {defaultIssuer(), withLeaf(mustURI(t, "spiffe://test.virtrigaud/virtrigaud/authority/a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1/g1/%67rant"))},
		"leaf names nothing":                  {defaultIssuer(), withLeaf()},
		"leaf names another generation":       {defaultIssuer(), withLeaf(leafURI(testTrustDomain, install, 2))},
		"leaf names another trust domain":     {defaultIssuer(), withLeaf(leafURI("other.virtrigaud", install, 1))},
		"leaf names another installation":     {defaultIssuer(), withLeaf(leafURI(testTrustDomain, other, 1))},
		"leaf names the issuer's authority":   {defaultIssuer(), withLeaf(g1)},
		"leaf names another role":             {defaultIssuer(), withLeaf(mustURI(t, "spiffe://test.virtrigaud/virtrigaud/authority/a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1/g1/eal"))},
		"leaf names its authority twice":      {defaultIssuer(), withLeaf(leafURI(testTrustDomain, install, 1), leafURI(testTrustDomain, install, 1))},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			pki := newTestPKI(t, c.issuer, c.leaf)
			call := newCall(t, pki, providerv1.OperationKind_OPERATION_KIND_DELETE)
			_, err := testVerifier(t, pki).Verify(call.method, call.outer(t, pki))
			r, ok := AsRefusal(err)
			require.True(t, ok, "%v", err)
			assert.Equal(t, contracts.GrantUnauthenticatedReason, r.Reason)
			assert.Equal(t, RuleGenerationBinding, r.Rule)
		})
	}
}

// TestVerify_LeafLifetimeCap: a grant-signing leaf valid for longer than one
// hour and five minutes is refused, whatever its issuer signed.
func TestVerify_LeafLifetimeCap(t *testing.T) {
	for name, tc := range map[string]struct {
		span time.Duration
		ok   bool
	}{
		"one hour":                      {time.Hour, true},
		"exactly the cap":               {MaxLeafLifetime, true},
		"one second over the cap":       {MaxLeafLifetime + time.Second, false},
		"two hours from a valid issuer": {2 * time.Hour, false},
	} {
		t.Run(name, func(t *testing.T) {
			leaf := defaultLeaf()
			leaf.notBefore = testEpoch.Add(-tc.span / 2)
			leaf.notAfter = leaf.notBefore.Add(tc.span)
			pki := newTestPKI(t, defaultIssuer(), leaf)
			c := newCall(t, pki, providerv1.OperationKind_OPERATION_KIND_DELETE)
			_, err := testVerifier(t, pki).Verify(c.method, c.outer(t, pki))
			if tc.ok {
				require.NoError(t, err)
				return
			}
			r, ok := AsRefusal(err)
			require.True(t, ok, "%v", err)
			assert.Equal(t, contracts.GrantUnauthenticatedReason, r.Reason)
			assert.Equal(t, RuleLeafLifetime, r.Rule)
		})
	}
}

// TestAuthorityURIs: the names round-trip, and the builders refuse what the
// parser would.
func TestAuthorityURIs(t *testing.T) {
	install := bytesOf(0xA1, IDLen)
	u, err := AuthorityIssuerURI("example.org", install, 42)
	require.NoError(t, err)
	assert.Equal(t, "spiffe://example.org/virtrigaud/authority/a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1/g42", u.String())
	l, err := GrantLeafURI("example.org", install, 42)
	require.NoError(t, err)
	assert.Equal(t, u.String()+"/grant", l.String())
	for _, bad := range []struct {
		td string
		id []byte
		g  uint64
	}{
		{"", install, 1}, {"Upper.Example", install, 1}, {"example.org", install[:15], 1},
		{"example.org", install, 0}, {"example.org", install, MaxAuthorityGeneration + 1},
	} {
		_, err := AuthorityIssuerURI(bad.td, bad.id, bad.g)
		assert.Error(t, err, "%+v", bad)
	}
	_, err = AuthorityIssuerURI("example.org", install, MaxAuthorityGeneration)
	assert.NoError(t, err)
}
