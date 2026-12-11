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

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// FencingRecoveryAction is what a recovery request asks for.
// +kubebuilder:validation:Enum=authority_restore;clock_floor_reset;wkey_rotate;site_restore;fence;quarantine;reenrol;jump_approval
type FencingRecoveryAction string

// Recovery actions.
const (
	// ActionAuthorityRestore restores the fencing authority after an etcd
	// restore or a jammed authority log: a new authority generation and a
	// new incarnation of each covered Provider's authority log.
	ActionAuthorityRestore FencingRecoveryAction = "authority_restore"
	// ActionClockFloorReset resets one host's clock floor.
	ActionClockFloorReset FencingRecoveryAction = "clock_floor_reset"
	// ActionWKeyRotate rotates a suspected authority issuer key.
	ActionWKeyRotate FencingRecoveryAction = "wkey_rotate"
	// ActionSiteRestore restores the authority after the hosts' stores
	// were restored together with etcd.
	ActionSiteRestore FencingRecoveryAction = "site_restore"
	// ActionFence forces a new leadership epoch and re-activates the named
	// hosts.
	ActionFence FencingRecoveryAction = "fence"
	// ActionQuarantine quarantines the named hosts.
	ActionQuarantine FencingRecoveryAction = "quarantine"
	// ActionReenrol re-enrols the named hosts.
	ActionReenrol FencingRecoveryAction = "reenrol"
	// ActionJumpApproval authorises one activation of a host beyond its
	// agent's jump bound.
	ActionJumpApproval FencingRecoveryAction = "jump_approval"
)

// GenerationBumping reports whether a advances the installation's authority
// generation (and so needs the larger approval count and may cover several
// Providers).
func (a FencingRecoveryAction) GenerationBumping() bool {
	switch a {
	case ActionAuthorityRestore, ActionClockFloorReset, ActionWKeyRotate, ActionSiteRestore:
		return true
	}
	return false
}

// RecoveryIdentity is a Kubernetes user as the API server authenticated
// them. On create it must equal the creating user exactly (an admission
// policy refuses anything else), and the spec is immutable, so nobody can
// file a request or an approval in someone else's name.
type RecoveryIdentity struct {
	// Username is the user's name.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=512
	Username string `json:"username"`

	// UID is the user's uid, when the authenticator sets one.
	// +kubebuilder:validation:MaxLength=256
	// +optional
	UID string `json:"uid,omitempty"`

	// Groups are the user's groups, every one the API server reports
	// (including system:authenticated).
	// +listType=set
	// +kubebuilder:validation:MaxItems=256
	// +kubebuilder:validation:items:MaxLength=512
	// +optional
	Groups []string `json:"groups,omitempty"`

	// Extra is the user's extra authentication information, exactly as the
	// API server reports it (values in the same order).
	// +kubebuilder:validation:MaxProperties=32
	// +optional
	Extra map[string]RecoveryExtraValue `json:"extra,omitempty"`
}

// RecoveryExtraValue is the list of values of one extra authentication key.
// +kubebuilder:validation:MaxItems=64
// +kubebuilder:validation:items:MaxLength=1024
type RecoveryExtraValue []string

// RecoveryProviderRef names the target Provider, in the request's namespace.
type RecoveryProviderRef struct {
	// Name is the Provider's name.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`
}

// RecoveryAdditionalProvider names another Provider an installation-wide
// request covers.
type RecoveryAdditionalProvider struct {
	// Namespace is the Provider's namespace.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	Namespace string `json:"namespace"`
	// Name is the Provider's name.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`
	// UID must equal the Provider's metadata.uid.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	UID string `json:"uid"`
}

// RecoveryLogPosition is a position in a Provider's authority log.
type RecoveryLogPosition struct {
	// Incarnation is the log incarnation.
	// +kubebuilder:validation:Minimum=1
	Incarnation int64 `json:"incarnation"`
	// Seq is the record's sequence number in the incarnation.
	// +kubebuilder:validation:Minimum=1
	Seq int64 `json:"seq"`
	// Digest is the record's SHA-256 digest (lower-case hex).
	// +kubebuilder:validation:Pattern=`^[0-9a-f]{64}$`
	Digest string `json:"digest"`
}

