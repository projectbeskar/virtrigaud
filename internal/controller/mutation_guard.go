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

package controller

// mutationGuard names a safety check of the manager that a mutation test
// build can switch off, so that a test proves it notices the check's
// removal (as the per-host agent's guards do). In every ordinary build
// mutationOff is a constant false and the compiler removes the branch; only
// a test binary built with the virtrigaud_mutation build tag reads the
// VIRTRIGAUD_MUTATION environment variable.
type mutationGuard string

// The manager's mutation guards.
const (
	// guardRetireLedgerRaise: an applied retirement is closed only after
	// the host ledger covers the retirement answer's position.
	guardRetireLedgerRaise mutationGuard = "retire-ledger-raise"
	// guardRetireAnswerPosition: an applied retirement is closed only when
	// its answer is not behind the store position the manager holds.
	guardRetireAnswerPosition mutationGuard = "retire-answer-position"
	// guardCustodySecretReadReview: the custody signer is refused while the
	// manager may read the authority custody key Secret.
	guardCustodySecretReadReview mutationGuard = "custody-secret-read-review"
	// guardFenceFloorRecheck: a fencing-mode enrolment record is approved
	// only while its fencing floor is not below the counters reserved or
	// committed for its Provider, read at approval.
	guardFenceFloorRecheck mutationGuard = "fence-floor-recheck-at-approval"
	// guardMintEpochIsStartEpoch: in fencing mode an op_id is minted at the
	// enrolment's start epoch, never at the term's fencing epoch (off: the
	// mint epoch is taken from the current epoch).
	guardMintEpochIsStartEpoch mutationGuard = "mint-epoch-is-start-epoch"
	// guardGrantEpochIsTermEpoch: in fencing mode a grant carries the
	// term's fencing epoch, never the enrolment's start epoch (off: the
	// grant epoch is taken from the start epoch).
	guardGrantEpochIsTermEpoch mutationGuard = "grant-epoch-is-term-epoch"
	// guardIntentMintEpoch: in fencing mode a stored attempt is re-sent
	// only when its enrolment and mint epoch are the current enrolment's.
	guardIntentMintEpoch mutationGuard = "intent-check-mint-epoch"
	// guardHWAckedReset: the acknowledged activated epoch of an
	// attestation is the one recorded for the grant's enrolment; a new
	// enrolment starts at its fencing floor with the all-zero holder.
	guardHWAckedReset mutationGuard = "hw-acked-reset-on-reenrolment"
	// guardOrphanHold: an inherited operation that no attempt marker names
	// holds its VM instead of being adopted.
	guardOrphanHold mutationGuard = "inherited-orphan-hold"
	// guardOperationSession: an operation grant to a host in fencing mode
	// names the host's current attestation session.
	guardOperationSession mutationGuard = "operation-grant-session"
	// guardActivationComplete: grants at grant version 3 go to a host only
	// once the activation run at the term's epoch read a page with nothing
	// more to follow (an empty truncated page is not the end).
	guardActivationComplete mutationGuard = "activation-run-complete"
	// guardFencingStateScope: a host's activation, orphans and adoptions
	// are reset when its enrolment changes.
	guardFencingStateScope mutationGuard = "fencing-state-enrolment-scope"
	// guardTimeSyncTermEpoch: a time synchronisation grant carries the
	// manager term's epoch, never the enrolment's.
	guardTimeSyncTermEpoch mutationGuard = "time-sync-term-epoch"
	// guardClockOverdueHostAlarm: a host that reports the overdue clock alarm
	// counts as overdue, whatever the manager's own record says.
	guardClockOverdueHostAlarm mutationGuard = "clock-overdue-host-alarm"
	// guardTimeSyncAppliedOnly: only an applied time synchronisation counts
	// as a corroboration.
	guardTimeSyncAppliedOnly mutationGuard = "time-sync-applied-only"
	// guardTimeSyncOwnBucket: time synchronisations draw on their own token
	// bucket, never on the activation bucket.
	guardTimeSyncOwnBucket mutationGuard = "time-sync-own-bucket"
	// guardTimeSyncBackoff: the wait after a time synchronisation that did
	// not apply doubles up to its cap.
	guardTimeSyncBackoff mutationGuard = "time-sync-backoff"
	// guardMarkerListFailClosed: an inherited page whose attempt markers
	// cannot be read is not classified (the run fails and is retried).
	guardMarkerListFailClosed mutationGuard = "inherited-marker-list-fail-closed"
	// guardInheritedIdentity: an open marker names an inherited operation
	// only with the same kind, attempt and binding.
	guardInheritedIdentity mutationGuard = "inherited-marker-identity"
	// guardAdoptionVerified: a re-sent adoption request is cleared only by an
	// adoption check (the host's signed inherited list no longer naming it);
	// one still listed is re-sent.
	guardAdoptionVerified mutationGuard = "adoption-until-verified"
	// guardAckNeverLowered: the acknowledged activated epoch of an
	// enrolment is never lowered.
	guardAckNeverLowered mutationGuard = "ack-never-lowered"
	// guardAckCurrentEnrolment: an activation is acknowledged only for the
	// ledger host's current enrolment.
	guardAckCurrentEnrolment mutationGuard = "ack-current-enrolment"
	// guardRekeyNoDowngrade: no identity-mode record is drawn for a host
	// whose current enrolment is in fencing mode.
	guardRekeyNoDowngrade mutationGuard = "rekey-no-mode-downgrade"
	// guardFencingNoEpochHold: a VM on a host in fencing mode is held,
	// with nothing minted, while the manager holds no epoch.
	guardFencingNoEpochHold mutationGuard = "fencing-no-epoch-hold"
	// guardFencingSendVersion: attestations, ledger marks and retirements
	// to a host in fencing mode go at grant version 3.
	guardFencingSendVersion mutationGuard = "fencing-authority-grants-v3"
	// guardActivationPacingAtTerm: the pacing and the metrics of activation
	// runs count a run as complete only at the term's epoch.
	guardActivationPacingAtTerm mutationGuard = "activation-pacing-at-term"
	// guardAdoptionCheckAtActivated: an adoption check runs only at the
	// term's epoch the host activated, read without evaluating.
	guardAdoptionCheckAtActivated mutationGuard = "adoption-check-at-activated"
	// guardAdoptionRefusalBound: an adoption request whose re-sends are
	// refused adoptionMaxRefusals times holds its VM as an orphan.
	guardAdoptionRefusalBound mutationGuard = "adoption-refusal-bound"
	// guardPositionQuarantine: a host that reported an authority log
	// position beyond the head without a grant naming it gets nothing at
	// grant version 3.
	guardPositionQuarantine mutationGuard = "host-position-quarantine"
	// guardRevocationThroughLog: the revocation of a fencing Provider's
	// host enrolment goes through the external authority log, and an
	// enrolment the log revokes is retired whatever the Host's spec says.
	guardRevocationThroughLog mutationGuard = "revocation-through-log"
	// guardNoRepinRevokedEnrolment: a fencing-mode record the external
	// authority log revokes is never pinned.
	guardNoRepinRevokedEnrolment mutationGuard = "no-repin-revoked-enrolment"
	// guardUnloggedRevocationKept: a revocation's effect keeps the retired
	// enrolment on the Host's unlogged list until the log holds it.
	guardUnloggedRevocationKept mutationGuard = "unlogged-revocation-kept"
	// guardRevocationRecordedOnly: an enrolment leaves the unlogged list
	// only on an outcome that means the log holds or queues its record.
	guardRevocationRecordedOnly mutationGuard = "revocation-recorded-only"
	// guardCHImageSHA256: a cloudhypervisor Create's image names a SHA-256
	// digest (checksumType sha256 and a 64-hex-digit checksum).
	guardCHImageSHA256 mutationGuard = "ch-image-sha256-required"
	// guardCHImageNoHeaders: a cloudhypervisor Create's image source sets no
	// HTTP headers.
	guardCHImageNoHeaders mutationGuard = "ch-image-no-headers"
	// guardCHImageNoAuthentication: a cloudhypervisor Create's image source
	// sets no authentication.
	guardCHImageNoAuthentication mutationGuard = "ch-image-no-authentication"
	// guardCHImageNoUserinfo: a cloudhypervisor Create's image URL carries no
	// userinfo.
	guardCHImageNoUserinfo mutationGuard = "ch-image-no-userinfo"
	// guardCHImageNoQuery: a cloudhypervisor Create's image URL carries no
	// query string (no presigned or token URL).
	guardCHImageNoQuery mutationGuard = "ch-image-no-query"
	// guardCHImageURLShape: a cloudhypervisor Create's image URL has no
	// fragment, encoded slash or backslash, raw backslash or dot segment.
	guardCHImageURLShape mutationGuard = "ch-image-url-shape"
	// guardCHNoImportedDisk: a cloudhypervisor Create is never built from
	// spec.importedDisk.
	guardCHNoImportedDisk mutationGuard = "ch-no-imported-disk"
	// guardStorageDefaultPoolReady: StorageReady is True only while the
	// host's default storage pool is ready (off: any ready pool will do).
	guardStorageDefaultPoolReady mutationGuard = "storage-ready-default-pool"
	// guardStorageStaleKeepsFalse: a heartbeat without a verified answer
	// never lifts a False StorageReady (off: it becomes Unknown, which the
	// scheduler does not filter).
	guardStorageStaleKeepsFalse mutationGuard = "storage-stale-keeps-false"
	// guardStorageWireSignalStale: a signal the Provider controls (an
	// Unimplemented GetHostInfo, a missing enrolment) only makes the
	// storage verdict stale; it never removes a False StorageReady (off: it
	// clears it, as a Host spec change does).
	guardStorageWireSignalStale mutationGuard = "storage-wire-signal-stale"
	// guardStorageDowngradeStale: a host whose agent stops reporting its
	// storage (a downgrade) keeps a False StorageReady (off: the condition
	// is removed, which the scheduler does not filter).
	guardStorageDowngradeStale mutationGuard = "storage-downgrade-stale"
	// guardRetireAfterCeremony: an operation marker that last changed at or
	// before the last restore ceremony of its Provider is never retired as
	// unknown to its host.
	guardRetireAfterCeremony mutationGuard = "retire-after-ceremony"
	// guardCeremonyRetiresEnrolments: a restore ceremony retires every
	// enrolment the restored authority logs revoke.
	guardCeremonyRetiresEnrolments mutationGuard = "ceremony-retires-enrolments"
	// guardGenerationRecordAttached: the attestation of a host at a new
	// authority generation carries its Provider's ceremony record.
	guardGenerationRecordAttached mutationGuard = "generation-record-attached"
	// guardGenerationObserved: every verified activation or attestation
	// answer reports the host's minimum generation to the generation
	// driver.
	guardGenerationObserved mutationGuard = "generation-observed"
	// guardGenerationAttestFirst: a host awaiting attestation at a new
	// generation is re-attested with the ceremony record, never activated
	// across the ceremony.
	guardGenerationAttestFirst mutationGuard = "generation-attest-first"
	// guardGenerationAgentUnsupported: an attempt an agent refuses for not
	// supporting ceremony records is reported as such, not as a silent
	// failure.
	guardGenerationAgentUnsupported mutationGuard = "generation-agent-unsupported"
	// guardHostActionActivatedScoped: the epoch a host action sees as the
	// host's activated one is the one the host activated under the
	// answer's enrolment, never one of an earlier enrolment.
	guardHostActionActivatedScoped mutationGuard = "host-action-activated-scoped"
	// guardHostActionJudgeAction: an administrative answer counts as the
	// effect only for its own action (QUARANTINED for a quarantine, APPLIED
	// for a jump approval).
	guardHostActionJudgeAction mutationGuard = "host-action-judge-action"
	// guardHostActionFencingOnly: host actions are driven only for hosts in
	// fencing mode.
	guardHostActionFencingOnly mutationGuard = "host-action-fencing-only"
	// guardHostActionQuarantineConsumed: a quarantine the host refuses as a
	// request it journalled already counts as executed, not as a final
	// failure.
	guardHostActionQuarantineConsumed mutationGuard = "host-action-quarantine-consumed"
	// guardHostActionAgentUnsupported: an agent that does not serve
	// administrative grants is reported as such, and retried.
	guardHostActionAgentUnsupported mutationGuard = "host-action-agent-unsupported"
	// guardHostActionJumpUsed: a jump approval the host refuses as a
	// request it journalled counts as applied only once the host activated
	// at or above its target.
	guardHostActionJumpUsed mutationGuard = "host-action-jump-used"
)

