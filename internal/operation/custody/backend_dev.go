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
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/projectbeskar/virtrigaud/internal/operation/grantverify"
)

// File names of the Secret-minimum backend's directory (also the data keys
// of the Secret mounted there).
const (
	// FileAnchor holds the authority anchor certificate (PEM). Its key is
	// never in the Secret.
	FileAnchor = "anchor.crt"
	// issuerFilePrefix starts every issuer file: issuer-g<g>.crt holds
	// generation g's issuer certificate (PEM), issuer-g<g>.key its PKCS#8
	// ECDSA P-256 key (PEM).
	issuerFilePrefix = "issuer-g"
	// certSuffix ends an issuer certificate file.
	certSuffix = ".crt"
	// keySuffix ends an issuer key file.
	keySuffix = ".key"
)

// PEM block types of the backend's files.
const (
	// pemCertificate is a certificate block.
	pemCertificate = "CERTIFICATE"
	// pemPrivateKey is a PKCS#8 private key block.
	pemPrivateKey = "PRIVATE KEY"
)

// IssuerCertFile returns the certificate file name of generation g.
func IssuerCertFile(g uint64) string {
	return issuerFilePrefix + strconv.FormatUint(g, 10) + certSuffix
}

// IssuerKeyFile returns the key file name of generation g.
func IssuerKeyFile(g uint64) string { return issuerFilePrefix + strconv.FormatUint(g, 10) + keySuffix }

// errBackend is wrapped by every backend loading error.
var errBackend = errors.New("authority custody backend")

// issuer is one generation's issuer.
type issuer struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
}

// SecretBackend is the Secret-minimum custody backend: the anchor
// certificate and every generation's issuer certificate and key, read once
// from a directory (a Secret mounted into the sidecar alone). It holds no
// issuer record beyond that directory, so it cannot tell a removed
// generation from one that never existed.
type SecretBackend struct {
	anchor      *x509.Certificate
	trustDomain string
	installID   []byte
	issuers     map[uint64]issuer
}

// LoadSecretBackend reads dir at now. It refuses, without quoting any file's
// content: a missing or malformed anchor; an issuer certificate without its
// key or a key without its certificate; an issuer that is not a path length
// 0 CA with an ECDSA P-256 key, does not verify to the anchor at now, names
// no authority, names another generation than its file name or another
// installation or trust domain than the other issuers; a key that does not
// match its certificate or whose file other users may read or anyone but
// its owner may write; any other file; and a directory with no issuer.
func LoadSecretBackend(dir string, now time.Time) (*SecretBackend, error) {
	anchor, err := readCert(filepath.Join(dir, FileAnchor))
	if err != nil {
		return nil, fmt.Errorf("%w: anchor: %w", errBackend, err)
	}
	if !anchor.IsCA || !isP256(anchor.PublicKey) {
		return nil, fmt.Errorf("%w: the anchor is not a CA certificate with an ECDSA P-256 key", errBackend)
	}
	gens, err := listGenerations(dir)
	if err != nil {
		return nil, err
	}
	if len(gens) == 0 {
		return nil, fmt.Errorf("%w: no issuer in %s", errBackend, dir)
	}
	b := &SecretBackend{anchor: anchor, issuers: map[uint64]issuer{}}
	roots := x509.NewCertPool()
	roots.AddCert(anchor)
	for i, g := range gens {
		// Only the current (highest) generation must be valid now: an
		// earlier generation's issuer may have expired while its history
		// stays valid, and a sidecar must still start (and reload) a year
		// after the install. An earlier issuer is checked at its own
		// notBefore (signed by the anchor, the issuer profile, the name).
		at := now
		if i < len(gens)-1 {
			at = time.Time{}
		}
		iss, name, err := loadIssuer(dir, g, roots, anchor, at)
		if err != nil {
			return nil, fmt.Errorf("%w: generation %d: %w", errBackend, g, err)
		}
		if b.installID == nil {
			b.trustDomain, b.installID = name.TrustDomain, name.InstallID
		} else if name.TrustDomain != b.trustDomain || string(name.InstallID) != string(b.installID) {
			return nil, fmt.Errorf("%w: generation %d names another installation or trust domain than the other issuers", errBackend, g)
		}
		b.issuers[g] = iss
	}
	return b, nil
}

