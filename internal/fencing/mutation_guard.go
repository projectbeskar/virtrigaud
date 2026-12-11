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

package fencing

// mutationGuard names a safety check of the fencing authority that a
// mutation test build can switch off, so that a test proves it notices the
// check's removal (as the manager's and the per-host agent's guards do). In
// every ordinary build mutationOff is a constant false and the compiler
// removes the branch; only a test binary built with the virtrigaud_mutation
// build tag reads the VIRTRIGAUD_MUTATION environment variable.
type mutationGuard string

// The fencing authority's mutation guards.
const (
	// guardLeaseRenewTests: the lock's Update tests the holder, the term
	// nonce, the lease transitions and the renew time it read.
	guardLeaseRenewTests mutationGuard = "fencing-lease-renew-tests"
	// guardFloorFirst: the floor record is raised before the Lease epoch is
	// committed.
	guardFloorFirst mutationGuard = "fencing-floor-first"
	// guardInitMarkerExclusive: the initialised marker is created
	// exclusively (an existing marker is never taken over).
	guardInitMarkerExclusive mutationGuard = "fencing-init-marker-exclusive"
	// guardUninitialisedHold: a Provider without an initialised marker
	// whose authority log holds anything but this install's genesis is
	// held, never re-initialised.
	guardUninitialisedHold mutationGuard = "fencing-uninitialised-hold"
	// guardLogHeadCompare: the authority log head must equal the floor
	// record's applied position (or be one absorbable record ahead).
	guardLogHeadCompare mutationGuard = "fencing-log-head-compare"
	// guardAbsorbOnlyOne: only a reservation at the current generation
	// exactly one position ahead is absorbed.
	guardAbsorbOnlyOne mutationGuard = "fencing-absorb-only-one"
	// guardRegionGuard: a counter at or above the next generation's region
	// is refused.
	guardRegionGuard mutationGuard = "fencing-region-guard"
	// guardTermLocal: nothing is written once the term may have ended
	// (last renew plus the lease duration, less a margin, on the boot
	// clock).
	guardTermLocal mutationGuard = "fencing-term-local"
	// guardEpochTests: the Lease epoch commit tests the holder, the term
	// nonce, the generation and the epoch it read.
	guardEpochTests mutationGuard = "fencing-epoch-tests"
	// guardFloorTests: a floor record write tests every field it read.
	guardFloorTests mutationGuard = "fencing-floor-tests"
	// guardEpochPlaceholder: a Provider's epoch annotation is written as a
	// placeholder before its first reservation.
	guardEpochPlaceholder mutationGuard = "fencing-epoch-placeholder"
	// guardLeaseLostHold: a Lease without the Provider's epoch annotation
	// while the log holds a reservation holds the Provider.
	guardLeaseLostHold mutationGuard = "fencing-lease-lost-hold"
	// guardFloorCoversLog: the floor record's issued counter must cover
	// every counter reserved up to its applied position.
	guardFloorCoversLog mutationGuard = "fencing-floor-covers-log"
	// guardAbsorbForeign: only a record of this install at the current
	// generation is absorbed.
	guardAbsorbForeign mutationGuard = "fencing-absorb-foreign"
	// guardRotateUnknownTerm: the lock rotates the nonce whenever it does
	// not know the term it holds the Lease under.
	guardRotateUnknownTerm mutationGuard = "fencing-rotate-unknown-term"
	// guardPlaceholderRV: the placeholder epoch write tests the Lease's
	// resourceVersion as read, so it never replaces an epoch written since.
	guardPlaceholderRV mutationGuard = "fencing-placeholder-rv"
	// guardLogGraceBound: the authority log outage grace uses the last
	// verified head only while it is younger than the grace.
	guardLogGraceBound mutationGuard = "fencing-log-grace-bound"
	// guardLogGraceApplied: the outage grace uses the last verified head
	// only while the floor record's applied position still equals it.
	guardLogGraceApplied mutationGuard = "fencing-log-grace-applied"
	// guardFloorDrawCommitted: a fencing floor is drawn only from an epoch
	// committed on the Lease in the manager's current term.
	guardFloorDrawCommitted mutationGuard = "fencing-floor-draw-committed"
	// guardNoAcquireInGrace: while the outage grace stands in for an
	// unreadable log, no epoch is acquired (holds before any write).
	guardNoAcquireInGrace mutationGuard = "fencing-no-acquire-in-grace"

	// The external authority log's store and its qualification.

	// guardLogExtendOnly: the store client refuses to ask for a retention
	// shorter than the version's current one.
	guardLogExtendOnly mutationGuard = "fencing-log-extend-only"
	// guardQualifyObjectLock: a bucket without object lock does not
	// qualify.
	guardQualifyObjectLock mutationGuard = "fencing-qualify-object-lock"
	// guardQualifyNoGovernance: a bucket whose default retention is
	// GOVERNANCE does not qualify.
	guardQualifyNoGovernance mutationGuard = "fencing-qualify-no-governance"
	// guardQualifyVersioning: a bucket without versioning does not qualify.
	guardQualifyVersioning mutationGuard = "fencing-qualify-versioning"
	// guardQualifyLifecycle: a bucket with a lifecycle rule that could
	// expire or remove the log's objects does not qualify.
	guardQualifyLifecycle mutationGuard = "fencing-qualify-lifecycle"
	// guardQualifyCreateIfAbsent: a store that does not refuse a second
	// conditional create of a key does not qualify.
	guardQualifyCreateIfAbsent mutationGuard = "fencing-qualify-create-if-absent"
	// guardQualifyReadAfterWrite: a store that does not read a new key
	// back at once does not qualify.
	guardQualifyReadAfterWrite mutationGuard = "fencing-qualify-read-after-write"
	// guardQualifyCompliance: a store that does not apply the write's
	// COMPLIANCE retention does not qualify.
	guardQualifyCompliance mutationGuard = "fencing-qualify-compliance"
	// guardQualifyVersionListing: a store whose version listing does not
	// name the written version exactly once does not qualify.
	guardQualifyVersionListing mutationGuard = "fencing-qualify-version-listing"
	// guardQualifyExtendOnly: a store that shortens a COMPLIANCE retention
	// does not qualify.
	guardQualifyExtendOnly mutationGuard = "fencing-qualify-extend-only"
	// guardQualifyExtension: a store whose retention extension does not
	// read back does not qualify.
	guardQualifyExtension mutationGuard = "fencing-qualify-extension"

	// The external authority log's records.

	// guardLogRecordAnchor: a record's signer must be a generation issuer
	// certified by the authority anchor.
	guardLogRecordAnchor mutationGuard = "fencing-log-record-anchor"
	// guardLogRecordSignature: a record's signature must verify under its
	// signer's key.
	guardLogRecordSignature mutationGuard = "fencing-log-record-signature"
	// guardLogRecordGeneration: a record's authority generation must be
	// its signer's.
	guardLogRecordGeneration mutationGuard = "fencing-log-record-generation"
	// guardLogRecordPosition: a record must be stored at its own position.
	guardLogRecordPosition mutationGuard = "fencing-log-record-position"
	// guardLogDeleteMarker: a delete marker from the newest checkpoint on
	// jams the log.
	guardLogDeleteMarker mutationGuard = "fencing-log-delete-marker"
	// guardLogSecondVersion: a second version of a record key from the
	// newest checkpoint on jams the log.
	guardLogSecondVersion mutationGuard = "fencing-log-second-version"
	// guardLogRetentionAtWrite: a record written without COMPLIANCE
	// retention of at least the configured period jams the log.
	guardLogRetentionAtWrite mutationGuard = "fencing-log-retention-at-write"
	// guardLogGap: a gap after the newest checkpoint jams the log.
	guardLogGap mutationGuard = "fencing-log-gap"
	// guardLogChain: a record must chain to the record before it.
	guardLogChain mutationGuard = "fencing-log-chain"
	// guardLogRetentionExtend: the retention of the newest checkpoint and
	// every record after it is extended before it falls below half the
	// configured period.
	guardLogRetentionExtend mutationGuard = "fencing-log-retention-extend"
	// guardJamExitVersionAware: a jam is classified on every version of
	// every key from the anomaly on, so a masked valid record is never
	// taken for a consistent jam.
	guardJamExitVersionAware mutationGuard = "fencing-jam-exit-version-aware"
	// guardLogConfigRecheck: the store's configuration is read again every
	// ten minutes, and a store that no longer qualifies is refused.
	guardLogConfigRecheck mutationGuard = "fencing-log-config-recheck"
	// guardLogQualifiedOnly: nothing is read from or appended to a store
	// that has not passed qualification.
	guardLogQualifiedOnly mutationGuard = "fencing-log-qualified-only"

	// Revocations, checkpoints and host positions.

	// guardRevokeEffectBeforeApplied: a revocation's effect is applied
	// before the floor record's applied position passes its record (on
	// Revoke and on absorbing it).
	guardRevokeEffectBeforeApplied mutationGuard = "fencing-revoke-effect-before-applied"
	// guardRevokeQueueFirst: queued revocations are appended before any
	// other record of the Provider.
	guardRevokeQueueFirst mutationGuard = "fencing-revoke-queue-first"
	// guardRevocationQueuedEvent: a queued revocation is reported to the
	// manager (a Warning Event, a copy outside etcd).
	guardRevocationQueuedEvent mutationGuard = "fencing-revocation-queued-event"
	// guardNoRepinRevoked: an enrolment revoked in the log or the queue is
	// reported revoked, whatever the Host's spec says.
	guardNoRepinRevoked mutationGuard = "fencing-no-repin-revoked"
	// guardCheckpointDue: a checkpoint is written once due.
	guardCheckpointDue mutationGuard = "fencing-checkpoint-due"
	// guardSignedPositionOnly: only a host position set by a verified
	// grant holds the Provider; a bare claim quarantines the host.
	guardSignedPositionOnly mutationGuard = "fencing-signed-position-only"
	// guardLogRecordIssuerProfile: a record's signer must have the
	// generation issuer profile (a path-length-0 CA).
	guardLogRecordIssuerProfile mutationGuard = "fencing-log-record-issuer-profile"
	// guardLogRecordProvider: a record must name the Provider whose log
	// holds it.
	guardLogRecordProvider mutationGuard = "fencing-log-record-provider"
	// guardRevokeFailSafe: a revocation queued during a log outage has its
	// effect applied at once.
	guardRevokeFailSafe mutationGuard = "fencing-revoke-fail-safe"
	// guardRevokedFailClosed: the revocation check is an error while the
	// log cannot be read.
	guardRevokedFailClosed mutationGuard = "fencing-revoked-fail-closed"
	// guardAbsorbRevokeNeedsEffect: a revocation record is absorbed only by
	// a manager that can apply its effect.
	guardAbsorbRevokeNeedsEffect mutationGuard = "fencing-absorb-revoke-needs-effect"
	// guardNoUpkeepInGrace: while the outage grace stands in for an
	// unreadable log, no queued revocation is drained and no checkpoint is
	// written (both are appends).
	guardNoUpkeepInGrace mutationGuard = "fencing-no-upkeep-in-grace"
	// guardHostPositionHold: a log position a host proved beyond the head
	// holds the Provider.
	guardHostPositionHold mutationGuard = "fencing-host-position-hold"
	// guardLogGenerationIsIncarnation: while generations never advance, a
	// record's generation is its incarnation.
	guardLogGenerationIsIncarnation mutationGuard = "fencing-log-generation-is-incarnation"
	// guardLogGenerationMonotone: no record is of an older generation than
	// the records (and the checkpoint summary) before it.
	guardLogGenerationMonotone mutationGuard = "fencing-log-generation-monotone"
	// guardLogCheckpointContent: a checkpoint summarises the records before
	// it (counter, generation, revocations, retirement).
	guardLogCheckpointContent mutationGuard = "fencing-log-checkpoint-content"
	// guardLogCheckpointHead: a checkpoint names the position and digest of
	// the record before it.
	guardLogCheckpointHead mutationGuard = "fencing-log-checkpoint-head"
	// guardRevokedHeadCaughtUp: the revocation check says "not revoked"
	// only from a log whose head is at or after the floor record's applied
	// position.
	guardRevokedHeadCaughtUp mutationGuard = "fencing-revoked-head-caught-up"
	// guardPositionAheadBound: a proved host position in another
	// incarnation than the head's, or more than MaxProvenPositionAhead
	// beyond it, quarantines the host instead of holding the Provider.
	guardPositionAheadBound mutationGuard = "fencing-position-ahead-bound"
	// guardLogNoInstanceRole: the store client's workload identity needs a
	// web identity token; the node's instance role is never used.
	guardLogNoInstanceRole mutationGuard = "fencing-log-no-instance-role"
	// guardQualifyBackoff: a store that fails qualification is probed again
	// only after a doubling back-off.
	guardQualifyBackoff mutationGuard = "fencing-qualify-backoff"
	// guardUnverifiedCheckpoint: a checkpoint whose content cannot be
	// verified is trusted only as one this authority applied, and never
	// absorbed.
	guardUnverifiedCheckpoint mutationGuard = "fencing-unverified-checkpoint"

	// Recovery request history in the authority log.

	// guardRecordApproverList: a consumed request record names at least
	// two distinct people (the requester and an approver).
	guardRecordApproverList mutationGuard = "fencing-record-approver-list"
	// guardConsumedOnce: a request the log already records as consumed is
	// never consumed again.
	guardConsumedOnce mutationGuard = "fencing-consumed-once"
	// guardConsumedFromCheckpoint: the consumed requests a checkpoint
	// carries forward stay consumed.
	guardConsumedFromCheckpoint mutationGuard = "fencing-consumed-from-checkpoint"
	// guardPolicyContinuity: a recovery policy whose objects or
	// generations differ from the newest recorded one is recorded anew.
	guardPolicyContinuity mutationGuard = "fencing-policy-continuity"
	// guardPolicyMonotone: a recorded recovery policy's effective time
	// never moves back.
	guardPolicyMonotone mutationGuard = "fencing-policy-monotone"
	// guardHistoryCaughtUp: the recovery history is read only from a log
	// whose head is at or after the floor record's applied position.
	guardHistoryCaughtUp mutationGuard = "fencing-history-caught-up"

	// Recovery request evaluation.

	// guardRecoverySealCheck: no request is acted on while the seal policy
	// or its binding is missing or not as expected.
	guardRecoverySealCheck mutationGuard = "fencing-recovery-seal-check"
	// guardRecoveryNoSystemIdentity: the manager refuses a system identity
	// as requester or approver, and a system:masters member as approver,
	// whatever admission let through.
	guardRecoveryNoSystemIdentity mutationGuard = "fencing-recovery-no-system-identity"
	// guardRecoveryNotAfter: a request past its notAfter, or whose notAfter
	// is not within 24 hours after its creation, is never approved.
	guardRecoveryNotAfter mutationGuard = "fencing-recovery-not-after"
	// guardRecoveryProviderUID: every covered Provider must carry the uid
	// the request names.
	guardRecoveryProviderUID mutationGuard = "fencing-recovery-provider-uid"
	// guardRecoveryCreatedAfterPolicy: a request or approval created at or
	// before the recovery policy in force took force does not count.
	guardRecoveryCreatedAfterPolicy mutationGuard = "fencing-recovery-created-after-policy"
	// guardRecoveryConsumedCheck: a request any covered Provider's log
	// records as consumed is rejected.
	guardRecoveryConsumedCheck mutationGuard = "fencing-recovery-consumed-check"
	// guardRecoverySARVerb: an authorisation asks for the action's own verb
	// (approve for an approver), not a read.
	guardRecoverySARVerb mutationGuard = "fencing-recovery-sar-verb"
	// guardRecoverySAREveryProvider: the requester and each approver are
	// authorised for every covered Provider, not only the first.
	guardRecoverySAREveryProvider mutationGuard = "fencing-recovery-sar-every-provider"
	// guardRecoveryApprovalBinding: an approval counts only for the request
	// uid and spec digest it names.
	guardRecoveryApprovalBinding mutationGuard = "fencing-recovery-approval-binding"
	// guardRecoveryApproverDistinct: an approver is neither the requester
	// nor an approver already counted (by user name or uid).
	guardRecoveryApproverDistinct mutationGuard = "fencing-recovery-approver-distinct"
	// guardRecoveryApprovalCount: a request needs the profile's number of
	// approvals.
	guardRecoveryApprovalCount mutationGuard = "fencing-recovery-approval-count"
	// guardRecoveryRejectFinal: an authorised rejection rejects the request.
	guardRecoveryRejectFinal mutationGuard = "fencing-recovery-reject-final"
	// guardRecoverySealUpdate: the seal policy matches UPDATE and refuses
	// any change of a spec, whatever the CRDs' own rules say.
	guardRecoverySealUpdate mutationGuard = "fencing-recovery-seal-update"
	// guardRecoverySealSameObjects: the seal policy and binding recorded in
	// the recovery policy are the ones whose content was checked.
	guardRecoverySealSameObjects mutationGuard = "fencing-recovery-seal-same-objects"
	// guardRecoveryLocalAPIService: no request is acted on while the
	// v1alpha1 APIService delegates to an aggregated server.
	guardRecoveryLocalAPIService mutationGuard = "fencing-recovery-local-api-service"
	// guardRecoveryRequesterDeniedFinal: a requester the authorizer denies
	// is rejected for good, before any authority log access.
	guardRecoveryRequesterDeniedFinal mutationGuard = "fencing-recovery-requester-denied-final"
	// guardRecoveryPendingCap: at most the configured number of non-final
	// requests per namespace reach the authority log.
	guardRecoveryPendingCap mutationGuard = "fencing-recovery-pending-cap"
	// guardRecoveryApprovalNotDeleting: an approval being deleted does not
	// count.
	guardRecoveryApprovalNotDeleting mutationGuard = "fencing-recovery-approval-not-deleting"
	// guardConsumedRecordFresh: a consumed record is built only from a
	// fresh evaluation, never from a request's status.
	guardConsumedRecordFresh mutationGuard = "fencing-consumed-record-fresh"
	// guardHistoryAbsorbFirst: a recovery history append absorbs a
	// one-ahead record first and never appends past an unabsorbed head of
	// a Provider that is not held.
	guardHistoryAbsorbFirst mutationGuard = "fencing-history-absorb-first"
	// guardRecordRequestFieldsOnlyConsumed: a request uid, spec digest or
	// approval list on a record of another kind than request_consumed is
	// refused.
	guardRecordRequestFieldsOnlyConsumed mutationGuard = "fencing-record-request-fields-only-consumed"
	// guardRecordAdvanceSignedByNew: a generation advance is signed at the
	// generation it announces (by the new generation's issuer).
	guardRecordAdvanceSignedByNew mutationGuard = "fencing-record-advance-signed-by-new"
	// guardLogIncarnationOpener: only a genesis or a restore record opens
	// an incarnation, and a restore record only opens one, at its own
	// generation.
	guardLogIncarnationOpener mutationGuard = "fencing-log-incarnation-opener"
	// guardRestoreCounterRegion: a restore record's counter floor lies in
	// the new generation's counter region.
	guardRestoreCounterRegion mutationGuard = "fencing-restore-counter-region"
	// guardLogGenesisFirst: a genesis listed after older records is an
	// incarnation anomaly.
	guardLogGenesisFirst mutationGuard = "fencing-log-genesis-first"
	// guardLogIncarnationAbove: a new incarnation's generation exceeds
	// every generation before it.
	guardLogIncarnationAbove mutationGuard = "fencing-log-incarnation-above"
	// guardLogGenerationOnlyAdvances: inside an incarnation the generation
	// moves only at a generation advance, which raises it.
	guardLogGenerationOnlyAdvances mutationGuard = "fencing-log-generation-only-advances"
	// guardAbsorbAdvanceReflected: a generation advance one record ahead is
	// absorbed only once the Lease and the floor record reflect it.
	guardAbsorbAdvanceReflected mutationGuard = "fencing-absorb-advance-reflected"
	// guardAdvanceAboveLog: a generation advance is appended only above
	// every generation the log names.
	guardAdvanceAboveLog mutationGuard = "fencing-advance-above-log"
	// guardIssuerCertifiedOnce: a generation's issuer is certified in the
	// log by one certificate only.
	guardIssuerCertifiedOnce mutationGuard = "fencing-issuer-certified-once"
	// guardOpenIncarnationAbove: a new incarnation is opened only above
	// every generation the log names.
	guardOpenIncarnationAbove mutationGuard = "fencing-open-incarnation-above"
	// guardRestoreCounterAbove: a new incarnation's counter floor exceeds
	// every counter the log, the floor record and the Lease recorded.
	guardRestoreCounterAbove mutationGuard = "fencing-restore-counter-above"
	// guardIssuerCertAnchor: an issuer certificate is signed by the anchor.
	guardIssuerCertAnchor mutationGuard = "fencing-issuer-cert-anchor"
	// guardIssuerCertPathLen: an issuer certificate is a path length 0 CA.
	guardIssuerCertPathLen mutationGuard = "fencing-issuer-cert-path-len"
	// guardIssuerCertSAN: an issuer certificate names exactly this
	// install's authority at the expected generation.
	guardIssuerCertSAN mutationGuard = "fencing-issuer-cert-san"
	// guardIssuerCertRoles: an issuer certificate carries the grant-issuer
	// and record roles.
	guardIssuerCertRoles mutationGuard = "fencing-issuer-cert-roles"
	// guardIssuerCertValidity: an issuer certificate is valid when it is
	// verified.
	guardIssuerCertValidity mutationGuard = "fencing-issuer-cert-validity"
	// guardIssuerLogDigest: an issuer certificate whose digest differs
	// from the one the authority log recorded is not counted.
	guardIssuerLogDigest mutationGuard = "fencing-issuer-log-digest"
	// guardIssuerRecordCertifiedOnly: only certified issuers (held by the
	// custody issuer record when there is one) count towards the highest
	// certified generation.
	guardIssuerRecordCertifiedOnly mutationGuard = "fencing-issuer-record-certified-only"
	// guardIssuerRecordMargin: a certified generation more than M + 1
	// above the highest certified one is not counted.
	guardIssuerRecordMargin mutationGuard = "fencing-issuer-record-margin"
	// guardProposedAboveCertified: a proposed generation exceeds every
	// certified generation.
	guardProposedAboveCertified mutationGuard = "fencing-proposed-above-certified"
	// guardProposedWithinMargin: a proposed generation lies at most M + 1
	// above the highest certified generation.
	guardProposedWithinMargin mutationGuard = "fencing-proposed-within-margin"
	// guardRecoveryCRDShape: no request is acted on while a recovery CRD
	// converts, defines another or a second version, or preserves unknown
	// spec fields, or changed between its check and the policy record.
	guardRecoveryCRDShape mutationGuard = "fencing-recovery-crd-shape"
	// guardSpecDigestCanonical: request and approval digests sort set
	// lists and the map list first.
	guardSpecDigestCanonical mutationGuard = "fencing-spec-digest-canonical"
	// guardRecoverySAREvaluationErrorTransient: a SubjectAccessReview the
	// authorizer failed to evaluate is retried, not a final denial.
	guardRecoverySAREvaluationErrorTransient mutationGuard = "fencing-recovery-sar-evaluation-error-transient"
	// guardLogRecordTrustDomain: a record's signer names the install's
	// trust domain.
	guardLogRecordTrustDomain mutationGuard = "fencing-log-record-trust-domain"
	// guardRecordIssuerDigestIsSigner: a generation advance or restore
	// record names its own signer's certificate as the new issuer's.
	guardRecordIssuerDigestIsSigner mutationGuard = "fencing-record-issuer-digest-is-signer"
	// guardIssuerCertExtensions: an issuer certificate has no unhandled
	// critical extension and no extended key usage other than any.
	guardIssuerCertExtensions mutationGuard = "fencing-issuer-cert-extensions"
	// guardAdvanceIssuerCertified: a generation advance names an issuer
	// certificate the log records as certified for its generation.
	guardAdvanceIssuerCertified mutationGuard = "fencing-advance-issuer-certified"
	// guardRestoreIssuerCertified: a restore names an issuer certificate the
	// log records as certified for the new generation.
	guardRestoreIssuerCertified mutationGuard = "fencing-restore-issuer-certified"
	// guardRestoreRequestConsumed: a restore names a request the log
	// records as consumed, with the same spec digest.
	guardRestoreRequestConsumed mutationGuard = "fencing-restore-request-consumed"
	// guardRestoreOldHeadIsPrevious: the record before a restore record is
	// the old head it names.
	guardRestoreOldHeadIsPrevious mutationGuard = "fencing-restore-old-head-is-previous"
	// guardLogOldIncarnationTail: a record in an older incarnation after
	// the head a newer incarnation chained to jams the log, and a
	// revocation there stays effective.
	guardLogOldIncarnationTail mutationGuard = "fencing-log-old-incarnation-tail"
	// guardOpenIncarnationRecheck: after the restore record, the old
	// incarnation must still end at the old head.
	guardOpenIncarnationRecheck mutationGuard = "fencing-open-incarnation-recheck"
	// guardIssuerConfigMapBinding: an issuer ConfigMap names the request
	// (uid and spec digest) its certification was made for.
	guardIssuerConfigMapBinding mutationGuard = "fencing-issuer-configmap-binding"
)

