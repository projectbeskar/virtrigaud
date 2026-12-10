//go:build virtrigaud_dev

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
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/client"

	infrav1alpha1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1alpha1"
	infrav1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/cmd/internal/cliclient"
	"github.com/projectbeskar/virtrigaud/internal/fencing"
	"github.com/projectbeskar/virtrigaud/internal/operation/custody"
	"github.com/projectbeskar/virtrigaud/internal/operation/grantverify"
)

// vrtg authority certify-issuer (development builds only) is the ceremony
// principal's step of a restore: after the manager has proposed generation g
// on an approved request (status.generation.proposed), a person holding the
// trust anchor's key reads and checks everything the certification rests on
// with their own credentials, and only on explicit confirmation signs g's
// issuer certificate with the anchor, writes the issuer key into the custody
// Secret (the Secret-minimum custody) and the certificate into the issuer
// ConfigMap the manager verifies.

// Flags of vrtg authority certify-issuer.
const (
	flagManagerNamespace = "manager-namespace"
	flagCustodySecret    = "custody-secret"
	flagAnchorKeyFile    = "anchor-key-file"
	flagYes              = "yes"
	flagExpectSpecDigest = "expect-spec-digest"
	flagIssuerValidity   = "issuer-validity"
	flagProfile          = "profile"
	flagLogBucket        = "log-s3-bucket"
	flagLogEndpoint      = "log-s3-endpoint"
	flagLogRegion        = "log-s3-region"
	flagLogPathStyle     = "log-s3-path-style"
	flagLogPrefix        = "log-prefix"
	flagLogCredentials   = "log-credentials-dir"
)

// defaultIssuerValidity is how long a certified issuer is valid by default.
const defaultIssuerValidity = 365 * 24 * time.Hour

// issuerBackdate backdates an issuer's notBefore against clock skew.
const issuerBackdate = 5 * time.Minute

// errCertify is wrapped by every refusal of certify-issuer.
var errCertify = errors.New("certify-issuer refused")

// certifyOptions are certify-issuer's flags.
type certifyOptions struct {
	request          string
	managerNamespace string
	custodySecret    string
	anchorKeyFile    string
	yes              bool
	expectSpecDigest string
	validity         time.Duration
	profile          string
	log              fencing.LogFlags
}

// recordReader reads a Provider's authority log, verified, without writing
// (fencing.ObjectLog.ReadRecords).
type recordReader interface {
	ReadRecords(ctx context.Context, providerUID string) ([]fencing.LogRecord, error)
}

// custodySource is a source of issuer keys and certificates for a new
// generation: the Secret minimum (an anchor key file and the custody
// Secret). Other custodies (a KMS or HSM key, created only by the ceremony
// principal) implement the same steps.
type custodySource interface {
	// Anchor is the authority anchor certificate.
	Anchor() *x509.Certificate
	// Authority is the trust domain and install id the issuers name.
	Authority() (string, []byte)
	// Existing returns generation g's issuer certificate (PEM) when the
	// custody already holds it (a resumed run), after checking that its key
	// matches.
	Existing(ctx context.Context, g uint64) ([]byte, bool, error)
	// Certify creates generation g's issuer key and certificate, valid for
	// [notBefore, notAfter], signed by the anchor, and stores the key; it
	// returns the certificate (PEM).
	Certify(ctx context.Context, g uint64, notBefore, notAfter time.Time) ([]byte, error)
}

// certifyEnv is what certify-issuer acts through.
type certifyEnv struct {
	// c reads requests, approvals, Providers and ConfigMaps and creates
	// the issuer ConfigMap, with the user's own credentials.
	c client.Client
	// sar asks the authorizer, with the user's own credentials.
	sar fencing.SubjectAccessReviewer
	// custody is the issuer custody.
	custody custodySource
	// logs builds the authority log reader for the install.
	logs func(trustDomain string, installID []byte, anchor *x509.Certificate) (recordReader, error)
	// now reads the clock.
	now func() time.Time
	// in is where the confirmation is read; out is where the summary goes.
	in  io.Reader
	out io.Writer
}

// devCommands returns the development-only commands.
func (o *options) devCommands() []*cobra.Command { return []*cobra.Command{o.newAuthorityCmd()} }

