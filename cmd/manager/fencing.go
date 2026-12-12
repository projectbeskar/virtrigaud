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

package main

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	authenticationv1 "k8s.io/api/authentication/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/client-go/kubernetes"
	coordinationv1client "k8s.io/client-go/kubernetes/typed/coordination/v1"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	infrav1alpha1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1alpha1"
	"github.com/projectbeskar/virtrigaud/internal/controller"
	"github.com/projectbeskar/virtrigaud/internal/fencing"
	"github.com/projectbeskar/virtrigaud/internal/operation"
)

// serviceAccountNamespaceFile holds the pod's namespace.
const serviceAccountNamespaceFile = "/var/run/secrets/kubernetes.io/serviceaccount/namespace"

// fencingNamespace is the manager namespace: the pod's ServiceAccount
// namespace (read from nsFile), or flagValue outside a pod. Inside a pod a
// flagValue that names another namespace is refused: the authority objects
// and their admission policy live in the manager's own namespace.
func fencingNamespace(flagValue, nsFile string) (string, error) {
	raw, err := os.ReadFile(nsFile) // #nosec G304 -- the ServiceAccount namespace file
	if err != nil {
		if flagValue != "" && os.IsNotExist(err) {
			return flagValue, nil
		}
		return "", fmt.Errorf("read the manager namespace (set --%s outside a pod): %w", fencing.DevFencingNamespaceFlagName, err)
	}
	ns := strings.TrimSpace(string(raw))
	if ns == "" {
		return "", errors.New("the pod's ServiceAccount namespace file is empty")
	}
	if flagValue != "" && flagValue != ns {
		return "", fmt.Errorf("--%s=%s differs from the pod's namespace %s: the fencing authority lives in the manager's own namespace",
			fencing.DevFencingNamespaceFlagName, flagValue, ns)
	}
	return ns, nil
}

// fencingAPITimeout bounds every request of the fencing authority's clients
// (a hung request must not outlive a term).
const fencingAPITimeout = 10 * time.Second

// timeoutConfig copies restConfig with fencingAPITimeout.
func timeoutConfig(restConfig *rest.Config) *rest.Config {
	cfg := rest.CopyConfig(restConfig)
	cfg.Timeout = fencingAPITimeout
	return cfg
}

// newFencingLock builds the fencing election lock on the manager's Lease in
// namespace, at the install's authority generation, with a client whose
// requests time out within the renew deadline (as client-go's own lock).
//
// holdAll creates the Lease without a generation: a manager that holds every
// fencing Provider because it could not tell the install's generation leaves
// the next start unable to tell either, so the hold survives a restart.
func newFencingLock(restConfig *rest.Config, namespace string, generation uint64, holdAll bool) (*fencing.LeaseLock, error) {
	cfg := rest.CopyConfig(restConfig)
	cfg.Timeout = fencing.RenewDeadline / 2
	cs, err := kubernetes.NewForConfig(rest.AddUserAgent(cfg, "leader-election"))
	if err != nil {
		return nil, fmt.Errorf("build the leader-election client: %w", err)
	}
	host, err := os.Hostname()
	if err != nil {
		return nil, fmt.Errorf("read the hostname for the holder identity: %w", err)
	}
	return fencing.NewLeaseLock(fencing.LeaseLockConfig{
		Client: cs.CoordinationV1(), Namespace: namespace, Name: fencing.LeaderElectionID,
		Identity: host + "_" + string(uuid.NewUUID()), Generation: generation, OmitGeneration: holdAll,
		LeaseDuration: fencing.LeaseDuration,
	})
}

// fencingManagerOptions sets the leader-election options of a fencing
// manager: the custom lock, release on cancel (the manager exits as soon as
// it stops), and timing that matches the lock's term-local guard.
func fencingManagerOptions(opts *ctrl.Options, lock *fencing.LeaseLock) {
	leaseDuration, renewDeadline, retryPeriod := fencing.LeaseDuration, fencing.RenewDeadline, fencing.RetryPeriod
	opts.LeaderElectionResourceLockInterface = lock
	opts.LeaderElectionReleaseOnCancel = true
	opts.LeaseDuration = &leaseDuration
	opts.RenewDeadline = &renewDeadline
	opts.RetryPeriod = &retryPeriod
}

