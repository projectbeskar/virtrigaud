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

package custody

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"math/big"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/projectbeskar/virtrigaud/internal/operation/grantverify"
)

// An issued generation carries the grant-issuer and record roles as
// certificate policies, and a grant leaf under it still verifies to the
// anchor with the standard chain verification (the policies constrain
// nothing a leaf without policies needs).
func TestIssueGeneration_Roles(t *testing.T) {
	now := time.Now()
	a, err := NewAnchor(now)
	require.NoError(t, err)
	install := make([]byte, 16)
	install[0] = 7
	certPEM, keyPEM, err := IssueGeneration(a.Cert, a.Key, testTD, install, 4, now.Add(-time.Hour), now.Add(time.Hour))
	require.NoError(t, err)
	block, _ := pem.Decode(certPEM)
	require.NotNil(t, block)
	issuer, err := x509.ParseCertificate(block.Bytes)
	require.NoError(t, err)
	assert.Equal(t, []string{grantverify.IssuerRoleEAL, grantverify.IssuerRoleGrantIssuer}, grantverify.IssuerRoles(issuer))
	ikey, err := DecodeKey(keyPEM)
	require.NoError(t, err)

	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	u, err := grantverify.GrantLeafURI(testTD, install, 4)
	require.NoError(t, err)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(9), NotBefore: now.Add(-time.Minute), NotAfter: now.Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, URIs: []*url.URL{u}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, issuer, &leafKey.PublicKey, ikey)
	require.NoError(t, err)
	leaf, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	roots, inter := x509.NewCertPool(), x509.NewCertPool()
	roots.AddCert(a.Cert)
	inter.AddCert(issuer)
	_, err = leaf.Verify(x509.VerifyOptions{Roots: roots, Intermediates: inter, CurrentTime: now,
		KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny}})
	require.NoError(t, err)

	_, err = grantverify.IssuerRolePolicies("other")
	require.Error(t, err)
}