// newAuthorityCmd builds vrtg authority.
func (o *options) newAuthorityCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "authority",
		Short: "Fencing authority ceremonies (development builds only)",
	}
	co := &certifyOptions{}
	certify := &cobra.Command{
		Use:   "certify-issuer",
		Short: "Certify the proposed authority generation's issuer for a fencing recovery request",
		Long: "Reads a fencing recovery request whose status proposes a new authority generation, shows and checks " +
			"everything the certification rests on (the request, its approvals, the authorisation of every person with " +
			"your own credentials, the authority log of every covered Provider, the certified generations), and on " +
			"confirmation signs the generation's issuer certificate with the authority anchor, writes the issuer key " +
			"into the custody Secret and the certificate into the issuer ConfigMap.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error { return o.certifyIssuer(cmd, co) },
	}
	f := certify.Flags()
	f.StringVar(&co.request, flagRequest, "", "The recovery request, as <namespace>/<name>")
	f.StringVar(&co.managerNamespace, flagManagerNamespace, "", "The manager namespace (where the issuer ConfigMap is created)")
	f.StringVar(&co.custodySecret, flagCustodySecret, "", "The custody Secret, as <namespace>/<name> (Secret-minimum custody)")
	f.StringVar(&co.anchorKeyFile, flagAnchorKeyFile, "", "The authority anchor's PEM PKCS#8 key file (mode 0600 or stricter)")
	f.BoolVar(&co.yes, flagYes, false, "Do not ask for confirmation; needs --"+flagExpectSpecDigest)
	f.StringVar(&co.expectSpecDigest, flagExpectSpecDigest, "", "The spec digest the request must have")
	f.DurationVar(&co.validity, flagIssuerValidity, defaultIssuerValidity, "How long the certified issuer is valid")
	f.StringVar(&co.profile, flagProfile, string(fencing.RecoveryProfileStandard), "The recovery profile (standard or regulated)")
	f.StringVar(&co.log.Bucket, flagLogBucket, "", "Bucket of the external authority log")
	f.StringVar(&co.log.Endpoint, flagLogEndpoint, "", "S3 endpoint URL of the external authority log (empty: AWS)")
	f.StringVar(&co.log.Region, flagLogRegion, "", "Region of the external authority log's bucket")
	f.BoolVar(&co.log.PathStyle, flagLogPathStyle, false, "Use path-style addressing for the external authority log")
	f.StringVar(&co.log.Prefix, flagLogPrefix, fencing.DefaultLogPrefix, "Key prefix of the install's authority logs")
	f.StringVar(&co.log.CredentialsDir, flagLogCredentials, "", "Directory holding read credentials for the log's store "+
		"(files "+fencing.LogCredentialAccessKeyFile+" and "+fencing.LogCredentialSecretKeyFile+"); empty: the environment's identity")
	cmd.AddCommand(certify)
	return cmd
}

// certifyIssuer wires certify-issuer to the cluster, the custody Secret and
// the log store, and runs it.
func (o *options) certifyIssuer(cmd *cobra.Command, co *certifyOptions) error {
	if err := co.check(); err != nil {
		return err
	}
	ctx, cancel := o.newContext(cmd)
	defer cancel()
	cfg, err := cliclient.RESTConfig(o.kubeconfig)
	if err != nil {
		return err
	}
	scheme, err := cliclient.NewScheme()
	if err != nil {
		return err
	}
	if err := infrav1alpha1.AddToScheme(scheme); err != nil {
		return fmt.Errorf("add infra.virtrigaud.io/v1alpha1 types to scheme: %w", err)
	}
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		return fmt.Errorf("create Kubernetes client: %w", err)
	}
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return fmt.Errorf("create Kubernetes clientset: %w", err)
	}
	key, err := readAnchorKey(co.anchorKeyFile)
	if err != nil {
		return err
	}
	ns, name, err := splitRef(co.custodySecret, flagCustodySecret)
	if err != nil {
		return err
	}
	cust, err := loadSecretCustody(ctx, c, ns, name, key)
	if err != nil {
		return err
	}
	env := certifyEnv{
		c: c, sar: cs.AuthorizationV1().SubjectAccessReviews(), custody: cust, now: time.Now,
		in: cmd.InOrStdin(), out: cmd.OutOrStdout(),
		logs: func(trustDomain string, installID []byte, anchor *x509.Certificate) (recordReader, error) {
			return newLogReader(co.log, trustDomain, installID, anchor)
		},
	}
	return runCertifyIssuer(ctx, env, *co)
}