// mutationGuards lists every manager mutation guard.
func mutationGuards() []mutationGuard {
	return []mutationGuard{guardRetireLedgerRaise, guardRetireAnswerPosition, guardCustodySecretReadReview, guardFenceFloorRecheck,
		guardMintEpochIsStartEpoch, guardGrantEpochIsTermEpoch, guardIntentMintEpoch, guardHWAckedReset, guardOrphanHold,
		guardOperationSession, guardActivationComplete, guardFencingStateScope, guardMarkerListFailClosed, guardInheritedIdentity,
		guardAdoptionVerified, guardAckNeverLowered, guardAckCurrentEnrolment, guardRekeyNoDowngrade, guardFencingNoEpochHold,
		guardFencingSendVersion, guardActivationPacingAtTerm, guardAdoptionCheckAtActivated, guardAdoptionRefusalBound,
		guardPositionQuarantine, guardRevocationThroughLog, guardNoRepinRevokedEnrolment,
		guardUnloggedRevocationKept, guardRevocationRecordedOnly,
		guardCHImageSHA256, guardCHImageNoHeaders, guardCHImageNoAuthentication, guardCHImageNoUserinfo,
		guardCHImageNoQuery, guardCHImageURLShape, guardCHNoImportedDisk, guardStorageDefaultPoolReady,
		guardStorageStaleKeepsFalse, guardStorageWireSignalStale, guardStorageDowngradeStale, guardRetireAfterCeremony,
		guardCeremonyRetiresEnrolments, guardGenerationRecordAttached, guardGenerationObserved, guardGenerationAttestFirst,
		guardGenerationAgentUnsupported, guardHostActionActivatedScoped, guardHostActionJudgeAction, guardHostActionFencingOnly,
		guardHostActionQuarantineConsumed, guardHostActionAgentUnsupported, guardHostActionJumpUsed,
		guardTimeSyncTermEpoch, guardClockOverdueHostAlarm, guardTimeSyncAppliedOnly, guardTimeSyncOwnBucket, guardTimeSyncBackoff}
}
