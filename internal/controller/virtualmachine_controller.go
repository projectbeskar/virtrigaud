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

package controller

import (
	"context"
	stderrors "errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/singleflight"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	toolscache "k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/k8s"
	"github.com/projectbeskar/virtrigaud/internal/obs/logging"
	"github.com/projectbeskar/virtrigaud/internal/obs/metrics"
	"github.com/projectbeskar/virtrigaud/internal/operation"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
	"github.com/projectbeskar/virtrigaud/internal/scheduler"
	"github.com/projectbeskar/virtrigaud/internal/scheduler/assume"
)

// Reason labels used in metrics.RecordError calls for the VirtualMachine
// reconciler. Keep this taxonomy small and operationally meaningful — the
// `reason` label is cardinality-sensitive and drives operator alerting.
//
// Naming convention: kebab-case, prefix with the subsystem (`get-`, `deps-`,
// `provider-`, `remove-`). A new reason should describe WHAT went wrong, not
// WHICH return statement fired.
const (
	errReasonGetVM            = "get-vm"
	errReasonAddFinalizer     = "add-finalizer"
	errReasonRemoveFinalizer  = "remove-finalizer"
	errReasonDepsNotFound     = "deps-not-found"
	errReasonDepsError        = "deps-error"
	errReasonProviderResolve  = "provider-resolve"
	errReasonProviderDescribe = "provider-describe"
	errReasonProviderTask     = "provider-task-status"
	errReasonProviderDelete   = "provider-delete"
	errReasonImagePrepare     = "image-prepare"
	errReasonPlacement        = "placement"
	// errReasonPlacementAssumptionStale counts placement assumptions whose TTL
	// passed while their pendingHost write was unresolved: they keep counting,
	// and the informer cache lagging that long is worth investigating.
	errReasonPlacementAssumptionStale = "placement-assumption-stale"
	// errReasonProviderCreateRejected counts provider Create calls refused with
	// a NON-retryable error (Conflict / InvalidSpec) — notably a libvirt domain
	// name already taken by a domain this VirtualMachine does not own. A rising
	// count is a tenant-collision (or probing) signal worth alerting on.
	errReasonProviderCreateRejected = "provider-create-rejected"

	// errReasonProviderPower and errReasonProviderReconfigure count a
	// clustered VM's Power / Reconfigure that found its bound host unavailable
	// or the VM missing on it (ADR-0007 Addendum A, slice 2).
	errReasonProviderPower       = "provider-power"
	errReasonProviderReconfigure = "provider-reconfigure"
)

// vmCreateConflictRetryInterval is the requeue cadence after the provider
// refused Create with a Conflict (the provider-side name is taken by a VM this
// VirtualMachine does not own). Retrying cannot fix it — an operator must adopt
// or remove the colliding hypervisor VM, or rename this VirtualMachine — so it
// re-checks slowly instead of hammering the provider. Still bounded, so a
// collision resolved out-of-band is picked up without a manual nudge.
const vmCreateConflictRetryInterval = 2 * time.Minute

// vmCreateInvalidSpecRetryInterval is the re-check cadence of a VM refused as
// an invalid specification before any provider call (a VMClass value or a
// spec.resources override out of range), and the first wait after the
// provider refused a Create as InvalidSpec; a refused Create is then re-sent
// on a backoff (createRefusalRetryBase, virtualmachine_create_refusal.go). A
// spec edit re-triggers reconcile on its own; the moderate cadence avoids a
// tight loop while staying tolerant of providers that classify some transient
// failures as InvalidSpec.
const vmCreateInvalidSpecRetryInterval = 30 * time.Second

// Placement requeue cadences for the clustered-provider create path (ADR-0007 P1,
// D4). The VirtualMachine controller does NOT watch Host / HostPool /
// VMPlacementPolicy (that would amplify every host heartbeat into a reconcile of
// every VM), so a RequeueAfter is how a blocked VM retries once the admin fixes
// the pool or capacity frees up. Both are deliberately unhurried — not artificial
// tight loops — so a namespace of unschedulable VMs cannot storm the scheduler.
const (
	// placementConfigRetryInterval requeues a VM blocked by a misconfiguration
	// that only an admin edit resolves (no/multiple HostPools, a dangling
	// VMPlacementPolicy, or a malformed scheduler input).
	placementConfigRetryInterval = 30 * time.Second
	// placementUnschedulableRetryInterval requeues a VM the scheduler could not
	// place (no feasible host), which may become schedulable when capacity frees
	// up or a cordoned host returns.
	placementUnschedulableRetryInterval = 30 * time.Second
)

// clusterPlacement is the successful outcome of scheduling a VirtualMachine onto a
// clustered provider's HostPool (ADR-0007 P1, D4): the chosen host, the pool it
// was scheduled into, and the scheduler's decision trace. It is threaded from the
// scheduler call to the post-Create binding write so status.placement is recorded
// ONLY after the provider confirms the VM (honesty-first, D3).
type clusterPlacement struct {
	hostID   string
	poolName string
	reason   string
	// resources is the size the scheduler admitted the VM at, recorded as
	// status.placement.pendingResources with the pending host.
	resources scheduler.ResourceRequest
	// memoryCeilingMiB is the balloon ceiling the Create provisions (0: none),
	// recorded as status.placement.memoryCeilingMiB.
	memoryCeilingMiB int64
	// assumeToken is the token of the assumption that reserves this placement
	// (assume.Cache); the pendingHost write is sent only while it is still the
	// VM's assumption.
	assumeToken uint64
}

// Clustered-VM lifecycle cadences (ADR-0007 Addendum A). Each is deliberately
// unhurried: the state it waits on changes on the order of minutes and needs a
// host to come back or an administrator to act, so a tight loop would only load
// the provider (no reconcile storms).
const (
	// placementUnboundRetryInterval re-checks a clustered VM that has a provider
	// id but no confirmed host binding (Placed=False/Unbound). No per-VM call is
	// sent while it waits.
	placementUnboundRetryInterval = 30 * time.Second
	// vmMissingOnHostRetryInterval re-describes a clustered VM whose bound host
	// reports it missing (A4). It is never re-created; the re-check only notices
	// an administrator restoring the domain.
	vmMissingOnHostRetryInterval = 2 * time.Minute
	// routedOpNotSupportedRetryInterval re-checks a clustered VM whose provider
	// answers a routed per-VM call (Describe, Power, Reconfigure) with
	// Unimplemented — e.g. a manager on this version talking to an older
	// clustered provider image that does not route the RPC yet — so the
	// unsupported call is not hammered every few seconds (routedCallRetryAfter).
	routedOpNotSupportedRetryInterval = 2 * time.Minute
	// boundHostUnavailableRetryInterval re-checks a clustered VM whose bound
	// host is unknown, draining or unreachable (a host-scoped Unavailable on
	// Describe, Power or Reconfigure). A dead host must not turn every VM on it
	// into a 5s poll.
	boundHostUnavailableRetryInterval = 30 * time.Second
	// createConflictRescheduleInterval re-schedules a clustered VM whose Create
	// was refused on its pending host with a name conflict (the host is then
	// excluded for this VM). Each conflict removes one candidate host, so the
	// retries are bounded by the pool size; when every candidate is excluded the
	// VM waits on vmCreateConflictRetryInterval instead.
	createConflictRescheduleInterval = 5 * time.Second
)

// forceDeleteAnnotation, when set to "true" on a VirtualMachine, lets the
// finalizer be removed even if the provider Delete keeps failing. It is the
// operator escape hatch for a permanently-unreachable provider; by default a
// failed Delete retains the finalizer and retries so the hypervisor VM is never
// silently orphaned.
const forceDeleteAnnotation = "virtrigaud.io/force-delete"

// eventReasonOrphaned is the event reason recorded when a VirtualMachine is
// deleted with the orphan-on-delete annotation (the hypervisor VM is detached,
// not destroyed).
const eventReasonOrphaned = "Orphaned"

// vmDeleteRetryInterval is the requeue cadence while a provider Delete keeps
// failing (finalizer retained until it succeeds or force-delete is set).
const vmDeleteRetryInterval = 15 * time.Second

// vmDeleteBlockedRetryInterval is the requeue cadence while the provider
// refuses a Delete because other VMs on the hypervisor depend on this one (a
// Conflict, e.g. a libvirt linked clone backed by its disk). The refusal holds
// until those VMs are deleted, and each check scans the host, so it is
// re-checked less often than a failing Delete is retried.
const vmDeleteBlockedRetryInterval = time.Minute

// eventReasonDeleteBlocked is the event reason recorded when the provider
// refuses to delete a VM that other VMs depend on.
const eventReasonDeleteBlocked = k8s.ReasonDeleteBlocked

// providerErrorRetryInterval is the requeue cadence after a provider Create /
// image-prepare failure that may be transient (host unreachable, task error).
const providerErrorRetryInterval = 5 * time.Second

// createdDescribeFallback is the requeue after a successful clustered Create.
// The status write recording its id normally starts the first Describe at
// once (createRecorded); this requeue covers that write failing, so the VM is
// still re-checked at the historical cadence.
const createdDescribeFallback = 5 * time.Second

// providerFailureOutcome classifies a provider Create / image-prepare error into
// the VM condition reason and requeue cadence: a non-retryable InvalidSpec
// rejection (e.g. a libvirt image path outside the allowed image directories)
// surfaces as ValidationError on the vmCreateInvalidSpecRetryInterval recheck,
// which also picks up a corrected VMImage (the VM controller does not watch
// VMImage); anything else stays a ProviderError retried on the normal cadence.
func providerFailureOutcome(err error) (reason string, requeueAfter time.Duration) {
	if contracts.IsInvalidSpec(err) {
		return k8s.ReasonValidationError, vmCreateInvalidSpecRetryInterval
	}
	return k8s.ReasonProviderError, providerErrorRetryInterval
}

// providerErrorMessage renders err for a status condition. For a categorized
// provider error it uses the message alone, dropping the "(caused by: rpc
// error: ...)" suffix that repeats the same text; anything else renders as-is.
// Provider messages carry only request-derived values (never credentials).
func providerErrorMessage(err error) string {
	var pe *contracts.ProviderError
	if stderrors.As(err, &pe) && pe.Message != "" {
		return pe.Message
	}
	return err.Error()
}

// providerRuntimeState returns provider's runtime phase and endpoint, for the
// log; both are empty while the Provider controller has not recorded a
// status.runtime yet (a new Provider), which must not panic the VM reconcile.
func providerRuntimeState(provider *infravirtrigaudiov1beta1.Provider) (phase, endpoint string) {
	if provider == nil || provider.Status.Runtime == nil {
		return "", ""
	}
	return string(provider.Status.Runtime.Phase), provider.Status.Runtime.Endpoint
}

// hasForceDeleteAnnotation reports whether the VM carries the force-delete
// escape-hatch annotation set to "true".
func hasForceDeleteAnnotation(vm *infravirtrigaudiov1beta1.VirtualMachine) bool {
	return vm.Annotations[forceDeleteAnnotation] == "true"
}

// ProviderResolver resolves Provider resources to provider implementations.
// Implemented by *remote.Resolver in production; can be mocked in tests.
type ProviderResolver interface {
	GetProvider(ctx context.Context, provider *infravirtrigaudiov1beta1.Provider) (contracts.Provider, error)
}

// VirtualMachineReconciler reconciles VirtualMachine objects against the
// Provider each one references.
type VirtualMachineReconciler struct {
	client.Client
	Scheme         *runtime.Scheme
	RemoteResolver ProviderResolver
	// APIReader reads straight from the API server, bypassing the informer
	// cache (the manager's GetAPIReader): a single-host VM is re-read through
	// it right before its Create (requestCreate), so a stale cached copy never
	// sends a second Create. Optional: nil uses the client.
	APIReader client.Reader
	// Recorder emits Kubernetes events on the VirtualMachine (e.g. an
	// orphan-on-delete detach, a provider reference mismatch). Optional: nil
	// disables events.
	Recorder record.EventRecorder
	// ImageCRDFeatures reports whether the installed VMImage CRD can record
	// per-Provider image prepare state; while it verifiably cannot, VM creates
	// that need an image prepare are held without calling the provider (see
	// EnsureImageOnProvider). *VMCRDFeatureChecker implements it. Optional:
	// nil skips the check.
	ImageCRDFeatures VMImageCRDFeatureReporter
	// MaxDiskSize is the administrator's disk-size ceiling (the manager's
	// --max-disk-size; nil for none), lowered per Provider by its
	// infra.virtrigaud.io/max-disk-size annotation: no disk above the limit
	// is created, and no disk is grown beyond it (disk_size_limit.go).
	MaxDiskSize *resource.Quantity

	// RebootRequestMaxAge is the manager's --reboot-request-max-age: a reboot
	// request (spec.rebootRequestedAt) older than this when it would be acted
	// on is recorded as RebootExpired, not applied. 0 sets no limit.
	RebootRequestMaxAge time.Duration

	// diskLimitWarned remembers, per VM UID, the message of the last
	// DiskSizeExceedsLimit Warning recorded for a Reconfigure whose disk growth
	// was withheld, so it is recorded once (warnDiskGrowthWithheld).
	diskLimitWarned sync.Map

	// imagePrepares de-duplicates concurrent image prepares of one VMImage
	// through one Provider object within this manager (prepareImageOnce).
	imagePrepares singleflight.Group
	// prepareBackoff paces the prepares sent again after a failed import or
	// an unconfirmed answer (EnsureImageOnProvider).
	prepareBackoff imagePrepareBackoff
	// placements is the assume cache of clustered placements chosen but not
	// yet visible in the informer cache (ADR-0007 Addendum A,
	// scheduler-accuracy amendment). It is created on first use
	// (placementAssumptions), so a manager with only single-host Providers
	// never has one. In-process state is correct: only the elected leader
	// runs this reconciler.
	placements atomic.Pointer[assume.Cache]
	// placementWrites holds, per VM UID, the placement of a pendingHost write
	// that failed ambiguously, so it can be sent again unchanged (with the same
	// precondition) instead of placing the VM anew
	// (resolveUnsettledPlacement). In-process state, like placements.
	placementWrites sync.Map
	// placementIndex is the VirtualMachine informer's indexer, read directly
	// by placement scans (placementReader); nil reads them through Client.
	placementIndex toolscache.Indexer
	// unschedulable paces the re-scheduling of clustered VMs no host can take.
	unschedulable unschedulableBackoff
	// reconfigureRetry paces re-sending a failed Reconfigure, per VM: from
	// providerErrorRetryInterval doubling to reconfigureRetryMaxInterval
	// (review H2). A Reconfigure that succeeds resets it.
	reconfigureRetry unschedulableBackoff
	// powerRetry paces re-sending a power operation whose task ended in
	// failure, per VM: from providerErrorRetryInterval doubling to
	// reconfigureRetryMaxInterval. A power operation that succeeds resets it.
	powerRetry unschedulableBackoff
	// rebootRetry paces re-sending a reboot the Provider proved it did not
	// perform, per VM (virtualmachine_reboot.go).
	rebootRetry unschedulableBackoff
	// revertNotPerformed paces re-sending a snapshot revert the provider
	// answered it did not perform, per VM and VMSnapshot
	// (snapshotRevertNotPerformedKey): from snapshotRevertNotPerformedRetryBase
	// doubling to snapshotRevertNotPerformedRetryMax. Any other answer resets
	// it. In memory: after a manager restart the persisted attempt time keeps
	// at least the base wait.
	revertNotPerformed unschedulableBackoff
	// createRefusals paces re-sending a Create the provider refused as an
	// invalid specification, per VM: from createRefusalRetryBase doubling to
	// createRefusalRetryMax, started again when anything the answer depends on
	// changes (virtualmachine_create_refusal.go). A created VM, or its
	// deletion, forgets it.
	createRefusals createRefusalBackoff
	// powerTasks maps a VM UID to the task its last power operation returned,
	// so a power task that ended in failure is recognised even when the
	// "Adjusting power state" marker is not on the VM (a real reconfigure's
	// condition was kept instead). In-process state, as the elected leader is
	// the only reconciler; after a restart only the marker identifies it.
	powerTasks sync.Map

	// identityRepeat counts, per VM and operation kind, the consecutive
	// power or Reconfigure attempts of a Provider that requires operation
	// identity that followed a success of the same kind within
	// repeatWindow (repeatStreakKey): the repeat gap doubles with it. In
	// memory only, like the other pacing records: a restart only shortens a
	// wait.
	identityRepeat sync.Map
	// preScheduleClean remembers, per VM UID and generation, a recent clean
	// answer of the pre-schedule uniqueness check (ADR-0007 A6.2, R4), so a
	// VM re-scheduled on its own backoff does not ask every host each time.
	preScheduleClean cleanCheckCache
	// clock returns the current time for the image-prepare backoff and stall
	// bounds; nil uses time.Now. Tests set it.
	clock func() time.Time
	// unsavedCreates holds, per VirtualMachine UID, the unsavedCreate of a
	// single-host Create the provider confirmed whose record could not be
	// written to the VM's status (recordCreatedVM). In-process state is
	// correct: only the elected leader runs this reconciler.
	unsavedCreates sync.Map
	// recordBackoff overrides defaultCreateRecordBackoff; nil uses it. Tests
	// set it.
	recordBackoff *wait.Backoff
	// deleteTasks holds, per VM UID, the deleteTaskRecord of a provider
	// Delete answered with an asynchronous task (virtualmachine_delete_task.go),
	// so no second Delete is sent while it runs even when its status record
	// has not landed or the cache has not caught up. In-process state is
	// correct: only the elected leader runs this reconciler, and a new leader
	// reads the state back from the DeleteTask condition and
	// status.lastTaskRef.
	deleteTasks sync.Map
	// deleteTaskStatusRetry paces asking again for the status of a Delete task
	// that could not be read, per VM: from blockedRetryMin doubling to
	// blockedRetryMax. Any answer of the provider resets it.
	deleteTaskStatusRetry unschedulableBackoff

	// redactions holds, per VM (namespace/name), the redaction state of its
	// latest not-performed Create: one entry per VM, overwritten by a new
	// op_id, deleted with the VM's finalizer or once the VM is gone (see
	// redactionState).
	redactions sync.Map

	// HostAnswers is the manager's state of signed host answers (development
	// builds only, with per-host agent enrolment): the trust of each host of
	// a Provider that requires operation identity (its enrolment, which
	// grants name, its pins and CA), its store positions and its last
	// verified host answer. nil: nothing is sent to such a Provider. Every
	// other Provider ignores it.
	HostAnswers *HostAnswers
	// OperationIntentAuth authenticates the intent Secrets of operation
	// identity (operation.IntentAuthenticatorOf the manager's signer). nil:
	// no intent is stored or loaded, and nothing is sent to a Provider that
	// requires operation identity (OperationSignerUnavailable).
	OperationIntentAuth operation.IntentAuthenticator
	// operationCrashHook, set by tests only, stops a reconcile at an
	// operation-identity crash point when it returns true, as if the
	// manager died there (virtualmachine_operation_identity.go).
	operationCrashHook func(ctx context.Context, point operationCrashPoint) bool
}

// now returns the reconciler's current time (clock, or time.Now).
func (r *VirtualMachineReconciler) now() time.Time {
	if r.clock != nil {
		return r.clock()
	}
	return time.Now()
}

// recordEvent emits an event on vm when a Recorder is configured.
func (r *VirtualMachineReconciler) recordEvent(vm *infravirtrigaudiov1beta1.VirtualMachine, eventType, reason, msg string) {
	if r.Recorder != nil {
		r.Recorder.Event(vm, eventType, reason, msg)
	}
}

// reconcileBoundProvider reconciles a bound VM's status.boundProvider with the
// Provider its spec.providerRef resolved to (in memory; the caller's status
// write persists it):
//
//   - no record (bound before the field existed): record provider — trust on
//     first reconcile — with a Normal BoundProviderRecorded event;
//   - a different namespace/name: a *ProviderRefMismatchError (no provider
//     call may be made for the VM);
//   - the same namespace/name but a new UID (the Provider was deleted and
//     re-created): accepted, with a Warning BoundProviderRecreated event, and
//     the new UID recorded for audit.
func (r *VirtualMachineReconciler) reconcileBoundProvider(
	ctx context.Context,
	vm *infravirtrigaudiov1beta1.VirtualMachine,
	provider *infravirtrigaudiov1beta1.Provider,
) error {
	logger := log.FromContext(ctx)
	providerKey := types.NamespacedName{Namespace: provider.Namespace, Name: provider.Name}
	switch {
	case vm.Status.BoundProvider == nil:
		logger.Info("Recording the Provider this pre-existing bound VM is bound through (backfill from spec.providerRef)",
			"provider", providerKey.String(), "id", vm.Status.ID)
		recordBoundProvider(vm, provider)
		r.recordEvent(vm, corev1.EventTypeNormal, eventReasonBoundProviderRecorded, fmt.Sprintf(
			"recorded Provider %s (uid %s) as the Provider this VM is bound through, from its current spec.providerRef",
			providerKey, provider.UID))
	case checkVMProvider(vm, provider) != nil:
		return checkVMProvider(vm, provider)
	case boundProviderRecreated(vm, provider):
		oldUID := vm.Status.BoundProvider.UID
		logger.Info("The Provider this VM is bound through was re-created under the same name; accepting it and recording its new UID",
			"provider", providerKey.String(), "oldUID", oldUID, "newUID", string(provider.UID))
		r.recordEvent(vm, corev1.EventTypeWarning, eventReasonBoundProviderRecreated, fmt.Sprintf(
			"Provider %s this VM is bound through was deleted and re-created (uid %s -> %s); operating through the new object, "+
				"which is trusted to front the same hypervisor", providerKey, oldUID, provider.UID))
		vm.Status.BoundProvider.UID = string(provider.UID)
	}
	return nil
}

// +kubebuilder:rbac:groups=infra.virtrigaud.io,resources=virtualmachines,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=infra.virtrigaud.io,resources=virtualmachines/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=infra.virtrigaud.io,resources=virtualmachines/finalizers,verbs=update
// +kubebuilder:rbac:groups=infra.virtrigaud.io,resources=providers,verbs=get;list;watch
// +kubebuilder:rbac:groups=infra.virtrigaud.io,resources=vmclasses,verbs=get;list;watch
// +kubebuilder:rbac:groups=infra.virtrigaud.io,resources=vmimages,verbs=get;list;watch
// +kubebuilder:rbac:groups=infra.virtrigaud.io,resources=vmimages/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=infra.virtrigaud.io,resources=vmnetworkattachments,verbs=get;list;watch
// +kubebuilder:rbac:groups=infra.virtrigaud.io,resources=vmmigrations,verbs=get;list;watch
// +kubebuilder:rbac:groups=infra.virtrigaud.io,resources=vmsnapshots,verbs=get;list;watch
// +kubebuilder:rbac:groups=infra.virtrigaud.io,resources=hostpools,verbs=get;list;watch
// +kubebuilder:rbac:groups=infra.virtrigaud.io,resources=hosts,verbs=get;list;watch
// +kubebuilder:rbac:groups=infra.virtrigaud.io,resources=vmplacementpolicies,verbs=get;list;watch
// The Secret markers generate the default, cluster-wide Secret grant. Helm's
// rbac.secrets.scope=namespaced replaces it with per-namespace Roles and the
// --secret-cache-namespaces informer restriction; every Secret access and the
// grant it needs is listed in docs/manager-secret-access.md.
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch
// The operation-intent Secrets of operation identity (operation_intent.go) are
// created and deleted by the manager. RBAC cannot scope delete to them (no
// name-prefix, label or type scoping), so the verb is granted in a rule of its
// own; it still covers every Secret the role covers (cluster-wide for a
// ClusterRole), and the effective permission is the union of the rules. The
// code deletes only intent Secrets (see docs/operation-grants-manager.md).
// +kubebuilder:rbac:groups="",resources=secrets,verbs=delete
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch
//+kubebuilder:rbac:groups="",resources=namespaces,verbs=get;list;watch