// check refuses missing or contradictory flags.
func (co certifyOptions) check() error {
	switch {
	case co.request == "" || co.managerNamespace == "" || co.custodySecret == "" || co.anchorKeyFile == "":
		return fmt.Errorf("%w: --%s, --%s, --%s and --%s are required", errCertify, flagRequest, flagManagerNamespace,
			flagCustodySecret, flagAnchorKeyFile)
	case co.log.Bucket == "":
		return fmt.Errorf("%w: --%s is required: the tool reads the authority log itself", errCertify, flagLogBucket)
	case co.yes && co.expectSpecDigest == "":
		return fmt.Errorf("%w: --%s needs --%s", errCertify, flagYes, flagExpectSpecDigest)
	case co.validity <= issuerBackdate:
		return fmt.Errorf("%w: --%s must exceed %s", errCertify, flagIssuerValidity, issuerBackdate)
	case co.profile != string(fencing.RecoveryProfileStandard) && co.profile != string(fencing.RecoveryProfileRegulated):
		return fmt.Errorf("%w: --%s must be standard or regulated", errCertify, flagProfile)
	}
	return nil
}

// splitRef splits <namespace>/<name>.
func splitRef(s, flag string) (string, string, error) {
	ns, name, ok := strings.Cut(s, "/")
	if !ok || ns == "" || name == "" || strings.Contains(name, "/") {
		return "", "", fmt.Errorf("%w: --%s must be <namespace>/<name>", errCertify, flag)
	}
	return ns, name, nil
}

// newLogReader builds the read-only authority log reader from the flags.
func newLogReader(f fencing.LogFlags, trustDomain string, installID []byte, anchor *x509.Certificate) (recordReader, error) {
	cfg := fencing.S3LogStoreConfig{Endpoint: f.Endpoint, Bucket: f.Bucket, Region: f.Region, UsePathStyle: f.PathStyle}
	if f.CredentialsDir != "" {
		id, secret, err := fencing.ReadLogCredentials(f.CredentialsDir)
		if err != nil {
			return nil, err
		}
		cfg.AccessKeyID, cfg.SecretAccessKey = id, secret
	}
	store, err := fencing.NewS3LogStore(cfg, f.Prefix)
	if err != nil {
		return nil, err
	}
	return fencing.NewObjectLog(fencing.ObjectLogConfig{Store: store, Prefix: f.Prefix, InstallID: installID, TrustDomain: trustDomain,
		Anchors: []*x509.Certificate{anchor}, ReadOnly: true})
}

// readAnchorKey reads the anchor's key file, which must give nobody but its
// owner any access. The key never appears in an error or the output.
func readAnchorKey(path string) (*ecdsa.PrivateKey, error) {
	if runtime.GOOS != "windows" {
		fi, err := os.Stat(path)
		if err != nil {
			return nil, fmt.Errorf("stat the anchor key file: %w", err)
		}
		if perm := fi.Mode().Perm(); perm&0o077 != 0 {
			return nil, fmt.Errorf("%w: the anchor key file has mode %#o; use 0600 or stricter", errCertify, perm)
		}
	}
	raw, err := os.ReadFile(path) // #nosec G304 -- the operator-chosen anchor key file
	if err != nil {
		return nil, fmt.Errorf("read the anchor key file: %w", err)
	}
	key, err := custody.DecodeKey(raw)
	if err != nil {
		return nil, fmt.Errorf("%w: the anchor key file: %w", errCertify, err)
	}
	return key, nil
}

// secretCustody is the Secret-minimum custody: the anchor key (held by the
// person running the tool) and the custody Secret, which holds the anchor
// certificate and every generation's issuer certificate and key and is
// mounted only into the signer sidecar.
type secretCustody struct {
	c           client.Client
	namespace   string
	name        string
	anchorCert  *x509.Certificate
	anchorKey   *ecdsa.PrivateKey
	trustDomain string
	installID   []byte
}

var _ custodySource = (*secretCustody)(nil)