// managerUsername asks the API server who the manager is (a
// SelfSubjectReview needs no RBAC grant): the admission policy check
// compares the installed policy with the one built for this identity.
func managerUsername(ctx context.Context, restConfig *rest.Config) (string, error) {
	cs, err := kubernetes.NewForConfig(timeoutConfig(restConfig))
	if err != nil {
		return "", fmt.Errorf("build the client for the self review: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	review, err := cs.AuthenticationV1().SelfSubjectReviews().Create(ctx, &authenticationv1.SelfSubjectReview{},
		metav1.CreateOptions{})
	if err != nil {
		return "", fmt.Errorf("self subject review: %w", err)
	}
	if review.Status.UserInfo.Username == "" {
		return "", errors.New("the self subject review named no user")
	}
	return review.Status.UserInfo.Username, nil
}

// newFencingAuthority builds the fencing authority: authority objects read
// and written through an uncached clientset, the admission policy checked
// through reader (the manager's uncached API reader), on the external
// authority log log (nil: every fencing Provider is held, eal_unconfigured),
// with grantAnchors to verify hosts' kept log position grants, and the
// policy naming ceremonyGroup as the issuer certificate creators.
func newFencingAuthority(ctx context.Context, restConfig *rest.Config, lock *fencing.LeaseLock, reader client.Reader,
	installID []byte, hold bool, logOutageGrace time.Duration, log fencing.AuthorityLog, grantAnchors []*x509.Certificate,
	ceremonyGroup string) (*fencing.Authority, error) {
	cs, err := kubernetes.NewForConfig(timeoutConfig(restConfig))
	if err != nil {
		return nil, fmt.Errorf("build the fencing authority client: %w", err)
	}
	user, err := managerUsername(ctx, restConfig)
	if err != nil {
		return nil, err
	}
	ns, leaseName := lock.Namespace(), lock.Name()
	return fencing.NewAuthority(fencing.Config{
		Client:         cs,
		Lock:           lock,
		InstallID:      installID,
		OperatorHold:   hold,
		LogOutageGrace: logOutageGrace,
		Log:            log,
		GrantAnchors:   grantAnchors,
		PolicyCheck: func(ctx context.Context) error {
			return fencing.CheckPolicy(ctx, reader, ns, user, leaseName, ceremonyGroup)
		},
	})
}

// fencingFloors returns a as the enrolment controllers' fencing floor source,
// or nil (an untyped nil, so the controllers see none) without one.
func fencingFloors(a controller.FencingAuthority) controller.FencingFloors {
	if a == nil {
		return nil
	}
	return a
}

// fencingLeaseNamespace is the namespace of the fencing election Lease, or
// "" without the fencing authority.
func fencingLeaseNamespace(lock *fencing.LeaseLock) string {
	if lock == nil {
		return ""
	}
	return lock.Namespace()
}

// logOrNil returns l as an authority log, or an untyped nil without one (so
// the authority sees no log, not a nil *ObjectLog).
func logOrNil(l *fencing.ObjectLog) fencing.AuthorityLog {
	if l == nil {
		return nil
	}
	return l
}

// grantAnchorsOf is signer's operation-grant anchor, against which hosts'
// kept log position grants are verified (none for a signer that names no
// anchor: no host position is then taken as evidence).
func grantAnchorsOf(signer any) []*x509.Certificate {
	if a, ok := signer.(anchorSource); ok && a.Anchor() != nil {
		return []*x509.Certificate{a.Anchor()}
	}
	return nil
}

// fencingRevocationsOf returns a as the Host controllers' revocation
// recorder, or an untyped nil without one.
func fencingRevocationsOf(a *fencing.Authority) controller.FencingRevocations {
	if a == nil {
		return nil
	}
	return a
}

// restoreHooks are what the host controllers contribute to the restore
// executor, bound once they exist (they are built after the recovery
// request reconciler). Without host enrolment there is no enrolment to
// retire and no acknowledged counter.
type restoreHooks struct {
	mu       sync.Mutex
	retire   func(ctx context.Context, p fencing.ProviderRef, ids []string) error
	evidence fencing.HostEvidence
}

// bind sets the host enrolment controller's retirement and the host
// ledger's evidence (either may be nil).
func (h *restoreHooks) bind(retire func(ctx context.Context, p fencing.ProviderRef, ids []string) error, evidence fencing.HostEvidence) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.retire, h.evidence = retire, evidence
}

