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

// mutationGuard names a safety check of the custody that a mutation test
// build can switch off, so that a test proves it notices the check's
// removal. In every ordinary build mutationOff is a constant false and the
// compiler removes the branch; only a test binary built with the
// virtrigaud_mutation build tag reads the VIRTRIGAUD_MUTATION environment
// variable.
type mutationGuard string

// The custody's mutation guards.
const (
	// guardUnknownRequestField: the sidecar refuses a certify request with
	// a field it does not know, so a caller cannot ask for a validity.
	guardUnknownRequestField mutationGuard = "custody-unknown-request-field"
	// guardKeyCurve: the sidecar certifies ECDSA P-256 grant keys only.
	guardKeyCurve mutationGuard = "custody-key-curve"
	// guardPeerUID: the sidecar closes connections from every user but the
	// allowed one.
	guardPeerUID mutationGuard = "custody-peer-uid"
	// guardIssuerUnderAnchor: the Secret backend refuses an issuer that
	// does not verify to the anchor.
	guardIssuerUnderAnchor mutationGuard = "custody-issuer-under-anchor"
	// guardLeafKeyMatch: the manager refuses a certified leaf that does not
	// carry its grant key.
	guardLeafKeyMatch mutationGuard = "custody-leaf-key-match"
	// guardLeafChainCheck: the manager refuses a certified leaf an agent
	// would refuse (profile, authority name, lifetime, chain).
	guardLeafChainCheck mutationGuard = "custody-leaf-chain-check"
	// guardRenewAtHalfLife: the manager replaces its grant key once it is
	// GrantKeyRenewAfter old.
	guardRenewAtHalfLife mutationGuard = "custody-renew-at-half-life"
	// guardPreflightRefusal: a failing custody preflight drops the grant
	// key.
	guardPreflightRefusal mutationGuard = "custody-preflight-refusal"
	// guardRoundTimeout: each preflight and sidecar call of a round is
	// bounded by a timeout, so a hung call refuses.
	guardRoundTimeout mutationGuard = "custody-round-timeout"
	// guardPeerUIDRequired: the sidecar refuses to serve on Linux without
	// an allowed peer user unless explicitly told to.
	guardPeerUIDRequired mutationGuard = "custody-peer-uid-required"
	// guardRecordInputShape: the sidecar signs with an issuer key's record
	// role only the frame of a well-formed authority log record of its
	// install and the named generation.
	guardRecordInputShape mutationGuard = "custody-record-input-shape"
	// guardRecordSignatureCheck: the manager refuses a record signature
	// that does not verify under its own generation's issuer.
	guardRecordSignatureCheck mutationGuard = "custody-record-signature-check"
	// guardRecordCurrentGeneration: the sidecar signs records only at the
	// generation the manager declared.
	guardRecordCurrentGeneration mutationGuard = "custody-record-current-generation"
	// guardRecordNextOnlyCeremony: at a declared next generation the
	// sidecar signs only a restore ceremony's own records.
	guardRecordNextOnlyCeremony mutationGuard = "custody-record-next-only-ceremony"
	// guardDeclareMonotone: a declared record or grant generation never
	// goes down within one sidecar process.
	guardDeclareMonotone mutationGuard = "custody-declare-monotone"
	// guardCertifyDeclaredOnly: grant keys are certified only under the
	// declared grant generation.
	guardCertifyDeclaredOnly mutationGuard = "custody-certify-declared-only"
	// guardReloadRateLimit: reloads are rate limited.
	guardReloadRateLimit mutationGuard = "custody-reload-rate-limit"
	// guardReloadSameAuthority: a reload is refused when the keys name
	// another anchor, trust domain or install, or lack a generation the
	// sidecar held.
	guardReloadSameAuthority mutationGuard = "custody-reload-same-authority"
	// guardLoadIssuerChecked: the manager uses a generation's issuer only
	// after checking that it verifies to its pinned anchor and names that
	// generation of its authority.
	guardLoadIssuerChecked mutationGuard = "custody-load-issuer-checked"
	// guardGrantKeyDroppedFirst: moving to a new generation drops the old
	// grant key before a new one is asked for.
	guardGrantKeyDroppedFirst mutationGuard = "custody-grant-key-dropped-first"
	// guardGrantGate: the signer neither moves its grant key to nor signs
	// at a generation the grant gate refuses.
	guardGrantGate mutationGuard = "custody-grant-gate"
)

// mutationGuards lists every custody mutation guard.
func mutationGuards() []mutationGuard {
	return []mutationGuard{guardUnknownRequestField, guardKeyCurve, guardPeerUID, guardIssuerUnderAnchor,
		guardLeafKeyMatch, guardLeafChainCheck, guardRenewAtHalfLife, guardPreflightRefusal, guardRoundTimeout,
		guardPeerUIDRequired, guardRecordInputShape, guardRecordSignatureCheck,
		guardRecordCurrentGeneration, guardRecordNextOnlyCeremony, guardDeclareMonotone, guardCertifyDeclaredOnly,
		guardReloadRateLimit, guardReloadSameAuthority, guardLoadIssuerChecked,
		guardGrantKeyDroppedFirst, guardGrantGate}
}
