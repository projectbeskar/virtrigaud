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
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/spf13/cobra"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/client"

	infrav1alpha1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1alpha1"
	infrav1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/cmd/internal/cliclient"
	"github.com/projectbeskar/virtrigaud/internal/fencing"
	"github.com/projectbeskar/virtrigaud/internal/operation/custody"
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
	flagTrustDomain      = "trust-domain"
	flagInstallID        = "install-id"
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
	trustDomain      string
	installID        string
	log              fencing.LogFlags
}

// recordReader reads a Provider's authority log, verified, without writing
// (fencing.ObjectLog.ReadRecords), and surveys one that does not read
// (fencing.ObjectLog.Survey).
type recordReader interface {
	ReadRecords(ctx context.Context, providerUID string) ([]fencing.LogRecord, error)
	Survey(ctx context.Context, providerUID string) (fencing.LogSurvey, error)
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
	f.StringVar(&co.trustDomain, flagTrustDomain, "", "The trust domain of the install's authority (typed by you; it must match the custody)")
	f.StringVar(&co.installID, flagInstallID, "", "The install id, 32 lowercase hexadecimal characters (typed by you; it must match the custody)")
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
	installID, err := hex.DecodeString(co.installID)
	if err != nil {
		return fmt.Errorf("%w: --%s: %w", errCertify, flagInstallID, err)
	}
	cust, err := loadSecretCustody(ctx, c, ns, name, key, co.trustDomain, installID)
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
	case co.trustDomain == "" || !validInstallHex(co.installID):
		return fmt.Errorf("%w: --%s and --%s (32 lowercase hexadecimal characters) are required", errCertify, flagTrustDomain,
			flagInstallID)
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

// validInstallHex reports whether s is 16 bytes in lowercase hex.
func validInstallHex(s string) bool {
	b, err := hex.DecodeString(s)
	return err == nil && len(b) == 16 && strings.ToLower(s) == s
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
// match key, and each of its issuers must verify under that anchor with the
// issuer profile at its own generation and name trustDomain and installID
// (which the operator typed). Every issuer it holds is of a generation
// earlier than the one being certified, so validity periods are not checked
// here: an expired issuer of an earlier generation (the install's first, a
// year after the install) must not block a ceremony. The new issuer is
// checked at the current time when it is certified.
func loadSecretCustody(ctx context.Context, c client.Client, namespace, name string, key *ecdsa.PrivateKey, trustDomain string,
	installID []byte) (*secretCustody, error) {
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
	sc := &secretCustody{c: c, namespace: namespace, name: name, anchorCert: anchor, anchorKey: key, trustDomain: trustDomain,
		installID: installID}
	issuers := 0
	for k, v := range s.Data {
		rest, ok := strings.CutPrefix(k, "issuer-g")
		if !ok || !strings.HasSuffix(rest, ".crt") {
			continue
		}
		gen, err := strconv.ParseUint(strings.TrimSuffix(rest, ".crt"), 10, 64)
		if err != nil {
			return nil, fmt.Errorf("%w: the custody Secret's %s names no generation", errCertify, k)
		}
		cert, err := fencing.ParseIssuerCertPEM(v)
		if err != nil {
			return nil, fmt.Errorf("%w: the custody Secret's %s: %w", errCertify, k, err)
		}
		if _, err := fencing.VerifyIssuerProfile(cert, []*x509.Certificate{anchor}, trustDomain, installID, gen); err != nil {
			return nil, fmt.Errorf("%w: the custody Secret's %s is not an issuer of generation %d of the authority you named: %w",
				errCertify, k, gen, err)
		}
		issuers++
	}
	if issuers == 0 {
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
	td, installID := env.custody.Authority()
	w.printf("Authority:        trust domain %q, install id %s\n", td, hex.EncodeToString(installID))
	w.printf("Request:          %q/%q (uid %q)\n", ns, name, string(req.UID))
	showSpec(w, req, digest)
	w.printf("Phase (status):   %q\n", string(req.Status.Phase))
	if !slices.Contains(allowedPhases, req.Status.Phase) {
		return fmt.Errorf("%w: the request's phase is %q, not Approved or AwaitingIssuer", errCertify, string(req.Status.Phase))
	}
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
		w.printf("Covered Provider: %q/%q (uid %q)\n", p.namespace, p.name, p.uid)
	}
	if err := checkPeople(ctx, env, w, req, digest, providers, fencing.RecoveryProfile(co.profile)); err != nil {
		return err
	}

	anchor := env.custody.Anchor()
	logs, err := env.logs(td, installID, anchor)
	if err != nil {
		return err
	}
	var own logFindings
	base, logged, allCurrent, err := checkLogs(ctx, w, logs, req, digest, g, providers, &own)
	if err != nil {
		return err
	}
	certified, err := certifiedIssuers(ctx, env, w, co.managerNamespace, td, installID, anchor, g, &own)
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
	// The tool computes the proposal itself from what it read, never taking
	// it (or whether the heads are current) from the request's status,
	// which the seal does not cover: one above the highest certified
	// generation, every generation any version of a covered log names and
	// every issuer ConfigMap name; with the margin when its own survey
	// finds a jammed log with a hidden valid record. A head the tool cannot
	// judge (it does not read the floor records) takes the margin only when
	// the manager says so as well; the manager's verdict never lowers the
	// tool's.
	if err := fencing.CheckRecomputedProposal(g, fencing.RecomputedProposal{MaxCertified: res.MaxCertified,
		Logged: max(base, own.logMax, own.batchMax), Taken: own.takenMax, HiddenRecord: own.unverified,
		ManagerUnverified: !allCurrent}); err != nil {
		return fmt.Errorf("%w: %w", errCertify, err)
	}
	if g == res.MaxCertified+1 {
		w.printf("Proposed g is the next generation (no margin): the manager found every restored head verified current.\n")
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
	// Nothing read before the confirmation is trusted after it.
	if err := recheck(ctx, env, req, digest, g, co.managerNamespace); err != nil {
		return err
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
	w.printf("The manager verifies the certificate itself and has the authority signer load the new issuer (no restart).\n")
	return w.err
}

// allowedPhases are the request phases a certification may follow.
var allowedPhases = []infrav1alpha1.FencingRecoveryPhase{infrav1alpha1.PhaseApproved, infrav1alpha1.PhaseAwaitingIssuer}

// showSpec shows every field the spec digest covers, untrusted strings
// quoted.
func showSpec(w *errWriter, req *infrav1alpha1.FencingRecoveryRequest, digest string) {
	sp := req.Spec
	w.printf("Action:           %q\n", string(sp.Action))
	w.printf("Spec digest:      %s\n", digest)
	w.printf("Requester:        %q (uid %q, groups %q, extra keys %d)\n", sp.Requester.Username, sp.Requester.UID,
		sp.Requester.Groups, len(sp.Requester.Extra))
	w.printf("Provider:         %q (uid %q)\n", sp.ProviderRef.Name, sp.ProviderUID)
	for _, ap := range sp.AdditionalProviders {
		w.printf("Additional:       %q/%q (uid %q)\n", ap.Namespace, ap.Name, ap.UID)
	}
	w.printf("Hosts:            %q\n", sp.Hosts)
	w.printf("Excluded hosts:   %q\n", sp.ExcludedHosts)
	w.printf("Reason:           %q\n", sp.Reason)
	w.printf("Ticket:           %q\n", sp.Ticket)
	w.printf("Not after:        %s\n", sp.NotAfter.UTC().Format(time.RFC3339))
	p := sp.Parameters
	if p == nil {
		w.printf("Parameters:       none\n")
		return
	}
	if ar := p.AuthorityRestore; ar != nil {
		w.printf("Parameters:       authorityRestore: acknowledgeUnverifiedHead %t\n", ar.AcknowledgeUnverifiedHead)
		if len(ar.SuppliedRecord) > 0 {
			d := sha256.Sum256(ar.SuppliedRecord)
			w.printf("                  supplied record: %d bytes, SHA-256 %s\n", len(ar.SuppliedRecord), hex.EncodeToString(d[:]))
		}
		if eh := ar.ExpectedHead; eh != nil {
			w.printf("                  expected head %d/%d, digest %q\n", eh.Incarnation, eh.Seq, eh.Digest)
		}
	}
	if c := p.ClockFloorReset; c != nil {
		w.printf("Parameters:       clockFloorReset: host %q, observed floor %s\n", c.Host, c.ObservedFloor.UTC().Format(time.RFC3339))
	}
	if k := p.WKeyRotate; k != nil {
		since := "unset"
		if k.SuspectedSince != nil {
			since = k.SuspectedSince.UTC().Format(time.RFC3339)
		}
		w.printf("Parameters:       wkeyRotate: suspected since %s\n", since)
	}
	if j := p.JumpApproval; j != nil {
		w.printf("Parameters:       jumpApproval: host %q, target counter %d\n", j.Host, j.TargetCounter)
	}
}

// recheck reads the request again after the confirmation: the same uid and
// spec digest, still before notAfter, still proposing g, no rejection filed
// since, and no issuer ConfigMap for g yet.
func recheck(ctx context.Context, env certifyEnv, req *infrav1alpha1.FencingRecoveryRequest, digest string, g uint64,
	managerNamespace string) error {
	cur := &infrav1alpha1.FencingRecoveryRequest{}
	if err := env.c.Get(ctx, client.ObjectKeyFromObject(req), cur); err != nil {
		return fmt.Errorf("read the request again: %w", err)
	}
	d, err := fencing.SpecDigest(cur.Spec)
	if err != nil {
		return err
	}
	switch {
	case cur.UID != req.UID || d != digest:
		return fmt.Errorf("%w: the request changed (uid or spec) after the confirmation", errCertify)
	case !env.now().Before(cur.Spec.NotAfter.Time):
		return fmt.Errorf("%w: the request expired", errCertify)
	case cur.Status.Generation == nil || cur.Status.Generation.Proposed < 1 || uint64(cur.Status.Generation.Proposed) != g:
		return fmt.Errorf("%w: the request no longer proposes generation %d", errCertify, g)
	}
	list := &infrav1alpha1.FencingRecoveryApprovalList{}
	if err := env.c.List(ctx, list, client.InNamespace(req.Namespace)); err != nil {
		return fmt.Errorf("list approvals again: %w", err)
	}
	for _, a := range list.Items {
		if a.Spec.RequestRef.UID == string(req.UID) && a.Spec.Decision == infrav1alpha1.DecisionReject {
			return fmt.Errorf("%w: approval %q rejects the request", errCertify, a.Name)
		}
	}
	cm := &corev1.ConfigMap{}
	err = env.c.Get(ctx, client.ObjectKey{Namespace: managerNamespace, Name: fencing.IssuerConfigMapName(g)}, cm)
	switch {
	case err == nil:
		return fmt.Errorf("%w: generation %d was certified meanwhile", errCertify, g)
	case !apierrors.IsNotFound(err):
		return fmt.Errorf("read the issuer ConfigMap: %w", err)
	}
	return nil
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
			return fmt.Errorf("%w: approval %q rejects the request", errCertify, a.Name)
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
			w.printf("Approval:         %q by %q, %q: NOT COUNTED (%s)\n", a.Name, a.Spec.Approver.Username, string(a.Spec.Decision),
				reason)
			continue
		}
		counted = append(counted, a.Spec.Approver)
		w.printf("Approval:         %q by %q (uid %q, groups %q), %q, created %s: counted\n", a.Name, a.Spec.Approver.Username,
			a.Spec.Approver.UID, a.Spec.Approver.Groups, string(a.Spec.Decision), a.CreationTimestamp.UTC().Format(time.RFC3339))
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

// checkLogs reads every covered Provider's authority log itself (a jammed
// one surveyed over every object version), shows the consumed request
// records, the old heads and the manager's verdict on each, and returns the
// generation in force (the highest any log names), the issuer
// certifications the logs record, and whether the manager verified every
// restored head current. It refuses a log that reads but does not record
// the request as consumed (a jammed log takes no record: its restore record
// will carry the request), a consumed record for another spec digest, logs
// that disagree on a certification, a Provider the manager published no
// verdict for, a verdict about another head than the log's last record
// before the ceremony's own records, a jammed log with a masked record
// called current, and an expected head (on the target Provider) that is
// not that record.
//
// A clock_floor_reset request is certified for the generation batch it
// leads, not for a restore: no log is restored and the manager publishes no
// verdict on a head. Each covered log must instead be readable (a jammed log
// holds a reset back) and leave open the batch of generation g, of cause
// clock_floor_reset, led by the request (checkResetBatch). Every generation
// a batch record names counts towards the tool's own proposal
// (logFindings.batchMax), except g, the open batch's own.
func checkLogs(ctx context.Context, w *errWriter, logs recordReader, req *infrav1alpha1.FencingRecoveryRequest, digest string,
	g uint64, providers []coveredProvider, own *logFindings) (uint64, map[uint64]string, bool, error) {
	reset := req.Spec.Action == infrav1alpha1.ActionClockFloorReset
	var base uint64
	logged := map[uint64]string{}
	allCurrent := true
	var expected *infrav1alpha1.RecoveryLogPosition
	if p := req.Spec.Parameters; p != nil && p.AuthorityRestore != nil {
		expected = p.AuthorityRestore.ExpectedHead
	}
	verdicts := map[string]infrav1alpha1.RecoveryProviderLogStatus{}
	if gs := req.Status.Generation; gs != nil {
		for _, v := range gs.Providers {
			verdicts[v.UID] = v
		}
	}
	for i, p := range providers {
		recs, err := logs.ReadRecords(ctx, p.uid)
		jammed, consistent := false, false
		s, serr := logs.Survey(ctx, p.uid)
		if serr != nil {
			return 0, nil, false, fmt.Errorf("%w: survey Provider %s/%s's authority log: %w", errCertify, p.namespace, p.name, serr)
		}
		own.logMax = max(own.logMax, s.MaxGeneration, s.TailIncarnation)
		if err != nil {
			if s.Jam == nil {
				return 0, nil, false, fmt.Errorf("%w: read Provider %s/%s's authority log: %w", errCertify, p.namespace, p.name, err)
			}
			recs, jammed, consistent = s.Records, true, s.Consistent
			own.unverified = own.unverified || !consistent
			w.printf("  %q/%q: the log is jammed (%s); its last valid record is used, consistent: %t\n", p.namespace, p.name,
				s.Jam.Reason, consistent)
		}
		if len(recs) == 0 {
			return 0, nil, false, fmt.Errorf("%w: Provider %s/%s's authority log is empty", errCertify, p.namespace, p.name)
		}
		if reset && jammed {
			return 0, nil, false, fmt.Errorf("%w: Provider %s/%s's authority log is jammed; a clock-floor reset batch needs every log "+
				"readable", errCertify, p.namespace, p.name)
		}
		for _, bg := range fencing.BatchGenerations(recs) {
			if !reset || bg != g {
				own.batchMax = max(own.batchMax, bg)
			}
		}
		h := fencing.SummariseHistory(recs)
		base = max(base, h.Generation)
		if !jammed && !h.Consumed[string(req.UID)] {
			return 0, nil, false, fmt.Errorf("%w: Provider %s/%s's authority log does not record the request as consumed", errCertify,
				p.namespace, p.name)
		}
		shown := false
		for _, r := range recs {
			if r.Kind != fencing.LogRecordRequestConsumed || r.Consumed == nil || r.Consumed.RequestUID != string(req.UID) {
				continue
			}
			if r.Consumed.SpecDigest != digest {
				return 0, nil, false, fmt.Errorf("%w: Provider %s/%s's log consumed the request with spec digest %s", errCertify,
					p.namespace, p.name, r.Consumed.SpecDigest)
			}
			ids := make([]string, 0, len(r.Consumed.Approvals))
			for _, a := range r.Consumed.Approvals {
				ids = append(ids, a.IdentityDigest[:16])
			}
			w.printf("  %q/%q request_consumed at %d/%d, approver identity digests %s\n", p.namespace, p.name,
				r.Position.Incarnation, r.Position.Seq, strings.Join(ids, ","))
			shown = true
		}
		if !shown && !jammed {
			w.printf("  %q/%q: the request is consumed (kept by a checkpoint)\n", p.namespace, p.name)
		}
		if reset {
			if err := checkResetBatch(w, p, recs, req, g); err != nil {
				return 0, nil, false, err
			}
			if err := noteCertified(logged, h.Certified); err != nil {
				return 0, nil, false, err
			}
			continue
		}
		head, ok := fencing.HeadBeforeCeremony(recs, string(req.UID))
		if !ok {
			return 0, nil, false, fmt.Errorf("%w: Provider %s/%s's log holds no record before the ceremony's own", errCertify,
				p.namespace, p.name)
		}
		v, ok := verdicts[p.uid]
		switch {
		case !ok || !v.Restored || v.Head == nil:
			return 0, nil, false, fmt.Errorf("%w: the manager published no verdict on Provider %s/%s's log head", errCertify,
				p.namespace, p.name)
		case uint64(v.Head.Incarnation) != head.Position.Incarnation || uint64(v.Head.Seq) != head.Position.Seq || // #nosec G115 -- validated positive
			v.Head.Digest != head.Digest:
			return 0, nil, false, fmt.Errorf("%w: the manager's verdict on Provider %s/%s is about head %d/%d, the log's is %d/%d",
				errCertify, p.namespace, p.name, v.Head.Incarnation, v.Head.Seq, head.Position.Incarnation, head.Position.Seq)
		case jammed && v.VerifiedCurrent && !consistent:
			return 0, nil, false, fmt.Errorf("%w: the manager calls Provider %s/%s's jammed log current, but a valid record hides "+
				"after its last valid record", errCertify, p.namespace, p.name)
		}
		match := "no expected head given"
		if expected != nil && i == 0 {
			match = "matches the request's expected head"
			if uint64(expected.Incarnation) != head.Position.Incarnation || uint64(expected.Seq) != head.Position.Seq || // #nosec G115 -- validated positive
				expected.Digest != head.Digest {
				return 0, nil, false, fmt.Errorf("%w: Provider %s/%s's head %d/%d is not the request's expected head", errCertify,
					p.namespace, p.name, head.Position.Incarnation, head.Position.Seq)
			}
		}
		verdict := "verified current"
		if !v.VerifiedCurrent {
			verdict = "NOT verified current (" + v.Reason + ")"
		}
		w.printf("  %q/%q old head %d/%d (%s, digest %s): %s; the manager's verdict: %s\n", p.namespace, p.name,
			head.Position.Incarnation, head.Position.Seq, head.Kind, head.Digest, match, verdict)
		allCurrent = allCurrent && v.VerifiedCurrent
		if recs[0].Unverified {
			w.printf("  %q/%q: the newest checkpoint cannot be verified (the records before it expired)\n", p.namespace, p.name)
		}
		if err := noteCertified(logged, h.Certified); err != nil {
			return 0, nil, false, err
		}
	}
	return base, logged, allCurrent, nil
}

// noteCertified adds a log's issuer certifications to logged, refusing two
// certificates for one generation.
func noteCertified(logged map[uint64]string, certified map[uint64]string) error {
	for gen, d := range certified {
		if prev, ok := logged[gen]; ok && prev != d {
			return fmt.Errorf("%w: the authority logs record two certificates for generation %d", errCertify, gen)
		}
		logged[gen] = d
	}
	return nil
}

// checkResetBatch refuses Provider p's log recs unless it leaves open the
// generation batch of generation g, of cause clock_floor_reset, that names
// and is led by the clock_floor_reset request req.
func checkResetBatch(w *errWriter, p coveredProvider, recs []fencing.LogRecord, req *infrav1alpha1.FencingRecoveryRequest, g uint64) error {
	ob := fencing.OpenBatchOf(recs)
	switch {
	case ob == nil:
		return fmt.Errorf("%w: Provider %s/%s's authority log leaves no generation batch open", errCertify, p.namespace, p.name)
	case ob.Generation != g:
		return fmt.Errorf("%w: Provider %s/%s's open generation batch is of generation %d, the request proposes %d", errCertify,
			p.namespace, p.name, ob.Generation, g)
	case ob.Cause != fencing.CauseClockFloorReset:
		return fmt.Errorf("%w: Provider %s/%s's open generation batch is of cause %q", errCertify, p.namespace, p.name, ob.Cause)
	case ob.LeadRequestUID != string(req.UID) || !ob.Has(string(req.UID)):
		return fmt.Errorf("%w: Provider %s/%s's open generation batch %d is led by request %q, not this one", errCertify,
			p.namespace, p.name, ob.Generation, ob.LeadRequestUID)
	}
	w.printf("  %q/%q open clock-floor reset batch %d of %d requests, led by this request\n", p.namespace, p.name, ob.Generation,
		len(ob.RequestUIDs))
	return nil
}

// logFindings is what the tool finds itself, for its own computation of the
// proposal.
type logFindings struct {
	// logMax is the highest generation (and tail incarnation) any version
	// of any covered log's objects names.
	logMax uint64
	// takenMax is the highest generation an issuer ConfigMap name takes.
	takenMax uint64
	// unverified reports a covered jammed log with a valid record hidden
	// after its last valid record.
	unverified bool
	// batchMax is the highest generation a generation batch of a covered
	// log names (its open, its close, or a checkpoint's open or finished
	// batch), the open batch a reset request leads excepted.
	batchMax uint64
}

// certifiedIssuers lists the issuer ConfigMaps in the manager namespace and
// returns the digest of each whose certificate verifies; it refuses when
// generation g already has one.
func certifiedIssuers(ctx context.Context, env certifyEnv, w *errWriter, namespace, td string, installID []byte,
	anchor *x509.Certificate, g uint64, own *logFindings) (map[uint64]string, error) {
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
		own.takenMax = max(own.takenMax, gen)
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
		w.printf("  issuer ConfigMap %q does not verify and is not counted: %v\n", cm.Name, err)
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

// printf writes unless an earlier write failed. Whatever the format, the
// formatted text other than the format's own line ends carries no control
// character: values from the cluster or the log cannot move the cursor,
// recolour, or start a line that looks like the tool's own output.
func (e *errWriter) printf(format string, args ...any) {
	if e.err != nil {
		return
	}
	text := fmt.Sprintf(strings.TrimSuffix(format, "\n"), args...)
	if strings.HasSuffix(format, "\n") {
		text = stripControls(text) + "\n"
	} else {
		text = stripControls(text)
	}
	_, e.err = io.WriteString(e.w, text)
}

// stripControls replaces every C0 and C1 control character, DEL and any
// invalid UTF-8 in s with U+FFFD.
func stripControls(s string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 || (r >= 0x7f && r <= 0x9f) || r == utf8.RuneError {
			return utf8.RuneError
		}
		return r
	}, strings.ToValidUTF8(s, string(utf8.RuneError)))
}