// RetireEnrolments retires ids on p's Hosts through the host enrolment
// controller (nothing to retire without one).
func (h *restoreHooks) RetireEnrolments(ctx context.Context, p fencing.ProviderRef, ids []string) error {
	h.mu.Lock()
	f := h.retire
	h.mu.Unlock()
	if f == nil {
		return nil
	}
	return f(ctx, p, ids)
}

// HighestAckedCounter implements fencing.HostEvidence through the host
// ledger (0 without one).
func (h *restoreHooks) HighestAckedCounter(ctx context.Context, providerUID string) (uint64, error) {
	h.mu.Lock()
	e := h.evidence
	h.mu.Unlock()
	if e == nil {
		return 0, nil
	}
	return e.HighestAckedCounter(ctx, providerUID)
}

// grantGated is a signer that asks a gate before it moves its grant key to a
// generation or signs at one (the custody signer).
type grantGated interface {
	SetGrantGate(gate func(g uint64) error)
}

// gateGrants makes signer ask authority before every grant key move and
// signature, when it can (the custody signer): no grant key is used at or
// above an open generation batch's generation. It reports whether it did.
func gateGrants(signer any, authority *fencing.Authority) bool {
	gs, ok := signer.(grantGated)
	if !ok || authority == nil {
		return false
	}
	gs.SetGrantGate(authority.CheckGrantGeneration)
	return true
}

// generationSigner is a signer that can run at an older generation than the
// highest its custody holds (the custody signer).
type generationSigner interface {
	UseGeneration(ctx context.Context, g uint64) error
}

// leaseGeneration reads the install's authority generation from the fencing
// Lease in namespace (ok false when there is no Lease or no generation on
// it).
func leaseGeneration(ctx context.Context, restConfig *rest.Config, namespace string) (uint64, bool, error) {
	cs, err := kubernetes.NewForConfig(timeoutConfig(restConfig))
	if err != nil {
		return 0, false, fmt.Errorf("build the Lease client: %w", err)
	}
	return leaseGenerationFrom(ctx, cs.CoordinationV1(), namespace)
}

// leaseGenerationFrom reads the install's authority generation from the
// fencing Lease through leases; ok false when there is no Lease or no
// generation on it.
func leaseGenerationFrom(ctx context.Context, leases coordinationv1client.LeasesGetter, namespace string) (uint64, bool, error) {
	lease, err := leases.Leases(namespace).Get(ctx, fencing.LeaderElectionID, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("read the fencing Lease: %w", err)
	}
	raw, ok := lease.Annotations[fencing.GenerationAnnotation]
	if !ok {
		return 0, false, nil
	}
	g, err := strconv.ParseUint(raw, 10, 64)
	if err != nil {
		return 0, false, fmt.Errorf("the fencing Lease's generation %q is not a number", raw)
	}
	return g, true, nil
}

// heldGenerationsSource is a signer whose custody lists the generations it
// holds (the custody signer).
type heldGenerationsSource interface {
	HeldGenerations(ctx context.Context) ([]uint64, error)
}

// Retries of the start-time Lease read.
const (
	// leaseReadAttempts bounds them.
	leaseReadAttempts = 6
	// leaseReadBackoff is the first wait; it doubles.
	leaseReadBackoff = time.Second
)

// startGeneration decides the generation the manager starts at, failing
// closed. It reads the install's generation from the fencing Lease (retried
// with back-off; a read that keeps failing is an error, and the manager
// exits). With a generation there, the signer runs at it (a restore ceremony
// may be in progress: nothing may be signed under the new generation before
// its records are written); a signer that cannot, or a custody without it,
// is an error. Without one (no Lease yet, or none on it), a custody that
// holds one generation is used; one that holds several is ambiguous: the
// signer runs at the lowest and hold reports that every fencing Provider
// must be held, never the highest picked.
func startGeneration(ctx context.Context, restConfig *rest.Config, namespace string, signer any,
	current uint64) (uint64, bool, error) {
	read := func() (uint64, bool, error) { return leaseGeneration(ctx, restConfig, namespace) }
	return decideStartGeneration(ctx, read, signer, current, leaseReadBackoff)
}

