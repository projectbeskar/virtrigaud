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

// Package guard names the safety guards of the per-host agent's operation
// store, so that a mutation test build can switch one of them off.
//
// In every ordinary build Off is a constant false and the compiler removes the
// checks. Only a test binary built with the virtrigaud_mutation build tag reads
// the VIRTRIGAUD_MUTATION environment variable and reports the named guard as
// switched off. hack/agent-mutation.sh runs the agent tests once per guard and
// reports every guard whose removal no test notices.
package guard

// Name identifies one guard.
type Name string

// The guards. Each one is a check the store's safety argument relies on.
const (
	// TombstoneLookup: admission consults op_id tombstones.
	TombstoneLookup Name = "tombstone-lookup"
	// TombstoneKept: compaction keeps tombstones.
	TombstoneKept Name = "tombstone-kept"
	// Witness: a once step creates its witness before its effect.
	Witness Name = "witness"
	// WitnessKept: compaction keeps witness files.
	WitnessKept Name = "witness-kept"
	// AuditTrimOnlyAudit: audit retention removes audit events only, never
	// an op_id tombstone or a VM tombstone.
	AuditTrimOnlyAudit Name = "audit-trim-only-audit"
	// AuditTrimEmittedOnly: audit retention removes only events at or below
	// the persisted audit cursor (emitted to the sink).
	AuditTrimEmittedOnly Name = "audit-trim-emitted-only"
	// AuditReplayCeiling: after a failed replay at open, the audit cursor
	// never passes the last event emitted contiguously, and stays where it
	// is when it could not be read.
	AuditReplayCeiling Name = "audit-replay-ceiling"
	// AnchorBeforeAck: a commit returns only after its anchor record is
	// appended.
	AnchorBeforeAck Name = "anchor-before-ack"
	// AnchorFsync: the anchor append is fsynced.
	AnchorFsync Name = "anchor-fsync"
	// CommitAfterContinuity: no commit happens before continuity is
	// established.
	CommitAfterContinuity Name = "commit-after-continuity"
	// VMBusy: admission refuses a second non-terminal operation for a VM.
	VMBusy Name = "vm-busy"
	// Binding: admission checks the VM binding.
	Binding Name = "binding"
	// Attempt: admission refuses an attempt that does not increase.
	Attempt Name = "attempt"
	// MintEpoch: admission refuses a first delivery minted before the
	// enrolment started.
	MintEpoch Name = "mint-epoch"
	// QuarantinePersist: a quarantine is written durably.
	QuarantinePersist Name = "quarantine-persist"
	// RefuseNoSync: opening a store refuses unsynchronised bbolt options.
	RefuseNoSync Name = "refuse-nosync"
	// LockFile: Open takes the single-writer lock file before touching any
	// other file.
	LockFile Name = "lock-file"
	// MarkerCheck: a missing or mismatched store marker is a loss, not
	// rewritten.
	MarkerCheck Name = "marker-check"
	// QuarantineRewrite: an open that finds a loss re-writes every missing
	// quarantine record.
	QuarantineRewrite Name = "quarantine-rewrite"
	// WitnessScan: recovery treats a witness of an unknown operation as an
	// inconsistent store.
	WitnessScan Name = "witness-scan"
	// CommitErrorQuarantine: a bbolt commit error that did not come from the
	// transaction function quarantines the store.
	CommitErrorQuarantine Name = "commit-error-quarantine"
	// CloseAfterIOError: after an I/O failure the store stops serving reads
	// through bbolt's in-memory state.
	CloseAfterIOError Name = "close-after-io-error"
	// UnknownEnrolmentNotDefinite: a grant naming an enrolment the store has
	// no record of is not refused as definitely not performed.
	UnknownEnrolmentNotDefinite Name = "unknown-enrolment-not-definite"
	// KnownBeforeMismatch: admission answers a known op_id from its record
	// or tombstone before refusing on the enrolment.
	KnownBeforeMismatch Name = "known-before-mismatch"
	// FreezeResumeRecover: recovery finishes a re-enrolment freeze that a
	// crash left incomplete, before it classifies any operation.
	FreezeResumeRecover Name = "freeze-resume-recover"
	// FreezeResumeReenrol: Reenrol finishes an incomplete freeze before it
	// activates the new enrolment.
	FreezeResumeReenrol Name = "freeze-resume-reenrol"
	// ClockFloorNeverLower: the clock floor's commit refuses a value below
	// the one stored.
	ClockFloorNeverLower Name = "clock-floor-never-lower"
	// ClockFloorReadOnlyOpen: the clock floor writes nothing until the agent
	// starts persisting it after continuity is established.
	ClockFloorReadOnlyOpen Name = "clock-floor-read-only-open"
	// SignerPeerCheck: the signer serves only the agent's uid.
	SignerPeerCheck Name = "signer-peer-check"
	// SignerClientPeerCheck: the agent talks only to the signer's uid.
	SignerClientPeerCheck Name = "signer-client-peer-check"
	// SignerDigestCheck: the signer signs only a SHA-256 digest of exactly
	// 32 bytes.
	SignerDigestCheck Name = "signer-digest-check"
	// SignerRateLimit: the signer refuses signatures above its rate limit.
	SignerRateLimit Name = "signer-rate-limit"
	// SignerVerify: the agent verifies the signature the signer returns.
	SignerVerify Name = "signer-verify"
	// SourceThrottle: connections above a source address's rate are closed
	// before the TLS handshake.
	SourceThrottle Name = "source-throttle"
	// HandshakeCap: at most a fixed number of TLS handshakes run at once.
	HandshakeCap Name = "handshake-cap"
	// RefusalLinger: a connection whose client certificate the agent refused
	// after the client's last flight is half-closed and drained, not closed
	// outright, so that the client reads the alert instead of a reset.
	RefusalLinger Name = "refusal-linger"
	// HostKeyUnreadable: the agent refuses to start when it can read the
	// host key file.
	HostKeyUnreadable Name = "host-key-unreadable"
	// KernelFloor: the agent refuses to start or enrol on a kernel release
	// below its kernel floor (kernelrel.AgentFloor).
	KernelFloor Name = "kernel-floor"
	// DeletedOnlyFromVMTombstone: a VM answer says a placement was deleted
	// only from the VM tombstone of its completed Delete, never from the
	// absence of a VM record.
	DeletedOnlyFromVMTombstone Name = "deleted-only-from-vm-tombstone"
	// OwnerRecordedOnCreate: the accepted Create of a new VM placement
	// records the Provider and the owner's namespace and name on its VM
	// record, which the owner-filtered listing answers from.
	OwnerRecordedOnCreate Name = "owner-recorded-on-create"
	// OwnerListProviderFilter: the owner-filtered listing never reports a VM
	// record of another Provider.
	OwnerListProviderFilter Name = "owner-list-provider-filter"
	// OwnerListNameFilter: the owner-filtered listing reports only the VM
	// records of the namespace and name asked for (and those whose owner
	// cannot be read).
	OwnerListNameFilter Name = "owner-list-name-filter"
	// OwnerListUnreadableReported: the owner-filtered listing reports a VM
	// record that names no owner as unreadable, never leaves it out.
	OwnerListUnreadableReported Name = "owner-list-unreadable-reported"
	// OwnerListBounded: the owner-filtered listing reports at most
	// MaxOwnerListVMs records.
	OwnerListBounded Name = "owner-list-bounded"
	// OwnerListEnrolmentProvider: the agent answers an owner-filtered
	// listing only while its store's active enrolment is of the Provider its
	// host certificate names.
	OwnerListEnrolmentProvider Name = "owner-list-enrolment-provider"
	// OwnerListRefusesQuarantined: the agent answers no owner-filtered
	// listing while its store is quarantined (its records may be lost).
	OwnerListRefusesQuarantined Name = "owner-list-refuses-quarantined"
	// OwnerListRequiresReady: the agent answers an owner-filtered listing
	// only while it is READY (attested, its store recovered and in
	// continuity); otherwise it refuses UNATTESTED.
	OwnerListRequiresReady Name = "owner-list-requires-ready"
	// OwnerListStateBeforeRead: the store's owner listing refuses before it
	// reads while its journal is lost or not ready, its recovery has not
	// run, or a re-enrolment freeze is incomplete.
	OwnerListStateBeforeRead Name = "owner-list-state-before-read"
	// OwnerListStateAfterRead: the store's owner listing checks its state
	// again after the read, so a quarantine that landed meanwhile voids the
	// answer.
	OwnerListStateAfterRead Name = "owner-list-state-after-read"
	// LookupBeforeEnrolment: the agent's operation path answers a known op_id
	// from the store before it refuses a grant naming another Provider or
	// enrolment, and never refuses an enrolment the store has no record of as
	// definitely not performed.
	LookupBeforeEnrolment Name = "lookup-before-enrolment"
	// RecoveredOpsRun: the agent starts a runner for every operation that
	// recovery left runnable, so that no operation stays running without one.
	RecoveredOpsRun Name = "recovered-ops-run"
	// InventoryValidate: a host inventory is checked against the inventory
	// field rules before it is put in an answer and again before it is
	// signed.
	InventoryValidate Name = "inventory-validate"
	// InventoryOnlyWhenAsked: an inventory is never put in the answer to a
	// request that did not ask for one.
	InventoryOnlyWhenAsked Name = "inventory-only-when-asked"
	// EnrolKeyNeverReplaced: enrolment never replaces an existing host key.
	EnrolKeyNeverReplaced Name = "enrol-key-never-replaced"
	// EnrolCSRKeyType: the enrolment request is built only for an ECDSA
	// P-256 key.
	EnrolCSRKeyType Name = "enrol-csr-key-type"
	// EnrolCSRURIs: the enrolment request carries exactly the host URI and
	// the manager's enrolment record URIs.
	EnrolCSRURIs Name = "enrol-csr-uris"
	// EnrolRequestKey: a certificate is installed only for a request made
	// with the signer's key, refused before anything is written.
	EnrolRequestKey Name = "enrol-request-key"
	// EnrolNoReplace: an installed host certificate is replaced only on
	// request.
	EnrolNoReplace Name = "enrol-no-replace"
	// EnrolSameEnrolment: a certificate for the enrolment that is already
	// installed is not installed again.
	EnrolSameEnrolment Name = "enrol-same-enrolment"
	// EnrolLoaderCheck: the installed file is confirmed with the daemon's own
	// loader, and removed or restored when the loader refuses it.
	EnrolLoaderCheck Name = "enrol-loader-check"
	// EnrolEpochAhead: a replacing certificate is installed only when its
	// start epoch is after the host's last start epoch.
	EnrolEpochAhead Name = "enrol-epoch-ahead"
	// ReenrolEpochAhead: the daemon re-enrols only at a certificate's start
	// epoch that is after the store's last start epoch.
	ReenrolEpochAhead Name = "reenrol-epoch-ahead"
	// ConfirmForActive: a relayed freeze confirmation is applied only when it
	// names the store's active enrolment.
	ConfirmForActive Name = "confirm-for-active"
	// ConfirmOnlyFrozen: a freeze confirmation discards only a frozen
	// enrolment, never the active one.
	ConfirmOnlyFrozen Name = "confirm-only-frozen"
	// RetiredNotHeld: a retired enrolment's operations are answered as
	// discarded (admission, lookups, answers) while a confirmed discard is
	// still removing their records.
	RetiredNotHeld Name = "retired-not-held"
	// DiscardChunked: one transaction of a confirmed discard removes at most
	// the discard chunk's records.
	DiscardChunked Name = "discard-chunked"
	// DiscardResume: compaction finishes a confirmed discard that a crash
	// interrupted.
	DiscardResume Name = "discard-resume"
	// DiscardPrompt: the agent compacts at its next check while a confirmed
	// discard has records left, whatever the compaction backoff.
	DiscardPrompt Name = "discard-prompt"
	// DiscardOnlyRetired: compaction removes the records of an enrolment the
	// discard marker names only when it is retired.
	DiscardOnlyRetired Name = "discard-only-retired"
	// FreezeRefusalReported: a freeze confirmation refused because too many
	// discards are pending is reported as refused over capacity, never as
	// applied, so that the Provider relays it again.
	FreezeRefusalReported Name = "freeze-refusal-reported"
	// SignerRenewalURIs: the signer builds a renewal certificate request only
	// for a host URI identity and an enrolment record.
	SignerRenewalURIs Name = "signer-renewal-uris"
	// SignerActivatePin: the signer puts in use only the pending key the
	// caller names.
	SignerActivatePin Name = "signer-activate-pin"
	// RenewChain: a renewed certificate is staged only when it chains to the
	// pinned host identity issuer and is valid now.
	RenewChain Name = "renew-chain"
	// RenewProfile: a renewed certificate is staged only when it meets the
	// agent certificate profile.
	RenewProfile Name = "renew-profile"
	// RenewMinLifetime: a renewed certificate is staged only when its lifetime
	// is at least hostidentity.MinLifetime (it could not finish a renewal).
	RenewMinLifetime Name = "renew-min-lifetime"
	// RenewSameIdentity: a renewed certificate is staged only when it carries
	// exactly the current certificate's identities (same enrolment, same
	// epoch).
	RenewSameIdentity Name = "renew-same-identity"
	// RenewPendingKey: a renewed certificate is staged only when it certifies
	// the key of the host's own pending renewal.
	RenewPendingKey Name = "renew-pending-key"
	// RenewActivateStaged: only the staged certificate, byte for byte, is put
	// in use.
	RenewActivateStaged Name = "renew-activate-staged"
	// RenewalOnlyWhenAsked: a pending renewal request is put only in the
	// answer of a GetHostInfo that asked for it.
	RenewalOnlyWhenAsked Name = "renewal-only-when-asked"
	// EnrolStatePersistent: every enrolment step refuses, before it writes
	// anything, when the agent's state directory is not on persistent
	// storage.
	EnrolStatePersistent Name = "enrol-state-persistent"
	// SignerKeyDirPersistent: the host key is created, and the signer starts,
	// only when the key file's directory is on persistent storage.
	SignerKeyDirPersistent Name = "signer-key-dir-persistent"
	// BootStartMarker: boot-start starts nothing when the marker of the
	// current boot (the userspace the boot or the last soft reboot started)
	// exists.
	BootStartMarker Name = "boot-start-marker"
	// BootStartMarkerExcl: boot-start starts nothing when its exclusive
	// create of the current boot's marker finds that another run created it
	// first (after this run's existence check).
	BootStartMarkerExcl Name = "boot-start-marker-excl"
	// BootStartStartedSince: boot-start starts nothing when the agent was
	// already started since the current boot (or soft reboot) began.
	BootStartStartedSince Name = "boot-start-started-since"
	// StoreCapacityOnlyWhenAsked: the store capacity is put only in the
	// answer of a GetHostInfo that asked for it (an older manager refuses an
	// answer that carries a field it does not know).
	StoreCapacityOnlyWhenAsked Name = "store-capacity-only-when-asked"
	// StorageOnlyWhenAsked: the storage state is put only in the answer of a
	// GetHostInfo that asked for it (an older manager refuses an answer that
	// carries a field it does not know).
	StorageOnlyWhenAsked Name = "storage-only-when-asked"
	// StorageAnsweredWhenAsked: the storage state is put in every answer of
	// a GetHostInfo that asked for it, with no pools when the agent runs no
	// local storage, so a manager can tell a stripped request from an older
	// agent.
	StorageAnsweredWhenAsked Name = "storage-answered-when-asked"
	// StorageReasonClosed: a pool's not-ready reason in a host answer is one
	// of the contract's closed set, never the agent's own reason or detail
	// (an agent-internal reason maps to the closest contract reason).
	StorageReasonClosed Name = "storage-reason-closed"
	// StorageDefaultFirst: the host's default pool is the first pool of the
	// storage state (the manager judges StorageReady by it).
	StorageDefaultFirst Name = "storage-default-first"
	// StorageReportNonBlocking: a GetHostInfo reads the storage report's
	// snapshot only; it never refreshes it itself (which reads the pools and
	// the store, and can wait on a wedged file system).
	StorageReportNonBlocking Name = "storage-report-non-blocking"
	// StorageReportStaleNotReady: a storage snapshot older than its maximum
	// age (its refresh is stuck) is never served; every pool is reported not
	// ready instead.
	StorageReportStaleNotReady Name = "storage-report-stale-not-ready"
	// PoolStatusChangeSignalled: every change of a pool's status signals
	// the storage report, so a pool that becomes not ready is reported at
	// once, not at the next periodic refresh.
	PoolStatusChangeSignalled Name = "pool-status-change-signalled"
	// OperationLedgerFields: an operation answer's ledger fields (the
	// acceptance position and awaiting_request) are signed only in the
	// answer to a request that asked for the ledger protocol, the head and
	// awaiting_request only for an accepted operation.
	OperationLedgerFields Name = "operation-ledger-fields"
	// LedgerFieldsOnlyWhenAsked: the host ledger fields of an answer (the
	// attestation id and ledger version echo of its context, the ledger
	// state of a host answer) are signed only in the answer to a request that
	// asked for the ledger protocol, or in a host authority answer.
	LedgerFieldsOnlyWhenAsked Name = "ledger-fields-only-when-asked"
	// LedgerReasonsGated: a quarantine an attestation recorded is reported
	// with its own reason only to a request that asked for the ledger
	// protocol (or in a host authority answer), and as rolled_back to any
	// other.
	LedgerReasonsGated Name = "ledger-reasons-gated"
	// OriginOnlyFirstEnrolment: a store records its origin enrolment only in
	// the activation of its first enrolment, never for a store enrolled
	// before origin evidence existed.
	OriginOnlyFirstEnrolment Name = "origin-only-first-enrolment"
	// OriginNeverRewritten: a store's origin enrolment, once recorded, is
	// never replaced.
	OriginNeverRewritten Name = "origin-never-rewritten"
	// LedgerRetentionFloor: a checkpoint prunes no chain entry at or above
	// the position of the last attestation.
	LedgerRetentionFloor Name = "ledger-retention-floor"
	// AttestStoreMatch: an attestation that names another store quarantines
	// the store.
	AttestStoreMatch Name = "attest-store-match"
	// AttestNotAhead: an attestation that names a position beyond the store's
	// chain quarantines the store.
	AttestNotAhead Name = "attest-not-ahead"
	// AttestHeadCompare: an attestation passes only when the store holds the
	// attested head (or a matching checkpoint) and quarantines it otherwise.
	AttestHeadCompare Name = "attest-head-compare"
	// AttestMarkMax: a re-attestation never lowers the ledger mark.
	AttestMarkMax Name = "attest-mark-max"
	// ChallengeSingleUse: an attestation challenge is consumed by the first
	// attestation that names it.
	ChallengeSingleUse Name = "challenge-single-use"
	// ChallengePurpose: an attestation is applied only with a challenge of
	// the purpose the agent's state allows (a first attestation while
	// awaiting one, a re-attestation while attested).
	ChallengePurpose Name = "challenge-purpose"
	// ChallengeExpiry: an attestation challenge is refused once its validity
	// has passed.
	ChallengeExpiry Name = "challenge-expiry"
	// MutationsAfterAttestation: every mutating call is refused until the
	// agent is attested.
	MutationsAfterAttestation Name = "mutations-after-attestation"
	// NoCommitBeforeAttest: the agent starts recovery, and the commits that
	// come with it, only after its first attestation.
	NoCommitBeforeAttest Name = "no-commit-before-attest"
	// LedgerGate: an accepted operation commits its first step intent only
	// once the ledger mark of the current attestation session covers its
	// acceptance.
	LedgerGate Name = "ledger-gate"
	// AwaitRequest: an accepted operation the ledger mark covers starts
	// without its request bytes only when the executor runs its kind without
	// them.
	AwaitRequest Name = "await-request"
	// LedgerBehindCount: a new operation is refused while the accepted
	// operations above the ledger mark are at their bound.
	LedgerBehindCount Name = "ledger-behind-count"
	// LedgerBehindBytes: the request bytes held for parked operations never
	// exceed their budget; a new operation whose request would is refused.
	LedgerBehindBytes Name = "ledger-behind-bytes"
	// LedgerMarkSession: a ledger mark is applied only for the current
	// attestation session.
	LedgerMarkSession Name = "ledger-mark-session"
	// LedgerMarkStoreMatch: a ledger mark that names another store
	// quarantines the store.
	LedgerMarkStoreMatch Name = "ledger-mark-store-match"
	// LedgerMarkNotAhead: a ledger mark beyond the store's chain quarantines
	// the store.
	LedgerMarkNotAhead Name = "ledger-mark-not-ahead"
	// LedgerMarkHeadCompare: a ledger mark is applied only when the store's
	// head at its position equals the mark's head, and quarantines it
	// otherwise.
	LedgerMarkHeadCompare Name = "ledger-mark-head-compare"
	// ExpectKnownRefused: an op_id the store has no record or tombstone of
	// is never accepted when its grant sets expect_known.
	ExpectKnownRefused Name = "expect-known-refused"
	// ReceiptOnlyAccepted: an operation receipt is signed only for an
	// operation whose record is ACCEPTED, in the session the store held when
	// it decided.
	ReceiptOnlyAccepted Name = "receipt-only-accepted"
	// AttestRecordFirst: a store's first attestation commits the store's
	// attestation record before it creates the attestation session, and
	// creates none when that commit fails.
	AttestRecordFirst Name = "attest-record-first"
	// AttestRecordNeverRewritten: a store's attestation record, once
	// committed, is never rewritten by a later attestation.
	AttestRecordNeverRewritten Name = "attest-record-never-rewritten"
	// AttestRecordReported: every host ledger state of version 2 or higher
	// reports the store's attestation record.
	AttestRecordReported Name = "attest-record-reported"
	// RetireTraceScan: a retire-if-unknown scans the executor's objects for
	// a trace of the operation before it retires it, and quarantines the
	// store on a trace no record explains.
	RetireTraceScan Name = "retire-trace-scan"
	// RetireRecordLookup: a retire-if-unknown answers from the operation's
	// record or tombstone, under the store lock, and never retires an
	// operation the store knows.
	RetireRecordLookup Name = "retire-record-lookup"
	// RetireWitnessCheck: a retire-if-unknown of an operation with no
	// record quarantines the store when a witness file, or a VM record
	// naming it busy, exists.
	RetireWitnessCheck Name = "retire-witness-check"
	// RetireSession: a retire-if-unknown is refused unless it names the
	// store's current attestation session.
	RetireSession Name = "retire-session"
	// RetireEnrolmentActive: a retire-if-unknown is refused unless it names
	// the active enrolment.
	RetireEnrolmentActive Name = "retire-enrolment-active"
	// RetireAttemptMark: a retire-if-unknown raises the attempt mark of the
	// operation's VM and kind, so attempts keep increasing.
	RetireAttemptMark Name = "retire-attempt-mark"
	// RetireRecheckLocked: a retire-if-unknown checks the session and the
	// store's readiness again under the store lock, after its trace scan.
	RetireRecheckLocked Name = "retire-recheck-locked"
	// FencingFieldsNeverSigned: no answer that uses a shape reserved for
	// host-scoped fencing (a fencing state, the fencing mode, a fencing
	// version echo, a TIME or RESET challenge purpose, an authority answer's
	// activation fields) is ever signed; fencing is not implemented.
	FencingFieldsNeverSigned Name = "fencing-fields-never-signed"
	// ForeignBucketsRefused: opening a store that holds a bucket of a feature
	// the opener did not enable is refused, whatever the schema numbers say.
	ForeignBucketsRefused Name = "foreign-buckets-refused"
	// OpRunnableExecuting: an operation is runnable for a storage commit only
	// while its record is Executing.
	OpRunnableExecuting Name = "op-runnable-executing"
	// OpRunnableEnrolment: an operation is runnable for a storage commit only
	// in the current enrolment, which is neither frozen nor retired.
	OpRunnableEnrolment Name = "op-runnable-enrolment"
	// BeforeDiscardHook: the discard of a frozen enrolment is confirmed only
	// after the before-discard hook has run for it.
	BeforeDiscardHook Name = "before-discard-hook"
	// BeforeDiscardFrozenOnly: the before-discard hook runs only for an
	// enrolment that is frozen, never for the active one.
	BeforeDiscardFrozenOnly Name = "before-discard-frozen-only"
	// BeforeDiscardPreconditions: the before-discard hook runs only when the
	// discard itself would start: no freeze in progress, the enrolment not
	// already being discarded, discards not over capacity, another enrolment
	// active.
	BeforeDiscardPreconditions Name = "before-discard-preconditions"
	// ExecutorChangedStorage: an agent started with another executor refuses
	// to start while the store holds a storage record.
	ExecutorChangedStorage Name = "executor-changed-storage"
	// ExecutorChangedOpenOps: an agent started with another executor refuses
	// to start while an enrolment has an operation that is not terminal.
	ExecutorChangedOpenOps Name = "executor-changed-open-ops"
	// ExecutorPlanVersionOpenOps: an agent started with another plan version
	// of the same executor refuses to start while an enrolment has an
	// operation that is not terminal.
	ExecutorPlanVersionOpenOps Name = "executor-plan-version-open-ops"
	// StorageEpochNeverLower: a pool record is never written with an epoch
	// high-water mark below the stored one.
	StorageEpochNeverLower Name = "storage-epoch-never-lower"
	// StorageBindingRemovalNeedsTombstone: a binding record is removed only
	// in a transaction in which its storage tombstone exists.
	StorageBindingRemovalNeedsTombstone Name = "storage-binding-removal-needs-tombstone"
	// StorageCompactHoldKept: compaction keeps a storage operation that is
	// held.
	StorageCompactHoldKept Name = "storage-compact-hold-kept"
	// StorageCompactLiveOwnerKept: compaction keeps a storage operation whose
	// owning operation is OutcomeUnknown or FailedDirty in a live enrolment.
	StorageCompactLiveOwnerKept Name = "storage-compact-live-owner-kept"
	// StorageCompactReferencedKept: compaction keeps a storage operation while
	// a staging, trash or cache-tmp entry still carries its identifier.
	StorageCompactReferencedKept Name = "storage-compact-referenced-kept"
	// StorageCompactReflectedOnly: compaction drops a finished create or
	// delete only when its binding record or storage tombstone reflects it.
	StorageCompactReflectedOnly Name = "storage-compact-reflected-only"
	// StorageCompactOwnerTerminal: compaction drops a storage operation only
	// when its owning operation has a tombstone or its enrolment is retired.
	StorageCompactOwnerTerminal Name = "storage-compact-owner-terminal"
	// StorageCompactInternalTerminal: compaction drops an agent-internal
	// storage operation only when it is done or not performed.
	StorageCompactInternalTerminal Name = "storage-compact-internal-terminal"
	// StorageCompactInternalReferenced: compaction keeps an agent-internal
	// storage operation while a cache-tmp or trash entry carries its
	// identifier.
	StorageCompactInternalReferenced Name = "storage-compact-internal-referenced"
	// StorageTombstoneKept: compaction drops a storage tombstone only when the
	// VM tombstone of the same key exists and no binding record or unfinished
	// delete remains.
	StorageTombstoneKept Name = "storage-tombstone-kept"
	// StorageBindingsKept: compaction never drops a binding record.
	StorageBindingsKept Name = "storage-bindings-kept"
	// StoragePoolsKept: compaction never drops a pool record.
	StoragePoolsKept Name = "storage-pools-kept"
	// StorageCacheKept: compaction never drops a cache entry record.
	StorageCacheKept Name = "storage-cache-kept"
	// StorageHoldFolded: before a retired enrolment's storage operations are
	// discarded, each held or unfinished one is folded into its binding
	// record.
	StorageHoldFolded Name = "storage-hold-folded"
	// StorageFoldAllHolds: when a binding already carries a hold, the hold of
	// another operation folded into it is recorded too, never dropped.
	StorageFoldAllHolds Name = "storage-fold-all-holds"
	// StorageFoldReferencedKept: the discard of a retired enrolment keeps a
	// finished storage operation while a pool entry still carries its
	// identifier.
	StorageFoldReferencedKept Name = "storage-fold-referenced-kept"
	// StorageFoldSkipsBadRecords: a malformed storage operation record is left
	// in place and reported, and does not stop the discard of the others.
	StorageFoldSkipsBadRecords Name = "storage-fold-skips-bad-records"
	// StoragePutOpOwnerMatch: a storage operation is written only when the
	// owner it names matches its key.
	StoragePutOpOwnerMatch Name = "storage-put-op-owner-match"
	// StorageHeldBindingCreated: a held operation with no binding record gets
	// a held binding record when it is folded, so that its remnant stays
	// explained.
	StorageHeldBindingCreated Name = "storage-held-binding-created"

	// Host-scoped fencing (development builds only).

	// FenceFloorBound: an enrolment whose fencing floor is at or above the
	// absolute ceiling (2^63) is refused.
	FenceFloorBound Name = "fence-floor-bound"
	// FenceFloorInit: a fencing-mode enrolment's activated epoch starts at
	// its fencing floor.
	FenceFloorInit Name = "fence-floor-init"
	// FencingMinReader: the transaction that writes a fencing-mode
	// enrolment raises the store's min_reader_version to the fencing schema.
	FencingMinReader Name = "fencing-min-reader"
	// MinGenerationCarried: a new fencing-mode enrolment starts at the
	// highest minimum generation an earlier enrolment of the same Provider
	// held in the store.
	MinGenerationCarried Name = "min-generation-carried"
	// MinGenerationSameInstall: the minimum generation is carried forward
	// only from an enrolment of the same installation (generations restart
	// with a new installation).
	MinGenerationSameInstall Name = "min-generation-same-install"
	// FencingStateTrimmed: the fencing state of a frozen or discarded
	// enrolment keeps only its Provider, installation and minimum
	// generation; its grant evidence and consumed request journal are
	// dropped.
	FencingStateTrimmed Name = "fencing-state-trimmed"
	// FencingEpochEqualsHW: an operation, ledger mark or retirement grant of
	// a fencing-mode enrolment is accepted only under the activated epoch.
	FencingEpochEqualsHW Name = "fencing-epoch-equals-hw"
	// ActivateJumpBound: an activation raises the activated epoch's counter
	// by at most the jump bound.
	ActivateJumpBound Name = "activate-jump-bound"
	// HWDurableBeforeAck: an activation's new fencing state is committed
	// before the host answers.
	HWDurableBeforeAck Name = "hw-durable-before-ack"
	// MinGeneration: a grant whose authority generation is below the
	// host's minimum is refused.
	MinGeneration Name = "min-generation"
	// GenerationJumpBound: a grant's authority generation exceeds the
	// host's minimum by at most the generation jump bound.
	GenerationJumpBound Name = "generation-jump-bound"
	// CeremonyGenerationBound: a ceremony record raises the generation jump
	// bound to the margin bound only when its ceremony took the margin (a
	// record that verified its head current keeps the ordinary bound).
	CeremonyGenerationBound Name = "ceremony-generation-bound"
	// CeremonyEpochBound: only a restore record lets the activated epoch
	// jump beyond the ordinary bound, and only to just above its counter
	// floor.
	CeremonyEpochBound Name = "ceremony-epoch-bound"
	// CeremonyReplay: a ceremony record of a request the enrolment executed
	// under another record is refused.
	CeremonyReplay Name = "ceremony-replay"
	// CeremonyConsumed: an applied ceremony record's request is journalled
	// in the same commit as the fencing state it sets.
	CeremonyConsumed Name = "ceremony-consumed"
	// CeremonyHostPosition: the host's authority log position past a
	// restore record's old head, in an incarnation it does not acknowledge
	// exactly, refuses the record.
	CeremonyHostPosition Name = "ceremony-host-position"
	// CeremonyPositionGeneration: a host position across a restore is
	// judged by the incarnation its authority generation lies in and against
	// the generations the record names, never by reading its generation as
	// an incarnation.
	CeremonyPositionGeneration Name = "ceremony-position-generation"
	// AdminPrecondition: an administrative grant naming another operation
	// store than this one is refused (PRECONDITION_FAILED).
	AdminPrecondition Name = "admin-precondition"
	// AdminGeneration: an administrative grant passes the minimum
	// generation and its jump bound.
	AdminGeneration Name = "admin-generation"
	// AdminEpochFloor: an administrative grant whose epoch is below the
	// activated one (a deposed manager term) is refused STALE_EPOCH.
	AdminEpochFloor Name = "admin-epoch-floor"
	// AdminReplay: an administrative grant of a request the enrolment
	// executed already is refused REQUEST_CONSUMED.
	AdminReplay Name = "admin-replay"
	// AdminQuarantineIdempotent: a quarantine whose request the enrolment
	// journalled already (an agent that stopped between that commit and the
	// quarantine) is applied again, never refused as a replay.
	AdminQuarantineIdempotent Name = "admin-quarantine-idempotent"
	// SiteRestoreMode: a site restore's restore record puts the enrolment
	// into restored mode in the commit that applies it.
	SiteRestoreMode Name = "site-restore-mode"
	// SiteRestoreMarksOps: entering restored mode records every open
	// operation without a runner OutcomeUnknown{site_restore} in the same
	// commit.
	SiteRestoreMarksOps Name = "site-restore-marks-ops"
	// SiteRestoreRetireRefused: in restored mode a retire-if-unknown of an
	// operation minted before the site restore is refused SITE_RESTORED.
	SiteRestoreRetireRefused Name = "site-restore-retire-refused"
	// SiteRestoreRunnerExit: an operation minted before the site restore
	// that was running when the record was applied ends OutcomeUnknown{
	// site_restore} in the commit that ends its step, or when its run
	// stops.
	SiteRestoreRunnerExit Name = "site-restore-runner-exit"
	// AdminConsumed: an applied administrative grant's request is
	// journalled in the same commit.
	AdminConsumed Name = "admin-consumed"
	// JumpApprovalAboveHW: a jump approval at or below the activated epoch
	// (never usable) is refused.
	JumpApprovalAboveHW Name = "jump-approval-above-hw"
	// JumpApprovalExact: a held jump approval lifts the activation jump
	// bound only for exactly its epoch.
	JumpApprovalExact Name = "jump-approval-exact"
	// JumpApprovalOnce: an activation that raises the activated epoch to or
	// past a held jump approval's epoch clears it.
	JumpApprovalOnce Name = "jump-approval-once"
	// CeremonyPositionUnjudged: a host position below every incarnation a
	// restore record names (the host was offline across an earlier
	// ceremony) refuses the record instead of being accepted unjudged.
	CeremonyPositionUnjudged Name = "ceremony-position-unjudged"
	// CeremonyTailAfterSeq: the after-sequence rule of an acknowledged tail
	// covers only positions in a tail whose after-sequence names a record
	// that was read (its authority generation is known) or that lies below
	// the old head's incarnation; a tail of a newer incarnation than the
	// old head's covers its exact keys only.
	CeremonyTailAfterSeq Name = "ceremony-tail-after-seq"
	// GenerationEveryGrant: an operation, ledger mark or retirement grant of a
	// fencing-mode enrolment passes the minimum generation and its jump
	// bound too, not only an activation.
	GenerationEveryGrant Name = "generation-every-grant"
	// EALPosition: an activation or attestation whose authority log
	// position is below the host's is refused.
	EALPosition Name = "eal-position"
	// EALGrantKept: the grant that set the authority log position is kept
	// with it.
	EALGrantKept Name = "eal-grant-kept"
	// ActivateSession: an activation is accepted only into the current
	// attestation session.
	ActivateSession Name = "activate-session"
	// IssuedFloor: an attestation whose epoch is below the manager's issued
	// floor is refused.
	IssuedFloor Name = "issued-floor"
	// HWAckedAtAttest: an attestation whose acknowledged epoch is above the
	// store's activated epoch quarantines the store.
	HWAckedAtAttest Name = "hw-acked-at-attest"
	// StepStartEpoch: a step of an operation of a fencing-mode enrolment
	// starts only while the operation was accepted or adopted at the
	// activated epoch.
	StepStartEpoch Name = "step-start-epoch"
	// StepResumeEpoch: a step whose intent is already recorded (resumed after
	// a restart, or retried) runs its witness and effect only while the
	// operation was accepted or adopted at the activated epoch.
	StepResumeEpoch Name = "step-resume-epoch"
	// InheritedPageBytes: a page of inherited operations is bounded by its
	// encoded size, so that the answer that carries it can be signed.
	InheritedPageBytes Name = "inherited-page-bytes"
	// InheritedScanCap: a page of inherited operations scans a bounded
	// number of records under the store lock.
	InheritedScanCap Name = "inherited-scan-cap"
	// ConsumedRequest: an approved request is executed at most once per
	// enrolment.
	ConsumedRequest Name = "consumed-request"
	// RequestJournalBound: a full consumed request journal refuses every
	// further request.
	RequestJournalBound Name = "request-journal-bound"
	// OperationSessionCurrent: a new operation of a fencing-mode enrolment is
	// accepted only into the current attestation session.
	OperationSessionCurrent Name = "operation-session-current"
	// FencingModeGrantVersion: a fencing-mode host verifies grants at grant
	// version 3 only, an identity-mode host never at it.
	FencingModeGrantVersion Name = "fencing-mode-grant-version"
	// FencingStateOnlyWhenAsked: a host answer carries the fencing state
	// only to a request that asked for it.
	FencingStateOnlyWhenAsked Name = "fencing-state-only-when-asked"

	// ClockFloorVerifyAtFeff: under the corroborated clock rules every grant
	// is verified at max(wall clock, effective floor), not at the wall clock.
	ClockFloorVerifyAtFeff Name = "clock-floor-verify-at-feff"
	// ClockFloorDerate: the effective floor advances by raw time less 500
	// ppm, never by the full raw time.
	ClockFloorDerate Name = "clock-floor-derate"
	// ClockFloorTickNoRebase: the periodic tick never moves the raw-clock
	// anchor, so no credit is lost to rounding.
	ClockFloorTickNoRebase Name = "clock-floor-tick-no-rebase"
	// ClockFloorNoWallRaise: under the corroborated rules the wall clock
	// never raises the floor.
	ClockFloorNoWallRaise Name = "clock-floor-no-wall-raise"
	// ClockCatchUpFresh: a corroboration more than the agreement bound of raw
	// time after its challenge never moves the floor.
	ClockCatchUpFresh Name = "clock-catch-up-fresh"
	// ClockCatchUpAgree: a corroboration whose issued_at disagrees with the
	// wall clock or the challenge's window never moves the floor.
	ClockCatchUpAgree Name = "clock-catch-up-agree"
	// ClockCatchUpBudget: a catch-up of a set floor rises by at most the
	// uptime-earned budget.
	ClockCatchUpBudget Name = "clock-catch-up-budget"
	// ClockBudgetCap: the catch-up budget is capped.
	ClockBudgetCap Name = "clock-budget-cap"
	// ClockCorroborationOverdue: the tick raises the overdue alarm after
	// three hours of raw time without a corroboration.
	ClockCorroborationOverdue Name = "clock-corroboration-overdue"
	// ClockUncorroboratedFirst: an attestation that would leave the
	// corroborated floor unset is refused CLOCK_UNCORROBORATED.
	ClockUncorroboratedFirst Name = "clock-uncorroborated-first"
	// ClockCatchUpCommitted: a catch-up is applied only with the commit of
	// the attestation or time synchronisation it belongs to.
	ClockCatchUpCommitted Name = "clock-catch-up-committed"
	// TimeSyncEpochFenced: a time synchronisation grant is accepted only at
	// the activated epoch.
	TimeSyncEpochFenced Name = "time-sync-epoch-fenced"
	// TimeSyncRefusesAttestChallenge: a time synchronisation grant that names
	// an ATTEST or REATTEST challenge is refused.
	TimeSyncRefusesAttestChallenge Name = "time-sync-refuses-attest-challenge"
	// AttestRefusesTimeChallenge: an attestation grant that names a TIME
	// challenge is refused.
	AttestRefusesTimeChallenge Name = "attest-refuses-time-challenge"
	// ClockFloorStaleSaveBenign: a periodic save refused as taken before a
	// committed catch-up does not fail the clock floor.
	ClockFloorStaleSaveBenign Name = "clock-floor-stale-save-benign"
	// ClockMigratedUncorroborated: a floor carried over from the own-clock
	// rules opens marked never corroborated.
	ClockMigratedUncorroborated Name = "clock-migrated-uncorroborated"
	// ClockNoDowntimeCredit: a new boot anchors the floor and the budget at
	// the raw clock when the floor opens.
	ClockNoDowntimeCredit Name = "clock-no-downtime-credit"
	// ClockMergeNeverLower: a catch-up's record never writes a floor below
	// the stored one.
	ClockMergeNeverLower Name = "clock-merge-never-lower"
	// ClockMergeSeqOverflow: a catch-up whose sequence cannot be raised (it
	// is at the largest value) is refused and its plan aborted.
	ClockMergeSeqOverflow Name = "clock-merge-seq-overflow"

	// PoolMarkerSeal: a pool marker decodes only when its seal and canonical form verify.
	PoolMarkerSeal Name = "pool-marker-seal"
	// PoolEpochSameEpochOther: at start, a marker at the store's epoch written by another operation is MARKER_INVALID.
	PoolEpochSameEpochOther Name = "pool-epoch-same-epoch-other"
	// PoolEpochRenameLost: at start, the marker before the store's last, after a rename that was not confirmed durable, keeps the pool latched.
	PoolEpochRenameLost Name = "pool-epoch-rename-lost"
	// PoolEpochRepairCheck: at start, a marker one ahead is repaired forward only for an unfinished storage operation of the pool at the marker's record.
	PoolEpochRepairCheck Name = "pool-epoch-repair-check"
	// PoolEpochJournalLost: at start, a marker ahead of the store that no unfinished operation explains is JOURNAL_LOST.
	PoolEpochJournalLost Name = "pool-epoch-journal-lost"
	// PoolEpochRolledBack: at start, a marker behind the store is POOL_ROLLED_BACK.
	PoolEpochRolledBack Name = "pool-epoch-rolled-back"
	// PoolAdminRootOnly: the pool admin socket serves only a peer with uid 0.
	PoolAdminRootOnly Name = "pool-admin-root-only"
	// PoolRequiresEnrolment: a pool is registered only by an enrolled agent, bound to its host identity.
	PoolRequiresEnrolment Name = "pool-requires-enrolment"
	// PoolRegisterEmptyRoot: a fresh registration refuses a mount root that holds any entry.
	PoolRegisterEmptyRoot Name = "pool-register-empty-root"
	// PoolRootOwner: a pool root must be owned by the agent's user.
	PoolRootOwner Name = "pool-root-owner"
	// PoolMountRoot: a pool path must be a mount point of a filesystem's root directory.
	PoolMountRoot Name = "pool-mount-root"
	// PoolMountDevMatch: the opened pool root is on the device the mount table names.
	PoolMountDevMatch Name = "pool-mount-dev-match"
	// PoolFSType: a pool filesystem is XFS or ext4.
	PoolFSType Name = "pool-fs-type"
	// PoolFSUUIDRequired: a pool without a filesystem UUID is refused (no f_fsid fallback).
	PoolFSUUIDRequired Name = "pool-fs-uuid-required"
	// PoolUdevSingleMatch: a filesystem UUID found through the by-uuid links needs exactly one match.
	PoolUdevSingleMatch Name = "pool-udev-single-match"
	// PoolStableDevice: a pool on a device without a stable identity is refused.
	PoolStableDevice Name = "pool-stable-device"
	// PoolRegulatedEncrypted: the regulated profile refuses a pool with no dm-crypt device in its chain.
	PoolRegulatedEncrypted Name = "pool-regulated-encrypted"
	// PoolRegulatedPrjquota: the regulated profile refuses a pool without project quotas.
	PoolRegulatedPrjquota Name = "pool-regulated-prjquota"
	// PoolProbeNoDefaultACL: registration refuses a pool directory that carries a default ACL.
	PoolProbeNoDefaultACL Name = "pool-probe-no-default-acl"
	// PoolDuplicateScan: a pool whose UUID is on more than one mounted filesystem is DUPLICATE_POOL.
	PoolDuplicateScan Name = "pool-duplicate-scan"
	// PoolStartHostMatch: at start, a marker naming another host is FOREIGN_HOST.
	PoolStartHostMatch Name = "pool-start-host-match"
	// PoolStartIdentityMatch: at start, a filesystem or device identity that differs from the record is IDENTITY_MISMATCH.
	PoolStartIdentityMatch Name = "pool-start-identity-match"
	// PoolFaultSticky: a fault recorded in the pool record keeps the pool not ready at start.
	PoolFaultSticky Name = "pool-fault-sticky"
	// PoolFaultCommitted: a latched pool fault is committed to the pool record.
	PoolFaultCommitted Name = "pool-fault-committed"
	// PoolBumpReady: the marker is bumped only on a ready pool.
	PoolBumpReady Name = "pool-bump-ready"
	// PoolMarkerReread: every bump reads the marker again and latches MARKER_CHANGED, writing nothing, when it differs.
	PoolMarkerReread Name = "pool-marker-reread"
	// PoolEpochAbsorb: the commit after a marker rename, whatever its outcome, records the new epoch.
	PoolEpochAbsorb Name = "pool-epoch-absorb"
	// PoolEpochAbsorbRepair: the first commit of the operation repaired forward absorbs the marker.
	PoolEpochAbsorbRepair Name = "pool-epoch-absorb-repair"
	// PoolAckReconcile: acknowledging a fault after a lost marker rename sets the store's marker back to the one on the pool.
	PoolAckReconcile Name = "pool-ack-reconcile"
	// PoolTakeoverRule: re-registration and adoption refuse a marker of another host without the take-over flags.
	PoolTakeoverRule Name = "pool-takeover-rule"
	// PoolReregisterHoldsOps: re-registration holds every unfinished storage operation of the pool.
	PoolReregisterHoldsOps Name = "pool-reregister-holds-ops"
	// PoolReregisterReverify: re-registration holds every binding of the pool until it is verified again.
	PoolReregisterReverify Name = "pool-reregister-reverify"
	// PoolAckReverify: acknowledging an fsync fault holds every binding of the pool until a verification pass verifies it again.
	PoolAckReverify Name = "pool-ack-reverify"
	// PoolAckRequestsPass: acknowledging an fsync fault of a pool with bindings or cache entries records the verification pass it owes, in the commit that clears the fault.
	PoolAckRequestsPass Name = "pool-ack-requests-pass"
	// PoolReregisterRequestsPass: re-registering a pool with bindings or cache entries records the verification pass it owes.
	PoolReregisterRequestsPass Name = "pool-reregister-requests-pass"
	// PoolReverifyKeepsDeleting: holding a pool's bindings for reverification leaves a binding whose Delete began deleting.
	PoolReverifyKeepsDeleting Name = "pool-reverify-keeps-deleting"
	// PoolVerifyPassNotReady: a pool that owes a verification pass is not ready (RECOVERING) when checked.
	PoolVerifyPassNotReady Name = "pool-verify-pass-not-ready"
	// PoolVerifyPassKeepsRecovering: the end of storage recovery does not make ready a pool that owes a verification pass.
	PoolVerifyPassKeepsRecovering Name = "pool-verify-pass-keeps-recovering"
	// PoolVerifyPassFaultKept: a verification pass is not ended while a fault is latched on the pool.
	PoolVerifyPassFaultKept Name = "pool-verify-pass-fault-kept"
	// PoolVerifyPassSameRequest: a verification pass ends only the request it started under, never a newer one.
	PoolVerifyPassSameRequest Name = "pool-verify-pass-same-request"
	// PoolReverifyHoldRenewed: a new verification pass request renews a binding's reverify hold with its request, so a pass under an older request sees the record change.
	PoolReverifyHoldRenewed Name = "pool-reverify-hold-renewed"
	// PoolVerifyPassLatchKept: a verification pass is not ended while the pool's open root has a fault latched.
	PoolVerifyPassLatchKept Name = "pool-verify-pass-latch-kept"
	// PoolRepairKeepsVerifyPass: the forward repair's commit does not make ready a pool that owes a verification pass.
	PoolRepairKeepsVerifyPass Name = "pool-repair-keeps-verify-pass"
	// PoolAdoptUnknownOnly: adoption runs only for a pool the store has no record of.
	PoolAdoptUnknownOnly Name = "pool-adopt-unknown-only"
	// PoolAdoptPopulatedRefused: adoption refuses while the VM scope is unverified or any VM leaf is populated.
	PoolAdoptPopulatedRefused Name = "pool-adopt-populated-refused"
	// PoolAdoptLeafEvidence: adoption moves a binding only when its VM leaf is verified empty.
	PoolAdoptLeafEvidence Name = "pool-adopt-leaf-evidence"
	// PoolAdoptPin: adoption holds a write pin on every file of a binding across its move.
	PoolAdoptPin Name = "pool-adopt-pin"
	// PoolAdoptRecheck: adoption checks the VM leaf again after the pins are taken.
	PoolAdoptRecheck Name = "pool-adopt-recheck"
	// PoolPurgeIntentFirst: adoption commits its purge intent before it moves any entry.
	PoolPurgeIntentFirst Name = "pool-purge-intent-first"
	// PoolSyncRegisterSubdirs: registration fsyncs every new pool subdirectory.
	PoolSyncRegisterSubdirs Name = "pool-sync-register-subdirs"
	// PoolSyncRegisterRoot: registration fsyncs the pool root after creating the subdirectories.
	PoolSyncRegisterRoot Name = "pool-sync-register-root"
	// PoolSyncMarker: the marker file is fsynced before its rename.
	PoolSyncMarker Name = "pool-sync-marker"
	// PoolSyncMarkerRoot: the pool root is fsynced after the marker rename.
	PoolSyncMarkerRoot Name = "pool-sync-marker-root"
	// PoolSyncMarkerPrealloc: the pre-allocated next marker is fsynced.
	PoolSyncMarkerPrealloc Name = "pool-sync-marker-prealloc"
	// PoolSyncPurgeSource: adoption fsyncs the directory an entry left.
	PoolSyncPurgeSource Name = "pool-sync-purge-source"
	// PoolSyncPurgeTrash: adoption fsyncs the trash directory an entry entered.
	PoolSyncPurgeTrash Name = "pool-sync-purge-trash"
	// PoolSyncPurgeTrashMkdir: adoption fsyncs the trash after creating its directory there.
	PoolSyncPurgeTrashMkdir Name = "pool-sync-purge-trash-mkdir"
	// PoolSyncPurgeVMs: adoption fsyncs vms/ after removing an emptied VM directory.
	PoolSyncPurgeVMs Name = "pool-sync-purge-vms"
	// PoolSyncAckRoot: acknowledging a fault fsyncs the pool root before reading the marker.
	PoolSyncAckRoot Name = "pool-sync-ack-root"
	// PoolQuotaEnforced: project quotas count only when enforced (pqnoenforce does not).
	PoolQuotaEnforced Name = "pool-quota-enforced"
	// PoolAdoptResumeIdentity: an interrupted adoption resumes only on the filesystem and device it started on.
	PoolAdoptResumeIdentity Name = "pool-adopt-resume-identity"
	// PoolScopeRootPopulated: the VM scope is quiet only when its own cgroup.events (every descendant) reports populated 0.
	PoolScopeRootPopulated Name = "pool-scope-root-populated"
	// PoolEncryptedEveryPath: a pool counts as encrypted only when every path from its top device to each leaf disk passes through a LUKS mapping.
	PoolEncryptedEveryPath Name = "pool-encrypted-every-path"
	// PoolEncryptedLUKSOnly: only LUKS1 or LUKS2 dm-crypt mappings count as encryption (plain dm-crypt does not).
	PoolEncryptedLUKSOnly Name = "pool-encrypted-luks-only"
	// PoolMarkerNonBlocking: a marker is opened without blocking, so a FIFO or device in its place cannot stall the agent.
	PoolMarkerNonBlocking Name = "pool-marker-non-blocking"
	// PoolMarkerOwner: a pool's own marker must be a regular file owned by the agent's user.
	PoolMarkerOwner Name = "pool-marker-owner"
	// PoolScanTrustedOwner: the duplicate scan counts only markers owned by the agent's user or root.
	PoolScanTrustedOwner Name = "pool-scan-trusted-owner"
	// PoolScanRootNotWritable: the duplicate scan ignores a mount root that is group- or world-writable.
	PoolScanRootNotWritable Name = "pool-scan-root-not-writable"
	// PoolScanBounded: the duplicate scan is bounded in time; one that does not finish leaves the pool not ready.
	PoolScanBounded Name = "pool-scan-bounded"
	// PoolReregisterNoMarker: re-registration over a missing or invalid marker needs the no-marker flag and the confirmation that any other host is down.
	PoolReregisterNoMarker Name = "pool-reregister-no-marker"
	// PoolReregisterReplacedDevice: re-registration onto another filesystem UUID needs the replaced-device acknowledgement.
	PoolReregisterReplacedDevice Name = "pool-reregister-replaced-device"
	// PoolPathNoSymlinks: a pool path is resolved with no symbolic link in any component.
	PoolPathNoSymlinks Name = "pool-path-no-symlinks"
	// PoolMountRootAttr: the opened pool root must carry STATX_ATTR_MOUNT_ROOT.
	PoolMountRootAttr Name = "pool-mount-root-attr"
	// PoolAdminFaultCommitted: an fsync error during registration, re-registration or adoption is committed as a pool fault.
	PoolAdminFaultCommitted Name = "pool-admin-fault-committed"
	// PoolRegisterOwnMarker: a resumed registration refuses a marker it did not write.
	PoolRegisterOwnMarker Name = "pool-register-own-marker"
	// PoolAdminSocketDir: the admin socket's directory must be owned by the agent's user or root and not group- or world-writable.
	PoolAdminSocketDir Name = "pool-admin-socket-dir"
	// PoolAdminServerPeer: the pool command talks only to an admin socket served by the agent's user.
	PoolAdminServerPeer Name = "pool-admin-server-peer"
	// PoolScanTimerAfterSlot: the duplicate scan's time bound starts once it holds the scan slot; a wait for the slot is reported as a scan in flight.
	PoolScanTimerAfterSlot Name = "pool-scan-timer-after-slot"
	// PoolScanDevMatch: the duplicate scan reads a mount only when the opened directory is that mount's root on its device (not something mounted over it).
	PoolScanDevMatch Name = "pool-scan-dev-match"
	// PoolScanSeenAfterInspect: the duplicate scan counts a device as seen only once one of its mount entries was actually inspected.
	PoolScanSeenAfterInspect Name = "pool-scan-seen-after-inspect"
	// PoolRecoveryFailedKept: a pool whose storage recovery failed is kept not ready (RECOVERY_FAILED).
	PoolRecoveryFailedKept Name = "pool-recovery-failed-kept"
	// PoolRecoveryNeededSticky: a re-evaluation of a pool whose storage recovery failed (an administration command, refused or not) keeps it RECOVERY_FAILED.
	PoolRecoveryNeededSticky Name = "pool-recovery-needed-sticky"
	// StorageRecoveryFailureHoldsPool: a pool whose cache or binding recovery fails is marked RECOVERY_FAILED (not ready).
	StorageRecoveryFailureHoldsPool Name = "storage-recovery-failure-holds-pool"
	// StorageReverifySameRequest: the verification pass releases a binding only while the pool's pass request is the one read before the binding was verified.
	StorageReverifySameRequest Name = "storage-reverify-same-request"
	// StorageGrowReverifyOnly: grow recovery proceeds on a held binding only when every hold it carries is a reverify hold.
	StorageGrowReverifyOnly Name = "storage-grow-reverify-only"
	// StorageReverifyVerified: the verification pass releases a binding's reverify hold only when the binding verifies.
	StorageReverifyVerified Name = "storage-reverify-verified"
	// StorageReverifyOnlyReverify: the verification pass removes only the reverify hold; a binding with another hold stays held.
	StorageReverifyOnlyReverify Name = "storage-reverify-only-reverify"
	// StorageReverifyTombstoneKept: the verification pass never makes live a binding whose Delete began.
	StorageReverifyTombstoneKept Name = "storage-reverify-tombstone-kept"
	// StorageReverifyLock: the verification pass verifies and releases a binding under its binding lock.
	StorageReverifyLock Name = "storage-reverify-lock"
	// StorageReverifyReread: the verification pass releases a binding only when its record is still the one it verified.
	StorageReverifyReread Name = "storage-reverify-reread"
	// StorageReverifyFailureRecorded: a binding the verification pass finds unverified stays held with the reason recorded.
	StorageReverifyFailureRecorded Name = "storage-reverify-failure-recorded"
	// StorageReverifyCompletesPending: a binding the verification pass releases has its pending completion-marker rewrite completed.
	StorageReverifyCompletesPending Name = "storage-reverify-completes-pending"
	// StorageVerifyPassScrubs: a verification pass deep-scrubs the pool's cache entries before it ends.
	StorageVerifyPassScrubs Name = "storage-verify-pass-scrubs"
	// StorageVerifyPassEnds: a verification pass that succeeded ends its request, so the pool becomes ready.
	StorageVerifyPassEnds Name = "storage-verify-pass-ends"
	// StorageLiveRootReadyOnly: a live storage operation uses only a ready pool, never the recovery-mode root of a recovering or failed pool.
	StorageLiveRootReadyOnly Name = "storage-live-root-ready-only"
	// StorageRecoverReread: recovery resumes an operation only when its record, read again under the binding lock, is still open.
	StorageRecoverReread Name = "storage-recover-reread"
	// StorageRetryHelpersScoped: a runtime recovery kills only the helpers of the pool's own operations.
	StorageRetryHelpersScoped Name = "storage-retry-helpers-scoped"
	// StorageUndoNoKill: an undo never kills a VMM.
	StorageUndoNoKill Name = "storage-undo-no-kill"
	// StoragePublishVMDirOwner: a publish requires vms/<vm-uid> to be an agent-owned directory.
	StoragePublishVMDirOwner Name = "storage-publish-vm-dir-owner"
	// StorageDeleteBothPlaces: a delete holds when the binding is both published and in the trash.
	StorageDeleteBothPlaces Name = "storage-delete-both-places"
	// StorageUndoNeverBooted: an undo refuses a binding that may have booted (or whose boot history cannot be read).
	StorageUndoNeverBooted Name = "storage-undo-never-booted"
	// StorageUndoNoVMM: an undo refuses, without killing, when a VMM of the VM may run.
	StorageUndoNoVMM Name = "storage-undo-no-vmm"
	// StorageStepKindMatch: a step whose storage record is of another kind is in doubt.
	StorageStepKindMatch Name = "storage-step-kind-match"
	// StorageDoneShortcutVerified: a create re-run over its own binding is done only when the binding verifies.
	StorageDoneShortcutVerified Name = "storage-done-shortcut-verified"
	// StorageSizeOverflow: a create refuses sizes whose sums overflow.
	StorageSizeOverflow Name = "storage-size-overflow"
	// StorageSizeCap: a binding spec refuses a size above the cap.
	StorageSizeCap Name = "storage-size-cap"
	// StorageVerifyReadyPrivate: verification requires READY to be agent-only, without an extended ACL.
	StorageVerifyReadyPrivate Name = "storage-verify-ready-private"
	// StorageVerifyDirOwner: verification requires the binding directory to be owned by the agent.
	StorageVerifyDirOwner Name = "storage-verify-dir-owner"
	// StorageVerifyRole: verification refuses a binding file with no role in the store.
	StorageVerifyRole Name = "storage-verify-role"
	// StorageBootInputCheck: a boot refuses a malformed VM uid or binding id.
	StorageBootInputCheck Name = "storage-boot-input-check"
	// StorageBootLiveOnly: a boot refuses a binding that is not live.
	StorageBootLiveOnly Name = "storage-boot-live-only"
	// StorageBootReleaseConfirmed: a boot handle releases the binding lock only after ConfirmLocked succeeded.
	StorageBootReleaseConfirmed Name = "storage-boot-release-confirmed"
	// StorageRecoverReadyOp: recovery rolls forward only a READY naming the operation as its writer and creator, generation 1.
	StorageRecoverReadyOp Name = "storage-recover-ready-op"
	// StorageRecoverStagedCount: recovery rolls forward only a READY listing as many files as were staged.
	StorageRecoverStagedCount Name = "storage-recover-staged-count"
	// StorageRecoverStagedIdentity: recovery rolls forward only a READY whose files have the staged identities.
	StorageRecoverStagedIdentity Name = "storage-recover-staged-identity"
	// StorageGCHeldStagingKept: staging collection keeps the staging of an open or held create.
	StorageGCHeldStagingKept Name = "storage-gc-held-staging-kept"
	// PoolAdminSocketCleanup: the admin socket removes only leftover private bind directories of the agent's user, never following symbolic links.
	PoolAdminSocketCleanup Name = "pool-admin-socket-cleanup"
	// CacheURLNoUserinfo: an image URL with userinfo is refused before matching.
	CacheURLNoUserinfo Name = "cache-url-no-userinfo"
	// CacheURLNoFragment: an image URL with a fragment is refused before matching.
	CacheURLNoFragment Name = "cache-url-no-fragment"
	// CacheURLNoEncodedSlash: an image URL whose path has an encoded slash or backslash is refused.
	CacheURLNoEncodedSlash Name = "cache-url-no-encoded-slash"
	// CacheURLNoDotSegments: an image URL whose decoded path has a dot segment is refused.
	CacheURLNoDotSegments Name = "cache-url-no-dot-segments"
	// CacheURLHostCanonical: an image URL whose host differs from its canonical IDNA form (other than in case) is refused.
	CacheURLHostCanonical Name = "cache-url-host-canonical"
	// CacheAllowScheme: an allow-list entry matches only its own scheme.
	CacheAllowScheme Name = "cache-allow-scheme"
	// CacheAllowHost: an allow-list entry matches only its exact host.
	CacheAllowHost Name = "cache-allow-host"
	// CacheAllowPort: an allow-list entry matches only its port.
	CacheAllowPort Name = "cache-allow-port"
	// CacheAllowPathPrefix: an allow-list entry matches only paths under its prefix.
	CacheAllowPathPrefix Name = "cache-allow-path-prefix"
	// CacheAllowDefaultDeny: an image URL no allow-list entry matches is refused.
	CacheAllowDefaultDeny Name = "cache-allow-default-deny"
	// CacheIPAllowedCIDRs: an entry with address ranges admits only addresses in them.
	CacheIPAllowedCIDRs Name = "cache-ip-allowed-cidrs"
	// CacheIPRefuseSpecial: an image download never dials a loopback, link-local, unspecified or multicast address an entry does not name.
	CacheIPRefuseSpecial Name = "cache-ip-refuse-special"
	// CacheIPRefuseOwn: an image download never dials the agent's own address unless an entry names it.
	CacheIPRefuseOwn Name = "cache-ip-refuse-own"
	// CacheDialPinned: an image download dials the address it checked, never the host name again.
	CacheDialPinned Name = "cache-dial-pinned"
	// CacheRedirectLimit: an image download follows at most three redirects.
	CacheRedirectLimit Name = "cache-redirect-limit"
	// CacheRedirectRecheck: every redirect of an image download is checked against the allow-list.
	CacheRedirectRecheck Name = "cache-redirect-recheck"
	// CacheNoProxyEnv: an image download never uses a proxy from the environment.
	CacheNoProxyEnv Name = "cache-no-proxy-env"
	// CacheTotalTimeout: an image download is bounded in total time.
	CacheTotalTimeout Name = "cache-total-timeout"
	// CacheIdleTimeout: an image download that makes no progress for the idle timeout is stopped.
	CacheIdleTimeout Name = "cache-idle-timeout"
	// CacheDisableCompression: an image download never asks for, or transparently decodes, a compressed body.
	CacheDisableCompression Name = "cache-disable-compression"
	// CacheRefuseContentEncoding: an image response with a content encoding other than identity is refused.
	CacheRefuseContentEncoding Name = "cache-refuse-content-encoding"
	// CacheContentLengthCap: an image response declaring more than the size cap is refused before its body is read.
	CacheContentLengthCap Name = "cache-content-length-cap"
	// CacheSizeCap: an image body beyond the size cap is refused.
	CacheSizeCap Name = "cache-size-cap"
	// CacheDigestVerify: an image whose bytes do not have the requested digest is never published.
	CacheDigestVerify Name = "cache-digest-verify"
	// CacheFormatCheck: only raw images are published (qcow2 needs the conversion helper).
	CacheFormatCheck Name = "cache-format-check"
	// CacheWaiterReleases: a requester waiting for an image download releases its slot and binding lock while it waits.
	CacheWaiterReleases Name = "cache-waiter-releases"
	// CacheFetchLimit: image downloads per pool are bounded by the fetch limit.
	CacheFetchLimit Name = "cache-fetch-limit"
	// CacheSpacePrecheck: an image download starts only when the pool has its expected size plus headroom free.
	CacheSpacePrecheck Name = "cache-space-precheck"
	// CacheSpaceReservation: the free-space check of an image download subtracts every running download's reservation.
	CacheSpaceReservation Name = "cache-space-reservation"
	// CacheAbandon: an image download nobody waited for during the grace period is abandoned.
	CacheAbandon Name = "cache-abandon"
	// CacheAbandonOnlyUnwaited: an image download that has a waiter again is not abandoned.
	CacheAbandonOnlyUnwaited Name = "cache-abandon-only-unwaited"
	// CacheIntentFirst: a cache publish commits its intent before creating its scratch directory.
	CacheIntentFirst Name = "cache-intent-first"
	// CachePublishQuarantineStale: a cache publish meeting an unrecorded directory at its entry name moves it to the trash instead of failing.
	CachePublishQuarantineStale Name = "cache-publish-quarantine-stale"
	// CacheHitIdentity: a cache hit is served only from the recorded inode and birth time.
	CacheHitIdentity Name = "cache-hit-identity"
	// CacheHitSize: a cache hit is served only at the recorded size.
	CacheHitSize Name = "cache-hit-size"
	// CacheHitMode: a cache hit is served only from a mode 0400 file.
	CacheHitMode Name = "cache-hit-mode"
	// CacheHitNlink: a cache hit is served only from a file with one link.
	CacheHitNlink Name = "cache-hit-nlink"
	// CacheHitStamp: a cache hit is served only from a file carrying its recorded stamp.
	CacheHitStamp Name = "cache-hit-stamp"
	// CacheFsyncFaultRecorded: an fsync or I/O fault met by the cache is recorded with the pool layer.
	CacheFsyncFaultRecorded Name = "cache-fsync-fault-recorded"
	// CacheEvictIntentFirst: an eviction commits its intent and the evicting state before moving the entry.
	CacheEvictIntentFirst Name = "cache-evict-intent-first"
	// CachePinHandle: an entry with an open image is never evicted.
	CachePinHandle Name = "cache-pin-handle"
	// CachePinIntent: an entry a non-terminal storage operation names is never evicted.
	CachePinIntent Name = "cache-pin-intent"
	// CacheGCOpenOpKept: trash collection keeps an entry of a cache operation that is still open.
	CacheGCOpenOpKept Name = "cache-gc-open-op-kept"
	// CacheScrubEvicts: the deep scrub quarantines an entry whose content no longer has its digest.
	CacheScrubEvicts Name = "cache-scrub-evicts"
	// CacheRecoverVerify: recovery rolls a cache publish forward only from a file that verifies against its staged identity.
	CacheRecoverVerify Name = "cache-recover-verify"
	// CacheRecoverTmpGarbage: recovery removes download scratch that no open operation owns.
	CacheRecoverTmpGarbage Name = "cache-recover-tmp-garbage"
	// CacheRecoverUnexplained: recovery quarantines cache entries that have no record.
	CacheRecoverUnexplained Name = "cache-recover-unexplained"
	// CacheSyncTmpMkdir: durability point: fsync of cache/tmp after the download directory is created.
	CacheSyncTmpMkdir Name = "cache-sync-tmp-mkdir"
	// CacheSyncImage: durability point: fsync of the downloaded image.
	CacheSyncImage Name = "cache-sync-image"
	// CacheSyncTmpOp: durability point: fsync of the download directory after the image rename.
	CacheSyncTmpOp Name = "cache-sync-tmp-op"
	// CacheSyncSha256Publish: durability point: fsync of cache/sha256 after the publish rename.
	CacheSyncSha256Publish Name = "cache-sync-sha256-publish"
	// CacheSyncTmpPublish: durability point: fsync of cache/tmp after the publish rename.
	CacheSyncTmpPublish Name = "cache-sync-tmp-publish"
	// CacheSyncQuarantineSha256: durability point: fsync of cache/sha256 after a stale entry is quarantined.
	CacheSyncQuarantineSha256 Name = "cache-sync-quarantine-sha256"
	// CacheSyncQuarantineTrash: durability point: fsync of cache/trash after a stale entry is quarantined before a publish.
	CacheSyncQuarantineTrash Name = "cache-sync-quarantine-trash"
	// CacheSyncDiscardTmp: durability point: fsync of cache/tmp after a failed download's directory is removed.
	CacheSyncDiscardTmp Name = "cache-sync-discard-tmp"
	// CacheSyncEvictSha256: durability point: fsync of cache/sha256 after an eviction move.
	CacheSyncEvictSha256 Name = "cache-sync-evict-sha256"
	// CacheSyncEvictTrash: durability point: fsync of cache/trash after an eviction move.
	CacheSyncEvictTrash Name = "cache-sync-evict-trash"
	// CacheSyncEvictRmtree: durability point: fsync of cache/trash after an evicted entry is removed.
	CacheSyncEvictRmtree Name = "cache-sync-evict-rmtree"
	// CacheSyncGCTrash: durability point: fsync of cache/trash after trash collection removes an entry.
	CacheSyncGCTrash Name = "cache-sync-gc-trash"
	// CacheSyncRecoverTmp: durability point: fsync of cache/tmp after recovery removes scratch no operation owns.
	CacheSyncRecoverTmp Name = "cache-sync-recover-tmp"
	// CacheAllowCIDRsConsistent: allow-list entries for one host and port name the same address ranges.
	CacheAllowCIDRsConsistent Name = "cache-allow-cidrs-consistent"
	// CacheIPRefuseNonGlobal: an image download never dials a private, shared, reserved or translated address an entry does not name.
	CacheIPRefuseNonGlobal Name = "cache-ip-refuse-non-global"
	// CacheIPUnmap: an IPv4-mapped answer is checked as the IPv4 address it carries.
	CacheIPUnmap Name = "cache-ip-unmap"
	// CacheTruncatedBody: a body that ends early is a connection failure.
	CacheTruncatedBody Name = "cache-truncated-body"
	// CacheFlightPerURL: requesters share an image download only when they name the same URL.
	CacheFlightPerURL Name = "cache-flight-per-url"
	// CachePublishDetached: once its body is complete, a cache publish finishes on a context of its own and is not abandoned.
	CachePublishDetached Name = "cache-publish-detached"
	// CachePublishingCommitCleanup: a cache publish whose publishing commit fails discards its staged image at once.
	CachePublishingCommitCleanup Name = "cache-publishing-commit-cleanup"
	// CacheRenameFailureDiscards: a cache publish whose rename fails (not a fault) discards its staged image at once.
	CacheRenameFailureDiscards Name = "cache-rename-failure-discards"
	// CacheClosedRefuses: a closing cache starts no download.
	CacheClosedRefuses Name = "cache-closed-refuses"
	// CacheCloseWaits: closing the cache waits for every running download.
	CacheCloseWaits Name = "cache-close-waits"
	// CacheReservationWritten: a download's reservation counts only the bytes it has not written yet.
	CacheReservationWritten Name = "cache-reservation-written"
	// CacheHitOwner: a cache hit is served only from a file the agent owns.
	CacheHitOwner Name = "cache-hit-owner"
	// CacheAbandonFullGrace: a download is abandoned only after the whole grace period without a waiter.
	CacheAbandonFullGrace Name = "cache-abandon-full-grace"
	// CacheEvictSameEntry: eviction skips an entry replaced since it was listed.
	CacheEvictSameEntry Name = "cache-evict-same-entry"
	// CacheScrubSameEntry: the scrub quarantines only the entry it checked, not one that replaced it.
	CacheScrubSameEntry Name = "cache-scrub-same-entry"
	// CacheSyncRecoverQuarantineTmp: durability point: fsync of cache/tmp after recovery quarantines a download directory.
	CacheSyncRecoverQuarantineTmp Name = "cache-sync-recover-quarantine-tmp"
	// CacheSyncRecoverQuarantineTrash: durability point: fsync of cache/trash after recovery quarantines a download directory.
	CacheSyncRecoverQuarantineTrash Name = "cache-sync-recover-quarantine-trash"
	// CachePostStreamUnbounded: the steps after a complete download (image fsync, renames, commits) run without a deadline.
	CachePostStreamUnbounded Name = "cache-post-stream-unbounded"
	// CacheCancelSuperseded: once one download publishes an image, the other downloads of it are cancelled.
	CacheCancelSuperseded Name = "cache-cancel-superseded"
	// CacheHoldKeepsQuarantine: a held quarantine eviction keeps its quarantine marker.
	CacheHoldKeepsQuarantine Name = "cache-hold-keeps-quarantine"

	// ReadyCRC: a READY record decodes only when its CRC-32C verifies.
	ReadyCRC Name = "ready-crc"
	// ReadyCanonical: a READY record decodes only when it is byte-for-byte in canonical form.
	ReadyCanonical Name = "ready-canonical"
	// ReadyVersion: a READY record of a version other than 2 is refused.
	ReadyVersion Name = "ready-version"
	// ReadyRoles: a READY record has exactly one root disk and one seed.
	ReadyRoles Name = "ready-roles"
	// ReadyMaxData: a READY record names at most the maximum number of data disks.
	ReadyMaxData Name = "ready-max-data"
	// ReadyStampBinding: a file's stamp names the READY record's own binding.
	ReadyStampBinding Name = "ready-stamp-binding"
	// ReadyMatchPool: a READY record verifies only for the pool it names.
	ReadyMatchPool Name = "ready-match-pool"
	// ReadyMatchVM: a READY record verifies only for the VM it names.
	ReadyMatchVM Name = "ready-match-vm"
	// ReadyMatchBinding: a READY record verifies only for the binding it names.
	ReadyMatchBinding Name = "ready-match-binding"
	// ReadyGenAhead: a READY record newer than the store's record is journal_behind.
	ReadyGenAhead Name = "ready-gen-ahead"
	// ReadyGenBehind: a READY record older than the store's record is pool_behind.
	ReadyGenBehind Name = "ready-gen-behind"
	// ReadyBtimeMask: a file whose birth time the file system did not return is unverifiable, never a pass.
	ReadyBtimeMask Name = "ready-btime-mask"
	// ReadyFileSet: every file of a READY record is observed exactly once, and nothing else.
	ReadyFileSet Name = "ready-file-set"
	// ReadyFileIno: a file's inode number equals the READY record's.
	ReadyFileIno Name = "ready-file-ino"
	// ReadyFileBtime: a file's birth time equals the READY record's.
	ReadyFileBtime Name = "ready-file-btime"
	// ReadyFileStamp: a file's stamp equals the READY record's.
	ReadyFileStamp Name = "ready-file-stamp"
	// ReadySizeMin: a disk is at least the READY record's size_min.
	ReadySizeMin Name = "ready-size-min"
	// ReadySeedSize: the seed is exactly the READY record's size.
	ReadySeedSize Name = "ready-seed-size"
	// ReadySeedHash: at boot, the seed's SHA-256 equals the READY record's.
	ReadySeedHash Name = "ready-seed-hash"
	// ReadyFileOrder: a READY record lists its files root disk, data disks by name, seed (the order Encode writes).
	ReadyFileOrder Name = "ready-file-order"
	// ReadyCheckValidates: a record handed to Check is validated first, and one that breaks a field rule is unverifiable.
	ReadyCheckValidates Name = "ready-check-validates"
	// ReadyStoreMatch: when the store's file identities are supplied, the READY record must equal them.
	ReadyStoreMatch Name = "ready-store-match"
	// SeedCapUserData: the seed ISO writer refuses user-data above its cap.
	SeedCapUserData Name = "seed-cap-user-data"
	// SeedCapMetaData: the seed ISO writer refuses meta-data above its cap.
	SeedCapMetaData Name = "seed-cap-meta-data"
	// SeedCapNetworkConfig: the seed ISO writer refuses network-config above its cap.
	SeedCapNetworkConfig Name = "seed-cap-network-config"
	// Disk bindings (development builds only).
	// StorageIntentFirst: a create commits its intent record before it creates any pool entry (write-ahead).
	StorageIntentFirst Name = "storage-intent-first"
	// StoragePositiveEvidence: recovery holds a publish that neither the published nor the staged binding verifies, never declares it not performed.
	StoragePositiveEvidence Name = "storage-positive-evidence"
	// StorageFsyncLatch: an fsync or I/O fault during a binding operation holds it (the pool latched), never discards it as not performed.
	StorageFsyncLatch Name = "storage-fsync-latch"
	// StorageTombstoneRecheck: the transaction that records a create's publish reads both tombstones and aborts on either.
	StorageTombstoneRecheck Name = "storage-tombstone-recheck"
	// StorageDeleteTombstones: DeleteBinding always commits the storage tombstone with its intent.
	StorageDeleteTombstones Name = "storage-delete-tombstones"
	// StorageVMMEvidence: a fenced delete kills and requires positive no-VMM evidence before and after pinning, before the rename.
	StorageVMMEvidence Name = "storage-vmm-evidence"
	// StoragePin: a fenced delete pins every file of the binding across the rename to the trash.
	StoragePin Name = "storage-pin"
	// StorageHelperKillFirst: an operation's helpers are killed before anything they may have written is removed.
	StorageHelperKillFirst Name = "storage-helper-kill-first"
	// StorageBindingLock: every binding operation holds the binding's lock.
	StorageBindingLock Name = "storage-binding-lock"
	// StoragePublishOwnerCheck: the transaction that records a create's publish reads the owning operation and aborts unless it executes in a current enrolment.
	StoragePublishOwnerCheck Name = "storage-publish-owner-check"
	// StorageRecheckAfterWait: a create that waited for the image cache checks again, under its retaken lock, that its operation runs and its binding is not tombstoned.
	StorageRecheckAfterWait Name = "storage-recheck-after-wait"
	// StorageHoldUnknown: a held create step is inspected as unknown, never absent.
	StorageHoldUnknown Name = "storage-hold-unknown"
	// StorageGoalHoldError: a held delete step's goal is an error (unknown), never false.
	StorageGoalHoldError Name = "storage-goal-hold-error"
	// StorageSpacePrecheck: a create refuses a pool without the space the binding needs, before creating anything.
	StorageSpacePrecheck Name = "storage-space-precheck"
	// StorageSizeBelowImage: a create refuses a root size below the image's.
	StorageSizeBelowImage Name = "storage-size-below-image"
	// StorageExistenceGuard: a create holds when the binding directory exists without a record, never overwrites it.
	StorageExistenceGuard Name = "storage-existence-guard"
	// StorageFrozenNoRollForward: recovery never rolls the publish of a frozen or retired enrolment's create forward.
	StorageFrozenNoRollForward Name = "storage-frozen-no-roll-forward"
	// StorageUndoOwnBinding: an undo removes only a binding its own operation created.
	StorageUndoOwnBinding Name = "storage-undo-own-binding"
	// StorageTrashGCOpenKept: trash collection keeps the trash entry of an unfinished delete.
	StorageTrashGCOpenKept Name = "storage-trash-gc-open-kept"
	// StorageVerifyACL: verification requires the exact access ACL entry set on the binding directory and every file.
	StorageVerifyACL Name = "storage-verify-acl"
	// StorageVerifyNlink: verification requires a link count of 1 on every binding file.
	StorageVerifyNlink Name = "storage-verify-nlink"
	// StorageVerifyOwner: verification requires every binding file and directory to be owned by the agent.
	StorageVerifyOwner Name = "storage-verify-owner"
	// StorageVerifyRegular: verification requires every binding file to be a regular file.
	StorageVerifyRegular Name = "storage-verify-regular"
	// StorageBootSeedHash: a boot verifies the seed's SHA-256.
	StorageBootSeedHash Name = "storage-boot-seed-hash"
	// StorageBootUIDMatch: a boot refuses a binding whose READY names another VM uid.
	StorageBootUIDMatch Name = "storage-boot-uid-match"
	// StorageBootEvidence: a boot requires positive no-VMM evidence.
	StorageBootEvidence Name = "storage-boot-evidence"
	// StorageSyncStagingMkdir: durability point: fsync(staging/) after the staging directory is created.
	StorageSyncStagingMkdir Name = "storage-sync-staging-mkdir"
	// StorageSyncDisk: durability point: fsync of the root disk before its rename.
	StorageSyncDisk Name = "storage-sync-disk"
	// StorageSyncDataDisk: durability point: fsync of each data disk before its rename.
	StorageSyncDataDisk Name = "storage-sync-data-disk"
	// StorageSyncSeed: durability point: fsync of the seed before its rename.
	StorageSyncSeed Name = "storage-sync-seed"
	// StorageSyncStagingFiles: durability point: fsync of the staging directory after the files' renames.
	StorageSyncStagingFiles Name = "storage-sync-staging-files"
	// StorageSyncReady: durability point: fsync of READY.part before its rename.
	StorageSyncReady Name = "storage-sync-ready"
	// StorageSyncStagingReady: durability point: fsync of the staging directory after the READY rename.
	StorageSyncStagingReady Name = "storage-sync-staging-ready"
	// StorageSyncVMsMkdir: durability point: fsync(vms/) after vms/<vm-uid> is created.
	StorageSyncVMsMkdir Name = "storage-sync-vms-mkdir"
	// StorageSyncVMPublish: durability point: fsync(vms/<vm-uid>) after the publish rename.
	StorageSyncVMPublish Name = "storage-sync-vm-publish"
	// StorageSyncStagingPublish: durability point: fsync(staging/) after the publish rename.
	StorageSyncStagingPublish Name = "storage-sync-staging-publish"
	// StorageSyncDiscard: durability point: fsync(staging/) after a staging is removed.
	StorageSyncDiscard Name = "storage-sync-discard"
	// StorageSyncDeleteVM: durability point: fsync(vms/<vm-uid>) after the delete's rename to the trash.
	StorageSyncDeleteVM Name = "storage-sync-delete-vm"
	// StorageSyncDeleteTrash: durability point: fsync(trash/) after the delete's rename to the trash.
	StorageSyncDeleteTrash Name = "storage-sync-delete-trash"
	// StorageSyncDeleteStaging: durability point: fsync(staging/) after a delete removed the binding's stagings.
	StorageSyncDeleteStaging Name = "storage-sync-delete-staging"
	// StorageSyncDeleteRmtree: durability point: fsync(trash/) after a delete removed its trash entry.
	StorageSyncDeleteRmtree Name = "storage-sync-delete-rmtree"
	// StorageSyncDeleteVMs: durability point: fsync(vms/) after a delete removed an empty vms/<vm-uid>.
	StorageSyncDeleteVMs Name = "storage-sync-delete-vms"
	// StorageSyncGCTrash: durability point: fsync(trash/) after trash collection removed an entry.
	StorageSyncGCTrash Name = "storage-sync-gc-trash"
	// StorageGrowShrinkRefused: a grow refuses a target below the disk's recorded smallest size.
	StorageGrowShrinkRefused Name = "storage-grow-shrink-refused"
	// StorageGrowNoTruncateDown: a grow truncates only a file below its target, never one already at or above it.
	StorageGrowNoTruncateDown Name = "storage-grow-no-truncate-down"
	// StorageGrowBindingLive: a grow refuses a binding that is not live (deleting, held) or whose delete began.
	StorageGrowBindingLive Name = "storage-grow-binding-live"
	// StorageGrowOwnerCheck: a grow's intent is committed only while its owning operation is still runnable.
	StorageGrowOwnerCheck Name = "storage-grow-owner-check"
	// StorageGrowSizeBelowTarget: the record of an online grow holds when the disk is below the target.
	StorageGrowSizeBelowTarget Name = "storage-grow-size-below-target"
	// StorageSyncGrow: durability point: fsync of the grown disk before its completion marker is rewritten.
	StorageSyncGrow Name = "storage-sync-grow"
	// StorageSyncReadyRewritePart: durability point: fsync of READY.part before a rewrite renames it over READY.
	StorageSyncReadyRewritePart Name = "storage-sync-ready-rewrite-part"
	// StorageSyncReadyRewriteDir: durability point: fsync of the binding directory after a rewrite renamed READY.part over READY.
	StorageSyncReadyRewriteDir Name = "storage-sync-ready-rewrite-dir"
	// StorageReadyRewriteGen: a completion-marker rewrite advances the generation by one and names its operation as writer.
	StorageReadyRewriteGen Name = "storage-ready-rewrite-gen"
	// StorageReadyRewriteStalePart: a completion-marker rewrite first removes a stale READY.part.
	StorageReadyRewriteStalePart Name = "storage-ready-rewrite-stale-part"
	// StorageGrowRecoverGen: recovery of a grow holds on a completion-marker generation that is neither the record's nor the next one.
	StorageGrowRecoverGen Name = "storage-grow-recover-gen"
	// StorageGrowRecoverSize: recovery completes a grow only when the disk reached the target; otherwise the grow is not performed.
	StorageGrowRecoverSize Name = "storage-grow-recover-size"
	// StorageGrowPendingRecorded: a completion-marker rewrite that did not fit on the pool is recorded as pending in the grow's terminal commit.
	StorageGrowPendingRecorded Name = "storage-grow-pending-recorded"
	// StorageGrowPendingCompletes: the start-up verification pass completes a pending completion-marker rewrite.
	StorageGrowPendingCompletes Name = "storage-grow-pending-completes"
	// StorageGrowPendingFirst: a grow completes the binding's pending completion-marker rewrite before it starts.
	StorageGrowPendingFirst Name = "storage-grow-pending-first"
	// StorageGrowFrozenHold: recovery never performs the completion-marker rewrite of a grow of a frozen or retired enrolment.
	StorageGrowFrozenHold Name = "storage-grow-frozen-hold"
	// StorageGrowFaultNotPending: an fsync or I/O fault during a READY rewrite holds the grow and latches the pool; only a lack of space leaves the rewrite pending.
	StorageGrowFaultNotPending Name = "storage-grow-fault-not-pending"
	// StorageGrowPendingHoldDefinite: completing a pending rewrite holds the binding only on definite evidence; a binding that merely fails to verify stays pending.
	StorageGrowPendingHoldDefinite Name = "storage-grow-pending-hold-definite"
	// StorageGrowPendingSize: completing a pending rewrite holds the binding when the disk is below the size the grow recorded.
	StorageGrowPendingSize Name = "storage-grow-pending-size"
	// StorageGrowOpenResize: a grow refuses a binding with an unfinished or held resize record.
	StorageGrowOpenResize Name = "storage-grow-open-resize"
	// StorageGrowRecoverBindingState: recovery of a grow refuses a tombstoned binding and holds one that is not live.
	StorageGrowRecoverBindingState Name = "storage-grow-recover-binding-state"
	// StorageGrowGoalShrink: a grow's goal with no record is reached only at exactly the recorded smallest size, never below it.
	StorageGrowGoalShrink Name = "storage-grow-goal-shrink"
	// StorageGrowModeStrict: recovery of a grow holds a record that names neither the offline nor the online mode.
	StorageGrowModeStrict Name = "storage-grow-mode-strict"
	// StorageBootGrowOpen: a boot refuses a binding with an unfinished or held resize record.
	StorageBootGrowOpen Name = "storage-boot-grow-open"
	// StorageGrowHoldRetryable: recovery reopens a held grow whose reason is retryable (fsync fault, pool not ready, unverifiable, binding missing).
	StorageGrowHoldRetryable Name = "storage-grow-hold-retryable"
	// StorageGrowHoldHard: recovery never reopens a held grow whose reason needs an operator (generation mismatch, inconsistent store, frozen enrolment, size below target).
	StorageGrowHoldHard Name = "storage-grow-hold-hard"
	// StorageGrowMarkerSet: a grow's intent transaction marks the binding as having an open resize.
	StorageGrowMarkerSet Name = "storage-grow-marker-set"
	// StorageGrowMarkerCleared: a grow's terminal transaction (done or not performed) clears the binding's open-resize mark.
	StorageGrowMarkerCleared Name = "storage-grow-marker-cleared"
	// StorageGrowMarkerReconcile: recovery repairs a binding's open-resize mark from the resize records, which win.
	StorageGrowMarkerReconcile Name = "storage-grow-marker-reconcile"
	// StorageGrowRetryRecheck: a retry of a held grow while the agent runs (maintenance, boot, resume-grow) reads the grow's record again under the binding lock and reopens it only while it is still held for a retryable reason.
	StorageGrowRetryRecheck Name = "storage-grow-retry-recheck"
	// StorageGrowRetryHardRefused: a retry of a held grow while the agent runs, and the resume-grow command, never reopen a hard hold (only a fenced Delete resolves one).
	StorageGrowRetryHardRefused Name = "storage-grow-retry-hard-refused"
	// StorageGrowRetryNoExtend: a retry of a held grow while the agent runs never extends the disk; it only finishes a grow whose disk already reached the target.
	StorageGrowRetryNoExtend Name = "storage-grow-retry-no-extend"
	// StorageGrowRetryCurrentEnrolment: a retry of a held grow while the agent runs (maintenance, boot, resume-grow) skips a grow whose enrolment is frozen or retired, leaving it to the re-enrolment discard and a fenced Delete.
	StorageGrowRetryCurrentEnrolment Name = "storage-grow-retry-current-enrolment"
	// StorageGrowRetryCommitRecheck: every commit of a retry of a held grow while the agent runs checks, in its transaction, that the grow's record still exists, is still held and that its enrolment is still current, so that a record the discard folded away is never written back.
	StorageGrowRetryCommitRecheck Name = "storage-grow-retry-commit-recheck"
	// StorageBootRetryPoolRecheck: a boot that ran a held grow again checks the pool's readiness, and takes its root, again before it verifies the binding and hands it out.
	StorageBootRetryPoolRecheck Name = "storage-boot-retry-pool-recheck"
	// PoolAdminResumeInput: the resume-grow command is refused unless it names a well-formed VM uid and binding id, before the bindings see it or the audit records it.
	PoolAdminResumeInput Name = "pool-admin-resume-input"
	// StorageGrowMarkerRederive: the open-resize mark repair derives the mark again from the resize records under the binding's lock, in the transaction that writes it.
	StorageGrowMarkerRederive Name = "storage-grow-marker-rederive"
	// HelperPeerUID: a host helper serves only a peer with the agent's uid.
	HelperPeerUID Name = "helper-peer-uid"
	// HelperPeerUnit: a host helper serves only a peer whose systemd unit is one of the verb's expected units, read in a way tied to the connecting process.
	HelperPeerUnit Name = "helper-peer-unit"
	// HelperPeerLabel: a host helper configured with the agent's security label serves only a peer with that label.
	HelperPeerLabel Name = "helper-peer-label"
	// HelperVerbRole: a host helper refuses a verb outside its role, after the bounded decode and before any validation or action.
	HelperVerbRole Name = "helper-verb-role"
	// HelperStrictDecodeRecursive: the host helper protocol refuses an unknown field, an undefined enum value or an unset oneof at every depth, not only at the top level.
	HelperStrictDecodeRecursive Name = "helper-strict-decode-recursive"
	// HelperFDOnlySpawn: a host helper closes every file descriptor received with any request but a spawn, and refuses the request.
	HelperFDOnlySpawn Name = "helper-fd-only-spawn"
	// HelperControlLane: a host helper keeps connections for the control verbs that the data verbs cannot take.
	HelperControlLane Name = "helper-control-lane"
	// HelperRateLimit: a host helper refuses a rate-limited verb above its rate.
	HelperRateLimit Name = "helper-rate-limit"
	// HelperAuditStateChanging: a host helper logs every state-changing request and every refusal of one, never sampled or suppressed.
	HelperAuditStateChanging Name = "helper-audit-state-changing"
	// HelperCapsetSelfCheck: a host helper refuses to serve unless its capability sets, securebits and no-new-privileges state are exactly its role's.
	HelperCapsetSelfCheck Name = "helper-capset-self-check"
	// ClientServerAuth: the agent talks to a host helper only when the server end is root (and has the configured label).
	ClientServerAuth Name = "client-server-auth"
	// HelperNotDumpable: a host helper makes itself non-dumpable before it serves and refuses to serve unless it reads that back, so that no other root process without CAP_SYS_PTRACE can reach its /proc entries.
	HelperNotDumpable Name = "helper-not-dumpable"
	// HelperRateLimitStateChanging: a host helper refuses a state-changing verb above its own rate.
	HelperRateLimitStateChanging Name = "helper-rate-limit-state-changing"
	// HelperConnectionBudget: a host helper refuses a connection over its overall connection budget without serving it.
	HelperConnectionBudget Name = "helper-connection-budget"
	// HelperRateLimitStateChangingRole: a host helper caps the state-changing requests of all its verbs together, on top of each verb's own rate, so that the always-written audit records stay bounded.
	HelperRateLimitStateChangingRole Name = "helper-rate-limit-state-changing-role"
	// LabelStructuredCompare: a security label read back from an inode is compared by meaning (user, role, type, sensitivity, category set), not as a string, so the kernel's spelling of adjacent categories never fails a check.
	LabelStructuredCompare Name = "label-structured-compare"
	// LabelCategoryRange: a VM label's categories are increasing and within the configured range.
	LabelCategoryRange Name = "label-category-range"
	// HelperFSPoolFSUUID: the filesystem helper acts on a pool only when the filesystem under the pool's mount point has the configured filesystem UUID.
	HelperFSPoolFSUUID Name = "helper-fs-pool-fsuuid"
	// HelperFSPoolMarker: the filesystem helper acts on a pool only when the pool's marker is an agent-owned regular file carrying the configured pool UUID.
	HelperFSPoolMarker Name = "helper-fs-pool-marker"
	// HelperFSPathGrammar: the filesystem helper acts only on the paths its verb's grammar accepts.
	HelperFSPathGrammar Name = "helper-fs-path-grammar"
	// HelperFSTargetIdentity: the filesystem helper acts on a target only when its device, inode and birth time are the request's.
	HelperFSTargetIdentity Name = "helper-fs-target-identity"
	// HelperFSTargetType: the filesystem helper checks a target's type on a path-only descriptor before opening it, so a FIFO or device is never opened.
	HelperFSTargetType Name = "helper-fs-target-type"
	// HelperFSTargetOwner: the filesystem helper acts only on a target owned by the agent.
	HelperFSTargetOwner Name = "helper-fs-target-owner"
	// HelperFSTargetNlink: the filesystem helper acts only on a regular file with a single link.
	HelperFSTargetNlink Name = "helper-fs-target-nlink"
	// HelperFSReopenNonblock: the filesystem helper reopens a checked target non-blocking and without taking a controlling terminal.
	HelperFSReopenNonblock Name = "helper-fs-reopen-nonblock"
	// HelperFSProjectRange: the filesystem helper assigns and clears only project ids within the configured range.
	HelperFSProjectRange Name = "helper-fs-project-range"
	// HelperFSProjectOwner: the filesystem helper sets a project id only on a directory without one or with the same one, and clears only the limit of the directory's own project id.
	HelperFSProjectOwner Name = "helper-fs-project-owner"
	// HelperFSQuotaNonzero: the filesystem helper refuses a zero hard limit, which the kernel reads as unlimited.
	HelperFSQuotaNonzero Name = "helper-fs-quota-nonzero"
	// HelperFSQuotaMax: the filesystem helper refuses a hard limit above the configured per-binding maximum.
	HelperFSQuotaMax Name = "helper-fs-quota-max"
	// HelperFSQuotaOverflow: the filesystem helper converts a hard limit to 512-byte blocks rounding up and refuses one that overflows.
	HelperFSQuotaOverflow Name = "helper-fs-quota-overflow"
	// HelperFSQuotaAllLimits: the filesystem helper sets the block and inode soft and hard limits together, so an earlier user of the project id leaves no limit behind.
	HelperFSQuotaAllLimits Name = "helper-fs-quota-all-limits"
	// HelperFSLabelTypeKind: the filesystem helper gives directories the VM directory type and files the VM image type, never the other.
	HelperFSLabelTypeKind Name = "helper-fs-label-type-kind"
	// HelperFSLabelReadback: the filesystem helper reads a label back after setting it and reports a failure unless it is the requested one.
	HelperFSLabelReadback Name = "helper-fs-label-readback"
	// HelperFSSELinuxRequired: the filesystem helper relabels only on a host with SELinux enabled.
	HelperFSSELinuxRequired Name = "helper-fs-selinux-required"
	// FSHelperVerifyAfterRelabel: the agent verifies a label on its own descriptor after the filesystem helper set it.
	FSHelperVerifyAfterRelabel Name = "fshelper-verify-after-relabel"
	// HelperFSQuotaBelowUsage: the filesystem helper never lowers a project's hard limit below the project's current usage.
	HelperFSQuotaBelowUsage Name = "helper-fs-quota-below-usage"
	// HelperFSGrowSameProject: the filesystem helper changes the limit of a published binding only when the directory already carries the project id; it never assigns one there.
	HelperFSGrowSameProject Name = "helper-fs-grow-same-project"
	// HelperFSPoolFilesystemRoot: the filesystem helper acts on a pool only when the pool root is a mount root showing the root of its filesystem, not an unmounted mount point or a bind of a sub-directory.
	HelperFSPoolFilesystemRoot Name = "helper-fs-pool-filesystem-root"
	// HelperIdleExitFSOnly: only the filesystem helper exits when idle; the scope role (the anchor's lifeline) and the vmm role (the workloads' parent) never do.
	HelperIdleExitFSOnly Name = "helper-idle-exit-fs-only"
	// HelperIdleExitNoConnection: a helper exits when idle only while no connection is open, so an accepted request is always served first.
	HelperIdleExitNoConnection Name = "helper-idle-exit-no-connection"
	// HelperFSMaxLifetime: the filesystem helper exits, once no connection is open, after its maximum lifetime even when steady requests never let it go idle, so a pool mounted since its start is eventually seen.
	HelperFSMaxLifetime Name = "helper-fs-max-lifetime"
	// FSHelperPoolIdentityBackoff: after a pool identity refusal the agent asks the filesystem helper about that pool again only after a pause longer than the helper's idle exit.
	FSHelperPoolIdentityBackoff Name = "fshelper-pool-identity-backoff"
)

