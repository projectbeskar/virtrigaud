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

package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"

	// Import all Kubernetes client auth plugins (e.g. Azure, GCP, OIDC, etc.)
	// to ensure that exec-entrypoint and run can make use of them.
	_ "k8s.io/client-go/plugin/pkg/client/auth"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/certwatcher"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/metrics/filters"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	infrav1alpha1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1alpha1"
	infrav1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/controller"
	"github.com/projectbeskar/virtrigaud/internal/devgate"
	"github.com/projectbeskar/virtrigaud/internal/fencing"
	"github.com/projectbeskar/virtrigaud/internal/obs/metrics"
	"github.com/projectbeskar/virtrigaud/internal/operation"
	"github.com/projectbeskar/virtrigaud/internal/operation/custody"
	"github.com/projectbeskar/virtrigaud/internal/resilience"
	"github.com/projectbeskar/virtrigaud/internal/runtime/remote"
	storagemigration "github.com/projectbeskar/virtrigaud/internal/storage/migration"
	"github.com/projectbeskar/virtrigaud/internal/version"
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

func init() {
	// Set up logger early to avoid "log.SetLogger(...) was never called" warnings
	ctrl.SetLogger(zap.New(zap.UseDevMode(true)))

	utilruntime.Must(clientgoscheme.AddToScheme(scheme))

	utilruntime.Must(infrav1beta1.AddToScheme(scheme))
	//+kubebuilder:scaffold:scheme
}

// versionString returns the single-line banner printed by `--version`.
// Extracted from main() so it can be unit-tested without spawning a
// subprocess (the surrounding os.Exit(0) path is not directly testable).
// Format: "virtrigaud-manager <version-string>" where the version-string
// comes from internal/version.String() (e.g. "v0.3.6 (gitSHA=abc123 go=go1.25.10)"
// in release builds, or "dev (gitSHA=unknown ...)" in unstamped builds).
//
// Ported from cmd/main.go (H1 PR-1 / #114) as part of the build-path
// consolidation (ADR-0002).
func versionString() string {
	return fmt.Sprintf("virtrigaud-manager %s", version.String())
}

// tlsVersionFloor is the minimum TLS protocol version VirtRigaud's manager
// negotiates on its webhook and metrics servers. TLS 1.2 is the
// broadly-compatible regulated floor: the Kubernetes API server (which drives
// admission over the webhook) and Prometheus (which scrapes /metrics) both
// negotiate TLS >= 1.2, so pinning 1.2 hardens the servers without locking out
// any first-party client. We deliberately do NOT pin a cipher-suite list —
// Go's TLS 1.2+ defaults are safe and over-specifying ciphers is a maintenance
// hazard (stale suites outlive their security rationale).
const tlsVersionFloor = tls.VersionTLS12

// enforceTLSMinVersion is a tls.Config mutator that pins the minimum negotiated
// TLS version to tlsVersionFloor. It is added to the shared tlsOpts slice that
// BOTH the webhook server (webhookTLSOpts) and the metrics server
// (metricsServerOptions.TLSOpts) derive from.
//
// Where the floor actually takes effect: the webhook server always serves TLS,
// so the floor is active on it whenever webhooks are enabled. The metrics
// server only applies TLSOpts when it serves over HTTPS — i.e. when
// --metrics-secure=true — because controller-runtime builds a plaintext
// listener otherwise; at the default (--metrics-secure=false) /metrics is plain
// HTTP and this mutator is inert there until the secure-metrics flip. Seeding
// tlsOpts (rather than only webhookTLSOpts) is deliberate forward-looking wiring
// so the floor is already correct the moment metrics go secure.
//
// It sets ONLY MinVersion, so it composes cleanly with the other mutators
// regardless of ordering: disableHTTP2 sets NextProtos and the certwatcher
// callbacks set GetCertificate, so none of them clobber MinVersion and this one
// clobbers neither of theirs.
//
// Factored out as a named package-level function (rather than an inline
// closure) so cmd/manager/main_test.go can assert the floor without spawning
// the manager.
func enforceTLSMinVersion(c *tls.Config) {
	c.MinVersion = tlsVersionFloor
}

