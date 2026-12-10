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

import "time"

// The sidecar's protocol: JSON over HTTP/1.1 on a Unix socket. It is internal
// to one pod (the manager and its sidecar ship together), not a public
// contract.
const (
	// PathGrantKeys certifies a grant key (POST CertifyRequest,
	// CertifyResponse).
	PathGrantKeys = "/v1/grant-keys"
	// PathGenerations lists the certified generations (GET,
	// GenerationsResponse).
	PathGenerations = "/v1/generations"
	// PathChain returns a generation's public chain (GET with the query
	// parameter QueryGeneration, ChainResponse).
	PathChain = "/v1/chain"
	// QueryGeneration names the generation of PathChain.
	QueryGeneration = "generation"
	// PathAuthorityRecords signs an external authority log record with a
	// generation issuer's key in its record role (POST RecordSignRequest,
	// RecordSignResponse).
	PathAuthorityRecords = "/v1/authority-records"
	// PathReload loads the issuer keys again (POST, no body,
	// GenerationsResponse): the manager asks for it once the ceremony
	// principal added a generation's issuer to the custody, so the new
	// generation is used without a restart.
	PathReload = "/v1/reload"
	// PathDeclare declares the generations the sidecar signs at (POST
	// DeclareRequest): the record generation, a prepared next one, and
	// the grant generation.
	PathDeclare = "/v1/declare"
)

// Grant-key lifetime and renewal.
const (
	// GrantKeyLifetime is the validity the sidecar gives a grant key, from
	// its own clock. The caller cannot choose it.
	GrantKeyLifetime = time.Hour
	// GrantKeyBackdate is how far before the sidecar's now a grant key
	// becomes valid, so that an agent whose clock is up to five minutes
	// behind accepts a fresh key. GrantKeyLifetime plus GrantKeyBackdate is
	// exactly grantverify.MaxLeafLifetime, which agents accept.
	GrantKeyBackdate = 5 * time.Minute
	// GrantKeyRenewAfter is the age at which the manager replaces its grant
	// key: half the lifetime, so a key always has 30 minutes left when its
	// successor is asked for.
	GrantKeyRenewAfter = 30 * time.Minute
)

// maxRequestBytes bounds a request body.
const maxRequestBytes = 4 << 10

// maxRecordRequestBytes bounds a record signing request body (a record of
// up to operation.MaxAuthorityRecordBytes, base64 in JSON).
const maxRecordRequestBytes = 2 << 20

// maxResponseBytes bounds a response body the client reads.
const maxResponseBytes = 64 << 10

// CertifyRequest asks the sidecar to certify a grant key. It has no validity
// field: the sidecar sets notBefore and notAfter, and refuses a request with
// any field it does not know.
type CertifyRequest struct {
	// Generation is the authority generation whose issuer certifies the key.
	Generation uint64 `json:"generation"`
	// PublicKey is the grant key's ECDSA P-256 public key, PKIX DER.
	PublicKey []byte `json:"publicKey"`
}

// CertifyResponse is a certified grant key's chain.
type CertifyResponse struct {
	// Leaf is the grant-signing leaf, DER.
	Leaf []byte `json:"leaf"`
	// Issuer is the generation's issuer certificate, DER.
	Issuer []byte `json:"issuer"`
}

// RecordSignRequest asks the sidecar to sign an external authority log
// record. The sidecar signs only an input that
// operation.CheckAuthorityRecordInput accepts for its install and the named
// generation.
type RecordSignRequest struct {
	// Generation is the authority generation whose issuer signs.
	Generation uint64 `json:"generation"`
	// Input is the record's signature input
	// (operation.AuthorityRecordSignatureInput).
	Input []byte `json:"input"`
}

// RecordSignResponse is a record's signature and the issuer that made it.
type RecordSignResponse struct {
	// Signature is the ECDSA signature over SHA-256 of the input, ASN.1 DER,
	// low-S.
	Signature []byte `json:"signature"`
	// Issuer is the generation's issuer certificate, DER.
	Issuer []byte `json:"issuer"`
}

// GenerationsResponse lists the generations the sidecar can certify for.
type GenerationsResponse struct {
	// TrustDomain is the trust domain every issuer names.
	TrustDomain string `json:"trustDomain"`
	// InstallID is the 16-byte install_id every issuer names.
	InstallID []byte `json:"installId"`
	// Generations are the certified generations, ascending.
	Generations []uint64 `json:"generations"`
}

// ChainResponse is a generation's public chain.
type ChainResponse struct {
	// Issuer is the generation's issuer certificate, DER.
	Issuer []byte `json:"issuer"`
	// Anchor is the authority anchor, DER.
	Anchor []byte `json:"anchor"`
}

// errorResponse is the body of every refusal. It never carries key
// material or request bytes.
type errorResponse struct {
	// Error is a short reason.
	Error string `json:"error"`
}