// AuthorityRestoreParameters are the parameters of an authority_restore.
type AuthorityRestoreParameters struct {
	// AcknowledgeUnverifiedHead accepts restoring from an authority log
	// head the manager cannot verify as current (the larger generation
	// margin is then used).
	// +optional
	AcknowledgeUnverifiedHead bool `json:"acknowledgeUnverifiedHead,omitempty"`
	// SuppliedRecord is the last ceremony record signed by the authority,
	// supplied by the operator when the log head cannot be read. It is
	// verified, but never taken as current.
	// +kubebuilder:validation:MaxLength=16384
	// +optional
	SuppliedRecord []byte `json:"suppliedRecord,omitempty"`
	// ExpectedHead is the log head the operator expects the ceremony to
	// start from.
	// +optional
	ExpectedHead *RecoveryLogPosition `json:"expectedHead,omitempty"`
}

// ClockFloorResetParameters are the parameters of a clock_floor_reset.
type ClockFloorResetParameters struct {
	// Host is the Host whose clock floor is reset.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Host string `json:"host"`
	// ObservedFloor is the clock floor the operator saw on the host.
	ObservedFloor metav1.Time `json:"observedFloor"`
}

// WKeyRotateParameters are the parameters of a wkey_rotate.
type WKeyRotateParameters struct {
	// SuspectedSince is when the issuer key is suspected to have been
	// exposed.
	// +optional
	SuspectedSince *metav1.Time `json:"suspectedSince,omitempty"`
}

// JumpApprovalParameters are the parameters of a jump_approval.
type JumpApprovalParameters struct {
	// Host is the Host allowed one activation beyond its jump bound.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Host string `json:"host"`
	// TargetCounter is the epoch counter that activation may reach.
	// +kubebuilder:validation:Minimum=1
	TargetCounter int64 `json:"targetCounter"`
}

// RecoveryParameters holds at most one member, the one that matches the
// request's action.
type RecoveryParameters struct {
	// AuthorityRestore parameterises an authority_restore.
	// +optional
	AuthorityRestore *AuthorityRestoreParameters `json:"authorityRestore,omitempty"`
	// ClockFloorReset parameterises a clock_floor_reset (required for it).
	// +optional
	ClockFloorReset *ClockFloorResetParameters `json:"clockFloorReset,omitempty"`
	// WKeyRotate parameterises a wkey_rotate.
	// +optional
	WKeyRotate *WKeyRotateParameters `json:"wkeyRotate,omitempty"`
	// JumpApproval parameterises a jump_approval (required for it).
	// +optional
	JumpApproval *JumpApprovalParameters `json:"jumpApproval,omitempty"`
}