// The guards of per-binding project quotas and labels (development builds
// only).
const (
	// StorageRegulatedQuota: a regulated agent refuses a create on a pool where the per-binding project quota cannot be set.
	StorageRegulatedQuota Name = "storage-regulated-quota"
	// StorageQuotaBeforeFiles: a staged binding directory gets its project id and hard limit before any file is created in it.
	StorageQuotaBeforeFiles Name = "storage-quota-before-files"
	// StorageProjectReleaseAfterRemoval: a binding's project id is released only in a commit after every directory holding its files was removed.
	StorageProjectReleaseAfterRemoval Name = "storage-project-release-after-removal"
	// StorageQuotaNeverLowered: a grow only raises a binding's hard limit, never lowers it.
	StorageQuotaNeverLowered Name = "storage-quota-never-lowered"
	// StorageGrowQuotaFirst: an offline grow raises the binding's hard limit before it extends the disk.
	StorageGrowQuotaFirst Name = "storage-grow-quota-first"
	// StorageVMUIDNotAgent: a create refuses a VM unix uid equal to the agent's own uid, so a VM uid never owns a binding file.
	StorageVMUIDNotAgent Name = "storage-vm-uid-not-agent"
	// PoolRegulatedPrjquotaStart: a regulated agent keeps a registered pool not ready at start when its mount no longer enforces project quotas.
	PoolRegulatedPrjquotaStart Name = "pool-regulated-prjquota-start"
	// RunnerMountOrderGate: a helper runner refuses to spawn a workload onto a pool the VM scope is not ordered after.
	RunnerMountOrderGate Name = "runner-mount-order-gate"
	// HelperIdentifyBeforeWatcher: the agent identifies every host helper before the scope watcher's first pass.
	HelperIdentifyBeforeWatcher Name = "helper-identify-before-watcher"
	// ScopeJournalOptionsKept: a development agent opens its store with the scope records' options whatever its host helper mode, so a store holding a scope record keeps opening.
	ScopeJournalOptionsKept Name = "scope-journal-options-kept"
	// HelperFSQuotaEnforced: the filesystem helper sets a project limit only on a pool whose mount enforces project quotas.
	HelperFSQuotaEnforced Name = "helper-fs-quota-enforced"
	// StorageRegulatedGrowNeedsProject: a regulated agent refuses to grow, or boot, a binding that has no project quota.
	StorageRegulatedGrowNeedsProject Name = "storage-regulated-grow-needs-project"
	// StorageQuotaCurrentMount: a binding gets a project quota only while the pool's mount enforces project quotas now, not only at registration.
	StorageQuotaCurrentMount Name = "storage-quota-current-mount"
	// StorageOnlineGrowQuotaFirst: an online grow raises the binding's limit before the VMM grows the disk, and a failed raise after the disk grew holds.
	StorageOnlineGrowQuotaFirst Name = "storage-online-grow-quota-first"
	// StorageGrowIntendedHard: a grow records the limit it is about to set before it sets it, so a later grow never lowers it.
	StorageGrowIntendedHard Name = "storage-grow-intended-hard"
	// StorageQuotaReadback: under the regulated profile the staged directory's project id and inheritance flag are read back after the limit is set.
	StorageQuotaReadback Name = "storage-quota-readback"
	// RunnerPoolDevice: a helper workload's files must live on the device of the pool the request names.
	RunnerPoolDevice Name = "runner-pool-device"
	// ScopeMountOrderParse: a scope mount order that may have been cut, or names the pool's unit as missing, never counts as covering the pool.
	ScopeMountOrderParse Name = "scope-mount-order-parse"
	// StorageOnlineGrowPermanentHold: an online grow whose limit can never be raised holds for an operator instead of being retried forever.
	StorageOnlineGrowPermanentHold Name = "storage-online-grow-permanent-hold"
	// StorageGrowUnenforcedRefused: a grow of a binding that has a project id is refused while its pool's mount does not enforce project quotas, whatever the profile.
	StorageGrowUnenforcedRefused Name = "storage-grow-unenforced-refused"
	// HelperFSQuotaLive: the filesystem helper asks the filesystem itself whether project quotas are enforced before it sets a limit.
	HelperFSQuotaLive Name = "helper-fs-quota-live"
	// ConvertVirtualSizeCap: the image converter refuses a qcow2 image whose virtual size is above the cap.
	ConvertVirtualSizeCap Name = "convert-virtual-size-cap"
	// CacheConvertedACLCheck: a converted image is published only after the cache verified on its own descriptor that it carries no access ACL and is agent-only.
	CacheConvertedACLCheck Name = "cache-converted-acl-check"
	// CacheConvertReservesOutput: a conversion reserves the output's virtual size beyond the download's reservation before the output is created.
	CacheConvertReservesOutput Name = "cache-convert-reserves-output"
	// ConvertRefusalSoleError: a non-zero qemu-img exit refuses the image only when it is the run's only failure; a joined residue, size change or leaf failure is the host's.
	ConvertRefusalSoleError Name = "convert-refusal-sole-error"
	// CacheRollForwardRawDigest: recovery rolls a converted publish forward only when the staged file's hash matches the raw digest its publishing record holds.
	CacheRollForwardRawDigest Name = "cache-roll-forward-raw-digest"
	// CacheHashBeforeDetach: a converted image is hashed while its publish can still be cancelled (abandonment, deadline, shutdown), before the publish detaches.
	CacheHashBeforeDetach Name = "cache-hash-before-detach"
)