// Reconcile handles VirtualMachine reconciliation.
//
// Observability: every reconcile run records its duration and outcome to
// `virtrigaud_manager_reconcile_total{kind="VirtualMachine",outcome=...}`
// and `virtrigaud_manager_reconcile_duration_seconds{kind="VirtualMachine"}`
// via a deferred timer that infers outcome from the named return values.
// Specific error sites also record `virtrigaud_errors_total{reason=...,
// component="manager"}` so operators can dashboard the WHY behind requeues
// and error returns. See the `errReason*` constants above for the taxonomy.
//
// Named return values (`result`, `retErr`) are required by the deferred
// outcome-inference block — do not change the signature without updating
// the defer.
func (r *VirtualMachineReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, retErr error) {
	timer := metrics.NewReconcileTimer("VirtualMachine")
	defer func() {
		outcome := metrics.OutcomeSuccess
		switch {
		case retErr != nil:
			outcome = metrics.OutcomeError
		case result.Requeue || result.RequeueAfter > 0:
			outcome = metrics.OutcomeRequeue
		}
		timer.Finish(outcome)
	}()

	logger := log.FromContext(ctx)
	logger.Info("Reconciling VirtualMachine", "name", req.Name, "namespace", req.Namespace)

	// Fetch the VirtualMachine instance
	vm := &infravirtrigaudiov1beta1.VirtualMachine{}
	if err := r.Get(ctx, req.NamespacedName, vm); err != nil {
		if errors.IsNotFound(err) {
			logger.Info("VirtualMachine not found, assuming deleted")
			r.redactions.Delete(req.String())
			return ctrl.Result{}, nil
		}
		logger.Error(err, "Failed to fetch VirtualMachine")
		metrics.RecordError(errReasonGetVM, metrics.ComponentManager)
		return ctrl.Result{}, err
	}

	// Handle deletion
	if k8s.IsBeingDeleted(vm) {
		return r.handleDeletion(ctx, vm)
	}

	// Add finalizer if not present
	if !k8s.HasFinalizer(vm, infravirtrigaudiov1beta1.VirtualMachineFinalizer) {
		if err := k8s.AddFinalizer(ctx, r.Client, vm, infravirtrigaudiov1beta1.VirtualMachineFinalizer); err != nil {
			logger.Error(err, "Failed to add finalizer")
			metrics.RecordError(errReasonAddFinalizer, metrics.ComponentManager)
			return ctrl.Result{}, err
		}
		// Requeue to continue reconciliation
		return ctrl.Result{Requeue: true}, nil
	}

	// Reconcile the VM
	return r.reconcileVM(ctx, vm)
}

// reconcileVM handles the main reconciliation logic
func (r *VirtualMachineReconciler) reconcileVM(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	// The status as read, so a refusal that changes nothing is not re-written.
	persisted := vm.Status.DeepCopy()
	// The reboot record as read: a reboot write that meets a conflict is
	// applied to the stored VM only while its record is still this one
	// (writeRebootStatus).
	ctx = withRebootBaseline(ctx, vm)

	// Update observed generation
	vm.Status.ObservedGeneration = vm.Generation

	// A recorded id supersedes any in-memory record of an unsaved create.
	if vm.Status.ID != "" {
		r.forgetUnsavedCreate(vm.UID)
		r.createRefusals.forget(vm.UID)
	}

	// A bound VM whose spec.providerRef no longer names the Provider it is
	// bound through is refused before anything is resolved: its status.id is
	// meaningful only on that Provider.
	// So is a VM whose requested Create (the create marker) went through
	// another Provider: it may exist there.
	if vmIsBound(vm) || createRequested(vm) {
		if err := checkBoundProvider(vm, vmProviderKey(vm)); err != nil {
			return r.handleNotRoutable(ctx, vm, err)
		}
	}

	// Get dependencies
	imageRefName := ""
	if vm.Spec.ImageRef != nil {
		imageRefName = vm.Spec.ImageRef.Name
	} else if vm.Spec.ImportedDisk != nil {
		imageRefName = fmt.Sprintf("imported:%s", vm.Spec.ImportedDisk.DiskID)
	}
	logger.V(1).Info("Resolving VM dependencies", "provider", vm.Spec.ProviderRef.Name, "class", vm.Spec.ClassRef.Name, "image", imageRefName)
	deps, err := r.getDependencies(ctx, vm)
	if err != nil {
		// A Provider in another namespace that does not select this one
		// (spec.consumerNamespaceSelector) is refused before any provider is
		// resolved or called — also for a VM that is already bound (fail closed
		// after an upgrade that introduced the grant). So are the VMClass and
		// VMImage of a VM that is not bound yet.
		if isConsumerNotAllowed(err) {
			return r.refuseConsumer(ctx, vm, persisted, err)
		}
		// Check if Provider is missing - log at INFO level and skip reconciliation
		// Check both wrapped errors and error message for "not found"
		if errors.IsNotFound(err) || strings.Contains(err.Error(), "not found") {
			logger.Info("Provider not found, skipping reconciliation until Provider exists", "provider", vm.Spec.ProviderRef.Name, "error", err.Error())
			k8s.SetReadyCondition(&vm.Status.Conditions, metav1.ConditionFalse, k8s.ReasonWaitingForDependencies, fmt.Sprintf("Provider %s not found", vm.Spec.ProviderRef.Name), vm.Generation)
			metrics.RecordError(errReasonDepsNotFound, metrics.ComponentManager)
			r.updateStatus(ctx, vm)
			// Requeue with longer interval when Provider is missing to reduce log noise
			return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
		}
		logger.Error(err, "Failed to get dependencies - will retry in 5s", "provider", vm.Spec.ProviderRef.Name, "class", vm.Spec.ClassRef.Name, "image", imageRefName)
		k8s.SetReadyCondition(&vm.Status.Conditions, metav1.ConditionFalse, k8s.ReasonWaitingForDependencies, err.Error(), vm.Generation)
		metrics.RecordError(errReasonDepsError, metrics.ComponentManager)
		r.updateStatus(ctx, vm)
		return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
	}
	logger.V(1).Info("Dependencies resolved successfully")
	provider, vmClass, vmImage, networks := deps.provider, deps.class, deps.image, deps.networks
	// spec.disks on a Provider that does not attach them (V4): said on
	// DisksApplied and a Warning event; nothing is refused.
	r.noteUnattachedDisks(vm, provider)

	// Bind the VM to the Provider it resolved to, or refuse it. A VM bound
	// before status.boundProvider existed is backfilled from its current
	// spec.providerRef (trust on first reconcile; the reference is immutable
	// once bound, so only a re-point made before the upgrade is trusted). A
	// Provider re-created under the same namespace and name is accepted, with a
	// Warning event, and its new UID recorded. Both records are persisted with
	// the status write that ends this reconcile.
	if vmIsBound(vm) {
		if err := r.reconcileBoundProvider(ctx, vm, provider); err != nil {
			return r.handleNotRoutable(ctx, vm, err)
		}
	}

	// A VM that records a clustered placement on a Provider that is not (or no
	// longer) clustered is failed CLOSED before any provider call — image
	// prepare, create or describe (ADR-0007 Addendum A).
	if err := placementTopologyError(vm, provider); err != nil {
		return r.handleNotRoutable(ctx, vm, err)
	}

	// Nothing is created through a Provider that is being deleted: a VM is
	// created only through a Provider that is not. An unbound VM is held
	// before any provider call — unless the provider already created it and only its
	// record is missing (recordCreatedVM), which is recorded below as usual.
	if providerDeleting(provider) && !vmIsBound(vm) {
		if _, unsaved := r.lookupUnsavedCreate(vm); !unsaved {
			return r.holdForDeletingProvider(ctx, vm, persisted, provider), nil
		}
	}

	// Get provider instance (remote or in-process)
	runtimePhase, runtimeEndpoint := providerRuntimeState(provider)
	logger.V(1).Info("Getting provider instance", "provider", provider.Name, "runtime_phase", runtimePhase, "endpoint", runtimeEndpoint)
	providerInstance, err := r.getProviderInstance(ctx, provider)
	if err != nil && stderrors.Is(err, operation.ErrNoSigner) && identityRequired(provider) {
		// A Provider that requires operation identity, and no signer: nothing
		// is ever sent to it (the resolver built no client).
		logger.Info("The Provider requires operation identity and no operation signer is loaded; nothing is sent", "provider", provider.Name)
		return r.holdOperationSignerUnavailable(ctx, vm), nil
	}
	if err != nil {
		// The resolver's error names the TLS Secret, the provider Service's
		// address and the runtime phase: it goes to the manager log only, and
		// the VM (readable by a consumer of a Provider in another namespace)
		// gets a constant message (ADR-0007 A6, threat 5).
		logger.Error(err, "Failed to get provider instance - will retry in 5s", "provider", provider.Name, "runtime_phase", runtimePhase)
		k8s.SetReadyCondition(&vm.Status.Conditions, metav1.ConditionFalse, k8s.ReasonProviderError, providerResolveFailedMessage, vm.Generation)
		metrics.RecordError(errReasonProviderResolve, metrics.ComponentManager)
		r.updateStatus(ctx, vm)
		return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
	}
	logger.V(1).Info("Provider instance obtained successfully", "provider", provider.Name)

	// A Provider that requires operation identity (its spec.type; development
	// builds only): its advertised capabilities must match, a VM whose
	// attempt markers were lost is held, and an attempt in flight is driven
	// until it is over before anything else is sent. Every other Provider
	// skips this entirely.
	if identityRequired(provider) {
		if res, handled, err := r.reconcileIdentityGate(ctx, vm, provider, providerInstance, vmClass); handled {
			return res, err
		}
	}

	// Provider validation is the Resolver's job: GetProvider validates each new
	// connection, and validates again whenever the Provider's configuration
	// changes, its connection fails or its circuit breaker opens; a healthy
	// cached client is reused without a Validate RPC. Re-validating here doubled the real virsh-over-ssh Validate calls on every
	// reconcile, which — under 10-way concurrency post-adoption — became a fork
	// storm on the libvirt host (#288). The image-prepare / create RPCs below are
	// themselves the liveness test: a dead provider fails them and the reconcile
	// requeues.
	//
	// The referenced image is prepared on the provider only right before a
	// create (prepareImageForCreate, below): a VM that exists already never
	// sends an image prepare, so nothing about its image can stop describe,
	// power or reconfigure (no provider's Reconfigure reads the image).

	// A VM of a Provider that requires operation identity tracks its tasks
	// only on its attempt markers, bound by their task tags; the unsigned
	// task fields are never written for it, so one found set (an edited
	// status) is cleared, never polled or trusted.
	if identityRequired(provider) {
		vm.Status.LastTaskRef, vm.Status.ReconfigureTaskRef = "", ""
	}

	// Check if we have an active task
	if vm.Status.LastTaskRef != "" {
		done, err := providerInstance.IsTaskComplete(ctx, vm.Status.LastTaskRef)
		if done && rebootTaskRecorded(vm) {
			// The task of a reboot spec.rebootRequestedAt asked for is over:
			// the request is recorded (completed, or failed with the task's
			// error), never sent again, and the VM is described next.
			return r.rebootTaskDone(ctx, vm, err)
		}
		if err != nil && done && (powerAdjusting(vm) || r.isPowerTask(vm)) {
			// The power task ended in failure (a failed task is answered
			// done together with its error): surface it and settle the
			// marker, or the VM would poll the dead task for ever.
			return r.powerTaskFailed(ctx, vm, err)
		}
		if err != nil {
			logger.Error(err, "Failed to check task status")
			k8s.SetProvisioningCondition(&vm.Status.Conditions, metav1.ConditionFalse, k8s.ReasonProviderError, "Failed to check task: "+providerFailureDetail(err), vm.Generation)
			metrics.RecordError(errReasonProviderTask, metrics.ComponentManager)
			r.updateStatus(ctx, vm)
			return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
		}

		if !done {
			logger.Info("Task still in progress", "taskRef", vm.Status.LastTaskRef)
			k8s.SetProvisioningCondition(&vm.Status.Conditions, metav1.ConditionTrue, k8s.ReasonTaskInProgress, "Task in progress", vm.Generation)
			r.updateStatus(ctx, vm)
			return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
		}

		// Task completed, clear it. A power task that ended well also ends
		// the VM's power-retry backoff.
		vm.Status.LastTaskRef = ""
		r.powerTasks.Delete(vmSchedulingUID(vm))
		r.powerRetry.reset(vmSchedulingUID(vm))
	}

	// The "Adjusting power state" marker lives exactly as long as the power
	// task it was set for (adjustPowerState). With the task done, or never
	// recorded (a status written by a version that never cleared the marker),
	// it is settled here, or the VM would stay in phase Reconfiguring for ever
	// with Ready=True (R34). A Reconfiguring condition of a real reconfigure
	// (any other reason or message, or a recorded reconfigure task) is left alone.
	if vm.Status.LastTaskRef == "" && vm.Status.ReconfigureTaskRef == "" && powerAdjusting(vm) {
		k8s.SetReconfiguringCondition(&vm.Status.Conditions, metav1.ConditionFalse, k8s.ReasonReconcileSuccess,
			powerAdjustedMessage, vm.Generation)
	}

	// Check if we have an active reconfigure task
	if vm.Status.ReconfigureTaskRef != "" {
		done, err := providerInstance.IsTaskComplete(ctx, vm.Status.ReconfigureTaskRef)
		if err != nil {
			logger.Error(err, "Failed to check reconfigure task status")
			k8s.SetReconfiguringCondition(&vm.Status.Conditions, metav1.ConditionFalse, k8s.ReasonProviderError, "Failed to check reconfigure task: "+providerFailureDetail(err), vm.Generation)
			metrics.RecordError(errReasonProviderTask, metrics.ComponentManager)
			r.updateStatus(ctx, vm)
			return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
		}

		if !done {
			logger.Info("Reconfigure task still in progress", "taskRef", vm.Status.ReconfigureTaskRef)
			// An admitted clustered resize stays reserved
			// (status.placement.resizeReservation) until the task ends and
			// its outcome is established; its assumption is refreshed too.
			if c := r.placements.Load(); c != nil {
				c.Touch(vmSchedulingUID(vm))
			}
			k8s.SetReconfiguringCondition(&vm.Status.Conditions, metav1.ConditionTrue, k8s.ReasonTaskInProgress, "Reconfiguration in progress", vm.Generation)
			r.updateStatus(ctx, vm)
			return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
		}

		// Reconfigure task completed, update current resources and clear task ref.
		// That reads the class: a class the VM's namespace may no longer use
		// keeps the task recorded until access is restored.
		if deps.classRefusal != nil {
			return r.refuseConsumer(ctx, vm, persisted, deps.classRefusal)
		}
		logger.Info("Reconfigure task completed", "taskRef", vm.Status.ReconfigureTaskRef)
		r.updateCurrentResources(vm, vmClass)
		vm.Status.ReconfigureTaskRef = ""
		k8s.SetReconfiguringCondition(&vm.Status.Conditions, metav1.ConditionFalse, k8s.ReasonReconcileSuccess, "VM reconfigured successfully", vm.Generation)
	}

	// Ensure VM exists.
	//
	// An adopted VM (labeled virtrigaud.io/adopted=true) has its underlying
	// hypervisor VM created by the adoption/clone controller, which then sets
	// Status.ID out-of-band. Between the CR appearing and that Status.ID write
	// landing, Status.ID is briefly empty. Creating here in that window would
	// produce a SECOND VM on the provider — the exact double-create the clone
	// controller's Status.ID write is meant to prevent. So we only enter the
	// create path for non-adopted VMs; an adopted VM with an empty Status.ID
	// waits for its ID to be set (issue #179).
	if vm.Status.ID == "" {
		if vmIsAdopted(vm) {
			logger.Info("Adopted VM has no Status.ID yet; waiting for adoption/clone controller to set it (not creating)",
				"name", vm.Name, "namespace", vm.Namespace)
			k8s.SetProvisioningCondition(&vm.Status.Conditions, metav1.ConditionTrue,
				k8s.ReasonWaitingForDependencies, "Waiting for adoption/clone controller to set Status.ID", vm.Generation)
			r.updateStatus(ctx, vm)
			return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
		}
		// A create uses the class and the image (a clustered create in flight
		// is bound, so its refusals were deferred to here).
		if err := deps.createRefusal(); err != nil {
			return r.refuseConsumer(ctx, vm, persisted, err)
		}
		// A single-host Create the provider already confirmed, whose record
		// was not written, is recorded again rather than sent a second time
		// (recordCreatedVM).
		if rec, ok := r.lookupUnsavedCreate(vm); ok && !isClusterTopology(provider) {
			if res, handled, err := r.resaveUnsavedCreate(ctx, vm, provider, rec); handled {
				return res, err
			}
		}
		// A single-host VM whose requested Create's outcome was never
		// recorded (the create marker) is created again only through a
		// provider that re-binds the VM it made, or after an operator
		// confirmed none was made (resolveCreateMarker).
		var attempt createAttempt
		if !isClusterTopology(provider) && createRequested(vm) {
			res, decided, proceed, err := r.resolveCreateMarker(ctx, vm, persisted, providerInstance)
			if !proceed || err != nil {
				return res, err
			}
			attempt = decided
		}
		// No disk above the administrator's disk-size limit is created: the
		// Create is not sent — nor an image prepare or a placement before it
		// (disk_size_limit.go).
		if res, held := r.refuseCreateOverDiskSizeLimit(ctx, vm, persisted, provider, vmClass); held {
			return res, nil
		}
		// A Create the provider refused as invalid is sent again only after
		// its backoff, or at once when anything the answer depends on
		// changed (holdRefusedCreate) — nor is an image prepare or a
		// placement made for it meanwhile.
		if res, held := r.holdRefusedCreate(ctx, vm, persisted, deps); held {
			return res, nil
		}
		if attempt.resend {
			logger.Info("Re-sending the requested Create")
			return r.createVMOn(ctx, vm, providerInstance, provider, vmClass, vmImage, networks, nil, attempt)
		}
		// Prepare the image first — unless a clustered create is already in
		// flight (status.placement.pendingHost): that create is re-sent as it
		// was, and its image was prepared before the first attempt.
		var discovered *contracts.VMInfo
		if pendingHost(vm) == "" {
			// A clustered VM that was never placed meets the restore guards
			// first (ADR-0007 A6.2): R1 holds a VM whose restore marker names
			// another UID, and R4 asks the Provider's hosts whether a domain
			// for its namespace and name already exists — holding it for a
			// previous incarnation, or returning the host of its own domain.
			// A held VM sends nothing else to the provider: no image prepare,
			// no scheduling, no Create.
			if isClusterTopology(provider) {
				found, held, res, err := r.guardFirstPlacement(ctx, vm, providerInstance)
				if held {
					return res, err
				}
				discovered = found
			}
			if done, res, err := r.prepareImageForCreate(ctx, vm, persisted, vmImage, provider, providerInstance); done {
				return res, err
			}
		}
		logger.Info("Creating VM")
		return r.createVMOn(ctx, vm, providerInstance, provider, vmClass, vmImage, networks, discovered, attempt)
	}

	// Address the VM for every per-VM call below (ADR-0007 Addendum A, A1). A
	// single-host / thin-client provider gets the id and the VM's owner, no host
	// (singleHostRef); a clustered VM gets its confirmed host and owner, and one
	// with no binding is never sent a per-VM call — the provider must never pick
	// a host.
	ref, err := vmRefFor(vm, provider)
	if err != nil {
		return r.handleNotRoutable(ctx, vm, err)
	}
	if ref.Routed() {
		setPlacedCondition(vm, metav1.ConditionTrue, k8s.ReasonBound,
			fmt.Sprintf("VM is bound to host %s", ref.HostID))
	}

	// VM exists, check current state
	desc, err := providerInstance.Describe(ctx, ref)
	if err != nil {
		if res, handled := r.handleRoutedOpError(ctx, vm, ref, err, errReasonProviderDescribe); handled {
			return res, nil
		}
		// A VM at the id that is not this VirtualMachine's (a reused id), or
		// whose owner cannot be told: held, never re-created (VM_NOT_OWNED is
		// not "gone").
		if res, held := r.holdOwnerRefusal(ctx, vm, ref, err, "describe"); held {
			return res, nil
		}
		logger.Error(err, "Failed to describe VM")
		k8s.SetReadyCondition(&vm.Status.Conditions, metav1.ConditionFalse, k8s.ReasonProviderError, "Failed to describe VM: "+providerFailureDetail(err), vm.Generation)
		metrics.RecordError(errReasonProviderDescribe, metrics.ComponentManager)
		r.updateStatus(ctx, vm)
		return ctrl.Result{RequeueAfter: routedCallRetryAfter(ref, err)}, nil
	}

	if !desc.Exists {
		if ref.Routed() {
			// ADR-0007 Addendum A, A4: a clustered VM is NEVER re-created — not on
			// the bound host, not elsewhere. Without fencing, a restart could leave
			// two running copies of one disk (D8).
			return r.handleMissingOnBoundHost(ctx, vm, ref, errReasonProviderDescribe)
		}
		// Re-creating uses the class and the image again: both must still be
		// usable from the VM's namespace.
		if err := deps.createRefusal(); err != nil {
			return r.refuseConsumer(ctx, vm, persisted, err)
		}
		// Nor is it re-created through a Provider that is being deleted.
		if providerDeleting(provider) {
			return r.holdForDeletingProvider(ctx, vm, persisted, provider), nil
		}
		// Nor with a disk above the disk-size limit: a re-create creates its
		// disks anew.
		if res, held := r.refuseCreateOverDiskSizeLimit(ctx, vm, persisted, provider, vmClass); held {
			return res, nil
		}
		logger.Info("VM no longer exists, recreating")
		priorID := vm.Status.ID
		r.forgetUnsavedCreate(vm.UID)
		vm.Status.ID = ""
		// A re-create is a create: the image is prepared (or re-validated)
		// first, exactly as for a new VM.
		if done, res, err := r.prepareImageForCreate(ctx, vm, persisted, vmImage, provider, providerInstance); done {
			return res, err
		}
		return r.createVMOn(ctx, vm, providerInstance, provider, vmClass, vmImage, networks, nil, createAttempt{priorID: priorID})
	}

	// ADR-0007 A6, R1: an owner-checked call on the bound host succeeded, so
	// the domain is this VM's; the restore marker is (re)written to its own
	// UID — a restored VM re-attached by the runbook, or one placed before
	// the marker existed. A marker naming the VM's own UID never holds
	// anything, so a failed write only waits for the next reconcile.
	if ref.Routed() {
		if err := ensurePlacementUIDMarker(ctx, r.Client, vm); err != nil {
			logger.Info("Could not rewrite the placement-uid marker; retried on the next reconcile", "error", err.Error())
		}
	}

	// status.ips lists only addresses a user can reach the VM on (V9): every
	// provider's answer is normalised here, once, so loopback, link-local,
	// unspecified and multicast addresses never reach the status, the
	// IP-discovery metric below, or the "waiting for an IP" poll interval.
	desc.IPs = contracts.RoutableIPs(desc.IPs)

	// G7.2 (#127): record virtrigaud_ip_discovery_duration_seconds on
	// the first reconcile that observes the no-IPs → has-IPs transition
	// for this VM. Must be called BEFORE the vm.Status.IPs = desc.IPs
	// assignment below so the gate sees the pre-update value of
	// vm.Status.IPs. Idempotent across manager restarts because
	// vm.Status.IPs is persisted in etcd.
	recordIPDiscoveryIfFirstSeen(vm.Status.IPs, desc.IPs, vm.CreationTimestamp, string(provider.Spec.Type))

	// Update status with current state
	vm.Status.PowerState = observedPowerState(desc.PowerState)
	vm.Status.IPs = desc.IPs
	vm.Status.ConsoleURL = desc.ConsoleURL
	vm.Status.Provider = desc.ProviderRaw
	r.noteLinkedCloneDependents(vm, desc.ProviderRaw)
	// A bound clustered VM's memory ceiling follows what its provider reports
	// (recorded once if missing, raised when it reports more, lowered after a
	// confirmed shrink), and its recorded CPU never stays below the vCPUs the
	// provider reports it has (review H1).
	r.syncMemoryCeiling(ctx, vm, ref, desc)
	r.syncRecordedCPU(ctx, vm, ref, desc)

	// A snapshot revert spec.snapshot.revertToRef requests is sent only to a
	// VM this Describe just reported powered off, at most once per request
	// (virtualmachine_snapshot_revert.go). A revert task in flight holds every
	// other change to the VM until it ends.
	revertRes, revertHandled, err := r.reconcileSnapshotRevert(ctx, vm, providerInstance, provider, ref, desc)
	if err != nil {
		return ctrl.Result{}, err
	}
	if revertHandled {
		return revertRes, nil
	}

	// Check desired power state
	desiredPowerState := vm.Spec.PowerState
	if desiredPowerState == "" {
		desiredPowerState = infravirtrigaudiov1beta1.PowerStateOn
	}

	// A reboot spec.rebootRequestedAt asks for is decided now, before the
	// power state: sent once to a VM that is On and asked to stay On,
	// recorded as not applied to one that is Off or being powered off, and
	// kept waiting while the VM is Suspended or Unknown
	// (virtualmachine_reboot.go).
	if res, handled, err := r.reconcileReboot(ctx, vm, provider, providerInstance, ref, desc, desiredPowerState); handled {
		return res, err
	}

	// A VM the provider reports Suspended (paused, suspended to RAM) or Unknown
	// is not reconfigured and not powered on (review R1): it is left as it is
	// until it runs or is powered off. The one exception is a Suspended VM whose
	// spec asks for Off: it is powered off (destroyed), as asked (review H4). A
	// suspended guest cannot shut down gracefully, so OffGraceful is NOT turned
	// into a hard power-off (review L3): the VM is held with a condition saying
	// a hard Off is required. An Unknown VM is left alone entirely: acting on a
	// state nobody can classify is a guess.
	if powerStateUnmanaged(desc.PowerState) {
		suspended := vm.Status.PowerState == infravirtrigaudiov1beta1.ObservedPowerStateSuspended
		if suspended && desiredPowerState == infravirtrigaudiov1beta1.PowerStateOff {
			logger.Info("VM is suspended and its spec asks for Off; powering it off (hard)")
			return r.setPowerState(ctx, vm, provider, providerInstance, ref, string(infravirtrigaudiov1beta1.PowerStateOff))
		}
		msg := fmt.Sprintf("the provider reports the VM %s: it is not reconfigured, and not powered on, until it is running or powered off "+
			"(a suspended VM is powered off if its spec.powerState is Off)", vm.Status.PowerState)
		if suspended && desiredPowerState == infravirtrigaudiov1beta1.PowerStateOffGraceful {
			msg = "the VM is suspended, and a suspended guest cannot shut down gracefully: spec.powerState OffGraceful is not applied. " +
				"Set spec.powerState: Off to power it off (hard), or resume it on the hypervisor and it is then shut down gracefully"
		}
		logger.Info("VM is suspended or in an unknown state; not adjusting its power state or size", "powerState", desc.PowerState,
			"desired", desiredPowerState)
		k8s.SetReadyCondition(&vm.Status.Conditions, metav1.ConditionFalse, k8s.ReasonPowerStateUnmanaged, msg, vm.Generation)
		r.updateStatus(ctx, vm)
		return ctrl.Result{RequeueAfter: r.getRequeueInterval(vm, desc)}, nil
	}

	// A clustered VM observed powered off with a shrink pending gets it applied
	// now, before anything powers it on again (review N1: a running clustered
	// VM is never shrunk). The operator never powers a VM off for this.
	if ref.Routed() && poweredOff(desc) && deps.classRefusal == nil {
		if res, handled, err := r.applyPendingShrinkWhileOff(ctx, vm, providerInstance, ref, provider, vmClass, vmImage, networks); handled {
			return res, err
		}
	}

	// A VM observed Off satisfies OffGraceful (powerStateSatisfied): it is
	// never sent a graceful shutdown again once it is off.
	if !powerStateSatisfied(desiredPowerState, desc.PowerState) {
		logger.Info("Power state mismatch, adjusting", "current", desc.PowerState, "desired", desiredPowerState)
		return r.setPowerState(ctx, vm, provider, providerInstance, ref, string(desiredPowerState))
	}

	// The desired power state is reached: a power task that failed earlier is
	// over, and its Reconfiguring=False/PowerTaskFailed is settled.
	settlePowerTaskFailed(vm)

	// Reconciling the VM to its class reads the class: a class the VM's
	// namespace may no longer use is refused here (describe and power above
	// are unaffected). A revoked image never stops a bound VM; it is simply not
	// sent with a reconfigure (vmImage is nil).
	if deps.classRefusal != nil {
		return r.refuseConsumer(ctx, vm, persisted, deps.classRefusal)
	}

	// Check if the VM's effective resources (VMClass values with any
	// spec.resources override applied) have changed and need reconfiguration.
	// An invalid override is refused with a condition here — before any
	// provider call, never as a Reconfigure that would silently drop it.
	needsRC, rcErr := r.needsReconfigure(vm, vmClass)
	if rcErr != nil {
		logger.Error(rcErr, "Invalid spec.resources override")
		k8s.SetReconfiguringCondition(&vm.Status.Conditions, metav1.ConditionFalse, k8s.ReasonValidationError,
			fmt.Sprintf("Invalid spec.resources override: %s", providerErrorMessage(rcErr)), vm.Generation)
		r.updateStatus(ctx, vm)
		return ctrl.Result{RequeueAfter: vmCreateInvalidSpecRetryInterval}, nil
	}
	// A change pending a restart is re-checked with the provider on a slow
	// cadence, and a failed Reconfigure is re-sent even if the spec now matches
	// the recorded size (pendingReconfigureRecheck).
	recheckDue, recheckIn := r.pendingReconfigureRecheck(vm)
	if (needsRC || recheckDue) && recheckIn == 0 {
		desiredCPU, desiredMemoryMiB, _ := effectiveResources(vm, vmClass) // already validated above
		logger.Info("Effective resources changed, reconfiguring VM",
			"currentCPU", r.getCurrentCPU(vm),
			"desiredCPU", desiredCPU,
			"currentMemoryMiB", r.getCurrentMemoryMiB(vm),
			"desiredMemoryMiB", desiredMemoryMiB)
		// A clustered VM's resize-up is admitted against its host's free
		// capacity first (ADR-0007 Addendum A, scheduler-accuracy amendment),
		// and a shrink of a running clustered VM waits until it is powered off
		// (review N1). Every single-host / thin-client VM goes straight on.
		// Nothing is sent to a clustered Provider that does not report the
		// honest Reconfigure result (review H3).
		if res, held := r.holdResizeWithoutHonestReconfigure(ctx, vm, ref, provider); held {
			return res, nil
		}
		if ref.Routed() {
			if res, deferred := r.deferClusteredShrink(ctx, vm, vmClass, desc); deferred {
				return res, nil
			}
			res, admitted, err := r.admitClusteredResize(ctx, vm, provider, vmClass, ref.HostID)
			if err != nil || !admitted {
				return res, err
			}
		}
		return r.reconfigureVM(ctx, vm, providerInstance, ref, provider, vmClass, vmImage, networks)
	}

	// VM is ready
	setVMReady(vm)
	k8s.SetProvisioningCondition(&vm.Status.Conditions, metav1.ConditionFalse, k8s.ReasonReconcileSuccess, "VM provisioned", vm.Generation)
	// A withheld disk growth stops being reported once the spec's sizes fit
	// the limit again (lowered, or the limit raised): nothing would be
	// withheld any more (clearDiskSizeWithinLimitWhenFits).
	clearDiskSizeWithinLimitWhenFits(vm, r.MaxDiskSize, provider, vmClass)
	// A clustered resize whose outcome the provider has now established
	// releases its durable reservation (settleResizeReservation); not while
	// a reconfigure is due or waiting on its backoff.
	if ref.Routed() && !needsRC && !recheckDue && recheckIn == 0 {
		r.settleResizeReservation(ctx, vm, vmClass, desc)
	}

	r.updateStatus(ctx, vm)

	// Optimize polling frequency based on VM state
	requeue := r.getRequeueInterval(vm, desc)
	if recheckIn > 0 && recheckIn < requeue {
		requeue = recheckIn
	}
	if revertRes.RequeueAfter > 0 && revertRes.RequeueAfter < requeue {
		requeue = revertRes.RequeueAfter
	}
	return ctrl.Result{RequeueAfter: requeue}, nil
}

