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

// Package signtest is a grant signer for tests and lab tools: a path length
// 0 issuer and a short-lived grant-signing leaf under a caller's anchor, with
// the authority names the verifier binds (the issuer names the generation and
// installation, the leaf the same authority with the grant role). It re-mints
// the leaf before it expires, as the manager's custody signer renews its
// grant key, so a long soak keeps signing.
//
// Its issuer is valid seven days on each side of New and is never re-minted:
// a Signer older than seven days stops signing verifiable grants, so create
// a new one (a lab soak longer than a week restarts its caller).
//
// It is never linked into a production binary: only tests and the agent lab
// tools import it.
package signtest

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"math/big"
	"net/url"
	"sync"
	"time"

	"github.com/projectbeskar/virtrigaud/internal/operation"
	"github.com/projectbeskar/virtrigaud/internal/operation/grantverify"
)

// TrustDomain is the default trust domain of a Signer's authority names.
const TrustDomain = "signtest.invalid"

// Lifetimes of a Signer's certificates.
const (
	// issuerLifetime is the validity of the issuer each side of its mint.
	issuerLifetime = 7 * 24 * time.Hour
	// leafLifetime is the leaf's validity: one hour, as the custody sets.
	leafLifetime = time.Hour
	// leafBackdate is how far before its mint the leaf becomes valid.
	leafBackdate = time.Minute
	// leafRenewBefore is how long before the leaf's notAfter it is
	// re-minted.
	leafRenewBefore = 30 * time.Minute
)

// Signer is an operation.Signer under a test anchor. It is safe for
// concurrent use.
type Signer struct {
	installID  []byte
	generation uint64
	issuerKey  *ecdsa.PrivateKey
	issuer     *x509.Certificate
	leafURI    *url.URL
	now        func() time.Time

	mu      sync.Mutex
	leafKey *ecdsa.PrivateKey
	leaf    *x509.Certificate
}

var _ operation.Signer = (*Signer)(nil)

// Options adjust a Signer.
type Options struct {
	// TrustDomain of the authority names; "" means TrustDomain.
	TrustDomain string
	// Generation is the authority generation; 0 means 1.
	Generation uint64
	// Now is the signer's clock; nil means time.Now.
	Now func() time.Time
	// IssuerRoles gives the issuer the grant-issuer and authority log roles,
	// as the ceremony principal certifies an issuer; SignAuthorityRecord
	// then signs records a host accepts.
	IssuerRoles bool
}

// New returns a Signer for installID whose issuer anchorKey certifies under
// anchor.
func New(anchor *x509.Certificate, anchorKey crypto.Signer, installID []byte, o Options) (*Signer, error) {
	if anchor == nil || anchorKey == nil {
		return nil, errors.New("signtest: no anchor")
	}
	td := o.TrustDomain
	if td == "" {
		td = TrustDomain
	}
	g := o.Generation
	if g == 0 {
		g = 1
	}
	now := o.Now
	if now == nil {
		now = time.Now
	}
	issuerURI, err := grantverify.AuthorityIssuerURI(td, installID, g)
	if err != nil {
		return nil, fmt.Errorf("signtest: %w", err)
	}
	leafURI, err := grantverify.GrantLeafURI(td, installID, g)
	if err != nil {
		return nil, fmt.Errorf("signtest: %w", err)
	}
	ik, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("signtest: issuer key: %w", err)
	}
	t := now()
	var policies []x509.OID
	if o.IssuerRoles {
		if policies, err = grantverify.IssuerRolePolicies(grantverify.IssuerRoleGrantIssuer, grantverify.IssuerRoleEAL); err != nil {
			return nil, fmt.Errorf("signtest: %w", err)
		}
	}
	issuer, err := mint(&x509.Certificate{Subject: pkix.Name{CommonName: "signtest grant issuer"},
		NotBefore: t.Add(-issuerLifetime), NotAfter: t.Add(issuerLifetime), IsCA: true, BasicConstraintsValid: true,
		MaxPathLen: 0, MaxPathLenZero: true, KeyUsage: x509.KeyUsageCertSign, URIs: []*url.URL{issuerURI}, Policies: policies},
		anchor, &ik.PublicKey, anchorKey)
	if err != nil {
		return nil, fmt.Errorf("signtest: issuer: %w", err)
	}
	return &Signer{installID: append([]byte(nil), installID...), generation: g, issuerKey: ik, issuer: issuer,
		leafURI: leafURI, now: now}, nil
}