// The guards of the filesystem primitives' path resolution (development
// builds only): the lexical refusals shared by both resolvers and the
// component walk used when openat2 answers ENOSYS.
const (
	// FsxRelNotEmpty: an empty relative path is refused before any system call.
	FsxRelNotEmpty Name = "fsx-rel-not-empty"
	// FsxRelNotAbsolute: an absolute relative path is refused before any system call.
	FsxRelNotAbsolute Name = "fsx-rel-not-absolute"
	// FsxRelNoNUL: a path with a NUL byte is refused before any system call.
	FsxRelNoNUL Name = "fsx-rel-no-nul"
	// FsxRelNoDotDot: a path with a dot-dot component is refused before any system call.
	FsxRelNoDotDot Name = "fsx-rel-no-dot-dot"
	// FsxRelNoEmptyComponent: a path with an empty component (a double or trailing slash) is refused before any system call.
	FsxRelNoEmptyComponent Name = "fsx-rel-no-empty-component"
	// FsxWalkOnlyENOSYS: the component walk replaces openat2 only when openat2 answers ENOSYS, never for another error.
	FsxWalkOnlyENOSYS Name = "fsx-walk-only-enosys"
	// FsxWalkSymlinkRefused: the walk refuses a symbolic link at an intermediate component with ELOOP.
	FsxWalkSymlinkRefused Name = "fsx-walk-symlink-refused"
	// FsxWalkNoFollowFinal: the walk opens the final component without following a symbolic link.
	FsxWalkNoFollowFinal Name = "fsx-walk-no-follow-final"
	// FsxWalkStrictFinalSymlink: the strict-path walk refuses a symbolic link as the final component with ELOOP.
	FsxWalkStrictFinalSymlink Name = "fsx-walk-strict-final-symlink"
	// FsxWalkXdevStep: the walk refuses an intermediate component on another mount than the start directory.
	FsxWalkXdevStep Name = "fsx-walk-xdev-step"
	// FsxWalkXdevFinal: the walk refuses a final component on another mount than the start directory.
	FsxWalkXdevFinal Name = "fsx-walk-xdev-final"
	// FsxWalkXdevExisting: the walk refuses an exclusive create whose name exists as a mount point on another mount.
	FsxWalkXdevExisting Name = "fsx-walk-xdev-existing"
	// FsxWalkMountIDRequired: the walk is refused when the kernel does not report mount ids.
	FsxWalkMountIDRequired Name = "fsx-walk-mount-id-required"
	// FsxWalkCloseIntermediate: the walk closes each intermediate descriptor once the next is open.
	FsxWalkCloseIntermediate Name = "fsx-walk-close-intermediate"
	// FsxWalkCloseOnError: the walk closes its descriptors on every refusal and error.
	FsxWalkCloseOnError Name = "fsx-walk-close-on-error"
	// FsxWalkModeChecked: the walk refuses a creation mode that openat2 would refuse.
	FsxWalkModeChecked Name = "fsx-walk-mode-checked"
	// FsxWalkContained: after the walk, the directory the final component was opened in is verified to be beneath the start directory, and the open is refused when it is not.
	FsxWalkContained Name = "fsx-walk-contained"
	// FsxWalkContainedBeforeCreate: before the walk creates its final component, the directory it creates in is verified to be beneath the start directory.
	FsxWalkContainedBeforeCreate Name = "fsx-walk-contained-before-create"
	// FsxWalkUnlinkEscapedCreate: an exclusive create the walk finds to be outside the start directory afterwards is unlinked again.
	FsxWalkUnlinkEscapedCreate Name = "fsx-walk-unlink-escaped-create"
	// FsxWalkClimbBounded: the containment climb gives up, as outside, after the number of path components plus a small slack.
	FsxWalkClimbBounded Name = "fsx-walk-climb-bounded"
	// FsxWalkStrictStatxFailClosed: the strict walk refuses a final component whose type statx cannot report, instead of treating it as no symbolic link.
	FsxWalkStrictStatxFailClosed Name = "fsx-walk-strict-statx-fail-closed"
	// FsxOpenat2ResolveSupported: the exported openat2 replacement refuses to walk when the caller's resolve flags are ones the walk cannot enforce.
	FsxOpenat2ResolveSupported Name = "fsx-openat2-resolve-supported"
)

