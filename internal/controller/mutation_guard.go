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
)

// mutationGuards lists every manager mutation guard.
func mutationGuards() []mutationGuard {
	return []mutationGuard{guardRetireLedgerRaise, guardRetireAnswerPosition, guardCustodySecretReadReview, guardFenceFloorRecheck,
		guardMintEpochIsStartEpoch, guardGrantEpochIsTermEpoch, guardIntentMintEpoch, guardHWAckedReset, guardOrphanHold,
		guardOperationSession}
}