// handleDeletion handles VM deletion
func (r *VirtualMachineReconciler) handleDeletion(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine) (ctrl.Result, error) {
	logger := log.FromContext(ctx)
	// A VM being deleted is never created: its create-refusal backoff is over.
	r.createRefusals.forget(vm.UID)

	if !k8s.HasFinalizer(vm, infravirtrigaudiov1beta1.VirtualMachineFinalizer) {
		return ctrl.Result{}, nil
	}

	// Show the deletion in status.phase for as long as it takes.
	if r.markDeleting(ctx, vm) {
		return ctrl.Result{RequeueAfter: deletingPhaseConflictRetry}, nil
	}

	// A VM being deleted is never scheduled again: drop any in-flight
	// assumption and backoff record it has. Its durable placement record keeps
	// counting as committed until the finalizer is gone.
	r.forgetPlacement(vm)
	r.forgetPowerState(vm)

	// A VM the provider created whose record was not saved is deleted
	// through the provider like any bound VM, never released as if nothing
	// had been created (recordCreatedVM).
	r.bindUnsavedCreateForDelete(ctx, vm)

	// Orphan-on-delete: detach the hypervisor VM instead of destroying it. No
	// provider is called; the finalizer is simply removed — unless the VM is a
	// consumer of a clustered Provider that has not allowed it
	// (orphanRefusal): an orphaned clustered VM keeps running on its host but
	// leaves the committed-capacity accounting.
	if hasOrphanOnDeleteAnnotation(vm) {
		if res, refused, err := r.orphanRefusal(ctx, vm); refused || err != nil {
			return res, err
		}
		return r.orphanOnDelete(ctx, vm)
	}

	// The force-delete escape hatch releases the VM without a confirmed
	// provider delete — unless the VM is a consumer, in another namespace, of
	// a clustered Provider that has not allowed that (forceDeleteHonoured):
	// its domain would keep running on the shared hosts outside the
	// committed-capacity accounting. A refused force-delete is ignored here.
	force, err := r.forceDeleteHonoured(ctx, vm)
	if err != nil {
		return ctrl.Result{}, err
	}

	// A single-host VM with a requested Create but no recorded id may exist
	// on the hypervisor: it is found and deleted, or held — never released as
	// if nothing had been created (resolveCreateMarkerForDelete).
	if !vmIsBound(vm) && createRequested(vm) {
		if res, resolved, err := r.resolveCreateMarkerForDelete(ctx, vm, force); !resolved {
			return res, err
		}
	}

	// A VM that was never placed but whose OWN domain the pre-schedule check
	// found on a host it cannot be placed on (ADR-0007 A6.2, R4:
	// OwnDomainOnAnotherHost with no pendingHost) has nothing to route a
	// Delete to — and releasing it would leave that domain running. Its delete
	// is held like a placed one's (A6.1), until a pendingHost points at the
	// domain or force-delete / orphan-on-delete (above) releases it.
	if !vmIsBound(vm) && heldForOwnDomainElsewhere(vm) {
		if !force {
			return r.holdDelete(ctx, vm, k8s.ReasonOwnDomainOnAnotherHost, ownDomainUnplacedDeleteMessage, errOwnDomainUnplaced), nil
		}
		return r.releaseLeavingHypervisorVM(ctx, vm, vmLeftOwnDomainElsewhere)
	}

	// A VM whose operation attempts (recorded only for a Provider that
	// requires operation identity) may have done something on a host, but
	// that records no host any more (its pending host was cleared by hand),
	// has nowhere to send a Delete: held, unless force-delete releases it.
	if !vmIsBound(vm) && identityAttemptsNeedHost(vm) {
		if force {
			return r.releaseLeavingHypervisorVM(ctx, vm, vmLeftOperationHeld)
		}
		return r.holdOperation(ctx, vm, k8s.ReasonOperationStateLost, msgOperationStateLost, operationHoldRecheckInterval), nil
	}

	// Get provider if we have a provider ref and either a VM ID or a clustered
	// create in flight (status.placement.pendingHost, ADR-0007 Addendum A, A2).
	if vmIsBound(vm) && vm.Spec.ProviderRef.Name != "" {
		providerKey := vmProviderKey(vm)

		// A VM whose spec.providerRef no longer names the Provider it is bound
		// through is never deleted through the mismatched one (and, unlike a
		// Provider that is gone, the mismatch does not release the finalizer):
		// removing the CR takes orphan-on-delete or force-delete.
		if err := checkBoundProvider(vm, providerKey); err != nil {
			if res, retain := r.retainForUnroutableDelete(ctx, vm, force, err); retain {
				return res, nil
			}
			return r.releaseLeavingHypervisorVM(ctx, vm, vmLeftNotRoutable)
		}

		// A Provider in another namespace that does not select this one — or
		// that does not exist, which is refused the same way — is never used to
		// delete the hypervisor VM, and, as for a provider reference mismatch,
		// the refusal does not release the finalizer: removing the CR takes
		// orphan-on-delete or force-delete (or the grant). A Provider in the
		// VM's own namespace that is gone releases it, as before.
		provider := &infravirtrigaudiov1beta1.Provider{}
		if err := getForConsumer(ctx, r.Client, providerKey, provider, vm.Namespace); err != nil {
			switch {
			case isConsumerNotAllowed(err):
				if res, retain := r.retainForUnroutableDelete(ctx, vm, force, err); retain {
					return res, nil
				}
				// force-delete: released without any provider call.
				return r.releaseLeavingHypervisorVM(ctx, vm, vmLeftNotRoutable)
			case errors.IsNotFound(err) && identityDeleteUnconfirmed(vm):
				// A VM of a Provider that required operation identity, whose
				// Create was (or may have been) performed: with its Provider
				// gone nothing can confirm its Delete, so the finalizer is
				// kept (identityDeleteUnconfirmed).
				if force {
					return r.releaseLeavingHypervisorVM(ctx, vm, vmLeftOperationHeld)
				}
				return r.holdOperation(ctx, vm, k8s.ReasonOperationDeleteUnconfirmed, msgOperationDeleteUnconfirmed,
					operationHoldRecheckInterval), nil
			case errors.IsNotFound(err) && r.hasUnresolvedDeleteTask(vm):
				// A Delete task is recorded whose outcome only the gone
				// Provider could tell: kept, unlike a VM with no task.
				return r.retainForDeleteTaskProviderGone(ctx, vm, force)
			case errors.IsNotFound(err):
				// Provider not found, continue with cleanup
			default:
				logger.Error(err, "Failed to get provider for deletion")
				metrics.RecordError(errReasonDepsError, metrics.ComponentManager)
				return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
			}
		} else if ref, routeErr := r.deletionTarget(ctx, vm, provider); routeErr != nil {
			// No delete can be routed (an unbound clustered VM, a topology
			// mismatch, or one bound through another Provider object): the
			// finalizer is retained, unless force-delete releases it without
			// any provider call.
			if res, retain := r.retainForUnroutableDelete(ctx, vm, force, routeErr); retain {
				return res, nil
			}
			return r.releaseLeavingHypervisorVM(ctx, vm, vmLeftNotRoutable)
		} else if ref.ID != "" {
			// Delete VM from provider. A Provider that exists but has no
			// usable client (its runtime is not Running, e.g. during every
			// provider rollout; TLS, dial or Validate failing) was sent
			// nothing, so the hypervisor VM may still exist: releasing the
			// finalizer here would leave it running unmanaged. The delete is
			// held and retried instead; only force-delete releases it,
			// without any provider call.
			providerInstance, err := r.getProviderInstance(ctx, provider)
			if err != nil {
				if res, retain := r.retainForUnavailableProvider(ctx, vm, ref.Routed(), force, err); retain {
					return res, nil
				}
				return r.releaseLeavingHypervisorVM(ctx, vm, vmLeftProviderUnavailable)
			} else {
				// A Provider that requires operation identity gets the
				// Delete as a signed operation, recorded as an attempt
				// marker; the finalizer is released only once it Succeeded.
				if identityRequired(provider) {
					return r.identityDelete(ctx, vm, provider, providerInstance, deleteRef(vm, ref), force)
				}
				// A Delete answered with a task that is still in flight is
				// observed instead of sent again (virtualmachine_delete_task.go).
				if res, handled, err := r.continueDeleteTask(ctx, vm, providerInstance, deleteRef(vm, ref), force); handled {
					return res, err
				}
				logger.Info("Deleting VM from provider", "id", ref.ID, "host", ref.HostID)
				// The ref carries the VM's owner: a clustered provider destroys
				// the VM only when its owner stamp matches (A2), and an
				// owner-checking single-host provider (Proxmox) never destroys
				// a VM stamped with another owner (deleteRef).
				taskRef, err := providerInstance.Delete(ctx, deleteRef(vm, ref))
				// A failed earlier task's DeleteTask=False no longer says
				// why the delete waits: this attempt's outcome replaces it.
				staleTask := r.clearFailedDeleteTask(vm)
				switch {
				case err == nil:
					if taskRef != "" {
						// An asynchronous Delete: the finalizer is kept until
						// the provider reports the task complete.
						return r.recordDeleteTask(ctx, vm, taskRef)
					}
				case contracts.IsNotFound(err) && ref.Routed() && heldForOwnDomainElsewhere(vm):
					// The VM's last create found its OWN domain on another host
					// (ADR-0007 A6.1): nothing is on its pending host, but
					// releasing the finalizer would leave that domain running.
					// Keep it until pendingHost points at that host (the next
					// Delete then removes it), or force-delete / orphan-on-delete.
					if !force {
						return r.holdDelete(ctx, vm, k8s.ReasonOwnDomainOnAnotherHost, ownDomainDeleteMessage, err), nil
					}
					return r.releaseLeavingHypervisorVM(ctx, vm, vmLeftOwnDomainElsewhere)
				case contracts.IsVMNotOwned(err):
					// The provider found a VM at this id that is not this
					// VirtualMachine's (VM_NOT_OWNED: another owner's stamp, or
					// unstamped under another name) and left it alone. This
					// VirtualMachine's own VM is treated as gone — a reused id —
					// but something still runs there, possibly this VM's own
					// (e.g. it was re-created under a new UID by a restore), so
					// the release is recorded instead of silent.
					r.recordVMNotOwnedRelease(ctx, vm, ref)
				case contracts.IsNotFound(err):
					// The hypervisor VM is already gone — nothing to orphan, so
					// proceed to finalizer removal (idempotent delete). A clustered
					// provider also answers not-found for a domain this VM does not
					// own, which it never destroys.
					logger.Info("VM already absent from provider; proceeding with cleanup", "id", ref.ID)
				case force:
					// Operator opted out of the safety gate: drop the finalizer even
					// though the provider VM may be left behind. Logged loudly.
					logger.Error(err, "Provider VM delete failed but force-delete annotation is set; removing finalizer (the provider VM may be orphaned)",
						"id", ref.ID, "annotation", forceDeleteAnnotation)
					metrics.RecordError(errReasonProviderDelete, metrics.ComponentManager)
					return r.releaseLeavingHypervisorVM(ctx, vm, vmLeftDeleteFailed)
				case contracts.IsVMDiskInUse(err):
					// The provider refused BEFORE changing anything: other VMs on
					// the hypervisor depend on this one (e.g. a libvirt linked
					// clone backed by its disk), and deleting it would destroy
					// their data. Keep the finalizer, say why, and re-check.
					return r.retainForBlockedDelete(ctx, vm, ref.ID, err, ref.Routed()), nil
				case contracts.IsVMIsImageArtifact(err):
					// The provider refused BEFORE changing anything: the object
					// is a template or an image artifact, not a VM (vSphere).
					// Retrying cannot change that; hold the delete on a constant
					// condition and a slow backoff until the owner detaches the
					// VirtualMachine (orphan-on-delete).
					return r.retainForRefusedDelete(ctx, vm, ref.Routed(), imageArtifactDeleteHold, err), nil
				case contracts.IsOwnerStampUnreadable(err):
					// The provider refused BEFORE changing anything: it cannot
					// tell who owns the VM (unreadable or multi-owner stamp).
					// Held like the image-artifact refusal until an
					// administrator fixes the stamp or removes the VM.
					return r.retainForRefusedDelete(ctx, vm, ref.Routed(), ownerStampUnreadableDeleteHold, err), nil
				case ref.Routed() && heldForUnreachableHost(err):
					// A clustered delete the provider did not perform because a
					// host it needs could not be reached or checked (ADR-0007
					// A6.1: it fails closed), or whose host stopped answering
					// during it (R25). Keep the finalizer, say why — naming the
					// VM's own host only when the provider said it is that host
					// (deleteHostHold) — and back off.
					return r.retainForUncheckedDelete(ctx, vm, err), nil
				default:
					// Real failure (e.g. PVE "VM is running - destroy failed"). Do
					// NOT remove the finalizer — that would orphan the hypervisor VM.
					// Retain it and requeue so the delete is retried; an operator can
					// set the force-delete annotation to break out if needed.
					logger.Error(err, "Failed to delete VM from provider; retaining finalizer and retrying",
						"id", ref.ID)
					metrics.RecordError(errReasonProviderDelete, metrics.ComponentManager)
					// A hold recorded earlier no longer says why the delete
					// waits: neither a DeleteBlocked (A6.1 fix verification,
					// N8) nor the Ready=False/DeleteBlocked or
					// ProviderUnavailable that went with it — the provider
					// has answered. Ready says ProviderError instead.
					if clearStaleDeleteHold(vm) || staleTask {
						r.updateStatus(ctx, vm)
					}
					return ctrl.Result{RequeueAfter: vmDeleteRetryInterval}, nil
				}
			}
		}
	}

	return r.removeFinalizer(ctx, vm)
}