// The guards of the VM scope, its leaves and the real fence (development
// builds only).
const (
	// VMMCgroupFileAllowList: a helper writes only the allow-listed cgroup control files.
	VMMCgroupFileAllowList Name = "vmm-cgroup-write-allow-list"
	// ScopeCollectMode: the VM scope is created with CollectMode=inactive-or-failed, so that a failed scope is collected.
	ScopeCollectMode Name = "scope-collect-mode"
	// ScopeLayoutRepair: ENSURE_SCOPE verifies and repairs the whole layout of an existing scope before it considers creating one.
	ScopeLayoutRepair Name = "scope-layout-repair"
	// AnchorLifeline: a failed scope creation closes the anchor's lifeline, so that the anchor exits and no process is left behind.
	AnchorLifeline Name = "anchor-lifeline"
	// ScopeKillOnlyAnchor: the scope root's cgroup.kill is written only when the scope holds exactly the anchor.
	ScopeKillOnlyAnchor Name = "scope-kill-only-anchor"
	// ScopeMountPrecondition: the VM scope is created only while the state directory and every pool are mounted with their configured identity.
	ScopeMountPrecondition Name = "scope-mount-precondition"
	// ScopeReadback: every mandatory scope property is read back and compared by its own rule.
	ScopeReadback Name = "scope-readback"
	// ScopeRootForeignProcess: a process in the scope root that is not the anchor's is a conflict, never moved or adopted.
	ScopeRootForeignProcess Name = "scope-root-foreign-process"
	// ScopeMaxDescendants: the scope and its leaf parents carry a cgroup.max.descendants bound.
	ScopeMaxDescendants Name = "scope-max-descendants"
	// ScopeDBusMethods: the scope role's D-Bus client sends only the enumerated systemd methods.
	ScopeDBusMethods Name = "scope-dbus-methods"
	// ScopeProbeErrorName: an optional scope property is dropped only on a D-Bus error name that says systemd does not know or accept it.
	ScopeProbeErrorName Name = "scope-probe-error-name"
	// ScopeUnitExistsReread: a scope creation that loses to another creator re-reads the scope instead of failing or creating again.
	ScopeUnitExistsReread Name = "scope-unit-exists-reread"
	// VMMScopeGeneration: every vmm verb that touches the scope refuses when the live scope is not the generation the agent named.
	VMMScopeGeneration Name = "vmm-scope-generation"
	// VMMLeafKindVM: a VM leaf is created, and a VMM spawned, only on a host whose configuration enables VM leaves.
	VMMLeafKindVM Name = "vmm-leaf-kind-vm"
	// VMMLeafCountCap: the number of helper leaves is capped.
	VMMLeafCountCap Name = "vmm-leaf-count-cap"
	// VMMLeafLimits: a leaf's limits are at most the configured maxima.
	VMMLeafLimits Name = "vmm-leaf-limits"
	// VMMKillWait: a kill answers only once the leaf is unpopulated.
	VMMKillWait Name = "vmm-kill-wait"
	// VMMScanMatchRule: the VMM scan reports a process by uid range, or as root by its command name, never another uid by its command name alone.
	VMMScanMatchRule Name = "vmm-scan-match-rule"
	// ScopeJournalMinReader: the first VM scope record raises the store's minimum reader version.
	ScopeJournalMinReader Name = "scope-journal-min-reader"
	// WatcherTwoSignalMissing: the agent asks for a new scope only when the scope directory is absent and the scope role reports the unit missing.
	WatcherTwoSignalMissing Name = "watcher-two-signal-missing"
	// WatcherHoldSameScope: a slow scope read-back keeps the verified scope only while the directory is the inode the helper last confirmed, in the same boot.
	WatcherHoldSameScope Name = "watcher-hold-same-scope"
	// WatcherHoldBounded: a slow scope read-back keeps the verified scope only within the grace after the helper's last confirmation.
	WatcherHoldBounded Name = "watcher-hold-bounded"
	// FenceScopeVerified: the real fence answers only while the scope is verified.
	FenceScopeVerified Name = "fence-scope-verified"
	// FenceAgentReread: after a helper kill, the real fence re-reads the leaf itself before it reports success.
	FenceAgentReread Name = "fence-agent-reread"
	// RunnerRequiresFence: a helper runner is built only next to the real fence.
	RunnerRequiresFence Name = "runner-requires-fence"
	// ScopeMountOrderReported: a configured mount the existing scope is not ordered after is reported, not hidden.
	ScopeMountOrderReported Name = "scope-mount-order-reported"
	// MountIdentityExt4Only: the UUID-derived f_fsid proves a mount's identity only on a mount the mount table names ext4; other types sharing its magic are refused.
	MountIdentityExt4Only Name = "mount-identity-ext4-only"
	// HelperEncodeFallback: a helper answer that cannot be encoded is replaced by a fixed INTERNAL answer, and audited as such.
	HelperEncodeFallback Name = "helper-encode-fallback"
	// VMMScanEncodedSize: the VMM scan's entries are bounded by their encoded size, with the overflow flag set.
	VMMScanEncodedSize Name = "vmm-scan-encoded-size"
	// ScopeCreateBackoff: after a failed scope creation the scope role answers the failure again, without a new attempt, for a while.
	ScopeCreateBackoff Name = "scope-create-backoff"
	// ScopeMovePinned: a process moved into anchor/ during repair must still be the pinned one after the move.
	ScopeMovePinned Name = "scope-move-pinned"
	// ScopeKillNoDescendants: the scope root is killed only when it has no child cgroup.
	ScopeKillNoDescendants Name = "scope-kill-no-descendants"
	// VMMScanEscapeUnambiguous: an escaped scan string escapes its backslashes too, so an escape cannot be forged by text.
	VMMScanEscapeUnambiguous Name = "vmm-scan-escape-unambiguous"
	// MountIdentityPinned: the mount identity is read through the descriptor whose device was checked against the mount table, on a mount of a file system root.
	MountIdentityPinned Name = "mount-identity-pinned"
	// DescribeUnknownPower: a Describe of a VM whose executor state cannot be read just now reports its power state Unknown, never empty (which the manager would act on).
	DescribeUnknownPower Name = "describe-unknown-power"
	// SpawnGateVerifiedFirst: the helper opens a launcher's gate only once the launcher, held at the gate, is verified to be in its leaf (its /proc cgroup is the leaf's) and alone there.
	SpawnGateVerifiedFirst Name = "spawn-gate-verified-first"
	// SpawnRefusedKilled: a launcher refused before or after its admission is killed (through its pidfd, then its leaf) and never left running.
	SpawnRefusedKilled Name = "spawn-refused-killed"
	// ScopeMountRootPinned: the scope role's path descriptor of a mount point must be the root of the mount the table names (statx mount root and mount id), and a readable descriptor it proves the UUID through must be the same inode.
	ScopeMountRootPinned Name = "scope-mount-root-pinned"
	// HelperSpawnLeafAtomic: a helper spawn holds the leaf's lock (and the start gate KILL_HELPERS takes exclusively) from the check that its leaf is unpopulated through the admission of the launcher into it, so nothing of the launcher runs outside the leaf and no kill interleaves with the start.
	HelperSpawnLeafAtomic Name = "helper-spawn-leaf-atomic"
	// SlotACLRequired: every pool file a spawn passes carries exactly one named-user access entry, for the reserved slot uid.
	SlotACLRequired Name = "slot-acl-required"
	// HelperWaitKeepsStatus: a workload's exit status is kept after a wait returned it, until its slot is released.
	HelperWaitKeepsStatus Name = "helper-wait-keeps-status"
	// RunnerACLRemovedBeforePublish: before a helper runner returns a workload's files, it removes their access ACL, resets the mode to 0600 and verifies both, so nothing is hashed or published while the slot uid can reach it.
	RunnerACLRemovedBeforePublish Name = "runner-acl-removed-before-publish"
	// CHVMMRequired: the cloudhypervisor executor refuses every step, and its attachment, without a VMM implementation (never a fallback).
	CHVMMRequired Name = "ch-vmm-required"
	// CHSocketPathChecked: the cloudhypervisor API client dials only a clean absolute socket path that fits a unix socket address, derived from a valid VM UID.
	CHSocketPathChecked Name = "ch-socket-path-checked"
	// CHResponseBounded: a cloudhypervisor API response larger than the client's bound is refused, never decoded.
	CHResponseBounded Name = "ch-response-bounded"
	// CHLaunchRefusesLive: a launch refuses, having done nothing, while a VMM of the VM is found.
	CHLaunchRefusesLive Name = "ch-launch-refuses-live"
	// CHRelaunchKillConfirmed: a never-booted VMM is launched again only after its kill and a find that sees the leaf empty.
	CHRelaunchKillConfirmed Name = "ch-relaunch-kill-confirmed"
	// CHSerialBounded: the serial output file is trimmed to its bound (older bytes are deallocated).
	CHSerialBounded Name = "ch-serial-bounded"
	// CHUIDClaimExclusive: a VM unix uid is claimed exclusively; a uid claimed for another VM is never reused.
	CHUIDClaimExclusive Name = "ch-uid-claim-exclusive"
	// CHHeldBootUnknown: while a boot handle of the VM is kept (a lock confirmation not finished, or a failed VMM not confirmed gone), an inspection of a boot, reboot or wait-running step is unknown, never present.
	CHHeldBootUnknown Name = "ch-held-boot-unknown"
	// CHAPIPeerChecked: every cloudhypervisor API connection is refused unless its peer credentials are the expected listener's (the agent, which binds and listens on the socket itself).
	CHAPIPeerChecked Name = "ch-api-peer-checked"
	// CHFirmwareRootOwned: the cloudhypervisor executor refuses a firmware that is not a regular file owned by root and unwritable by group and others.
	CHFirmwareRootOwned Name = "ch-firmware-root-owned"
	// CHRebootConfirmsHeld: a reboot of a running VM whose boot handle is kept confirms the VMM's locks first, or fails; it never reboots an unconfirmed VMM and reports success.
	CHRebootConfirmsHeld Name = "ch-reboot-confirms-held"
	// CHPathParentsPrivate: every directory above the cloudhypervisor executor's runtime directory and firmware, as written and resolved, is owned by root or the agent and not writable by group or others.
	CHPathParentsPrivate Name = "ch-path-parents-private"
	// CHLeafUIDBound: the cloudhypervisor VMM adapter refuses a VM leaf whose answer does not bind the VM record's uid.
	CHLeafUIDBound Name = "ch-leaf-uid-bound"
	// CHSpawnPoolGated: a VMM is spawned only when its binding directory is on the pool's mount and the VM scope's spawn gate allows the pool.
	CHSpawnPoolGated Name = "ch-spawn-pool-gated"
	// CHFindPopulatedUnknown: a populated VM leaf whose VMM the scan does not list as exactly one started process (a start in flight, none, several) is unknown, never not found.
	CHFindPopulatedUnknown Name = "ch-find-populated-unknown"
	// CHFirmwareProfilePath: the cloudhypervisor executor's firmware must be the launcher profile's firmware path, the only one Landlock lets the VMM read.
	CHFirmwareProfilePath Name = "ch-firmware-profile-path"
)

