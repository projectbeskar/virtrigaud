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
	"strings"
	"time"

	authenticationv1 "k8s.io/api/authentication/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	infrav1alpha1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1alpha1"
	"github.com/projectbeskar/virtrigaud/internal/controller"
	"github.com/projectbeskar/virtrigaud/internal/fencing"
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
func newFencingLock(restConfig *rest.Config, namespace string, generation uint64) (*fencing.LeaseLock, error) {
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
		Identity: host + "_" + string(uuid.NewUUID()), Generation: generation, LeaseDuration: fencing.LeaseDuration,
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

// setupRecoveryRequests registers the fencing recovery request reconciler
// (development builds with the fencing authority) when the recovery request
// CRDs are served. Without them it logs and registers nothing: no request
// can exist, so none is acted on.
func setupRecoveryRequests(mgr ctrl.Manager, restConfig *rest.Config, authority *fencing.Authority, installID []byte,
	maxPending int) error {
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

		MaxPendingPerNamespace: maxPending,
	}).SetupWithManager(mgr)
}