// noteLinkedCloneDependents reflects the provider's count of other VMs whose
// backing file is this VM's disk, taken at the VM's last start
// (contracts.ProviderRawLinkedCloneDependentsKey), as the
// LinkedClonesDependOnDisk condition: True, with a Warning event when it
// becomes true, while the count is non-zero; removed when the provider reports
// zero. A missing count (not known yet, or the provider restarted) leaves the
// condition as it is. Ready is never changed: this warns, it refuses nothing.
func (r *VirtualMachineReconciler) noteLinkedCloneDependents(vm *infravirtrigaudiov1beta1.VirtualMachine, raw map[string]string) {
	v, ok := raw[contracts.ProviderRawLinkedCloneDependentsKey]
	if !ok {
		return
	}
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || n < 0 {
		return
	}
	if n == 0 {
		meta.RemoveStatusCondition(&vm.Status.Conditions, k8s.ConditionLinkedClonesDependOnDisk)
		return
	}
	msg := fmt.Sprintf("%d other VM(s) on the hypervisor use this VM's disk as their backing file (linked clones of it): "+
		"powering this VM on while its linked clones are shut off corrupts them. Keep it powered off, or delete the linked clones "+
		"(a linked clone in another namespace also holds this VM's delete until it is removed, or this VM is detached with %s=true)",
		n, infravirtrigaudiov1beta1.VirtualMachineOrphanOnDeleteAnnotation)
	was := meta.IsStatusConditionTrue(vm.Status.Conditions, k8s.ConditionLinkedClonesDependOnDisk)
	meta.SetStatusCondition(&vm.Status.Conditions, metav1.Condition{
		Type:               k8s.ConditionLinkedClonesDependOnDisk,
		Status:             metav1.ConditionTrue,
		Reason:             k8s.ConditionLinkedClonesDependOnDisk,
		Message:            msg,
		ObservedGeneration: vm.Generation,
	})
	if !was {
		r.recordEvent(vm, corev1.EventTypeWarning, k8s.ConditionLinkedClonesDependOnDisk, msg)
	}
}

// retainForBlockedDelete keeps the finalizer of a VirtualMachine whose provider
// Delete was refused with VM_DISK_IN_USE (contracts.IsVMDiskInUse; any other
// Conflict is an ordinary failed delete) — other VMs on the hypervisor depend
// on it (e.g. linked clones backed by its disk) — and tells the owner why on the
// Ready condition and in a Warning event. The provider changed nothing, so the
// VM stays intact; the delete is re-checked every vmDeleteBlockedRetryInterval
// and completes once the dependent VMs are gone.
//
// For a clustered (routed) VM the DeleteBlocked condition says so too —
// True/DiskInUse, with a constant message — so a condition left by an earlier
// hold (HostUnreachable, DiskCheckFailed) never outlives its cause (A6.1 fix
// verification, N8). A single-host VM never carries DeleteBlocked.
func (r *VirtualMachineReconciler) retainForBlockedDelete(
	ctx context.Context,
	vm *infravirtrigaudiov1beta1.VirtualMachine,
	id string,
	err error,
	routed bool,
) ctrl.Result {
	log.FromContext(ctx).Info("Provider refused to delete the VM because other VMs depend on it; retaining finalizer",
		"id", id, "retryAfter", vmDeleteBlockedRetryInterval.String(), "error", err.Error())
	metrics.RecordError(errReasonProviderDelete, metrics.ComponentManager)
	msg := fmt.Sprintf("Provider refused to delete the VM: other VMs on its hypervisor depend on its disk (e.g. linked clones of it). "+
		"Delete them first, or set %s=true to detach this VM without deleting it (re-checking every %s). Provider detail: %s",
		infravirtrigaudiov1beta1.VirtualMachineOrphanOnDeleteAnnotation, vmDeleteBlockedRetryInterval, sanitizeProviderDetail(err))
	meta.SetStatusCondition(&vm.Status.Conditions, metav1.Condition{
		Type:               k8s.ConditionReady,
		Status:             metav1.ConditionFalse,
		Reason:             k8s.ReasonDeleteBlocked,
		Message:            msg,
		ObservedGeneration: vm.Generation,
	})
	if routed {
		meta.SetStatusCondition(&vm.Status.Conditions, metav1.Condition{
			Type:               k8s.ConditionDeleteBlocked,
			Status:             metav1.ConditionTrue,
			Reason:             k8s.ReasonDiskInUse,
			Message:            deleteBlockedMessages[k8s.ReasonDiskInUse],
			ObservedGeneration: vm.Generation,
		})
	} else {
		meta.RemoveStatusCondition(&vm.Status.Conditions, k8s.ConditionDeleteBlocked)
	}
	r.updateStatus(ctx, vm)
	r.recordEvent(vm, corev1.EventTypeWarning, eventReasonDeleteBlocked, msg)
	return ctrl.Result{RequeueAfter: vmDeleteBlockedRetryInterval}
}

// retainForUnavailableProvider decides the finalizer of a VirtualMachine being
// deleted whose Provider exists but has no usable client: getProviderInstance
// failed (the provider runtime is not Running or has no endpoint, or the TLS
// configuration, gRPC client or Validate call failed — as during every
// provider rollout or restart, or while the provider pod is down). No Delete
// was sent, so the hypervisor VM may still exist.
//
// With the force-delete escape hatch honoured (force, see
// forceDeleteHonoured) it returns retain == false and the caller removes the
// finalizer WITHOUT any provider call (logged loudly: the hypervisor VM may
// be left behind). Otherwise the finalizer is kept
// (retain == true) and the delete is retried with the blocked-VM backoff
// (blockedRetryBackoff: 15 s doubling to 5 min):
//
//   - a clustered (routed) VM is held like every other clustered delete:
//     DeleteBlocked=True/ProviderUnavailable and Ready=False/DeleteBlocked,
//     its backoff counted from when DeleteBlocked became True
//     (recordDeleteHold);
//   - a single-host VM, which never carries DeleteBlocked, gets
//     Ready=False/ProviderUnavailable, its backoff counted from its
//     deletionTimestamp.
//
// Either way the message is constant (deleteBlockedMessages) and names no
// endpoint or host, the cause goes to the log only, a Warning event is
// recorded only when the hold begins (or, clustered, its reason changes), and
// a repeated hold writes nothing. The retry comes from the returned
// RequeueAfter alone: a deleting VM's status writes do not re-trigger it
// (vmUpdateNeedsReconcile), while a force-delete or orphan-on-delete set while
// held — an annotation change — is acted on at once.
// The hold counts under the provider-resolve error reason, and both paths log
// providerUnavailableDeleteLogMessage with the cause, so one search of the
// manager log finds every such hold.
func (r *VirtualMachineReconciler) retainForUnavailableProvider(
	ctx context.Context,
	vm *infravirtrigaudiov1beta1.VirtualMachine,
	routed bool,
	force bool,
	err error,
) (ctrl.Result, bool) {
	logger := log.FromContext(ctx)
	metrics.RecordError(errReasonProviderResolve, metrics.ComponentManager)
	if force {
		logger.Error(err, "Cannot reach the provider to delete the VM but force-delete annotation is set; removing finalizer (the provider VM may be orphaned)",
			"id", vm.Status.ID, "annotation", forceDeleteAnnotation)
		return ctrl.Result{}, false
	}

	msg := deleteBlockedMessages[k8s.ReasonProviderUnavailable]
	if routed {
		return r.recordDeleteHold(ctx, vm, k8s.ReasonProviderUnavailable, msg, providerUnavailableDeleteLogMessage, err), true
	}

	persisted := vm.Status.DeepCopy()
	// Read before the condition is set: FindStatusCondition returns a pointer
	// into the slice that SetStatusCondition updates in place.
	prev := meta.FindStatusCondition(vm.Status.Conditions, k8s.ConditionReady)
	transition := prev == nil || prev.Status != metav1.ConditionFalse || prev.Reason != k8s.ReasonProviderUnavailable
	meta.SetStatusCondition(&vm.Status.Conditions, metav1.Condition{
		Type:               k8s.ConditionReady,
		Status:             metav1.ConditionFalse,
		Reason:             k8s.ReasonProviderUnavailable,
		Message:            msg,
		ObservedGeneration: vm.Generation,
	})
	meta.RemoveStatusCondition(&vm.Status.Conditions, k8s.ConditionDeleteBlocked)
	var since time.Time
	if vm.DeletionTimestamp != nil {
		since = vm.DeletionTimestamp.Time
	}
	retry := blockedRetryBackoff(since)
	logger.Info(providerUnavailableDeleteLogMessage,
		"id", vm.Status.ID, "reason", k8s.ReasonProviderUnavailable, "retryAfter", retry.String(), "error", err.Error())
	if statusDiffers(persisted, vm) {
		r.updateStatus(ctx, vm)
	}
	if transition {
		r.recordEvent(vm, corev1.EventTypeWarning, eventReasonDeleteBlocked, msg)
	}
	return ctrl.Result{RequeueAfter: retry}, true
}

// providerUnavailableDeleteLogMessage is the manager log line of a delete held
// because the VM's Provider could not be reached (retainForUnavailableProvider),
// single-host and clustered alike; docs/upgrading.md and
// docs/vm-provider-binding.md tell operators to search for it.
const providerUnavailableDeleteLogMessage = "Cannot reach the provider to delete the VM; retaining the finalizer"

// placementHostForLog is the host a clustered VM is bound or pending on, for
// the manager log only: no condition or event names a host (ADR-0007 A6,
// threat 5).
func placementHostForLog(vm *infravirtrigaudiov1beta1.VirtualMachine) string {
	if host := boundHost(vm); host != "" {
		return host
	}
	return pendingHost(vm)
}

// providerDeleteFailedMessage is the Ready message that replaces an earlier
// delete hold's Ready (a single-host Ready=False/ProviderUnavailable or
// DeleteBlocked, a clustered Ready=False/DeleteBlocked) once the Provider
// answers but its Delete fails for an ordinary reason (clearStaleDeleteHold).
// It is constant, so a repeated failure leaves the status unchanged: the
// delete is retried every vmDeleteRetryInterval. The provider's answer is in
// the manager log.
var providerDeleteFailedMessage = fmt.Sprintf("Delete in progress: the provider did not delete the hypervisor VM, so the "+
	"finalizer is kept and the delete is retried every %s (the manager log has the provider's answer). To release the "+
	"VirtualMachine without deleting the hypervisor VM, set %s=true (or %s=true); the hypervisor VM and its disks are "+
	"then left for manual removal", vmDeleteRetryInterval, infravirtrigaudiov1beta1.VirtualMachineOrphanOnDeleteAnnotation,
	forceDeleteAnnotation)

// clearStaleDeleteHold removes, from a VM whose provider Delete has just failed
// for an ordinary reason, a hold that no longer says why the delete waits: a
// clustered VM's DeleteBlocked condition (A6.1 fix verification, N8), and the
// Ready=False that went with any earlier hold — reason DeleteBlocked (every
// clustered hold, and a single-host DiskInUse refusal), ProviderUnavailable
// (a single-host VM whose Provider could not be reached), VMIsImageArtifact
// or OwnerStampUnreadable (a single-host refusal), or DeleteTaskFailed (an
// asynchronous Delete task that failed, its Delete now sent again). Ready then becomes
// Ready=False/ProviderError with the constant providerDeleteFailedMessage. It
// reports whether the status changed; a repeated failure changes nothing, so
// it is never rewritten (and never re-triggers the deleting VM) per retry.
func clearStaleDeleteHold(vm *infravirtrigaudiov1beta1.VirtualMachine) bool {
	changed := meta.RemoveStatusCondition(&vm.Status.Conditions, k8s.ConditionDeleteBlocked)
	c := meta.FindStatusCondition(vm.Status.Conditions, k8s.ConditionReady)
	staleReady := c != nil && (c.Reason == k8s.ReasonDeleteBlocked || c.Reason == k8s.ReasonProviderUnavailable ||
		c.Reason == k8s.ReasonVMIsImageArtifact || c.Reason == k8s.ReasonOwnerStampUnreadable ||
		c.Reason == k8s.ReasonDeleteTaskFailed)
	if !changed && !staleReady {
		return false
	}
	meta.SetStatusCondition(&vm.Status.Conditions, metav1.Condition{
		Type:               k8s.ConditionReady,
		Status:             metav1.ConditionFalse,
		Reason:             k8s.ReasonProviderError,
		Message:            providerDeleteFailedMessage,
		ObservedGeneration: vm.Generation,
	})
	return true
}

// removeFinalizer removes the VirtualMachine finalizer, completing deletion.
func (r *VirtualMachineReconciler) removeFinalizer(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine) (ctrl.Result, error) {
	logger := log.FromContext(ctx)
	if err := k8s.RemoveFinalizer(ctx, r.Client, vm, infravirtrigaudiov1beta1.VirtualMachineFinalizer); err != nil {
		logger.Error(err, "Failed to remove finalizer")
		metrics.RecordError(errReasonRemoveFinalizer, metrics.ComponentManager)
		return ctrl.Result{}, err
	}
	r.forgetUnsavedCreate(vm.UID)
	r.forgetDeleteTask(vm)
	r.diskLimitWarned.Delete(string(vm.UID))
	r.redactions.Delete(client.ObjectKeyFromObject(vm).String())

	logger.Info("VirtualMachine deleted successfully")
	return ctrl.Result{}, nil
}

// orphanOnDelete completes the deletion of a VirtualMachine that carries the
// orphan-on-delete annotation: the finalizer is removed WITHOUT resolving or
// calling any Provider, so the hypervisor VM (if any) is left in place,
// untouched and no longer managed. This is the supported way to un-adopt /
// detach a VM. It is logged and recorded as an event on the VM.
func (r *VirtualMachineReconciler) orphanOnDelete(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine) (ctrl.Result, error) {
	provider := placementProviderKey(vm)
	msg := fmt.Sprintf("%s=true: detaching without deleting the hypervisor VM (id %q, provider %s); it is left in place and no longer managed",
		infravirtrigaudiov1beta1.VirtualMachineOrphanOnDeleteAnnotation, vm.Status.ID, provider)
	log.FromContext(ctx).Info("Orphan-on-delete: removing the finalizer without a provider Delete",
		"id", vm.Status.ID, "provider", provider.String(), "annotation", infravirtrigaudiov1beta1.VirtualMachineOrphanOnDeleteAnnotation)
	r.recordEvent(vm, corev1.EventTypeNormal, eventReasonOrphaned, msg)
	return r.removeFinalizer(ctx, vm)
}

// eventReasonVMLeftOnHypervisor is the Warning event reason recorded when the
// force-delete annotation releases a VirtualMachine whose hypervisor VM was not
// (confirmed) deleted — the audit trail of every such release, like a
// VMSnapshot's SnapshotLeftOnHypervisor.
const eventReasonVMLeftOnHypervisor = "VMLeftOnHypervisor"

// Why a force-delete release left the hypervisor VM in place, as the
// VMLeftOnHypervisor event says it. Each is constant: no resolver, endpoint or
// host text ever goes into the event (ADR-0007 A6, threat 5); those are in the
// manager log.
const (
	vmLeftProviderUnavailable = "the manager could not reach its Provider, so no delete was sent"
	vmLeftDeleteFailed        = "the provider's Delete failed"
	vmLeftNotRoutable         = "no provider delete could be routed for it"
	vmLeftOwnDomainElsewhere  = "its own domain is on another host of its Provider, where no delete was sent"
)

// releaseLeavingHypervisorVM removes the finalizer of a VirtualMachine that
// carries the force-delete annotation although its hypervisor VM was not
// (confirmed) deleted — why is one of the vmLeft* constants — and, once the
// finalizer is gone, records a VMLeftOnHypervisor Warning event naming the VM,
// its provider id and Provider, and that the hypervisor VM may remain. The
// host is logged, never put in the event.
func (r *VirtualMachineReconciler) releaseLeavingHypervisorVM(
	ctx context.Context,
	vm *infravirtrigaudiov1beta1.VirtualMachine,
	why string,
) (ctrl.Result, error) {
	provider := placementProviderKey(vm)
	log.FromContext(ctx).Info("force-delete: removing the finalizer without a confirmed provider delete; the hypervisor VM may remain",
		"id", vm.Status.ID, "host", placementHostForLog(vm), "provider", provider.String(), "cause", why,
		"annotation", forceDeleteAnnotation)
	res, err := r.removeFinalizer(ctx, vm)
	if err != nil {
		return res, err
	}
	r.recordEvent(vm, corev1.EventTypeWarning, eventReasonVMLeftOnHypervisor, fmt.Sprintf(
		"%s=true: VirtualMachine %s/%s was removed without a confirmed provider delete (%s); its hypervisor VM "+
			"(id %q, Provider %s) may remain, unmanaged — check for it and remove it by hand",
		forceDeleteAnnotation, vm.Namespace, vm.Name, why, vm.Status.ID, provider))
	return res, nil
}

// vmDependencies are the objects a VirtualMachine references, resolved for
// one reconcile.
type vmDependencies struct {
	provider *infravirtrigaudiov1beta1.Provider
	class    *infravirtrigaudiov1beta1.VMClass
	image    *infravirtrigaudiov1beta1.VMImage
	networks []*infravirtrigaudiov1beta1.VMNetworkAttachment

	// classRefusal and imageRefusal hold, for a BOUND VM, the
	// *ConsumerNotAllowedError of a VMClass / VMImage in another namespace
	// that does not (or no longer) select the VM's; class / image is then nil.
	// Their grant is enforced where their content is used — the class at a
	// reconfigure, both at a (re-)create — so revoking a share does not stop
	// describe and power of a VM created from it. See getDependencies.
	classRefusal, imageRefusal error
}

// createRefusal is the refusal that keeps deps from being used to create (or
// re-create) the VM: the class's, then the image's; nil when both may be used.
func (d vmDependencies) createRefusal() error {
	if d.classRefusal != nil {
		return d.classRefusal
	}
	return d.imageRefusal
}

// getDependencies fetches all required dependencies for the VM.
//
// The Provider, VMClass and VMImage may be in another namespace only when that
// object's spec.consumerNamespaceSelector selects the VM's namespace
// (getForConsumer); a cross-namespace object that does not exist is refused
// the same way. When to refuse:
//
//   - the Provider: always — every provider call goes through it, so an
//     ungranted Provider returns a *ConsumerNotAllowedError and the caller
//     makes no provider call, bound VM or not;
//   - the VMClass and VMImage of an UNBOUND VM: here, before anything is
//     created from them;
//   - the VMClass and VMImage of a BOUND VM: only where their content is used
//     (vmDependencies.classRefusal / imageRefusal). The VM exists already, so
//     describing and powering it uses neither.
//
// Networks are always in the VM's own namespace.
func (r *VirtualMachineReconciler) getDependencies(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine) (vmDependencies, error) {
	var deps vmDependencies
	bound := vmIsBound(vm)

	// Get Provider
	provider := &infravirtrigaudiov1beta1.Provider{}
	providerKey := vmProviderKey(vm)
	if err := getForConsumer(ctx, r.Client, providerKey, provider, vm.Namespace); err != nil {
		if isConsumerNotAllowed(err) {
			return deps, err
		}
		if errors.IsNotFound(err) {
			// Provider doesn't exist yet - preserve the NotFound error for proper handling upstream
			return deps, fmt.Errorf("provider %s not found (namespace: %s): %w", vm.Spec.ProviderRef.Name, providerKey.Namespace, err)
		}
		return deps, fmt.Errorf("failed to get provider %s: %w", vm.Spec.ProviderRef.Name, err)
	}
	deps.provider = provider

	// Get VMClass
	vmClass := &infravirtrigaudiov1beta1.VMClass{}
	classKey := types.NamespacedName{Namespace: vm.Namespace, Name: vm.Spec.ClassRef.Name}
	if key, ok := vmClassKey(vm); ok {
		classKey = key
	}
	if err := getForConsumer(ctx, r.Client, classKey, vmClass, vm.Namespace); err != nil {
		switch {
		case isConsumerNotAllowed(err) && bound:
			deps.classRefusal, vmClass = err, nil
		case isConsumerNotAllowed(err):
			return deps, err
		default:
			return deps, fmt.Errorf("failed to get vmclass %s: %w", vm.Spec.ClassRef.Name, err)
		}
	}
	deps.class = vmClass

	// Get VMImage (only if ImageRef is specified, not ImportedDisk)
	if imageKey, ok := vmImageKey(vm); ok {
		vmImage := &infravirtrigaudiov1beta1.VMImage{}
		if err := getForConsumer(ctx, r.Client, imageKey, vmImage, vm.Namespace); err != nil {
			switch {
			case isConsumerNotAllowed(err) && bound:
				deps.imageRefusal, vmImage = err, nil
			case isConsumerNotAllowed(err):
				return deps, err
			default:
				return deps, fmt.Errorf("failed to get vmimage %s: %w", vm.Spec.ImageRef.Name, err)
			}
		}
		deps.image = vmImage
	} else if vm.Spec.ImageRef != nil {
		// An image reference with an empty name names nothing: report it the
		// way the lookup always has.
		return deps, fmt.Errorf("failed to get vmimage %q: empty name", vm.Spec.ImageRef.Name)
	}

	// Get VMNetworkAttachments (only for networks that have networkRef specified)
	var networks []*infravirtrigaudiov1beta1.VMNetworkAttachment
	for _, netRef := range vm.Spec.Networks {
		if netRef.NetworkRef != nil {
			network := &infravirtrigaudiov1beta1.VMNetworkAttachment{}
			netKey := types.NamespacedName{
				Name:      netRef.NetworkRef.Name,
				Namespace: vm.Namespace,
			}
			if err := r.Get(ctx, netKey, network); err != nil {
				return deps, fmt.Errorf("failed to get vmnetworkattachment %s: %w", netRef.NetworkRef.Name, err)
			}
			networks = append(networks, network)
		} else {
			// No networkRef - append nil to maintain index alignment with vm.Spec.Networks
			networks = append(networks, nil)
		}
	}

	deps.networks = networks
	return deps, nil
}

