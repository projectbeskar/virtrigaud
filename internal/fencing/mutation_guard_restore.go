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

// The mutation guards of the authority restore executor and of what it reads
// and writes (acknowledged tails, the version-aware survey, the uncached
// consumption).
const (
	// guardTailRevocationsCarried: the revocations an acknowledged tail
	// names are carried into the next checkpoint.
	guardTailRevocationsCarried mutationGuard = "fencing-tail-revocations-carried"
	// guardCeremonyHold: a Provider a restore ceremony covers is held from
	// the consumption of the request until the new generation's grant key.
	guardCeremonyHold mutationGuard = "fencing-ceremony-hold"
	// guardSurveyMaskedUnverified: a valid version of a key after a jammed
	// log's last valid record (current or not) makes the log not
	// consistent (the margin is taken).
	guardSurveyMaskedUnverified mutationGuard = "fencing-survey-masked-unverified"
	// guardSurveyNoncurrentMax: a survey's highest generation and counter
	// count noncurrent versions too.
	guardSurveyNoncurrentMax mutationGuard = "fencing-survey-noncurrent-max"
	// guardOpenPastJamTailsBelow: an incarnation is opened past a jam only
	// above every incarnation a tail key lies in.
	guardOpenPastJamTailsBelow mutationGuard = "fencing-open-past-jam-tails-below"
	// guardExecVerdictApplied: a restored head is verified current only
	// when it is the floor record's applied position.
	guardExecVerdictApplied mutationGuard = "fencing-exec-verdict-applied"
	// guardExecMarginWhenUnverified: the generation margin is taken when a
	// restored head is not verified current.
	guardExecMarginWhenUnverified mutationGuard = "fencing-exec-margin-when-unverified"
	// guardExecGenerationAboveEvidence: the new generation lies above the
	// region of every counter a host acknowledged.
	guardExecGenerationAboveEvidence mutationGuard = "fencing-exec-generation-above-evidence"
	// guardExecReplayRevocations: every enrolment a restored log revokes
	// (any version) is retired.
	guardExecReplayRevocations mutationGuard = "fencing-exec-replay-revocations"
	// guardExecFloorTests: the ceremony's floor record write tests every
	// field it read.
	guardExecFloorTests mutationGuard = "fencing-exec-floor-tests"
	// guardExecLeaseTests: the ceremony's Lease write tests the holder,
	// the term nonce and the resourceVersion it read.
	guardExecLeaseTests mutationGuard = "fencing-exec-lease-tests"
	// guardExecAPIServiceLocal: no request is consumed while the v1alpha1
	// APIService delegates to an aggregated server.
	guardExecAPIServiceLocal mutationGuard = "fencing-exec-api-service-local"
	// guardExecAPIServiceSettled: the manager must have seen the
	// APIService's resourceVersion for the settle interval.
	guardExecAPIServiceSettled mutationGuard = "fencing-exec-api-service-settled"
	// guardExecAPIServiceSameRV: the APIService is at one resourceVersion
	// before and after the request and its approvals are read.
	guardExecAPIServiceSameRV mutationGuard = "fencing-exec-api-service-same-rv"
	// guardExecOthersHealthy: no request is consumed while a fencing
	// Provider it does not cover is held for an authority log reason.
	guardExecOthersHealthy mutationGuard = "fencing-exec-others-healthy"
	// guardExecUnverifiedAcknowledged: a request whose restored head is
	// not verified current is consumed only if it acknowledges that.
	guardExecUnverifiedAcknowledged mutationGuard = "fencing-exec-unverified-acknowledged"
	// guardExecCertBinding: the issuer ConfigMap must be bound to the
	// request being executed.
	guardExecCertBinding mutationGuard = "fencing-exec-cert-binding"
	// guardExecCertKeyMatchesCustody: the certified issuer carries the
	// custody's key of the generation.
	guardExecCertKeyMatchesCustody mutationGuard = "fencing-exec-cert-key-matches-custody"
	// guardExecCertOnce: no log may certify another issuer of the
	// generation.
	guardExecCertOnce mutationGuard = "fencing-exec-cert-once"
	// guardExecCurrentAtOpen: a generation without the margin opens only
	// logs whose heads are still verified current.
	guardExecCurrentAtOpen mutationGuard = "fencing-exec-current-at-open"
	// guardAppendAtLogGeneration: every append carries the log's current
	// generation (only an advance or a restore record raises it).
	guardAppendAtLogGeneration mutationGuard = "fencing-append-at-log-generation"
	// guardExecFreshGeneration: an issuer ConfigMap bound to the request
	// is accepted only for the generation the executor itself proposes.
	guardExecFreshGeneration mutationGuard = "fencing-exec-fresh-generation"
	// guardExecOneCeremony: no request is consumed while another
	// request's ceremony is in progress.
	guardExecOneCeremony mutationGuard = "fencing-exec-one-ceremony"
	// guardExecTakenNames: every well-formed issuer ConfigMap name is a
	// taken generation, whether its certificate verifies or not.
	guardExecTakenNames mutationGuard = "fencing-exec-taken-names"
	// guardTailAckExact: an acknowledged tail covers only the sequence
	// numbers it lists, not the gaps between them.
	guardTailAckExact mutationGuard = "fencing-tail-ack-exact"
	// guardExecFloorNotBehind: the ceremony never moves a floor record's
	// applied position back.
	guardExecFloorNotBehind mutationGuard = "fencing-exec-floor-not-behind"
	// guardExecCertBeforeNotAfter: an issuer ConfigMap created after the
	// request's notAfter is refused.
	guardExecCertBeforeNotAfter mutationGuard = "fencing-exec-cert-before-not-after"
	// guardToolCountsLogs: the ceremony principal's tool counts every
	// generation the covered logs name when it computes the proposal.
	guardToolCountsLogs mutationGuard = "fencing-tool-counts-logs"
	// guardToolOwnSurveyMargin: the tool takes the margin when its own
	// survey finds a hidden valid record, whatever the manager says.
	guardToolOwnSurveyMargin mutationGuard = "fencing-tool-own-survey-margin"
	// guardExecResumeNeedsLogEvidence: the relaxed evaluation of a resumed
	// ceremony runs only when an authority log holds manager-written
	// evidence of the request's full consumption; an issuer ConfigMap bound
	// to the request is not such evidence.
	guardExecResumeNeedsLogEvidence mutationGuard = "fencing-exec-resume-needs-log-evidence"
	// guardExecApprovalBeforeCutoff: while an issuer ConfigMap bound to the
	// request keeps it from expiring, an approval counts only when it was
	// created by the request's notAfter and by that ConfigMap's creation.
	guardExecApprovalBeforeCutoff mutationGuard = "fencing-exec-approval-before-cutoff"
	// guardGenAttestRateLimited: the attestations at a new generation draw
	// from one install-wide token bucket.
	guardGenAttestRateLimited mutationGuard = "fencing-gen-attest-rate-limited"
	// guardGenAttestBackoff: a host's next attestation at the new
	// generation waits for its back-off.
	guardGenAttestBackoff mutationGuard = "fencing-gen-attest-backoff"
	// guardGenAttestDoneAtGeneration: a host is done only when its signed
	// answer shows a minimum generation at or above the new one.
	guardGenAttestDoneAtGeneration mutationGuard = "fencing-gen-attest-done-at-generation"
	// guardGenAttestExcludedStep: an excluded host that is not attested
	// yet stays excluded in the request's status.
	guardGenAttestExcludedStep mutationGuard = "fencing-gen-attest-excluded-step"
	// guardGenAttestBegun: a completed ceremony starts the attestation of
	// every host at its generation.
	guardGenAttestBegun mutationGuard = "fencing-gen-attest-begun"
	// guardCeremonyRecordAtGeneration: the record sent to a host is its
	// Provider's ceremony record at the new generation.
	guardCeremonyRecordAtGeneration mutationGuard = "fencing-ceremony-record-at-generation"
	// guardRestoreOldHeadGeneration: a restore record carries the old head
	// record's authority generation.
	guardRestoreOldHeadGeneration mutationGuard = "fencing-restore-old-head-generation"
	// guardCeremonyRecordPositionKept: the ceremony records where each
	// Provider's ceremony record sits in its floor record, and a restarted
	// manager reads it there.
	guardCeremonyRecordPositionKept mutationGuard = "fencing-ceremony-record-position-kept"
	// guardGenAttestPendingFromCeremony: a restarted manager waits for every
	// host of every fencing Provider after a ceremony, whatever the Host
	// conditions say.
	guardGenAttestPendingFromCeremony mutationGuard = "fencing-gen-attest-pending-from-ceremony"
	// guardSiteRestoreRecorded: a site_restore request's records name the
	// site_restore action (so hosts enter restored mode), never
	// authority_restore.
	guardSiteRestoreRecorded mutationGuard = "fencing-site-restore-recorded"
	// guardSuffixTailAfterZero: an acknowledged tail of an incarnation newer
	// than the surveyed head's follows sequence 0, never the sequence before
	// its first key.
	guardSuffixTailAfterZero mutationGuard = "fencing-suffix-tail-after-zero"
)

