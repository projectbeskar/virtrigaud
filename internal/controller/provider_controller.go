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
	"strings"
	"sync"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/clustered/hostsecret"
	"github.com/projectbeskar/virtrigaud/internal/devgate"
	"github.com/projectbeskar/virtrigaud/internal/fencing"
	"github.com/projectbeskar/virtrigaud/internal/k8s"
	"github.com/projectbeskar/virtrigaud/internal/obs/metrics"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
	storagemigration "github.com/projectbeskar/virtrigaud/internal/storage/migration"
	"github.com/projectbeskar/virtrigaud/internal/util"
)

// Reason labels used in metrics.RecordError calls for the Provider
// reconciler. See virtualmachine_controller.go for the naming convention.
// These constants are package-local; the `errReason*` prefix prevents
// collisions with the VirtualMachine reconciler's taxonomy.
const (
	errReasonGetProvider             = "get-provider"
	errReasonRuntimeSpecInvalid      = "runtime-spec-invalid"
	errReasonServiceReconcile        = "service-reconcile-failed"
	errReasonServiceAccountReconcile = "serviceaccount-reconcile-failed"
	errReasonDeploymentReconcile     = "deployment-reconcile-failed"
	errReasonHostInventoryReconcile  = "hostinventory-reconcile-failed"
	errReasonCleanupFailed           = "cleanup-failed"
	errReasonTLSNotConfigured        = "tls-not-configured"
	errReasonProviderFinalizer       = "provider-finalizer"
	errReasonProviderInUse           = "provider-in-use-check"
)

// TLS Condition vocabulary surfaced on Provider.Status.Conditions by
// the reconciler. Wired in v0.3.7 PR-1 (ADR-0003 / umbrella #156).
//
// Reasons:
//   - TLSBlockMissing — spec.runtime.service.tls is nil. Loud-failure
//     state; the reconciler refuses to create/update the Deployment
//     until the operator makes an explicit TLS decision.
//   - ExplicitlyDisabled — tls.enabled=false. Plaintext opt-out; visible
//     to compliance auditors via this Condition.
//   - SecretRefMissing — tls.enabled=true but secretRef is empty.
//   - Enabled — tls.enabled=true with a referenced Secret; the
//     Deployment is provisioned with the TLS volume mounted.
const (
	providerConditionTLSConfigured  = "TLSConfigured"
	providerReasonTLSBlockMissing   = "TLSBlockMissing"
	providerReasonTLSDisabled       = "ExplicitlyDisabled"
	providerReasonTLSSecretRefEmpty = "SecretRefMissing"
	providerReasonTLSEnabled        = "Enabled"
)

// tlsBlockMissingMessage is the operator-facing message attached to the
// `TLSConfigured=False, Reason=TLSBlockMissing` Condition. Kept as a
// package-level constant so the test suite can assert on it byte-for-
// byte and the wording stays in lock-step with what the release notes
// promise. See ADR-0003 / umbrella #156.
const tlsBlockMissingMessage = "TLS is on-by-default in v0.3.7. To proceed: (a) provision a Secret with tls.crt/tls.key/ca.crt and set spec.runtime.service.tls.enabled=true with secretRef pointing at it, OR (b) explicitly set spec.runtime.service.tls.enabled=false to keep plaintext (lab / migration scenarios). See umbrella #156 for the runbook."

// providerCredentialsMountPath is the in-pod path where the manager mounts
// the Provider's credentials Secret (spec.credentialSecretRef).
const providerCredentialsMountPath = "/etc/virtrigaud/credentials" // #nosec G101 -- a mount path, not a credential

// The keys of the credentials Secret of a clustered Provider for per-host
// agents that hold its Provider identity certificate and key (a
// kubernetes.io/tls Secret's keys; development builds only).
const (
	agentClientCertKey = "tls.crt"
	agentClientKeyKey  = "tls.key"
)

// providerTLSMountPath is the in-pod path where the manager mounts the
// provider's TLS Secret (matches the path documented in ADR-0003 and
// consumed by PR-2 in the provider-side `main.go` files).
const providerTLSMountPath = "/etc/virtrigaud/tls"

// envProviderInsecure is the env-var name the provider-side
// ResolveTLSAndAuth (sdk/provider/server/tlsconfig.go) consults to decide
// whether a missing TLS mount is an intentional plaintext opt-out or a
// misconfiguration. It MUST match sdk/provider/server.EnvInsecure
// verbatim. It is duplicated here (not imported) because the SDK module
// depends on the root module — importing the SDK from the controller
// would invert that dependency, the same reason providerTLSMountPath is
// duplicated.
//
// Wired in v0.3.7 PR-3 (ADR-0003 / umbrella #156): without this, a
// tls.enabled=false Provider produces a pod with no TLS mount AND no
// opt-out env-var, so ResolveTLSAndAuth takes its hard-error branch and
// the provider crash-loops. Setting this to "true" on the plaintext path
// is the integration glue that makes PR-1 (controller mount) and PR-2
// (provider resolve) work together.
const envProviderInsecure = "VIRTRIGAUD_PROVIDER_INSECURE"

// providerTLSVolumeName is the Pod volume name used for the provider's
// TLS Secret. Referenced by both the Volume (in buildPodVolumes) and the
// VolumeMount (in buildProviderContainer) — must match.
const providerTLSVolumeName = "provider-tls"

// Capability-reporting Condition vocabulary surfaced on
// Provider.Status.Conditions (issue #176). The reconciler best-effort
// queries the provider's GetCapabilities RPC once the provider runtime is
// Running and no pod of a superseded rollout is left, and again when they may
// have changed (refreshReportedCapabilities), and surfaces the outcome here.
// The condition is set by each read, so its observedGeneration is the
// Provider generation of the last read. This is purely informational: a
// failure to report capabilities never flips Healthy or fails the reconcile
// (see reconcileReportedCapabilities).
//
// Reasons:
//   - CapabilitiesFetched — capabilities were fetched and recorded on
//     Status.ReportedCapabilities.
//   - CapabilitiesUnavailable — no capability reader is configured, or the
//     read failed (runtime not Running, TLS material not loadable, the
//     GetCapabilities RPC failed). Best-effort; non-fatal.
const (
	providerConditionCapabilitiesReported = "CapabilitiesReported"
	providerReasonCapabilitiesFetched     = "CapabilitiesFetched"
	providerReasonCapabilitiesUnavailable = "CapabilitiesUnavailable"
)

// providerConditionAvailable is the Provider condition that is True while the
// runtime Deployment has a ready replica (status.healthy follows it);
// providerReasonDeploymentNotReady is its reason (and ProviderRuntimeReady's)
// when it has none.
const (
	providerConditionAvailable       = "ProviderAvailable"
	providerReasonDeploymentNotReady = "DeploymentNotReady"
)

// reasonDevProviderTypeNotEnabled is the reason of ProviderRuntimeReady and
// ProviderAvailable on a Provider of a development-only type the manager's
// development gate does not enable (refuseDisabledDevProviderType).
const reasonDevProviderTypeNotEnabled = "DevProviderTypeNotEnabled"

// ProviderReconciler reconciles a Provider object
type ProviderReconciler struct {
	client.Client
	Scheme *runtime.Scheme

	// APIReader reads straight from the API server, bypassing the informer
	// cache (the manager's GetAPIReader): right before the in-use finalizer of
	// a Provider being deleted is removed, what still uses it is counted again
	// through it (ADR-0010), so a use the cache has not seen yet holds the
	// Provider. Optional: nil uses the client.
	APIReader client.Reader

	// CapabilityReader reads the running provider's capabilities for
	// Status.ReportedCapabilities (issue #176), over a connection opened for
	// each read (remote.Resolver in the manager). May be nil in tests that do
	// not exercise capability reporting; reconcileReportedCapabilities is
	// nil-safe and treats a nil reader as "capabilities unavailable". When
	// they are read: refreshReportedCapabilities.
	CapabilityReader ProviderCapabilityReader

	// capabilityReads records, per Provider (namespace/name), the
	// *capabilityReadState of the last capability read written to its status.
	capabilityReads sync.Map

	// capabilityReadFailures records, per Provider (namespace/name), the
	// *capabilityReadFailure of its last failed capability read.
	capabilityReadFailures sync.Map

	// capabilityRefreshInterval and capabilitySettleDelay override
	// defaultCapabilityRefreshInterval and the settle delay derived from the
	// pods' termination grace period (tests). Zero: the defaults.
	capabilityRefreshInterval time.Duration
	capabilitySettleDelay     time.Duration

	// TmpSizeLimit is the manager-wide sizeLimit of the writable /tmp emptyDir
	// of the provider pods (the manager's --provider-tmp-size-limit): a value
	// ParseProviderTmpSizeLimit accepts, applied to every provider type. Empty
	// means the per-type default (defaultProviderTmpSizeLimit). A Provider's
	// ProviderTmpSizeLimitAnnotation overrides both.
	TmpSizeLimit string

	// TmpSizeLimitMax is the ceiling on a provider pod's /tmp sizeLimit (the
	// manager's --provider-tmp-size-limit-max): a positive quantity, or empty
	// for no ceiling. With it set, a ProviderTmpSizeLimitAnnotation above it
	// (or "none") is clamped to it with a Warning event, and the manager-wide
	// and per-type defaults are capped at it.
	TmpSizeLimitMax string

	// EnabledDevProviderTypes are the development-only provider types
	// (IsDevOnlyProviderType) the manager's development gate enables
	// (--enable-dev-provider-types); always empty in a release build. The
	// runtime of a Provider of a development-only type it does not enable is
	// never deployed or updated (refuseDisabledDevProviderType). Read only.
	EnabledDevProviderTypes map[infravirtrigaudiov1beta1.ProviderType]struct{}
	// AgentProviderInventoryWatch lists, from
	// --dev-agent-provider-inventory-watch (development builds only), the
	// clustered per-host agent Providers whose Deployment follows its
	// inventory Secret through the API: a ServiceAccount token, the
	// --hosts-secret and --provider-uid arguments, and no inventory volume.
	// List a Provider only together with the chart's
	// experimental.agentProviderInventoryWatch grant for it.
	AgentProviderInventoryWatch map[types.NamespacedName]struct{}
	// FencingLeaseNamespace, when set (development builds started with the
	// fencing authority), is the manager namespace holding its
	// leader-election Lease: a fencing Provider that follows its inventory
	// Secret through the API is started with --fencing-lease-namespace, and
	// relays no grant below the epoch the Lease commits for it (its gate
	// stays open while it cannot read the Lease, for example without the
	// chart's experimental.agentProviderInventoryWatch.fencingLease grant).
	FencingLeaseNamespace string

	// HostEnrolment is the per-host agent enrolment configuration
	// (development builds only; nil: none). The host-inventory render reads
	// enrolled hosts' key pins from it, and renders its CA bundle; without
	// it, no host of a Provider that runs per-host agents is rendered.
	HostEnrolment *HostEnrolmentConfig

	// OperationSignerLoaded reports whether the manager has an operation
	// signer (development builds started with one; never a release build). A
	// Provider whose type requires operation identity reports Ready=False
	// without one. Read only.
	OperationSignerLoaded bool

	// HostInventory is the host inventory policy (development builds; nil:
	// the default). A Provider whose type runs a per-host agent reports
	// Ready=False while a configured component allow-list is not in force.
	// Read only.
	HostInventory *HostInventoryPolicy

	// Fencing evaluates the authority of fencing Providers (development
	// builds started with --dev-fencing-authority; nil otherwise, and then
	// status.fencing is never set). Read only.
	Fencing ProviderFencing

	// intentSkipWarned remembers, per Provider (namespace, name and UID) and
	// Secret name, the intent Secrets the sweeper kept for disagreeing
	// annotations that a Warning event was recorded for, so each is
	// announced once. An entry is dropped once a sweep no longer keeps its
	// Secret (it was deleted, or now agrees) and when its Provider is gone
	// (forgetIntentWarnings).
	intentSkipWarned sync.Map

	// tmpLimitWarned records, per Provider, the annotation value last
	// announced by a TmpSizeLimitClamped event, so a clamp is announced once,
	// not on every reconcile.
	tmpLimitWarned sync.Map

	// namespaceReadForbiddenLogged records the namespaces whose Namespace read
	// was refused (Forbidden, e.g. namespace-scoped RBAC), so that is logged
	// once per namespace rather than on every reconcile of a held Provider.
	namespaceReadForbiddenLogged sync.Map

	// Recorder emits Events on the Provider — currently a Warning when a
	// clustered Host is skipped from the host-inventory render because its
	// credentials could not be resolved (ADR-0007 D3). May be nil in tests;
	// surfaceHostCredentialStatus is nil-safe and falls back to the persisted
	// condition alone.
	Recorder record.EventRecorder
}

