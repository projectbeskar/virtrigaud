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

package contracts

import (
	"context"

	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// LedgerPosition is a position of a host's operation store as the host
// ledger records it.
type LedgerPosition struct {
	// StoreID is the 16-byte store identifier.
	StoreID []byte
	// Seq is the chain sequence number, at least 1.
	Seq uint64
	// Head is the 32-byte chain head at Seq.
	Head []byte
}

// ChallengeQuery asks a host's agent for an attestation challenge.
type ChallengeQuery struct {
	// HostID is the host.
	HostID string
	// Purpose is ATTEST (the agent awaits its first attestation) or
	// REATTEST (it is attested in a session the manager does not hold).
	Purpose providerv1.ChallengePurpose
	// FencingVersion, when not 0, asks a host in fencing mode for its
	// signed fencing state in the challenge answer (development builds).
	FencingVersion uint32
}

// AttestOrder is what an attestation grant names. The caller builds it
// only from the host ledger record its own successful write returned.
type AttestOrder struct {
	// HostID, ProviderUID and EnrolmentID name the host and its active
	// enrolment.
	HostID      string
	ProviderUID string
	EnrolmentID []byte
	// Epoch is the epoch the grant is issued under.
	Epoch OperationEpoch
	// ChallengeNonce is the nonce of the host's signed challenge.
	ChallengeNonce []byte
	// Ledger is the ledger position the host attests against.
	Ledger LedgerPosition
	// Checkpoint is the ledger checkpoint (nil: none).
	Checkpoint *LedgerPosition
	// Fencing, when set, makes the grant a grant version 3 attestation
	// (host-scoped fencing, development builds) carrying the authority
	// half; nil keeps grant version 2.
	Fencing *AttestFencingOrder
}

// AttestFencingOrder is the authority half of a grant version 3
// attestation.
type AttestFencingOrder struct {
	// EALSeq is the sequence number of the external authority log head the
	// manager verified while preparing the grant.
	EALSeq uint64
	// IssuedFloor is the Provider's floor record counter.
	IssuedFloor uint64
	// HWAcked is the activated epoch the host ledger acknowledges for the
	// grant's enrolment.
	HWAcked OperationEpoch
	// CeremonyRecord, when set, is the exact stored SignedBlob of the
	// authority log record of a restore ceremony that lets the host accept
	// the grant's generation or epoch jump: the grant names it and the
	// request carries it.
	CeremonyRecord []byte
}

// ActivateOrder is what an activation grant names (host-scoped fencing,
// development builds): the host's active enrolment, the manager term's
// epoch for the Provider, the authority log position and the host's current
// attestation session; AfterOpID asks for the page of inherited operations
// after that op_id (not covered by the grant).
type ActivateOrder struct {
	// HostID, ProviderUID and EnrolmentID name the host and its active
	// enrolment.
	HostID      string
	ProviderUID string
	EnrolmentID []byte
	// Epoch is the term's epoch the host is asked to activate.
	Epoch OperationEpoch
	// EALSeq is the sequence number of the external authority log head the
	// manager verified while preparing the grant.
	EALSeq uint64
	// AttestationID is the host's current attestation session.
	AttestationID []byte
	// AfterOpID is the cursor of the inherited operations page (empty for
	// the first page).
	AfterOpID []byte
}

// HostActivator is an optional capability of a Provider client: the
// activation call of host-scoped fencing (development builds). A release
// build, or a client with no signer, refuses and sends nothing.
type HostActivator interface {
	// Activate delivers an activation grant minted over exactly what o
	// names.
	Activate(ctx context.Context, o ActivateOrder) (AuthorityRead, error)
}

// TimeSyncOrder is what a time synchronisation grant names.
type TimeSyncOrder struct {
	// HostID, ProviderUID and EnrolmentID name the host and its active
	// enrolment.
	HostID      string
	ProviderUID string
	EnrolmentID []byte
	// Epoch is the term's epoch, which the host has activated.
	Epoch OperationEpoch
	// ChallengeNonce is the nonce of the host's time challenge, from its
	// verified challenge answer.
	ChallengeNonce []byte
	// TimeProofs are time proofs for the challenge by authenticated time
	// sources, for a host in clock probation (at most 4); sent beside the
	// grant, not covered by it.
	TimeProofs []*providerv1.TimeProof
}

// HostTimeSyncer is an optional capability of a Provider client: the time
// synchronisation call of host-scoped fencing (development builds), which
// corroborates a host's clock floor against the manager's clock. A release
// build, or a client with no signer, refuses and sends nothing.
type HostTimeSyncer interface {
	// TimeSync delivers a time synchronisation grant minted over exactly
	// what o names, issued at the manager's clock now.
	TimeSync(ctx context.Context, o TimeSyncOrder) (AuthorityRead, error)
}

// LedgerMarkOrder is what a ledger mark grant names. The caller builds it
// only from the host ledger record its own successful write returned.
type LedgerMarkOrder struct {
	// HostID, ProviderUID and EnrolmentID name the host and its active
	// enrolment.
	HostID      string
	ProviderUID string
	EnrolmentID []byte
	// Epoch is the epoch the grant is issued under.
	Epoch OperationEpoch
	// AttestationID is the session the mark is for.
	AttestationID []byte
	// Ledger is the position the host's mark is raised to.
	Ledger LedgerPosition
	// GrantVersion is the grant version (0: grant version 2; 3 for a host
	// in fencing mode, development builds).
	GrantVersion uint32
}

// RetireOrder is what a retire-if-unknown grant names: the identity of the
// operation, from the attempt's authenticated intent, and the attestation
// session of the host's signed answer that it holds no record of it. The
// caller builds it only once every retirement precondition held.
type RetireOrder struct {
	// Identity is the operation's identity (Provider, host, enrolment,
	// epoch, VM, binding, op_id, attempt and mint epoch).
	Identity OperationAttemptIdentity
	// Kind is the operation's kind.
	Kind providerv1.OperationKind
	// IntentDigest is the salted intent digest of the operation's exact
	// request bytes (32 bytes).
	IntentDigest []byte
	// AttestationID is the session the retirement is for.
	AttestationID []byte
	// GrantVersion is the grant version (0: grant version 2; 3 for a host
	// in fencing mode, development builds).
	GrantVersion uint32
}

// AuthorityRead is the result of one host authority call: the signed read
// (nonce and relayed answer) and, for a call that carried a grant, the
// grant's digest the answer must name.
type AuthorityRead struct {
	SignedRead
	// GrantDigest is the digest of the grant sent (nil for a challenge).
	GrantDigest []byte
}

// HostAuthorityCaller is an optional capability of a Provider client: the
// host authority service of the host ledger protocol (development builds).
// Each call draws a fresh nonce; an attestation, ledger mark or
// retire-if-unknown grant is minted by the client's signer over exactly
// what the order names. A
// release build, or a client with no signer, refuses and sends nothing.
type HostAuthorityCaller interface {
	// Challenge asks the host for an attestation challenge.
	Challenge(ctx context.Context, q ChallengeQuery) (AuthorityRead, error)
	// Attest delivers an attestation grant.
	Attest(ctx context.Context, o AttestOrder) (AuthorityRead, error)
	// LedgerMark delivers a ledger mark grant.
	LedgerMark(ctx context.Context, o LedgerMarkOrder) (AuthorityRead, error)
	// RetireIfUnknown delivers a retire-if-unknown grant.
	RetireIfUnknown(ctx context.Context, o RetireOrder) (AuthorityRead, error)
}

// Administrative actions an AdminOrder names (grant version 3, host-scoped
// fencing, development builds).
const (
	// AdminActionQuarantine quarantines the host's operation store named by
	// AdminOrder.StoreID.
	AdminActionQuarantine = "quarantine"
	// AdminActionJumpApproval lets the host activate once at the order's
	// epoch beyond its activation jump bound; the order carries the host
	// action record that authorises it.
	AdminActionJumpApproval = "jump_approval"
)

// AdminOrder is what an administrative grant names (host-scoped fencing,
// development builds): one host's part of an approved recovery request.
type AdminOrder struct {
	// HostID, ProviderUID and EnrolmentID name the host and its active
	// enrolment; TargetNamespace is the Provider's namespace.
	HostID          string
	ProviderUID     string
	TargetNamespace string
	EnrolmentID     []byte
	// Epoch is the manager term's epoch for the Provider. For a jump
	// approval it is the epoch the host may activate at, whose counter is
	// the record's target counter.
	Epoch OperationEpoch
	// EALSeq is the sequence number of the external authority log head the
	// manager verified while preparing the grant (the host action record's
	// own sequence number once it is written).
	EALSeq uint64
	// Action is AdminActionQuarantine or AdminActionJumpApproval.
	Action string
	// RequestUID and SpecDigest name the approved recovery request (the
	// digest as 32 bytes).
	RequestUID string
	SpecDigest []byte
	// StoreID is the host's operation store the action requires (the
	// grant's precondition).
	StoreID []byte
	// AuthorityRecord, when set, is the exact stored SignedBlob of the host
	// action record that authorises the action (a jump approval): the
	// grant names its body's digest and the request carries it.
	AuthorityRecord []byte
}

// HostAdministrator is an optional capability of a Provider client: the
// administrative call of host-scoped fencing (development builds). A
// release build, or a client with no signer, refuses and sends nothing.
type HostAdministrator interface {
	// Admin delivers an administrative grant minted over exactly what o
	// names, with a fresh single-use nonce.
	Admin(ctx context.Context, o AdminOrder) (AuthorityRead, error)
}

// ResetClockOrder is a RESET grant to relay (host-scoped fencing,
// development builds): minted by the reset custody, not by the client's
// signer, with the stored reset record it names.
type ResetClockOrder struct {
	// HostID is the host.
	HostID string
	// Grant is the RESET grant.
	Grant *providerv1.OperationGrant
	// Record is the exact stored SignedBlob of the reset record.
	Record []byte
}

// HostResetter is an optional capability of a Provider client: it relays a
// RESET grant by HostAuthority Admin (development builds). A release build
// refuses and sends nothing.
type HostResetter interface {
	// ResetClock delivers o's grant with its reset record.
	ResetClock(ctx context.Context, o ResetClockOrder) (AuthorityRead, error)
}