// restoreMutationGuards lists the guards declared in this file.
func restoreMutationGuards() []mutationGuard {
	return []mutationGuard{guardTailRevocationsCarried, guardCeremonyHold, guardSurveyMaskedUnverified,
		guardSurveyNoncurrentMax, guardOpenPastJamTailsBelow, guardExecVerdictApplied, guardExecMarginWhenUnverified,
		guardExecGenerationAboveEvidence, guardExecReplayRevocations, guardExecFloorTests, guardExecLeaseTests,
		guardExecAPIServiceLocal, guardExecAPIServiceSettled, guardExecAPIServiceSameRV, guardExecOthersHealthy,
		guardExecUnverifiedAcknowledged, guardExecCertBinding, guardExecCertKeyMatchesCustody, guardExecCertOnce,
		guardExecCurrentAtOpen, guardAppendAtLogGeneration, guardExecFreshGeneration, guardExecOneCeremony,
		guardExecTakenNames, guardTailAckExact, guardExecFloorNotBehind, guardExecCertBeforeNotAfter, guardToolCountsLogs,
		guardToolOwnSurveyMargin, guardExecResumeNeedsLogEvidence, guardExecApprovalBeforeCutoff, guardGenAttestRateLimited,
		guardGenAttestBackoff, guardGenAttestDoneAtGeneration, guardGenAttestExcludedStep, guardGenAttestBegun,
		guardCeremonyRecordAtGeneration, guardRestoreOldHeadGeneration,
		guardCeremonyRecordPositionKept, guardGenAttestPendingFromCeremony, guardSuffixTailAfterZero, guardSiteRestoreRecorded}
}