// +kubebuilder:rbac:groups=infra.virtrigaud.io,resources=providers,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=infra.virtrigaud.io,resources=providers/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=infra.virtrigaud.io,resources=providers/finalizers,verbs=update
// +kubebuilder:rbac:groups=infra.virtrigaud.io,resources=virtualmachines,verbs=get;list;watch
// +kubebuilder:rbac:groups=infra.virtrigaud.io,resources=vmsnapshots;vmclones;vmmigrations,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=namespaces,verbs=get;list;watch
// +kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=services,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=serviceaccounts,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=persistentvolumeclaims,verbs=get;list;watch
// +kubebuilder:rbac:groups=storage.k8s.io,resources=storageclasses,verbs=get
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch

// Reconcile manages Provider resources and their runtime deployments.
//
// Observability: per-call timer + outcome inference via deferred block
// emits `virtrigaud_manager_reconcile_total{kind="Provider",outcome=...}`
// and `virtrigaud_manager_reconcile_duration_seconds{kind="Provider"}`.
// Specific error sites also record `virtrigaud_errors_total{reason=...,
// component="manager"}`. Reason taxonomy: see the `errReason*` constants
// at the top of this file.
//
// Named return values (`result`, `retErr`) are required by the deferred
// outcome-inference block — do not change the signature without updating
// the defer.
func (r *ProviderReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, retErr error) {
	timer := metrics.NewReconcileTimer("Provider")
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

	// Fetch the Provider
	var provider infravirtrigaudiov1beta1.Provider
	if err := r.Get(ctx, req.NamespacedName, &provider); err != nil {
		if apierrors.IsNotFound(err) {
			logger.Info("Provider not found, may have been deleted")
			r.forgetCapabilityReads(req.NamespacedName)
			r.forgetIntentWarnings(req.Namespace, req.Name, "", nil)
			return ctrl.Result{}, nil
		}
		logger.Error(err, "Failed to get Provider")
		metrics.RecordError(errReasonGetProvider, metrics.ComponentManager)
		return ctrl.Result{}, err
	}

	// A Provider being deleted is held while anything still needs it, with its
	// runtime kept up; it is released (runtime torn down, finalizer removed)
	// only once nothing does, or on force-delete (ADR-0010).
	if !provider.DeletionTimestamp.IsZero() {
		// Its fencing state in this process is dropped: a Provider being
		// deleted is never evaluated again.
		if f, ok := r.Fencing.(interface{ Forget(providerUID string) }); ok {
			f.Forget(string(provider.UID))
		}
		return r.handleDeletion(ctx, &provider)
	}

	// Keep the in-use finalizer on every live Provider (ADR-0010 D1). This
	// also adds it to every Provider that existed before the upgrade.
	if !k8s.HasFinalizer(&provider, infravirtrigaudiov1beta1.ProviderInUseFinalizer) {
		if err := k8s.AddFinalizer(ctx, r.Client, &provider, infravirtrigaudiov1beta1.ProviderInUseFinalizer); err != nil {
			metrics.RecordError(errReasonProviderFinalizer, metrics.ComponentManager)
			return ctrl.Result{}, fmt.Errorf("add in-use finalizer to Provider %s: %w", req.NamespacedName, err)
		}
	}

	// The status as read: writeProviderStatus writes over a concurrent
	// status.adoption write only while this controller's own fields are
	// still as read here (provider_status_write.go).
	base := provider.Status.DeepCopy()

	// Reconcile the runtime and derive the runtime status fields.
	result, deployment, err := r.reconcileRuntimeStatus(ctx, &provider)

	// A healthy live Provider records when it was last seen healthy.
	if provider.Status.Healthy {
		now := metav1.Now()
		provider.Status.LastHealthCheck = &now
	}

	// Best-effort: once the provider is available and its runtime is
	// Running, query and surface the provider's self-reported capabilities
	// (issue #176) — after a rollout of its runtime is complete, and again
	// when they may have changed (refreshReportedCapabilities). This must
	// never fail the reconcile or flip Healthy — see
	// reconcileReportedCapabilities.
	var capabilityRead *capabilityReadState
	if provider.Status.Healthy &&
		provider.Status.Runtime != nil &&
		provider.Status.Runtime.Phase == infravirtrigaudiov1beta1.ProviderRuntimePhaseRunning {
		var after time.Duration
		after, capabilityRead = r.refreshReportedCapabilities(ctx, &provider, deployment)
		if err == nil {
			result = requeueNoLaterThan(result, after)
		}
	}

	// The operation-intent Secrets of a Provider that requires operation
	// identity that no attempt needs any more are removed (best effort; the
	// next reconcile tries again).
	if identityRequired(&provider) {
		r.sweepOperationIntents(ctx, &provider)
	}

	// A fencing Provider's authority (development builds with fencing):
	// held or not, computed afresh on every reconcile, and its epoch for
	// this leadership term.
	if r.Fencing != nil && fencing.AppliesTo(provider.Spec.Type) {
		after := r.reconcileFencingStatus(ctx, &provider)
		if err == nil {
			result = requeueNoLaterThan(result, after)
		}
	}

	if updateErr := r.writeProviderStatus(ctx, base, &provider); updateErr == nil {
		// The capabilities read above are on the Provider now: record the
		// read. A read whose status write failed is not recorded, so the
		// next reconcile reads them again.
		r.commitCapabilityRead(&provider, capabilityRead)
	} else {
		// This reconcile's read was behind a newer write of its own fields:
		// nothing was written and it runs again shortly from the live state
		// (not an error).
		if isProviderStatusContention(updateErr) {
			logger.Info("Provider status changed since this reconcile read it; not overwriting it, requeueing")
			if err == nil {
				return ctrl.Result{RequeueAfter: providerStatusConflictRequeue}, nil
			}
			return result, err
		}
		logger.Error(updateErr, "Failed to update Provider status")
		if err == nil {
			// Retried with the error's backoff; a result beside an error is
			// ignored by controller-runtime.
			return ctrl.Result{}, updateErr
		}
	}

	return withClusteredResync(&provider, result, err), err
}

// clusteredProviderResync is how often a clustered Provider is reconciled
// without an event: its host-inventory Secret is re-rendered (picking up a
// fixed Host credential Secret, which nothing watches) and its connectedVMs
// recounted. The Host controller's heartbeat status writes used to re-enqueue
// the Provider once per Host per minute; the Host watch now ignores status
// writes (hostInventoryChanged), so this keeps the same nominal one-minute
// cadence with one reconcile per Provider instead of one per Host (a nominal
// interval, not a deadline: queueing and error backoff can delay it).
const clusteredProviderResync = hostHeartbeatInterval

// withClusteredResync bounds a successful clustered Provider reconcile's
// requeue to clusteredProviderResync. Single-topology or deleting Providers,
// errors, immediate requeues and shorter requeues are returned unchanged.
func withClusteredResync(provider *infravirtrigaudiov1beta1.Provider, result ctrl.Result, err error) ctrl.Result {
	if err != nil || result.Requeue || !isClusterTopology(provider) || provider.DeletionTimestamp != nil {
		return result
	}
	if result.RequeueAfter == 0 || result.RequeueAfter > clusteredProviderResync {
		result.RequeueAfter = clusteredProviderResync
	}
	return result
}