// mutationGuards lists every fencing mutation guard.
func mutationGuards() []mutationGuard {
	return append([]mutationGuard{guardLeaseRenewTests, guardFloorFirst, guardInitMarkerExclusive, guardUninitialisedHold,
		guardLogHeadCompare, guardAbsorbOnlyOne, guardRegionGuard, guardTermLocal, guardEpochTests, guardFloorTests, guardEpochPlaceholder, guardLeaseLostHold, guardFloorCoversLog,
		guardAbsorbForeign, guardRotateUnknownTerm, guardPlaceholderRV, guardLogGraceBound, guardLogGraceApplied,
		guardFloorDrawCommitted, guardNoAcquireInGrace, guardLogExtendOnly, guardQualifyObjectLock, guardQualifyNoGovernance,
		guardQualifyVersioning, guardQualifyLifecycle, guardQualifyCreateIfAbsent, guardQualifyReadAfterWrite,
		guardQualifyCompliance, guardQualifyVersionListing, guardQualifyExtendOnly, guardQualifyExtension,
		guardLogRecordAnchor, guardLogRecordSignature, guardLogRecordGeneration, guardLogRecordPosition,
		guardLogDeleteMarker, guardLogSecondVersion, guardLogRetentionAtWrite, guardLogGap, guardLogChain,
		guardLogRetentionExtend, guardJamExitVersionAware, guardLogConfigRecheck, guardLogQualifiedOnly,
		guardRevokeEffectBeforeApplied, guardRevokeQueueFirst, guardRevocationQueuedEvent, guardNoRepinRevoked,
		guardCheckpointDue, guardSignedPositionOnly, guardLogRecordIssuerProfile, guardLogRecordProvider, guardRevokeFailSafe,
		guardRevokedFailClosed, guardAbsorbRevokeNeedsEffect, guardNoUpkeepInGrace,
		guardHostPositionHold, guardLogGenerationIsIncarnation, guardLogGenerationMonotone, guardLogCheckpointContent,
		guardLogCheckpointHead, guardRevokedHeadCaughtUp, guardPositionAheadBound,
		guardLogNoInstanceRole, guardQualifyBackoff, guardUnverifiedCheckpoint,
		guardRecordApproverList, guardConsumedOnce, guardConsumedFromCheckpoint, guardPolicyContinuity,
		guardPolicyMonotone, guardHistoryCaughtUp,
		guardRecoverySealCheck, guardRecoveryNoSystemIdentity, guardRecoveryNotAfter, guardRecoveryProviderUID,
		guardRecoveryCreatedAfterPolicy, guardRecoveryConsumedCheck, guardRecoverySARVerb, guardRecoverySAREveryProvider,
		guardRecoveryApprovalBinding, guardRecoveryApproverDistinct, guardRecoveryApprovalCount, guardRecoveryRejectFinal,
		guardRecoverySealUpdate, guardRecoverySealSameObjects, guardRecoveryLocalAPIService, guardRecoveryRequesterDeniedFinal,
		guardRecoveryPendingCap, guardRecoveryApprovalNotDeleting, guardConsumedRecordFresh, guardHistoryAbsorbFirst,
		guardRecordRequestFieldsOnlyConsumed, guardRecordAdvanceSignedByNew, guardLogIncarnationOpener,
		guardRestoreCounterRegion, guardLogGenesisFirst, guardLogIncarnationAbove, guardLogGenerationOnlyAdvances,
		guardAbsorbAdvanceReflected, guardAdvanceAboveLog, guardIssuerCertifiedOnce, guardOpenIncarnationAbove,
		guardRestoreCounterAbove, guardIssuerCertAnchor, guardIssuerCertPathLen, guardIssuerCertSAN, guardIssuerCertRoles,
		guardIssuerCertValidity, guardIssuerLogDigest, guardIssuerRecordCertifiedOnly, guardIssuerRecordMargin,
		guardProposedAboveCertified, guardProposedWithinMargin, guardRecoveryCRDShape, guardSpecDigestCanonical,
		guardRecoverySAREvaluationErrorTransient, guardLogRecordTrustDomain, guardRecordIssuerDigestIsSigner,
		guardIssuerCertExtensions, guardAdvanceIssuerCertified, guardRestoreIssuerCertified, guardRestoreRequestConsumed,
		guardRestoreOldHeadIsPrevious, guardLogOldIncarnationTail, guardOpenIncarnationRecheck, guardIssuerConfigMapBinding}, append(append(restoreMutationGuards(), hostActionMutationGuards()...), batchMutationGuards()...)...)
}