// loadSecretCustody reads the custody Secret: its anchor certificate must
// match key, and its issuers must name one trust domain and install.
func loadSecretCustody(ctx context.Context, c client.Client, namespace, name string, key *ecdsa.PrivateKey) (*secretCustody, error) {
	s := &corev1.Secret{}
	if err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, s); err != nil {
		return nil, fmt.Errorf("read the custody Secret %s/%s: %w", namespace, name, err)
	}
	anchor, err := fencing.ParseIssuerCertPEM(s.Data[custody.FileAnchor])
	if err != nil {
		return nil, fmt.Errorf("%w: the custody Secret's %s: %w", errCertify, custody.FileAnchor, err)
	}
	pub, ok := anchor.PublicKey.(*ecdsa.PublicKey)
	if !ok || !pub.Equal(&key.PublicKey) {
		return nil, fmt.Errorf("%w: the anchor key does not match the custody Secret's anchor certificate", errCertify)
	}
	sc := &secretCustody{c: c, namespace: namespace, name: name, anchorCert: anchor, anchorKey: key}
	for k, v := range s.Data {
		if !strings.HasPrefix(k, "issuer-g") || !strings.HasSuffix(k, ".crt") {
			continue
		}
		cert, err := fencing.ParseIssuerCertPEM(v)
		if err != nil {
			return nil, fmt.Errorf("%w: the custody Secret's %s: %w", errCertify, k, err)
		}
		n, err := grantverify.CertAuthorityName(cert, "")
		if err != nil {
			return nil, fmt.Errorf("%w: the custody Secret's %s names no authority", errCertify, k)
		}
		if sc.installID == nil {
			sc.trustDomain, sc.installID = n.TrustDomain, n.InstallID
		} else if n.TrustDomain != sc.trustDomain || string(n.InstallID) != string(sc.installID) {
			return nil, fmt.Errorf("%w: the custody Secret's issuers name more than one authority", errCertify)
		}
	}
	if sc.installID == nil {
		return nil, fmt.Errorf("%w: the custody Secret holds no issuer (the install's first generation is issued offline)", errCertify)
	}
	return sc, nil
}

// Anchor implements custodySource.
func (s *secretCustody) Anchor() *x509.Certificate { return s.anchorCert }

// Authority implements custodySource.
func (s *secretCustody) Authority() (string, []byte) { return s.trustDomain, s.installID }

// Existing implements custodySource.
func (s *secretCustody) Existing(ctx context.Context, g uint64) ([]byte, bool, error) {
	sec := &corev1.Secret{}
	if err := s.c.Get(ctx, client.ObjectKey{Namespace: s.namespace, Name: s.name}, sec); err != nil {
		return nil, false, fmt.Errorf("read the custody Secret: %w", err)
	}
	certPEM, haveCert := sec.Data[custody.IssuerCertFile(g)]
	keyPEM, haveKey := sec.Data[custody.IssuerKeyFile(g)]
	if !haveCert && !haveKey {
		return nil, false, nil
	}
	if !haveCert || !haveKey {
		return nil, false, fmt.Errorf("%w: the custody Secret holds half of generation %d's issuer", errCertify, g)
	}
	cert, err := fencing.ParseIssuerCertPEM(certPEM)
	if err != nil {
		return nil, false, err
	}
	key, err := custody.DecodeKey(keyPEM)
	if err != nil {
		return nil, false, fmt.Errorf("%w: generation %d's issuer key: %w", errCertify, g, err)
	}
	pub, ok := cert.PublicKey.(*ecdsa.PublicKey)
	if !ok || !pub.Equal(&key.PublicKey) {
		return nil, false, fmt.Errorf("%w: generation %d's issuer key does not match its certificate", errCertify, g)
	}
	return certPEM, true, nil
}

// Certify implements custodySource: the issuer key is drawn here, signed
// under the anchor, and written into the custody Secret with an optimistic
// update (the Secret as read).
func (s *secretCustody) Certify(ctx context.Context, g uint64, notBefore, notAfter time.Time) ([]byte, error) {
	certPEM, keyPEM, err := custody.IssueGeneration(s.anchorCert, s.anchorKey, s.trustDomain, s.installID, g, notBefore, notAfter)
	if err != nil {
		return nil, err
	}
	sec := &corev1.Secret{}
	if err := s.c.Get(ctx, client.ObjectKey{Namespace: s.namespace, Name: s.name}, sec); err != nil {
		return nil, fmt.Errorf("read the custody Secret: %w", err)
	}
	if _, ok := sec.Data[custody.IssuerCertFile(g)]; ok {
		return nil, fmt.Errorf("%w: the custody Secret already holds generation %d's issuer", errCertify, g)
	}
	if sec.Data == nil {
		sec.Data = map[string][]byte{}
	}
	sec.Data[custody.IssuerCertFile(g)] = certPEM
	sec.Data[custody.IssuerKeyFile(g)] = keyPEM
	if err := s.c.Update(ctx, sec); err != nil {
		return nil, fmt.Errorf("write generation %d's issuer into the custody Secret: %w", g, err)
	}
	return certPEM, nil
}