// listGenerations returns the generations of dir's issuer files, ascending,
// and refuses unexpected files and unpaired certificates or keys. Kubernetes
// Secret volumes hold hidden entries (..data and the timestamped directory),
// which are skipped.
func listGenerations(dir string) ([]uint64, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("%w: read %s: %w", errBackend, dir, err)
	}
	certs, keys := map[uint64]bool{}, map[uint64]bool{}
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, ".") || name == FileAnchor {
			continue
		}
		rest, ok := strings.CutPrefix(name, issuerFilePrefix)
		if !ok {
			return nil, fmt.Errorf("%w: unexpected file %q", errBackend, name)
		}
		var into map[uint64]bool
		switch {
		case strings.HasSuffix(rest, certSuffix):
			rest, into = strings.TrimSuffix(rest, certSuffix), certs
		case strings.HasSuffix(rest, keySuffix):
			rest, into = strings.TrimSuffix(rest, keySuffix), keys
		default:
			return nil, fmt.Errorf("%w: unexpected file %q", errBackend, name)
		}
		g, err := strconv.ParseUint(rest, 10, 64)
		if err != nil || g == 0 || g > grantverify.MaxAuthorityGeneration || strconv.FormatUint(g, 10) != rest {
			return nil, fmt.Errorf("%w: file %q names no generation from 1 to %d", errBackend, name, grantverify.MaxAuthorityGeneration)
		}
		into[g] = true
	}
	var gens []uint64
	for g := range certs {
		if !keys[g] {
			return nil, fmt.Errorf("%w: generation %d has a certificate and no key", errBackend, g)
		}
		gens = append(gens, g)
	}
	for g := range keys {
		if !certs[g] {
			return nil, fmt.Errorf("%w: generation %d has a key and no certificate", errBackend, g)
		}
	}
	slices.Sort(gens)
	return gens, nil
}

// loadIssuer reads and checks generation g's issuer, verifying its chain at
// now (the zero time: at the first instant both the issuer and the anchor
// were valid).
func loadIssuer(dir string, g uint64, roots *x509.CertPool, anchor *x509.Certificate, now time.Time) (issuer, grantverify.AuthorityName, error) {
	cert, err := readCert(filepath.Join(dir, IssuerCertFile(g)))
	if err != nil {
		return issuer{}, grantverify.AuthorityName{}, err
	}
	if !cert.IsCA || !cert.BasicConstraintsValid || cert.MaxPathLen != 0 || !cert.MaxPathLenZero ||
		cert.KeyUsage&x509.KeyUsageCertSign == 0 || !isP256(cert.PublicKey) {
		return issuer{}, grantverify.AuthorityName{}, errors.New("the issuer is not a path length 0 CA with an ECDSA P-256 key")
	}
	if now.IsZero() {
		now = cert.NotBefore
		if anchor.NotBefore.After(now) {
			now = anchor.NotBefore
		}
	}
	if !mutationOff(guardIssuerUnderAnchor) {
		if _, err := cert.Verify(x509.VerifyOptions{Roots: roots, CurrentTime: now,
			KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny}}); err != nil {
			return issuer{}, grantverify.AuthorityName{}, errors.New("the issuer does not verify to the anchor now")
		}
	}
	name, err := grantverify.CertAuthorityName(cert, "")
	if err != nil {
		return issuer{}, grantverify.AuthorityName{}, fmt.Errorf("the issuer names no authority: %w", err)
	}
	if name.Generation != g {
		return issuer{}, grantverify.AuthorityName{}, fmt.Errorf("the issuer names generation %d", name.Generation)
	}
	key, err := readKey(filepath.Join(dir, IssuerKeyFile(g)))
	if err != nil {
		return issuer{}, grantverify.AuthorityName{}, err
	}
	pub, _ := cert.PublicKey.(*ecdsa.PublicKey) // isP256 checked the type
	if !key.PublicKey.Equal(pub) {
		return issuer{}, grantverify.AuthorityName{}, errors.New("the key does not match the certificate")
	}
	return issuer{cert: cert, key: key}, name, nil
}