// createVM creates a new VM using the provider.
//
// For a clustered ("brain-in-operator") provider (providerCR.Spec.Topology ==
// cluster, ADR-0007 P1) it first schedules the VM onto a host in the provider's
// HostPool and threads the chosen host to the wire as CreateRequest.TargetHostID
// (D4), then records the binding on status.placement ONLY after Create confirms
// the VM (honesty-first, D3). For a single-host / thin-client provider (the
// default topology) this is byte-for-byte the original path: no scheduling, an
// empty TargetHostID, and no status.placement write.
func (r *VirtualMachineReconciler) createVM(
	ctx context.Context,
	vm *infravirtrigaudiov1beta1.VirtualMachine,
	provider contracts.Provider,
	providerCR *infravirtrigaudiov1beta1.Provider,
	vmClass *infravirtrigaudiov1beta1.VMClass,
	vmImage *infravirtrigaudiov1beta1.VMImage,
	networks []*infravirtrigaudiov1beta1.VMNetworkAttachment,
) (ctrl.Result, error) {
	return r.createVMOn(ctx, vm, provider, providerCR, vmClass, vmImage, networks, nil, createAttempt{})
}

// createVMOn is createVM with, for a clustered VM placed for the first time,
// the VM's own domain the pre-schedule check found (discovered, ADR-0007 A6,
// R4): its host is recorded as the pending host, at the domain's own size,
// instead of scheduling one. nil schedules as usual; single-host providers
// never get one. A single-host Create is sent only after its create marker is
// recorded (requestCreate, attempt).
func (r *VirtualMachineReconciler) createVMOn(
	ctx context.Context,
	vm *infravirtrigaudiov1beta1.VirtualMachine,
	provider contracts.Provider,
	providerCR *infravirtrigaudiov1beta1.Provider,
	vmClass *infravirtrigaudiov1beta1.VMClass,
	vmImage *infravirtrigaudiov1beta1.VMImage,
	networks []*infravirtrigaudiov1beta1.VMNetworkAttachment,
	discovered *contracts.VMInfo,
	attempt createAttempt,
) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	// Validate that either ImageRef or ImportedDisk is specified
	if vm.Spec.ImageRef == nil && vm.Spec.ImportedDisk == nil {
		err := fmt.Errorf("either imageRef or importedDisk must be specified")
		logger.Error(err, "Invalid VM specification")
		setCreateFailure(vm, k8s.ReasonProviderError, err.Error())
		r.updateStatus(ctx, vm)
		return ctrl.Result{}, err
	}

	// Validate mutual exclusivity
	if vm.Spec.ImageRef != nil && vm.Spec.ImportedDisk != nil {
		err := fmt.Errorf("imageRef and importedDisk are mutually exclusive")
		logger.Error(err, "Invalid VM specification")
		setCreateFailure(vm, k8s.ReasonProviderError, err.Error())
		r.updateStatus(ctx, vm)
		return ctrl.Result{}, err
	}

	// A migration's target waiting for its import (an empty diskID with a
	// migrationRef, ADR-0007 Addendum B) is never created. One whose migration
	// is gone, or did not create it, is not even placed (fail closed); a
	// single-host or thin-client target never waits this way (its migration
	// imports first), so it is held too.
	clustered := isClusterTopology(providerCR)
	waitingForImport := awaitingMigrationImport(vm)
	if waitingForImport {
		migration, merr := r.importingMigrationFor(ctx, vm)
		if merr != nil {
			return ctrl.Result{}, merr
		}
		if migration == nil {
			return r.holdForImport(ctx, vm, k8s.ReasonMigrationNotFound, migrationNotFoundMessage), nil
		}
		if !clustered {
			return r.holdForImport(ctx, vm, k8s.ReasonWaitingForImport, waitingForImportMessage), nil
		}
	}

	// Build create request
	req, err := r.buildCreateRequest(ctx, vm, providerCR, vmClass, vmImage, networks)
	if err != nil {
		logger.Error(err, "Failed to build create request")
		if contracts.IsInvalidSpec(err) {
			// A VMClass value out of range (e.g. memory at or above its
			// maximum) only changes with an edit: surface it as a validation
			// error and re-check on the slower spec cadence.
			setCreateFailure(vm, k8s.ReasonValidationError,
				fmt.Sprintf("Failed to build create request: %s", providerErrorMessage(err)))
			r.updateStatus(ctx, vm)
			return ctrl.Result{RequeueAfter: vmCreateInvalidSpecRetryInterval}, nil
		}
		setCreateFailure(vm, k8s.ReasonProviderError, fmt.Sprintf("Failed to build create request: %v", err))
		r.updateStatus(ctx, vm)
		return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
	}

	// ADR-0007 P1 (D4): a clustered provider's VMs are scheduled onto a specific
	// host by the operator BEFORE Create. Resolve the host and set
	// req.TargetHostID here; a single-host / thin-client provider skips this
	// entirely (topology defaults to single), leaving TargetHostID empty and
	// status.placement untouched — today's path, unchanged.
	if clustered {
		host := pendingHost(vm)
		if host == "" {
			// An earlier pick whose pendingHost write the cache does not show
			// yet is resolved first; the VM is never placed twice (G2).
			if res, held, rerr := r.resolveUnsettledPlacement(ctx, vm, providerCR); held {
				return res, rerr
			}
			// ADR-0007 A6, R1: the restore marker names this VM's own UID
			// before its first pendingHost write, so a backup or an exported
			// manifest of it carries the UID it entered placement under.
			if res, ok, merr := r.markPlacementUID(ctx, vm); !ok {
				return res, merr
			}
			var (
				p    *clusterPlacement
				res  ctrl.Result
				perr error
			)
			if discovered != nil {
				// R4 found this VM's own domain there: record that host, never
				// a host the scheduler chose (no capacity admission; the
				// domain already runs there). The create retry binds it.
				p, res, perr = r.discoveredPlacement(ctx, vm, providerCR, req, *discovered)
			} else {
				p, res, perr = r.resolveClusterPlacement(ctx, vm, providerCR, req, networks)
			}
			if perr != nil {
				// An unexpected infrastructure error (e.g. a List failed). Bubble it
				// so the reconcile records an error outcome and backs off; do NOT
				// create.
				return ctrl.Result{}, perr
			}
			if p == nil {
				// Not schedulable or misconfigured: resolveClusterPlacement has
				// already set the Provisioning=False condition and persisted
				// status. Requeue WITHOUT creating — never bind a host the
				// scheduler did not choose.
				return res, nil
			}
			// ADR-0007 Addendum A, A2: durably record the attempted host BEFORE
			// Create, so a retry after a lost status write (or a Create that ran
			// past its deadline) lands on this same host instead of a second one.
			// recordPendingHost releases the assumption resolveClusterPlacement
			// made only when the write provably did not land.
			if res, recorded, rerr := r.recordPendingHost(ctx, vm, providerCR, p); !recorded {
				return res, rerr
			}
			host = p.hostID
			req = reattachRequest(vm, req)
		} else {
			// A re-attach (ADR-0007 A6, R4) is sent at the size of the domain
			// it binds, which is the size recorded with its pending host.
			req = reattachRequest(vm, req)
			// A create is already in flight on host: reuse it as-is. The
			// scheduler is NOT re-run for such a VM (A2). The CRD freezes the
			// VM's classRef and resources while it is pending, but not the
			// VMClass's content: a retry that has grown beyond the size it was
			// admitted at is not sent (review N3).
			if res, grown := r.refuseGrownPendingCreate(ctx, vm, host, req); grown {
				return res, nil
			}
			logger.Info("Retrying clustered create on its pending host (not re-scheduling)", "host", host)
		}
		req.TargetHostID = host
		// Placed, with its capacity reserved on host: a migration target waits
		// there, without a Create, until its migration has imported the disk
		// to host and recorded it (ADR-0007 Addendum B, B1).
		if waitingForImport {
			return r.holdForImport(ctx, vm, k8s.ReasonWaitingForImport, waitingForImportMessage), nil
		}
		// An admission an earlier manager instance recorded is revalidated
		// before its Create is sent (ADR-0007 A5): a deposed leader's late
		// pendingHost write never authorizes one by itself.
		if res, held, err := r.holdInheritedCreate(ctx, vm, providerCR, vmClass); held {
			return res, err
		}
	} else {
		// A single-host Create is sent only once its marker is recorded.
		res, ok := r.requestCreate(ctx, vm, providerCR, attempt)
		if !ok {
			return res, nil
		}
		r.recordConfirmedCreate(vm, attempt)
		// The provider's answer is recorded only while the VM still waits
		// for it under this marker (writeCreateAnswer).
		attempt.sentMarkerID = markerAttemptID(vm)
	}

	// The VM now records its use of the Provider (its create marker, or its
	// pending host), so the Provider's in-use finalizer holds a deletion that
	// begins from here on. One that began earlier — which the cached Provider
	// may not show yet — is caught by re-reading it live: nothing is created
	// through a Provider being deleted (ADR-0010).
	if res, held := r.holdIfProviderDeletingLive(ctx, vm, providerCR, !clustered, attempt); held {
		return res, nil
	}

	// A Provider that requires operation identity gets the Create as a
	// signed operation, recorded as an attempt marker before it is sent
	// (instead of the unsigned Create below).
	if clustered && identityRequired(providerCR) {
		return r.startIdentityCreate(ctx, vm, providerCR, provider, vmClass, req)
	}

	// Create VM
	resp, err := provider.Create(ctx, req)
	// What the answer depends on, for the backoff of a refusal
	// (handleRejectedCreate).
	inputs := createRefusalInputs(vm, providerCR, vmClass, vmImage, networks)
	if err != nil && clustered {
		// A migration target whose disk was imported to its pending host is
		// pinned there (ADR-0007 Addendum B, B1.2): no slice-2 exclusion and no
		// A6.2 move. A name conflict holds it for an operator; its own domain
		// elsewhere takes the own-domain hold below (which keeps its delete
		// from leaving that domain running), never the move.
		pinned, perr := r.importedDiskPinned(ctx, vm)
		if perr != nil {
			return ctrl.Result{}, perr
		}
		if pinned && contracts.IsConflict(err) && !contracts.IsVMPreviousIncarnation(err) {
			return r.holdImportedDiskPinned(ctx, vm, req.TargetHostID, err), nil
		}
		// The VM's own domain is on another host than its pending host
		// (ADR-0007 A6.2): R4's lookup moves the pending host there when it
		// finds exactly that domain, so no administrator edits status;
		// otherwise the own-domain hold below applies.
		if contracts.IsVMOwnDomainElsewhere(err) && !pinned {
			if res, moved, merr := r.moveToOwnDomain(ctx, vm, providerCR, provider, req, req.TargetHostID); moved || merr != nil {
				return res, merr
			}
		}
		return r.handleClusteredCreateError(ctx, vm, req.TargetHostID, inputs, err)
	}
	if err != nil {
		// Honesty-first (ADR-0007 D3): Create failed, so we do NOT write
		// status.placement — it stays whatever it was (unset on a first attempt),
		// never claiming a host the provider has not accepted the VM on. Nor do
		// we write Status.ID: a VM whose create was refused is bound to nothing,
		// so deleting it never reaches provider.Delete (handleDeletion gates on
		// Status.ID) and cannot touch the colliding hypervisor VM.
		// A Conflict answering a re-send leaves the outcome unknown: the
		// marker stays (createOutcomeKnown).
		// Every answer below is recorded with writeCreateAnswer, so an edit
		// of the VM made while the provider ran the Create does not lose it.
		if res, handled := r.handleRejectedCreate(ctx, vm, inputs, err, attempt); handled {
			return res, nil
		}
		// A retryable VM_DISK_CHECK_FAILED / VM_OPERATION_FAILED is retried
		// with a backoff, not every few seconds (holdCreateBackoff).
		if res, held := r.holdCreateBackoff(ctx, vm, err, attempt); held {
			return res, nil
		}
		// A definite NotFound, NotSupported, Unauthorized or QuotaExceeded
		// refusal is re-sent on the create-refusal backoff, not every 5 s
		// (createRefusalPaced).
		if createRefusalPaced(err) {
			return r.paceRefusedCreate(ctx, vm, inputs, err, attempt), nil
		}
		logger.Error(err, "Failed to create VM")
		reason, requeueAfter := providerFailureOutcome(err)
		if !createOutcomeKnown(err, attempt) {
			// The provider did not refuse it: the Create may have made a VM.
			// The create marker stays (Provisioning=True/CreateRequested);
			// Ready says why the VM is not created yet.
			k8s.SetReadyCondition(&vm.Status.Conditions, metav1.ConditionFalse, reason,
				"Failed to create VM: "+providerFailureDetail(err), vm.Generation)
			r.writeCreateAnswer(ctx, vm, attempt)
			return ctrl.Result{RequeueAfter: requeueAfter}, nil
		}
		k8s.SetProvisioningCondition(&vm.Status.Conditions, metav1.ConditionFalse, reason,
			"Failed to create VM: "+providerFailureDetail(err), vm.Generation)
		r.writeCreateAnswer(ctx, vm, attempt)
		return ctrl.Result{RequeueAfter: requeueAfter}, nil
	}

	// Update status. The Provider the VM is bound through is recorded in the
	// same status write as its id.
	vm.Status.ID = resp.ID
	recordBoundProvider(vm, providerCR)
	// Initialize current resources to track for future resize detection. A
	// re-attach (ADR-0007 A6, R4) bound an existing domain at its own size —
	// or, had it vanished meanwhile, created one at that size — so that size
	// is recorded, and a Reconfigure through the resize gate converges it to
	// the spec.
	if clustered && isReattachPlacement(vm.Status.Placement) {
		recordReattachedSize(vm)
	} else {
		r.updateCurrentResources(vm, vmClass)
	}

	// Record the placement binding now that the provider has confirmed the VM is
	// on the chosen host (ADR-0007 D3, honesty-first): promote pendingHost into
	// host and clear pendingHost (A2). Set only on the clustered path;
	// single-host VMs leave status.placement nil.
	if clustered {
		promotePendingHost(vm, req.TargetHostID)
	}

	if resp.TaskRef != "" {
		vm.Status.LastTaskRef = resp.TaskRef
	}
	// The Create's outcome replaces the create marker.
	setCreateOutcome(vm, resp.TaskRef != "")

	// A single-host VM has no record of its create other than this one: it
	// must not be lost (recordCreatedVM). A clustered VM's pendingHost,
	// written before the Create, already makes a retry land on the same host.
	if !clustered {
		return r.recordCreatedVM(ctx, vm)
	}
	r.updateStatus(ctx, vm)
	return ctrl.Result{RequeueAfter: createdDescribeFallback}, nil
}

// handleRejectedCreate handles a provider Create that failed with a
// NON-retryable error and reports whether it did. Two classes qualify:
//
//   - Conflict (gRPC AlreadyExists): the provider-side name is already taken by
//     a VM this VirtualMachine does not own — e.g. a libvirt domain of the same
//     name created by another namespace/tenant, or never created by VirtRigaud.
//     The provider deliberately refused to bind to it.
//   - InvalidSpec (gRPC InvalidArgument): the request can never succeed as-is —
//     e.g. a VirtualMachine name libvirt would resolve as a domain ID or UUID.
//
// Both set Ready=False and Provisioning=False with a specific reason and the
// provider's (non-secret) message, stamped with ObservedGeneration, and requeue
// on a slower cadence than the 5s transient-error path, so an unresolvable
// create does not hot-loop against the provider: a Conflict every
// vmCreateConflictRetryInterval, an InvalidSpec on the backoff of
// createRefusalBackoff for inputs (the request's createRefusalInputs), whose
// next re-check the message names (createRefusalMessage). Status.ID is left
// empty. Any other error returns handled=false and keeps the existing
// transient-retry path.
//
// attempt is the Create the answer is for. An answer whose outcome is not
// known (createOutcomeKnown: the answer to a re-send, which leaves the earlier
// attempt's outcome unknown) is recorded on Ready only, keeping the create
// marker. The status is written with writeCreateAnswer.
func (r *VirtualMachineReconciler) handleRejectedCreate(
	ctx context.Context,
	vm *infravirtrigaudiov1beta1.VirtualMachine,
	inputs string,
	err error,
	attempt createAttempt,
) (ctrl.Result, bool) {
	keepMarker := !createOutcomeKnown(err, attempt)
	// Surface the provider's categorized message, not err.Error() (which also
	// embeds the raw gRPC status chain), made safe for status: URL userinfo
	// removed, one line, bounded (sanitizeProviderDetail).
	detail := sanitizeProviderDetail(err)
	var (
		reason     string
		retryAfter time.Duration
		msg        string
	)
	switch {
	case contracts.IsConflict(err):
		reason, retryAfter = k8s.ReasonProviderConflict, vmCreateConflictRetryInterval
		msg = fmt.Sprintf("Provider rejected VM create (non-retryable; re-checking every %s): %s", retryAfter, detail)
	case contracts.IsInvalidSpec(err):
		var next time.Time
		reason = k8s.ReasonValidationError
		retryAfter, next = r.recordCreateRefusal(vm, inputs, detail)
		msg = createRefusalMessage(createRefusalHeadRejected, retryAfter, next, detail)
	default:
		return ctrl.Result{}, false
	}

	log.FromContext(ctx).Info("Provider rejected VM create with a non-retryable error; not binding and backing off",
		"reason", reason, "retryAfter", retryAfter.String(), "error", err.Error())
	metrics.RecordError(errReasonProviderCreateRejected, metrics.ComponentManager)

	condTypes := []string{k8s.ConditionReady, k8s.ConditionProvisioning}
	if keepMarker {
		condTypes = condTypes[:1]
	}
	for _, condType := range condTypes {
		meta.SetStatusCondition(&vm.Status.Conditions, metav1.Condition{
			Type:               condType,
			Status:             metav1.ConditionFalse,
			Reason:             reason,
			Message:            msg,
			ObservedGeneration: vm.Generation,
		})
	}
	r.writeCreateAnswer(ctx, vm, attempt)
	return ctrl.Result{RequeueAfter: retryAfter}, true
}

