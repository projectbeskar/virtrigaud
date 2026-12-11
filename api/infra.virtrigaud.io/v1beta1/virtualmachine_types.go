/*
Copyright 2025.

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

package v1beta1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	// VirtualMachineFinalizer is the finalizer for VirtualMachine resources
	VirtualMachineFinalizer = "virtualmachine.infra.virtrigaud.io/finalizer"

	// VirtualMachineOrphanOnDeleteAnnotation, set to "true" on a VirtualMachine,
	// makes deleting it detach the hypervisor VM instead of destroying it: the
	// finalizer is removed WITHOUT a provider Delete, so the hypervisor VM is
	// left running and unmanaged. It is the supported way to un-adopt a VM
	// (spec.providerRef is immutable once the VM is bound, so re-pointing it at
	// a missing Provider no longer works).
	VirtualMachineOrphanOnDeleteAnnotation = "virtrigaud.io/orphan-on-delete"

	// VirtualMachinePlacementUIDAnnotation is the restore marker of a
	// VirtualMachine on a clustered Provider. The manager
	// sets it to the VirtualMachine's own UID before the VM's first placement
	// record (status.placement.pendingHost) and when adoption binds it, and
	// rewrites it to the VM's own UID after an owner-checked call on its bound
	// host succeeds. Backups and exported manifests carry it, so a
	// VirtualMachine re-created under a NEW UID finds it naming another UID:
	// with no status.id and no pendingHost, such a VM is held
	// (Placed=False/RestorePending) and never scheduled or created until an
	// administrator re-attaches its previous domain or releases the marker
	// (removes it, or sets it to the VM's own UID). The marker can only hold
	// the VM that carries it: it never names a host, never authorizes a bind
	// and never steers the scheduler. It is in the operator's reserved
	// annotation domain, so a VMClone or VMMigration target never inherits it.
	// Single-host and thin-client Providers ignore it.
	VirtualMachinePlacementUIDAnnotation = "infra.virtrigaud.io/placement-uid"
)

// VirtualMachineSpec defines the desired state of VirtualMachine.
type VirtualMachineSpec struct {
	// ProviderRef references the Provider that manages this VM. On a
	// VirtualMachine it is immutable once the VM is bound to a hypervisor VM
	// (status.id or status.placement.pendingHost is set): every per-VM call
	// addresses the VM by its provider id, which is meaningful only on the
	// Provider that assigned it. Before binding (e.g. to fix a typo after a
	// failed create) it may still be changed. An unset namespace means the VM's
	// own; changing it from unset to an explicit namespace also counts as a
	// change.
	ProviderRef ObjectRef `json:"providerRef"`

	// ClassRef references the VMClass that defines resource allocation
	ClassRef ObjectRef `json:"classRef"`

	// ImageRef references the VMImage to use as base template.
	// Either ImageRef or ImportedDisk must be specified, but not both.
	// +optional
	ImageRef *ObjectRef `json:"imageRef,omitempty"`

	// ImportedDisk references a pre-imported disk (e.g., from migration).
	// Either ImageRef or ImportedDisk must be specified, but not both.
	// +optional
	ImportedDisk *ImportedDiskRef `json:"importedDisk,omitempty"`

	// Networks specifies network attachments for the VM
	// +optional
	// +kubebuilder:validation:MaxItems=10
	Networks []VMNetworkRef `json:"networks,omitempty"`

	// Disks specifies additional disks beyond the root disk. The vSphere provider
	// attaches them at create. The libvirt and Proxmox providers attach none: a VM
	// on such a Provider reports DisksApplied=False (reason
	// NotSupportedByProvider), and the spec is not refused.
	// +optional
	// +kubebuilder:validation:MaxItems=20
	Disks []DiskSpec `json:"disks,omitempty"`

	// UserData contains cloud-init configuration
	// +optional
	UserData *UserData `json:"userData,omitempty"`

	// MetaData contains cloud-init metadata configuration
	// +optional
	MetaData *MetaData `json:"metaData,omitempty"`

	// Placement provides hints for VM placement. Cluster, datastore, storagePod
	// and folder are sent to the provider with the create request and are used by
	// the vSphere provider only; the libvirt and Proxmox providers do not use
	// them when creating a VM. host and resourcePool are accepted but not acted
	// on in this release. On a clustered Provider the scheduler chooses the host
	// (see status.placement and spec.placementRef).
	// +optional
	Placement *Placement `json:"placement,omitempty"`

	// PowerState specifies the desired power state
	// +optional
	PowerState PowerState `json:"powerState,omitempty"`

	// RebootRequestedAt asks for one reboot of the VM, in the style of
	// `kubectl rollout restart`: set it to the current time (for example
	// with `vrtg vm reboot <name>`) and the operator reboots the VM once for
	// that value. The value it has acted on is recorded in
	// status.lastRebootRequestedAt; a value equal to that one, or earlier,
	// is accepted and ignored (moving the time backwards never reboots). A
	// VM observed On is rebooted through its Provider's power operation; a
	// VM that is Off, or whose spec.powerState asks for Off or OffGraceful
	// (the power change wins), has the request recorded as not applied; a
	// VM in a Suspended or Unknown state, or with another operation in
	// flight, waits. The RebootRequested condition and the VM's events say
	// what was done. A value more than five minutes in the future is refused
	// by the VirtualMachine validating webhook where it is installed; the
	// operator records such a value as not applied the first time it sees it
	// (reason RebootNotAppliedFuture: status.lastRebootRequestedAt is set to
	// it, so it never fires later, and a further request is acted on only
	// once it is later than that value). Values are compared at whole-second
	// precision, also against metadata.creationTimestamp: a value not later
	// than the VM's creation is recorded as not applied. Clearing the field
	// is always allowed and does nothing.
	// +optional
	RebootRequestedAt *metav1.Time `json:"rebootRequestedAt,omitempty"`

	// Tags are sent to the provider with the create request. No provider applies
	// them to the hypervisor VM in this release.
	// +optional
	// +kubebuilder:validation:MaxItems=50
	Tags []string `json:"tags,omitempty"`

	// Resources allows overriding resource allocation from the VMClass
	// +optional
	Resources *VirtualMachineResources `json:"resources,omitempty"`

	// PlacementRef references a VMPlacementPolicy for advanced placement rules
	// +optional
	PlacementRef *LocalObjectReference `json:"placementRef,omitempty"`

	// Snapshot defines snapshot-related operations
	// +optional
	Snapshot *VMSnapshotOperation `json:"snapshot,omitempty"`

	// Lifecycle defines VM lifecycle configuration. Accepted but not acted on in
	// this release: no preStop or postStart handler runs and
	// gracefulShutdownTimeout is not used.
	// +optional
	Lifecycle *VirtualMachineLifecycle `json:"lifecycle,omitempty"`
}

// PowerState represents the desired power state of a VM
// +kubebuilder:validation:Enum=On;Off;OffGraceful
type PowerState string

const (
	// PowerStateOn indicates the VM should be powered on
	PowerStateOn PowerState = "On"
	// PowerStateOff indicates the VM should be powered off
	PowerStateOff PowerState = "Off"
	// PowerStateOffGraceful indicates the VM should be gracefully shut down
	PowerStateOffGraceful PowerState = "OffGraceful"
)

// ObservedPowerState is a VM's power state as its provider reports it
// (status.powerState). It is a superset of PowerState: a desired state is only
// ever On, Off or OffGraceful, but an observed one can also be Suspended or
// Unknown. OffGraceful stays valid so a status written by an older manager
// still validates.
// +kubebuilder:validation:Enum=On;Off;OffGraceful;Suspended;Unknown
type ObservedPowerState string

const (
	// ObservedPowerStateOn is a running VM.
	ObservedPowerStateOn ObservedPowerState = "On"
	// ObservedPowerStateOff is a powered-off VM.
	ObservedPowerStateOff ObservedPowerState = "Off"
	// ObservedPowerStateSuspended is a VM that is paused or suspended to RAM:
	// still active on its host (it resumes at the size it has), not powered
	// off.
	ObservedPowerStateSuspended ObservedPowerState = "Suspended"
	// ObservedPowerStateUnknown is a VM whose provider reports a state it
	// cannot classify.
	ObservedPowerStateUnknown ObservedPowerState = "Unknown"
)

// VirtualMachineLifecycle defines lifecycle configuration for a VM. Accepted but
// not acted on in this release.
type VirtualMachineLifecycle struct {
	// PreStop defines actions to take before stopping the VM. Accepted but not
	// acted on in this release.
	// +optional
	PreStop *LifecycleHandler `json:"preStop,omitempty"`

	// PostStart defines actions to take after starting the VM. Accepted but not
	// acted on in this release.
	// +optional
	PostStart *LifecycleHandler `json:"postStart,omitempty"`

	// GracefulShutdownTimeout defines how long to wait for graceful shutdown.
	// Accepted but not acted on in this release.
	// +optional
	// +kubebuilder:default="60s"
	GracefulShutdownTimeout *metav1.Duration `json:"gracefulShutdownTimeout,omitempty"`
}

// LifecycleHandler defines a specific action that should be taken
type LifecycleHandler struct {
	// Exec specifies a command to execute
	// +optional
	Exec *ExecAction `json:"exec,omitempty"`

	// HTTPGet specifies an HTTP GET request
	// +optional
	HTTPGet *HTTPGetAction `json:"httpGet,omitempty"`

	// Snapshot specifies a snapshot to create
	// +optional
	Snapshot *SnapshotAction `json:"snapshot,omitempty"`
}

// ExecAction describes a command to be executed
type ExecAction struct {
	// Command is the command line to execute
	// +kubebuilder:validation:MinItems=1
	Command []string `json:"command"`
}

// HTTPGetAction describes an HTTP GET request
type HTTPGetAction struct {
	// Path is the HTTP path to access
	Path string `json:"path,omitempty"`

	// Port is the port to access
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	Port int32 `json:"port"`

	// Host name to connect to (defaults to VM IP)
	// +optional
	Host string `json:"host,omitempty"`

	// Scheme to use for connecting (HTTP or HTTPS)
	// +optional
	// +kubebuilder:default="HTTP"
	// +kubebuilder:validation:Enum=HTTP;HTTPS
	Scheme string `json:"scheme,omitempty"`
}

// SnapshotAction describes a snapshot operation
type SnapshotAction struct {
	// Name is the name hint for the snapshot
	Name string `json:"name"`

	// IncludeMemory indicates whether to include memory state
	// +optional
	IncludeMemory bool `json:"includeMemory,omitempty"`

	// Description provides context for the snapshot
	// +optional
	Description string `json:"description,omitempty"`
}

// VirtualMachineResources defines resource overrides for a VM
type VirtualMachineResources struct {
	// CPU specifies the number of virtual CPUs
	// +optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=128
	CPU *int32 `json:"cpu,omitempty"`

	// MemoryMiB specifies the amount of memory in MiB
	// +optional
	// +kubebuilder:validation:Minimum=128
	// +kubebuilder:validation:Maximum=1048576
	MemoryMiB *int64 `json:"memoryMiB,omitempty"`

	// GPU specifies GPU configuration. Accepted but not acted on in this release:
	// no GPU is requested from the provider.
	// +optional
	GPU *GPUConfig `json:"gpu,omitempty"`
}

// GPUConfig defines GPU configuration for a VM. Accepted but not acted on in
// this release.
type GPUConfig struct {
	// Count specifies the number of GPUs to assign
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=8
	Count int32 `json:"count"`

	// Type specifies the GPU type (provider-specific)
	// +optional
	// +kubebuilder:validation:Pattern="^[a-zA-Z0-9-_]+$"
	Type string `json:"type,omitempty"`

	// Memory specifies GPU memory in MiB
	// +optional
	// +kubebuilder:validation:Minimum=512
	Memory *int64 `json:"memory,omitempty"`
}

// VMSnapshotOperation defines snapshot operations in VM spec
type VMSnapshotOperation struct {
	// RevertToRef names a VMSnapshot, in the VM's namespace, to revert the VM
	// to. The snapshot must have been taken of this VM (its spec.vmRef and
	// status.vmUID) and be Ready. The revert is sent only while the VM is
	// powered off and spec.powerState is Off or OffGraceful: the controller
	// never powers a VM off for a revert, and does not power it on afterwards
	// (spec.powerState decides that). It is sent at most once per request:
	// status.snapshotRevert records the outcome, and while the field stays set
	// to the same VMSnapshot nothing is sent again (a GitOps re-apply is a
	// no-op). To revert to the same snapshot again, remove the field, then set
	// it again; naming another VMSnapshot (another UID) is a new request.
	// The SnapshotReverted condition reports the progress.
	// +optional
	RevertToRef *LocalObjectReference `json:"revertToRef,omitempty"`
}

// SnapshotRevertPhase is the phase of the revert spec.snapshot.revertToRef
// requests (status.snapshotRevert.phase).
// +kubebuilder:validation:Enum=Pending;Reverting;Succeeded;Failed
type SnapshotRevertPhase string

const (
	// SnapshotRevertPhasePending: the revert is requested and not done: not
	// sent yet, or sent and answered by the provider that it did not perform
	// it (reason RevertNotPerformed: it is sent again after a backoff). The
	// SnapshotReverted condition's reason says what it waits for.
	SnapshotRevertPhasePending SnapshotRevertPhase = "Pending"
	// SnapshotRevertPhaseReverting: the revert was sent (recorded before the
	// call) and its outcome is not known yet.
	SnapshotRevertPhaseReverting SnapshotRevertPhase = "Reverting"
	// SnapshotRevertPhaseSucceeded: the provider confirmed the revert.
	SnapshotRevertPhaseSucceeded SnapshotRevertPhase = "Succeeded"
	// SnapshotRevertPhaseFailed: the revert failed; it is not retried until
	// spec.snapshot.revertToRef is removed and set again.
	SnapshotRevertPhaseFailed SnapshotRevertPhase = "Failed"
)

// SnapshotRevertStatus records the revert spec.snapshot.revertToRef requests
// (status.snapshotRevert). It is written only by the operator, and cleared
// when spec.snapshot.revertToRef is removed.
type SnapshotRevertStatus struct {
	// SnapshotName is the VMSnapshot the revert is for (spec.snapshot.
	// revertToRef.name when it was recorded).
	// +kubebuilder:validation:MaxLength=253
	SnapshotName string `json:"snapshotName"`

	// SnapshotUID is the UID of that VMSnapshot. A VMSnapshot of the same
	// name with another UID is a new request. Empty while the VMSnapshot was
	// not found.
	// +optional
	// +kubebuilder:validation:MaxLength=128
	SnapshotUID string `json:"snapshotUID,omitempty"`

	// Phase is Pending, Reverting, Succeeded or Failed.
	Phase SnapshotRevertPhase `json:"phase"`

	// TaskRef is the provider task of a revert the provider runs
	// asynchronously, polled until it completes.
	// +optional
	// +kubebuilder:validation:MaxLength=512
	TaskRef string `json:"taskRef,omitempty"`

	// Attempts counts the SnapshotRevert calls sent for this request since
	// the provider last answered that it did not perform one: more than one
	// only when an earlier call's outcome was not known (a lost answer, a
	// deadline) and the call was sent again on the powered-off VM.
	// +optional
	// +kubebuilder:validation:Minimum=0
	Attempts int32 `json:"attempts,omitempty"`

	// RequestedAt is when the operator first recorded this request.
	// +optional
	RequestedAt *metav1.Time `json:"requestedAt,omitempty"`

	// AttemptTime is when the last SnapshotRevert call was recorded, just
	// before it was sent.
	// +optional
	AttemptTime *metav1.Time `json:"attemptTime,omitempty"`

	// CompletionTime is when the revert succeeded or failed.
	// +optional
	CompletionTime *metav1.Time `json:"completionTime,omitempty"`

	// Message says what the revert waits for, or how it ended.
	// +optional
	// +kubebuilder:validation:MaxLength=1024
	Message string `json:"message,omitempty"`
}

// VirtualMachineStatus defines the observed state of VirtualMachine.
type VirtualMachineStatus struct {
	// ID is the provider-specific identifier for this VM
	// +optional
	ID string `json:"id,omitempty"`

	// PowerState reflects the current power state as the provider reports it:
	// On, Off, or — from a provider that can tell (libvirt) — Suspended (the
	// VM is paused or suspended to RAM: still active, not powered off) or
	// Unknown. While a VM is Suspended or Unknown it is not reconfigured and
	// not powered on; a Suspended VM whose spec.powerState is Off is powered
	// off (hard), while OffGraceful is held until the VM is resumed (a
	// suspended guest cannot shut down gracefully).
	// +optional
	PowerState ObservedPowerState `json:"powerState,omitempty"`

	// IPs lists the addresses a user can reach the VM on, in the order the
	// provider reported them, without duplicates: private, IPv6 unique-local
	// and global addresses, IPv4 and IPv6. Loopback (127.0.0.0/8, ::1),
	// unspecified (0.0.0.0, ::), link-local (169.254.0.0/16, fe80::/10) and
	// multicast addresses are never listed. It is empty while the provider
	// cannot see an address, for example while the guest tools (VMware Tools,
	// the QEMU guest agent) are not running in the guest.
	// +optional
	IPs []string `json:"ips,omitempty"`

	// ConsoleURL provides access to the VM console
	// +optional
	ConsoleURL string `json:"consoleURL,omitempty"`

	// Conditions represent the latest available observations
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// ObservedGeneration reflects the generation observed by the controller
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// LastTaskRef references the last async operation
	// +optional
	LastTaskRef string `json:"lastTaskRef,omitempty"`

	// LastRebootRequestedAt is the spec.rebootRequestedAt value the operator
	// has acted on: the VM was rebooted for it, or the request was recorded
	// as not applied (the VM was off or being powered off, its Provider does
	// not support a reboot, the reboot failed, or its outcome is not known).
	// The RebootRequested condition says which. A spec.rebootRequestedAt
	// later than this value asks for a new reboot. Written only by the
	// operator.
	// +optional
	LastRebootRequestedAt *metav1.Time `json:"lastRebootRequestedAt,omitempty"`

	// RebootInProgress records a reboot the operator is issuing, or has
	// issued, for a spec.rebootRequestedAt value and whose outcome it has
	// not recorded yet. It is written before the reboot is sent, so a
	// restarted operator never sends a second reboot for the same value: it
	// finishes the recorded one or, when it cannot tell whether the reboot
	// was sent, records the request with the reason RebootOutcomeUnknown.
	// Cleared when status.lastRebootRequestedAt is set. Written only by the
	// operator.
	// +optional
	RebootInProgress *RebootInProgress `json:"rebootInProgress,omitempty"`

	// Provider contains provider-specific details the provider reported when it
	// last described the VM (and, for an adopted VM, when it was adopted).
	// +optional
	// +kubebuilder:pruning:PreserveUnknownFields
	Provider map[string]string `json:"provider,omitempty"`

	// ReconfigureTaskRef tracks reconfiguration operations
	// +optional
	ReconfigureTaskRef string `json:"reconfigureTaskRef,omitempty"`

	// LastReconfigureTime records when the last reconfiguration occurred
	// +optional
	LastReconfigureTime *metav1.Time `json:"lastReconfigureTime,omitempty"`

	// CurrentResources shows the current resource allocation
	// +optional
	CurrentResources *VirtualMachineResources `json:"currentResources,omitempty"`

	// Snapshots lists available snapshots for this VM. Not populated in this
	// release; list the VMSnapshot objects whose spec.vmRef names the VM instead.
	// +optional
	Snapshots []VMSnapshotInfo `json:"snapshots,omitempty"`

	// Phase is the VM's phase, derived by the controller from the rest of its
	// status on every status write (never set by hand): Pending (not created
	// yet: waiting for its Provider, class, image or placement), Provisioning
	// (a create is requested or in flight, or its outcome is not known),
	// Running or Stopped (by status.powerState; a suspended VM counts as
	// Running), Reconfiguring (a resize is in flight), Deleting (the VM is
	// being deleted, also while the delete is held) and Failed (a hold that
	// needs an operator, such as VMNotOwned, OwnerStampUnreadable,
	// ConsumerNotAllowed or CreateOutcomeUnknown; a create the provider
	// refused; or a power state the provider cannot classify). The Ready
	// condition's reason says why.
	// +optional
	Phase VirtualMachinePhase `json:"phase,omitempty"`

	// Message provides additional details about the current state
	// +optional
	Message string `json:"message,omitempty"`

	// Placement records where the scheduler of a clustered Provider
	// (spec.topology=cluster) bound this VM. It is the durable record of which
	// host runs the VM. The operator writes the host only after the provider
	// confirms the VM is on it (create success), never speculatively. Empty for
	// VMs on single-host Providers, which have no operator-owned placement
	// decision.
	// +optional
	Placement *PlacementStatus `json:"placement,omitempty"`

	// BoundProvider records the Provider this VM was bound through: the one
	// whose hypervisor assigned status.id (or, for a clustered create in
	// flight, the one status.placement.pendingHost belongs to). The operator
	// writes it in the same status write that binds the VM (VM create, clone,
	// adoption) and, for a VM bound before this field existed, backfills it on
	// the first reconcile from spec.providerRef. While the VM is bound, the
	// operator makes no provider call for it — and its finalizer does not
	// delete through a Provider — unless spec.providerRef still resolves to
	// this Provider (same namespace and name and, when recorded, UID);
	// otherwise the VM reports Ready=False/ProviderRefMismatch. A
	// deliberately re-created Provider (new UID) is re-accepted by an
	// administrator clearing this field through the status subresource.
	// +optional
	BoundProvider *BoundProviderRef `json:"boundProvider,omitempty"`

	// SnapshotRevert records the revert spec.snapshot.revertToRef requests:
	// the VMSnapshot it is for (name and UID), its phase and outcome. While
	// it records Succeeded or Failed for the VMSnapshot the field names,
	// nothing is sent again. Cleared when spec.snapshot.revertToRef is
	// removed. Written only by the operator.
	// +optional
	SnapshotRevert *SnapshotRevertStatus `json:"snapshotRevert,omitempty"`

	// OperationAttempts is the operator's durable record of the operations it
	// sends to a Provider that requires operation identity (development
	// builds only; no built-in Provider type requires it): at most one entry
	// per operation kind, the latest attempt of that kind. An entry is written
	// before its operation is first sent, and moves Prepared, Sent, Terminal
	// (Accepted, after Sent, is reserved and not written yet).
	// The exact request bytes of a non-terminal attempt are kept in an
	// authenticated Secret in the Provider's namespace, never here. Never
	// written for any other Provider. Written only by the operator. The
	// entries are not signed or authenticated: an edit the operator detects
	// (a removed entry, an id or confirmed host without a successful Create,
	// a Delete recorded Succeeded that its stored intent and the Provider do
	// not confirm) holds the VM (Ready=False), but a principal allowed to
	// write virtualmachines/status can still cause a duplicate or a skipped
	// operation; the host's own de-duplication is then the backstop.
	// +optional
	// +listType=map
	// +listMapKey=kind
	// +kubebuilder:validation:MaxItems=18
	OperationAttempts []OperationAttempt `json:"operationAttempts,omitempty"`
}

// RebootInProgress is the operator's durable record of a reboot it issued
// for a spec.rebootRequestedAt value and whose outcome is not recorded yet
// (status.rebootInProgress).
type RebootInProgress struct {
	// RequestedAt is the spec.rebootRequestedAt value the reboot is for.
	RequestedAt metav1.Time `json:"requestedAt"`

	// IssuedAt is when the operator recorded the reboot, before sending it.
	IssuedAt metav1.Time `json:"issuedAt"`

	// PreviousAttempt is, for a Provider that requires operation identity,
	// the number of the VM's latest Reboot attempt before this reboot (0 for
	// none): the reboot is the attempt after it. Unused for other Providers.
	// +optional
	// +kubebuilder:validation:Minimum=0
	PreviousAttempt int64 `json:"previousAttempt,omitempty"`

	// TaskRef is the Provider's task reference when it runs the reboot
	// asynchronously.
	// +optional
	// +kubebuilder:validation:MaxLength=1024
	TaskRef string `json:"taskRef,omitempty"`
}

// OperationAttemptKind is the kind of operation an OperationAttempt records.
// +kubebuilder:validation:Enum=Create;Delete;PowerOn;PowerOff;Reboot;ShutdownGraceful;Reconfigure
type OperationAttemptKind string

// The operation kinds an OperationAttempt records.
const (
	// OperationAttemptKindCreate is a Create.
	OperationAttemptKindCreate OperationAttemptKind = "Create"
	// OperationAttemptKindDelete is a Delete.
	OperationAttemptKindDelete OperationAttemptKind = "Delete"
	// OperationAttemptKindPowerOn is a power-on.
	OperationAttemptKindPowerOn OperationAttemptKind = "PowerOn"
	// OperationAttemptKindPowerOff is a hard power-off.
	OperationAttemptKindPowerOff OperationAttemptKind = "PowerOff"
	// OperationAttemptKindReboot is a reboot.
	OperationAttemptKindReboot OperationAttemptKind = "Reboot"
	// OperationAttemptKindShutdownGraceful is a graceful shutdown.
	OperationAttemptKindShutdownGraceful OperationAttemptKind = "ShutdownGraceful"
	// OperationAttemptKindReconfigure is a Reconfigure.
	OperationAttemptKindReconfigure OperationAttemptKind = "Reconfigure"
)

// OperationAttemptPhase is where an OperationAttempt stands.
// +kubebuilder:validation:Enum=Prepared;Sent;Accepted;Terminal
type OperationAttemptPhase string

const (
	// OperationAttemptPhasePrepared: the attempt's identity and request bytes
	// are stored, and the operation may or may not have been delivered.
	OperationAttemptPhasePrepared OperationAttemptPhase = "Prepared"
	// OperationAttemptPhaseSent: the Provider accepted the operation and its
	// outcome is not known yet.
	OperationAttemptPhaseSent OperationAttemptPhase = "Sent"
	// OperationAttemptPhaseAccepted: like Sent, and the host's agent also
	// returned a signed receipt that it accepted the operation at a position
	// of its operation store (status.operationAttempts[].receipt); its
	// outcome is not known yet. Written only by development-build
	// managers with a host ledger; a manager that does not know it treats
	// it as Sent.
	OperationAttemptPhaseAccepted OperationAttemptPhase = "Accepted"
	// OperationAttemptPhaseTerminal: the attempt's outcome is known
	// (status.operationAttempts[].outcome).
	OperationAttemptPhaseTerminal OperationAttemptPhase = "Terminal"
)

// OperationAttemptOutcome is the outcome of a terminal OperationAttempt, as
// the Provider reported it (an unsigned claim).
// +kubebuilder:validation:Enum=Succeeded;FailedClean;FailedDirty;Retired;Cancelled;Rejected;Superseded
type OperationAttemptOutcome string

const (
	// OperationAttemptOutcomeSucceeded: the operation was performed.
	OperationAttemptOutcomeSucceeded OperationAttemptOutcome = "Succeeded"
	// OperationAttemptOutcomeFailedClean: it failed before any irreversible
	// step.
	OperationAttemptOutcomeFailedClean OperationAttemptOutcome = "FailedClean"
	// OperationAttemptOutcomeFailedDirty: it failed after an irreversible
	// step began; something may have happened. The VM is held.
	OperationAttemptOutcomeFailedDirty OperationAttemptOutcome = "FailedDirty"
	// OperationAttemptOutcomeRetired: it provably never started and never
	// will.
	OperationAttemptOutcomeRetired OperationAttemptOutcome = "Retired"
	// OperationAttemptOutcomeCancelled: it was cancelled before any
	// irreversible step.
	OperationAttemptOutcomeCancelled OperationAttemptOutcome = "Cancelled"
	// OperationAttemptOutcomeRejected: the host refused its first delivery
	// before accepting it, with a reason that proves it was not performed.
	OperationAttemptOutcomeRejected OperationAttemptOutcome = "Rejected"
	// OperationAttemptOutcomeSuperseded: a power or Reconfigure attempt that
	// was held (its outcome cannot be learned) when the VM was deleted, ended
	// by the operator so the VM's Delete could be sent. What it did on the
	// host is unknown; its intent Secret is kept as evidence while the VM
	// exists.
	OperationAttemptOutcomeSuperseded OperationAttemptOutcome = "Superseded"
)

// OperationAttempt is the operator's durable record of one attempt of one
// operation on a VirtualMachine, for a Provider that requires operation
// identity. The operator writes it, through the status subresource with
// preconditions on the entries it read, before it first sends the
// operation; a re-send of the same attempt reuses every field.
type OperationAttempt struct {
	// Kind is the operation.
	Kind OperationAttemptKind `json:"kind"`

	// Attempt counts the attempts of this kind for the VM, from 1.
	// +kubebuilder:validation:Minimum=1
	Attempt int64 `json:"attempt"`

	// OpID is the attempt's random identifier, 32 lowercase hexadecimal
	// characters. It names the Secret that holds the attempt's request.
	// +kubebuilder:validation:Pattern=`^[0-9a-f]{32}$`
	OpID string `json:"opID"`

	// BindingID is the identifier of the VM's placement the attempt was
	// issued for (status.placement.bindingID).
	// +optional
	// +kubebuilder:validation:Pattern=`^[0-9a-f]{32}$`
	BindingID string `json:"bindingID,omitempty"`

	// HostID is the Host the attempt was sent to.
	// +optional
	// +kubebuilder:validation:MaxLength=253
	HostID string `json:"hostID,omitempty"`

	// Phase is where the attempt stands.
	Phase OperationAttemptPhase `json:"phase"`

	// Outcome is the attempt's outcome, once Terminal.
	// +optional
	Outcome OperationAttemptOutcome `json:"outcome,omitempty"`

	// OutcomeReason is the Provider's reason code for a non-successful
	// outcome, for operators.
	// +optional
	// +kubebuilder:validation:MaxLength=128
	OutcomeReason string `json:"outcomeReason,omitempty"`

	// TaskRef is the Provider's task reference of an attempt it runs
	// asynchronously.
	// +optional
	// +kubebuilder:validation:MaxLength=1024
	TaskRef string `json:"taskRef,omitempty"`

	// TaskTag binds TaskRef to this attempt: an HMAC-SHA256 tag (64 lowercase
	// hexadecimal characters) the operator computes over the attempt's opID,
	// kind, attempt, the VM's UID, TaskRef, Honest and RestartRequired with a
	// key that never leaves the operator. A task reference whose tag does not verify, or that another
	// entry also names, is never polled or used to confirm an outcome.
	// +optional
	// +kubebuilder:validation:Pattern=`^[0-9a-f]{64}$`
	TaskTag string `json:"taskTag,omitempty"`

	// Honest records, for a Reconfigure answered with a task, that the
	// answer carried the honest-result marker. Covered by TaskTag.
	// +optional
	Honest bool `json:"honest,omitempty"`

	// RestartRequired records, for a Reconfigure answered with a task, that
	// the answer said the change applies at the next power cycle. Covered by
	// TaskTag.
	// +optional
	RestartRequired bool `json:"restartRequired,omitempty"`

	// ID is the provider's VM identifier an asynchronous Create answered,
	// recorded with phase Sent; it becomes status.id once the attempt
	// Succeeded.
	// +optional
	// +kubebuilder:validation:MaxLength=1024
	ID string `json:"id,omitempty"`

	// Receipt is the host agent's receipt for the attempt: where in its
	// operation store the agent accepted it. A mirror of a signed receipt
	// the operator verified, bound to the attempt by ReceiptTag. Written
	// only by development-build managers with a host ledger; it can only
	// make a re-send of the attempt more cautious, never let one through.
	// +optional
	Receipt *OperationAttemptReceipt `json:"receipt,omitempty"`

	// LedgerGeneration is, for display only, the generation of the host's
	// ledger the attempt was prepared under; the value the operator acts on
	// is the one covered by the attempt's authenticated intent, never this
	// field. Written only by development-build managers with a host
	// ledger.
	// +optional
	// +kubebuilder:validation:Minimum=1
	LedgerGeneration int64 `json:"ledgerGeneration,omitempty"`

	// LastTransitionTime is when the attempt last changed phase.
	LastTransitionTime metav1.Time `json:"lastTransitionTime"`
}

// OperationAttemptReceiptTagContext is the domain-separation prefix of the
// message an OperationAttemptReceipt's ReceiptTag covers: an HMAC-SHA256 tag
// under an operator key, so a receipt copied onto another attempt, or edited,
// does not verify. Computed and verified only by development-build
// managers with a host ledger.
const OperationAttemptReceiptTagContext = "virtrigaud.io/operation-receipt/v1\x00"

// OperationAttemptReceipt records where the host's agent accepted an
// operation attempt: the store, the position (sequence number and chain head)
// and the attestation session it answered in. Every value is a public
// identifier or digest, never key material. Written only by
// development-build managers with a host ledger.
type OperationAttemptReceipt struct {
	// StoreID identifies the agent's operation store: 32 lowercase
	// hexadecimal characters.
	// +kubebuilder:validation:Pattern=`^[0-9a-f]{32}$`
	// +kubebuilder:validation:MaxLength=32
	StoreID string `json:"storeID"`

	// Seq is the store's sequence number at which the agent accepted the
	// operation.
	// +kubebuilder:validation:Minimum=1
	Seq int64 `json:"seq"`

	// Head is the store's chain head at Seq: the SHA-256 digest, as 64
	// lowercase hexadecimal characters.
	// +kubebuilder:validation:Pattern=`^[0-9a-f]{64}$`
	// +kubebuilder:validation:MaxLength=64
	Head string `json:"head"`

	// AttestationID identifies the attestation session the agent accepted
	// the operation in: 32 lowercase hexadecimal characters.
	// +kubebuilder:validation:Pattern=`^[0-9a-f]{32}$`
	// +kubebuilder:validation:MaxLength=32
	AttestationID string `json:"attestationID"`

	// ReceiptTag binds the receipt to its attempt: an HMAC-SHA256 tag (64
	// lowercase hexadecimal characters) under an operator key, over a message
	// that starts with the domain-separation prefix
	// "virtrigaud.io/operation-receipt/v1" and a zero byte. A receipt whose
	// tag does not verify is never trusted.
	// +kubebuilder:validation:Pattern=`^[0-9a-f]{64}$`
	// +kubebuilder:validation:MaxLength=64
	ReceiptTag string `json:"receiptTag"`
}

// BoundProviderRef identifies the Provider object a VirtualMachine is bound
// through (status.boundProvider). It is written only by the operator.
type BoundProviderRef struct {
	// Namespace of the Provider.
	// +kubebuilder:validation:MaxLength=63
	Namespace string `json:"namespace"`

	// Name of the Provider.
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`

	// UID of the Provider object at bind time. Empty when it was not known
	// (never for a VM bound by this operator version). A Provider deleted and
	// re-created under the same name has a new UID and is not accepted in its
	// place.
	// +optional
	// +kubebuilder:validation:MaxLength=128
	UID string `json:"uid,omitempty"`
}

// PlacementStatus is the operator scheduler's binding for a VM on a clustered
// provider: the durable record of which HostPool host runs the VM, plus the
// decision trace. Host is written only after the provider confirms placement
// (create success), so it never claims a host the provider has not accepted the
// VM on; PendingHost records, separately, the host an unconfirmed Create is
// aimed at.
type PlacementStatus struct {
	// Host is the Host (CR name) this VM is bound to run on — the durable
	// placement record. Written only after the provider confirms.
	// Every per-VM provider call for the VM is routed to this host.
	// +optional
	Host string `json:"host,omitempty"`

	// PendingHost is the Host (CR name) an in-flight, not yet confirmed Create is
	// aimed at. The operator writes it, with Pool,
	// through a resourceVersion-checked status update BEFORE calling Create, so
	// a retry after a lost write or a Create that ran past its deadline lands on
	// the SAME host instead of being scheduled onto another one (which could
	// leave a second domain of the same name behind). When Create succeeds it is
	// moved into Host and cleared. It is used only to route the Create retry and
	// the finalizer's owner-checked cleanup; it is never a binding. An
	// administrator may clear it to release a VM whose pending host is gone for
	// good (the operator never re-schedules such a VM on its own).
	// +optional
	PendingHost string `json:"pendingHost,omitempty"`

	// ExcludedHosts are Hosts (CR names) the scheduler must not choose for this
	// VM. A Host is added when a Create on
	// it was refused with a name conflict (ALREADY_EXISTS: a same-named domain
	// this VM does not own is there), which proves this VM has no domain on it
	// and that this attempt created nothing there (an earlier failed attempt
	// may have left disk or cloud-init files, which no owner-checked cleanup
	// could remove either); its pendingHost is then cleared and the VM is
	// re-scheduled onto another Host. The list is bounded (the oldest entry is
	// dropped when it is full) and is cleared when the VM is bound. If every
	// candidate Host is
	// excluded the VM stays unplaced (Placed=False/AllHostsExcluded) until an
	// administrator resolves the name conflicts and clears this list.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=16
	// +kubebuilder:validation:items:MaxLength=253
	ExcludedHosts []string `json:"excludedHosts,omitempty"`

	// PendingResources is the size the scheduler admitted a pending Create at.
	// The operator writes
	// it with PendingHost, in the same checked status update, and clears it when
	// the VM is bound or the pending host is released. While a create is
	// pending, the VM counts at this size against its host's capacity, and a
	// retry of the Create whose size has grown beyond it (its VMClass was
	// changed in the meantime) is not sent.
	// +optional
	PendingResources *PlacementResources `json:"pendingResources,omitempty"`

	// MemoryCeilingMiB is the memory the VM's domain may reach on its host
	// beyond its current allocation, recorded when its create was scheduled: the
	// balloon maximum provisioned for a VMClass with memory hot-add (4× the
	// initial memory), or 0 when none was provisioned. A guest can deflate its balloon up to it, so
	// the clustered accounting counts the VM's memory at the larger of this and
	// its current size. It is kept when the VM is bound. Unset means unknown (a
	// VM scheduled by an older manager): the VMClass's hot-add setting is used
	// until the VM's first Describe reports its domain's actual memory maximum,
	// which is then recorded once. A recorded value is raised when the
	// provider reports more, and lowered when it reports less (after a
	// confirmed memory shrink). At most the VMClass memory maximum (100 TiB).
	// +optional
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=104857600
	MemoryCeilingMiB *int64 `json:"memoryCeilingMiB,omitempty"`

	// ResizeReservation is the footprint (vCPUs, and memory including any
	// memory ceiling) a clustered resize of this VM was admitted at (ADR-0007
	// Addendum A, A5 durable resize reservation). The operator writes it
	// through a resourceVersion-checked status update BEFORE it sends the
	// Reconfigure, and the clustered accounting counts the VM at the larger of
	// it and its applied size, per resource, for as long as it is set. It is
	// never lowered while set, and it is cleared only once the VM's provider
	// has confirmed the applied size and that size is recorded in
	// currentResources and memoryCeilingMiB. Unset on single-host Providers
	// and when no resize is outstanding.
	// +optional
	ResizeReservation *PlacementResources `json:"resizeReservation,omitempty"`

	// Pool is the HostPool the VM was scheduled into.
	// +optional
	Pool string `json:"pool,omitempty"`

	// LastScheduledTime is when the scheduler last (re)bound this VM to Host.
	// +optional
	LastScheduledTime *metav1.Time `json:"lastScheduledTime,omitempty"`

	// Reason records why this host was chosen — the scheduler's decision trace
	// (e.g. the winning score or the constraint that narrowed the candidates).
	// +optional
	Reason string `json:"reason,omitempty"`

	// BindingID identifies this placement of the VM for a Provider that
	// requires operation identity (development builds only): 32 random
	// lowercase hexadecimal characters, drawn when the VM's first Create
	// attempt on its host is recorded, unchanged by re-sends. Never written
	// for any other Provider.
	// +optional
	// +kubebuilder:validation:Pattern=`^[0-9a-f]{32}$`
	BindingID string `json:"bindingID,omitempty"`
}

// PlacementResources is a CPU/memory size recorded by the clustered scheduler
// (status.placement.pendingResources and status.placement.resizeReservation).
type PlacementResources struct {
	// CPU is the number of vCPUs (at most the VMClass maximum, 128).
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=128
	CPU int32 `json:"cpu"`

	// MemoryMiB is the memory in MiB (at most the VMClass maximum, 100 TiB).
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=104857600
	MemoryMiB int64 `json:"memoryMiB"`
}

// VirtualMachinePhase represents the phase of a VM
// +kubebuilder:validation:Enum=Pending;Provisioning;Running;Stopped;Reconfiguring;Deleting;Failed
type VirtualMachinePhase string

const (
	// VirtualMachinePhasePending indicates the VM is waiting to be processed
	VirtualMachinePhasePending VirtualMachinePhase = "Pending"
	// VirtualMachinePhaseProvisioning indicates the VM is being created
	VirtualMachinePhaseProvisioning VirtualMachinePhase = "Provisioning"
	// VirtualMachinePhaseRunning indicates the VM is running
	VirtualMachinePhaseRunning VirtualMachinePhase = "Running"
	// VirtualMachinePhaseStopped indicates the VM is stopped
	VirtualMachinePhaseStopped VirtualMachinePhase = "Stopped"
	// VirtualMachinePhaseReconfiguring indicates the VM is being reconfigured
	VirtualMachinePhaseReconfiguring VirtualMachinePhase = "Reconfiguring"
	// VirtualMachinePhaseDeleting indicates the VM is being deleted
	VirtualMachinePhaseDeleting VirtualMachinePhase = "Deleting"
	// VirtualMachinePhaseFailed indicates the VM is in a failed state
	VirtualMachinePhaseFailed VirtualMachinePhase = "Failed"
)

// VMSnapshotInfo provides information about a VM snapshot
type VMSnapshotInfo struct {
	// ID is the provider-specific snapshot identifier
	ID string `json:"id"`

	// Name is the snapshot name
	Name string `json:"name"`

	// CreationTime is when the snapshot was created
	CreationTime metav1.Time `json:"creationTime"`

	// Description provides additional context
	// +optional
	Description string `json:"description,omitempty"`

	// SizeBytes is the size of the snapshot
	// +optional
	SizeBytes *int64 `json:"sizeBytes,omitempty"`

	// HasMemory indicates if memory state is included
	// +optional
	HasMemory bool `json:"hasMemory,omitempty"`
}

// LocalObjectReference represents a reference to an object in the same namespace
type LocalObjectReference struct {
	// Name of the referenced object
	// +kubebuilder:validation:Pattern="^[a-z0-9]([-a-z0-9]*[a-z0-9])?$"
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`
}

// ObjectRef represents a reference to another object
type ObjectRef struct {
	// Name of the referenced object
	// +kubebuilder:validation:Pattern="^[a-z0-9]([-a-z0-9]*[a-z0-9])?$"
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`

	// Namespace of the referenced object (defaults to current namespace)
	// +optional
	// +kubebuilder:validation:Pattern="^[a-z0-9]([-a-z0-9]*[a-z0-9])?$"
	// +kubebuilder:validation:MaxLength=63
	Namespace string `json:"namespace,omitempty"`
}

// VMNetworkRef represents a reference to a network attachment
type VMNetworkRef struct {
	// Name is the name of this network attachment
	// +kubebuilder:validation:Pattern="^[a-z0-9]([-a-z0-9]*[a-z0-9])?$"
	// +kubebuilder:validation:MaxLength=63
	Name string `json:"name"`

	// NetworkRef references the VMNetworkAttachment (optional)
	// When not specified, the template's pre-configured network adapter is used.
	// +optional
	NetworkRef *ObjectRef `json:"networkRef,omitempty"`

	// IPAddress specifies a static IP address (optional)
	// +optional
	// +kubebuilder:validation:Pattern="^((25[0-5]|2[0-4][0-9]|[01]?[0-9][0-9]?)\\.){3}(25[0-5]|2[0-4][0-9]|[01]?[0-9][0-9]?)$"
	IPAddress string `json:"ipAddress,omitempty"`

	// Prefix specifies the network prefix length (e.g., 24 for /24)
	// +optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=32
	Prefix int32 `json:"prefix,omitempty"`

	// Gateway specifies the default gateway IP address
	// +optional
	// +kubebuilder:validation:Pattern="^((25[0-5]|2[0-4][0-9]|[01]?[0-9][0-9]?)\\.){3}(25[0-5]|2[0-4][0-9]|[01]?[0-9][0-9]?)$"
	Gateway string `json:"gateway,omitempty"`

	// DNS specifies DNS server IP addresses (comma-separated)
	// +optional
	DNS string `json:"dns,omitempty"`

	// MACAddress specifies a static MAC address (optional). Accepted but not acted
	// on in this release: it is not sent to the provider.
	// +optional
	// +kubebuilder:validation:Pattern="^([0-9A-Fa-f]{2}[:-]){5}([0-9A-Fa-f]{2})$"
	MACAddress string `json:"macAddress,omitempty"`
}

// DiskSpec defines a disk configuration
type DiskSpec struct {
	// Name is the disk identifier
	// +kubebuilder:validation:Pattern="^[a-z0-9]([-a-z0-9]*[a-z0-9])?$"
	// +kubebuilder:validation:MaxLength=63
	Name string `json:"name"`

	// SizeGiB is the size of the disk in GiB
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65536
	SizeGiB int32 `json:"sizeGiB"`

	// Type specifies the disk type (provider-specific)
	// +optional
	// +kubebuilder:default="thin"
	// +kubebuilder:validation:Enum=thin;thick;eagerzeroedthick;ssd;hdd
	Type string `json:"type,omitempty"`

	// ExpandPolicy defines how the disk can be expanded. Accepted but not acted on
	// in this release: it is not sent to the provider.
	// +optional
	// +kubebuilder:default="Offline"
	// +kubebuilder:validation:Enum=Online;Offline
	ExpandPolicy string `json:"expandPolicy,omitempty"`

	// StorageClass specifies the storage class (optional). Accepted but not acted
	// on in this release: it is not sent to the provider.
	// +optional
	StorageClass string `json:"storageClass,omitempty"`

	// SCSI specifies SCSI controller configuration (vSphere only). Accepted but not
	// acted on in this release: the manager sends only the disk's name, sizeGiB
	// and type to the provider.
	// +optional
	SCSI *SCSIControllerSpec `json:"scsi,omitempty"`
}

// SCSIControllerSpec defines SCSI controller configuration for vSphere.
// Accepted but not acted on in this release.
type SCSIControllerSpec struct {
	// Controller specifies the SCSI controller bus number (0-3)
	// If not specified, uses the first available controller
	// +optional
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=3
	Controller *int32 `json:"controller,omitempty"`

	// SharedBus specifies the SCSI bus sharing mode
	// +optional
	// +kubebuilder:default="noSharing"
	// +kubebuilder:validation:Enum=noSharing;virtualSharing;physicalSharing
	SharedBus string `json:"sharedBus,omitempty"`

	// ControllerType specifies the SCSI controller type
	// +optional
	// +kubebuilder:default="pvscsi"
	// +kubebuilder:validation:Enum=lsilogic;buslogic;lsilogic-sas;pvscsi
	ControllerType string `json:"controllerType,omitempty"`
}

// ImportedDiskRef references a disk that was imported via migration or other means.
// This allows VMs to be created from pre-existing disk images rather than templates.
//
// DiskID may be empty only while MigrationRef is set: the target
// VirtualMachine a VMMigration into a clustered Provider creates BEFORE its
// import. Such a VM is placed but never
// created ("waiting for import") until the migration records the landed disk
// in DiskID, Path and Format.
// +kubebuilder:validation:XValidation:rule="size(self.diskID) > 0 || has(self.migrationRef)",message="importedDisk.diskID may be empty only while importedDisk.migrationRef names the VMMigration that imports the disk"
type ImportedDiskRef struct {
	// DiskID is the provider-specific disk identifier.
	// For libvirt, this is typically the volume name. Empty only on a
	// migration's target VirtualMachine that waits for its import
	// (MigrationRef set).
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MaxLength=253
	DiskID string `json:"diskID"`

	// Path is the optional disk path on the provider (e.g., /var/lib/libvirt/images/disk.qcow2).
	// If not specified, the provider will determine the path based on DiskID.
	// +optional
	Path string `json:"path,omitempty"`

	// Format specifies the disk format (qcow2, vmdk, raw, etc.).
	// +optional
	// +kubebuilder:default="qcow2"
	// +kubebuilder:validation:Enum=qcow2;vmdk;raw;vdi;vhdx
	Format string `json:"format,omitempty"`

	// Source indicates where the disk came from.
	// +optional
	// +kubebuilder:validation:Enum=migration;clone;import;snapshot;manual
	Source string `json:"source,omitempty"`

	// MigrationRef references the VMMigration that imported this disk.
	// This provides traceability and audit trail for migrated disks.
	// +optional
	MigrationRef *LocalObjectReference `json:"migrationRef,omitempty"`

	// SizeGiB specifies the expected disk size in GiB.
	// Used for validation and capacity planning.
	// +optional
	// +kubebuilder:validation:Minimum=1
	SizeGiB int32 `json:"sizeGiB,omitempty"`
}

// UserData defines cloud-init configuration
type UserData struct {
	// CloudInit contains cloud-init configuration
	// +optional
	CloudInit *CloudInit `json:"cloudInit,omitempty"`

	// Ignition contains Ignition configuration for CoreOS/RHEL. Accepted but not
	// acted on in this release: only cloudInit is sent to the provider.
	// +optional
	Ignition *Ignition `json:"ignition,omitempty"`
}

// CloudInit defines cloud-init configuration
type CloudInit struct {
	// Inline contains inline cloud-init data
	// +optional
	Inline string `json:"inline,omitempty"`

	// SecretRef references a Secret containing cloud-init data
	// +optional
	SecretRef *LocalObjectReference `json:"secretRef,omitempty"`
}

// MetaData defines cloud-init metadata configuration
type MetaData struct {
	// CloudInit contains cloud-init metadata configuration
	// +optional
	CloudInit *CloudInitMetaData `json:"cloudInit,omitempty"`
}

// CloudInitMetaData defines cloud-init metadata configuration
type CloudInitMetaData struct {
	// Inline contains inline cloud-init metadata in YAML format
	// +optional
	Inline string `json:"inline,omitempty"`

	// SecretRef references a Secret containing cloud-init metadata
	// +optional
	SecretRef *LocalObjectReference `json:"secretRef,omitempty"`
}

// Ignition defines Ignition configuration. Accepted but not acted on in this
// release.
type Ignition struct {
	// Inline contains inline Ignition data
	// +optional
	Inline string `json:"inline,omitempty"`

	// SecretRef references a Secret containing Ignition data
	// +optional
	SecretRef *LocalObjectReference `json:"secretRef,omitempty"`
}

// Placement provides hints for VM placement. See VirtualMachineSpec.Placement
// for which fields are used.
type Placement struct {
	// Cluster specifies the target cluster
	// +optional
	Cluster string `json:"cluster,omitempty"`

	// Host specifies the target host. Accepted but not acted on in this release.
	// +optional
	Host string `json:"host,omitempty"`

	// Datastore specifies the target datastore.
	// Mutually exclusive with StoragePod; Datastore takes precedence if both are set.
	// +optional
	Datastore string `json:"datastore,omitempty"`

	// StoragePod specifies a vSphere Datastore Cluster (StoragePod) to use for automatic
	// datastore selection. The provider will pick the datastore within the cluster that
	// has the most free space. Ignored when Datastore is also set.
	// +optional
	StoragePod string `json:"storagePod,omitempty"`

	// Folder specifies the target folder
	// +optional
	Folder string `json:"folder,omitempty"`

	// ResourcePool specifies the target resource pool. Accepted but not acted on
	// in this release.
	// +optional
	ResourcePool string `json:"resourcePool,omitempty"`
}

// VM condition types
const (
	// VirtualMachineConditionReady indicates whether the VM is ready
	VirtualMachineConditionReady = "Ready"
	// VirtualMachineConditionProvisioning indicates whether the VM is being provisioned
	VirtualMachineConditionProvisioning = "Provisioning"
	// VirtualMachineConditionReconfiguring indicates whether the VM is being reconfigured
	VirtualMachineConditionReconfiguring = "Reconfiguring"
	// VirtualMachineConditionDeleting indicates whether the VM is being deleted
	VirtualMachineConditionDeleting = "Deleting"
	// VirtualMachineConditionSnapshotReverted reports the revert
	// spec.snapshot.revertToRef requests: True (reason Reverted) once the
	// provider confirmed it, False with the reason it waits or failed
	// otherwise. Absent while spec.snapshot.revertToRef is unset. While it is
	// False, Ready is False with the same reason.
	VirtualMachineConditionSnapshotReverted = "SnapshotReverted"
)

// SnapshotReverted condition reasons.
const (
	// SnapshotRevertReasonWaitingForPowerOff: the VM is not powered off, or
	// spec.powerState is On; set spec.powerState: Off.
	SnapshotRevertReasonWaitingForPowerOff = "WaitingForPowerOff"
	// SnapshotRevertReasonSnapshotNotFound: no VMSnapshot of that name in the
	// VM's namespace.
	SnapshotRevertReasonSnapshotNotFound = "SnapshotNotFound"
	// SnapshotRevertReasonSnapshotNotReady: the VMSnapshot is not Ready, has
	// no provider snapshot id, or is being deleted.
	SnapshotRevertReasonSnapshotNotReady = "SnapshotNotReady"
	// SnapshotRevertReasonSnapshotForAnotherVM: the VMSnapshot was not taken
	// of this VM (another spec.vmRef, another VM UID or Provider), or that
	// cannot be proven.
	SnapshotRevertReasonSnapshotForAnotherVM = "SnapshotForAnotherVM"
	// SnapshotRevertReasonUnsupported: the Provider reports no snapshot
	// support, or does not implement SnapshotRevert.
	SnapshotRevertReasonUnsupported = VMSnapshotReasonUnsupported
	// SnapshotRevertReasonReverting: the revert was sent and its outcome is
	// not known yet.
	SnapshotRevertReasonReverting = "Reverting"
	// SnapshotRevertReasonReverted: the provider confirmed the revert.
	SnapshotRevertReasonReverted = "Reverted"
	// SnapshotRevertReasonRevertFailed: the provider refused or failed the
	// revert; remove spec.snapshot.revertToRef and set it again to retry.
	SnapshotRevertReasonRevertFailed = "RevertFailed"
	// SnapshotRevertReasonNotPerformed: the provider answered that it did not
	// perform the revert (nothing was changed, e.g. a check on the host could
	// not run); it is sent again after a backoff while the VM stays powered
	// off.
	SnapshotRevertReasonNotPerformed = "RevertNotPerformed"
)

//+kubebuilder:object:root=true
//+kubebuilder:subresource:status
//+kubebuilder:subresource:scale:specpath=.spec.replicas,statuspath=.status.replicas
//+kubebuilder:resource:shortName=vm
//+kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
//+kubebuilder:printcolumn:name="Provider",type=string,JSONPath=`.spec.providerRef.name`
//+kubebuilder:printcolumn:name="Class",type=string,JSONPath=`.spec.classRef.name`
//+kubebuilder:printcolumn:name="Image",type=string,JSONPath=`.spec.imageRef.name`
//+kubebuilder:printcolumn:name="IPs",type=string,JSONPath=`.status.ips[*]`
//+kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
//+kubebuilder:storageversion

// VirtualMachine is the Schema for the virtualmachines API.
//
// spec.providerRef is locked once the VM is bound (status.id or
// status.placement.pendingHost set in the STORED object). The rule below is a
// transition rule, evaluated only on update; it lives on the root so it can
// read the stored status. With the status subresource enabled, a main-resource
// update is validated against the stored status and a status update carries
// the stored spec, so neither path can unlock or change it. providerRef is
// compared as a whole: an unset namespace equals only an unset namespace (an
// explicit "" is rejected by the ObjectRef pattern), so unset -> explicit is a
// change. (A per-field comparison through conditional expressions exceeds the
// apiserver's static CEL cost budget; whole-object equality does not.)
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.status) || ((!has(oldSelf.status.id) || size(oldSelf.status.id) == 0) && (!has(oldSelf.status.placement) || !has(oldSelf.status.placement.pendingHost) || size(oldSelf.status.placement.pendingHost) == 0)) || (has(self.spec) && has(oldSelf.spec) && self.spec.providerRef == oldSelf.spec.providerRef)",message="spec.providerRef is immutable once the VirtualMachine is bound (status.id or status.placement.pendingHost is set); to stop managing the VM without destroying it, annotate it virtrigaud.io/orphan-on-delete=true and delete it",fieldPath=".spec.providerRef"
//
// spec.classRef and spec.resources are locked while a clustered create is
// pending: status.placement.pendingHost set and status.id still empty in the
// STORED object. The scheduler admitted the VM at that size and every other
// schedule counts the pending VM at it, so its owner must not grow it before
// the create lands.
// Once the VM is created, its size is counted from status.currentResources and
// a resize-up is admitted against the host's capacity instead. A transition
// rule on the root, like the providerRef rule above; both are compared as
// whole objects.
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.status) || !has(oldSelf.status.placement) || !has(oldSelf.status.placement.pendingHost) || size(oldSelf.status.placement.pendingHost) == 0 || (has(oldSelf.status.id) && size(oldSelf.status.id) > 0) || (has(self.spec) && has(oldSelf.spec) && self.spec.classRef == oldSelf.spec.classRef && has(self.spec.resources) == has(oldSelf.spec.resources) && (!has(self.spec.resources) || self.spec.resources == oldSelf.spec.resources))",message="spec.classRef and spec.resources are immutable while a clustered create is pending (status.placement.pendingHost is set and status.id is empty): the VM was scheduled at this size; change them once the VM is created",fieldPath=".spec"
type VirtualMachine struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   VirtualMachineSpec   `json:"spec,omitempty"`
	Status VirtualMachineStatus `json:"status,omitempty"`
}

//+kubebuilder:object:root=true

// VirtualMachineList contains a list of VirtualMachine
type VirtualMachineList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []VirtualMachine `json:"items"`
}

func init() {
	SchemeBuilder.Register(&VirtualMachine{}, &VirtualMachineList{})
}