// coveredProvider is a Provider the request covers.
type coveredProvider struct {
	namespace, name, uid string
}

// runCertifyIssuer is certify-issuer: it reads and shows, checks (failing
// closed), asks, then certifies.
func runCertifyIssuer(ctx context.Context, env certifyEnv, co certifyOptions) error {
	w := &errWriter{w: env.out}
	ns, name, err := splitRef(co.request, flagRequest)
	if err != nil {
		return err
	}
	req := &infrav1alpha1.FencingRecoveryRequest{}
	if err := env.c.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, req); err != nil {
		return fmt.Errorf("read FencingRecoveryRequest %s/%s: %w", ns, name, err)
	}
	digest, err := fencing.SpecDigest(req.Spec)
	if err != nil {
		return err
	}
	w.printf("Request:          %s/%s (uid %s)\n", ns, name, req.UID)
	w.printf("Action:           %s\n", req.Spec.Action)
	w.printf("Spec digest:      %s\n", digest)
	w.printf("Reason:           %s\n", req.Spec.Reason)
	w.printf("Ticket:           %s\n", req.Spec.Ticket)
	w.printf("Not after:        %s\n", req.Spec.NotAfter.UTC().Format(time.RFC3339))
	w.printf("Phase (status):   %s\n", req.Status.Phase)
	if co.expectSpecDigest != "" && co.expectSpecDigest != digest {
		return fmt.Errorf("%w: the request's spec digest is %s, not the expected %s", errCertify, digest, co.expectSpecDigest)
	}
	if req.Status.SpecDigest != "" && req.Status.SpecDigest != digest {
		return fmt.Errorf("%w: the manager published spec digest %s, this tool computes %s", errCertify, req.Status.SpecDigest, digest)
	}
	if !req.Spec.Action.GenerationBumping() {
		return fmt.Errorf("%w: %s does not advance the authority generation", errCertify, req.Spec.Action)
	}
	if !env.now().Before(req.Spec.NotAfter.Time) {
		return fmt.Errorf("%w: the request expired", errCertify)
	}
	gs := req.Status.Generation
	if gs == nil || gs.Proposed < 1 {
		return fmt.Errorf("%w: the manager proposes no generation (status.generation.proposed) on this request", errCertify)
	}
	g := uint64(gs.Proposed)
	w.printf("Proposed g:       %d\n", g)

	providers, err := certifyProviders(ctx, env, req)
	if err != nil {
		return err
	}
	for _, p := range providers {
		w.printf("Covered Provider: %s/%s (uid %s)\n", p.namespace, p.name, p.uid)
	}
	if err := checkPeople(ctx, env, w, req, digest, providers, fencing.RecoveryProfile(co.profile)); err != nil {
		return err
	}

	td, installID := env.custody.Authority()
	anchor := env.custody.Anchor()
	logs, err := env.logs(td, installID, anchor)
	if err != nil {
		return err
	}
	base, logged, err := checkLogs(ctx, w, logs, req, digest, providers)
	if err != nil {
		return err
	}
	certified, err := certifiedIssuers(ctx, env, w, co.managerNamespace, td, installID, anchor, g)
	if err != nil {
		return err
	}
	res := fencing.CertifiedGenerations(fencing.IssuerRecordInput{Base: base, Certificates: certified, Logged: logged})
	w.printf("Highest certified generation: %d (generation in force %d)\n", res.MaxCertified, base)
	for _, a := range res.Anomalies {
		w.printf("  IGNORED generation %d: %s\n", a.Generation, a.Reason)
	}
	if err := fencing.CheckProposedGeneration(g, res); err != nil {
		return fmt.Errorf("%w: %w", errCertify, err)
	}
	if g == res.MaxCertified+1 {
		w.printf("Proposed g is the next generation: every restored head was verified current.\n")
	} else {
		w.printf("Proposed g takes the margin (%d above the highest certified): a restored head was NOT verified current.\n",
			g-res.MaxCertified)
	}
	if w.err != nil {
		return w.err
	}

	existing, resumed, err := env.custody.Existing(ctx, g)
	if err != nil {
		return err
	}
	if resumed {
		w.printf("The custody already holds generation %d's issuer (a resumed run); it is checked and reused.\n", g)
	}
	if !co.yes {
		if err := confirm(env, w, g); err != nil {
			return err
		}
	}
	now := env.now()
	certPEM := existing
	if !resumed {
		if certPEM, err = env.custody.Certify(ctx, g, now.Add(-issuerBackdate), now.Add(co.validity)); err != nil {
			return err
		}
	}
	cert, err := fencing.ParseIssuerCertPEM(certPEM)
	if err != nil {
		return err
	}
	ic, err := fencing.VerifyIssuerCertificate(cert, []*x509.Certificate{anchor}, td, installID, g, now)
	if err != nil {
		return fmt.Errorf("%w: the issuer certificate does not verify: %w", errCertify, err)
	}
	cm := fencing.IssuerConfigMap(co.managerNamespace, g, certPEM, string(req.UID), digest)
	if err := env.c.Create(ctx, cm); err != nil {
		return fmt.Errorf("create the issuer ConfigMap %s/%s: %w", co.managerNamespace, cm.Name, err)
	}
	w.printf("Certified generation %d: issuer certificate digest %s, ConfigMap %s/%s.\n", g, ic.Digest, co.managerNamespace,
		cm.Name)
	w.printf("Restart the authority signer so that it loads the new issuer; the manager verifies the certificate itself.\n")
	return w.err
}