// The guards of VM leaves and VMM spawns (development builds only).
const (
	// VMMVMUIDRecordStrict: the VM uid record is refused whole when a binding names an invalid leaf, a uid outside the VM range, or a uid bound twice.
	VMMVMUIDRecordStrict Name = "vmm-vm-uid-record-strict"
	// VMMVMUIDUnique: a VM uid bound to one VM, or run by a process in a VM leaf, is never bound to another VM.
	VMMVMUIDUnique Name = "vmm-vm-uid-unique"
	// VMMVMUIDPersistFirst: a VM uid is answered only once its binding is written durably; a failed write binds nothing.
	VMMVMUIDPersistFirst Name = "vmm-vm-uid-persist-first"
	// VMMVMUIDMatch: a VMM spawn runs as the uid bound to its VM leaf, and refuses a request naming another.
	VMMVMUIDMatch Name = "vmm-vm-uid-match"
	// VMMSpawnProfileKind: a VM spawn runs only a VM-uid profile, and a helper spawn only a slot-uid profile.
	VMMSpawnProfileKind Name = "vmm-spawn-profile-kind"
	// VMMVMSpawnShape: a VMM spawn carries no slot reservation and no limits of its own.
	VMMVMSpawnShape Name = "vmm-vm-spawn-shape"
	// VMMVMOneVMM: a VMM spawn is refused while the helper knows the VM's VMM to run, even when its leaf reads empty.
	VMMVMOneVMM Name = "vmm-vm-one-vmm"
	// VMMVMLeafExists: a VMM spawn never creates the VM's leaf; it must exist.
	VMMVMLeafExists Name = "vmm-vm-leaf-exists"
	// VMMVMKillSerialised: a kill or removal of a VM leaf holds the VM's lock, so it never interleaves with a VMM start.
	VMMVMKillSerialised Name = "vmm-vm-kill-serialised"
	// VMMVMReportGroups: the launcher's ready record must name the expected supplementary group and asset count.
	VMMVMReportGroups Name = "vmm-vm-report-groups"
	// VMMVMReadinessGroups: the readiness sample requires exactly the expected supplementary groups on every thread.
	VMMVMReadinessGroups Name = "vmm-vm-readiness-groups"
	// VMMVMSocketListener: a socket descriptor of a spawn must be a listening AF_UNIX stream socket.
	VMMVMSocketListener Name = "vmm-vm-socket-listener"
	// VMMVMRequesterGone: a VMM start whose requester hung up is abandoned before anything runs.
	VMMVMRequesterGone Name = "vmm-vm-requester-gone"
	// VMMVMStartInFlight: the VMM scan lists every VMM start in flight, so no agent reads a VM as without a VMM while one is being started.
	VMMVMStartInFlight Name = "vmm-vm-start-in-flight"
	// VMMVMListenerBlocking: the API listener a VMM inherits is blocking (O_NONBLOCK cleared after it was received).
	VMMVMListenerBlocking Name = "vmm-vm-listener-blocking"
	// VMMVMStartScanOrder: a VMM start drops the shared scan result before its in-flight mark ends, so no scan answers from a walk older than the process while the mark is gone.
	VMMVMStartScanOrder Name = "vmm-vm-start-scan-order"
	// VMMVMSpawnLockHeld: a VMM spawn holds the VM's lock until the VMM is recorded as running or, refused, killed, so its cleanup never reaches a later VMM.
	VMMVMSpawnLockHeld Name = "vmm-vm-spawn-lock-held"
	// VMMVMLeafNoSwap: a VM leaf's memory.swap.max is 0.
	VMMVMLeafNoSwap Name = "vmm-vm-leaf-no-swap"
	// VMMVMLeafCPUMax: a VM leaf's cpu.max is its vCPUs plus a small allowance, set before its VMM starts.
	VMMVMLeafCPUMax Name = "vmm-vm-leaf-cpu-max"
	// ScopeVMsMemoryBudget: vms/ carries the configured memory budget of every VM together as its memory.max.
	ScopeVMsMemoryBudget Name = "scope-vms-memory-budget"
	// VMMScanVMMBudgetApart: the VMMs in their leaves have a scan bound of their own; a full VMM list never stops the walk for escapes.
	VMMScanVMMBudgetApart Name = "vmm-scan-vmm-budget-apart"
	// VMMVMKVMDevice: VM verbs run only where /dev/kvm is the KVM device owned by the configured kvm group with group read and write.
	VMMVMKVMDevice Name = "vmm-vm-kvm-device"
	// VMMVMHostAccounts: VM verbs run only where no local account's uid or group's gid falls in the VM uid range and the kvm group is no service user's group.
	VMMVMHostAccounts Name = "vmm-vm-host-accounts"
	// ScopeDevicePolicy: the VM scope is created with a closed device policy allowing only /dev/kvm and the basic pseudo devices, read back exactly.
	ScopeDevicePolicy Name = "scope-device-policy"
	// VMMSpawnLandlockABI: a profile that requires Landlock is refused when the launcher reports an ABI below 3.
	VMMSpawnLandlockABI Name = "vmm-spawn-landlock-abi"
	// VMMVMNonblockLast: O_NONBLOCK is cleared on the agent's API listener only past every check of a VM SPAWN, right before the start.
	VMMVMNonblockLast Name = "vmm-vm-nonblock-last"
	// VMMVMAdoptChecked: an adopted VMM runs as its VM's bound uid and, once pinned by its pidfd, is still in its VM's leaf.
	VMMVMAdoptChecked Name = "vmm-vm-adopt-checked"
	// CHFindOverflowUnknown: the cloudhypervisor VMM's Find answers unknown whenever the VMM scan overflowed, even with one match.
	CHFindOverflowUnknown Name = "ch-find-overflow-unknown"
	// CHFindBoundUID: the cloudhypervisor VMM's Find accepts a VMM only when it runs as the uid the VM claims.
	CHFindBoundUID Name = "ch-find-bound-uid"
	// VMMVMCPUMaxEmptyLeaf: a VM leaf's cpu.max is written only while the leaf is empty, never under a running VMM.
	VMMVMCPUMaxEmptyLeaf Name = "vmm-vm-cpu-max-empty-leaf"
	// VMMScanPerVM: a SCAN_VMM about one VM answers from that VM's own processes, never crowded out by other VMs.
	VMMScanPerVM Name = "vmm-scan-per-vm"
	// CHOutputBoundInDrain: the drain of a VMM's serial output or log keeps its file to the bound itself, whatever the periodic trim does.
	CHOutputBoundInDrain Name = "ch-output-bound-in-drain"
	// CHOutputRateLimited: the drain reads a VMM's serial output or log at most at its rate, pausing (the rest waits in the pipe) when out of tokens.
	CHOutputRateLimited Name = "ch-output-rate-limited"
	// CHHeldOutputChecked: an output pipe given back by the file descriptor store is drained again only when it is a pipe's read end of a VM with a record here.
	CHHeldOutputChecked Name = "ch-held-output-checked"
	// CHOutputNonblocking: the pipe write ends the agent hands a VMM for its serial console and log are non-blocking.
	CHOutputNonblocking Name = "ch-output-nonblocking"
	// CHDrainEAGAINRetried: a read of an output pipe that answers EAGAIN is retried after a wait, never taken for the pipe's end.
	CHDrainEAGAINRetried Name = "ch-drain-eagain-retried"
	// VMMProcExitRaceSkipped: a walk of /proc skips a process whose file read answers ESRCH (it exited during the read), never failing the walk on it.
	VMMProcExitRaceSkipped Name = "vmm-proc-exit-race-skipped"
	// DirtyHeldUnlessNotPerformed: a dirty failure keeps holding its VM unless its failing step was definitely not performed (reason not_performed).
	DirtyHeldUnlessNotPerformed Name = "dirty-held-unless-not-performed"
	// BusyReleaseNeedsTombstone: a VM's busy mark is taken for released only from the tombstone of the operation it names, never without one.
	BusyReleaseNeedsTombstone Name = "busy-release-needs-tombstone"
	// CHPrepareReleasesOwnClaim: a prepare-storage step that was not performed releases only the uid claim it made itself, never one that was already there.
	CHPrepareReleasesOwnClaim Name = "ch-prepare-releases-own-claim"
)

