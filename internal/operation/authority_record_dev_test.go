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
	"crypto/x509"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/projectbeskar/virtrigaud/internal/operation/grantverify"
)

// The development signer signs records with its generation issuer, whose
// certificate the anchor signed, and refuses anything but a record of its
// install at generation 1.
func TestDevSigner_SignsAuthorityRecords(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	install := bytesOf(7, IDLen)
	s, err := NewDevSigner(key, install, time.Now)
	require.NoError(t, err)
	in, err := AuthorityRecordSignatureInput(testRecordBody(t, install, 1, nil))
	require.NoError(t, err)
	sig, issuerDER, err := s.SignAuthorityRecord(context.Background(), in)
	require.NoError(t, err)
	issuer, err := x509.ParseCertificate(issuerDER)
	require.NoError(t, err)
	require.NoError(t, issuer.CheckSignatureFrom(s.Anchor()))
	name, err := grantverify.CertAuthorityName(issuer, "")
	require.NoError(t, err)
	assert.Equal(t, uint64(1), name.Generation)
	d := sha256.Sum256(in)
	pub, ok := issuer.PublicKey.(*ecdsa.PublicKey)
	require.True(t, ok)
	assert.True(t, ecdsa.VerifyASN1(pub, d[:], sig))
	assert.True(t, grantverify.IsLowS(sig, elliptic.P256()))

	in2, err := AuthorityRecordSignatureInput(testRecordBody(t, install, 2, nil))
	require.NoError(t, err)
	_, _, err = s.SignAuthorityRecord(context.Background(), in2)
	require.Error(t, err)
	_, _, err = s.SignAuthorityRecord(context.Background(), []byte("grant bytes"))
	require.Error(t, err)
}
