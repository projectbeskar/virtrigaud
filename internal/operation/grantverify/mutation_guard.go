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

// mutationGuard names a safety check of the verifier that a mutation test
// build can switch off, so that a test proves it notices the check's
// removal (as the per-host agent's and the manager's guards do). In every
// ordinary build mutationOff is a constant false and the compiler removes
// the branch; only a test binary built with the virtrigaud_mutation build tag
// reads the VIRTRIGAUD_MUTATION environment variable.
type mutationGuard string

// The verifier's mutation guards.
const (
	// guardGenerationBinding: a body's authority_generation and install_id
	// are those the chain's issuer names.
	guardGenerationBinding mutationGuard = "verify-generation-binding"
	// guardLeafAuthorityName: the leaf names the issuer's authority with the
	// grant role.
	guardLeafAuthorityName mutationGuard = "verify-leaf-authority-name"
	// guardLeafLifetimeCap: a grant-signing leaf is valid for at most
	// MaxLeafLifetime.
	guardLeafLifetimeCap mutationGuard = "verify-leaf-lifetime-cap"
	// guardOperationSessionRequired: an OPERATION grant at grant_version 3 names a
	// 16-byte attestation session.
	guardOperationSessionRequired mutationGuard = "verify-operation-session-required"
	// guardAttestFencingFields: an attestation grant at grant_version 3 carries
	// eal_seq, issued_floor and ledger_hw_acked.
	guardAttestFencingFields mutationGuard = "verify-attest-fencing-fields"
	// guardActivateFields: an activation grant carries eal_seq and a 16-byte
	// attestation session.
	guardActivateFields mutationGuard = "verify-activate-fields"
	// guardCeremonyDigestRefused: a version 3 grant of a kind that carries
	// no ceremony record (a time synchronisation) and names one (29) is
	// refused.
	guardCeremonyDigestRefused mutationGuard = "verify-ceremony-digest-refused"
	// guardCeremonyRecordPaired: a grant names a ceremony record exactly
	// when its request carries one.
	guardCeremonyRecordPaired mutationGuard = "verify-ceremony-record-paired"
	// guardCeremonyRecordDigest: the ceremony record's body digest is the
	// grant's ceremony_record_digest.
	guardCeremonyRecordDigest mutationGuard = "verify-ceremony-record-digest"
	// guardCeremonyRecordProvider: the ceremony record is for the grant's
	// Provider.
	guardCeremonyRecordProvider mutationGuard = "verify-ceremony-record-provider"
	// guardCeremonyRecordGeneration: the ceremony record moves to, and is
	// signed under, the grant's authority generation.
	guardCeremonyRecordGeneration mutationGuard = "verify-ceremony-record-generation"
	// guardCeremonyRecordSigner: the ceremony record is signed by the very
	// issuer of the grant's chain.
	guardCeremonyRecordSigner mutationGuard = "verify-ceremony-record-signer"
	// guardCeremonyRecordRole: that issuer carries the authority log role.
	guardCeremonyRecordRole mutationGuard = "verify-ceremony-record-role"
	// guardCeremonyRecordSignature: the ceremony record's signature
	// verifies.
	guardCeremonyRecordSignature mutationGuard = "verify-ceremony-record-signature"
	// guardCeremonyTailExact: a restore record's acknowledged tail lists
	// exactly its keys and acknowledges only those, not the gaps between.
	guardCeremonyTailExact mutationGuard = "verify-ceremony-tail-exact"
	// guardCeremonyOldHeadGeneration: a restore record names its old head
	// record's authority generation, within the old head's incarnation and
	// below the new generation.
	guardCeremonyOldHeadGeneration mutationGuard = "verify-ceremony-old-head-generation"
	// guardCeremonySiteRestore: a restore record of a site restore is
	// accepted, and reported as one (the host enters restored mode).
	guardCeremonySiteRestore mutationGuard = "verify-ceremony-site-restore"
	// guardEpochHolderNonzero: a version 3 grant's epoch has a holder that is
	// not all zero.
	guardEpochHolderNonzero mutationGuard = "verify-epoch-holder-nonzero"
	// guardTimeSyncFields: a time synchronisation grant carries a 16-byte
	// time challenge nonce and none of the other kinds' fields.
	guardTimeSyncFields mutationGuard = "verify-time-sync-fields"
	// guardResetKeyRefused: an ordinary grant whose chain carries a pinned
	// reset issuer's key is refused.
	guardResetKeyRefused mutationGuard = "verify-reset-key-refused"
	// guardResetBodyFloorBelow: a RESET grant's reset floor lies below its
	// precondition floor.
	guardResetBodyFloorBelow mutationGuard = "verify-reset-body-floor-below"
	// guardResetNotAfter: a RESET grant's not_after is after the host's
	// wall clock.
	guardResetNotAfter mutationGuard = "verify-reset-not-after"
	// guardResetIssuerPinned: a RESET grant's issuer is a current pinned
	// reset issuer.
	guardResetIssuerPinned mutationGuard = "verify-reset-issuer-pinned"
	// guardResetLeafWindow: a reset leaf is at most two hours wide, lies
	// after the reset floor and covers the host's clock floor.
	guardResetLeafWindow mutationGuard = "verify-reset-leaf-window"
	// guardResetRecordDigest: the reset record is the one the grant names.
	guardResetRecordDigest mutationGuard = "verify-reset-record-digest"
	// guardResetRecordAuthority: the reset record's signer is the authority
	// issuer of the grant's generation under a pinned anchor.
	guardResetRecordAuthority mutationGuard = "verify-reset-record-authority"
	// guardResetRecordGenerationFloor: the reset record's generation floor
	// is one below its generation.
	guardResetRecordGenerationFloor mutationGuard = "verify-reset-record-generation-floor"
	// guardResetRecordBinding: the reset record names the grant's host,
	// enrolment, request, challenge, floors and its signer's certificate.
	guardResetRecordBinding mutationGuard = "verify-reset-record-binding"
	// guardResetRecordKeyDigests: the reset record carries one distinct key
	// digest per custody source.
	guardResetRecordKeyDigests mutationGuard = "verify-reset-record-key-digests"
	// guardResetApprovers: the reset record names at least two distinct
	// approvers.
	guardResetApprovers mutationGuard = "verify-reset-approvers"
	// guardAdminFields: an administrative grant carries a target namespace,
	// a request uid, an action of the closed set, a 32-byte spec digest, a
	// 16-byte single-use nonce and an authority log position.
	guardAdminFields mutationGuard = "verify-admin-fields"
	// guardAdminPrecondition: an administrative grant's precondition names
	// exactly a 16-byte store.
	guardAdminPrecondition mutationGuard = "verify-admin-precondition"
	// guardAdminRecordPaired: a jump approval names a host action record
	// digest and a quarantine names none.
	guardAdminRecordPaired mutationGuard = "verify-admin-record-paired"
	// guardAdminRecordDigest: the host action record's body digest is the
	// one the grant names.
	guardAdminRecordDigest mutationGuard = "verify-admin-record-digest"
	// guardAdminRecordKind: the record is a host action record naming the
	// jump approval.
	guardAdminRecordKind mutationGuard = "verify-admin-record-kind"
	// guardAdminRecordBinding: the host action record names the grant's
	// host, enrolment, request, spec digest, store and epoch counter.
	guardAdminRecordBinding mutationGuard = "verify-admin-record-binding"
)

// mutationGuards lists every verifier mutation guard.
func mutationGuards() []mutationGuard {
	return []mutationGuard{guardGenerationBinding, guardLeafAuthorityName, guardLeafLifetimeCap, guardOperationSessionRequired,
		guardAttestFencingFields, guardActivateFields, guardCeremonyDigestRefused, guardCeremonyRecordPaired,
		guardCeremonyRecordDigest, guardCeremonyRecordProvider, guardCeremonyRecordGeneration, guardCeremonyRecordSigner,
		guardCeremonyRecordRole, guardCeremonyRecordSignature, guardCeremonyTailExact,
		guardCeremonyOldHeadGeneration, guardCeremonySiteRestore,
		guardEpochHolderNonzero, guardTimeSyncFields, guardResetKeyRefused, guardResetBodyFloorBelow, guardResetNotAfter,
		guardResetIssuerPinned, guardResetLeafWindow, guardResetRecordDigest, guardResetRecordAuthority,
		guardResetRecordGenerationFloor, guardResetRecordBinding, guardResetApprovers, guardResetRecordKeyDigests,
		guardAdminFields, guardAdminPrecondition, guardAdminRecordPaired, guardAdminRecordDigest, guardAdminRecordKind,
		guardAdminRecordBinding}
}
