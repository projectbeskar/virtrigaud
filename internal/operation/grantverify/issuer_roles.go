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
	"crypto/x509"
	"fmt"
	"slices"
)

// A generation issuer's roles are named by certificate policy identifiers
// in the issuer certificate (the certificate policies extension, not
// critical, so a verifier that ignores roles still accepts the chain):
//
//   - grant-issuer: the issuer certifies grant-signing keys;
//   - eal: the issuer signs external authority log records.
//
// The identifiers sit under a UUID arc (2.25, ITU-T X.667), which needs no
// registration. An issuer certified by the ceremony principal for a new
// generation carries both; the manager verifies them before it records the
// certificate.

// issuerRoleArc is the 2.25 UUID arc of the issuer role identifiers
// (UUID a6608a61-467e-4c06-bd68-2e3b6fff75f0).
const issuerRoleArc = "2.25.221153114478189080533477121074187433456"

// Issuer roles.
const (
	// IssuerRoleGrantIssuer names the grant-issuer role.
	IssuerRoleGrantIssuer = "grant-issuer"
	// IssuerRoleEAL names the external authority log role.
	IssuerRoleEAL = "eal"
)

// issuerRoleOIDs maps each role to its policy identifier's text form.
var issuerRoleOIDs = map[string]string{
	IssuerRoleGrantIssuer: issuerRoleArc + ".1",
	IssuerRoleEAL:         issuerRoleArc + ".2",
}

// IssuerRolePolicies returns the certificate policy identifiers of roles,
// in the order given, for an issuer certificate template's Policies.
func IssuerRolePolicies(roles ...string) ([]x509.OID, error) {
	out := make([]x509.OID, 0, len(roles))
	for _, r := range roles {
		s, ok := issuerRoleOIDs[r]
		if !ok {
			return nil, fmt.Errorf("unknown issuer role %q", r)
		}
		oid, err := x509.ParseOID(s)
		if err != nil {
			return nil, fmt.Errorf("issuer role %q: %w", r, err)
		}
		out = append(out, oid)
	}
	return out, nil
}

// IssuerRoles returns the issuer roles c's certificate policies name, in
// role-name order; policies of other identifiers are ignored.
func IssuerRoles(c *x509.Certificate) []string {
	var out []string
	for role, s := range issuerRoleOIDs {
		want, err := x509.ParseOID(s)
		if err != nil {
			continue
		}
		for _, p := range c.Policies {
			if p.Equal(want) {
				out = append(out, role)
				break
			}
		}
	}
	slices.Sort(out)
	return out
}