// FencingRecoveryRequestSpec is an immutable request for a fencing recovery
// action on a Provider in the request's namespace.
// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="spec is immutable"
// +kubebuilder:validation:XValidation:rule="!has(self.parameters) || !has(self.parameters.authorityRestore) || self.action in ['authority_restore', 'site_restore']",message="parameters.authorityRestore is only for authority_restore and site_restore"
// +kubebuilder:validation:XValidation:rule="!has(self.parameters) || !has(self.parameters.wkeyRotate) || self.action == 'wkey_rotate'",message="parameters.wkeyRotate is only for wkey_rotate"
// +kubebuilder:validation:XValidation:rule="(has(self.parameters) && has(self.parameters.clockFloorReset)) == (self.action == 'clock_floor_reset')",message="parameters.clockFloorReset is required for clock_floor_reset and only for it"
// +kubebuilder:validation:XValidation:rule="(has(self.parameters) && has(self.parameters.jumpApproval)) == (self.action == 'jump_approval')",message="parameters.jumpApproval is required for jump_approval and only for it"
// +kubebuilder:validation:XValidation:rule="!(self.action in ['fence', 'quarantine', 'reenrol']) || (has(self.hosts) && size(self.hosts) > 0)",message="fence, quarantine and reenrol need hosts"
// +kubebuilder:validation:XValidation:rule="!has(self.additionalProviders) || size(self.additionalProviders) == 0 || self.action in ['authority_restore', 'clock_floor_reset', 'wkey_rotate', 'site_restore']",message="additionalProviders is only for actions that advance the authority generation"
// +kubebuilder:validation:XValidation:rule="!has(self.excludedHosts) || size(self.excludedHosts) == 0 || self.action in ['authority_restore', 'clock_floor_reset', 'wkey_rotate', 'site_restore']",message="excludedHosts is only for actions that advance the authority generation"
type FencingRecoveryRequestSpec struct {
	// Requester is the user filing the request; it must equal the creating
	// user exactly.
	Requester RecoveryIdentity `json:"requester"`

	// Action is what the request asks for.
	Action FencingRecoveryAction `json:"action"`

	// ProviderRef names the target Provider, in the request's namespace.
	ProviderRef RecoveryProviderRef `json:"providerRef"`

	// ProviderUID must equal the target Provider's metadata.uid, so a
	// Provider deleted and re-created under the same name is not the
	// target.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	ProviderUID string `json:"providerUID"`

	// AdditionalProviders are the other Providers an installation-wide
	// request covers (actions that advance the authority generation only).
	// Each needs its own authorisation.
	// +listType=map
	// +listMapKey=namespace
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=256
	// +optional
	AdditionalProviders []RecoveryAdditionalProvider `json:"additionalProviders,omitempty"`

	// Hosts scope a host action (fence, quarantine, reenrol).
	// +listType=set
	// +kubebuilder:validation:MaxItems=256
	// +kubebuilder:validation:items:MaxLength=253
	// +optional
	Hosts []string `json:"hosts,omitempty"`

	// ExcludedHosts are hosts an installation-wide action does not wait
	// for; each completes when it next answers.
	// +listType=set
	// +kubebuilder:validation:MaxItems=256
	// +kubebuilder:validation:items:MaxLength=253
	// +optional
	ExcludedHosts []string `json:"excludedHosts,omitempty"`

	// Reason explains the request. It must not contain secrets: it is kept
	// in the API server and its audit log.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=1024
	Reason string `json:"reason"`

	// Ticket references the change or incident record.
	// +kubebuilder:validation:MaxLength=256
	// +optional
	Ticket string `json:"ticket,omitempty"`

	// NotAfter is when the request expires: after its creation and at most
	// 24 hours after it (enforced on create).
	NotAfter metav1.Time `json:"notAfter"`

	// Parameters parameterise the action: at most one member, the one that
	// matches the action.
	// +optional
	Parameters *RecoveryParameters `json:"parameters,omitempty"`
}

// FencingRecoveryPhase is where a recovery request stands.
// +kubebuilder:validation:Enum=Pending;Approved;AwaitingIssuer;Executing;Completed;Rejected;Expired;Failed
type FencingRecoveryPhase string

// Recovery request phases.
const (
	// PhasePending: the request is valid but not yet approved.
	PhasePending FencingRecoveryPhase = "Pending"
	// PhaseApproved: the request is approved and may be acted on.
	PhaseApproved FencingRecoveryPhase = "Approved"
	// PhaseAwaitingIssuer: the request waits for the ceremony principal to
	// certify a new authority generation.
	PhaseAwaitingIssuer FencingRecoveryPhase = "AwaitingIssuer"
	// PhaseExecuting: the action is being carried out.
	PhaseExecuting FencingRecoveryPhase = "Executing"
	// PhaseCompleted: the action is done.
	PhaseCompleted FencingRecoveryPhase = "Completed"
	// PhaseRejected: the request is refused for good (an approver
	// rejected it, it is invalid, or it was already consumed).
	PhaseRejected FencingRecoveryPhase = "Rejected"
	// PhaseExpired: notAfter passed before the action was carried out.
	PhaseExpired FencingRecoveryPhase = "Expired"
	// PhaseFailed: the action failed.
	PhaseFailed FencingRecoveryPhase = "Failed"
)