// certifyProviders resolves every Provider the request covers and checks
// its uid.
func certifyProviders(ctx context.Context, env certifyEnv, req *infrav1alpha1.FencingRecoveryRequest) ([]coveredProvider, error) {
	want := []coveredProvider{{namespace: req.Namespace, name: req.Spec.ProviderRef.Name, uid: req.Spec.ProviderUID}}
	for _, ap := range req.Spec.AdditionalProviders {
		want = append(want, coveredProvider{namespace: ap.Namespace, name: ap.Name, uid: ap.UID})
	}
	for _, p := range want {
		pr := &infrav1beta1.Provider{}
		if err := env.c.Get(ctx, client.ObjectKey{Namespace: p.namespace, Name: p.name}, pr); err != nil {
			return nil, fmt.Errorf("read Provider %s/%s: %w", p.namespace, p.name, err)
		}
		if string(pr.UID) != p.uid {
			return nil, fmt.Errorf("%w: Provider %s/%s has uid %s, the request names %s", errCertify, p.namespace, p.name, pr.UID, p.uid)
		}
	}
	return want, nil
}

// checkPeople shows the sealed requester and the approvals, and asks the
// authorizer again, with the user's own credentials, whether the requester
// may ask for the action and each approver may approve on every covered
// Provider. It fails closed: a review that cannot be made (the user may not
// review), an undecided one, a denial of the requester, a counted
// rejection, or too few distinct authorised approvers refuses.
func checkPeople(ctx context.Context, env certifyEnv, w *errWriter, req *infrav1alpha1.FencingRecoveryRequest, digest string,
	providers []coveredProvider, profile fencing.RecoveryProfile) error {
	w.printf("Requester:        %s (uid %q, groups %s)\n", req.Spec.Requester.Username, req.Spec.Requester.UID,
		strings.Join(req.Spec.Requester.Groups, ","))
	for _, p := range providers {
		ok, err := fencing.RecoveryAuthorised(ctx, env.sar, req.Spec.Requester, string(req.Spec.Action), p.namespace, p.name)
		if err != nil {
			return fmt.Errorf("%w: the requester's authorisation could not be checked with your credentials: %w", errCertify, err)
		}
		if !ok {
			return fmt.Errorf("%w: the requester may not %s Provider %s/%s", errCertify, req.Spec.Action, p.namespace, p.name)
		}
	}
	list := &infrav1alpha1.FencingRecoveryApprovalList{}
	if err := env.c.List(ctx, list, client.InNamespace(req.Namespace)); err != nil {
		return fmt.Errorf("list approvals: %w", err)
	}
	counted := []infrav1alpha1.RecoveryIdentity{req.Spec.Requester}
	for i := range list.Items {
		a := &list.Items[i]
		if a.Spec.RequestRef.UID != string(req.UID) {
			continue
		}
		reason := ""
		switch {
		case a.DeletionTimestamp != nil:
			reason = "being deleted"
		case a.Spec.SpecDigest != digest:
			reason = "names another spec digest"
		case strings.HasPrefix(a.Spec.Approver.Username, fencing.SystemUserPrefix):
			reason = "a system identity"
		case slices.Contains(a.Spec.Approver.Groups, fencing.SystemMastersGroup):
			reason = "a member of system:masters"
		case a.Spec.Decision == infrav1alpha1.DecisionReject:
			return fmt.Errorf("%w: approval %s rejects the request", errCertify, a.Name)
		}
		if reason == "" {
			for _, c := range counted {
				if fencing.SamePerson(c, a.Spec.Approver) {
					reason = "the requester or an approver already counted"
				}
			}
		}
		if reason == "" {
			for _, p := range providers {
				ok, err := fencing.RecoveryAuthorised(ctx, env.sar, a.Spec.Approver, fencing.RecoveryApproveVerb, p.namespace, p.name)
				if err != nil {
					return fmt.Errorf("%w: approver %s's authorisation could not be checked with your credentials: %w", errCertify,
						a.Spec.Approver.Username, err)
				}
				if !ok {
					reason = fmt.Sprintf("may not approve for Provider %s/%s", p.namespace, p.name)
					break
				}
			}
		}
		if reason != "" {
			w.printf("Approval:         %s by %s, %s: NOT COUNTED (%s)\n", a.Name, a.Spec.Approver.Username, a.Spec.Decision, reason)
			continue
		}
		counted = append(counted, a.Spec.Approver)
		w.printf("Approval:         %s by %s (uid %q), %s, created %s: counted\n", a.Name, a.Spec.Approver.Username,
			a.Spec.Approver.UID, a.Spec.Decision, a.CreationTimestamp.UTC().Format(time.RFC3339))
	}
	need := fencing.RequiredApprovers(profile, req.Spec.Action)
	if profile == fencing.RecoveryProfileRegulated {
		return fmt.Errorf("%w: approver signatures are not verified yet; no approval counts in the regulated profile", errCertify)
	}
	if len(counted)-1 < need {
		return fmt.Errorf("%w: %d of %d approvals count", errCertify, len(counted)-1, need)
	}
	return nil
}

