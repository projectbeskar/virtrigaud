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

package grantverify

import (
	"bytes"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// The authority generation is bound to the certificate chain: the path
// length 0 issuer names exactly one generation in its URI subject
// alternative name, the grant-signing leaf names the same generation and the
// role "grant", and a grant body's authority_generation must equal it. A leaf
// certified by an older generation's issuer therefore cannot claim a newer
// generation, which is what makes a minimum generation (and so every
// "retire the old keys by moving the generation" mechanism) enforceable.
//
// The names are
//
//	issuer: spiffe://<trust domain>/virtrigaud/authority/<install>/g<generation>
//	leaf:   spiffe://<trust domain>/virtrigaud/authority/<install>/g<generation>/grant
//
// where <install> is the 32 lowercase hexadecimal characters of the 16-byte
// install_id and <generation> is a decimal number from 1 to
// MaxAuthorityGeneration without leading zeros.

// MaxAuthorityGeneration is the highest authority generation a certificate
// may name and a verifier accepts. A grant naming a higher one is refused,
// whatever its chain.
const MaxAuthorityGeneration uint64 = 1<<23 - 1

// MaxLeafLifetime is the longest validity span (notAfter minus notBefore) of
// a grant-signing leaf a verifier accepts: the one-hour grant-key lifetime
// the custody sets plus five minutes of skew. A longer leaf is refused even
// when its issuer signed it, so whoever holds an issuer key cannot mint a
// long-lived grant key. Changing it needs a new agent release, deliberately.
const MaxLeafLifetime = time.Hour + 5*time.Minute

// spiffeScheme is the URI scheme of every authority name.
const spiffeScheme = "spiffe"

// authorityPathPrefix starts the path of every authority name.
const authorityPathPrefix = "/virtrigaud/authority/"

// GrantRole is the last path segment of a grant-signing leaf's authority
// name.
const GrantRole = "grant"

// maxTrustDomainLen bounds a trust domain (a DNS name's length).
const maxTrustDomainLen = 255

// AuthorityName is the authority an issuer or grant-signing leaf names.
type AuthorityName struct {
	// TrustDomain is the SPIFFE trust domain.
	TrustDomain string
	// InstallID is the 16-byte install_id.
	InstallID []byte
	// Generation is the authority generation, 1 to MaxAuthorityGeneration.
	Generation uint64
}

// errAuthorityName is wrapped by every malformed-name error.
var errAuthorityName = errors.New("not an authority name")

// AuthorityIssuerURI returns the URI subject alternative name of the path
// length 0 issuer of generation for installID in trustDomain.
func AuthorityIssuerURI(trustDomain string, installID []byte, generation uint64) (*url.URL, error) {
	return authorityURI(trustDomain, installID, generation, "")
}

// GrantLeafURI returns the URI subject alternative name of a grant-signing
// leaf certified by the issuer of generation for installID in trustDomain.
func GrantLeafURI(trustDomain string, installID []byte, generation uint64) (*url.URL, error) {
	return authorityURI(trustDomain, installID, generation, GrantRole)
}

// authorityURI builds an authority name, with role as a last segment when
// not empty.
func authorityURI(trustDomain string, installID []byte, generation uint64, role string) (*url.URL, error) {
	if err := validTrustDomain(trustDomain); err != nil {
		return nil, err
	}
	if len(installID) != IDLen {
		return nil, fmt.Errorf("%w: the install id is %d bytes, not %d", errAuthorityName, len(installID), IDLen)
	}
	if generation == 0 || generation > MaxAuthorityGeneration {
		return nil, fmt.Errorf("%w: generation %d is outside 1 to %d", errAuthorityName, generation, MaxAuthorityGeneration)
	}
	p := authorityPathPrefix + hex.EncodeToString(installID) + "/g" + strconv.FormatUint(generation, 10)
	if role != "" {
		p += "/" + role
	}
	return &url.URL{Scheme: spiffeScheme, Host: trustDomain, Path: p}, nil
}

// ParseAuthorityURI parses an authority name; role is "" for an issuer and
// GrantRole for a grant-signing leaf. It refuses another scheme, user info, a
// port, a query, a fragment, path escapes, upper-case hexadecimal, a leading
// zero and a generation outside 1 to MaxAuthorityGeneration, and finally
// requires u to render exactly as the canonical name.
//
// u is already parsed (x509 parses a certificate's URI SANs), so what parsing
// normalises is no longer visible here: an upper-case scheme, or an empty
// fragment marker ("#") after an otherwise exact name, is accepted as the
// canonical name it parses to. Both still name the same authority.
func ParseAuthorityURI(u *url.URL, role string) (AuthorityName, error) {
	if u == nil || u.Scheme != spiffeScheme || u.Opaque != "" || u.User != nil || u.RawQuery != "" ||
		u.ForceQuery || u.Fragment != "" || u.RawFragment != "" || u.RawPath != "" || u.Port() != "" {
		return AuthorityName{}, fmt.Errorf("%w: not a plain spiffe URI", errAuthorityName)
	}
	if err := validTrustDomain(u.Host); err != nil {
		return AuthorityName{}, err
	}
	rest, ok := strings.CutPrefix(u.Path, authorityPathPrefix)
	if !ok {
		return AuthorityName{}, fmt.Errorf("%w: the path is not under %s", errAuthorityName, authorityPathPrefix)
	}
	parts := strings.Split(rest, "/")
	want := 2
	if role != "" {
		want = 3
	}
	if len(parts) != want || (role != "" && parts[2] != role) {
		return AuthorityName{}, fmt.Errorf("%w: the path has the wrong segments", errAuthorityName)
	}
	install, err := parseInstallHex(parts[0])
	if err != nil {
		return AuthorityName{}, err
	}
	g, err := parseGeneration(parts[1])
	if err != nil {
		return AuthorityName{}, err
	}
	canonical, err := authorityURI(u.Host, install, g, role)
	if err != nil || canonical.String() != u.String() {
		return AuthorityName{}, fmt.Errorf("%w: not the canonical form", errAuthorityName)
	}
	return AuthorityName{TrustDomain: u.Host, InstallID: install, Generation: g}, nil
}

// parseInstallHex parses 32 lowercase hexadecimal characters.
func parseInstallHex(s string) ([]byte, error) {
	if len(s) != 2*IDLen || strings.ToLower(s) != s {
		return nil, fmt.Errorf("%w: the install segment is not %d lowercase hexadecimal characters", errAuthorityName, 2*IDLen)
	}
	b, err := hex.DecodeString(s)
	if err != nil {
		return nil, fmt.Errorf("%w: the install segment is not hexadecimal", errAuthorityName)
	}
	return b, nil
}

// parseGeneration parses "g<decimal>" with no leading zero and a value from 1
// to MaxAuthorityGeneration.
func parseGeneration(s string) (uint64, error) {
	digits, ok := strings.CutPrefix(s, "g")
	if !ok || digits == "" || digits[0] == '0' || len(digits) > 20 {
		return 0, fmt.Errorf("%w: the generation segment is not g<decimal>", errAuthorityName)
	}
	for _, c := range digits {
		if c < '0' || c > '9' {
			return 0, fmt.Errorf("%w: the generation segment is not g<decimal>", errAuthorityName)
		}
	}
	g, err := strconv.ParseUint(digits, 10, 64)
	if err != nil || g > MaxAuthorityGeneration {
		return 0, fmt.Errorf("%w: the generation is above %d", errAuthorityName, MaxAuthorityGeneration)
	}
	return g, nil
}

// validTrustDomain accepts a SPIFFE trust domain: 1 to 255 characters of
// lowercase letters, digits, '.', '-' and '_'.
func validTrustDomain(td string) error {
	if td == "" || len(td) > maxTrustDomainLen {
		return fmt.Errorf("%w: the trust domain is empty or too long", errAuthorityName)
	}
	for _, c := range td {
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '.' && c != '-' && c != '_' {
			return fmt.Errorf("%w: the trust domain has a character outside [a-z0-9._-]", errAuthorityName)
		}
	}
	return nil
}

// CertAuthorityName returns the authority c names: c must carry exactly one
// subject alternative name, a URI that ParseAuthorityURI accepts with role,
// and no DNS name, e-mail address or IP address.
func CertAuthorityName(c *x509.Certificate, role string) (AuthorityName, error) {
	if len(c.DNSNames) != 0 || len(c.EmailAddresses) != 0 || len(c.IPAddresses) != 0 || len(c.URIs) != 1 {
		return AuthorityName{}, fmt.Errorf("%w: the certificate does not carry exactly one URI subject alternative name", errAuthorityName)
	}
	return ParseAuthorityURI(c.URIs[0], role)
}

// chainAuthority checks the authority names of a grant chain: the issuer
// names an authority, the leaf names the same trust domain, installation and
// generation with the role "grant", and the leaf is valid for at most
// MaxLeafLifetime. It returns the issuer's authority.
func chainAuthority(leaf, issuer *x509.Certificate) (AuthorityName, *Refusal) {
	if !mutationOff(guardLeafLifetimeCap) && leaf.NotAfter.Sub(leaf.NotBefore) > MaxLeafLifetime {
		return AuthorityName{}, unauthenticated(RuleLeafLifetime, "the grant-signing leaf is valid for longer than %s", MaxLeafLifetime)
	}
	name, err := CertAuthorityName(issuer, "")
	if err != nil {
		return AuthorityName{}, unauthenticated(RuleGenerationBinding, "the issuer names no authority generation")
	}
	if mutationOff(guardLeafAuthorityName) {
		return name, nil
	}
	leafName, err := CertAuthorityName(leaf, GrantRole)
	if err != nil {
		return AuthorityName{}, unauthenticated(RuleGenerationBinding, "the leaf names no grant-signing authority")
	}
	if !leafName.equal(name) {
		return AuthorityName{}, unauthenticated(RuleGenerationBinding, "the leaf and the issuer name different authorities")
	}
	return name, nil
}

// equal reports whether a and b name the same authority.
func (a AuthorityName) equal(b AuthorityName) bool {
	return a.TrustDomain == b.TrustDomain && a.Generation == b.Generation && bytes.Equal(a.InstallID, b.InstallID)
}

// checkGenerationBinding refuses a body whose authority_generation or
// install_id is not the one the chain's issuer names.
func checkGenerationBinding(authority AuthorityName, generation uint64, installID []byte) *Refusal {
	if mutationOff(guardGenerationBinding) {
		return nil
	}
	if generation != authority.Generation {
		return unauthenticated(RuleGenerationBinding, "authority_generation %d is not the generation %d the issuer names",
			generation, authority.Generation)
	}
	if !bytes.Equal(installID, authority.InstallID) {
		return unauthenticated(RuleGenerationBinding, "the issuer names another installation")
	}
	return nil
}