// Terminal reports whether p is a final phase.
func (p FencingRecoveryPhase) Terminal() bool {
	switch p {
	case PhaseCompleted, PhaseRejected, PhaseExpired, PhaseFailed:
		return true
	}
	return false
}

// RecoveryApprovalStatus is one approval the manager counted or refused.
type RecoveryApprovalStatus struct {
	// Approval is the approval's name.
	Approval string `json:"approval"`
	// Username is the approver's user name.
	Username string `json:"username"`
	// Decision is the approval's decision.
	Decision FencingRecoveryDecision `json:"decision"`
	// Counted reports whether the approval counts towards the request.
	Counted bool `json:"counted"`
	// Reason says why an approval does not count.
	// +optional
	Reason string `json:"reason,omitempty"`
	// ObservedAt is when the manager last evaluated it.
	ObservedAt metav1.Time `json:"observedAt"`
}

// RecoveryPolicyObjectStatus is one object of the recovery policy in force.
type RecoveryPolicyObjectStatus struct {
	// Role is what the object is to the policy.
	Role string `json:"role"`
	// Name is the object's name.
	Name string `json:"name"`
	// UID is the object's metadata.uid.
	UID string `json:"uid"`
	// Generation is the object's metadata.generation.
	Generation int64 `json:"generation"`
}

// RecoveryPolicyStatus is the recovery policy the request was evaluated
// under, as the target Provider's authority log records it.
type RecoveryPolicyStatus struct {
	// EffectiveSince is when the policy took force; requests and approvals
	// created at or before it are never acted on.
	EffectiveSince metav1.Time `json:"effectiveSince"`
	// Objects are the policy's objects.
	// +optional
	Objects []RecoveryPolicyObjectStatus `json:"objects,omitempty"`
}

// RecoveryGenerationStatus is the authority generation a request that
// advances it proposes. The ceremony principal certifies the proposed
// generation's issuer (vrtg authority certify-issuer) into the issuer
// ConfigMap named here; the manager verifies the certificate itself and
// never trusts this status.
type RecoveryGenerationStatus struct {
	// Proposed is the proposed authority generation.
	// +kubebuilder:validation:Minimum=1
	Proposed int64 `json:"proposed"`
	// Certified reports that the manager verified an anchor certificate
	// of the proposed generation's issuer.
	// +optional
	Certified bool `json:"certified,omitempty"`
	// IssuerConfigMap names the ConfigMap, in the manager namespace, that
	// holds (or will hold) the proposed generation's issuer certificate.
	// +kubebuilder:validation:MaxLength=253
	// +optional
	IssuerConfigMap string `json:"issuerConfigMap,omitempty"`
	// Base is the authority generation in force when the generation was
	// proposed.
	// +optional
	Base int64 `json:"base,omitempty"`
	// Margin reports that the proposal takes the generation margin: a
	// restored Provider's authority log head was not verified current.
	// +optional
	Margin bool `json:"margin,omitempty"`
	// IssuerCertificateDigest is the SHA-256 digest (lower-case hex) of the
	// certified issuer certificate, once verified.
	// +kubebuilder:validation:Pattern=`^[0-9a-f]{64}$`
	// +optional
	IssuerCertificateDigest string `json:"issuerCertificateDigest,omitempty"`
	// Providers are the per-Provider authority log verdicts the proposal
	// rests on, for every fencing Provider of the installation.
	// +listType=map
	// +listMapKey=uid
	// +kubebuilder:validation:MaxItems=1024
	// +optional
	Providers []RecoveryProviderLogStatus `json:"providers,omitempty"`
}

