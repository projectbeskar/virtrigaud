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

package clustered_test

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"fmt"
	"math/big"
	"time"

	"github.com/projectbeskar/virtrigaud/internal/operation"
	"github.com/projectbeskar/virtrigaud/internal/operation/signtest"
	"github.com/projectbeskar/virtrigaud/test/conformance/clustered"
	"github.com/projectbeskar/virtrigaud/test/conformance/clustered/fake"
)

// testSigner is a test-only operation.Signer: an ECDSA P-256 anchor made in
// memory for one test, and a path length 0 issuer and short-lived
// grant-signing leaf under it (signtest). It exists only in this test
// binary; release builds have no signer, and the development signer is
// compiled only under the virtrigaud_dev build tag.
type testSigner struct {
	*signtest.Signer
	anchor *x509.Certificate
}

var _ operation.Signer = (*testSigner)(nil)

// newTestSigner makes a fresh anchor, valid from a minute ago for two hours,
// and a signer under it.
func newTestSigner() (*testSigner, error) {
	now := time.Now()
	anchorKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 120))
	if err != nil {
		return nil, err
	}
	tmpl := &x509.Certificate{SerialNumber: serial,
		Subject: pkix.Name{CommonName: "conformance-anchor"}, NotBefore: now.Add(-time.Minute), NotAfter: now.Add(2 * time.Hour),
		KeyUsage: x509.KeyUsageCertSign, BasicConstraintsValid: true, IsCA: true, MaxPathLen: 1,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &anchorKey.PublicKey, anchorKey)
	if err != nil {
		return nil, fmt.Errorf("create the anchor: %w", err)
	}
	anchor, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, err
	}
	installID, err := operation.NewRandomID()
	if err != nil {
		return nil, err
	}
	s, err := signtest.New(anchor, anchorKey, installID, signtest.Options{})
	if err != nil {
		return nil, err
	}
	return &testSigner{Signer: s, anchor: anchor}, nil
}

// identityFake returns a factory of fakes in operation-identity mode, each
// with a fresh test signer, and opts.
func identityFake(required bool, opts ...fake.Option) clustered.Factory {
	return func(t clustered.T) clustered.Target {
		t.Helper()
		s, err := newTestSigner()
		if err != nil {
			t.Errorf("test signer: %v", err)
			t.FailNow()
		}
		tg, err := fake.NewIdentity(fake.IdentityConfig{Anchor: s.anchor, Signer: s, Required: required}, opts...)
		if err != nil {
			t.Errorf("identity fake: %v", err)
			t.FailNow()
		}
		return tg
	}
}
