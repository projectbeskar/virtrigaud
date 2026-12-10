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
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net/url"
	"strconv"
	"time"

	"github.com/projectbeskar/virtrigaud/internal/operation/grantverify"
)

// The offline steps of the Secret minimum, which an operator runs away from
// the cluster with the anchor key (the stand-in for a ceremony on an HSM):
// NewAnchor once per installation, IssueGeneration once per generation. Only
// the anchor certificate and the issuers' certificates and keys go into the
// custody Secret; the anchor key never does.

// anchorLifetime is the validity of an anchor NewAnchor makes.
const anchorLifetime = 10 * 365 * 24 * time.Hour

// Anchor is a new authority anchor.
type Anchor struct {
	// Cert is the self-signed anchor certificate, which agents pin.
	Cert *x509.Certificate
	// Key is the anchor's key. Keep it offline.
	Key *ecdsa.PrivateKey
}

// NewAnchor draws an anchor key and self-signs its certificate (path length
// 1, so it certifies path length 0 issuers only) from now.
func NewAnchor(now time.Time) (*Anchor, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("draw the anchor key: %w", err)
	}
	serial, err := newSerial()
	if err != nil {
		return nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{Organization: []string{"VirtRigaud operation grants"}, CommonName: "virtrigaud-authority-anchor"},
		NotBefore:             now.Add(-time.Minute),
		NotAfter:              now.Add(anchorLifetime),
		KeyUsage:              x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
		MaxPathLen:            1,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, fmt.Errorf("self-sign the anchor: %w", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, fmt.Errorf("parse the anchor: %w", err)
	}
	return &Anchor{Cert: cert, Key: key}, nil
}

// IssueGeneration draws generation g's issuer key and certifies it under the
// anchor (cert, key) for [notBefore, notAfter], naming g, installID and
// trustDomain, with the grant-issuer and record (eal) roles as certificate
// policies (grantverify.IssuerRolePolicies). It returns the PEM certificate
// and the PEM PKCS#8 key, for the files IssuerCertFile(g) and
// IssuerKeyFile(g).
func IssueGeneration(anchorCert *x509.Certificate, anchorKey crypto.Signer, trustDomain string, installID []byte, g uint64,
	notBefore, notAfter time.Time) (certPEM, keyPEM []byte, err error) {
	if anchorCert == nil || anchorKey == nil {
		return nil, nil, errors.New("issue a generation: no anchor")
	}
	if !notAfter.After(notBefore) {
		return nil, nil, errors.New("issue a generation: notAfter is not after notBefore")
	}
	name, err := grantverify.AuthorityIssuerURI(trustDomain, installID, g)
	if err != nil {
		return nil, nil, fmt.Errorf("issue a generation: %w", err)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, fmt.Errorf("issue a generation: draw the issuer key: %w", err)
	}
	serial, err := newSerial()
	if err != nil {
		return nil, nil, err
	}
	roles, err := grantverify.IssuerRolePolicies(grantverify.IssuerRoleGrantIssuer, grantverify.IssuerRoleEAL)
	if err != nil {
		return nil, nil, fmt.Errorf("issue a generation: %w", err)
	}
	tmpl := &x509.Certificate{
		Policies:              roles,
		SerialNumber:          serial,
		Subject:               pkix.Name{Organization: []string{"VirtRigaud operation grants"}, CommonName: "virtrigaud-authority-g" + strconv.FormatUint(g, 10)},
		NotBefore:             notBefore,
		NotAfter:              notAfter,
		KeyUsage:              x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
		MaxPathLen:            0,
		MaxPathLenZero:        true,
		URIs:                  []*url.URL{name},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, anchorCert, &key.PublicKey, anchorKey)
	if err != nil {
		return nil, nil, fmt.Errorf("issue a generation: certify the issuer: %w", err)
	}
	pkcs8, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, nil, fmt.Errorf("issue a generation: encode the issuer key: %w", err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: pemCertificate, Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: pemPrivateKey, Bytes: pkcs8}), nil
}

// EncodeCert renders a certificate as PEM.
func EncodeCert(c *x509.Certificate) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: pemCertificate, Bytes: c.Raw})
}

// EncodeKey renders an ECDSA key as PEM PKCS#8. The output is secret.
func EncodeKey(k *ecdsa.PrivateKey) ([]byte, error) {
	der, err := x509.MarshalPKCS8PrivateKey(k)
	if err != nil {
		return nil, fmt.Errorf("encode the key: %w", err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: pemPrivateKey, Bytes: der}), nil
}

// DecodeKey parses a PEM PKCS#8 ECDSA P-256 key. Errors never quote it.
func DecodeKey(data []byte) (*ecdsa.PrivateKey, error) {
	block, _ := pem.Decode(data)
	if block == nil || block.Type != pemPrivateKey {
		return nil, errors.New("not a PEM private key")
	}
	k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, errors.New("not a PKCS#8 key")
	}
	key, ok := k.(*ecdsa.PrivateKey)
	if !ok || key.Curve != elliptic.P256() {
		return nil, errors.New("not an ECDSA P-256 key")
	}
	return key, nil
}

// newSerial draws a random 128-bit serial number.
func newSerial() (*big.Int, error) {
	n, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return nil, fmt.Errorf("draw a serial number: %w", err)
	}
	return n, nil
}