// RecoveryProviderLogStatus is the manager's verdict on one fencing
// Provider's authority log when it proposed a generation.
type RecoveryProviderLogStatus struct {
	// UID is the Provider's metadata.uid.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	UID string `json:"uid"`
	// Namespace and Name locate the Provider.
	// +kubebuilder:validation:MaxLength=63
	Namespace string `json:"namespace"`
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`
	// Restored reports that the request covers the Provider (its log gets
	// a new incarnation; every other Provider's log gets a generation
	// advance).
	// +optional
	Restored bool `json:"restored,omitempty"`
	// Head is the log head the verdict was taken at: for a restored
	// Provider, its last valid record before the request was consumed.
	// +optional
	Head *RecoveryLogPosition `json:"head,omitempty"`
	// VerifiedCurrent reports that the head was verified current (the
	// floor record's applied position, with no valid record after it).
	// +optional
	VerifiedCurrent bool `json:"verifiedCurrent,omitempty"`
	// Jammed reports that the log does not read and was surveyed over
	// every object version.
	// +optional
	Jammed bool `json:"jammed,omitempty"`
	// Reason explains a verdict that is not verified current.
	// +kubebuilder:validation:MaxLength=512
	// +optional
	Reason string `json:"reason,omitempty"`
}

// RecoveryExecutionStep is the last step of an authority restore, or of a
// clock-floor reset batch, the manager completed.
// +kubebuilder:validation:Enum=Consumed;Certified;IncarnationsOpened;HistoryReplayed;AuthorityMoved;GrantKeyDelegated;MarkersGated;BatchOpened;ResetsRecorded;BatchClosed
type RecoveryExecutionStep string

// Clock-floor reset batch steps (with StepConsumed, StepCertified,
// StepAuthorityMoved, StepGrantKeyDelegated and StepMarkersGated), in
// order: Consumed, BatchOpened, Certified, ResetsRecorded, BatchClosed,
// AuthorityMoved, GrantKeyDelegated, MarkersGated.
const (
	// StepBatchOpened: the request's generation batch is open in every
	// fencing Provider's authority log.
	StepBatchOpened RecoveryExecutionStep = "BatchOpened"
	// StepResetsRecorded: every Provider's log has the batch's generation
	// advance, and each host's Provider's log the host's reset record.
	StepResetsRecorded RecoveryExecutionStep = "ResetsRecorded"
	// StepBatchClosed: the batch is closed in every fencing Provider's
	// authority log.
	StepBatchClosed RecoveryExecutionStep = "BatchClosed"
)

// Authority restore steps, in order.
const (
	// StepConsumed: the request is consumed in every readable restored log.
	StepConsumed RecoveryExecutionStep = "Consumed"
	// StepCertified: the new generation's issuer certification is verified
	// and recorded in every log.
	StepCertified RecoveryExecutionStep = "Certified"
	// StepIncarnationsOpened: every restored log has its new incarnation
	// and every other log its generation advance.
	StepIncarnationsOpened RecoveryExecutionStep = "IncarnationsOpened"
	// StepHistoryReplayed: every revoked enrolment the restored logs name
	// is retired.
	StepHistoryReplayed RecoveryExecutionStep = "HistoryReplayed"
	// StepAuthorityMoved: the Lease, the floor records and the initialised
	// markers are at the new generation.
	StepAuthorityMoved RecoveryExecutionStep = "AuthorityMoved"
	// StepGrantKeyDelegated: the grant key is at the new generation; the
	// restored Providers are no longer held by the ceremony.
	StepGrantKeyDelegated RecoveryExecutionStep = "GrantKeyDelegated"
	// StepMarkersGated: operation markers older than the ceremony may no
	// longer be retired as unknown.
	StepMarkersGated RecoveryExecutionStep = "MarkersGated"
)

// RecoveryExecutionStatus is where the manager stands in carrying out an
// approved authority restore. It is derived from the authority log and the
// authority objects on every evaluation, never trusted.
type RecoveryExecutionStatus struct {
	// Step is the last step completed.
	// +optional
	Step RecoveryExecutionStep `json:"step,omitempty"`
	// Message describes the step in progress or what it waits for.
	// +kubebuilder:validation:MaxLength=1024
	// +optional
	Message string `json:"message,omitempty"`
}

// RecoveryHostStep is where one host stands after an authority restore,
// or in a host action.
// +kubebuilder:validation:Enum=pending;attested;activated;failed;excluded;applied
type RecoveryHostStep string

// Host steps after an authority restore.
const (
	// HostStepPending: the host has not been attested at the new
	// generation yet.
	HostStepPending RecoveryHostStep = "pending"
	// HostStepAttested: the host attested at the new generation.
	HostStepAttested RecoveryHostStep = "attested"
	// HostStepActivated: the host activated an epoch of the new
	// generation.
	HostStepActivated RecoveryHostStep = "activated"
	// HostStepFailed: the host's attestation failed (it is retried).
	HostStepFailed RecoveryHostStep = "failed"
	// HostStepExcluded: the request excludes the host; it completes
	// whenever it next answers.
	HostStepExcluded RecoveryHostStep = "excluded"
	// HostStepApplied: a host action took effect on the host (the host
	// quarantined its store, holds the jump approval, activated the fence's
	// epoch, or was enrolled again).
	HostStepApplied RecoveryHostStep = "applied"
)

// RecoveryHostStatus is one host's progress after an authority restore.
type RecoveryHostStatus struct {
	// ProviderUID is the uid of the host's Provider.
	// +kubebuilder:validation:MaxLength=128
	ProviderUID string `json:"providerUID"`
	// Namespace and Name locate the Host.
	// +kubebuilder:validation:MaxLength=63
	Namespace string `json:"namespace"`
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`
	// Step is where the host stands.
	Step RecoveryHostStep `json:"step"`
	// Reason explains the step.
	// +kubebuilder:validation:MaxLength=512
	// +optional
	Reason string `json:"reason,omitempty"`
}