// reconcileRuntimeStatus reconciles the Provider's remote runtime (Service,
// ServiceAccount, clustered host inventory, Deployment) and fills in the
// runtime-derived status fields: status.runtime, the runtime conditions,
// ConnectedVMs and Healthy. It writes no Provider status; the caller does. It
// is shared by a live Provider and a Provider held by the in-use finalizer,
// whose runtime must stay up (ADR-0010 D3). It returns the runtime Deployment
// as last written or read (nil when it was not reached).
func (r *ProviderReconciler) reconcileRuntimeStatus(ctx context.Context, provider *infravirtrigaudiov1beta1.Provider) (ctrl.Result, *appsv1.Deployment, error) {
	logger := log.FromContext(ctx)

	// Initialize runtime status if needed
	if provider.Status.Runtime == nil {
		provider.Status.Runtime = &infravirtrigaudiov1beta1.ProviderRuntimeStatus{}
	}
	provider.Status.ObservedGeneration = provider.Generation

	// A development-only type the gate does not enable is never run: a
	// release build refuses it even where the Provider webhook is not served.
	if r.refuseDisabledDevProviderType(provider) {
		return ctrl.Result{}, nil, nil
	}

	// Validate that runtime is configured (now required)
	if provider.Spec.Runtime == nil {
		err := fmt.Errorf("runtime configuration is required")
		k8s.SetCondition(&provider.Status.Conditions, "ProviderRuntimeReady", metav1.ConditionFalse, "MissingRuntime", err.Error(), provider.Generation)
		metrics.RecordError(errReasonRuntimeSpecInvalid, metrics.ComponentManager)
		return ctrl.Result{}, nil, err
	}

	// Set runtime mode (always Remote)
	provider.Status.Runtime.Mode = infravirtrigaudiov1beta1.RuntimeModeRemote

	// Handle remote runtime reconciliation
	result, deployment, err := r.reconcileRemoteRuntime(ctx, provider)

	// Count connected VMs
	connectedVMs, countErr := r.countConnectedVMs(ctx, provider)
	if countErr != nil {
		logger.V(1).Info("Failed to count connected VMs", "error", countErr)
		// Don't fail reconciliation if counting fails, just log it
	} else {
		provider.Status.ConnectedVMs = connectedVMs
	}

	// Set healthy status based on ProviderAvailable condition
	providerAvailable := k8s.GetCondition(provider.Status.Conditions, providerConditionAvailable)
	provider.Status.Healthy = providerAvailable != nil && providerAvailable.Status == metav1.ConditionTrue

	return result, deployment, err
}

// refuseDisabledDevProviderType reports whether provider is of a
// development-only type (IsDevOnlyProviderType) that r's development gate does
// not enable. Such a Provider is reported not ready (ProviderRuntimeReady and
// ProviderAvailable False, reason DevProviderTypeNotEnabled, Healthy false)
// and its runtime is neither deployed nor updated; a runtime deployed while
// the gate was on is left as it is (nothing is deleted). The type is
// immutable and the gate changes only with a manager restart, which
// reconciles every Provider again, so nothing is requeued.
func (r *ProviderReconciler) refuseDisabledDevProviderType(provider *infravirtrigaudiov1beta1.Provider) bool {
	t := provider.Spec.Type
	if !infravirtrigaudiov1beta1.IsDevOnlyProviderType(t) {
		return false
	}
	if _, enabled := r.EnabledDevProviderTypes[t]; enabled {
		return false
	}
	msg := fmt.Sprintf("provider type %q is development-only and is not available in this build: "+
		"its runtime is not deployed (only a development build of the manager started with --%s=%s runs it)",
		t, infravirtrigaudiov1beta1.DevProviderTypesFlagName, t)
	k8s.SetCondition(&provider.Status.Conditions, "ProviderRuntimeReady", metav1.ConditionFalse,
		reasonDevProviderTypeNotEnabled, msg, provider.Generation)
	k8s.SetCondition(&provider.Status.Conditions, providerConditionAvailable, metav1.ConditionFalse,
		reasonDevProviderTypeNotEnabled, msg, provider.Generation)
	provider.Status.Healthy = false
	return true
}

// reconcileReportedCapabilities best-effort fetches the provider's
// self-reported capabilities and records them on
// Status.ReportedCapabilities plus a CapabilitiesReported Condition
// (issue #176).
//
// This is strictly informational and MUST NOT affect reconcile outcome or
// the Healthy/Available status:
//   - A nil CapabilityReader or a failed read (the runtime not Running, the
//     TLS material not loadable, the GetCapabilities RPC failing) logs at
//     V(1)/info and sets the Condition to False with reason
//     CapabilitiesUnavailable. The previously-recorded ReportedCapabilities
//     (if any) are left untouched so a transient blip does not erase a
//     known-good snapshot.
//   - On success the Condition is True (reason CapabilitiesFetched) and
//     ReportedCapabilities is overwritten with the fresh snapshot.
//
// It reports whether the capabilities were read.
func (r *ProviderReconciler) reconcileReportedCapabilities(ctx context.Context, provider *infravirtrigaudiov1beta1.Provider) bool {
	logger := log.FromContext(ctx)

	if r.CapabilityReader == nil {
		logger.V(1).Info("Skipping capability report: no capability reader configured",
			"provider", provider.Name, "namespace", provider.Namespace)
		k8s.SetCondition(&provider.Status.Conditions,
			providerConditionCapabilitiesReported, metav1.ConditionFalse,
			providerReasonCapabilitiesUnavailable, "No capability reader configured", provider.Generation)
		return false
	}

	readCtx, cancel := context.WithTimeout(ctx, capabilityReadTimeout)
	defer cancel()
	caps, err := r.CapabilityReader.ReadCapabilities(readCtx, provider)
	if err != nil {
		logger.V(1).Info("Skipping capability report: reading the capabilities failed",
			"provider", provider.Name, "namespace", provider.Namespace, "error", err.Error())
		k8s.SetCondition(&provider.Status.Conditions,
			providerConditionCapabilitiesReported, metav1.ConditionFalse,
			providerReasonCapabilitiesUnavailable,
			fmt.Sprintf("GetCapabilities failed: %v", err), provider.Generation)
		return false
	}

	provider.Status.ReportedCapabilities = capabilitiesToReported(caps)
	k8s.SetCondition(&provider.Status.Conditions,
		providerConditionCapabilitiesReported, metav1.ConditionTrue,
		providerReasonCapabilitiesFetched, "Provider capabilities reported", provider.Generation)
	setOperationIdentityReadiness(provider, caps, r.OperationSignerLoaded)
	setComponentAllowListReadiness(provider, r.HostInventory)
	return true
}

// capabilitiesToReported maps the transport-agnostic contracts.Capabilities
// onto the CRD-facing v1beta1.ReportedCapabilities surfaced on Provider
// status (issue #176). The two structs are intentionally field-for-field
// mirrors; this helper is the single conversion point.
func capabilitiesToReported(caps contracts.Capabilities) *infravirtrigaudiov1beta1.ReportedCapabilities {
	return &infravirtrigaudiov1beta1.ReportedCapabilities{
		SupportsReconfigureOnline:   caps.SupportsReconfigureOnline,
		SupportsDiskExpansionOnline: caps.SupportsDiskExpansionOnline,
		SupportsSnapshots:           caps.SupportsSnapshots,
		SupportsMemorySnapshots:     caps.SupportsMemorySnapshots,
		SupportsLinkedClones:        caps.SupportsLinkedClones,
		SupportsImageImport:         caps.SupportsImageImport,
		SupportedDiskTypes:          caps.SupportedDiskTypes,
		SupportedNetworkTypes:       caps.SupportedNetworkTypes,
		SupportsDiskExport:          caps.SupportsDiskExport,
		SupportsDiskImport:          caps.SupportsDiskImport,
		SupportedExportFormats:      caps.SupportedExportFormats,
		SupportedImportFormats:      caps.SupportedImportFormats,
		SupportsExportCompression:   caps.SupportsExportCompression,
		SupportedExportBackends:     caps.SupportedExportBackends,
		SupportedImportBackends:     caps.SupportedImportBackends,
		SupportedTransferModes:      caps.SupportedTransferModes,
		// ADR-0009 D8: surfaced so an operator can see why import-style
		// prepares through this Provider are held.
		SupportsImageArtifactIdentity: caps.SupportsImageArtifactIdentity,
		// Surfaced so an operator can see why resizes of VMs on a clustered
		// Provider are held.
		SupportsHonestReconfigure: caps.SupportsHonestReconfigure,
	}
}