// The guards of the clock-floor reset at the host (development builds).
const (
	// ResetPinsAtEnrolment: a fencing-mode enrolment keeps the reset issuer
	// and time source pins it took when it started, and an enrolment that
	// took no reset pin is never reset.
	ResetPinsAtEnrolment Name = "reset-pins-at-enrolment"
	// ResetAlreadyApplied: a reset record the enrolment journalled is
	// answered as applied and never applied again.
	ResetAlreadyApplied Name = "reset-already-applied"
	// ResetGenerationBump: a reset's generation floor is at least the
	// minimum generation, and its batch generation at most
	// GenerationJumpBound above it.
	ResetGenerationBump Name = "reset-generation-bump"
	// ResetReplay: a reset of a request the enrolment executed is refused.
	ResetReplay Name = "reset-replay"
	// ResetIndependentTimePin: a reset whose time sources leave no other
	// current time pin is refused.
	ResetIndependentTimePin Name = "reset-independent-time-pin"
	// ResetIndependentTimePinKey: a time pin whose key's digest is one of a
	// reset's custody source key digests is not independent of the reset,
	// whatever its name.
	ResetIndependentTimePinKey Name = "reset-independent-time-pin-key"
	// ResetEntersProbation: an applied reset puts the host in clock
	// probation naming its time sources.
	ResetEntersProbation Name = "reset-enters-probation"
	// ProbationRefusesGrants: in clock probation every grant but an
	// attestation, an activation, a time synchronisation, a quarantine and
	// a reset is refused.
	ProbationRefusesGrants Name = "probation-refuses-grants"
	// ProbationEndsOnProof: probation ends only on a time proof from a
	// current pinned source other than the reset's.
	ProbationEndsOnProof Name = "probation-ends-on-proof"
	// ProbationEndsOnProofKey: a time proof from a pin whose key's digest
	// the probation names (a source of the reset pinned under another name)
	// does not end probation.
	ProbationEndsOnProofKey Name = "probation-ends-on-proof-key"
	// ResetChallengeFresh: a RESET grant names an outstanding RESET
	// challenge of this agent, which it uses.
	ResetChallengeFresh Name = "reset-challenge-fresh"
	// ResetPreconditionFloor: a RESET grant's precondition floor is the
	// floor the host reported with its challenge.
	ResetPreconditionFloor Name = "reset-precondition-floor"
	// ResetFloorAhead: a reset is applied only to a floor ahead of the
	// wall clock by more than the corroboration bound.
	ResetFloorAhead Name = "reset-floor-ahead"
	// ResetFloorNearWall: the reset floor lies within the corroboration
	// bound below the host's wall clock, never above it.
	ResetFloorNearWall Name = "reset-floor-near-wall"
	// TimeProofAgrees: a time proof agrees with the host's wall clock and
	// its floor after the catch-up, within the bound and its radius.
	TimeProofAgrees Name = "time-proof-agrees"
	// ClockResetCreditsUptime: a reset credits the uptime earned since the
	// last tick to the catch-up budget before it moves the refill point.
	ClockResetCreditsUptime Name = "clock-reset-credits-uptime"
)

