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

// The mutation guards of generation batches and of the clock-floor reset
// executor.
const (
	// guardBatchOpenAbove: a batch open record names a generation above
	// its own.
	guardBatchOpenAbove mutationGuard = "fencing-batch-open-above"
	// guardBatchOneOpen: no batch is opened while one is open.
	guardBatchOneOpen mutationGuard = "fencing-batch-one-open"
	// guardBatchBlocksMinting: while a batch is open, no record but the
	// batch's own is appended at or above its generation.
	guardBatchBlocksMinting mutationGuard = "fencing-batch-blocks-minting"
	// guardBatchAdvanceIsBatch: the only generation advance appended
	// while a batch is open names the batch (GenerationBatchUID).
	guardBatchAdvanceIsBatch mutationGuard = "fencing-batch-advance-is-batch"
	// guardBatchResetMember: a reset record appended in a batch is of one
	// of the batch's requests.
	guardBatchResetMember mutationGuard = "fencing-batch-reset-member"
	// guardBatchCloseMatches: a close names the open batch, comes after
	// its advance (or abandons it before), and names only requests the
	// batch carried out.
	guardBatchCloseMatches mutationGuard = "fencing-batch-close-matches"
	// guardBatchCarried: a checkpoint carries an open batch forward.
	guardBatchCarried mutationGuard = "fencing-batch-carried"
	// guardBatchCheckpointVerified: a checkpoint's open batch must be the
	// one the records before it leave open.
	guardBatchCheckpointVerified mutationGuard = "fencing-batch-checkpoint-verified"
	// guardBatchGrantGate: no grant key at or above an open batch's
	// generation.
	guardBatchGrantGate mutationGuard = "fencing-batch-grant-gate"
	// guardResetFloorBelow: a reset record's reset floor lies below its
	// precondition floor.
	guardResetFloorBelow mutationGuard = "fencing-reset-floor-below"
	// guardRestoreNoOpenBatch: no restore request is consumed while a
	// generation batch is open.
	guardRestoreNoOpenBatch mutationGuard = "fencing-restore-no-open-batch"
	// guardResetGenerationFloor: a reset record's generation is its
	// generation floor + 1.
	guardResetGenerationFloor mutationGuard = "fencing-reset-generation-floor"

	// guardResetOneBatch: a reset request is neither consumed nor batched
	// while another batch is open.
	guardResetOneBatch mutationGuard = "fencing-reset-one-batch"
	// guardResetNoRestore: no reset request is consumed while a restore
	// ceremony is in progress.
	guardResetNoRestore mutationGuard = "fencing-reset-no-restore"
	// guardResetOthersHealthy: no reset request is consumed while a
	// fencing Provider is held for an authority log reason.
	guardResetOthersHealthy mutationGuard = "fencing-reset-others-healthy"
	// guardResetHostOfProvider: the host is a Host of the request's
	// Provider.
	guardResetHostOfProvider mutationGuard = "fencing-reset-host-of-provider"
	// guardResetObservedFloor: the host's clock floor is not below the
	// floor the request observed.
	guardResetObservedFloor mutationGuard = "fencing-reset-observed-floor"
	// guardResetFloorAhead: the host's clock floor lies ahead of the
	// authenticated time.
	guardResetFloorAhead mutationGuard = "fencing-reset-floor-ahead"
	// guardResetTimeAgreement: the authenticated time sources agree.
	guardResetTimeAgreement mutationGuard = "fencing-reset-time-agreement"
	// guardResetTimeRadius: an authenticated time reading is precise to
	// the maximum radius.
	guardResetTimeRadius mutationGuard = "fencing-reset-time-radius"
	// guardResetPendingExpires: a consumed request whose batch did not
	// open by its notAfter expires.
	guardResetPendingExpires mutationGuard = "fencing-reset-pending-expires"
	// guardResetWindow: consumed requests are collected for the batch
	// window before their batch opens.
	guardResetWindow mutationGuard = "fencing-reset-window"
	// guardResetAbandonOnFailure: a batch whose certification fails or
	// whose lead expires is abandoned (closed) in every log.
	guardResetAbandonOnFailure mutationGuard = "fencing-reset-abandon-on-failure"
	// guardResetTimeGivesUp: past the batch's generation advance, a
	// request whose authenticated time cannot be read in
	// MaxResetTimeAttempts runs is left out and the batch is closed.
	guardResetTimeGivesUp mutationGuard = "fencing-reset-time-gives-up"
	// guardBatchFinishedCarried: a checkpoint carries every closed batch
	// (its open and its close), and the executor reads them from it.
	guardBatchFinishedCarried mutationGuard = "fencing-batch-finished-carried"
	// guardResetTwoSources: a reset executor needs at least two time
	// sources unless a single one is explicitly allowed.
	guardResetTwoSources mutationGuard = "fencing-reset-two-sources"
	// guardResetRecordRead: a RESET grant is minted only from a stored
	// clock-floor reset record of the batch's generation.
	guardResetRecordRead mutationGuard = "fencing-reset-record-read"
	// guardResetRecordAgain: a request whose host's challenge is gone is
	// recorded again with a new challenge, at most MaxResetRecords times.
	guardResetRecordAgain mutationGuard = "fencing-reset-record-again"
	// guardResetAppliedDigest: a request whose host reports, in its
	// verified RESET challenge answer, that the last ceremony record it
	// applied is the request's reset record is applied, without a RESET
	// grant minted again.
	guardResetAppliedDigest mutationGuard = "fencing-reset-applied-digest"
	// guardResetSourceKeys: a reset executor's time sources have distinct
	// keys.
	guardResetSourceKeys mutationGuard = "fencing-reset-source-keys"
	// guardResetRecordKeys: a reset record appended carries its custody
	// sources' key digests.
	guardResetRecordKeys mutationGuard = "fencing-reset-record-keys"
	// guardResetFlagsKeys: the manager's reset and proof time sources have
	// distinct keys.
	guardResetFlagsKeys mutationGuard = "fencing-reset-flags-keys"
)

// batchMutationGuards lists the guards declared in this file.
func batchMutationGuards() []mutationGuard {
	return []mutationGuard{guardBatchOpenAbove, guardBatchOneOpen, guardBatchBlocksMinting, guardBatchAdvanceIsBatch,
		guardBatchResetMember, guardBatchCloseMatches, guardBatchCarried, guardBatchCheckpointVerified, guardBatchGrantGate,
		guardResetFloorBelow, guardResetGenerationFloor, guardRestoreNoOpenBatch,
		guardResetOneBatch, guardResetNoRestore, guardResetOthersHealthy, guardResetHostOfProvider, guardResetObservedFloor,
		guardResetFloorAhead, guardResetTimeAgreement, guardResetTimeRadius, guardResetPendingExpires, guardResetWindow,
		guardResetAbandonOnFailure, guardResetTimeGivesUp, guardBatchFinishedCarried, guardResetTwoSources, guardResetRecordRead,
		guardResetRecordAgain, guardResetAppliedDigest, guardResetSourceKeys,
		guardResetRecordKeys, guardResetFlagsKeys}
}