// decideStartGeneration is startGeneration with the Lease read read and the
// first back-off wait.
func decideStartGeneration(ctx context.Context, read func() (uint64, bool, error), signer any, current uint64,
	wait time.Duration) (uint64, bool, error) {
	var g uint64
	var ok bool
	var err error
	for attempt := 0; attempt < leaseReadAttempts; attempt++ {
		if g, ok, err = read(); err == nil {
			break
		}
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return 0, false, ctx.Err()
		case <-t.C:
		}
		wait *= 2
	}
	if err != nil {
		return 0, false, fmt.Errorf("read the install's authority generation from the fencing Lease: %w", err)
	}
	gs, canMove := signer.(generationSigner)
	if !ok {
		hs, canList := signer.(heldGenerationsSource)
		if !canList {
			return current, false, nil
		}
		held, err := hs.HeldGenerations(ctx)
		if err != nil {
			return 0, false, fmt.Errorf("list the custody's generations: %w", err)
		}
		if len(held) <= 1 {
			return current, false, nil
		}
		lowest := slices.Min(held)
		if canMove && lowest != current {
			if err := gs.UseGeneration(ctx, lowest); err != nil {
				return 0, false, fmt.Errorf("run the custody signer at generation %d: %w", lowest, err)
			}
		}
		setupLog.Info("WARNING: the fencing Lease names no authority generation and the custody holds several; every "+
			"fencing Provider is held", "held", held)
		return lowest, true, nil
	}
	if g == current {
		return current, false, nil
	}
	if !canMove {
		return 0, false, fmt.Errorf("the fencing Lease names authority generation %d, the signer runs at %d and cannot move", g, current)
	}
	if err := gs.UseGeneration(ctx, g); err != nil {
		return 0, false, fmt.Errorf("run the custody signer at the install's authority generation %d: %w", g, err)
	}
	setupLog.Info("The custody signer runs at the install's authority generation (a restore ceremony may be in progress)",
		"generation", g, "highestHeld", current)
	return g, false, nil
}

// newRestoreExecutor builds the authority restore executor when the custody
// can move to a new generation and an authority log is configured; nil
// otherwise (approved restore requests then stay Approved).
func newRestoreExecutor(authority *fencing.Authority, log *fencing.ObjectLog, signer any, installID []byte,
	hooks *restoreHooks) *fencing.RestoreExecutor {
	custody, ok := signer.(fencing.RestoreCustody)
	anchors, okA := signer.(anchorSource)
	td, okT := signer.(trustDomainSource)
	if !ok || !okA || !okT || log == nil || anchors.Anchor() == nil {
		setupLog.Info("Approved authority restore requests are not carried out: the executor needs the custody signer and an " +
			"external authority log")
		return nil
	}
	return &fencing.RestoreExecutor{
		Authority: authority, Surveyor: log, Custody: custody,
		Issuers:          fencing.IssuerVerifier{Anchors: []*x509.Certificate{anchors.Anchor()}, TrustDomain: td.TrustDomain(), InstallID: installID},
		HostEvidence:     hooks,
		RetireEnrolments: hooks.RetireEnrolments,
	}
}

// newGenerationDriver builds the attestation of every host at a new
// authority generation after a restore ceremony and makes it the executor's
// (nil without an executor: no ceremony completes).
func newGenerationDriver(c client.Client, authority *fencing.Authority, log *fencing.ObjectLog,
	executor *fencing.RestoreExecutor) *fencing.GenerationDriver {
	if executor == nil || authority == nil || log == nil {
		return nil
	}
	d := &fencing.GenerationDriver{Client: c, Authority: authority, Records: log}
	executor.Attestation = d
	return d
}

// newHostActionExecutor builds the host action executor when an authority
// log is configured (nil otherwise: approved host actions then stay
// Approved until they expire).
func newHostActionExecutor(c client.Client, authority *fencing.Authority, log *fencing.ObjectLog) *fencing.HostActionExecutor {
	if authority == nil || log == nil {
		setupLog.Info("Approved host actions are not carried out: the executor needs an external authority log")
		return nil
	}
	return &fencing.HostActionExecutor{Authority: authority, Records: log, Client: c}
}