// resolveClusterPlacement schedules vm onto a host in providerCR's HostPool for a
// clustered provider (ADR-0007 P1, D4) and returns the chosen binding.
//
// Contract:
//   - success → (*clusterPlacement, ctrl.Result{}, nil); the caller sends the host
//     as CreateRequest.TargetHostID and writes status.placement after Create.
//   - not schedulable / misconfigured → (nil, requeueResult, nil); this function
//     has ALREADY set the Provisioning=False condition and persisted status, and
//     the caller must requeue WITHOUT calling Create (never bind a host the
//     scheduler did not choose).
//   - unexpected infrastructure error (a List/Get failed) → (nil, ctrl.Result{},
//     err); the caller bubbles it.
//
// It never mutates any Host / HostPool / VMPlacementPolicy (read-only inputs) and
// never writes status.placement (that is the caller's job: pendingHost before
// Create, host after it). On success it records an assumption of the pick in
// the reconciler's assume cache, which the caller must forget if the
// pendingHost write fails (ADR-0007 Addendum A, scheduler-accuracy amendment).
func (r *VirtualMachineReconciler) resolveClusterPlacement(
	ctx context.Context,
	vm *infravirtrigaudiov1beta1.VirtualMachine,
	providerCR *infravirtrigaudiov1beta1.Provider,
	req contracts.CreateRequest,
	networks []*infravirtrigaudiov1beta1.VMNetworkAttachment,
) (*clusterPlacement, ctrl.Result, error) {
	logger := log.FromContext(ctx)

	// Clustered objects (HostPool, Host, their credential Secrets) live in the
	// clustered Provider's namespace — the same-namespace model enforced by the
	// Host/HostPool schema (LocalObjectReference providerRef). providerCR was
	// resolved from vm.spec.providerRef (namespace defaulting to the VM's), so
	// its namespace — NOT the VM's — is where the pool and hosts are looked up.
	// Looking in the VM's namespace instead would (a) fail to find the pool for
	// a VM that references a Provider in another namespace, and (b) let a
	// tenant's own namespace-local HostPool/Hosts that merely share the
	// Provider's NAME steer placement for someone else's Provider.
	clusterNS := providerCR.Namespace

	// (a) Resolve the provider's HostPool. v1 assumes EXACTLY ONE HostPool per
	// clustered provider; zero or many is a misconfiguration the operator refuses
	// to guess through (multi-pool selection is a deferred follow-up).
	var poolList infravirtrigaudiov1beta1.HostPoolList
	if err := r.List(ctx, &poolList, client.InNamespace(clusterNS)); err != nil {
		return nil, ctrl.Result{}, fmt.Errorf("list HostPools in namespace %s: %w", clusterNS, err)
	}
	var pools []*infravirtrigaudiov1beta1.HostPool
	for i := range poolList.Items {
		p := &poolList.Items[i]
		// Defense in depth: the List is namespace-scoped, but a pool belongs to
		// this Provider only if it is in the Provider's namespace AND names it.
		if p.Namespace == clusterNS && p.Spec.ProviderRef.Name == providerCR.Name {
			pools = append(pools, p)
		}
	}
	switch {
	case len(pools) == 0:
		msg := fmt.Sprintf("clustered provider %q has no HostPool in namespace %s", providerCR.Name, clusterNS)
		logger.Info("Cannot schedule VM: " + msg)
		k8s.SetProvisioningCondition(&vm.Status.Conditions, metav1.ConditionFalse, k8s.ReasonNoHostPool, msg, vm.Generation)
		metrics.RecordError(errReasonPlacement, metrics.ComponentManager)
		r.updatePlacementStatus(ctx, vm)
		return nil, ctrl.Result{RequeueAfter: placementConfigRetryInterval}, nil
	case len(pools) > 1:
		msg := fmt.Sprintf("clustered provider %q has %d HostPools in namespace %s; v1 supports exactly one pool per clustered provider (multi-pool is deferred)", providerCR.Name, len(pools), clusterNS)
		logger.Info("Cannot schedule VM: " + msg)
		k8s.SetProvisioningCondition(&vm.Status.Conditions, metav1.ConditionFalse, k8s.ReasonMultipleHostPools, msg, vm.Generation)
		metrics.RecordError(errReasonPlacement, metrics.ComponentManager)
		r.updatePlacementStatus(ctx, vm)
		return nil, ctrl.Result{RequeueAfter: placementConfigRetryInterval}, nil
	}
	pool := pools[0]

	// (b) List the pool's candidate Hosts (with their live status). The scheduler
	// filters/scores them; it does not fetch them.
	// Hosts are looked up in the Provider's namespace, and a candidate must be
	// in the chosen pool AND fronted by this Provider: only such a host is in
	// the Provider's rendered inventory, so binding any other would send the
	// provider a TargetHostID it cannot route.
	var hostList infravirtrigaudiov1beta1.HostList
	if err := r.List(ctx, &hostList, client.InNamespace(clusterNS)); err != nil {
		return nil, ctrl.Result{}, fmt.Errorf("list Hosts in namespace %s: %w", clusterNS, err)
	}
	var candidates []infravirtrigaudiov1beta1.Host
	for i := range hostList.Items {
		h := &hostList.Items[i]
		if h.Namespace == clusterNS && h.Spec.PoolRef.Name == pool.Name && h.Spec.ProviderRef.Name == providerCR.Name {
			c := *h
			if !c.DeletionTimestamp.IsZero() {
				// A Host being deleted is treated as cordoned: new VMs must not be
				// placed on it, or they would keep re-arming its in-use finalizer
				// and block the deletion indefinitely (ADR-0007 Addendum A, A1).
				c.Spec.Schedulable = false
			}
			candidates = append(candidates, c)
		}
	}

	// (c) Resolve the optional VMPlacementPolicy (spec.placementRef). A dangling
	// ref is a misconfiguration, not "no policy".
	var policy *infravirtrigaudiov1beta1.VMPlacementPolicy
	if vm.Spec.PlacementRef != nil {
		policy = &infravirtrigaudiov1beta1.VMPlacementPolicy{}
		key := types.NamespacedName{Name: vm.Spec.PlacementRef.Name, Namespace: vm.Namespace}
		if err := r.Get(ctx, key, policy); err != nil {
			if errors.IsNotFound(err) {
				msg := fmt.Sprintf("referenced VMPlacementPolicy %q not found in namespace %s", vm.Spec.PlacementRef.Name, vm.Namespace)
				logger.Info("Cannot schedule VM: " + msg)
				k8s.SetProvisioningCondition(&vm.Status.Conditions, metav1.ConditionFalse, k8s.ReasonPlacementPolicyNotFound, msg, vm.Generation)
				metrics.RecordError(errReasonPlacement, metrics.ComponentManager)
				r.updatePlacementStatus(ctx, vm)
				return nil, ctrl.Result{RequeueAfter: placementConfigRetryInterval}, nil
			}
			return nil, ctrl.Result{}, fmt.Errorf("get VMPlacementPolicy %s: %w", vm.Spec.PlacementRef.Name, err)
		}
	}

	// CurrentBinding drives the scheduler's D4 idempotent re-selection: a VM
	// already bound to a still-feasible host re-selects it without churn.
	// ExcludedHosts are the hosts where a Create of this VM was refused with a
	// name conflict (ADR-0007 Addendum A, A2 amendment); they are never chosen.
	currentBinding := ""
	var excludedHosts []string
	if vm.Status.Placement != nil {
		currentBinding = vm.Status.Placement.Host
		excludedHosts = vm.Status.Placement.ExcludedHosts
	}
	// A migration target whose migration already imported its disk to a host
	// (importTarget.host) is placed on that host only (ADR-0007 Addendum B):
	// a pending host an administrator cleared, or the target of a retry that
	// kept its landed disk, never moves to a host without the disk.
	requiredHost, err := r.migrationImportHost(ctx, vm)
	if err != nil {
		return nil, ctrl.Result{}, err
	}

	// (d) Resources: the effective size buildCreateRequest already resolved
	// (effectiveResources: the VMClass with any spec.resources override
	// applied, no duplicate parse) — what Create sends, and the size this VM
	// counts at while its create is pending (pendingFootprint), when the CRD
	// keeps both immutable — with memory raised to the balloon ceiling the
	// Create provisions when the VMClass enables memory hot-add (review N1).
	// RequiredNetworks are the VM's resolved network identities as D6
	// host-visibility constraints. RequiredStoragePools and
	// RequiredMachineType are deliberately left empty — see the TODO below.
	effective := withMinimum(scheduler.ResourceRequest{CPU: req.Class.CPU, MemoryMiB: int64(req.Class.MemoryMiB)})
	ceiling := memoryCeilingFor(requestsMemoryHotAdd(req), effective.MemoryMiB)
	schedReq := scheduler.Request{
		Resources:        withMemoryCeiling(effective, ceiling),
		Policy:           policy,
		Pool:             pool.Spec,
		Candidates:       candidates,
		CurrentBinding:   currentBinding,
		ExcludedHosts:    excludedHosts,
		RequiredNetworks: requiredNetworksForScheduling(networks),
		// A migration target needs room for its source disk on the host its
		// import lands on (ADR-0007 Addendum B, B7.4).
		RequiredStorageBytes: importedDiskPlacementBytes(vm),
		RequiredHost:         requiredHost,
		// The hosts of a Provider whose type runs a per-host agent are
		// rejected when their last successful sync is older than the
		// maximum host inventory age (a stalled Host controller cannot keep
		// a Ready health alive).
		HeartbeatMaxAge: placementHeartbeatMaxAge(providerCR, r.HostAnswers),
		// The same hosts are rejected while their default storage pool is
		// not ready (StorageReady=False from a verified answer).
		RequireStorageReady: hostInventoryInScope(providerCR),
		Now:                 r.now(),
		// TODO(ADR-0007 D6): wire RequiredStoragePools and RequiredMachineType once
		// there is an unambiguous mapping. A VM's disks carry no storage-pool name
		// (DiskSpec.StorageClass is a k8s StorageClass, not a libvirt/NFS pool) and
		// VMClass carries no machine type (only Firmware), so inventing either
		// mapping would be a bug. The scheduler treats empty as "no constraint",
		// which is the honest, correct behavior until those inputs exist.
	}

	// (e) Read what is committed, schedule and assume — under the Provider's
	// assume lock (ADR-0007 Addendum A, scheduler-accuracy amendment).
	// Committed = every VM of this Provider, in any namespace, bound or pending
	// on a host, plus the placements other reconciles have chosen but whose
	// pendingHost write the informer cache does not show yet. The lock covers
	// informer-cache reads and in-memory work only, never an API call: it is
	// released right after Schedule (and Assume), before any status write here
	// and before the caller's pendingHost write. A reconcile that cannot get it
	// within placementLockWait requeues shortly instead of parking its worker.
	providerNN := types.NamespacedName{Namespace: providerCR.Namespace, Name: providerCR.Name}
	providerKey := providerNN.String()
	result, locked, err := r.scheduleUnderLock(ctx, r.placementAssumptions(), providerKey, providerNN, vm, &schedReq)
	if !locked {
		logger.V(1).Info("Provider's placement lock is busy; requeueing", "provider", providerKey)
		return nil, ctrl.Result{RequeueAfter: placementLockBusyRetry()}, nil
	}
	if stderrors.Is(err, errPlacementUnresolved) {
		logger.Info("An earlier placement of this VM is not resolved yet; not placing it again", "provider", providerKey)
		return nil, ctrl.Result{RequeueAfter: placementWriteRecheckInterval}, nil
	}
	var infraErr *placementInfraError
	if stderrors.As(err, &infraErr) {
		return nil, ctrl.Result{}, infraErr.err
	}
	if err != nil {
		if scheduler.AllExcluded(err) {
			// Every candidate is a host where a Create of this VM was refused with
			// a name conflict. Nothing the operator can do on its own will change
			// that, so report it on Placed and re-check slowly — no hot loop.
			msg := fmt.Sprintf("every candidate host in pool %q is excluded for this VM (a create there was refused: "+
				"a same-named domain this VirtualMachine does not own exists on it): %s. Resolve the name conflicts "+
				"(or rename the VirtualMachine) and clear status.placement.excludedHosts",
				pool.Name, strings.Join(excludedHosts, ", "))
			logger.Info("Cannot schedule VM: " + msg)
			setPlacedCondition(vm, metav1.ConditionFalse, k8s.ReasonAllHostsExcluded, msg)
			k8s.SetProvisioningCondition(&vm.Status.Conditions, metav1.ConditionFalse, k8s.ReasonUnschedulable, msg, vm.Generation)
			metrics.RecordError(errReasonPlacement, metrics.ComponentManager)
			r.updatePlacementStatus(ctx, vm)
			return nil, ctrl.Result{RequeueAfter: vmCreateConflictRetryInterval}, nil
		}
		if stderrors.Is(err, scheduler.ErrNoFeasibleHost) {
			// Capacity/visibility/affinity eliminated every host. The error's
			// message carries the per-category tally and, when capacity was
			// short, the VM's own request — no committed, capacity or free
			// figure (derived from other tenants' VMs, review M3), no other
			// VM's name, bounded in size. Surface it on Placed and
			// Provisioning and back off (it may clear when capacity frees up or
			// a cordoned host returns). The per-host arithmetic goes to the
			// manager log only, at V(1).
			msg := fmt.Sprintf("no feasible host in pool %q: %v", pool.Name, err)
			retryAfter := r.unschedulable.next(vmSchedulingUID(vm), r.now())
			logger.Info("Cannot schedule VM: "+msg, "retryAfter", retryAfter.String(),
				"insufficientCapacity", scheduler.InsufficientCapacity(err))
			var nf *scheduler.NoFeasibleHostError
			if stderrors.As(err, &nf) {
				if detail := nf.CapacityDetail(); len(detail) > 0 {
					logger.V(1).Info("Committed-capacity arithmetic of the hosts rejected for capacity (administrator detail)",
						"pool", pool.Name, "hosts", detail)
				}
			}
			setPlacedCondition(vm, metav1.ConditionFalse, k8s.ReasonUnschedulable, msg)
			k8s.SetProvisioningCondition(&vm.Status.Conditions, metav1.ConditionFalse, k8s.ReasonUnschedulable, msg, vm.Generation)
			metrics.RecordError(errReasonPlacement, metrics.ComponentManager)
			r.updatePlacementStatus(ctx, vm)
			return nil, ctrl.Result{RequeueAfter: retryAfter}, nil
		}
		// Malformed input the admin must fix (bad overcommit ratio / affinity
		// selector). Requeueing will not help until the policy/pool is corrected,
		// but surface it and retry slowly rather than hot-looping.
		msg := fmt.Sprintf("placement error in pool %q: %v", pool.Name, err)
		logger.Error(err, "Placement error scheduling VM", "pool", pool.Name)
		k8s.SetProvisioningCondition(&vm.Status.Conditions, metav1.ConditionFalse, k8s.ReasonPlacementError, msg, vm.Generation)
		metrics.RecordError(errReasonPlacement, metrics.ComponentManager)
		r.updatePlacementStatus(ctx, vm)
		return nil, ctrl.Result{RequeueAfter: placementConfigRetryInterval}, nil
	}

	// The pick's assumption, revalidated after the lock was released: its
	// pendingHost write is sent only while it is still this VM's assumption.
	token, ok := r.placementAssumptions().TokenFor(vmSchedulingUID(vm), result.HostID)
	if !ok {
		logger.Info("The placement assumption was settled or replaced before its pendingHost write; requeueing without writing it", "host", result.HostID)
		return nil, ctrl.Result{RequeueAfter: placementWriteRecheckInterval}, nil
	}
	r.unschedulable.reset(vmSchedulingUID(vm))
	logger.Info("Scheduled VM onto clustered host",
		"vm", vm.Name, "pool", pool.Name, "host", result.HostID, "reason", result.Reason)
	return &clusterPlacement{hostID: result.HostID, poolName: pool.Name, reason: result.Reason,
		resources: effective, memoryCeilingMiB: ceiling, assumeToken: token}, ctrl.Result{}, nil
}

// requiredNetworksForScheduling derives the ADR-0007 D6 network-visibility
// constraints for the scheduler from the VM's resolved network attachments. Each
// attachment's libvirt network identity — the libvirt network name, or the bridge
// name when no network name is set — becomes a required Host label
// (scheduler.LabelNetworkPrefix + name): only a host that carries that network is
// a feasible placement. Attachments with no networkRef (a template's pre-wired
// NIC) or no libvirt identity contribute no constraint (an honest empty), and
// duplicates are collapsed so one required network is emitted per distinct
// identity.
//
// Only the libvirt attachment shape is mapped, because topology: cluster is valid
// only on libvirt (and, later, cloud-hypervisor) providers (ADR-0007 D2/D9); the
// vSphere/Proxmox network shapes never reach a clustered create path.
func requiredNetworksForScheduling(networks []*infravirtrigaudiov1beta1.VMNetworkAttachment) []string {
	seen := make(map[string]struct{})
	var out []string
	for _, net := range networks {
		if net == nil || net.Spec.Network.Libvirt == nil {
			continue
		}
		name := net.Spec.Network.Libvirt.NetworkName
		if name == "" && net.Spec.Network.Libvirt.Bridge != nil {
			name = net.Spec.Network.Libvirt.Bridge.Name
		}
		if name == "" {
			continue
		}
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		out = append(out, name)
	}
	return out
}

// setPowerState sends the power operation desiredState asks for to the VM ref
// addresses: as a signed attempt for a Provider that requires operation
// identity (startIdentityPower), otherwise as before (adjustPowerState).
func (r *VirtualMachineReconciler) setPowerState(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine,
	providerCR *infravirtrigaudiov1beta1.Provider, provider contracts.Provider, ref contracts.VMRef, desiredState string) (ctrl.Result, error) {
	if identityRequired(providerCR) {
		return r.startIdentityPower(ctx, vm, providerCR, provider, ref, desiredState)
	}
	return r.adjustPowerState(ctx, vm, provider, ref, desiredState)
}

// adjustPowerState adjusts the power state of the VM ref addresses.
func (r *VirtualMachineReconciler) adjustPowerState(
	ctx context.Context,
	vm *infravirtrigaudiov1beta1.VirtualMachine,
	provider contracts.Provider,
	ref contracts.VMRef,
	desiredState string,
) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	var powerOp contracts.PowerOp
	switch desiredState {
	case "On":
		powerOp = contracts.PowerOpOn
	case "Off":
		powerOp = contracts.PowerOpOff
	case "OffGraceful":
		powerOp = contracts.PowerOpShutdownGraceful
	default:
		logger.Error(nil, "Unsupported power state", "state", desiredState)
		return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
	}

	// A power task that ended in failure is not asked again at once: the
	// operation waits out the VM's power-retry backoff (5 s doubling to
	// 5 min), or goes at once when the spec changed since the failure.
	if wait := r.powerRetryWait(vm); wait > 0 {
		logger.V(1).Info("Waiting before sending the power operation again", "wait", wait)
		return ctrl.Result{RequeueAfter: wait}, nil
	}

	taskRef, err := provider.Power(ctx, ref, powerOp)
	if err != nil {
		// A clustered VM's host-scoped unavailability or not-found (including a
		// domain whose owner stamp is not this VM's) is handled like the same
		// answer to Describe (ADR-0007 Addendum A, slice 2).
		if res, handled := r.handleRoutedOpError(ctx, vm, ref, err, errReasonProviderPower); handled {
			return res, nil
		}
		// The object is a template or an image artifact, not a VM: the
		// refusal holds until the owner detaches the VirtualMachine, so it is
		// held on a constant condition instead of a 5 s error loop.
		if contracts.IsVMIsImageArtifact(err) {
			return r.holdImageArtifactPower(ctx, vm, err), nil
		}
		if res, held := r.holdOwnerRefusal(ctx, vm, ref, err, "power"); held {
			return res, nil
		}
		logger.Error(err, "Failed to adjust power state")
		k8s.SetReadyCondition(&vm.Status.Conditions, metav1.ConditionFalse, k8s.ReasonProviderError, "Failed to adjust power state: "+providerFailureDetail(err), vm.Generation)
		r.updateStatus(ctx, vm)
		return ctrl.Result{RequeueAfter: routedCallRetryAfter(ref, err)}, nil
	}

	if taskRef != "" {
		vm.Status.LastTaskRef = taskRef
		r.powerTasks.Store(vmSchedulingUID(vm), taskRef)
		// The marker takes the place of a settled Reconfiguring condition
		// only: the condition of a real reconfigure (a recorded task, a
		// change pending a restart or a power-off, a failed Reconfigure to be
		// sent again) is kept (mayMarkPowerAdjusting).
		if mayMarkPowerAdjusting(vm) {
			k8s.SetReconfiguringCondition(&vm.Status.Conditions, metav1.ConditionTrue, k8s.ReasonUpdating, powerAdjustingMessage, vm.Generation)
		}
	} else {
		// The operation was done when the provider answered.
		r.powerRetry.reset(vmSchedulingUID(vm))
	}

	r.updateStatus(ctx, vm)
	return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
}

const (
	// powerAdjustingMessage is the message of the Reconfiguring=True/Updating
	// condition adjustPowerState sets while a power task it started runs. It is
	// what tells that condition from a real reconfigure's (powerAdjusting).
	powerAdjustingMessage = "Adjusting power state"
	// powerAdjustedMessage is the message of the Reconfiguring=False condition
	// that settles the power marker once its task has ended.
	powerAdjustedMessage = "Power state adjusted"
)

// powerAdjusting reports whether vm's Reconfiguring condition is the marker
// adjustPowerState sets for a power task, rather than that of a real
// reconfigure (reason Updating with the reconfigure messages, TaskInProgress,
// RestartRequired, ResizePendingPowerOff, InsufficientHostCapacity,
// ShrinkPendingPowerOff, ...).
func powerAdjusting(vm *infravirtrigaudiov1beta1.VirtualMachine) bool {
	c := meta.FindStatusCondition(vm.Status.Conditions, k8s.ConditionReconfiguring)
	return c != nil && c.Status == metav1.ConditionTrue && c.Reason == k8s.ReasonUpdating && c.Message == powerAdjustingMessage
}

// mayMarkPowerAdjusting reports whether adjustPowerState may put the
// "Adjusting power state" marker on vm's Reconfiguring condition: only when
// that condition is absent, already the marker, or settled (False with
// ReconcileSuccess or PowerTaskFailed), and no reconfigure task is recorded.
// The condition of a real reconfigure is kept: Reconfiguring=True (a
// reconfigure in flight, RestartRequired) and Reconfiguring=False with a
// reason the next Reconfigure depends on (ProviderError, ResizePendingPowerOff,
// ProviderLacksHonestReconfigure, ...; see pendingReconfigureRecheck).
func mayMarkPowerAdjusting(vm *infravirtrigaudiov1beta1.VirtualMachine) bool {
	if vm.Status.ReconfigureTaskRef != "" {
		return false
	}
	c := meta.FindStatusCondition(vm.Status.Conditions, k8s.ConditionReconfiguring)
	if c == nil {
		return true
	}
	if c.Status == metav1.ConditionTrue {
		return powerAdjusting(vm)
	}
	return c.Reason == k8s.ReasonReconcileSuccess || c.Reason == k8s.ReasonPowerTaskFailed
}

// settlePowerTaskFailed turns the Reconfiguring=False/PowerTaskFailed
// condition (powerTaskFailed) into the settled Reconfiguring=False/
// ReconcileSuccess once the VM is observed in the power state its spec asks
// for, so the failure does not stay on the VM after the state was reached by
// another way. Any other Reconfiguring condition is left as it is.
func settlePowerTaskFailed(vm *infravirtrigaudiov1beta1.VirtualMachine) {
	c := meta.FindStatusCondition(vm.Status.Conditions, k8s.ConditionReconfiguring)
	if c != nil && c.Status == metav1.ConditionFalse && c.Reason == k8s.ReasonPowerTaskFailed {
		k8s.SetReconfiguringCondition(&vm.Status.Conditions, metav1.ConditionFalse, k8s.ReasonReconcileSuccess, powerAdjustedMessage, vm.Generation)
	}
}

// isPowerTask reports whether vm's recorded task is the one its last power
// operation returned (this manager process remembers it, see powerTasks).
func (r *VirtualMachineReconciler) isPowerTask(vm *infravirtrigaudiov1beta1.VirtualMachine) bool {
	v, ok := r.powerTasks.Load(vmSchedulingUID(vm))
	if !ok {
		return false
	}
	taskRef, _ := v.(string)
	return taskRef != "" && taskRef == vm.Status.LastTaskRef
}

// forgetPowerState drops the in-process power records of a VM that is being
// deleted: the task its last power operation returned, and the backoffs of its
// power operation and of its Reconfigure.
func (r *VirtualMachineReconciler) forgetPowerState(vm *infravirtrigaudiov1beta1.VirtualMachine) {
	uid := vmSchedulingUID(vm)
	r.powerTasks.Delete(uid)
	r.powerRetry.reset(uid)
	r.reconfigureRetry.reset(uid)
	r.forgetIdentityRepeats(vm)
	r.rebootRetry.reset(uid)
}

// powerRetryWait returns how long the power operation of vm must still wait
// after a power task that ended in failure; 0 when it may be sent now: there
// was no failure, the wait is over, or the spec changed since the failure.
// A spec change is seen only through Ready's observedGeneration (the
// generation of the status write that recorded the failure on Ready): it is
// behind vm.Generation once the spec changed, and then the backoff ends. The
// backoff entry itself holds no generation.
func (r *VirtualMachineReconciler) powerRetryWait(vm *infravirtrigaudiov1beta1.VirtualMachine) time.Duration {
	uid := vmSchedulingUID(vm)
	wait := r.powerRetry.remaining(uid, r.now())
	if wait <= 0 {
		return 0
	}
	if ready := meta.FindStatusCondition(vm.Status.Conditions, k8s.ConditionReady); ready != nil && ready.ObservedGeneration != vm.Generation {
		r.powerRetry.reset(uid)
		return 0
	}
	return wait
}

// powerTaskFailed handles a power task that ended in failure with taskErr: the
// task is forgotten, the failure is shown on Ready (ProviderError), and the
// "Adjusting power state" marker, if it is on the VM, is settled with its own
// reason (PowerTaskFailed): the failure is not a failed Reconfigure, whose
// reason (ProviderError) would make the manager send a Reconfigure. Another
// Reconfiguring condition is not touched. The power operation is sent again on
// the VM's power-retry backoff (5 s doubling to 5 min), if the power state
// still differs from spec.powerState then.
func (r *VirtualMachineReconciler) powerTaskFailed(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine, taskErr error) (ctrl.Result, error) {
	log.FromContext(ctx).Error(taskErr, "Power task failed", "taskRef", vm.Status.LastTaskRef)
	msg := "Power state change failed: " + providerFailureDetail(taskErr)
	vm.Status.LastTaskRef = ""
	r.powerTasks.Delete(vmSchedulingUID(vm))
	if powerAdjusting(vm) {
		k8s.SetReconfiguringCondition(&vm.Status.Conditions, metav1.ConditionFalse, k8s.ReasonPowerTaskFailed, msg, vm.Generation)
	}
	k8s.SetReadyCondition(&vm.Status.Conditions, metav1.ConditionFalse, k8s.ReasonProviderError, msg, vm.Generation)
	metrics.RecordError(errReasonProviderTask, metrics.ComponentManager)
	retryAfter := r.powerRetry.nextWithin(vmSchedulingUID(vm), r.now(), providerErrorRetryInterval, reconfigureRetryMaxInterval)
	r.updateStatus(ctx, vm)
	return ctrl.Result{RequeueAfter: retryAfter}, nil
}