// checkLogs reads every covered Provider's authority log itself, shows the
// consumed request records, the old heads and whether each matches the
// request's expected head, and returns the generation in force (the highest
// any log names) and the issuer certifications the logs record. It refuses
// a log that does not record the request as consumed, a consumed record for
// another spec digest, and logs that disagree on a certification.
func checkLogs(ctx context.Context, w *errWriter, logs recordReader, req *infrav1alpha1.FencingRecoveryRequest, digest string,
	providers []coveredProvider) (uint64, map[uint64]string, error) {
	var base uint64
	logged := map[uint64]string{}
	var expected *infrav1alpha1.RecoveryLogPosition
	if p := req.Spec.Parameters; p != nil && p.AuthorityRestore != nil {
		expected = p.AuthorityRestore.ExpectedHead
	}
	for _, p := range providers {
		recs, err := logs.ReadRecords(ctx, p.uid)
		if err != nil {
			return 0, nil, fmt.Errorf("%w: read Provider %s/%s's authority log: %w", errCertify, p.namespace, p.name, err)
		}
		if len(recs) == 0 {
			return 0, nil, fmt.Errorf("%w: Provider %s/%s's authority log is empty", errCertify, p.namespace, p.name)
		}
		h := fencing.SummariseHistory(recs)
		base = max(base, h.Generation)
		if !h.Consumed[string(req.UID)] {
			return 0, nil, fmt.Errorf("%w: Provider %s/%s's authority log does not record the request as consumed", errCertify,
				p.namespace, p.name)
		}
		shown := false
		for _, r := range recs {
			if r.Kind != fencing.LogRecordRequestConsumed || r.Consumed == nil || r.Consumed.RequestUID != string(req.UID) {
				continue
			}
			if r.Consumed.SpecDigest != digest {
				return 0, nil, fmt.Errorf("%w: Provider %s/%s's log consumed the request with spec digest %s", errCertify,
					p.namespace, p.name, r.Consumed.SpecDigest)
			}
			ids := make([]string, 0, len(r.Consumed.Approvals))
			for _, a := range r.Consumed.Approvals {
				ids = append(ids, a.IdentityDigest[:16])
			}
			w.printf("  %s/%s request_consumed at %d/%d, approver identity digests %s\n", p.namespace, p.name,
				r.Position.Incarnation, r.Position.Seq, strings.Join(ids, ","))
			shown = true
		}
		if !shown {
			w.printf("  %s/%s: the request is consumed (kept by a checkpoint)\n", p.namespace, p.name)
		}
		head := recs[len(recs)-1]
		match := "no expected head given"
		if expected != nil {
			match = "DIFFERS from the request's expected head"
			if uint64(expected.Incarnation) == head.Position.Incarnation && uint64(expected.Seq) == head.Position.Seq &&
				expected.Digest == head.Digest {
				match = "matches the request's expected head"
			}
		}
		w.printf("  %s/%s old head %d/%d (%s, digest %s): %s\n", p.namespace, p.name, head.Position.Incarnation, head.Position.Seq,
			head.Kind, head.Digest, match)
		if recs[0].Unverified {
			w.printf("  %s/%s: the newest checkpoint cannot be verified (the records before it expired)\n", p.namespace, p.name)
		}
		for gen, d := range h.Certified {
			if prev, ok := logged[gen]; ok && prev != d {
				return 0, nil, fmt.Errorf("%w: the authority logs record two certificates for generation %d", errCertify, gen)
			}
			logged[gen] = d
		}
	}
	return base, logged, nil
}