// All lists every guard, in a fixed order.
func All() []Name {
	return []Name{
		TombstoneLookup, TombstoneKept, Witness, WitnessKept, AuditTrimOnlyAudit, AuditTrimEmittedOnly, AuditReplayCeiling, AnchorBeforeAck, AnchorFsync,
		CommitAfterContinuity, VMBusy, Binding, Attempt, MintEpoch, QuarantinePersist, RefuseNoSync,
		LockFile, MarkerCheck, QuarantineRewrite, WitnessScan, CommitErrorQuarantine, KnownBeforeMismatch,
		CloseAfterIOError, UnknownEnrolmentNotDefinite, FreezeResumeRecover, FreezeResumeReenrol,
		ClockFloorNeverLower, ClockFloorReadOnlyOpen, SignerPeerCheck, SignerClientPeerCheck, SignerDigestCheck,
		SignerRateLimit, SignerVerify, HostKeyUnreadable, KernelFloor, SourceThrottle, HandshakeCap, RefusalLinger,
		DeletedOnlyFromVMTombstone, LookupBeforeEnrolment, RecoveredOpsRun, InventoryValidate, InventoryOnlyWhenAsked,
		EnrolKeyNeverReplaced, EnrolCSRKeyType, EnrolCSRURIs, EnrolRequestKey, EnrolNoReplace, EnrolSameEnrolment,
		EnrolLoaderCheck, EnrolEpochAhead, ReenrolEpochAhead, ConfirmForActive, ConfirmOnlyFrozen,
		RetiredNotHeld, DiscardChunked, DiscardResume, DiscardPrompt, DiscardOnlyRetired, FreezeRefusalReported,
		RenewMinLifetime, RenewChain, RenewProfile, RenewSameIdentity, RenewPendingKey, RenewActivateStaged,
		RenewalOnlyWhenAsked, SignerRenewalURIs, SignerActivatePin,
		EnrolStatePersistent, SignerKeyDirPersistent, BootStartMarker, BootStartMarkerExcl,
		BootStartStartedSince, StoreCapacityOnlyWhenAsked, StorageOnlyWhenAsked, StorageAnsweredWhenAsked,
		StorageReasonClosed, StorageDefaultFirst, StorageReportNonBlocking, StorageReportStaleNotReady, PoolStatusChangeSignalled,
		OperationLedgerFields,
		LedgerFieldsOnlyWhenAsked, LedgerReasonsGated, OriginOnlyFirstEnrolment, OriginNeverRewritten,
		LedgerRetentionFloor, AttestStoreMatch, AttestNotAhead, AttestHeadCompare, AttestMarkMax,
		ChallengeSingleUse, ChallengePurpose, ChallengeExpiry, MutationsAfterAttestation, NoCommitBeforeAttest,
		LedgerGate, AwaitRequest, LedgerBehindCount, LedgerBehindBytes, LedgerMarkSession, LedgerMarkStoreMatch,
		LedgerMarkNotAhead, LedgerMarkHeadCompare, ExpectKnownRefused, ReceiptOnlyAccepted,
		AttestRecordFirst, AttestRecordNeverRewritten, AttestRecordReported,
		RetireTraceScan, RetireRecordLookup, RetireWitnessCheck, RetireSession, RetireEnrolmentActive, RetireAttemptMark,
		RetireRecheckLocked, FencingFieldsNeverSigned,
		ForeignBucketsRefused, OpRunnableExecuting, OpRunnableEnrolment, BeforeDiscardHook, BeforeDiscardFrozenOnly, BeforeDiscardPreconditions,
		ExecutorChangedStorage, ExecutorChangedOpenOps, ExecutorPlanVersionOpenOps,
		StorageEpochNeverLower, StorageBindingRemovalNeedsTombstone, StorageCompactHoldKept,
		StorageCompactLiveOwnerKept, StorageCompactReferencedKept, StorageCompactReflectedOnly,
		StorageCompactOwnerTerminal, StorageCompactInternalTerminal, StorageCompactInternalReferenced,
		StorageTombstoneKept, StorageBindingsKept, StoragePoolsKept, StorageCacheKept, StorageHoldFolded,
		StorageHeldBindingCreated, StorageFoldAllHolds, StorageFoldReferencedKept, StorageFoldSkipsBadRecords,
		StoragePutOpOwnerMatch,
		FenceFloorBound, FenceFloorInit, FencingMinReader, MinGenerationCarried, MinGenerationSameInstall, FencingStateTrimmed, FencingEpochEqualsHW, ActivateJumpBound, HWDurableBeforeAck, MinGeneration,
		GenerationJumpBound, CeremonyGenerationBound, CeremonyEpochBound, CeremonyReplay, CeremonyConsumed, CeremonyHostPosition, CeremonyPositionGeneration,
		AdminPrecondition, AdminGeneration, AdminEpochFloor, AdminReplay, AdminConsumed, JumpApprovalAboveHW, JumpApprovalExact, JumpApprovalOnce,
		CeremonyPositionUnjudged, CeremonyTailAfterSeq, AdminQuarantineIdempotent, SiteRestoreMode, SiteRestoreMarksOps, SiteRestoreRetireRefused, SiteRestoreRunnerExit,
		GenerationEveryGrant, EALPosition, EALGrantKept, ActivateSession, IssuedFloor, HWAckedAtAttest, StepStartEpoch,
		StepResumeEpoch, InheritedPageBytes, InheritedScanCap, ConsumedRequest, RequestJournalBound, OperationSessionCurrent, FencingModeGrantVersion, FencingStateOnlyWhenAsked,
		ClockFloorVerifyAtFeff, ClockFloorDerate, ClockFloorTickNoRebase, ClockFloorNoWallRaise, ClockCatchUpFresh, ClockCatchUpAgree,
		ClockCatchUpBudget, ClockBudgetCap, ClockCorroborationOverdue, ClockUncorroboratedFirst, ClockCatchUpCommitted,
		TimeSyncEpochFenced, TimeSyncRefusesAttestChallenge, AttestRefusesTimeChallenge, ClockFloorStaleSaveBenign,
		ClockMigratedUncorroborated, ClockNoDowntimeCredit, ClockMergeNeverLower, ClockMergeSeqOverflow,
		PoolMarkerSeal, PoolEpochSameEpochOther, PoolEpochRenameLost, PoolEpochRepairCheck, PoolEpochJournalLost,
		PoolEpochRolledBack, PoolAdminRootOnly, PoolRequiresEnrolment, PoolRegisterEmptyRoot, PoolRootOwner,
		PoolMountRoot, PoolMountDevMatch, PoolFSType, PoolFSUUIDRequired, PoolUdevSingleMatch, PoolStableDevice,
		PoolRegulatedEncrypted, PoolRegulatedPrjquota, PoolProbeNoDefaultACL, PoolDuplicateScan, PoolStartHostMatch,
		PoolStartIdentityMatch, PoolFaultSticky, PoolFaultCommitted, PoolBumpReady, PoolMarkerReread, PoolEpochAbsorb,
		PoolEpochAbsorbRepair, PoolAckReconcile, PoolTakeoverRule, PoolReregisterHoldsOps, PoolReregisterReverify,
		PoolAdoptUnknownOnly, PoolAdoptPopulatedRefused, PoolAdoptLeafEvidence, PoolAdoptPin, PoolAdoptRecheck,
		PoolPurgeIntentFirst, PoolSyncRegisterSubdirs, PoolSyncRegisterRoot, PoolSyncMarker, PoolSyncMarkerRoot,
		PoolSyncMarkerPrealloc, PoolSyncPurgeSource, PoolSyncPurgeTrash, PoolSyncPurgeTrashMkdir, PoolSyncPurgeVMs,
		PoolSyncAckRoot,
		PoolAckReverify, PoolAckRequestsPass, PoolReregisterRequestsPass, PoolReverifyKeepsDeleting, PoolVerifyPassNotReady,
		PoolVerifyPassKeepsRecovering, PoolVerifyPassFaultKept, PoolVerifyPassSameRequest, PoolReverifyHoldRenewed, PoolVerifyPassLatchKept, PoolRepairKeepsVerifyPass,
		StorageReverifySameRequest, StorageGrowReverifyOnly,
		StorageReverifyVerified, StorageReverifyOnlyReverify, StorageReverifyTombstoneKept, StorageReverifyLock, StorageReverifyReread,
		StorageReverifyFailureRecorded, StorageReverifyCompletesPending, StorageVerifyPassScrubs, StorageVerifyPassEnds,
		PoolQuotaEnforced,
		PoolAdoptResumeIdentity,
		PoolScopeRootPopulated,
		PoolEncryptedEveryPath,
		PoolEncryptedLUKSOnly,
		PoolMarkerNonBlocking,
		PoolMarkerOwner,
		PoolScanTrustedOwner,
		PoolScanRootNotWritable,
		PoolScanBounded,
		PoolReregisterNoMarker,
		PoolReregisterReplacedDevice,
		PoolPathNoSymlinks,
		PoolMountRootAttr,
		PoolAdminFaultCommitted,
		PoolRegisterOwnMarker,
		PoolAdminSocketDir,
		PoolAdminServerPeer,
		PoolScanTimerAfterSlot,
		PoolScanDevMatch,
		PoolScanSeenAfterInspect,
		PoolAdminSocketCleanup,
		PoolRecoveryFailedKept,
		PoolRecoveryNeededSticky,
		StorageRecoveryFailureHoldsPool, StorageLiveRootReadyOnly, StorageRecoverReread, StorageRetryHelpersScoped, StorageUndoNoKill,
		StoragePublishVMDirOwner, StorageDeleteBothPlaces, StorageUndoNeverBooted, StorageUndoNoVMM, StorageStepKindMatch, StorageDoneShortcutVerified, StorageSizeOverflow, StorageSizeCap, StorageVerifyReadyPrivate, StorageVerifyDirOwner, StorageVerifyRole, StorageBootInputCheck, StorageBootLiveOnly, StorageBootReleaseConfirmed, StorageRecoverReadyOp, StorageRecoverStagedCount, StorageRecoverStagedIdentity, StorageGCHeldStagingKept,
		CacheURLNoUserinfo,
		CacheURLNoFragment,
		CacheURLNoEncodedSlash,
		CacheURLNoDotSegments,
		CacheURLHostCanonical,
		CacheAllowScheme,
		CacheAllowHost,
		CacheAllowPort,
		CacheAllowPathPrefix,
		CacheAllowDefaultDeny,
		CacheIPAllowedCIDRs,
		CacheIPRefuseSpecial,
		CacheIPRefuseOwn,
		CacheDialPinned,
		CacheRedirectLimit,
		CacheRedirectRecheck,
		CacheNoProxyEnv,
		CacheTotalTimeout,
		CacheIdleTimeout,
		CacheDisableCompression,
		CacheRefuseContentEncoding,
		CacheContentLengthCap,
		CacheSizeCap,
		CacheDigestVerify,
		CacheFormatCheck,
		CacheWaiterReleases,
		CacheFetchLimit,
		CacheSpacePrecheck,
		CacheSpaceReservation,
		CacheAbandon,
		CacheAbandonOnlyUnwaited,
		CacheIntentFirst,
		CachePublishQuarantineStale,
		CacheHitIdentity,
		CacheHitSize,
		CacheHitMode,
		CacheHitNlink,
		CacheHitStamp,
		CacheFsyncFaultRecorded,
		CacheEvictIntentFirst,
		CachePinHandle,
		CachePinIntent,
		CacheGCOpenOpKept,
		CacheScrubEvicts,
		CacheRecoverVerify,
		CacheRecoverTmpGarbage,
		CacheRecoverUnexplained,
		CacheSyncTmpMkdir,
		CacheSyncImage,
		CacheSyncTmpOp,
		CacheSyncSha256Publish,
		CacheSyncTmpPublish,
		CacheSyncQuarantineSha256,
		CacheSyncQuarantineTrash,
		CacheSyncDiscardTmp,
		CacheSyncEvictSha256,
		CacheSyncEvictTrash,
		CacheSyncEvictRmtree,
		CacheSyncGCTrash,
		CacheSyncRecoverTmp,
		CacheAllowCIDRsConsistent,
		CacheIPRefuseNonGlobal,
		CacheIPUnmap,
		CacheTruncatedBody,
		CacheFlightPerURL,
		CachePublishDetached,
		CachePublishingCommitCleanup,
		CacheRenameFailureDiscards,
		CacheClosedRefuses,
		CacheCloseWaits,
		CacheReservationWritten,
		CacheHitOwner,
		CacheAbandonFullGrace,
		CacheEvictSameEntry,
		CacheScrubSameEntry,
		CacheSyncRecoverQuarantineTmp,
		CacheSyncRecoverQuarantineTrash,
		CachePostStreamUnbounded,
		CacheCancelSuperseded,
		CacheHoldKeepsQuarantine,
		ReadyCRC, ReadyCanonical, ReadyVersion, ReadyRoles, ReadyMaxData, ReadyStampBinding, ReadyMatchPool,
		ReadyMatchVM, ReadyMatchBinding, ReadyGenAhead, ReadyGenBehind, ReadyBtimeMask, ReadyFileSet,
		ReadyFileIno, ReadyFileBtime, ReadyFileStamp, ReadySizeMin, ReadySeedSize, ReadySeedHash,
		SeedCapUserData, SeedCapMetaData, SeedCapNetworkConfig,
		ReadyFileOrder, ReadyCheckValidates, ReadyStoreMatch,
		StorageIntentFirst, StoragePositiveEvidence, StorageFsyncLatch, StorageTombstoneRecheck, StorageDeleteTombstones, StorageVMMEvidence, StoragePin, StorageHelperKillFirst, StorageBindingLock, StoragePublishOwnerCheck, StorageRecheckAfterWait, StorageHoldUnknown, StorageGoalHoldError, StorageSpacePrecheck, StorageSizeBelowImage, StorageExistenceGuard, StorageFrozenNoRollForward, StorageUndoOwnBinding, StorageTrashGCOpenKept, StorageVerifyACL, StorageVerifyNlink, StorageVerifyOwner, StorageVerifyRegular, StorageBootSeedHash, StorageBootUIDMatch, StorageBootEvidence, StorageSyncStagingMkdir, StorageSyncDisk, StorageSyncDataDisk, StorageSyncSeed, StorageSyncStagingFiles, StorageSyncReady, StorageSyncStagingReady, StorageSyncVMsMkdir, StorageSyncVMPublish, StorageSyncStagingPublish, StorageSyncDiscard, StorageSyncDeleteVM, StorageSyncDeleteTrash, StorageSyncDeleteStaging, StorageSyncDeleteRmtree, StorageSyncDeleteVMs, StorageSyncGCTrash,
		StorageGrowShrinkRefused, StorageGrowNoTruncateDown, StorageGrowBindingLive, StorageGrowOwnerCheck, StorageGrowSizeBelowTarget, StorageSyncGrow, StorageSyncReadyRewritePart, StorageSyncReadyRewriteDir, StorageReadyRewriteGen, StorageReadyRewriteStalePart, StorageGrowRecoverGen, StorageGrowRecoverSize, StorageGrowPendingRecorded, StorageGrowPendingCompletes, StorageGrowPendingFirst, StorageGrowFrozenHold,
		StorageGrowFaultNotPending, StorageGrowPendingHoldDefinite, StorageGrowPendingSize, StorageGrowOpenResize, StorageGrowRecoverBindingState, StorageGrowGoalShrink, StorageGrowModeStrict, StorageBootGrowOpen,
		StorageGrowHoldRetryable, StorageGrowHoldHard, StorageGrowMarkerSet, StorageGrowMarkerCleared, StorageGrowMarkerReconcile,
		StorageGrowRetryRecheck, StorageGrowRetryHardRefused, StorageGrowRetryNoExtend, StorageGrowMarkerRederive, PoolAdminResumeInput,
		StorageGrowRetryCurrentEnrolment, StorageGrowRetryCommitRecheck, StorageBootRetryPoolRecheck,
		HelperPeerUID, HelperPeerUnit, HelperPeerLabel, HelperVerbRole, HelperStrictDecodeRecursive, HelperFDOnlySpawn,
		HelperControlLane, HelperRateLimit, HelperAuditStateChanging, HelperCapsetSelfCheck, ClientServerAuth,
		HelperNotDumpable, HelperRateLimitStateChanging, HelperConnectionBudget,
		HelperRateLimitStateChangingRole, LabelStructuredCompare, LabelCategoryRange, HelperFSPoolFSUUID, HelperFSPoolMarker,
		HelperFSPathGrammar, HelperFSTargetIdentity, HelperFSTargetType, HelperFSTargetOwner, HelperFSTargetNlink,
		HelperFSReopenNonblock, HelperFSProjectRange, HelperFSProjectOwner, HelperFSQuotaNonzero, HelperFSQuotaMax,
		HelperFSQuotaOverflow, HelperFSQuotaAllLimits, HelperFSLabelTypeKind, HelperFSLabelReadback, HelperFSSELinuxRequired,
		FSHelperVerifyAfterRelabel, HelperFSQuotaBelowUsage, HelperFSGrowSameProject, HelperFSPoolFilesystemRoot,
		HelperIdleExitFSOnly, HelperIdleExitNoConnection,
		VMMCgroupFileAllowList, ScopeCollectMode, ScopeLayoutRepair, AnchorLifeline, ScopeKillOnlyAnchor, ScopeMountPrecondition,
		ScopeReadback, ScopeRootForeignProcess, ScopeMaxDescendants, ScopeDBusMethods, ScopeProbeErrorName, ScopeUnitExistsReread,
		VMMScopeGeneration, VMMLeafKindVM, VMMLeafCountCap, VMMLeafLimits, VMMKillWait, VMMScanMatchRule, ScopeJournalMinReader,
		WatcherTwoSignalMissing, WatcherHoldSameScope, WatcherHoldBounded, FenceScopeVerified, FenceAgentReread, RunnerRequiresFence, ScopeMountOrderReported, MountIdentityExt4Only,
		HelperEncodeFallback, VMMScanEncodedSize, ScopeCreateBackoff, ScopeMovePinned, ScopeKillNoDescendants,
		VMMScanEscapeUnambiguous, MountIdentityPinned, DescribeUnknownPower, SpawnGateVerifiedFirst, SpawnRefusedKilled, ScopeMountRootPinned, HelperSpawnLeafAtomic, SlotACLRequired, HelperWaitKeepsStatus,
		RunnerACLRemovedBeforePublish,
		VMMVMUIDRecordStrict, VMMVMUIDUnique, VMMVMUIDPersistFirst, VMMVMUIDMatch, VMMSpawnProfileKind, VMMVMSpawnShape,
		VMMVMOneVMM, VMMVMLeafExists, VMMVMKillSerialised, VMMVMReportGroups, VMMVMReadinessGroups, VMMVMSocketListener,
		VMMVMRequesterGone, VMMVMStartInFlight, VMMVMListenerBlocking,
		VMMVMStartScanOrder, VMMVMSpawnLockHeld, VMMVMLeafNoSwap, VMMVMLeafCPUMax, ScopeVMsMemoryBudget,
		VMMScanVMMBudgetApart, VMMVMKVMDevice, VMMVMHostAccounts, ScopeDevicePolicy, VMMSpawnLandlockABI, VMMVMNonblockLast, VMMVMAdoptChecked, CHFindOverflowUnknown, CHFindBoundUID, VMMVMCPUMaxEmptyLeaf, VMMScanPerVM, CHOutputBoundInDrain, CHOutputRateLimited, CHHeldOutputChecked, CHOutputNonblocking, CHDrainEAGAINRetried, VMMProcExitRaceSkipped,
		DirtyHeldUnlessNotPerformed, BusyReleaseNeedsTombstone, CHPrepareReleasesOwnClaim,
		CHVMMRequired, CHSocketPathChecked, CHResponseBounded, CHLaunchRefusesLive, CHRelaunchKillConfirmed, CHSerialBounded,
		CHUIDClaimExclusive, CHHeldBootUnknown, CHAPIPeerChecked, CHFirmwareRootOwned, CHRebootConfirmsHeld, CHPathParentsPrivate,
		CHLeafUIDBound, CHSpawnPoolGated, CHFindPopulatedUnknown, CHFirmwareProfilePath,
		HelperFSMaxLifetime, FSHelperPoolIdentityBackoff,
		StorageRegulatedQuota, StorageQuotaBeforeFiles, StorageProjectReleaseAfterRemoval, StorageQuotaNeverLowered,
		StorageGrowQuotaFirst, StorageVMUIDNotAgent, PoolRegulatedPrjquotaStart, RunnerMountOrderGate,
		HelperIdentifyBeforeWatcher, ScopeJournalOptionsKept,
		HelperFSQuotaEnforced, StorageRegulatedGrowNeedsProject, StorageQuotaCurrentMount, StorageOnlineGrowQuotaFirst,
		StorageGrowIntendedHard, StorageQuotaReadback, RunnerPoolDevice, ScopeMountOrderParse,
		StorageOnlineGrowPermanentHold, StorageGrowUnenforcedRefused, HelperFSQuotaLive,
		ConvertVirtualSizeCap, CacheConvertedACLCheck, CacheConvertReservesOutput,
		ConvertRefusalSoleError, CacheRollForwardRawDigest, CacheHashBeforeDetach,
		FsxRelNotEmpty, FsxRelNotAbsolute, FsxRelNoNUL, FsxRelNoDotDot, FsxRelNoEmptyComponent,
		FsxWalkOnlyENOSYS, FsxWalkSymlinkRefused, FsxWalkNoFollowFinal, FsxWalkStrictFinalSymlink,
		FsxWalkXdevStep, FsxWalkXdevFinal, FsxWalkXdevExisting, FsxWalkMountIDRequired,
		FsxWalkCloseIntermediate, FsxWalkCloseOnError, FsxWalkModeChecked, FsxOpenat2ResolveSupported,
		FsxWalkContained, FsxWalkContainedBeforeCreate, FsxWalkUnlinkEscapedCreate, FsxWalkClimbBounded,
		FsxWalkStrictStatxFailClosed,
		OwnerRecordedOnCreate, OwnerListProviderFilter, OwnerListNameFilter, OwnerListUnreadableReported, OwnerListBounded,
		OwnerListEnrolmentProvider, OwnerListRefusesQuarantined, OwnerListRequiresReady, OwnerListStateBeforeRead,
		OwnerListStateAfterRead,
		ResetPinsAtEnrolment, ResetAlreadyApplied, ResetGenerationBump, ResetReplay, ResetIndependentTimePin,
		ResetEntersProbation, ProbationRefusesGrants, ProbationEndsOnProof, ResetChallengeFresh, ResetPreconditionFloor,
		ResetFloorAhead, ResetFloorNearWall, TimeProofAgrees, ClockResetCreditsUptime, ResetIndependentTimePinKey,
		ProbationEndsOnProofKey,
	}
}