// FencingRecoveryRequestStatus is the manager's evaluation of a request.
// Only the manager writes it, and it is informational: the manager derives
// every decision again from the spec, the approvals, authorisation checks
// and the authority log.
type FencingRecoveryRequestStatus struct {
	// ObservedGeneration is the generation the status describes.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// Phase is where the request stands.
	// +optional
	Phase FencingRecoveryPhase `json:"phase,omitempty"`
	// SpecDigest is the SHA-256 digest (lower-case hex) of the request's
	// spec that approvals must name.
	// +optional
	SpecDigest string `json:"specDigest,omitempty"`
	// ObservedProviderUIDs are the uids of the Providers the request
	// covers, as verified.
	// +optional
	ObservedProviderUIDs []string `json:"observedProviderUIDs,omitempty"`
	// Approvals are the approvals the manager evaluated.
	// +optional
	Approvals []RecoveryApprovalStatus `json:"approvals,omitempty"`
	// Policy is the recovery policy in force.
	// +optional
	Policy *RecoveryPolicyStatus `json:"policy,omitempty"`
	// Generation is the authority generation an action that advances it
	// proposes, and whether the ceremony principal certified its issuer.
	// +optional
	Generation *RecoveryGenerationStatus `json:"generation,omitempty"`
	// Execution is where the manager stands in carrying out an approved
	// authority restore.
	// +optional
	Execution *RecoveryExecutionStatus `json:"execution,omitempty"`
	// Hosts are the hosts of every fencing Provider and their progress
	// towards the new authority generation (at most MaxRecoveryStatusHosts;
	// HostsOmitted counts the rest).
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=4096
	// +optional
	Hosts []RecoveryHostStatus `json:"hosts,omitempty"`
	// HostsOmitted counts the hosts Hosts does not list.
	// +optional
	HostsOmitted int32 `json:"hostsOmitted,omitempty"`
	// Conditions are the request's conditions.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// MaxRecoveryStatusHosts bounds the hosts a request's status lists.
const MaxRecoveryStatusHosts = 4096

// FencingRecoveryRequest asks for a fencing recovery action (development
// builds only). Its spec is immutable and sealed to its creator.
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced,shortName=frr
// +kubebuilder:printcolumn:name="Action",type=string,JSONPath=`.spec.action`
// +kubebuilder:printcolumn:name="Provider",type=string,JSONPath=`.spec.providerRef.name`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type FencingRecoveryRequest struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   FencingRecoveryRequestSpec   `json:"spec"`
	Status FencingRecoveryRequestStatus `json:"status,omitempty"`
}