// reconcileRemoteRuntime manages remote provider deployments and services. It
// returns the runtime Deployment as written or read (nil when it was not
// reached).
func (r *ProviderReconciler) reconcileRemoteRuntime(ctx context.Context, provider *infravirtrigaudiov1beta1.Provider) (ctrl.Result, *appsv1.Deployment, error) {
	logger := log.FromContext(ctx)

	// Validate remote runtime configuration
	if err := r.validateRemoteRuntimeSpec(provider); err != nil {
		k8s.SetCondition(&provider.Status.Conditions, "ProviderRuntimeReady", metav1.ConditionFalse, "InvalidConfiguration", err.Error(), provider.Generation)
		provider.Status.Runtime.Phase = infravirtrigaudiov1beta1.ProviderRuntimePhaseFailed
		provider.Status.Runtime.Message = err.Error()
		metrics.RecordError(errReasonRuntimeSpecInvalid, metrics.ComponentManager)
		return ctrl.Result{RequeueAfter: time.Minute}, nil, err
	}

	// Enforce the v0.3.7 TLS posture before provisioning anything.
	// Per ADR-0003 / umbrella #156, an unset tls block is a "loud
	// failure" — the manager refuses to deploy a provider until the
	// operator makes an explicit TLS decision. The Condition is the
	// visible signal; banking auditors verify posture by reading
	// `kubectl get providers -o yaml`.
	if !r.evaluateTLSPosture(ctx, provider) {
		provider.Status.Runtime.Phase = infravirtrigaudiov1beta1.ProviderRuntimePhaseFailed
		provider.Status.Runtime.Message = "TLS configuration required (see TLSConfigured Condition)"
		k8s.SetCondition(&provider.Status.Conditions, "ProviderRuntimeReady", metav1.ConditionFalse, "TLSNotConfigured", "Refusing to deploy provider runtime without an explicit TLS decision", provider.Generation)
		metrics.RecordError(errReasonTLSNotConfigured, metrics.ComponentManager)
		// Requeue on the same cadence as other config errors. Once the
		// operator edits the CR the Watch fires regardless, so the
		// requeue is just a belt-and-braces backstop.
		return ctrl.Result{RequeueAfter: time.Minute}, nil, nil
	}

	// Generate names for deployment, service, and service account
	deploymentName := r.getDeploymentName(provider)
	serviceName := r.getServiceName(provider)
	serviceAccountName := r.getServiceAccountName(provider)

	// Reconcile Service first (needed for endpoint)
	service, err := r.reconcileService(ctx, provider, serviceName)
	if err != nil {
		logger.Error(err, "Failed to reconcile service")
		k8s.SetCondition(&provider.Status.Conditions, "ProviderRuntimeReady", metav1.ConditionFalse, "ServiceError", fmt.Sprintf("Failed to create service: %v", err), provider.Generation)
		provider.Status.Runtime.Phase = infravirtrigaudiov1beta1.ProviderRuntimePhaseFailed
		provider.Status.Runtime.Message = err.Error()
		metrics.RecordError(errReasonServiceReconcile, metrics.ComponentManager)
		return ctrl.Result{RequeueAfter: time.Minute}, nil, err
	}

	// Reconcile the dedicated, least-privilege ServiceAccount before the
	// Deployment, so the pod's serviceAccountName resolves to an existing
	// (token-less, binding-less) identity instead of the namespace default SA.
	if _, err := r.reconcileServiceAccount(ctx, provider, serviceAccountName); err != nil {
		logger.Error(err, "Failed to reconcile service account")
		k8s.SetCondition(&provider.Status.Conditions, "ProviderRuntimeReady", metav1.ConditionFalse, "ServiceAccountError", fmt.Sprintf("Failed to create service account: %v", err), provider.Generation)
		provider.Status.Runtime.Phase = infravirtrigaudiov1beta1.ProviderRuntimePhaseFailed
		provider.Status.Runtime.Message = err.Error()
		metrics.RecordError(errReasonServiceAccountReconcile, metrics.ComponentManager)
		return ctrl.Result{RequeueAfter: time.Minute}, nil, err
	}

	// Render the clustered host-inventory Secret (ADR-0007 D3) BEFORE the
	// Deployment, so a topology=cluster provider's pod can mount it on first
	// start. For topology=single (the default) this is a no-op that issues no
	// API calls — the single-host path stays byte-for-byte unchanged (D9).
	if err := r.reconcileHostInventorySecret(ctx, provider); err != nil {
		logger.Error(err, "Failed to reconcile host-inventory secret")
		k8s.SetCondition(&provider.Status.Conditions, "ProviderRuntimeReady", metav1.ConditionFalse, "HostInventoryError", fmt.Sprintf("Failed to render host inventory: %v", err), provider.Generation)
		provider.Status.Runtime.Phase = infravirtrigaudiov1beta1.ProviderRuntimePhaseFailed
		provider.Status.Runtime.Message = err.Error()
		metrics.RecordError(errReasonHostInventoryReconcile, metrics.ComponentManager)
		return ctrl.Result{RequeueAfter: time.Minute}, nil, err
	}

	// Reconcile Deployment
	deployment, err := r.reconcileDeployment(ctx, provider, deploymentName)
	if stderrors.Is(err, errMigrationStorageDiscovery) {
		result, err := r.migrationStorageDiscoveryFailed(ctx, provider, deploymentName, err)
		return result, nil, err
	}
	if err != nil {
		logger.Error(err, "Failed to reconcile deployment")
		k8s.SetCondition(&provider.Status.Conditions, "ProviderRuntimeReady", metav1.ConditionFalse, "DeploymentError", fmt.Sprintf("Failed to create deployment: %v", err), provider.Generation)
		provider.Status.Runtime.Phase = infravirtrigaudiov1beta1.ProviderRuntimePhaseFailed
		provider.Status.Runtime.Message = err.Error()
		metrics.RecordError(errReasonDeploymentReconcile, metrics.ComponentManager)
		return ctrl.Result{RequeueAfter: time.Minute}, nil, err
	}

	// Update runtime status
	port := int32(9443)
	if provider.Spec.Runtime.Service != nil && provider.Spec.Runtime.Service.Port != 0 {
		port = provider.Spec.Runtime.Service.Port
	}

	provider.Status.Runtime.Endpoint = fmt.Sprintf("%s.%s.svc.cluster.local:%d", service.Name, provider.Namespace, port)
	provider.Status.Runtime.ServiceRef = &corev1.LocalObjectReference{Name: service.Name}

	// Check deployment readiness
	if deployment.Status.ReadyReplicas > 0 {
		provider.Status.Runtime.Phase = infravirtrigaudiov1beta1.ProviderRuntimePhaseRunning
		provider.Status.Runtime.Message = "Remote provider runtime is ready"

		k8s.SetCondition(&provider.Status.Conditions, "ProviderRuntimeReady", metav1.ConditionTrue, "DeploymentReady", fmt.Sprintf("Deployment has %d ready replicas", deployment.Status.ReadyReplicas), provider.Generation)

		k8s.SetCondition(&provider.Status.Conditions, providerConditionAvailable, metav1.ConditionTrue, "RemoteAvailable", "Remote provider is available", provider.Generation)
	} else {
		provider.Status.Runtime.Phase = infravirtrigaudiov1beta1.ProviderRuntimePhasePending
		provider.Status.Runtime.Message = "Waiting for deployment to be ready"

		k8s.SetCondition(&provider.Status.Conditions, "ProviderRuntimeReady", metav1.ConditionFalse, providerReasonDeploymentNotReady, "Deployment pods are not ready yet", provider.Generation)

		// No ready pod serves the provider: it is not available, whatever it
		// was before (status.healthy follows).
		k8s.SetCondition(&provider.Status.Conditions, providerConditionAvailable, metav1.ConditionFalse, providerReasonDeploymentNotReady, "No ready provider pod", provider.Generation)

		// Requeue to check readiness again
		return ctrl.Result{RequeueAfter: 30 * time.Second}, deployment, nil
	}

	return ctrl.Result{}, deployment, nil
}

// providerTLSEnabled returns true iff the operator has explicitly
// declared TLS-enabled on the Provider CR. A nil tls block is NOT the
// same as `enabled=false` — see evaluateTLSPosture for the loud-failure
// semantics. Callers downstream of evaluateTLSPosture (e.g.
// buildProviderContainer, buildPodVolumes) can rely on this helper
// returning the correct boolean for both branches because the loud-
// failure case short-circuits before reaching them.
func providerTLSEnabled(provider *infravirtrigaudiov1beta1.Provider) bool {
	if provider.Spec.Runtime == nil || provider.Spec.Runtime.Service == nil || provider.Spec.Runtime.Service.TLS == nil {
		return false
	}
	return provider.Spec.Runtime.Service.TLS.Enabled
}

// evaluateTLSPosture sets the TLSConfigured Condition on the Provider
// and returns true iff the reconciler may proceed to deploy the provider
// runtime. It implements the ADR-0003 / umbrella #156 contract:
//
//   - tls block nil           → Condition=False, Reason=TLSBlockMissing.
//     Operator-action required. Returns false (stop reconcile).
//   - tls.enabled=false       → Condition=False, Reason=ExplicitlyDisabled.
//     Visible to compliance auditors. Returns true (proceed plaintext).
//   - tls.enabled=true, no
//     secretRef               → Condition=False, Reason=SecretRefMissing.
//     Returns false (stop reconcile).
//   - tls.enabled=true with
//     secretRef               → Condition=True, Reason=Enabled.
//     Returns true (proceed with TLS).
func (r *ProviderReconciler) evaluateTLSPosture(ctx context.Context, provider *infravirtrigaudiov1beta1.Provider) bool {
	logger := log.FromContext(ctx)

	tlsSpec := (*infravirtrigaudiov1beta1.ProviderTLSSpec)(nil)
	if provider.Spec.Runtime != nil && provider.Spec.Runtime.Service != nil {
		tlsSpec = provider.Spec.Runtime.Service.TLS
	}

	switch {
	case tlsSpec == nil:
		// Loud failure. The Condition message tells the operator
		// exactly what to do; we never silently fall back to plaintext.
		k8s.SetCondition(&provider.Status.Conditions,
			providerConditionTLSConfigured, metav1.ConditionFalse,
			providerReasonTLSBlockMissing, tlsBlockMissingMessage, provider.Generation)
		logger.Info("Provider has no TLS block on spec.runtime.service.tls; refusing to deploy until operator decides",
			"provider", provider.Name, "namespace", provider.Namespace)
		return false

	case !tlsSpec.Enabled:
		// Explicit plaintext opt-out. WARNING-level log so the
		// operator running with --log-level=info still sees it.
		k8s.SetCondition(&provider.Status.Conditions,
			providerConditionTLSConfigured, metav1.ConditionFalse,
			providerReasonTLSDisabled,
			"TLS is explicitly disabled (tls.enabled=false); manager↔provider gRPC traffic will be plaintext. Compensating controls (NetworkPolicy + encrypted CNI) are the operator's responsibility.", provider.Generation)
		logger.Info("WARNING: Provider TLS explicitly disabled; gRPC traffic will be plaintext",
			"provider", provider.Name, "namespace", provider.Namespace)
		return true

	case tlsSpec.SecretRef == nil || tlsSpec.SecretRef.Name == "":
		k8s.SetCondition(&provider.Status.Conditions,
			providerConditionTLSConfigured, metav1.ConditionFalse,
			providerReasonTLSSecretRefEmpty,
			"spec.runtime.service.tls.enabled=true but secretRef is missing. Set secretRef.name to a Secret containing tls.crt / tls.key / ca.crt.", provider.Generation)
		return false

	default:
		k8s.SetCondition(&provider.Status.Conditions,
			providerConditionTLSConfigured, metav1.ConditionTrue,
			providerReasonTLSEnabled,
			fmt.Sprintf("TLS enabled; using Secret %q", tlsSpec.SecretRef.Name), provider.Generation)
		return true
	}
}