// setupRecoveryRequests registers the fencing recovery request reconciler
// (development builds with the fencing authority) when the recovery request
// CRDs are served, with the restore executor when there is one. Without
// the CRDs it logs and registers nothing: no request can exist, so none is
// acted on.
func setupRecoveryRequests(mgr ctrl.Manager, restConfig *rest.Config, authority *fencing.Authority, installID []byte,
	maxPending int, executor *fencing.RestoreExecutor, reset *fencing.ResetExecutor, hostActions *fencing.HostActionExecutor) error {
	gk := schema.GroupKind{Group: infrav1alpha1.GroupVersion.Group, Kind: "FencingRecoveryRequest"}
	if _, err := mgr.GetRESTMapper().RESTMapping(gk, infrav1alpha1.GroupVersion.Version); err != nil {
		if meta.IsNoMatchError(err) {
			setupLog.Info("The fencing recovery request CRDs are not installed; recovery requests are not evaluated")
			return nil
		}
		return fmt.Errorf("look up the fencing recovery request kind: %w", err)
	}
	cs, err := kubernetes.NewForConfig(timeoutConfig(restConfig))
	if err != nil {
		return fmt.Errorf("build the SubjectAccessReview client: %w", err)
	}
	return (&fencing.RecoveryReconciler{
		Client:    mgr.GetClient(),
		APIReader: mgr.GetAPIReader(),
		SAR:       cs.AuthorizationV1().SubjectAccessReviews(),
		Log:       authority,
		InstallID: installID,
		Profile:   fencing.RecoveryProfileStandard,
		Recorder:  mgr.GetEventRecorderFor("fencing-recovery-controller"),
		Restore:   executor,
		Reset:     reset,

		HostActions: hostActions,

		MaxPendingPerNamespace: maxPending,
	}).SetupWithManager(mgr)
}

// newResetExecutor builds the clock-floor reset executor when a reset custody
// is configured (nil otherwise: approved clock_floor_reset requests then stay
// Approved until they expire): the restore executor's machinery, the host
// side of the reset (the RESET challenge and the RESET grant, minted by the
// reset custody and verified at the host), the authority log's reset
// records and the authenticated time sources. The time proof sources are
// given to the time synchronisation of hosts in clock probation.
func newResetExecutor(restore *fencing.RestoreExecutor, log *fencing.ObjectLog, f fencing.ResetFlags,
	answers *controller.HostAnswers, reader client.Reader, providers controller.ProviderResolver) (*fencing.ResetExecutor, error) {
	if f.IssuerFile == "" {
		setupLog.Info("Approved clock-floor reset requests are not carried out: no reset custody is configured (--" +
			fencing.DevResetIssuerFileFlagName + ")")
		return nil, nil
	}
	if restore == nil || log == nil || answers == nil {
		setupLog.Info("Approved clock-floor reset requests are not carried out: the reset needs the restore executor, an " +
			"external authority log and signed host answers")
		return nil, nil
	}
	signer, err := operation.LoadResetSigner(f.IssuerFile)
	if err != nil {
		return nil, fmt.Errorf("--%s: %w", fencing.DevResetIssuerFileFlagName, err)
	}
	resetSources, proofSources, err := f.LoadTimeSources()
	if err != nil {
		return nil, err
	}
	sources := make([]fencing.ResetTimeSource, 0, len(resetSources))
	for _, s := range resetSources {
		sources = append(sources, s)
	}
	for _, s := range proofSources {
		answers.TimeProvers = append(answers.TimeProvers, s)
	}
	if f.SingleTimeSource {
		setupLog.Info("WARNING: a single reset time source is accepted (--" + fencing.DevResetSingleTimeSourceFlagName +
			"): it alone sets every reset floor; development and test installs only")
	}
	return &fencing.ResetExecutor{Restore: restore, Records: log, TimeSources: sources, AllowSingleTimeSource: f.SingleTimeSource,
		Hosts: &controller.HostResets{Answers: answers, Reader: reader, Providers: providers, Signer: signer}}, nil
}