// readCert reads a file holding exactly one PEM certificate.
func readCert(path string) (*x509.Certificate, error) {
	data, err := os.ReadFile(path) // #nosec G304 -- a file of the administrator-chosen custody directory
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", filepath.Base(path), err)
	}
	block, rest := pem.Decode(data)
	if block == nil || block.Type != pemCertificate || len(block.Headers) != 0 || len(strings.TrimSpace(string(rest))) != 0 {
		return nil, fmt.Errorf("%s does not hold exactly one PEM certificate", filepath.Base(path))
	}
	c, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("%s does not parse as a certificate", filepath.Base(path))
	}
	return c, nil
}

// readKey reads a file holding exactly one PKCS#8 ECDSA P-256 key. The file
// must give other users no access and nobody but its owner write access
// (group read is allowed: a Secret volume with an fsGroup is group
// readable).
func readKey(path string) (*ecdsa.PrivateKey, error) {
	if runtime.GOOS != "windows" {
		fi, err := os.Stat(path)
		if err != nil {
			return nil, fmt.Errorf("stat %s: %w", filepath.Base(path), err)
		}
		if perm := fi.Mode().Perm(); perm&0o037 != 0 {
			return nil, fmt.Errorf("%s has mode %#o: other users must have no access and the group no write access (use 0400 or 0440)",
				filepath.Base(path), perm)
		}
	}
	data, err := os.ReadFile(path) // #nosec G304 -- a file of the administrator-chosen custody directory
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", filepath.Base(path), err)
	}
	block, rest := pem.Decode(data)
	if block == nil || block.Type != pemPrivateKey || len(block.Headers) != 0 || len(strings.TrimSpace(string(rest))) != 0 {
		return nil, fmt.Errorf("%s does not hold exactly one PEM private key", filepath.Base(path))
	}
	k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("%s is not a PKCS#8 key", filepath.Base(path))
	}
	key, ok := k.(*ecdsa.PrivateKey)
	if !ok || key.Curve != elliptic.P256() {
		return nil, fmt.Errorf("%s is not an ECDSA P-256 key", filepath.Base(path))
	}
	return key, nil
}

// isP256 reports whether key is an ECDSA P-256 public key.
func isP256(key any) bool {
	pub, ok := key.(*ecdsa.PublicKey)
	return ok && pub.Curve == elliptic.P256()
}

// Anchor returns the authority anchor certificate.
func (b *SecretBackend) Anchor() *x509.Certificate { return b.anchor }

// TrustDomain returns the trust domain every issuer names.
func (b *SecretBackend) TrustDomain() string { return b.trustDomain }

// InstallID returns the install_id every issuer names.
func (b *SecretBackend) InstallID() []byte { return append([]byte(nil), b.installID...) }

// Generations returns the certified generations, ascending.
func (b *SecretBackend) Generations() []uint64 {
	gens := make([]uint64, 0, len(b.issuers))
	for g := range b.issuers {
		gens = append(gens, g)
	}
	slices.Sort(gens)
	return gens
}

// Issuer returns generation g's issuer certificate and signer.
func (b *SecretBackend) Issuer(g uint64) (*x509.Certificate, crypto.Signer, bool) {
	iss, ok := b.issuers[g]
	if !ok {
		return nil, nil, false
	}
	return iss.cert, iss.key, true
}