// validateRemoteRuntimeSpec validates the remote runtime configuration
func (r *ProviderReconciler) validateRemoteRuntimeSpec(provider *infravirtrigaudiov1beta1.Provider) error {
	if provider.Spec.Runtime == nil {
		return fmt.Errorf("runtime configuration is required for remote mode")
	}

	if provider.Spec.Runtime.Image == "" {
		return fmt.Errorf("image is required for remote runtime")
	}

	return nil
}

// getDeploymentName generates a unique deployment name for the provider
func (r *ProviderReconciler) getDeploymentName(provider *infravirtrigaudiov1beta1.Provider) string {
	return fmt.Sprintf("virtrigaud-provider-%s-%s", provider.Namespace, provider.Name)
}

// getServiceName generates a unique service name for the provider
func (r *ProviderReconciler) getServiceName(provider *infravirtrigaudiov1beta1.Provider) string {
	return fmt.Sprintf("virtrigaud-provider-%s-%s", provider.Namespace, provider.Name)
}

// getServiceAccountName generates the name of the dedicated, least-privilege
// ServiceAccount that backs a provider's pods. It intentionally matches the
// Deployment/Service naming scheme (a per-provider identity keyed on
// namespace+name) — the three are distinct Kubernetes kinds, so sharing the
// name is safe and keeps the child resources easy to correlate.
//
// This ServiceAccount has NO RoleBinding or ClusterRoleBinding: provider pods
// are gRPC servers that never touch the Kubernetes API at runtime (credentials
// and TLS material reach them as kubelet-mounted Secret volumes + env, not via
// API reads). Giving them their own token-less identity stops a compromised
// provider — the component most exposed to hypervisor-controlled input — from
// borrowing the manager's cluster-wide `secrets: get;list;watch` grant.
func (r *ProviderReconciler) getServiceAccountName(provider *infravirtrigaudiov1beta1.Provider) string {
	return fmt.Sprintf("virtrigaud-provider-%s-%s", provider.Namespace, provider.Name)
}

// reconcileService creates or updates the service for remote provider
func (r *ProviderReconciler) reconcileService(ctx context.Context, provider *infravirtrigaudiov1beta1.Provider, serviceName string) (*corev1.Service, error) {
	port := int32(9443)
	if provider.Spec.Runtime.Service != nil && provider.Spec.Runtime.Service.Port != 0 {
		port = provider.Spec.Runtime.Service.Port
	}

	desired := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      serviceName,
			Namespace: provider.Namespace,
			Labels: map[string]string{
				"app.kubernetes.io/name":       "virtrigaud-provider",
				"app.kubernetes.io/instance":   provider.Name,
				"app.kubernetes.io/component":  "provider",
				"app.kubernetes.io/managed-by": "virtrigaud",
				"virtrigaud.io/provider-type":  string(provider.Spec.Type),
			},
		},
		Spec: corev1.ServiceSpec{
			Type: corev1.ServiceTypeClusterIP,
			Selector: map[string]string{
				"app.kubernetes.io/name":     "virtrigaud-provider",
				"app.kubernetes.io/instance": provider.Name,
			},
			Ports: []corev1.ServicePort{
				{
					Name:       "grpc",
					Port:       port,
					TargetPort: intstr.FromInt32(port),
					Protocol:   corev1.ProtocolTCP,
				},
				{
					Name:       "metrics",
					Port:       8080,
					TargetPort: intstr.FromInt32(8080),
					Protocol:   corev1.ProtocolTCP,
				},
			},
		},
	}

	// Set owner reference
	if err := controllerutil.SetControllerReference(provider, desired, r.Scheme); err != nil {
		return nil, fmt.Errorf("failed to set controller reference: %w", err)
	}

	// Check if service exists
	existing := &corev1.Service{}
	err := r.Get(ctx, types.NamespacedName{Name: serviceName, Namespace: provider.Namespace}, existing)

	if apierrors.IsNotFound(err) {
		// Create new service
		if err := r.Create(ctx, desired); err != nil {
			return nil, fmt.Errorf("failed to create service: %w", err)
		}
		return desired, nil
	} else if err != nil {
		return nil, fmt.Errorf("failed to get service: %w", err)
	}

	// Update existing service if needed
	existing.Spec.Ports = desired.Spec.Ports
	existing.Labels = desired.Labels
	if err := r.Update(ctx, existing); err != nil {
		return nil, fmt.Errorf("failed to update service: %w", err)
	}

	return existing, nil
}

// reconcileServiceAccount creates or updates the dedicated, least-privilege
// ServiceAccount that the provider's pods run under. The ServiceAccount is
// owner-referenced to the Provider CR (so it is garbage-collected with it) and
// carries NO RoleBinding/ClusterRoleBinding — provider pods need zero
// Kubernetes API access. AutomountServiceAccountToken is pinned to false on the
// ServiceAccount as a second line of defence in addition to the pod-spec-level
// flag set in reconcileDeployment: even a pod template that forgot the flag
// would still not receive a projected token.
func (r *ProviderReconciler) reconcileServiceAccount(ctx context.Context, provider *infravirtrigaudiov1beta1.Provider, serviceAccountName string) (*corev1.ServiceAccount, error) {
	desired := &corev1.ServiceAccount{
		ObjectMeta: metav1.ObjectMeta{
			Name:      serviceAccountName,
			Namespace: provider.Namespace,
			Labels: map[string]string{
				"app.kubernetes.io/name":       "virtrigaud-provider",
				"app.kubernetes.io/instance":   provider.Name,
				"app.kubernetes.io/component":  "provider",
				"app.kubernetes.io/managed-by": "virtrigaud",
				"virtrigaud.io/provider-type":  string(provider.Spec.Type),
			},
		},
		// Belt-and-braces with the pod-spec flag: never project a token.
		AutomountServiceAccountToken: util.BoolPtr(false),
	}

	// Set owner reference so the ServiceAccount is garbage-collected when the
	// Provider is deleted (matches Service/Deployment child-resource handling).
	if err := controllerutil.SetControllerReference(provider, desired, r.Scheme); err != nil {
		return nil, fmt.Errorf("failed to set controller reference on service account: %w", err)
	}

	// Check if the ServiceAccount already exists.
	existing := &corev1.ServiceAccount{}
	err := r.Get(ctx, types.NamespacedName{Name: serviceAccountName, Namespace: provider.Namespace}, existing)

	if apierrors.IsNotFound(err) {
		if err := r.Create(ctx, desired); err != nil {
			return nil, fmt.Errorf("failed to create service account: %w", err)
		}
		return desired, nil
	} else if err != nil {
		return nil, fmt.Errorf("failed to get service account: %w", err)
	}

	// Reconcile drift on the fields we own (labels + automount posture),
	// preserving any token/imagePullSecrets Kubernetes attaches out-of-band.
	existing.Labels = desired.Labels
	existing.AutomountServiceAccountToken = desired.AutomountServiceAccountToken
	if err := r.Update(ctx, existing); err != nil {
		return nil, fmt.Errorf("failed to update service account: %w", err)
	}

	return existing, nil
}

// providerRunsSingleReplica reports whether the Provider's runtime must run
// exactly one replica, replaced with the Recreate strategy, whatever
// spec.runtime.replicas says:
//   - a clustered Provider (ADR-0007 Addendum A, slice 4): its owner transfers
//     (TransferOwner) and per-host guards are serialized inside one process;
//   - a vSphere Provider: it serializes migration landing work (the import
//     folder of a migrated disk) with a per-process lock, so two processes
//     could race on the same landing folder.
//
// Recreate means the provider is briefly unavailable during every rollout.
func providerRunsSingleReplica(provider *infravirtrigaudiov1beta1.Provider) bool {
	return isClusterTopology(provider) || provider.Spec.Type == infravirtrigaudiov1beta1.ProviderTypeVSphere
}