// nolint:gocyclo
func main() {
	// Handle --version flag before any other flag parsing, mirroring
	// cmd/main.go behaviour. Using os.Args lookup (not flag.BoolVar +
	// flag.Parse) means `--version` works even when invalid flags
	// follow, and avoids the long help text that flag.Parse prints on
	// error. Ported from cmd/main.go (H1 PR-1 / #114, ADR-0002).
	if len(os.Args) > 1 && os.Args[1] == "--version" {
		fmt.Println(versionString())
		os.Exit(0)
	}

	var metricsAddr string
	var metricsCertPath, metricsCertName, metricsCertKey string
	var webhookCertPath, webhookCertName, webhookCertKey string
	var enableLeaderElection bool
	var probeAddr string
	var secureMetrics bool
	var enableHTTP2 bool
	var enforceProviderCapabilities bool
	var migrationStorageAllowedHosts string
	flag.StringVar(&metricsAddr, "metrics-bind-address", ":8080", "The address the metric endpoint binds to.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	flag.BoolVar(&enableLeaderElection, "leader-elect", false,
		"Enable leader election for controller manager. "+
			"Enabling this will ensure there is only one active controller manager.")
	flag.BoolVar(&secureMetrics, "metrics-secure", false,
		"If set the metrics endpoint is served securely (HTTPS). "+
			"When true, the metrics endpoint also enforces RBAC authn/authz "+
			"via controller-runtime's filters.WithAuthenticationAndAuthorization.")
	// Certificate-rotation flags (H1 PR-1 / #114). All default to empty —
	// when both --webhook-cert-path / --metrics-cert-path are empty the
	// behaviour matches the pre-PR canonical manager exactly (no
	// certwatcher initialised; controller-runtime falls back to its
	// self-signed default for the metrics endpoint).
	flag.StringVar(&webhookCertPath, "webhook-cert-path", "", "The directory that contains the webhook certificate.")
	flag.StringVar(&webhookCertName, "webhook-cert-name", "tls.crt", "The name of the webhook certificate file.")
	flag.StringVar(&webhookCertKey, "webhook-cert-key", "tls.key", "The name of the webhook key file.")
	flag.StringVar(&metricsCertPath, "metrics-cert-path", "",
		"The directory that contains the metrics server certificate. "+
			"When non-empty, the manager hot-reloads the cert via certwatcher "+
			"so cert-manager renewals don't require a pod restart.")
	flag.StringVar(&metricsCertName, "metrics-cert-name", "tls.crt", "The name of the metrics server certificate file.")
	flag.StringVar(&metricsCertKey, "metrics-cert-key", "tls.key", "The name of the metrics server key file.")
	flag.BoolVar(&enableHTTP2, "enable-http2", false,
		"If set, HTTP/2 will be enabled for the metrics and webhook servers")
	// Capability enforcement (issue #176). OFF by default: when off,
	// snapshot/migration behaviour is byte-for-byte unchanged. When on, the
	// snapshot and migration controllers gate capability-dependent
	// operations on the provider's self-reported capabilities (queried live
	// over gRPC) and refuse operations a provider declares it does not
	// support, instead of letting the RPC fail downstream. Opt-in because a
	// provider that UNDER-reports a capability would otherwise block
	// operations it can actually perform — operators must confirm their
	// providers' capability flags are accurate before enabling this.
	flag.BoolVar(&enforceProviderCapabilities, "enforce-provider-capabilities", false,
		"If set, gate snapshot and migration operations on the provider's "+
			"self-reported capabilities (issue #176). Opt-in: ensure provider "+
			"capability flags are accurate before enabling, as under-reported "+
			"capabilities will block otherwise-supported operations.")
	flag.StringVar(&migrationStorageAllowedHosts, "migration-storage-allowed-hosts", "",
		"Comma-separated IP/CIDR allowlist for migration staging backends (the S3 "+
			"endpoint host and NFS server). Empty = permissive except the always-denied "+
			"loopback/link-local/metadata/multicast targets (ADR-0006 C3, SSRF gate). "+
			"Set to lock migration egress to known storage networks.")
	var providerTmpSizeLimit string
	flag.StringVar(&providerTmpSizeLimit, "provider-tmp-size-limit", "",
		"sizeLimit of the writable /tmp emptyDir of every provider pod the manager runs for Provider CRs: a "+
			"positive quantity (e.g. 20Gi), or 'none' for no limit. Empty (the default) keeps the per-type "+
			"defaults (vSphere 512Gi, others 1Gi). A Provider's "+
			infrav1beta1.ProviderTmpSizeLimitAnnotation+" annotation overrides it.")
	var providerTmpSizeLimitMax string
	flag.StringVar(&providerTmpSizeLimitMax, "provider-tmp-size-limit-max", "",
		"Ceiling on the /tmp emptyDir sizeLimit of every provider pod the manager runs: a positive quantity, "+
			"or empty (the default) for no ceiling. With it set, a Provider's "+
			infrav1beta1.ProviderTmpSizeLimitAnnotation+" annotation above it (or 'none') is clamped to it with "+
			"a Warning event, and --provider-tmp-size-limit and the per-type defaults are capped at it.")
	var maxDiskSize string
	flag.StringVar(&maxDiskSize, "max-disk-size", "",
		"Administrator's ceiling on the size of every disk VirtRigaud creates or grows (a VM's VMClass "+
			"spec.diskDefaults.size and spec.disks[].sizeGiB, a clone's, a migration's): a whole number of bytes from 1Gi to 64Pi "+
			"such as 500Gi (use binary units: 500G is about 465.7Gi), or empty (the default) for no ceiling beyond the "+
			"CRD's bounds. A Provider's "+infrav1beta1.ProviderMaxDiskSizeAnnotation+" annotation can only lower it. "+
			"Disks already larger are kept and never shrunk; only new disks and growth beyond it are refused.")
	var rebootRequestMaxAge time.Duration
	flag.DurationVar(&rebootRequestMaxAge, "reboot-request-max-age", controller.DefaultRebootRequestMaxAge,
		"A VirtualMachine reboot request (spec.rebootRequestedAt) older than this when it would be acted on (the VM "+
			"was waiting, or the reboot is being sent again) is recorded as not applied, reason RebootExpired. "+
			"0 sets no limit.")
	var devProviderTypes string
	flag.StringVar(&devProviderTypes, infrav1beta1.DevProviderTypesFlagName, "",
		"DEVELOPMENT ONLY. Comma-separated development-only provider types to admit and run (only "+
			"'cloudhypervisor'). Empty (the default) enables none. Honoured only by a manager built with the "+
			devgate.BuildTag+" build tag; a release build refuses to start when it is set.")
	var devOperationSignerKeyFile string
	flag.StringVar(&devOperationSignerKeyFile, operation.DevSignerKeyFileFlagName, "",
		"DEVELOPMENT ONLY. Path to a development operation-grant signer key file (a PEM file holding an ECDSA "+
			"P-256 private key and an install id). Empty (the default) loads none. Honoured only by a manager built "+
			"with the "+devgate.BuildTag+" build tag; a release build refuses to start when it is set. It signs "+
			"the operations sent to Providers whose type requires operation identity.")
	var devOperationEnrolmentFile string
	flag.StringVar(&devOperationEnrolmentFile, operation.DevEnrolmentFileFlagName, "",
		"DEVELOPMENT ONLY. Path to a development enrolment file (JSON: the epoch and, per Provider, each host's "+
			"enrolment id) for Providers whose type requires operation identity. Empty (the default) loads none, and "+
			"nothing is sent to such a Provider. Honoured only by a manager built with the "+devgate.BuildTag+
			" build tag; a release build refuses to start when it is set.")
	var secretCacheNamespacesFlag string
	flag.StringVar(&secretCacheNamespacesFlag, controller.SecretCacheNamespacesFlagName, "",
		"Comma-separated namespaces the Secret informer cache is restricted to: the namespaces of the Provider "+
			"objects. Empty (the default) caches Secrets in every namespace, which needs a cluster-wide Secret "+
			"list/watch grant. Set it when the manager's Secret access is granted per namespace "+
			"(Helm rbac.secrets.scope=namespaced); see docs/manager-secret-access.md.")
	var agentProviderInventoryWatchFlag string
	flag.StringVar(&agentProviderInventoryWatchFlag, controller.DevAgentProviderInventoryWatchFlagName, "",
		"DEVELOPMENT ONLY. Comma-separated namespace/name of clustered cloudhypervisor Providers whose Deployments follow "+
			"their host inventory Secret through the Kubernetes API (a ServiceAccount token, --hosts-secret, no inventory "+
			"volume); other Providers keep the mounted file. List a Provider only when its ServiceAccount is granted get "+
			"and watch on its <provider>-hosts Secret (Helm experimental.agentProviderInventoryWatch, which sets this flag "+
			"from the same list); without the grant the Provider stops at start with a 403. Honoured only by a manager "+
			"built with the "+devgate.BuildTag+" build tag; a release build refuses to start when it is set.")
	var hostEnrolmentFlags controller.HostEnrolmentFlags
	devOnly := "DEVELOPMENT ONLY. Honoured only by a manager built with the " + devgate.BuildTag +
		" build tag; a release build refuses to start when it is set. "
	flag.StringVar(&hostEnrolmentFlags.Namespace, controller.DevHostEnrolmentNamespaceFlagName, "",
		devOnly+"Namespace of the per-host agent enrolment CertificateRequests (the host-agent issuer's namespace). "+
			"Setting it enables per-host agent enrolment; it needs the development operation signer.")
	flag.StringVar(&hostEnrolmentFlags.Issuer, controller.DevHostEnrolmentIssuerFlagName, "",
		devOnly+"cert-manager issuer of the host-agent subordinate CA, as kind/name or group/kind/name. "+
			"cert-manager's default approver must be disabled for it.")
	flag.StringVar(&hostEnrolmentFlags.ExternalPKIIssuer, controller.DevHostEnrolmentExternalPKIIssuerFlagName, "",
		devOnly+"Issuer reference (group/kind/name) that marks an enrolment request for an external PKI.")
	flag.StringVar(&hostEnrolmentFlags.AdminGroup, controller.DevHostEnrolmentAdminGroupFlagName, "",
		devOnly+"Group whose members may request a per-host agent enrolment.")
	flag.StringVar(&hostEnrolmentFlags.TrustDomain, controller.DevHostEnrolmentTrustDomainFlagName, "",
		devOnly+"Trust domain of host URI identities (spiffe://<trust domain>/virtrigaud/host/<namespace>/<host>).")
	flag.StringVar(&hostEnrolmentFlags.CABundleFile, controller.DevHostEnrolmentCABundleFileFlagName, "",
		devOnly+"PEM file of the host-agent subordinate CA that issued agent certificates must chain to.")
	registerDevHostEnrolmentCAKeySecretFlag(flag.CommandLine, &hostEnrolmentFlags)
	// The operation-grant custody signer's flags (development builds only).
	var custodyFlags custody.Flags
	registerCustodyFlags(flag.CommandLine, &custodyFlags)
	var devFencingAuthority, devAuthorityHold bool
	var devAuthorityLogOutageGrace time.Duration
	var devFencingNamespace string
	flag.BoolVar(&devFencingAuthority, fencing.DevFencingAuthorityFlagName, false,
		devOnly+"Enable the host-scoped fencing authority: the leader-election Lease carries one epoch counter per "+
			"fencing Provider, written through a JSON-Patch lock, with per-Provider floor records and initialised markers "+
			"in the manager namespace. Needs --leader-elect and the development operation signer. Without an external "+
			"authority log every fencing Provider is held.")
	flag.BoolVar(&devAuthorityHold, fencing.DevAuthorityHoldFlagName, false,
		devOnly+"Hold every fencing Provider (no epoch is acquired). Needs --"+fencing.DevFencingAuthorityFlagName+".")
	flag.DurationVar(&devAuthorityLogOutageGrace, fencing.DevAuthorityLogOutageGraceFlagName, 0,
		devOnly+"How long attestation and activation may use the external authority log head the term last verified while the "+
			"log cannot be read (0, the default, is strict; at most 15m). Needs --"+fencing.DevFencingAuthorityFlagName+".")
	flag.StringVar(&devFencingNamespace, fencing.DevFencingNamespaceFlagName, "",
		devOnly+"Namespace of the leader-election Lease and the fencing authority objects (empty: the pod's namespace). "+
			"Needs --"+fencing.DevFencingAuthorityFlagName+".")
	var devCeremonyGroup string
	flag.StringVar(&devCeremonyGroup, fencing.DevCeremonyGroupFlagName, fencing.DefaultCeremonyGroup,
		devOnly+"Group whose members (the ceremony principal) may create authority issuer certificate ConfigMaps; the "+
			"authority objects admission policy must name the same group (chart value experimental.fencing.ceremonyGroup). "+
			"Needs --"+fencing.DevFencingAuthorityFlagName+" when not the default.")
	var devRecoveryMaxPending int
	flag.IntVar(&devRecoveryMaxPending, fencing.DevRecoveryMaxPendingFlagName, 0,
		devOnly+"How many non-final fencing recovery requests per namespace are evaluated past the requester's authorisation "+
			"(the oldest first; the others wait with reason TooManyRequests). 0: the default, 16; at most 1024. Needs --"+
			fencing.DevFencingAuthorityFlagName+".")
	var authorityLogFlags fencing.LogFlags
	authorityLogFlags.Register(flag.CommandLine, devOnly)
	var resetFlags fencing.ResetFlags
	resetFlags.Register(flag.CommandLine, devOnly)
	var hostLedgerKeyDir, hostLedgerKeySecret string
	flag.StringVar(&hostLedgerKeyDir, controller.DevHostLedgerKeyDirFlagName, "",
		devOnly+"Directory holding the host ledger keys (files current, optional previous, and identity, each 64 "+
			"lowercase hexadecimal characters), normally a Secret volume mounted only into the manager pod. It needs "+
			"per-host agent enrolment and --"+controller.DevHostLedgerKeySecretFlagName+". The keys tag the manager's host "+
			"ledger objects; nothing signed uses the ledger yet.")
	flag.StringVar(&hostLedgerKeySecret, controller.DevHostLedgerKeySecretFlagName, "",
		devOnly+"<namespace>/<name> of the Secret mounted at --"+controller.DevHostLedgerKeyDirFlagName+". Per-host agent "+
			"enrolment refuses to run while the manager may get, list or watch Secrets in its namespace.")
	var hostInventoryFlags controller.HostInventoryFlags
	flag.StringVar(&hostInventoryFlags.AllowListFile, controller.ComponentAllowListFileFlagName, "",
		devOnly+"Component allow-list file (JSON) that host inventories are compared with, read once at start. "+
			"It needs --"+controller.ComponentAllowListSHA256FlagName+".")
	flag.StringVar(&hostInventoryFlags.AllowListSHA256, controller.ComponentAllowListSHA256FlagName, "",
		devOnly+"SHA-256 of the component allow-list file (64 lowercase hexadecimal characters). A file with "+
			"another digest is not used, and no Provider whose type runs a per-host agent is served.")
	flag.StringVar(&hostInventoryFlags.SignersFile, controller.ComponentAllowListSignersFileFlagName, "",
		devOnly+"PEM file of the public keys (ECDSA P-256 or Ed25519) one of which must have signed the component "+
			"allow-list. Setting it requires --"+controller.ComponentAllowListSignatureFileFlagName+".")
	flag.StringVar(&hostInventoryFlags.SignatureFile, controller.ComponentAllowListSignatureFileFlagName, "",
		devOnly+"Detached signature of the component allow-list file (base64), verified offline against the signers.")
	flag.BoolVar(&hostInventoryFlags.InsecureSkipAllowList, controller.InsecureSkipComponentAllowListFlagName, false,
		devOnly+"INSECURE. Let hosts be ready without comparing their components with an allow-list.")
	flag.StringVar(&hostInventoryFlags.MaxAge, controller.HostInventoryMaxAgeFlagName, "",
		devOnly+"Maximum age of a host inventory (from 1m to 1h; empty: 5m).")
	flag.StringVar(&hostInventoryFlags.RequiredFeatures, controller.HostInventoryRequiredFeaturesFlagName, "",
		devOnly+"Comma-separated feature probes a host must report present, or 'none' (empty: the default set).")
	flag.StringVar(&hostInventoryFlags.AcceptedOrigins, controller.HostInventoryAcceptedOriginsFlagName, "",
		devOnly+"Comma-separated manifest origins accepted for a ready component: read-only, writable (empty: both).")
	flag.StringVar(&hostInventoryFlags.AcceptedTiers, controller.HostInventoryAcceptedTiersFlagName, "",
		devOnly+"Comma-separated process identity tiers accepted: pidfd-store, pidfs-handle, pidfs-inode, start-time "+
			"(empty: all).")
	clientLimits := bindClientRateLimitFlags(flag.CommandLine)
	opts := zap.Options{
		Development: true,
	}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	// Override the logger with flag-based options if provided
	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))

	// The administrator's disk-size ceiling, checked before anything else
	// starts: an invalid value stops the manager rather than running without
	// the cap it was asked to enforce.
	if rebootRequestMaxAge < 0 {
		setupLog.Error(fmt.Errorf("%s is negative", rebootRequestMaxAge), "invalid --reboot-request-max-age")
		os.Exit(1)
	}
	maxDiskSizeLimit, err := controller.ParseMaxDiskSizeFlag(maxDiskSize)
	if err != nil {
		setupLog.Error(err, "invalid --max-disk-size")
		os.Exit(1)
	}
	if maxDiskSizeLimit != nil {
		setupLog.Info("Disk-size ceiling set", "max-disk-size", maxDiskSizeLimit.String())
	}

	// The development gate, checked before anything else starts: a release
	// build (no gate compiled in) refuses to start when the flag is set,
	// rather than run without the refusal it promises.
	enabledDevProviderTypes, err := devgate.Resolve(devProviderTypes)
	if err != nil {
		setupLog.Error(err, "invalid --"+infrav1beta1.DevProviderTypesFlagName)
		os.Exit(1)
	}
	if len(enabledDevProviderTypes) > 0 {
		setupLog.Info("WARNING: development-only provider types are enabled; this manager is not for production use",
			"types", devgate.Names(enabledDevProviderTypes))
	}

	// The development operation-grant signer, checked before anything else
	// starts: a release build (no signer compiled in) refuses to start when
	// the flag is set, and a development build refuses an unreadable or
	// malformed key file. Key material is never logged. Only Providers whose
	// spec.type requires operation identity use it.
	devOperationSigner, err := operation.LoadSigner(devOperationSignerKeyFile)
	if err != nil {
		setupLog.Error(err, "invalid --"+operation.DevSignerKeyFileFlagName)
		os.Exit(1)
	}
	if devOperationSigner != nil {
		setupLog.Info("WARNING: a development operation-grant signer is loaded; this manager is not for production use")
	}
	// The custody signer (development builds only): grants are signed with
	// a short-lived grant key the authority signer sidecar certifies, held
	// by the leader only. It replaces the development signer key file, and
	// everything below that uses the signer uses it.
	grantCustody, err := loadCustody(custodyFlags)
	if err != nil {
		setupLog.Error(err, "invalid operation-grant custody")
		os.Exit(1)
	}
	if grantCustody != nil {
		if devOperationSigner != nil {
			setupLog.Error(errors.New("two operation-grant signers"), "--"+operation.DevSignerKeyFileFlagName+
				" cannot be used together with --"+custody.SocketFlagName)
			os.Exit(1)
		}
		devOperationSigner = grantCustody.signer
		setupLog.Info("WARNING: the development operation-grant custody signer is in use; this manager is not for production use",
			"authorityGeneration", devOperationSigner.AuthorityGeneration())
	}
	// The development enrolment stand-in, refused by a release build like
	// the signer.
	devOperationEnrolments, err := operation.LoadEnrolments(devOperationEnrolmentFile)
	if err != nil {
		setupLog.Error(err, "invalid --"+operation.DevEnrolmentFileFlagName)
		os.Exit(1)
	}
	if devOperationEnrolments != nil {
		setupLog.Info("WARNING: a development operation-identity enrolment file is loaded; this manager is not for production use")
	}

	agentProviderInventoryWatch, err := controller.ParseAgentProviderInventoryWatch(agentProviderInventoryWatchFlag)
	if err != nil {
		setupLog.Error(err, "invalid --"+controller.DevAgentProviderInventoryWatchFlagName)
		os.Exit(1)
	}

	// Per-host agent enrolment, refused by a release build like the signer.
	// It needs the development signer (its install id goes into every
	// enrolment record).
	var installID []byte
	if devOperationSigner != nil {
		installID = devOperationSigner.InstallID()
	}
	hostEnrolment, err := controller.ParseHostEnrolmentConfig(hostEnrolmentFlags, installID)
	if err != nil {
		setupLog.Error(err, "invalid per-host agent enrolment flags")
		os.Exit(1)
	}
	if hostEnrolment != nil {
		setupLog.Info("WARNING: per-host agent enrolment is enabled; this manager is not for production use",
			"namespace", hostEnrolment.Namespace)
	}
	// The host inventory policy, refused by a release build like the
	// signer. An allow-list that cannot be put in force does not stop the
	// manager: it serves no Provider whose type runs a per-host agent.
	// The host ledger keys, refused by a release build like the signer.
	// Never logged: only their ids are.
	hostLedgerKeys, err := controller.LoadHostLedgerKeys(hostLedgerKeyDir, hostLedgerKeySecret, hostEnrolment)
	if err != nil {
		setupLog.Error(err, "invalid --"+controller.DevHostLedgerKeyDirFlagName)
		os.Exit(1)
	}
	if hostLedgerKeys != nil {
		setupLog.Info("Host ledger keys loaded; hosts whose agents speak the host ledger protocol are attested and signed for at grant version 2", "currentKeyID", hostLedgerKeys.CurrentKeyID(),
			"previousKeyID", hostLedgerKeys.PreviousKeyID())
	}
	hostInventoryPolicy, err := controller.ParseHostInventoryPolicy(hostInventoryFlags)
	if err != nil {
		setupLog.Error(err, "invalid host inventory flags")
		os.Exit(1)
	}
	hostInventoryPolicy.LogStartup(setupLog)
	// Host answers are verified against the enrolment's pins and sub-CA
	// only: the development enrolment file cannot be mixed with them (two
	// sources of trust for one host), and without enrolment nothing is sent
	// to a Provider that requires operation identity.
	if devOperationEnrolments != nil && hostEnrolment != nil {
		setupLog.Error(errors.New("two sources of host trust"), "--"+operation.DevEnrolmentFileFlagName+
			" cannot be used together with per-host agent enrolment (--"+controller.DevHostEnrolmentNamespaceFlagName+")")
		os.Exit(1)
	}
	if devOperationEnrolments != nil {
		setupLog.Info("WARNING: --" + operation.DevEnrolmentFileFlagName + " no longer lets anything be sent: operations of a " +
			"Provider that requires operation identity need verified signed host answers, which need per-host agent enrolment")
	}
	// The host-agent CA and the grant anchors must share no certificate,
	// key or issuer: whoever holds the host CA key could otherwise issue a
	// grant signer.
	if err := controller.CheckHostAnswerTrust(hostEnrolment, devOperationSigner); err != nil {
		setupLog.Error(err, "refusing to verify signed host answers")
		os.Exit(1)
	}

	// The fencing authority (development builds only): refused in a
	// release build, and without leader election or the signer.
	if err := fencing.CheckStartup(devFencingAuthority, devAuthorityHold, devFencingNamespace, enableLeaderElection,
		devOperationSigner != nil); err != nil {
		setupLog.Error(err, "invalid fencing authority flags")
		os.Exit(1)
	}
	if err := fencing.CheckLogOutageGrace(devFencingAuthority, devAuthorityLogOutageGrace); err != nil {
		setupLog.Error(err, "invalid fencing authority flags")
		os.Exit(1)
	}
	if err := fencing.CheckRecoveryMaxPending(devFencingAuthority, devRecoveryMaxPending); err != nil {
		setupLog.Error(err, "invalid fencing authority flags")
		os.Exit(1)
	}
	if err := fencing.CheckCeremonyGroup(devFencingAuthority, devCeremonyGroup); err != nil {
		setupLog.Error(err, "invalid fencing authority flags")
		os.Exit(1)
	}
	if err := fencing.CheckLogFlags(devFencingAuthority, authorityLogFlags); err != nil {
		setupLog.Error(err, "invalid fencing authority flags")
		os.Exit(1)
	}
	if err := resetFlags.Check(devFencingAuthority); err != nil {
		setupLog.Error(err, "invalid fencing authority flags")
		os.Exit(1)
	}

	// The client rate limits, checked before the manager connects to the
	// cluster: an invalid value stops it rather than running with a limit
	// client-go would replace (zero) or drop (negative).
	if err := clientLimits.validate(); err != nil {
		setupLog.Error(err, "invalid Kubernetes API client rate limits")
		os.Exit(1)
	}
	secretCacheNamespaces, err := controller.ParseSecretCacheNamespaces(secretCacheNamespacesFlag)
	if err != nil {
		setupLog.Error(err, "invalid Secret cache namespaces")
		os.Exit(1)
	}
	// The enrolment controller watches the pins Secrets in the enrolment
	// namespace, so a restricted Secret cache must cover it.
	secretCacheNamespaces = controller.SecretCacheNamespacesWithEnrolment(secretCacheNamespaces, hostEnrolment)
	if len(secretCacheNamespaces) > 0 {
		setupLog.Info("Secret informer cache restricted to namespaces", "namespaces", secretCacheNamespaces)
	}

	// Emit a virtrigaud_build_info{version,git_sha,go_version,component} sample
	// so the manager's /metrics endpoint exposes a virtrigaud_* family at startup.
	// Without this call the build_info GaugeVec stays empty and the family does
	// not appear in /metrics output, defeating Prometheus-based release verification.
	metrics.SetupMetrics(version.Version, version.GitSHA, metrics.ComponentManager)
	setupLog.Info("virtrigaud metrics registered",
		"version", version.Version,
		"gitSHA", version.GitSHA,
		"component", metrics.ComponentManager)

	// if the enable-http2 flag is false (the default), http/2 should be disabled
	// due to its vulnerabilities. More specifically, disabling http/2 will
	// prevent from being vulnerable to the HTTP/2 Stream Cancellation and
	// Rapid Reset CVEs. For more information see:
	// - https://github.com/advisories/GHSA-qppj-fm5r-hxr3
	// - https://github.com/advisories/GHSA-4374-p667-p6c8
	disableHTTP2 := func(c *tls.Config) {
		setupLog.Info("disabling http/2")
		c.NextProtos = []string{"http/1.1"}
	}

	// Seed the shared tls.Config mutators with an explicit TLS floor. Both the
	// webhook server (webhookTLSOpts) and the metrics server
	// (metricsServerOptions.TLSOpts) derive from tlsOpts, making the minimum
	// negotiated version an auditable, explicit choice (TLS 1.2, the regulated
	// floor) rather than whatever Go's default happens to be. It is active on
	// the always-TLS webhook server; on the metrics server it applies only when
	// served over HTTPS (--metrics-secure=true) — see enforceTLSMinVersion. The
	// mutator sets only MinVersion, so the http/2-disable hook (NextProtos) and
	// the certwatcher GetCertificate hooks appended later never clobber it.
	tlsOpts := []func(*tls.Config){enforceTLSMinVersion}
	if !enableHTTP2 {
		tlsOpts = append(tlsOpts, disableHTTP2)
	}

	// Certificate watchers for hot rotation (H1 PR-1 / #114). When the
	// corresponding *--*-cert-path flag is empty, the watcher stays nil
	// and downstream code paths (mgr.Add at the bottom, the GetCertificate
	// callback wiring above the manager) are skipped — behaviour is
	// identical to the pre-PR canonical manager.
	var metricsCertWatcher, webhookCertWatcher *certwatcher.CertWatcher

	// Initial webhook TLS options (inherits the http/2-disable hook from
	// tlsOpts; appends certwatcher GetCertificate when the flag is set).
	webhookTLSOpts := tlsOpts

	if len(webhookCertPath) > 0 {
		setupLog.Info("Initializing webhook certificate watcher using provided certificates",
			"webhook-cert-path", webhookCertPath, "webhook-cert-name", webhookCertName, "webhook-cert-key", webhookCertKey)

		var err error
		webhookCertWatcher, err = certwatcher.New(
			filepath.Join(webhookCertPath, webhookCertName),
			filepath.Join(webhookCertPath, webhookCertKey),
		)
		if err != nil {
			setupLog.Error(err, "Failed to initialize webhook certificate watcher")
			os.Exit(1)
		}

		webhookTLSOpts = append(webhookTLSOpts, func(config *tls.Config) {
			config.GetCertificate = webhookCertWatcher.GetCertificate
		})
	}

	webhookServer := webhook.NewServer(webhook.Options{
		TLSOpts: webhookTLSOpts,
	})

	// Metrics server options. Built as a variable (not inline in
	// ctrl.Options) so we can layer on the RBAC FilterProvider and the
	// metrics certwatcher conditionally below — neither activates at
	// defaults (--metrics-secure=false, --metrics-cert-path="").
	metricsServerOptions := metricsserver.Options{
		BindAddress:   metricsAddr,
		SecureServing: secureMetrics,
		TLSOpts:       tlsOpts,
	}

	if secureMetrics {
		// FilterProvider protects /metrics with authn/authz: only
		// ServiceAccounts with `get` on the `/metrics` nonResourceURL
		// can scrape. Activates ONLY when --metrics-secure=true, which
		// currently defaults to false — so default deployments see no
		// behaviour change. The PR-5 default-flip to secure=true will
		// make this the on-by-default posture (held for v0.4.0 per
		// ADR-0002).
		// See: https://pkg.go.dev/sigs.k8s.io/controller-runtime/pkg/metrics/filters#WithAuthenticationAndAuthorization
		metricsServerOptions.FilterProvider = filters.WithAuthenticationAndAuthorization
	}

	if len(metricsCertPath) > 0 {
		setupLog.Info("Initializing metrics certificate watcher using provided certificates",
			"metrics-cert-path", metricsCertPath, "metrics-cert-name", metricsCertName, "metrics-cert-key", metricsCertKey)

		var err error
		metricsCertWatcher, err = certwatcher.New(
			filepath.Join(metricsCertPath, metricsCertName),
			filepath.Join(metricsCertPath, metricsCertKey),
		)
		if err != nil {
			setupLog.Error(err, "to initialize metrics certificate watcher")
			os.Exit(1)
		}

		metricsServerOptions.TLSOpts = append(metricsServerOptions.TLSOpts, func(config *tls.Config) {
			config.GetCertificate = metricsCertWatcher.GetCertificate
		})
	}

	// Client-side rate limiting keeps reconciliation storms from overwhelming
	// the API server and etcd. --client-qps / --client-burst (defaults 20 /
	// 40) set it; every REST client built from this config gets its own
	// token bucket.
	restConfig := ctrl.GetConfigOrDie()
	clientLimits.apply(restConfig)
	setupLog.Info("Kubernetes API client rate limits set (client-side, per REST client; not API-server limits)",
		"client-qps", restConfig.QPS, "client-burst", restConfig.Burst)

	mgrOptions := ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsServerOptions,
		WebhookServer:          webhookServer,
		HealthProbeBindAddress: probeAddr,
		LeaderElection:         enableLeaderElection,
		LeaderElectionID:       "8da97394.virtrigaud.io",
		// Secrets are cached in every namespace unless --secret-cache-namespaces
		// restricts the informer (per-namespace Secret grants); CertificateRequests
		// are cached in the enrolment namespace only (development builds with
		// enrolment enabled).
		Cache: cache.Options{ByObject: controller.MergeCacheByObject(
			controller.SecretCacheByObject(secretCacheNamespaces),
			controller.HostEnrolmentCacheOptions(hostEnrolment))},
		// LeaderElectionReleaseOnCancel defines if the leader should step down voluntarily
		// when the Manager ends. This requires the binary to immediately end when the
		// Manager is stopped, otherwise, this setting is unsafe. Setting this significantly
		// speeds up voluntary leader transitions as the new leader don't have to wait
		// LeaseDuration time first.
		//
		// In the default scaffold provided, the program ends immediately after
		// the manager stops, so would be fine to enable this option. However,
		// if you are doing or is intended to do any operation such as perform cleanups
		// after the manager stops then its usage might be unsafe.
		// LeaderElectionReleaseOnCancel: true,
	}
	// A fencing manager elects through the fencing lock (epochs on the
	// Lease, JSON Patch writes) and releases the Lease when it stops.
	var fencingLock *fencing.LeaseLock
	if devFencingAuthority {
		ns, err := fencingNamespace(devFencingNamespace, serviceAccountNamespaceFile)
		if err != nil {
			setupLog.Error(err, "unable to determine the fencing namespace")
			os.Exit(1)
		}
		gen, holdAll, err := startGeneration(context.Background(), restConfig, ns, devOperationSigner,
			devOperationSigner.AuthorityGeneration())
		if err != nil {
			setupLog.Error(err, "unable to decide the authority generation to start at")
			os.Exit(1)
		}
		devAuthorityHold = devAuthorityHold || holdAll
		if fencingLock, err = newFencingLock(restConfig, ns, gen, holdAll); err != nil {
			setupLog.Error(err, "unable to build the fencing election lock")
			os.Exit(1)
		}
		fencingManagerOptions(&mgrOptions, fencingLock)
		// The recovery request kinds (v1alpha1) exist only with the fencing
		// authority.
		utilruntime.Must(infrav1alpha1.AddToScheme(scheme))
		setupLog.Info("WARNING: the development fencing authority is enabled; this manager is not for production use",
			"lease", fencingLock.Describe(), "identity", fencingLock.Identity())
	}
	mgr, err := ctrl.NewManager(restConfig, mgrOptions)
	if err != nil {
		setupLog.Error(err, "unable to start manager")
		os.Exit(1)
	}

	// A restricted Secret informer needs list and watch in each of its
	// namespaces; without them a cached read there would block, so refuse to
	// start instead.
	if len(secretCacheNamespaces) > 0 {
		accessClient, err := client.New(restConfig, client.Options{Scheme: scheme})
		if err != nil {
			setupLog.Error(err, "unable to create the client for the Secret access check")
			os.Exit(1)
		}
		checkCtx, checkCancel := context.WithTimeout(context.Background(), 30*time.Second)
		err = controller.CheckSecretCacheAccess(checkCtx, accessClient, secretCacheNamespaces)
		checkCancel()
		if err != nil {
			setupLog.Error(err, "the manager's Secret grant does not cover its Secret cache namespaces")
			os.Exit(1)
		}
	}

	// The custody signer refuses to sign while the manager may read the
	// custody key Secret (checked now, and again by its grant-key loop),
	// and holds a grant key on the leader only.
	if grantCustody != nil {
		if err := grantCustody.attach(ctrl.LoggerInto(context.Background(), setupLog), restConfig, mgr); err != nil {
			setupLog.Error(err, "refusing to sign operation grants under custody")
			os.Exit(1)
		}
	}

	// Create the per-Provider CircuitBreaker registry shared across all
	// gRPC clients (G6 / #111). DefaultConfig: FailureThreshold=10,
	// ResetTimeout=60s, HalfOpenMaxCalls=3. The registry allocates one
	// breaker per Provider CR; metric series with provider_type +
	// provider labels emit on /metrics for each.
	cbRegistry := resilience.NewRegistry(resilience.DefaultConfig())

	// Create remote provider resolver (all providers are now remote)
	var resolverOpts []remote.ResolverOption
	if devOperationSigner != nil {
		resolverOpts = append(resolverOpts, remote.WithOperationSigner(devOperationSigner))
	}
	remoteResolver := remote.NewResolver(mgr.GetClient(), cbRegistry, resolverOpts...)

	// The CRD security-feature checker (see below) also gates image prepare:
	// while the installed VMImage CRD verifiably cannot record per-Provider
	// prepare state, VM creates that need a prepare are held.
	vmCRDCheck := controller.NewVMCRDFeatureChecker(mgr.GetAPIReader())

	hostAnswers := controller.NewHostAnswers(mgr.GetClient(), mgr.GetAPIReader(), hostEnrolment, installID)
	if hostAnswers != nil {
		hostAnswers.Inventory = hostInventoryPolicy
		// The host ledger (development builds only, with host ledger keys):
		// the attestation driver, grant version 2 for attested hosts,
		// receipts and ledger marks, and the status mirror.
		hostLedger := controller.NewHostLedger(mgr.GetClient(), mgr.GetAPIReader(), hostAnswers.Trust, hostLedgerKeys,
			hostEnrolment, mgr.GetEventRecorderFor("host-ledger"))
		hostAnswers.AttachLedger(hostLedger)
		// The upgrade pre-flight: a stopping manager persists the hosts'
		// latest verified store positions, which its successor starts
		// their ledgers from.
		if r := controller.PreflightRunnable(hostAnswers, mgr.Elected()); r != nil {
			if err := mgr.Add(r); err != nil {
				setupLog.Error(err, "unable to add the host ledger upgrade pre-flight")
				os.Exit(1)
			}
		}
		// With a previous tag key, re-tag every ledger object and index
		// under the current one (leader only), so the previous key can be
		// removed once the sweep reports none left.
		if r := controller.HostLedgerRetagRunnable(hostLedger); r != nil {
			if err := mgr.Add(r); err != nil {
				setupLog.Error(err, "unable to add the host ledger re-tag sweep")
				os.Exit(1)
			}
		}
	}

	// The fencing authority evaluates fencing Providers: held without a
	// qualified external authority log.
	var providerFencing controller.ProviderFencing
	var fencingAuthority controller.FencingAuthority
	var fencingAuth *fencing.Authority
	restore := &restoreHooks{}
	if fencingLock != nil {
		authorityLog, staticCreds, err := newAuthorityLog(context.Background(), authorityLogFlags, devOperationSigner)
		if err != nil {
			setupLog.Error(err, "unable to build the external authority log")
			os.Exit(1)
		}
		authority, err := newFencingAuthority(context.Background(), restConfig, fencingLock, mgr.GetAPIReader(),
			devOperationSigner.InstallID(), devAuthorityHold, devAuthorityLogOutageGrace, logOrNil(authorityLog),
			grantAnchorsOf(devOperationSigner), devCeremonyGroup)
		if err != nil {
			setupLog.Error(err, "unable to build the fencing authority")
			os.Exit(1)
		}
		providerFencing, fencingAuthority, fencingAuth = authority, authority, authority
		// No grant key is moved to or used at the generation of an open
		// generation batch (or above) until the batch is closed.
		gateGrants(devOperationSigner, authority)
		switch {
		case authorityLog == nil:
			setupLog.Info("WARNING: no external authority log is configured; every fencing Provider is held")
		case staticCreds:
			setupLog.Info("WARNING: the external authority log uses static credentials (a development convenience; "+
				"release builds will need the workload's identity)", "objectLock", authorityLog.ObjectLockMode())
		default:
			setupLog.Info("External authority log configured", "objectLock", authorityLog.ObjectLockMode())
		}
		// Hosts enrolled in fencing mode are attested and activated under
		// the term's epoch, and their operation grants are signed at grant
		// version 3.
		if hostAnswers != nil {
			hostAnswers.Fencing, hostAnswers.VMs, hostAnswers.Ceremonies = authority, mgr.GetAPIReader(), authority
			if pins, ok := hostAnswers.Trust.(*controller.PinsHostTrust); ok {
				pins.Fencing = authority
			}
		}
		// Recovery requests are evaluated when their CRDs are installed (the
		// chart's fencing values install them); approved authority
		// restores are carried out by the restore executor.
		executor := newRestoreExecutor(authority, authorityLog, devOperationSigner, devOperationSigner.InstallID(), restore)
		// After a completed ceremony every host is attested at the new
		// authority generation, paced install-wide, by the generation
		// driver; the host attestation driver makes each attempt.
		if driver := newGenerationDriver(mgr.GetClient(), authority, authorityLog, executor); driver != nil {
			if hostAnswers != nil {
				hostAnswers.Generations = driver
			}
			if err := mgr.Add(driver); err != nil {
				setupLog.Error(err, "unable to set up the attestation at a new authority generation")
				os.Exit(1)
			}
		}
		// Approved host actions (quarantine, fence, jump approval,
		// re-enrolment) are carried out by the host action executor; the
		// host attestation driver hands it every verified answer.
		hostActions := newHostActionExecutor(mgr.GetClient(), authority, authorityLog)
		if hostActions != nil && hostEnrolment != nil {
			reader, cfg := mgr.GetAPIReader(), hostEnrolment
			hostActions.RekeyTaken = func(ctx context.Context, namespace, name, value string) (bool, error) {
				return controller.HostRekeyTaken(ctx, reader, cfg, namespace, name, value)
			}
		}
		if hostActions != nil && hostAnswers != nil {
			hostAnswers.HostActions = hostActions
		}
		// Approved clock-floor resets are carried out in generation batches
		// when a reset custody and its time sources are configured.
		resetExecutor, err := newResetExecutor(executor, authorityLog, resetFlags, hostAnswers, mgr.GetAPIReader(), remoteResolver)
		if err != nil {
			setupLog.Error(err, "unable to set up the clock-floor reset")
			os.Exit(1)
		}
		if err := setupRecoveryRequests(mgr, restConfig, authority, devOperationSigner.InstallID(),
			devRecoveryMaxPending, executor, resetExecutor, hostActions); err != nil {
			setupLog.Error(err, "unable to set up fencing recovery requests")
			os.Exit(1)
		}
	}

	vmReconciler := &controller.VirtualMachineReconciler{
		Client:           mgr.GetClient(),
		Scheme:           mgr.GetScheme(),
		RemoteResolver:   remoteResolver,
		Recorder:         mgr.GetEventRecorderFor("virtualmachine-controller"),
		ImageCRDFeatures: vmCRDCheck,
		APIReader:        mgr.GetAPIReader(),
		MaxDiskSize:      maxDiskSizeLimit,
		// A reboot request older than this when it would be acted on is
		// recorded as RebootExpired.
		RebootRequestMaxAge: rebootRequestMaxAge,
		// Development builds only, with per-host agent enrolment: the
		// trust, store positions and host answers of the hosts of
		// Providers whose type requires operation identity (nil: nothing
		// is sent to them).
		HostAnswers: hostAnswers,
		// The authenticator of the intent Secrets, derived from the
		// signer (nil without one: nothing is stored or sent).
		OperationIntentAuth: operation.IntentAuthenticatorOf(devOperationSigner),
	}
	if err = vmReconciler.SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "VirtualMachine")
		os.Exit(1)
	}
	if providerTmpSizeLimit != "" {
		if _, err := infrav1beta1.ParseProviderTmpSizeLimit(providerTmpSizeLimit); err != nil {
			setupLog.Error(err, "invalid --provider-tmp-size-limit")
			os.Exit(1)
		}
	}
	if _, err := controller.ParseProviderTmpSizeLimitMax(providerTmpSizeLimitMax); err != nil {
		setupLog.Error(err, "invalid --provider-tmp-size-limit-max")
		os.Exit(1)
	}
	if err = (&controller.ProviderReconciler{
		Client:                  mgr.GetClient(),
		Scheme:                  mgr.GetScheme(),
		APIReader:               mgr.GetAPIReader(),
		CapabilityReader:        remoteResolver,
		TmpSizeLimit:            providerTmpSizeLimit,
		TmpSizeLimitMax:         providerTmpSizeLimitMax,
		Recorder:                mgr.GetEventRecorderFor("provider-controller"),
		EnabledDevProviderTypes: enabledDevProviderTypes,
		// Development builds only: per-host agent Providers follow their
		// inventory Secret through the API.
		AgentProviderInventoryWatch: agentProviderInventoryWatch,
		// Development builds only: renders enrolled per-host agent hosts.
		HostEnrolment:         hostEnrolment,
		OperationSignerLoaded: devOperationSigner != nil,
		HostInventory:         hostInventoryPolicy,
		// Development builds with fencing only (nil otherwise).
		Fencing:               providerFencing,
		FencingLeaseNamespace: fencingLeaseNamespace(fencingLock),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "Provider")
		os.Exit(1)
	}
	if err = (&controller.VMClassReconciler{
		Client: mgr.GetClient(),
		Scheme: mgr.GetScheme(),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "VMClass")
		os.Exit(1)
	}
	if err = (&controller.VMImageReconciler{
		Client: mgr.GetClient(),
		Scheme: mgr.GetScheme(),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "VMImage")
		os.Exit(1)
	}
	if err = (&controller.VMNetworkAttachmentReconciler{
		Client: mgr.GetClient(),
		Scheme: mgr.GetScheme(),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "VMNetworkAttachment")
		os.Exit(1)
	}

	// Register VMSnapshot controller
	vmsnapshotReconciler := controller.NewVMSnapshotReconciler(
		mgr.GetClient(),
		mgr.GetScheme(),
		remoteResolver,
		mgr.GetEventRecorderFor("vmsnapshot-controller"),
		enforceProviderCapabilities,
	)
	// Re-reads the VMSnapshot uncached right before a SnapshotCreate, so a
	// create is never sent from a stale cache.
	vmsnapshotReconciler.APIReader = mgr.GetAPIReader()
	if err = vmsnapshotReconciler.SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "VMSnapshot")
		os.Exit(1)
	}

	// Register VMMigration controller
	// The uncached API reader re-checks the cross-namespace target grant
	// right before each side effect in the target namespace (a cached read
	// can lag a revocation).
	vmmigrationReconciler := controller.NewVMMigrationReconciler(
		mgr.GetClient(),
		mgr.GetAPIReader(),
		mgr.GetScheme(),
		remoteResolver,
		mgr.GetEventRecorderFor("vmmigration-controller"),
		enforceProviderCapabilities,
	)
	storageHostPolicy, hpErr := storagemigration.NewHostPolicy(strings.Split(migrationStorageAllowedHosts, ","))
	if hpErr != nil {
		setupLog.Error(hpErr, "invalid --migration-storage-allowed-hosts")
		os.Exit(1)
	}
	vmmigrationReconciler.StorageHostPolicy = storageHostPolicy
	vmmigrationReconciler.MaxDiskSize = maxDiskSizeLimit
	if err = vmmigrationReconciler.SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "VMMigration")
		os.Exit(1)
	}

	// Register VMAdoption controller
	if err = (&controller.VMAdoptionReconciler{
		Client:         mgr.GetClient(),
		Scheme:         mgr.GetScheme(),
		RemoteResolver: remoteResolver,
		APIReader:      mgr.GetAPIReader(),
		Recorder:       mgr.GetEventRecorderFor("vmadoption-controller"),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "VMAdoption")
		os.Exit(1)
	}

	// Register VMClone controller (MVP: vmRef source, same-provider, full/linked)
	vmcloneReconciler := controller.NewVMCloneReconciler(
		mgr.GetClient(),
		mgr.GetAPIReader(),
		mgr.GetScheme(),
		remoteResolver,
		mgr.GetEventRecorderFor("vmclone-controller"),
	)
	// A clustered clone is admitted against its host's capacity under the
	// same per-Provider lock, and in the same assume cache, as a VM's create
	// or resize: share the VirtualMachine controller's.
	vmcloneReconciler.Placements = vmReconciler.PlacementAssumptions()
	vmcloneReconciler.MaxDiskSize = maxDiskSizeLimit
	if err = vmcloneReconciler.SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "VMClone")
		os.Exit(1)
	}

	// Register VMSet controller (not-yet-active stub; reports
	// ControllerNotImplemented condition only)
	if err = (&controller.VMSetReconciler{
		Client: mgr.GetClient(),
		Scheme: mgr.GetScheme(),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "VMSet")
		os.Exit(1)
	}

	// Register Host controller (ADR-0007 P1 inventory sync): reconciles Host CRs
	// by calling the clustered provider's GetHostInfo and writing live
	// capacity/health into Host.status. Status-only, read-only; reuses the shared
	// remote resolver.
	if err = (&controller.HostReconciler{
		Client:         mgr.GetClient(),
		Scheme:         mgr.GetScheme(),
		RemoteResolver: remoteResolver,
		HostAnswers:    hostAnswers,
		Recorder:       mgr.GetEventRecorderFor("host-controller"),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "Host")
		os.Exit(1)
	}

	// Per-host agent enrolment (development builds only, and only with the
	// enrolment flags): draws enrolment records, decides enrolment
	// CertificateRequests and pins validated agent keys.
	if hostEnrolment != nil {
		// A client that asks the API server directly: the Secret access
		// check below and the manager's identity.
		direct, derr := client.New(restConfig, client.Options{Scheme: scheme})
		if derr != nil {
			setupLog.Error(derr, "refusing to run per-host agent enrolment: no client for its startup checks")
			os.Exit(1)
		}
		// Fail closed: the manager must not be able to read the host-agent
		// sub-CA key, so enrolment needs the namespaced Secret grant and no
		// Secret access where the key lives.
		checkCtx, checkCancel := context.WithTimeout(ctrl.LoggerInto(context.Background(), setupLog), 30*time.Second)
		err = controller.CheckHostEnrolmentSecretAccess(checkCtx, direct, hostEnrolment)
		checkCancel()
		if err != nil {
			setupLog.Error(err, "refusing to run per-host agent enrolment")
			os.Exit(1)
		}
		setupLog.Info("Per-host agent enrolment: the manager may not read Secrets in all namespaces or the sub-CA key Secret",
			"caKeySecretChecked", hostEnrolment.CAKeySecret != nil)
		// A new or changed workload in the key Secret's namespace could mount
		// it with no Secret RBAC; warn only, since admission policies may
		// forbid it.
		checkCtx, checkCancel = context.WithTimeout(ctrl.LoggerInto(context.Background(), setupLog), 30*time.Second)
		workload, werr := controller.HostEnrolmentWorkloadAccess(checkCtx, direct, hostEnrolment)
		checkCancel()
		switch {
		case werr != nil:
			setupLog.Error(werr, "WARNING: could not check whether the manager may create or change workloads in the sub-CA key Secret's namespace")
		case len(workload) > 0:
			setupLog.Info("WARNING: the manager may create or change workloads in the sub-CA key Secret's namespace; a pod there could mount the "+
				"key Secret or run under an existing ServiceAccount. Use an admission policy on CREATE and UPDATE that keeps the manager's "+
				"Deployments in the Provider namespaces and their pods on the ServiceAccounts it creates (see docs/host-agent-enrolment.md)",
				"allowed", workload)
		}
		// Fail closed: the requester fields of a CertificateRequest are
		// trustworthy only behind cert-manager's admission webhooks.
		// The check, and the Secret access check above, are re-run
		// periodically; while either fails, no request is decided.
		admissionGate := &controller.AdmissionGate{Reader: mgr.GetAPIReader(), Namespace: hostEnrolment.Namespace,
			SecretAccess: func(ctx context.Context) error {
				return controller.CheckHostEnrolmentSecretAccess(ctx, direct, hostEnrolment)
			}}
		checkCtx, checkCancel = context.WithTimeout(context.Background(), 30*time.Second)
		err = admissionGate.Check(checkCtx)
		checkCancel()
		if err != nil {
			setupLog.Error(err, "refusing to run per-host agent enrolment")
			os.Exit(1)
		}
		if err = mgr.Add(admissionGate); err != nil {
			setupLog.Error(err, "unable to add the enrolment admission check")
			os.Exit(1)
		}
		// Certificate renewal requests are created under the manager's own
		// identity, and only those are approved as renewals: read it from the
		// API server, now and, while it cannot be read, every minute. Until
		// then renewal stays off; enrolment still works.
		idCtx, idCancel := context.WithTimeout(context.Background(), 30*time.Second)
		id, ierr := controller.ResolveManagerIdentity(idCtx, direct)
		idCancel()
		if ierr != nil {
			setupLog.Error(ierr, "certificate renewal is off until the manager's identity can be read; it is tried again every minute")
			if err = mgr.Add(&controller.ManagerIdentityResolver{Client: direct, Config: hostEnrolment}); err != nil {
				setupLog.Error(err, "unable to add the manager identity resolver")
				os.Exit(1)
			}
		} else {
			hostEnrolment.SetManagerIdentity(id)
			setupLog.Info("Per-host agent certificate renewal requests are created and approved under the manager's identity",
				"username", id.Username)
		}
		hostEnrolmentR := &controller.HostEnrolmentReconciler{
			Client:      mgr.GetClient(),
			APIReader:   mgr.GetAPIReader(),
			Config:      hostEnrolment,
			Recorder:    mgr.GetEventRecorderFor("host-enrolment-controller"),
			IntentAuth:  operation.IntentAuthenticatorOf(devOperationSigner),
			Fencing:     fencingFloors(fencingAuthority),
			Revocations: fencingRevocationsOf(fencingAuth),
		}
		if fencingAuth != nil {
			// Host revocations of fencing Providers: the authority applies
			// the Host controller's effect (and re-applies it when it absorbs
			// a revocation record) and reports queued ones as Events.
			fencingAuth.SetRevocationHooks(hostEnrolmentR.RevocationEffect, hostEnrolmentR.RevocationQueued)
			// A restore ceremony retires the enrolments the restored logs
			// revoke through the same controller, and counts what the host
			// ledgers acknowledge.
			var evidence fencing.HostEvidence
			if hostAnswers != nil && hostAnswers.Ledger != nil {
				evidence = hostAnswers.Ledger
			}
			restore.bind(hostEnrolmentR.RetireRevokedEnrolments, evidence)
		}
		if err = hostEnrolmentR.SetupWithManager(mgr); err != nil {
			setupLog.Error(err, "unable to create controller", "controller", "HostEnrolment")
			os.Exit(1)
		}
		if err = (&controller.HostEnrolmentRequestReconciler{
			Client:      mgr.GetClient(),
			APIReader:   mgr.GetAPIReader(),
			Config:      hostEnrolment,
			Admission:   admissionGate,
			Recorder:    mgr.GetEventRecorderFor("host-enrolment-controller"),
			Fencing:     fencingFloors(fencingAuthority),
			Revocations: fencingRevocationsOf(fencingAuth),
		}).SetupWithManager(mgr); err != nil {
			setupLog.Error(err, "unable to create controller", "controller", "HostEnrolmentRequest")
			os.Exit(1)
		}
	}

	// Register HostPool controller (ADR-0007 D3): writes HostPool.status
	// (totalHosts / readyHosts / schedulableHosts and the Ready condition) from
	// the pool's member Hosts. Status-only; never writes a Host.
	if err = (&controller.HostPoolReconciler{
		Client: mgr.GetClient(),
		Scheme: mgr.GetScheme(),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "HostPool")
		os.Exit(1)
	}
	//+kubebuilder:scaffold:builder

	// Register the Provider validating webhook (ADR-0007 D2): reject
	// spec.topology=cluster on provider types that have a native cluster
	// manager (only libvirt is allow-listed today). Gated on
	// --webhook-cert-path: registering a webhook makes controller-runtime start
	// the webhook server, which fails to load serving certs (and crash-loops the
	// manager) when none are mounted. The chart mounts webhook certs and wires
	// this flag only when webhooks are enabled, so with webhooks disabled the
	// webhook is skipped and the manager starts exactly as before. When the flag
	// is set, the webhook server serves with the operator-provided cert
	// (GetCertificate wired above), so the default cert-dir path is never hit.
	if len(webhookCertPath) > 0 {
		if err := infrav1beta1.SetupProviderWebhookWithManager(mgr, enabledDevProviderTypes); err != nil {
			setupLog.Error(err, "unable to create webhook", "webhook", "Provider")
			os.Exit(1)
		}
		// The VirtualMachine validating webhook (the reboot-request skew
		// check always, the administrator's disk-size ceiling when one is
		// set, and the unattached-disks warning) and the VMClass disk-size
		// webhook (the ceiling only; admits everything without one). Both are
		// served whenever webhooks are on, so a configuration that names them
		// never hits an unserved path. The chart renders the VirtualMachine
		// one whenever webhooks are on (failurePolicy Ignore without a
		// ceiling) and the VMClass one only when manager.maxDiskSize is set.
		if err := infrav1beta1.SetupVirtualMachineWebhooksWithManager(mgr, maxDiskSizeLimit); err != nil {
			setupLog.Error(err, "unable to create webhook", "webhook", "VirtualMachine/VMClass")
			os.Exit(1)
		}
		// The VMClone customization webhook only warns (a secret value in
		// spec.customization that is not acted on and is stored in
		// plaintext); its configuration's failurePolicy is Ignore.
		if err := infrav1beta1.SetupVMCloneWebhookWithManager(mgr); err != nil {
			setupLog.Error(err, "unable to create webhook", "webhook", "VMClone customization")
			os.Exit(1)
		}
	} else {
		setupLog.Info("Webhooks disabled (no --webhook-cert-path set); skipping Provider validating webhook registration")
	}

	// Register cert watchers with the manager so they run as Runnables
	// alongside the controllers (H1 PR-1 / #114). nil-guarded so default
	// deployments (no cert paths set) have zero overhead.
	if metricsCertWatcher != nil {
		setupLog.Info("Adding metrics certificate watcher to manager")
		if err := mgr.Add(metricsCertWatcher); err != nil {
			setupLog.Error(err, "unable to add metrics certificate watcher to manager")
			os.Exit(1)
		}
	}
	if webhookCertWatcher != nil {
		setupLog.Info("Adding webhook certificate watcher to manager")
		if err := mgr.Add(webhookCertWatcher); err != nil {
			setupLog.Error(err, "unable to add webhook certificate watcher to manager")
			os.Exit(1)
		}
	}

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up ready check")
		os.Exit(1)
	}

	// The VirtualMachine provider-binding protection needs the upgraded
	// VirtualMachine CRD (status.boundProvider and the spec.providerRef
	// immutability rule), and the cross-namespace consumer grant needs
	// spec.consumerNamespaceSelector in the Provider, VMClass and VMImage CRDs,
	// and per-Provider image prepare state needs the VMImage CRD's
	// status.providerStatus[].providerUID and taskRef. Check them once now
	// (logged and exported as a metric) and on every readiness probe:
	// readiness fails while an installed CRD verifiably lacks its features.
	vmCRDCheck.Evaluate(ctrl.LoggerInto(context.Background(), setupLog))
	if err := mgr.AddReadyzCheck("vm-crd-security-features", vmCRDCheck.ReadyzCheck); err != nil {
		setupLog.Error(err, "unable to set up the CRD security-features ready check")
		os.Exit(1)
	}

	setupLog.Info("starting manager")
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		setupLog.Error(err, "problem running manager")
		os.Exit(1)
	}
}