// mint signs tmpl under parent with a random serial.
func mint(tmpl, parent *x509.Certificate, pub any, key crypto.Signer) (*x509.Certificate, error) {
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 120))
	if err != nil {
		return nil, err
	}
	tmpl.SerialNumber = serial
	der, err := x509.CreateCertificate(rand.Reader, tmpl, parent, pub, key)
	if err != nil {
		return nil, err
	}
	return x509.ParseCertificate(der)
}

// InstallID implements operation.Signer.
func (s *Signer) InstallID() []byte { return append([]byte(nil), s.installID...) }

// AuthorityGeneration implements operation.Signer.
func (s *Signer) AuthorityGeneration() uint64 { return s.generation }

// SignAuthorityRecord signs input, the authority signature input of an
// external authority log record (operation.AuthorityRecordSignatureInput),
// with the issuer's key, and returns the low-S signature and the issuer's
// DER certificate, as the custody signs a record of its generation.
func (s *Signer) SignAuthorityRecord(_ context.Context, input []byte) ([]byte, []byte, error) {
	d := sha256.Sum256(input)
	sig, err := ecdsa.SignASN1(rand.Reader, s.issuerKey, d[:])
	if err != nil {
		return nil, nil, fmt.Errorf("signtest: sign record: %w", err)
	}
	if sig, err = grantverify.NormalizeLowS(sig, elliptic.P256()); err != nil {
		return nil, nil, fmt.Errorf("signtest: sign record: %w", err)
	}
	return sig, append([]byte(nil), s.issuer.Raw...), nil
}

// Issuer returns the issuer certificate.
func (s *Signer) Issuer() *x509.Certificate { return s.issuer }

// Sign implements operation.Signer: ECDSA P-256 over SHA-256 of body, low-S,
// with the chain leaf, issuer. The leaf is re-minted when it would expire
// within half an hour or before notAfter.
func (s *Signer) Sign(_ context.Context, body []byte, notAfter time.Time) (operation.Signature, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if s.leaf == nil || now.Add(leafRenewBefore).After(s.leaf.NotAfter) || notAfter.After(s.leaf.NotAfter) {
		lk, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			return operation.Signature{}, fmt.Errorf("signtest: leaf key: %w", err)
		}
		leaf, err := mint(&x509.Certificate{Subject: pkix.Name{CommonName: "signtest grant leaf"},
			NotBefore: now.Add(-leafBackdate), NotAfter: now.Add(leafLifetime), KeyUsage: x509.KeyUsageDigitalSignature,
			BasicConstraintsValid: true, URIs: []*url.URL{s.leafURI}}, s.issuer, &lk.PublicKey, s.issuerKey)
		if err != nil {
			return operation.Signature{}, fmt.Errorf("signtest: leaf: %w", err)
		}
		s.leafKey, s.leaf = lk, leaf
	}
	d := sha256.Sum256(body)
	sig, err := ecdsa.SignASN1(rand.Reader, s.leafKey, d[:])
	if err != nil {
		return operation.Signature{}, fmt.Errorf("signtest: sign: %w", err)
	}
	if sig, err = grantverify.NormalizeLowS(sig, elliptic.P256()); err != nil {
		return operation.Signature{}, fmt.Errorf("signtest: sign: %w", err)
	}
	return operation.Signature{Signature: sig, Chain: [][]byte{s.leaf.Raw, s.issuer.Raw}}, nil
}
