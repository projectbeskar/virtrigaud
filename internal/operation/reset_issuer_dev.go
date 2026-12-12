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
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/projectbeskar/virtrigaud/internal/operation/grantverify"
)

// The development reset issuer: a STAND-IN for the reset custody, a key held
// apart from the authority's (its own file, its own principal). It is a
// self-signed CA with path length 0 that a host pins by its public key; its
// validity period is not checked by a host (it is retired only by removing
// its pin), so it is minted valid for a long time. Development builds only.

// PEM block types of a development reset issuer file.
const (
	// ResetIssuerKeyPEMType is the PEM type of the issuer's PKCS#8 ECDSA
	// P-256 key.
	ResetIssuerKeyPEMType = "VIRTRIGAUD DEV RESET ISSUER KEY"
	// ResetIssuerCertPEMType is the PEM type of the issuer's certificate.
	ResetIssuerCertPEMType = "CERTIFICATE"
)

// devResetIssuerLifetime is how long a generated development reset issuer's
// certificate says it is valid (a host does not check it).
const devResetIssuerLifetime = 20 * 365 * 24 * time.Hour

// DevResetIssuer is the development reset custody (ResetSigner).
type DevResetIssuer struct {
	key  *ecdsa.PrivateKey
	cert *x509.Certificate
}

var _ ResetSigner = (*DevResetIssuer)(nil)

// GenerateResetIssuer draws a new reset issuer key, certifies it itself
// (CA, path length 0) from now on, and renders both as a development reset
// issuer file (PEM). The output holds a private key; write it with mode
// 0600.
func GenerateResetIssuer(now time.Time) ([]byte, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("generate reset issuer: %w", err)
	}
	serial, err := newSerial()
	if err != nil {
		return nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               devSubject("reset-issuer", key),
		NotBefore:             now.Add(-devBackdate),
		NotAfter:              now.Add(devResetIssuerLifetime),
		KeyUsage:              x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
		MaxPathLen:            0,
		MaxPathLenZero:        true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, fmt.Errorf("generate reset issuer: certificate: %w", err)
	}
	k, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, fmt.Errorf("generate reset issuer: %w", err)
	}
	out := pem.EncodeToMemory(&pem.Block{Type: ResetIssuerKeyPEMType, Bytes: k})
	return append(out, pem.EncodeToMemory(&pem.Block{Type: ResetIssuerCertPEMType, Bytes: der})...), nil
}

// ParseResetIssuer parses a development reset issuer file: exactly one key
// block and one certificate block, the certificate a path length 0 CA whose
// public key is the key's. Errors never quote the file's content.
func ParseResetIssuer(data []byte) (*DevResetIssuer, error) {
	var key *ecdsa.PrivateKey
	var cert *x509.Certificate
	rest := data
	for {
		var b *pem.Block
		b, rest = pem.Decode(rest)
		if b == nil {
			break
		}
		switch {
		case b.Type == ResetIssuerKeyPEMType && key == nil && len(b.Headers) == 0:
			k, err := x509.ParsePKCS8PrivateKey(b.Bytes)
			ek, ok := k.(*ecdsa.PrivateKey)
			if err != nil || !ok || ek.Curve != elliptic.P256() {
				return nil, errors.New("the reset issuer key is not a PKCS#8 ECDSA P-256 key")
			}
			key = ek
		case b.Type == ResetIssuerCertPEMType && cert == nil && len(b.Headers) == 0:
			c, err := x509.ParseCertificate(b.Bytes)
			if err != nil {
				return nil, errors.New("the reset issuer certificate does not parse")
			}
			cert = c
		default:
			return nil, errors.New("the reset issuer file holds an unexpected or repeated PEM block")
		}
	}
	switch {
	case key == nil || cert == nil:
		return nil, errors.New("the reset issuer file needs one key and one certificate")
	case len(bytesTrimSpace(rest)) != 0:
		return nil, errors.New("the reset issuer file holds data outside its PEM blocks")
	case !cert.IsCA || !cert.BasicConstraintsValid || cert.MaxPathLen != 0 || !cert.MaxPathLenZero ||
		cert.KeyUsage&x509.KeyUsageCertSign == 0:
		return nil, errors.New("the reset issuer certificate is not a path length 0 CA")
	}
	if pub, ok := cert.PublicKey.(*ecdsa.PublicKey); !ok || !pub.Equal(&key.PublicKey) {
		return nil, errors.New("the reset issuer certificate is not the key's")
	}
	return &DevResetIssuer{key: key, cert: cert}, nil
}

// LoadResetIssuerFile reads a development reset issuer file
// (GenerateResetIssuer); like a signer key file it must not be readable or
// writable by group or others.
func LoadResetIssuerFile(path string) (*DevResetIssuer, error) {
	if err := checkKeyFileMode(path); err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path) // #nosec G304 -- an administrator-chosen development key file
	if err != nil {
		return nil, fmt.Errorf("read development reset issuer file: %w", err)
	}
	r, err := ParseResetIssuer(data)
	if err != nil {
		return nil, fmt.Errorf("development reset issuer file %s: %w", path, err)
	}
	return r, nil
}

// LoadResetSigner loads the development reset issuer from the file at path;
// with an empty path it returns no signer and no error.
func LoadResetSigner(path string) (ResetSigner, error) {
	if path == "" {
		return nil, nil
	}
	return LoadResetIssuerFile(path)
}

// Certificate is the reset issuer's certificate.
func (r *DevResetIssuer) Certificate() *x509.Certificate { return r.cert }

// IssuerPin implements ResetSigner.
func (r *DevResetIssuer) IssuerPin() []byte { return grantverify.SPKIDigest(r.cert) }

// SignReset implements ResetSigner: a fresh grant-signing leaf (not a CA,
// digitalSignature only, no extended key usage, ECDSA P-256) valid over
// [notBefore, notAfter], issued by the reset issuer, signs SHA-256 of body
// in low-S form. A window wider than grantverify.ResetLeafMaxWidth is
// refused.
func (r *DevResetIssuer) SignReset(ctx context.Context, body []byte, notBefore, notAfter time.Time) (Signature, error) {
	if err := ctx.Err(); err != nil {
		return Signature{}, fmt.Errorf("development reset issuer: %w", err)
	}
	if !notAfter.After(notBefore) || notAfter.Sub(notBefore) > grantverify.ResetLeafMaxWidth {
		return Signature{}, fmt.Errorf("development reset issuer: a leaf window of %s (at most %s)", notAfter.Sub(notBefore),
			grantverify.ResetLeafMaxWidth)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return Signature{}, fmt.Errorf("development reset issuer: leaf key: %w", err)
	}
	serial, err := newSerial()
	if err != nil {
		return Signature{}, err
	}
	leaf, err := createCert(&x509.Certificate{
		SerialNumber:          serial,
		Subject:               devSubject("reset-signer", key),
		NotBefore:             notBefore,
		NotAfter:              notAfter,
		KeyUsage:              x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
	}, r.cert, &key.PublicKey, r.key)
	if err != nil {
		return Signature{}, fmt.Errorf("development reset issuer: leaf certificate: %w", err)
	}
	d := sha256.Sum256(body)
	sig, err := ecdsa.SignASN1(rand.Reader, key, d[:])
	if err != nil {
		return Signature{}, fmt.Errorf("development reset issuer: sign: %w", err)
	}
	if sig, err = grantverify.NormalizeLowS(sig, key.Curve); err != nil {
		return Signature{}, fmt.Errorf("development reset issuer: sign: %w", err)
	}
	return Signature{Signature: sig, Chain: [][]byte{leaf.Raw, r.cert.Raw}}, nil
}