// certifiedIssuers lists the issuer ConfigMaps in the manager namespace and
// returns the digest of each whose certificate verifies; it refuses when
// generation g already has one.
func certifiedIssuers(ctx context.Context, env certifyEnv, w *errWriter, namespace, td string, installID []byte,
	anchor *x509.Certificate, g uint64) (map[uint64]string, error) {
	list := &corev1.ConfigMapList{}
	if err := env.c.List(ctx, list, client.InNamespace(namespace)); err != nil {
		return nil, fmt.Errorf("list ConfigMaps in %s: %w", namespace, err)
	}
	out := map[uint64]string{}
	for i := range list.Items {
		cm := &list.Items[i]
		rest, ok := strings.CutPrefix(cm.Name, fencing.IssuerConfigMapPrefix)
		if !ok {
			continue
		}
		gen, err := strconv.ParseUint(rest, 10, 64)
		if err != nil || strconv.FormatUint(gen, 10) != rest {
			continue
		}
		if gen == g {
			return nil, fmt.Errorf("%w: generation %d is already certified (ConfigMap %s exists)", errCertify, g, cm.Name)
		}
		cert, err := fencing.ParseIssuerCertPEM([]byte(cm.Data[fencing.IssuerConfigMapKey]))
		if err == nil {
			var ic fencing.IssuerCertificate
			if ic, err = fencing.VerifyIssuerCertificate(cert, []*x509.Certificate{anchor}, td, installID, gen, env.now()); err == nil {
				out[gen] = ic.Digest
				w.printf("  issuer generation %d certified (digest %s)\n", gen, ic.Digest)
				continue
			}
		}
		w.printf("  issuer ConfigMap %s does not verify and is not counted: %v\n", cm.Name, err)
	}
	return out, nil
}

// confirm asks for the explicit confirmation.
func confirm(env certifyEnv, w *errWriter, g uint64) error {
	want := "certify " + strconv.FormatUint(g, 10)
	w.printf("Type %q to sign generation %d's issuer certificate with the authority anchor: ", want, g)
	if w.err != nil {
		return w.err
	}
	line, err := bufio.NewReader(env.in).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return fmt.Errorf("read the confirmation: %w", err)
	}
	if strings.TrimSpace(line) != want {
		return fmt.Errorf("%w: not confirmed", errCertify)
	}
	return nil
}

// errWriter writes formatted lines and keeps the first error.
type errWriter struct {
	w   io.Writer
	err error
}

// printf writes unless an earlier write failed.
func (e *errWriter) printf(format string, args ...any) {
	if e.err == nil {
		_, e.err = fmt.Fprintf(e.w, format, args...)
	}
}