// FencingRecoveryRequestList contains a list of FencingRecoveryRequest.
// +kubebuilder:object:root=true
type FencingRecoveryRequestList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []FencingRecoveryRequest `json:"items"`
}

// FencingRecoveryDecision is an approver's decision.
// +kubebuilder:validation:Enum=approve;reject
type FencingRecoveryDecision string

// Approval decisions.
const (
	// DecisionApprove approves the request.
	DecisionApprove FencingRecoveryDecision = "approve"
	// DecisionReject rejects the request for good.
	DecisionReject FencingRecoveryDecision = "reject"
)

// RecoveryRequestRef names the request an approval is for, in the
// approval's namespace.
type RecoveryRequestRef struct {
	// Name is the request's name.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`
	// UID must equal the request's metadata.uid.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	UID string `json:"uid"`
}

// RecoveryApproverSignature is an approver's signature over their decision,
// for the regulated profile.
type RecoveryApproverSignature struct {
	// KeyID identifies the approver key (lower-case hex).
	// +kubebuilder:validation:Pattern=`^[0-9a-f]{16,128}$`
	KeyID string `json:"keyID"`
	// Signature is the signature over the approval's request uid, spec
	// digest and decision.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=1024
	Signature []byte `json:"signature"`
}

// FencingRecoveryApprovalSpec is an immutable decision on one recovery
// request.
// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="spec is immutable"
type FencingRecoveryApprovalSpec struct {
	// Approver is the user deciding; it must equal the creating user
	// exactly.
	Approver RecoveryIdentity `json:"approver"`
	// RequestRef names the request.
	RequestRef RecoveryRequestRef `json:"requestRef"`
	// SpecDigest must equal the request's spec digest
	// (status.specDigest), so an approval is for exactly the spec the
	// approver read.
	// +kubebuilder:validation:Pattern=`^[0-9a-f]{64}$`
	SpecDigest string `json:"specDigest"`
	// Decision is the decision.
	Decision FencingRecoveryDecision `json:"decision"`
	// Comment explains the decision. It must not contain secrets.
	// +kubebuilder:validation:MaxLength=512
	// +optional
	Comment string `json:"comment,omitempty"`
	// ApproverSignature is the approver's signature (regulated profile;
	// not verified yet).
	// +optional
	ApproverSignature *RecoveryApproverSignature `json:"approverSignature,omitempty"`
}

// FencingRecoveryApproval approves or rejects one FencingRecoveryRequest
// (development builds only). Its spec is immutable and sealed to its
// creator.
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Namespaced,shortName=fra
// +kubebuilder:printcolumn:name="Request",type=string,JSONPath=`.spec.requestRef.name`
// +kubebuilder:printcolumn:name="Decision",type=string,JSONPath=`.spec.decision`
// +kubebuilder:printcolumn:name="Approver",type=string,JSONPath=`.spec.approver.username`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type FencingRecoveryApproval struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec FencingRecoveryApprovalSpec `json:"spec"`
}

// FencingRecoveryApprovalList contains a list of FencingRecoveryApproval.
// +kubebuilder:object:root=true
type FencingRecoveryApprovalList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []FencingRecoveryApproval `json:"items"`
}

func init() {
	SchemeBuilder.Register(&FencingRecoveryRequest{}, &FencingRecoveryRequestList{},
		&FencingRecoveryApproval{}, &FencingRecoveryApprovalList{})
}