// reconcileDeployment creates or updates the deployment for remote provider
func (r *ProviderReconciler) reconcileDeployment(ctx context.Context, provider *infravirtrigaudiov1beta1.Provider, deploymentName string) (*appsv1.Deployment, error) {
	// Default values
	replicas := int32(1)
	if provider.Spec.Runtime.Replicas != nil {
		replicas = *provider.Spec.Runtime.Replicas
	}
	// Some providers run exactly one replica, replaced with the Recreate
	// strategy (providerRunsSingleReplica): they serialize work with a
	// per-process lock, so two replicas — or an old and a new pod overlapping
	// in a rolling update — could both pass a check before either writes.
	var strategy appsv1.DeploymentStrategy
	if providerRunsSingleReplica(provider) {
		if replicas > 1 {
			log.FromContext(ctx).Info("This Provider runs one replica; ignoring spec.runtime.replicas",
				"provider", provider.Name, "type", provider.Spec.Type, "replicas", replicas)
			replicas = 1
		}
		strategy = appsv1.DeploymentStrategy{Type: appsv1.RecreateDeploymentStrategyType}
	}

	// The migration PVCs live VMMigrations reference (the pvc backend). A read
	// error leaves the Deployment as it is: rendering it without them would
	// unmount the storage of migrations in flight.
	//
	// The clustered Provider for per-host agents mounts none: it serves no
	// disk export or import (internal/providers/cloudhypervisor: GetCapabilities
	// advertises none and ExportDisk/ImportDisk answer Unimplemented), so a
	// migration PVC would only be re-grouped by its pod's fsGroup.
	var migrationMounts []migrationStorageMount
	if !agentProviderHoldsIdentityKey(provider) {
		var err error
		if migrationMounts, err = r.discoverMigrationStorage(ctx, provider); err != nil {
			return nil, fmt.Errorf("discover migration storage: %w", err)
		}
	}

	// Build container spec
	container, err := r.buildProviderContainer(provider, migrationMounts)
	if err != nil {
		return nil, fmt.Errorf("failed to build container spec: %w", err)
	}
	volumes := r.buildPodVolumes(ctx, provider, migrationMounts)
	addTmpSizeLimitEnv(provider, container, volumes)

	// Build deployment spec
	desired := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      deploymentName,
			Namespace: provider.Namespace,
			Labels: map[string]string{
				"app.kubernetes.io/name":       "virtrigaud-provider",
				"app.kubernetes.io/instance":   provider.Name,
				"app.kubernetes.io/component":  "provider",
				"app.kubernetes.io/managed-by": "virtrigaud",
				"virtrigaud.io/provider-type":  string(provider.Spec.Type),
			},
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,
			Strategy: strategy,
			Selector: &metav1.LabelSelector{
				MatchLabels: map[string]string{
					"app.kubernetes.io/name":     "virtrigaud-provider",
					"app.kubernetes.io/instance": provider.Name,
				},
			},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						"app.kubernetes.io/name":       "virtrigaud-provider",
						"app.kubernetes.io/instance":   provider.Name,
						"app.kubernetes.io/component":  "provider",
						"app.kubernetes.io/managed-by": "virtrigaud",
						"virtrigaud.io/provider-type":  string(provider.Spec.Type),
					},
				},
				Spec: corev1.PodSpec{
					// Run under the dedicated, least-privilege ServiceAccount
					// (reconcileServiceAccount) — never the manager's SA nor the
					// namespace default. AutomountServiceAccountToken=false means
					// no Kubernetes API token is projected into the pod at all:
					// provider pods are gRPC servers that never call the API
					// (credentials/TLS arrive as kubelet-mounted Secret volumes).
					// The one exception is the clustered Provider for
					// per-host agents in a development build, which watches
					// its own inventory Secret (providerReadsInventorySecret).
					ServiceAccountName:            r.getServiceAccountName(provider),
					AutomountServiceAccountToken:  util.BoolPtr(r.providerReadsInventorySecret(provider)),
					Containers:                    []corev1.Container{*container},
					Volumes:                       volumes,
					NodeSelector:                  provider.Spec.Runtime.NodeSelector,
					Tolerations:                   provider.Spec.Runtime.Tolerations,
					Affinity:                      provider.Spec.Runtime.Affinity,
					RestartPolicy:                 corev1.RestartPolicyAlways,
					TerminationGracePeriodSeconds: util.Int64Ptr(30), // Allow time for graceful shutdown
					SecurityContext:               agentProviderPodSecurityContext(provider),
				},
			},
		},
	}

	// Set owner reference
	if err := controllerutil.SetControllerReference(provider, desired, r.Scheme); err != nil {
		return nil, fmt.Errorf("failed to set controller reference: %w", err)
	}

	// Check if deployment exists
	existing := &appsv1.Deployment{}
	err = r.Get(ctx, types.NamespacedName{Name: deploymentName, Namespace: provider.Namespace}, existing)

	if apierrors.IsNotFound(err) {
		// Create new deployment
		if err := r.Create(ctx, desired); err != nil {
			return nil, fmt.Errorf("failed to create deployment: %w", err)
		}
		return desired, nil
	} else if err != nil {
		return nil, fmt.Errorf("failed to get deployment: %w", err)
	}

	// Update existing deployment with retry on conflict
	err = retry.RetryOnConflict(retry.DefaultRetry, func() error {
		// Get the latest version
		if err := r.Get(ctx, types.NamespacedName{Name: deploymentName, Namespace: provider.Namespace}, existing); err != nil {
			return err
		}

		// Update fields
		existing.Spec.Replicas = &replicas
		existing.Spec.Template = desired.Spec.Template
		existing.Labels = desired.Labels
		if providerRunsSingleReplica(provider) {
			existing.Spec.Strategy = desired.Spec.Strategy // Recreate (no rollingUpdate parameters)
		}

		// Try to update
		return r.Update(ctx, existing)
	})

	if err != nil {
		return nil, fmt.Errorf("failed to update deployment: %w", err)
	}

	return existing, nil
}

// buildProviderContainer builds the container spec for the provider
func (r *ProviderReconciler) buildProviderContainer(provider *infravirtrigaudiov1beta1.Provider, migrationMounts []migrationStorageMount) (*corev1.Container, error) {
	// Use the image as-is since Runtime.Version field was removed
	image := provider.Spec.Runtime.Image

	// Default resource requirements
	resources := corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("100m"),
			corev1.ResourceMemory: resource.MustParse("128Mi"),
		},
		Limits: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("1"),
			corev1.ResourceMemory: resource.MustParse("512Mi"),
		},
	}

	if provider.Spec.Runtime.Resources != nil {
		resources = *provider.Spec.Runtime.Resources
	}

	// Build environment variables
	env := []corev1.EnvVar{
		{
			Name:  "PROVIDER_TYPE",
			Value: string(provider.Spec.Type),
		},
		{
			Name:  "PROVIDER_ENDPOINT",
			Value: provider.Spec.Endpoint,
		},
		{
			Name: "PROVIDER_NAMESPACE",
			ValueFrom: &corev1.EnvVarSource{
				FieldRef: &corev1.ObjectFieldSelector{
					FieldPath: "metadata.namespace",
				},
			},
		},
		{
			Name: "PROVIDER_NAME",
			ValueFrom: &corev1.EnvVarSource{
				FieldRef: &corev1.ObjectFieldSelector{
					FieldPath: "metadata.labels['app.kubernetes.io/instance']",
				},
			},
		},
	}

	// Add TLS environment variable.
	//
	// Wired in v0.3.7 PR-1 (ADR-0003 / umbrella #156). Previously
	// hardcoded to false; now reads from the existing
	// `spec.runtime.service.tls.enabled` CRD field. The reconcile
	// caller (reconcileRemoteRuntime → evaluateTLSPosture) gates this
	// path so we only reach here when the operator has made an
	// explicit decision (either tls.enabled=true with a Secret, or
	// tls.enabled=false). Provider-side consumption of
	// TLS_CERT_PATH/TLS_KEY_PATH/TLS_CA_PATH is PR-2's scope.
	tlsEnabled := providerTLSEnabled(provider)
	env = append(env, corev1.EnvVar{
		Name:  "TLS_ENABLED",
		Value: fmt.Sprintf("%t", tlsEnabled),
	})

	// Plaintext opt-out glue (v0.3.7 PR-3, ADR-0003 / umbrella #156).
	//
	// When tls.enabled=false the controller does NOT mount the TLS Secret,
	// so the provider pod finds no cert files at /etc/virtrigaud/tls. The
	// SDK's ResolveTLSAndAuth treats "no files + no opt-out" as a hard
	// error and the provider refuses to start. We must therefore set the
	// explicit opt-out env-var so ResolveTLSAndAuth takes its
	// plaintext-opt-out branch (audit-flagged WARN) instead of
	// crash-looping. We only reach this code after evaluateTLSPosture has
	// confirmed an explicit tls.enabled=false (the nil-TLS loud-failure
	// case short-circuits earlier), so setting the opt-out here can never
	// silently downgrade an undecided Provider.
	if !tlsEnabled {
		env = append(env, corev1.EnvVar{
			Name:  envProviderInsecure,
			Value: "true",
		})
	}

	// Add TLS insecure skip verify configuration
	env = append(env, corev1.EnvVar{
		Name:  "TLS_INSECURE_SKIP_VERIFY",
		Value: fmt.Sprintf("%t", provider.Spec.InsecureSkipVerify),
	})

	// Add log level from spec.runtime.logLevel if specified
	if provider.Spec.Runtime.LogLevel != "" {
		env = append(env, corev1.EnvVar{
			Name:  "LOG_LEVEL",
			Value: provider.Spec.Runtime.LogLevel,
		})
	}

	// Add log format from spec.runtime.logFormat if specified
	if provider.Spec.Runtime.LogFormat != "" {
		env = append(env, corev1.EnvVar{
			Name:  "LOG_FORMAT",
			Value: provider.Spec.Runtime.LogFormat,
		})
	}

	// Add provider defaults as environment variables (for vSphere provider)
	if provider.Spec.Defaults != nil {
		if provider.Spec.Defaults.Datastore != "" {
			env = append(env, corev1.EnvVar{
				Name:  "PROVIDER_DEFAULT_DATASTORE",
				Value: provider.Spec.Defaults.Datastore,
			})
		}

		if provider.Spec.Defaults.StoragePod != "" {
			env = append(env, corev1.EnvVar{
				Name:  "PROVIDER_DEFAULT_STORAGE_POD",
				Value: provider.Spec.Defaults.StoragePod,
			})
		}

		if provider.Spec.Defaults.Cluster != "" {
			env = append(env, corev1.EnvVar{
				Name:  "PROVIDER_DEFAULT_CLUSTER",
				Value: provider.Spec.Defaults.Cluster,
			})
		}

		if provider.Spec.Defaults.Folder != "" {
			env = append(env, corev1.EnvVar{
				Name:  "PROVIDER_DEFAULT_FOLDER",
				Value: provider.Spec.Defaults.Folder,
			})
		}
	}

	// Add custom environment variables
	if provider.Spec.Runtime.Env != nil {
		env = append(env, provider.Spec.Runtime.Env...)
	}

	// Build volume mounts
	var volumeMounts []corev1.VolumeMount

	// Mount credentials secret
	volumeMounts = append(volumeMounts, corev1.VolumeMount{
		Name:      "provider-credentials",
		MountPath: providerCredentialsMountPath,
		ReadOnly:  true,
	})

	// Mount the clustered host-inventory Secret (ADR-0007 D3) read-only for a
	// topology=cluster provider, mirroring the credentials mount above. The
	// provider does NOT read it yet — provider-side file-watch/hot-reload lands
	// in a later PR; mounting an as-yet-unread volume is harmless. For
	// topology=single nothing is mounted and the pod spec is unchanged (D9).
	// A Provider that reads the Secret through the API gets no copy of it
	// on disk.
	if isClusterTopology(provider) && !r.providerReadsInventorySecret(provider) {
		volumeMounts = append(volumeMounts, corev1.VolumeMount{
			Name:      hostInventoryVolumeName,
			MountPath: hostsecret.MountPath,
			ReadOnly:  true,
		})
	}

	// Mount TLS certificates if enabled. Mount name matches the
	// Volume produced in buildPodVolumes; mount path is the canonical
	// location consumed by the PR-2 provider-side wiring.
	if tlsEnabled {
		volumeMounts = append(volumeMounts, corev1.VolumeMount{
			Name:      providerTLSVolumeName,
			MountPath: providerTLSMountPath,
			ReadOnly:  true,
		})
	}

	// Mount the migration PVCs live VMMigrations reference
	// (discoverMigrationStorage): read-only where this Provider only imports.
	volumeMounts = append(volumeMounts, migrationStorageVolumeMounts(migrationMounts)...)

	// Mount temporary directory (needed for read-only root filesystem)
	volumeMounts = append(volumeMounts, corev1.VolumeMount{
		Name:      "tmp",
		MountPath: "/tmp",
	})

	// Back the libvirt provider's SSH private-key directory with a memory-backed
	// (tmpfs) volume so the key it materialises from the credentials Secret is
	// never written to the node's disk-backed /tmp emptyDir. Nested under /tmp so
	// the main /tmp stays disk-backed for multi-GB migration disk staging (a
	// memory-backed /tmp would OOM disk conversion). Scoped to libvirt — only that
	// provider writes an SSH key here.
	if provider.Spec.Type == infravirtrigaudiov1beta1.ProviderTypeLibvirt {
		volumeMounts = append(volumeMounts, corev1.VolumeMount{
			Name:      sshKeyVolumeName,
			MountPath: sshKeyMountPath,
		})
	}

	// Default security context
	securityContext := &corev1.SecurityContext{
		RunAsNonRoot:             util.BoolPtr(true),
		RunAsUser:                util.Int64Ptr(65532),
		ReadOnlyRootFilesystem:   util.BoolPtr(true),
		AllowPrivilegeEscalation: util.BoolPtr(false),
		Capabilities: &corev1.Capabilities{
			Drop: []corev1.Capability{"ALL"},
		},
	}

	if provider.Spec.Runtime.SecurityContext != nil {
		securityContext = provider.Spec.Runtime.SecurityContext
	}

	// Determine gRPC port
	grpcPort := int32(9443)
	if provider.Spec.Runtime.Service != nil && provider.Spec.Runtime.Service.Port != 0 {
		grpcPort = provider.Spec.Runtime.Service.Port
	}

	// Determine image pull policy
	imagePullPolicy := corev1.PullIfNotPresent
	if provider.Spec.Runtime.ImagePullPolicy != "" {
		imagePullPolicy = provider.Spec.Runtime.ImagePullPolicy
	}

	container := &corev1.Container{
		Name:            "provider",
		Image:           image,
		ImagePullPolicy: imagePullPolicy,
		Args: []string{
			fmt.Sprintf("--port=%d", grpcPort),
			"--health-port=8080",
		},
		Env:             env,
		Resources:       resources,
		VolumeMounts:    volumeMounts,
		SecurityContext: securityContext,
		Ports: []corev1.ContainerPort{
			{
				Name:          "grpc",
				ContainerPort: grpcPort,
				Protocol:      corev1.ProtocolTCP,
			},
			{
				Name:          "metrics",
				ContainerPort: 8080,
				Protocol:      corev1.ProtocolTCP,
			},
		},
		LivenessProbe: &corev1.Probe{
			ProbeHandler: corev1.ProbeHandler{
				HTTPGet: &corev1.HTTPGetAction{
					Path: "/healthz",
					Port: intstr.FromInt32(8080),
				},
			},
			InitialDelaySeconds: 15,
			PeriodSeconds:       20,
		},
		ReadinessProbe: &corev1.Probe{
			ProbeHandler: corev1.ProbeHandler{
				HTTPGet: &corev1.HTTPGetAction{
					Path: "/healthz",
					Port: intstr.FromInt32(8080),
				},
			},
			InitialDelaySeconds: 5,
			PeriodSeconds:       10,
		},
		Lifecycle: &corev1.Lifecycle{
			PreStop: &corev1.LifecycleHandler{
				Exec: &corev1.ExecAction{
					// Sleep to allow in-flight gRPC requests to complete
					// The gRPC server should handle graceful shutdown internally
					Command: []string{"/bin/sh", "-c", "sleep 15"},
				},
			},
		},
	}

	container.Args = append(container.Args, r.agentProviderArgs(provider)...)

	// Add volumes to pod spec (we'll need to modify the caller to handle this)
	return container, nil
}