// isOwnMigrationDisk reports whether diskPath is verifiably the landing disk a
// VMMigration imported FOR THIS VM, which is the only case in which the
// provider may attach a disk in place (contracts.VMImage.ImportedDisk).
//
// vm.spec.importedDisk (path and migrationRef) is tenant-writable and VM names
// repeat across namespaces, so the spec alone proves nothing. The decision
// rests on the referenced VMMigration, looked up in the VM's OWN namespace:
// its spec must target this VM (name, and namespace — Target.Namespace or the
// migration's own), and its status — which tenants cannot write — must record
// diskPath as the imported disk (status.diskInfo.targetPath), and it must have
// created this very VirtualMachine (status.targetVMUID, or the claim it wrote
// before its Create: migrationOwnsTargetVM) — a VirtualMachine someone else
// created under the target's name never gets the landing disk. A missing ref, a
// migration that does not exist, or any mismatch yields false: the provider
// then treats the path as a base image (confined, then copied or rejected).
// Only an API error other than NotFound is returned, so a transient failure
// retries instead of silently downgrading an honest migration.
func (r *VirtualMachineReconciler) isOwnMigrationDisk(
	ctx context.Context,
	vm *infravirtrigaudiov1beta1.VirtualMachine,
	diskPath string,
) (bool, error) {
	disk := vm.Spec.ImportedDisk
	if disk == nil || disk.MigrationRef == nil || disk.MigrationRef.Name == "" || diskPath == "" {
		return false, nil
	}
	migration := &infravirtrigaudiov1beta1.VMMigration{}
	key := types.NamespacedName{Name: disk.MigrationRef.Name, Namespace: vm.Namespace}
	if err := r.Get(ctx, key, migration); err != nil {
		if errors.IsNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("get VMMigration %s referenced by importedDisk: %w", key, err)
	}
	if !migrationLandsDiskFor(migration, vm, diskPath) {
		return false, nil
	}
	// The migration must also have created THIS VirtualMachine (its UID or
	// its claim, migrationOwnsTargetVM): another VirtualMachine created under
	// the target's name — with a copied spec.importedDisk — is not given the
	// landing disk. The claim is written before the migration's Create, so a
	// cache that does not show it yet is answered from the API server.
	if migrationOwnsTargetVM(migration, vm) {
		return true, nil
	}
	if r.APIReader == nil {
		return false, nil
	}
	live := &infravirtrigaudiov1beta1.VMMigration{}
	if err := r.APIReader.Get(ctx, key, live); err != nil {
		if errors.IsNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("re-read VMMigration %s referenced by importedDisk: %w", key, err)
	}
	return migrationLandsDiskFor(live, vm, diskPath) && migrationOwnsTargetVM(live, vm), nil
}

// migrationLandsDiskFor reports whether migration targets vm (name, and
// namespace — Target.Namespace or the migration's own) and recorded diskPath
// as the disk it imported (status.diskInfo.targetPath).
func migrationLandsDiskFor(migration *infravirtrigaudiov1beta1.VMMigration, vm *infravirtrigaudiov1beta1.VirtualMachine,
	diskPath string) bool {
	targetNamespace := migration.Spec.Target.Namespace
	if targetNamespace == "" {
		targetNamespace = migration.Namespace
	}
	di := migration.Status.DiskInfo
	return migration.Spec.Target.Name == vm.Name &&
		targetNamespace == vm.Namespace &&
		di != nil && di.TargetPath != "" && di.TargetPath == diskPath
}

// buildCreateRequest builds a provider create request from VM spec.
// It resolves cloud-init user data and metadata from both inline content and Secret references.
// providerCR is the Provider the request is for: an image prepared through it
// is consumed at its prepared location (overrideImageWithPreparedLocation). A
// nil providerCR keeps the image's original source.
func (r *VirtualMachineReconciler) buildCreateRequest(
	ctx context.Context,
	vm *infravirtrigaudiov1beta1.VirtualMachine,
	providerCR *infravirtrigaudiov1beta1.Provider,
	vmClass *infravirtrigaudiov1beta1.VMClass,
	vmImage *infravirtrigaudiov1beta1.VMImage,
	networks []*infravirtrigaudiov1beta1.VMNetworkAttachment,
) (contracts.CreateRequest, error) {
	log := ctrl.LoggerFrom(ctx).WithName("buildCreateRequest")

	// Check if using imported disk or template
	usingImportedDisk := vm.Spec.ImportedDisk != nil

	// A cloudhypervisor Provider (development-only) creates VMs from a
	// VMImage http source only (cloudHypervisorImage): an imported disk is
	// refused until migration into it is designed.
	if usingImportedDisk && providerType(providerCR) == infravirtrigaudiov1beta1.ProviderTypeCloudHypervisor &&
		!mutationOff(guardCHNoImportedDisk) {
		return contracts.CreateRequest{}, contracts.NewInvalidSpecError(chImportedDiskRefused, nil)
	}

	if usingImportedDisk {
		log.V(1).Info("buildCreateRequest called with imported disk",
			"vm", vm.Name,
			"diskID", vm.Spec.ImportedDisk.DiskID,
			"format", vm.Spec.ImportedDisk.Format,
			"source", vm.Spec.ImportedDisk.Source)
	} else if vmImage != nil {
		log.V(1).Info("buildCreateRequest called with vmImage template",
			"vm", vm.Name,
			"vmImage", vmImage.Name,
			"hasLibvirtSource", vmImage.Spec.Source.Libvirt != nil,
			"hasVSphereSource", vmImage.Spec.Source.VSphere != nil,
			"hasProxmoxSource", vmImage.Spec.Source.Proxmox != nil)
	}

	// Convert VMClass. CPU/memory are the VM's *effective* resources — the
	// VMClass values with any spec.resources override applied (see
	// effectiveResources) — and are range-checked there before the int32
	// conversion: an out-of-range value (from the VMClass or the override) is
	// an InvalidSpec error, never a wrapped-around size and never sent to the
	// provider.
	effCPU, effMemoryMiB, err := effectiveResources(vm, vmClass)
	if err != nil {
		return contracts.CreateRequest{}, err
	}
	class := contracts.VMClass{
		CPU:              effCPU,
		MemoryMiB:        effMemoryMiB, // bytes to MiB, override applied
		Firmware:         string(vmClass.Spec.Firmware),
		GuestToolsPolicy: string(vmClass.Spec.GuestToolsPolicy),
		ExtraConfig:      vmClass.Spec.ExtraConfig,
	}

	if vmClass.Spec.DiskDefaults != nil {
		sizeGiB, err := vmClassQuantityUnits("diskDefaults.size", vmClass.Spec.DiskDefaults.Size, bytesPerGiB, maxVMClassDiskBytes)
		if err != nil {
			return contracts.CreateRequest{}, err
		}
		class.DiskDefaults = &contracts.DiskDefaults{
			Type:    string(vmClass.Spec.DiskDefaults.Type),
			SizeGiB: sizeGiB, // bytes to GiB
		}
	}

	// Convert PerformanceProfile
	if vmClass.Spec.PerformanceProfile != nil {
		class.PerformanceProfile = &contracts.PerformanceProfile{
			LatencySensitivity:          vmClass.Spec.PerformanceProfile.LatencySensitivity,
			CPUHotAddEnabled:            vmClass.Spec.PerformanceProfile.CPUHotAddEnabled,
			MemoryHotAddEnabled:         vmClass.Spec.PerformanceProfile.MemoryHotAddEnabled,
			VirtualizationBasedSecurity: vmClass.Spec.PerformanceProfile.VirtualizationBasedSecurity,
			NestedVirtualization:        vmClass.Spec.PerformanceProfile.NestedVirtualization,
			HyperThreadingPolicy:        vmClass.Spec.PerformanceProfile.HyperThreadingPolicy,
		}
	}

	// Convert SecurityProfile
	if vmClass.Spec.SecurityProfile != nil {
		class.SecurityProfile = &contracts.SecurityProfile{
			SecureBoot:        vmClass.Spec.SecurityProfile.SecureBoot,
			TPMEnabled:        vmClass.Spec.SecurityProfile.TPMEnabled,
			TPMVersion:        vmClass.Spec.SecurityProfile.TPMVersion,
			VTDEnabled:        vmClass.Spec.SecurityProfile.VTDEnabled,
			EncryptionEnabled: vmClass.Spec.SecurityProfile.EncryptionPolicy != nil && vmClass.Spec.SecurityProfile.EncryptionPolicy.Enabled,
			RequireEncryption: vmClass.Spec.SecurityProfile.EncryptionPolicy != nil && vmClass.Spec.SecurityProfile.EncryptionPolicy.RequireEncryption,
		}
		if vmClass.Spec.SecurityProfile.EncryptionPolicy != nil {
			class.SecurityProfile.KeyProvider = vmClass.Spec.SecurityProfile.EncryptionPolicy.KeyProvider
		}
	}

	// Convert ResourceLimits
	if vmClass.Spec.ResourceLimits != nil {
		class.ResourceLimits = &contracts.ResourceLimits{
			CPULimit:       vmClass.Spec.ResourceLimits.CPULimit,
			CPUReservation: vmClass.Spec.ResourceLimits.CPUReservation,
			CPUShares:      vmClass.Spec.ResourceLimits.CPUShares,
		}
		if vmClass.Spec.ResourceLimits.MemoryLimit != nil {
			memLimitBytes := vmClass.Spec.ResourceLimits.MemoryLimit.Value()
			memLimitMiB := memLimitBytes / (1024 * 1024)
			// Check for int32 overflow (max int32 = 2,147,483,647 MiB ~= 2048 TiB)
			// This is extremely unlikely in practice, but we handle it defensively
			const maxInt32 = int64(^uint32(0) >> 1)
			if memLimitMiB > maxInt32 {
				ctrl.LoggerFrom(context.Background()).Info(
					"Memory limit exceeds int32 max, clamping to maximum",
					"original", memLimitMiB, "clamped", maxInt32,
				)
				memLimitMiB = maxInt32
			}
			memLimitMiB32 := int32(memLimitMiB) // #nosec G115 -- overflow checked above
			class.ResourceLimits.MemoryLimitMiB = &memLimitMiB32
		}
		if vmClass.Spec.ResourceLimits.MemoryReservation != nil {
			memResBytes := vmClass.Spec.ResourceLimits.MemoryReservation.Value()
			memResMiB := memResBytes / (1024 * 1024)
			// Check for int32 overflow
			const maxInt32 = int64(^uint32(0) >> 1)
			if memResMiB > maxInt32 {
				ctrl.LoggerFrom(context.Background()).Info(
					"Memory reservation exceeds int32 max, clamping to maximum",
					"original", memResMiB, "clamped", maxInt32,
				)
				memResMiB = maxInt32
			}
			memResMiB32 := int32(memResMiB) // #nosec G115 -- overflow checked above
			class.ResourceLimits.MemoryReservationMiB = &memResMiB32
		}
	}

	// Convert VMImage - handle both imported disk and template cases
	var image contracts.VMImage

	if usingImportedDisk && awaitingMigrationImport(vm) {
		// A migration target waiting for its import (ADR-0007 Addendum B):
		// the request only places the VM and is never sent, so there is no
		// disk to resolve or prove.
		image = contracts.VMImage{Format: vm.Spec.ImportedDisk.Format}
	} else if usingImportedDisk {
		// VM uses an imported disk (e.g., from migration)
		disk := vm.Spec.ImportedDisk

		// Set format (default to qcow2 if not specified)
		format := disk.Format
		if format == "" {
			format = "qcow2"
		}

		// Determine the path of the imported disk on the target provider.
		//
		// PREFER the explicit Spec.ImportedDisk.Path: for a migration this is
		// the authoritative provider-native path returned by the target
		// provider's ImportDisk (propagated via VMMigration
		// Status.DiskInfo.TargetPath). It is correct for ANY target hypervisor —
		// e.g. "[datastore1] <id>/<id>.vmdk" for vSphere — and must not be
		// overwritten with a synthesized one.
		//
		// Only when no path is set do we synthesize a default. The synthesized
		// form is libvirt-specific (/var/lib/libvirt/images/<id>.<fmt>) and is a
		// LAST RESORT for libvirt targets that imported a disk without reporting
		// a path; it is NOT valid for a vSphere target, which is precisely why
		// the migration controller now always propagates TargetPath for vSphere.
		diskPath := disk.Path
		if diskPath == "" {
			diskPath = fmt.Sprintf("/var/lib/libvirt/images/%s.%s", disk.DiskID, format)
			log.Info("No imported-disk path set; synthesizing libvirt default path (last resort)",
				"diskID", disk.DiskID,
				"format", format,
				"path", diskPath)
		}

		// spec.importedDisk is tenant-writable and VM names repeat across
		// namespaces, so only a disk VERIFIED as this VM's own migration landing
		// disk may be attached in place (ImportedDisk). Anything else is treated
		// as a base image by the provider: confined, then copied or rejected.
		ownImport, err := r.isOwnMigrationDisk(ctx, vm, diskPath)
		if err != nil {
			return contracts.CreateRequest{}, err
		}

		image = contracts.VMImage{
			Path:         diskPath,
			Format:       format,
			ChecksumType: "sha256",
			ImportedDisk: ownImport,
		}

		log.Info("Built image reference from imported disk",
			"diskID", disk.DiskID,
			"path", image.Path,
			"format", image.Format,
			"source", disk.Source)
	} else if vmImage != nil && providerType(providerCR) == infravirtrigaudiov1beta1.ProviderTypeCloudHypervisor {
		// A cloudhypervisor Provider (development-only) acts on
		// spec.source.http only, and nothing is prepared for it: its agent
		// fetches the image into its cache. The other source blocks and the
		// prepared-image override are not read (cloudHypervisorImage).
		image, err = cloudHypervisorImage(vmImage)
		if err != nil {
			return contracts.CreateRequest{}, err
		}
		log.V(1).Info("Built image reference from the http source for a cloudhypervisor Provider",
			"vmImage", vmImage.Name, "format", image.Format)
	} else if vmImage != nil {
		// VM uses a template image
		image = contracts.VMImage{
			Format:       "template", // Default for vSphere
			ChecksumType: "sha256",
		}

		if vmImage.Spec.Source.VSphere != nil {
			image.TemplateName = vmImage.Spec.Source.VSphere.TemplateName
			image.URL = vmImage.Spec.Source.VSphere.OVAURL
			if vmImage.Spec.Source.VSphere.Checksum != "" {
				image.Checksum = vmImage.Spec.Source.VSphere.Checksum
			}
			if vmImage.Spec.Source.VSphere.ChecksumType != "" {
				image.ChecksumType = string(vmImage.Spec.Source.VSphere.ChecksumType)
			}
		}

		if vmImage.Spec.Source.Libvirt != nil {
			log.V(1).Info("Libvirt image source found",
				"path", vmImage.Spec.Source.Libvirt.Path,
				"url", logging.RedactURL(vmImage.Spec.Source.Libvirt.URL),
				"format", vmImage.Spec.Source.Libvirt.Format)
			image.Path = vmImage.Spec.Source.Libvirt.Path
			image.URL = vmImage.Spec.Source.Libvirt.URL
			image.Format = string(vmImage.Spec.Source.Libvirt.Format)
			if vmImage.Spec.Source.Libvirt.Checksum != "" {
				image.Checksum = vmImage.Spec.Source.Libvirt.Checksum
			}
			if vmImage.Spec.Source.Libvirt.ChecksumType != "" {
				image.ChecksumType = string(vmImage.Spec.Source.Libvirt.ChecksumType)
			}
			log.V(1).Info("Set image from Libvirt source",
				"image.Path", image.Path,
				"image.URL", logging.RedactURL(image.URL),
				"image.Format", image.Format)
		} else {
			log.V(1).Info("Libvirt image source is nil")
		}

		if vmImage.Spec.Source.Proxmox != nil {
			log.V(1).Info("Proxmox image source found",
				"templateID", vmImage.Spec.Source.Proxmox.TemplateID,
				"templateName", vmImage.Spec.Source.Proxmox.TemplateName)

			if vmImage.Spec.Source.Proxmox.TemplateID != nil {
				image.TemplateName = fmt.Sprintf("%d", *vmImage.Spec.Source.Proxmox.TemplateID)
				log.V(1).Info("Set TemplateName from TemplateID",
					"templateID", *vmImage.Spec.Source.Proxmox.TemplateID,
					"image.TemplateName", image.TemplateName)
			} else if vmImage.Spec.Source.Proxmox.TemplateName != "" {
				image.TemplateName = vmImage.Spec.Source.Proxmox.TemplateName
				log.V(1).Info("Set TemplateName from TemplateName",
					"image.TemplateName", image.TemplateName)
			}
		} else {
			log.V(1).Info("Proxmox image source is nil")
		}

		// Consume the prepared image (issue #154, PR-6 / #214). When the image has
		// been prepared and is Available on THIS provider, override the source with
		// the prepared location recorded on VMImage.status — so Create clones the
		// prepared template / uses the local prepared pool file instead of
		// re-resolving (and re-downloading) the original source. Falls through to
		// the by-reference source resolved above when the image is not prepared, so
		// there is no regression for unprepared images or non-importing providers.
		if overrode, detail := overrideImageWithPreparedLocation(&image, vmImage, providerCR); overrode {
			log.Info("Consuming prepared image at create (skipping source re-resolution)",
				"vm", vm.Name, "image", vmImage.Name, "provider", client.ObjectKeyFromObject(providerCR).String(), "override", detail)
		} else {
			log.V(1).Info("Image not prepared on provider; using original source",
				"vm", vm.Name, "image", vmImage.Name, "reason", detail)
		}
	}

	// Convert Networks
	// NetworkRef is now optional - if not specified, use template's pre-configured NIC
	// but still pass IP/prefix/gateway/DNS for guestinfo configuration
	var networkAttachments []contracts.NetworkAttachment
	for i, netRef := range vm.Spec.Networks {
		attachment := contracts.NetworkAttachment{
			Name:     netRef.Name,
			StaticIP: netRef.IPAddress,
			Prefix:   netRef.Prefix,
			Gateway:  netRef.Gateway,
			DNS:      netRef.DNS,
		}

		// Only look up VMNetworkAttachment if networkRef is specified
		if netRef.NetworkRef != nil && i < len(networks) && networks[i] != nil {
			applyNetworkBlocks(&attachment, networks[i], providerType(providerCR))
		} else if netRef.NetworkRef == nil {
			log.V(1).Info("NetworkRef not specified, using template's pre-configured NIC with guestinfo for IP config",
				"network", netRef.Name,
				"ip", netRef.IPAddress)
		}

		networkAttachments = append(networkAttachments, attachment)
	}

	// Convert Disks
	var disks []contracts.DiskSpec
	for _, diskSpec := range vm.Spec.Disks {
		disks = append(disks, contracts.DiskSpec{
			SizeGiB: diskSpec.SizeGiB,
			Type:    diskSpec.Type,
			Name:    diskSpec.Name,
		})
	}

	if len(disks) > 0 {
		log.V(1).Info("Additional disks configured",
			"vm", vm.Name,
			"disk_count", len(disks),
			"disks", disks)
	} else {
		log.V(1).Info("No additional disks configured", "vm", vm.Name)
	}

	// Convert UserData — resolve inline and/or SecretRef, merging if both present
	var userData *contracts.UserData
	if vm.Spec.UserData != nil && vm.Spec.UserData.CloudInit != nil {
		cloudInitData, err := r.resolveCloudInitUserData(ctx, vm.Namespace, vm.Spec.UserData.CloudInit)
		if err != nil {
			return contracts.CreateRequest{}, fmt.Errorf("resolving cloud-init user data: %w", err)
		}
		if cloudInitData != "" {
			userData = &contracts.UserData{
				Type:          "cloud-init",
				CloudInitData: cloudInitData,
			}
		}
	}

	// Convert MetaData — resolve inline and/or SecretRef, merging if both present
	var metaData *contracts.MetaData
	if vm.Spec.MetaData != nil && vm.Spec.MetaData.CloudInit != nil {
		metaDataStr, err := r.resolveCloudInitMetaData(ctx, vm.Namespace, vm.Spec.MetaData.CloudInit)
		if err != nil {
			return contracts.CreateRequest{}, fmt.Errorf("resolving cloud-init metadata: %w", err)
		}
		if metaDataStr != "" {
			metaData = &contracts.MetaData{
				MetaDataYAML: metaDataStr,
			}
		}
	}

	// Convert Placement
	var placement *contracts.Placement
	if vm.Spec.Placement != nil {
		log.Info("Building placement from VM spec",
			"vm", vm.Name,
			"cluster", vm.Spec.Placement.Cluster,
			"datastore", vm.Spec.Placement.Datastore,
			"storagePod", vm.Spec.Placement.StoragePod,
			"folder", vm.Spec.Placement.Folder)
		placement = &contracts.Placement{
			Datastore:  vm.Spec.Placement.Datastore,
			StoragePod: vm.Spec.Placement.StoragePod,
			Cluster:    vm.Spec.Placement.Cluster,
			Folder:     vm.Spec.Placement.Folder,
		}
	} else {
		log.Info("No placement specified in VM spec", "vm", vm.Name)
	}

	return contracts.CreateRequest{
		Name:      vm.Name,
		Class:     class,
		Image:     image,
		Networks:  networkAttachments,
		Disks:     disks,
		UserData:  userData,
		MetaData:  metaData,
		Placement: placement,
		Tags:      vm.Spec.Tags,
		// Owner lets a provider that keys VMs by a tenant-shared name (libvirt, vSphere)
		// stamp the VM it creates and bind to an existing same-named VM ONLY when
		// that VM records this VirtualMachine's UID — never another tenant's.
		Owner: contracts.ObjectIdentity{
			UID:       string(vm.UID),
			Namespace: vm.Namespace,
			Name:      vm.Name,
		},
	}, nil
}