// The credentials volume of the clustered Provider for per-host agents
// holds its identity key: mode 0440 and the pod's fsGroup, so that the
// provider process reads it (as the fsGroup is one of its groups, whatever
// user a custom security context runs it as) and no other user does.
const (
	agentCredentialsMode int32 = 0o440
	agentProviderFSGroup int64 = 65532
)

// agentProviderHoldsIdentityKey reports whether the Provider's credentials
// Secret holds its Provider identity key (development builds, the
// clustered Provider for per-host agents).
func agentProviderHoldsIdentityKey(provider *infravirtrigaudiov1beta1.Provider) bool {
	return devgate.Compiled && providerRunsHostAgents(provider)
}

// agentProviderPodSecurityContext is the pod security context of a Provider
// whose credentials volume holds its identity key (the fsGroup that may read
// it); nil for every other Provider. The fsGroup is pod-wide in Kubernetes:
// Secret volume files are owned by root unless a pod fsGroup is set, so it
// is the only way to make a 0440 key readable by the provider user and by no
// other (a per-item mode alone would have to grant "other" read). Its
// change policy keeps the other volumes from being re-owned recursively.
func agentProviderPodSecurityContext(provider *infravirtrigaudiov1beta1.Provider) *corev1.PodSecurityContext {
	if !agentProviderHoldsIdentityKey(provider) {
		return nil
	}
	// OnRootMismatch: the kubelet re-owns a volume only when its root does
	// not already carry the fsGroup, never recursively on every mount, so a
	// migration PVC this pod mounts is not walked and chowned at each start.
	onRoot := corev1.FSGroupChangeOnRootMismatch
	return &corev1.PodSecurityContext{FSGroup: util.Int64Ptr(agentProviderFSGroup), FSGroupChangePolicy: &onRoot}
}

// agentProviderArgs returns the extra arguments of the clustered Provider
// for per-host agents, in a development build only:
//
//   - always --agent-client-cert and --agent-client-key, which the Provider
//     requires: its Provider identity certificate and key, read from the
//     tls.crt and tls.key keys of its credentials Secret
//     (spec.credentialSecretRef, mounted at providerCredentialsMountPath);
//   - when it follows its host inventory Secret through the API
//     (providerReadsInventorySecret), --hosts-secret, so that a revoked host
//     is refused within seconds, and --provider-uid, so that agents enrolled
//     with another Provider are refused.
//
// Nil for every other Provider.
func (r *ProviderReconciler) agentProviderArgs(provider *infravirtrigaudiov1beta1.Provider) []string {
	if !agentProviderHoldsIdentityKey(provider) {
		return nil
	}
	args := []string{
		"--agent-client-cert=" + providerCredentialsMountPath + "/" + agentClientCertKey,
		"--agent-client-key=" + providerCredentialsMountPath + "/" + agentClientKeyKey,
	}
	if !r.providerReadsInventorySecret(provider) {
		return args
	}
	args = append(args,
		"--hosts-secret="+hostInventorySecretName(provider),
		"--provider-uid="+string(provider.UID),
	)
	if r.FencingLeaseNamespace != "" && fencing.AppliesTo(provider.Spec.Type) {
		args = append(args, "--fencing-lease-namespace="+r.FencingLeaseNamespace)
	}
	return args
}

// providerReadsInventorySecret reports whether the Provider's pod reads its
// host inventory Secret through the API, and so gets a ServiceAccount token
// and no inventory volume: only a clustered Provider for per-host agents, in
// a development build, and only when it is listed in the manager's
// --dev-agent-provider-inventory-watch (AgentProviderInventoryWatch), which
// states that the chart grants that Provider's ServiceAccount get and watch
// on its Secret (experimental.agentProviderInventoryWatch.providers). An
// unlisted Provider keeps the mounted file: without the grant its first read
// would be refused (403) and it would stop.
func (r *ProviderReconciler) providerReadsInventorySecret(provider *infravirtrigaudiov1beta1.Provider) bool {
	if !devgate.Compiled || !providerRunsHostAgents(provider) {
		return false
	}
	_, listed := r.AgentProviderInventoryWatch[types.NamespacedName{Namespace: provider.Namespace, Name: provider.Name}]
	return listed
}

// DevAgentProviderInventoryWatchFlagName is the manager flag that lists the
// clustered per-host agent Providers (namespace/name, comma-separated) whose
// Deployments follow their inventory Secret through the API (development
// builds only).
const DevAgentProviderInventoryWatchFlagName = "dev-agent-provider-inventory-watch"

// errAgentProviderInventoryWatchRelease refuses the flag in a release build.
var errAgentProviderInventoryWatchRelease = stderrors.New("--" + DevAgentProviderInventoryWatchFlagName +
	" is honoured only by a manager built with the " + devgate.BuildTag + " build tag")

// ParseAgentProviderInventoryWatch parses --dev-agent-provider-inventory-watch:
// comma-separated namespace/name entries, each a valid namespace and
// Provider name. Empty is none. A release build refuses any entry, so that a
// release manager never starts with a setting it would ignore.
func ParseAgentProviderInventoryWatch(value string) (map[types.NamespacedName]struct{}, error) {
	out := map[types.NamespacedName]struct{}{}
	for _, entry := range strings.Split(value, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		if !devgate.Compiled {
			return nil, errAgentProviderInventoryWatchRelease
		}
		ns, name, ok := strings.Cut(entry, "/")
		if !ok || len(validation.IsDNS1123Label(ns)) != 0 || len(validation.IsDNS1123Subdomain(name)) != 0 {
			return nil, fmt.Errorf("--%s: %q is not namespace/name", DevAgentProviderInventoryWatchFlagName, entry)
		}
		out[types.NamespacedName{Namespace: ns, Name: name}] = struct{}{}
	}
	return out, nil
}

// addTmpSizeLimitEnv gives a vSphere provider container the effective
// sizeLimit of its /tmp emptyDir (migration.EnvTmpSizeLimit): it stages whole
// disks there and bounds its staged copies by it (statfs shows the node, not
// the emptyDir limit). No limit, or another provider type: nothing is added.
func addTmpSizeLimitEnv(provider *infravirtrigaudiov1beta1.Provider, container *corev1.Container, volumes []corev1.Volume) {
	if provider.Spec.Type != infravirtrigaudiov1beta1.ProviderTypeVSphere {
		return
	}
	for _, v := range volumes {
		if v.Name == "tmp" && v.EmptyDir != nil && v.EmptyDir.SizeLimit != nil {
			container.Env = append(container.Env, corev1.EnvVar{Name: storagemigration.EnvTmpSizeLimit, Value: v.EmptyDir.SizeLimit.String()})
			return
		}
	}
}

// buildPodVolumes builds the volumes for the provider pod
func (r *ProviderReconciler) buildPodVolumes(ctx context.Context, provider *infravirtrigaudiov1beta1.Provider, migrationMounts []migrationStorageMount) []corev1.Volume {
	var volumes []corev1.Volume

	// Add credentials volume. For the clustered Provider for per-host agents
	// it holds the Provider identity key: group-readable only, by the pod's
	// fsGroup (agentProviderPodSecurityContext), never world-readable.
	credentials := &corev1.SecretVolumeSource{SecretName: provider.Spec.CredentialSecretRef.Name}
	if agentProviderHoldsIdentityKey(provider) {
		credentials.DefaultMode = util.Int32Ptr(agentCredentialsMode)
	}
	volumes = append(volumes, corev1.Volume{
		Name:         "provider-credentials",
		VolumeSource: corev1.VolumeSource{Secret: credentials},
	})

	// Add the clustered host-inventory volume (ADR-0007 D3) for a
	// topology=cluster provider, backed by the Provider-owned Secret rendered by
	// reconcileHostInventorySecret. For topology=single no volume is added and
	// the pod spec is unchanged (D9).
	if isClusterTopology(provider) && !r.providerReadsInventorySecret(provider) {
		volumes = append(volumes, corev1.Volume{
			Name: hostInventoryVolumeName,
			VolumeSource: corev1.VolumeSource{
				Secret: &corev1.SecretVolumeSource{
					SecretName: r.getHostInventorySecretName(provider),
				},
			},
		})
	}

	// Add TLS volume if enabled.
	//
	// Wired in v0.3.7 PR-1 (ADR-0003 / umbrella #156). Previously
	// dead-code-guarded by `if false`. The Secret reference comes
	// from the existing `spec.runtime.service.tls.secretRef` CRD
	// field; mount path matches providerTLSMountPath
	// (/etc/virtrigaud/tls), which is what the PR-2 provider-side
	// wiring will read TLS_CERT_PATH / TLS_KEY_PATH / TLS_CA_PATH
	// against. evaluateTLSPosture has already guaranteed
	// secretRef.Name is non-empty when we reach this code with
	// tls.enabled=true.
	if providerTLSEnabled(provider) {
		volumes = append(volumes, corev1.Volume{
			Name: providerTLSVolumeName,
			VolumeSource: corev1.VolumeSource{
				Secret: &corev1.SecretVolumeSource{
					SecretName: provider.Spec.Runtime.Service.TLS.SecretRef.Name,
				},
			},
		})
	}

	// The migration PVCs live VMMigrations reference (discoverMigrationStorage).
	volumes = append(volumes, migrationStorageVolumes(migrationMounts)...)

	// Add temporary directory volume (needed for read-only root filesystem),
	// bounded so a provider cannot fill the node's ephemeral storage. A pod
	// that writes past the limit is evicted by the kubelet.
	volumes = append(volumes, corev1.Volume{
		Name: "tmp",
		VolumeSource: corev1.VolumeSource{
			EmptyDir: &corev1.EmptyDirVolumeSource{SizeLimit: r.providerTmpSizeLimit(ctx, provider)},
		},
	})

	// Memory-backed companion for the libvirt SSH key mount: keeps the private key
	// in RAM (tmpfs), never on node disk. Small sizeLimit — only key material lives
	// here. Scoped to libvirt providers (see the matching volume mount).
	if provider.Spec.Type == infravirtrigaudiov1beta1.ProviderTypeLibvirt {
		sshKeySizeLimit := resource.MustParse("4Mi")
		volumes = append(volumes, corev1.Volume{
			Name: sshKeyVolumeName,
			VolumeSource: corev1.VolumeSource{
				EmptyDir: &corev1.EmptyDirVolumeSource{
					Medium:    corev1.StorageMediumMemory,
					SizeLimit: &sshKeySizeLimit,
				},
			},
		})
	}

	return volumes
}

const (
	// sshKeyVolumeName and sshKeyMountPath back the libvirt provider's on-disk SSH
	// private key with a memory-backed (tmpfs) emptyDir, so the key materialised
	// from the credentials Secret never lands at rest on the node's disk-backed
	// /tmp. sshKeyMountPath MUST match sshPrivateKeyDir in the libvirt provider
	// (internal/providers/libvirt/virsh.go).
	sshKeyVolumeName = "libvirt-ssh-key"
	sshKeyMountPath  = "/tmp/virtrigaud-libvirt"
)

// countConnectedVMs counts the VirtualMachines whose spec.providerRef names
// this Provider (bound or not; an empty namespace is the VM's own), through
// the specProviderIndex instead of listing — and deep-copying — every
// VirtualMachine in the cluster.
func (r *ProviderReconciler) countConnectedVMs(ctx context.Context, provider *infravirtrigaudiov1beta1.Provider) (int32, error) {
	return countSpecProviderVMs(ctx, r.Client, client.ObjectKeyFromObject(provider))
}

// cleanupRemoteRuntime cleans up deployment and service for remote providers
func (r *ProviderReconciler) cleanupRemoteRuntime(ctx context.Context, provider *infravirtrigaudiov1beta1.Provider) error {
	deploymentName := r.getDeploymentName(provider)
	serviceName := r.getServiceName(provider)
	serviceAccountName := r.getServiceAccountName(provider)

	// Delete deployment
	deployment := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      deploymentName,
			Namespace: provider.Namespace,
		},
	}
	if err := r.Delete(ctx, deployment); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("failed to delete deployment: %w", err)
	}

	// Delete service
	service := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      serviceName,
			Namespace: provider.Namespace,
		},
	}
	if err := r.Delete(ctx, service); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("failed to delete service: %w", err)
	}

	// Delete the dedicated ServiceAccount. Owner-reference GC is the backstop,
	// but delete it explicitly to match the Deployment/Service cleanup above and
	// reclaim the provider identity promptly on Provider deletion.
	serviceAccount := &corev1.ServiceAccount{
		ObjectMeta: metav1.ObjectMeta{
			Name:      serviceAccountName,
			Namespace: provider.Namespace,
		},
	}
	if err := r.Delete(ctx, serviceAccount); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("failed to delete service account: %w", err)
	}

	return nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *ProviderReconciler) SetupWithManager(mgr ctrl.Manager) error {
	// The in-use finalizer (ADR-0010) finds what still uses a Provider being
	// deleted through these indexes, never by listing every object.
	if err := indexPlacementProvider(mgr); err != nil {
		return err
	}
	if err := indexProviderInUse(mgr); err != nil {
		return err
	}
	if err := indexSpecProvider(mgr); err != nil {
		return err
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&infravirtrigaudiov1beta1.Provider{}).
		Owns(&appsv1.Deployment{}).
		Owns(&corev1.Service{}).
		Owns(&corev1.ServiceAccount{}).
		// Re-reconcile a migration's source and target Providers when its
		// migration PVC appears, binds or starts deleting, and when the
		// migration records its PVC, finishes or is deleted, so provider
		// Deployments mount/unmount it promptly instead of waiting for the next
		// resync (issue #184). Only PVCs a live VMMigration references are
		// mounted (discoverMigrationStorage).
		Watches(
			&corev1.PersistentVolumeClaim{},
			handler.EnqueueRequestsFromMapFunc(r.providersForMigrationPVC),
			builder.WithPredicates(migrationPVCChanged()),
		).
		Watches(
			&infravirtrigaudiov1beta1.VMMigration{},
			handler.EnqueueRequestsFromMapFunc(r.providersForMigration),
			builder.WithPredicates(migrationStorageChanged()),
		).
		// Re-render a clustered Provider's host-inventory Secret when one of its
		// Host or HostPool CRs changes (ADR-0007 D3), mapping each back to its
		// owning Provider via spec.providerRef. Single-topology Providers own no
		// Hosts/HostPools, so these watches never enqueue work for them.
		// Host status writes (the inventory heartbeat) change nothing the
		// render reads, so only spec, identity and deletion changes enqueue
		// (hostInventoryChanged).
		Watches(
			&infravirtrigaudiov1beta1.Host{},
			handler.EnqueueRequestsFromMapFunc(r.providersForHost),
			builder.WithPredicates(hostInventoryChanged()),
		).
		Watches(
			&infravirtrigaudiov1beta1.HostPool{},
			handler.EnqueueRequestsFromMapFunc(r.providersForHostPool),
		).
		// Re-check a Provider being deleted when something that holds it goes
		// away or stops holding it (ADR-0010 D4). Only a Provider being deleted
		// is enqueued, and only for an event that can change what holds it.
		Watches(
			&infravirtrigaudiov1beta1.VirtualMachine{},
			handler.EnqueueRequestsFromMapFunc(r.providersForInUseVM),
			builder.WithPredicates(providerUseChanged()),
		).
		Watches(
			&infravirtrigaudiov1beta1.VMSnapshot{},
			handler.EnqueueRequestsFromMapFunc(r.providersForInUseDependent),
			builder.WithPredicates(providerUseChanged()),
		).
		Watches(
			&infravirtrigaudiov1beta1.VMClone{},
			handler.EnqueueRequestsFromMapFunc(r.providersForInUseDependent),
			builder.WithPredicates(providerUseChanged()),
		).
		Watches(
			&infravirtrigaudiov1beta1.VMMigration{},
			handler.EnqueueRequestsFromMapFunc(r.providersForInUseDependent),
			builder.WithPredicates(providerUseChanged()),
		).
		WithOptions(controller.Options{
			MaxConcurrentReconciles: 5, // Process up to 5 providers in parallel
		}).
		Named("provider").
		Complete(r)
}