// overrideImageWithPreparedLocation rewrites the create-time image source to the
// prepared location recorded on vmImage.status for providerCR, closing the
// image-prepare loop (issue #154, PR-6 / #214). The provider prepared the image
// (downloaded/converted/imported it into a template or pool) and reported WHERE
// it landed; this makes Create consume that prepared location instead of
// re-resolving — and possibly re-downloading — the original source.
//
// Only providerCR's own entry is consulted — the one keyed by its identity
// "<namespace>/<name>" (imageProviderKey) — and only when it was recorded
// through providerCR's current object (imageEntryRecordedThrough). An entry of
// a same-named Provider in another namespace, a bare-name entry from an earlier
// release, or an entry recorded through a since re-created Provider is never
// used here: a VM must not be created from an artifact its Provider did not
// prepare or confirm. Nor is an entry prepared for another spec.source — or
// for none, recorded by an earlier release (ADR-0009 D8): its sourceDigest
// must equal the digest of the current spec.source, for every source kind.
//
// It returns (true, detail) when an override was applied, or (false, reason) when
// the original source is kept (no Provider, image not prepared / not Available on
// this provider, not recorded through it or not for the current spec.source, or
// no usable prepared location recorded). The fallback path is the unchanged
// by-reference behavior, so unprepared images and non-importing providers see
// no regression.
//
// The override is dispatched by the VMImage source kind:
//   - libvirt: set image.Path to the prepared pool file and clear image.URL, so
//     libvirt Create resolves /path → CreateVolumeFromImageFile instead of
//     re-downloading the URL.
//   - vSphere: set image.TemplateName to the prepared template name and clear
//     image.URL (the OVA URL), so Create clones the prepared template.
//   - Proxmox: set image.TemplateName to the prepared template name/VMID.
func overrideImageWithPreparedLocation(
	image *contracts.VMImage,
	vmImage *infravirtrigaudiov1beta1.VMImage,
	providerCR *infravirtrigaudiov1beta1.Provider,
) (overrode bool, detail string) {
	if providerCR == nil {
		return false, "no provider"
	}
	ps, found := vmImage.Status.ProviderStatus[imageProviderKey(providerCR)]
	if !found || !ps.Available {
		return false, "not prepared/available on provider"
	}
	if !imageEntryRecordedThrough(ps, providerCR) {
		return false, "prepare state not recorded through this Provider object"
	}
	// ADR-0009 D8: the entry must have been prepared for the CURRENT
	// spec.source, whatever its kind. Otherwise a VMImage switched from, say,
	// an ovaURL to a templateName would keep cloning the artifact prepared for
	// the OVA (a reference-style source never prepares, so nothing would
	// replace the old entry).
	digest, err := imageSourceDigest(vmImage)
	if err != nil {
		return false, "cannot compute the source digest: " + err.Error()
	}
	if !imageEntryForSource(ps, digest) {
		if ps.SourceDigest == "" {
			return false, "prepare state records no source digest (recorded by an earlier release)"
		}
		return false, "prepare state is for a different spec.source (source digest mismatch)"
	}

	switch {
	case vmImage.Spec.Source.Libvirt != nil:
		if ps.Path == "" {
			return false, "prepared but no pool path recorded"
		}
		image.Path = ps.Path
		image.URL = "" // prefer the local prepared template over re-downloading
		return true, fmt.Sprintf("libvirt path=%s", ps.Path)
	case vmImage.Spec.Source.VSphere != nil:
		if ps.ID == "" {
			return false, "prepared but no template id recorded"
		}
		image.TemplateName = ps.ID
		image.URL = "" // clear the OVA URL so Create clones the prepared template
		return true, fmt.Sprintf("vsphere templateName=%s", ps.ID)
	case vmImage.Spec.Source.Proxmox != nil:
		if ps.ID == "" {
			return false, "prepared but no template id recorded"
		}
		image.TemplateName = ps.ID
		return true, fmt.Sprintf("proxmox templateName=%s", ps.ID)
	default:
		return false, "no recognized image source kind"
	}
}

// updateStatus updates the VM status, with status.phase derived from the state
// it carries (derivePhase), so the phase is the same whichever path wrote it,
// and Ready never True while a requested snapshot revert is pending, in flight
// or failed (applySnapshotRevertReadiness).
//
// The write is skipped when it would change nothing (statusUnchanged): a
// steady-state reconcile of a healthy VM recomputes the same status every
// poll.
func (r *VirtualMachineReconciler) updateStatus(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine) {
	if err := r.writeStatus(ctx, vm); err != nil {
		log.FromContext(ctx).Error(err, "Failed to update VirtualMachine status")
	}
}

// writeStatus is updateStatus returning the write's error, for a caller that
// acts only once the status is stored.
func (r *VirtualMachineReconciler) writeStatus(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine) error {
	boundSnapshotRevertMessage(vm)
	applySnapshotRevertReadiness(vm)
	applyDerivedPhase(vm)
	if r.statusUnchanged(ctx, vm) {
		return nil
	}
	if err := r.Status().Update(ctx, vm); err != nil {
		return err
	}
	// The reboot record as now stored is what a later conflicting reboot
	// write is checked against (writeRebootStatus).
	noteRebootBaseline(ctx, vm)
	return nil
}

// statusUnchanged reports whether writing vm's status would be a no-op: the
// cached object is at the very resourceVersion vm carries and its status is
// semantically equal to vm's. At that version the API server holds exactly
// the cached status, so the Update would store nothing. Any doubt — a cache
// miss or read error, a cache that is behind or ahead of vm — answers false
// and the write is made as before (including its conflict on a stale vm).
func (r *VirtualMachineReconciler) statusUnchanged(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine) bool {
	if vm.ResourceVersion == "" {
		return false
	}
	current := &infravirtrigaudiov1beta1.VirtualMachine{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(vm), current); err != nil {
		return false
	}
	return current.ResourceVersion == vm.ResourceVersion && equality.Semantic.DeepEqual(current.Status, vm.Status)
}

// needsReconfigure reports whether vm needs a Reconfigure call: whether its
// effective resources (the VMClass values with any spec.resources override
// applied — see effectiveResources) differ from status.currentResources, the
// size the last confirmed Create/Reconfigure actually applied. It returns an
// error, never a bool, when the override itself is out of bounds
// (effectiveResources) — the caller must turn that into a condition instead
// of calling reconfigureVM, since an invalid override is never sent to the
// provider.
func (r *VirtualMachineReconciler) needsReconfigure(vm *infravirtrigaudiov1beta1.VirtualMachine, vmClass *infravirtrigaudiov1beta1.VMClass) (bool, error) {
	desiredCPU, desiredMemoryMiB, err := effectiveResources(vm, vmClass)
	if err != nil {
		return false, err
	}

	// Get current resources from status
	currentCPU := r.getCurrentCPU(vm)
	currentMemoryMiB := r.getCurrentMemoryMiB(vm)

	// If no current resources tracked, assume first reconcile after creation
	// and update status without triggering reconfigure
	if currentCPU == 0 && currentMemoryMiB == 0 {
		return false, nil
	}

	// Check if CPU or memory changed
	return currentCPU != desiredCPU || currentMemoryMiB != int64(desiredMemoryMiB), nil
}

// getCurrentCPU returns the current CPU count from VM status
func (r *VirtualMachineReconciler) getCurrentCPU(vm *infravirtrigaudiov1beta1.VirtualMachine) int32 {
	if vm.Status.CurrentResources != nil && vm.Status.CurrentResources.CPU != nil {
		return *vm.Status.CurrentResources.CPU
	}
	return 0
}

// getCurrentMemoryMiB returns the current memory in MiB from VM status
func (r *VirtualMachineReconciler) getCurrentMemoryMiB(vm *infravirtrigaudiov1beta1.VirtualMachine) int64 {
	if vm.Status.CurrentResources != nil && vm.Status.CurrentResources.MemoryMiB != nil {
		return *vm.Status.CurrentResources.MemoryMiB
	}
	return 0
}

// reconfigureVM reconfigures the VM with new VMClass resources
func (r *VirtualMachineReconciler) reconfigureVM(
	ctx context.Context,
	vm *infravirtrigaudiov1beta1.VirtualMachine,
	provider contracts.Provider,
	ref contracts.VMRef,
	providerCR *infravirtrigaudiov1beta1.Provider,
	vmClass *infravirtrigaudiov1beta1.VMClass,
	vmImage *infravirtrigaudiov1beta1.VMImage,
	networks []*infravirtrigaudiov1beta1.VMNetworkAttachment,
) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	// Build the desired configuration. needsReconfigure already validated the
	// spec.resources override once for this same vm/vmClass, so this should
	// not fail on that account — but if a VMClass field is itself invalid
	// (e.g. diskDefaults.size), refuse it the same way createVM does: a clear
	// condition, never a provider call.
	req, err := r.buildCreateRequest(ctx, vm, providerCR, vmClass, vmImage, networks)
	if err != nil {
		logger.Error(err, "Failed to build reconfigure request")
		if contracts.IsInvalidSpec(err) {
			k8s.SetReconfiguringCondition(&vm.Status.Conditions, metav1.ConditionFalse, k8s.ReasonValidationError,
				fmt.Sprintf("Failed to build reconfigure request: %s", providerErrorMessage(err)), vm.Generation)
			r.updateStatus(ctx, vm)
			return ctrl.Result{RequeueAfter: vmCreateInvalidSpecRetryInterval}, nil
		}
		return ctrl.Result{}, err
	}

	// No disk is grown beyond the disk-size limit: a size above it is
	// withheld from the request (the VM's other changes still go out), and
	// reported once (disk_size_limit.go). A disk already larger is never
	// shrunk: every provider resizes grow-only.
	withheld := withholdDiskGrowthOverLimit(&req, r.MaxDiskSize, providerCR, vmClass)
	r.warnDiskGrowthWithheld(vm, withheld)
	// Recorded in its own condition, before the call, so every outcome below
	// (synchronous, an async task, a change pending a restart, a failure)
	// keeps it with the status write that ends this reconcile.
	setDiskSizeWithinLimitCondition(vm, withheld)

	// A Provider that requires operation identity gets the Reconfigure as a
	// signed attempt with exactly this request.
	if identityRequired(providerCR) {
		return r.startIdentityReconfigure(ctx, vm, providerCR, provider, ref, vmClass, req)
	}

	// Call provider reconfigure
	result, err := provider.Reconfigure(ctx, ref, req)
	taskRef := result.TaskRef
	if err != nil {
		// The failed call may have applied part of the change: record it
		// (recordReconfigureFailure — on a clustered Provider the size is
		// counted at the larger of the recorded and the desired one, review H1)
		// before anything else, so it is re-sent — on the VM's backoff (review
		// H2) — until one succeeds.
		retryAfter := r.recordReconfigureFailure(vm, ref, vmClass, err)
		// As for Power: a clustered VM's host-scoped unavailability or
		// not-found is a host-level fact, not a reconfigure failure to retry
		// every few seconds (ADR-0007 Addendum A, slice 2).
		if res, handled := r.handleRoutedOpError(ctx, vm, ref, err, errReasonProviderReconfigure); handled {
			return res, nil
		}
		if res, held := r.holdOwnerRefusal(ctx, vm, ref, err, "reconfigure"); held {
			return res, nil
		}
		if contracts.IsReconfigureNeedsPowerOff(err) {
			logger.Info("Reconfigure waits for the VM to be powered off: the running VM cannot take the change",
				"retryAfter", retryAfter, "detail", err.Error())
		} else {
			logger.Error(err, "Failed to reconfigure VM", "retryAfter", retryAfter)
		}
		r.updateStatus(ctx, vm)
		return ctrl.Result{RequeueAfter: max(retryAfter, routedCallRetryAfter(ref, err))}, nil
	}
	r.recordReconfigureSuccess(vm)

	// Update status with reconfiguration info
	now := metav1.NewTime(r.now())
	vm.Status.LastReconfigureTime = &now

	switch {
	case ref.Routed() && !result.Honest:
		// A clustered VM's accounting trusts only an answer marked honest
		// (review L1): an unmarked one — an older provider image behind a stale
		// capability snapshot — is not trusted. See recordUnmarkedResult.
		logger.Info("Reconfigure answered without the honest-result marker; not trusting it")
		r.recordUnmarkedResult(vm, vmClass)
		r.updateStatus(ctx, vm)
		return ctrl.Result{RequeueAfter: restartPendingRecheckInterval}, nil
	case taskRef != "":
		vm.Status.ReconfigureTaskRef = taskRef
		k8s.SetReconfiguringCondition(&vm.Status.Conditions, metav1.ConditionTrue, k8s.ReasonUpdating, "VM reconfiguration in progress", vm.Generation)
	case result.RestartRequired:
		// Applied to the persistent definition only: see recordRestartPending
		// for what status.currentResources then holds.
		logger.Info("Reconfigure applied to the VM's persistent definition only; it takes effect at the next power cycle")
		r.recordRestartPending(vm, vmClass)
		r.updateStatus(ctx, vm)
		return ctrl.Result{RequeueAfter: restartPendingRecheckInterval}, nil
	default:
		// Reconfigure completed synchronously, update current resources
		r.updateCurrentResources(vm, vmClass)
		k8s.SetReconfiguringCondition(&vm.Status.Conditions, metav1.ConditionFalse, k8s.ReasonReconcileSuccess, "VM reconfigured successfully", vm.Generation)
		setVMReady(vm)
	}

	r.updateStatus(ctx, vm)
	return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
}

// updateCurrentResources records vm's effective resources (the VMClass
// values with any spec.resources override applied — see effectiveResources)
// as status.currentResources. Callers must call it only right after a
// Create or Reconfigure the provider has confirmed applied — synchronously,
// or an async task that has completed — never speculatively from the
// desired spec: the provider contract's Create/Reconfigure/Describe
// responses carry no resource fields back (contracts.CreateResponse,
// contracts.DescribeResponse), so what was sent in the just-confirmed
// request is the closest honest record available. If effectiveResources
// cannot be computed (the override is out of bounds — unexpected here, since
// callers only reach this after a request built from the same vm/vmClass
// with the same helper already succeeded), status.currentResources is left
// exactly as it was rather than overwritten with a wrong value. A Reconfigure
// the provider applied to the VM's persistent definition only
// (RestartRequired) is recorded by recordRestartPending instead.
func (r *VirtualMachineReconciler) updateCurrentResources(vm *infravirtrigaudiov1beta1.VirtualMachine, vmClass *infravirtrigaudiov1beta1.VMClass) {
	cpu, memoryMiB32, err := effectiveResources(vm, vmClass)
	if err != nil {
		ctrl.Log.WithName("updateCurrentResources").Error(err,
			"Cannot compute effective resources; leaving status.currentResources unchanged",
			"vm", vm.Name, "namespace", vm.Namespace)
		return
	}
	memoryMiB := int64(memoryMiB32)

	if vm.Status.CurrentResources == nil {
		vm.Status.CurrentResources = &infravirtrigaudiov1beta1.VirtualMachineResources{}
	}
	vm.Status.CurrentResources.CPU = &cpu
	vm.Status.CurrentResources.MemoryMiB = &memoryMiB
}

// getRequeueInterval is how long a provisioned VM waits before its next
// poll, by the power state its provider reports. Providers report the
// canonical contracts power states (On, Off, Suspended, Unknown), read here
// through observedPowerState like everywhere else; anything it does not
// recognise polls fast.
func (r *VirtualMachineReconciler) getRequeueInterval(vm *infravirtrigaudiov1beta1.VirtualMachine, desc contracts.DescribeResponse) time.Duration {
	// Polling intervals for various states
	const (
		fastPoll     = 10 * time.Second // For transitional states
		waitingForIP = 10 * time.Second // Waiting for IP address (VMware Tools)
		normalPoll   = 2 * time.Minute  // For stable running VMs
		slowPoll     = 5 * time.Minute  // For stable powered-off VMs
	)

	switch observedPowerState(desc.PowerState) {
	case infravirtrigaudiov1beta1.ObservedPowerStateOn:
		if len(desc.IPs) == 0 {
			// Running but no address yet (DHCP, guest agent): keep polling fast.
			return waitingForIP
		}
		// VM is running and has IP - normal monitoring frequency
		return normalPoll
	case infravirtrigaudiov1beta1.ObservedPowerStateOff:
		// VM is off - slower polling
		return slowPoll
	case infravirtrigaudiov1beta1.ObservedPowerStateSuspended:
		// VM is suspended - normal polling
		return normalPoll
	default:
		// Unknown or transitional state - fast polling
		return fastPoll
	}
}

// getProviderInstance resolves a provider to a remote implementation
func (r *VirtualMachineReconciler) getProviderInstance(ctx context.Context, provider *infravirtrigaudiov1beta1.Provider) (contracts.Provider, error) {
	// All providers are now remote
	if r.RemoteResolver == nil {
		return nil, fmt.Errorf("no remote resolver available")
	}

	return r.RemoteResolver.GetProvider(ctx, provider) //nolint:wrapcheck
}

// recordIPDiscoveryIfFirstSeen emits a single
// virtrigaud_ip_discovery_duration_seconds sample on the no-IPs →
// has-IPs transition for this VM. Pure function (no reconciler state)
// so it is unit-testable without standing up the full envtest harness.
//
// Inputs:
//   - currentIPs: the value of vm.Status.IPs BEFORE the reconciler
//     overwrites it with descIPs. The pre-update value is what tells us
//     whether the VM has previously been observed with IPs.
//   - descIPs:    the IPs the provider just reported via Describe.
//   - creationTime: vm.CreationTimestamp. Used as the baseline for the
//     duration measurement, so the metric reads as "kubectl apply →
//     first IP visible". Zero-valued (defensive) → skip.
//   - providerType: the value of provider.Spec.Type, used as the
//     provider_type metric label.
//
// Gate semantics (all three must hold; otherwise skip silently):
//  1. currentIPs is empty (we have not previously observed any IP)
//  2. descIPs is non-empty (the provider just gave us an IP)
//  3. creationTime is non-zero (CreationTimestamp is present)
//
// Idempotency across manager restarts is achieved at the persistence
// layer: vm.Status.IPs is committed to etcd as soon as the gate fires
// once (the very next line in Reconcile does
// `vm.Status.IPs = desc.IPs`), so subsequent reconciles after the
// transition see currentIPs non-empty and the gate short-circuits.
//
// G7.2 / #127.
func recordIPDiscoveryIfFirstSeen(currentIPs, descIPs []string, creationTime metav1.Time, providerType string) {
	if len(currentIPs) != 0 {
		return // already observed IPs in a previous reconcile
	}
	if len(descIPs) == 0 {
		return // VM still doesn't have an IP this round
	}
	if creationTime.IsZero() {
		return // defensive — CRs fetched via the API server always have this
	}
	metrics.RecordIPDiscovery(providerType, time.Since(creationTime.Time))
}

// vmIsAdopted reports whether the VirtualMachine is marked adopted, i.e. its
// underlying hypervisor VM is created by the adoption/clone controller (which
// sets Status.ID out-of-band) rather than by the VirtualMachine controller.
// The VirtualMachine controller consults this before its create decision to
// avoid double-creating a VM whose Status.ID has not yet been written (issue
// #179).
func vmIsAdopted(vm *infravirtrigaudiov1beta1.VirtualMachine) bool {
	return vm.Labels[AdoptedLabel] == AdoptedLabelValue
}

// vmsForGrantChange returns the VirtualMachines a consumer-grant change may
// affect (consumerGrantIndex): for a Namespace label change, the VMs there that
// reference another namespace's objects or are refused; for a selector change,
// the VMs that reference that object from another namespace — so a grant, and
// a revocation, takes effect promptly.
func (r *VirtualMachineReconciler) vmsForGrantChange(ctx context.Context, indexValue string) []reconcile.Request {
	return requestsForGrantChange(ctx, r.Client, &infravirtrigaudiov1beta1.VirtualMachineList{}, indexValue, nil)
}

// vmUpdateNeedsReconcile is the VirtualMachine update filter: a spec change
// (a new generation) is reconciled, a status-only update is not (it would
// loop on the controller's own writes). A VM being deleted is reconciled
// when its deletion is requested, and then only when something the delete
// path reads in its metadata changes: its annotations — a force-delete or
// orphan-on-delete set on a VM whose delete is held (a backoff of up to 5
// minutes, ADR-0007 A6.1) takes effect at once — or its finalizers. Its own
// status writes, and any other metadata-only update, are not reconciled: every
// delete-path hold returns its own RequeueAfter, so a hold is retried on its
// backoff and never at once because it wrote its status. Labels are not read
// by the delete path.
func vmUpdateNeedsReconcile(oldVM, newVM *infravirtrigaudiov1beta1.VirtualMachine) bool {
	if oldVM.Generation != newVM.Generation {
		return true
	}
	if newVM.DeletionTimestamp.IsZero() {
		// A migration target waiting for its import whose pending host its
		// migration released (B1.2, ADR-0007 Addendum B; this controller never
		// clears it for such a VM, which it never sends a Create) is re-placed
		// at once.
		if awaitingMigrationImport(newVM) && pendingHost(oldVM) != "" && pendingHost(newVM) == "" {
			return true
		}
		// A create just recorded is described at once (createRecorded).
		if createRecorded(oldVM, newVM) {
			return true
		}
		// An operator resolving a create held for an unknown outcome.
		return oldVM.Annotations[createOutcomeAnnotation] != newVM.Annotations[createOutcomeAnnotation]
	}
	if oldVM.DeletionTimestamp.IsZero() {
		return true // the deletion was just requested
	}
	return !maps.Equal(oldVM.Annotations, newVM.Annotations) || !slices.Equal(oldVM.Finalizers, newVM.Finalizers)
}

// createRecorded reports whether an update records a VM's provider id for the
// first time: the status write that ends a successful Create (clustered or
// single-host), or the id the clone and adoption controllers set. A Create
// answers only the id (and a task), so the VM's power state, IPs and Ready
// come from the Describe of the next reconcile; reconciling this update starts
// it at once instead of after createdDescribeFallback. The event is delivered
// once the cache holds the id, so that reconcile describes the VM and never
// takes the create path again; it writes no new id, so it starts no loop.
func createRecorded(oldVM, newVM *infravirtrigaudiov1beta1.VirtualMachine) bool {
	return oldVM.Status.ID == "" && newVM.Status.ID != ""
}

// SetupWithManager sets up the controller with the Manager. Besides its own
// VirtualMachines it watches Namespace label changes and the
// spec.consumerNamespaceSelector of Providers, VMClasses and VMImages, so a
// cross-namespace grant (or revocation) takes effect without waiting for the
// slow recheck, and any spec change of a Provider, VMClass or VMImage a VM
// whose create was refused references, so that create is retried at once
// (withCreateRefusalWatches).
func (r *VirtualMachineReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if err := indexConsumerGrants(mgr, &infravirtrigaudiov1beta1.VirtualMachine{}, vmConsumerGrantIndexValues); err != nil {
		return err
	}
	if err := indexPlacementProvider(mgr); err != nil {
		return err
	}
	if err := indexCreateRefusals(mgr); err != nil {
		return err
	}
	r.placementIndex = placementVMIndexer(mgr)
	b := ctrl.NewControllerManagedBy(mgr).
		For(&infravirtrigaudiov1beta1.VirtualMachine{})
	b = r.withCreateRefusalWatches(b)
	return withConsumerGrantWatches(b, r.vmsForGrantChange).
		WithEventFilter(predicate.Funcs{
			UpdateFunc: func(e event.UpdateEvent) bool {
				oldVM, ok1 := e.ObjectOld.(*infravirtrigaudiov1beta1.VirtualMachine)
				newVM, ok2 := e.ObjectNew.(*infravirtrigaudiov1beta1.VirtualMachine)
				if ok1 && ok2 {
					return vmUpdateNeedsReconcile(oldVM, newVM)
				}
				return true
			},
			DeleteFunc: func(e event.DeleteEvent) bool {
				// Handle deletion in Reconcile through finalizers
				return false
			},
		}).
		WithOptions(controller.Options{
			MaxConcurrentReconciles: 10, // Process up to 10 VMs in parallel
		}).
		Named("virtualmachine").
		Complete(r)
}
