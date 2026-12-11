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

package fencing

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net/url"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	infrav1alpha1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1alpha1"
	infrav1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/operation"
	"github.com/projectbeskar/virtrigaud/internal/operation/grantverify"
)

// testCustody is a signing custody holding issuers of several generations
// (the ceremony principal adds one with certify), signing records at its
// record generation and keeping a grant generation, like the custody signer.
type testCustody struct {
	t *testing.T
	f *logFixture

	mu    sync.Mutex
	held  map[uint64]bool
	rec   uint64
	next  uint64
	grant uint64
	// grantMoves counts UseGrantGeneration calls.
	grantMoves int
}

// newTestCustody returns a custody holding f's generation 1.
func newTestCustody(t *testing.T, f *logFixture) *testCustody {
	return &testCustody{t: t, f: f, held: map[uint64]bool{1: true}, rec: 1, grant: 1}
}

// InstallID implements operation.AuthorityRecordSigner.
func (c *testCustody) InstallID() []byte { return append([]byte(nil), testInstallID...) }

// AuthorityGeneration implements operation.AuthorityRecordSigner (the grant
// generation).
func (c *testCustody) AuthorityGeneration() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.grant
}

// RecordGeneration is the generation records are signed at.
func (c *testCustody) RecordGeneration() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.rec
}

// SignsRecordsAt reports whether the custody signs records at g: its
// record generation, or the prepared next one.
func (c *testCustody) SignsRecordsAt(g uint64) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return g == c.rec || (c.next != 0 && g == c.next)
}

// SignAuthorityRecord signs with the issuer of the record's generation, when
// the custody signs at it.
func (c *testCustody) SignAuthorityRecord(ctx context.Context, input []byte) ([]byte, []byte, error) {
	m, err := operation.AuthorityRecordOfInput(input)
	if err != nil {
		return nil, nil, err
	}
	if !c.SignsRecordsAt(m.GetAuthorityGeneration()) {
		return nil, nil, fmt.Errorf("custody does not sign records at generation %d", m.GetAuthorityGeneration())
	}
	return c.f.genSigner(c.t, m.GetAuthorityGeneration()).SignAuthorityRecord(ctx, input)
}

// PrepareRecordGeneration implements RestoreCustody.
func (c *testCustody) PrepareRecordGeneration(ctx context.Context, g uint64) error {
	if _, err := c.IssuerCertificate(ctx, g); err != nil {
		return err
	}
	c.mu.Lock()
	c.next = g
	c.mu.Unlock()
	return nil
}

// IssuerCertificate implements RestoreCustody.
func (c *testCustody) IssuerCertificate(_ context.Context, g uint64) (*x509.Certificate, error) {
	c.mu.Lock()
	ok := c.held[g]
	c.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("custody holds no generation %d", g)
	}
	return c.f.genSigner(c.t, g).cert, nil
}

// UseRecordGeneration implements RestoreCustody.
func (c *testCustody) UseRecordGeneration(ctx context.Context, g uint64) error {
	if _, err := c.IssuerCertificate(ctx, g); err != nil {
		return err
	}
	c.mu.Lock()
	c.rec, c.next = g, 0
	c.mu.Unlock()
	return nil
}

// UseGrantGeneration implements RestoreCustody.
func (c *testCustody) UseGrantGeneration(ctx context.Context, g uint64) error {
	if _, err := c.IssuerCertificate(ctx, g); err != nil {
		return err
	}
	c.mu.Lock()
	c.grant = g
	c.grantMoves++
	c.mu.Unlock()
	return nil
}

// restart is the custody of a restarted manager: it runs at generation g.
func (c *testCustody) restart(g uint64) {
	c.mu.Lock()
	c.rec, c.grant, c.next = g, g, 0
	c.mu.Unlock()
}

// certify issues generation g's issuer with both roles (as the ceremony
// principal does) and adds it to the custody; it returns the certificate.
func (c *testCustody) certify(g uint64) *x509.Certificate {
	c.t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(c.t, err)
	u, err := grantverify.AuthorityIssuerURI(testAuthorityTD, testInstallID, g)
	require.NoError(c.t, err)
	roles, err := grantverify.IssuerRolePolicies(grantverify.IssuerRoleGrantIssuer, grantverify.IssuerRoleEAL)
	require.NoError(c.t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(int64(g) + 5000), Subject: pkix.Name{CommonName: "issuer g" + strconv.FormatUint(g, 10)},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageCertSign, BasicConstraintsValid: true, IsCA: true, MaxPathLen: 0, MaxPathLenZero: true,
		URIs: []*url.URL{u}, Policies: roles,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, c.f.anchor.cert, &key.PublicKey, c.f.anchor.key)
	require.NoError(c.t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(c.t, err)
	if c.f.gens == nil {
		c.f.gens = map[uint64]*testRecordSigner{}
	}
	c.f.gens[g] = &testRecordSigner{install: testInstallID, gen: g, cert: cert, key: key}
	c.mu.Lock()
	c.held[g] = true
	c.mu.Unlock()
	return cert
}

// restoreFixture is a cluster with two fencing Providers (ch, restored, and
// other), an authority on a fake bucket signed through a test custody, and
// a recovery reconciler with the restore executor.
type restoreFixture struct {
	*recFixture
	custody *testCustody
	olog    *ObjectLog
	lock    *LeaseLock
	other   *infrav1beta1.Provider
	x       *RestoreExecutor
	mono    time.Time
	retired map[string][]string
}

// hostCRDOnce installs the Host CRD once.
var hostCRDOnce sync.Once

// newRestoreFixture builds the fixture; both Providers acquired an epoch.
func newRestoreFixture(t *testing.T) *restoreFixture {
	t.Helper()
	cfg := recoveryEnv(t)
	var hostErr error
	hostCRDOnce.Do(func() { hostErr = installHostCRD(cfg) })
	require.NoError(t, hostErr)
	admin, ns := testClient(t)
	return newRestoreFixtureOn(t, cfg, admin, ns)
}

// installHostCRD installs the Host CRD into the API server of cfg.
func installHostCRD(cfg *rest.Config) error {
	_, err := envtest.InstallCRDs(cfg, envtest.CRDInstallOptions{
		Paths:              []string{filepath.Join("..", "..", "config", "crd", "bases", "infra.virtrigaud.io_hosts.yaml")},
		ErrorIfPathMissing: true,
	})
	return err
}

// newRestoreFixtureOn builds the fixture on the API server of cfg (admin its
// clientset) in namespace ns, which exists, with the recovery objects and the
// Host CRD installed.
func newRestoreFixtureOn(t *testing.T, cfg *rest.Config, admin kubernetes.Interface, ns string) *restoreFixture {
	t.Helper()
	cl, err := client.New(cfg, client.Options{Scheme: recoveryScheme(t)})
	require.NoError(t, err)
	lf := newLogFixture(t)
	f := &restoreFixture{recFixture: &recFixture{t: t, cfg: cfg, admin: admin, cl: cl, ns: ns, log: lf},
		custody: newTestCustody(t, lf), mono: time.Now(), retired: map[string][]string{}}
	f.olog, err = NewObjectLog(ObjectLogConfig{Store: lf.store, Prefix: testLogPrefix, TrustDomain: testAuthorityTD,
		InstallID: testInstallID, Signer: f.custody, Anchors: []*x509.Certificate{lf.anchor.cert}, Retention: MinLogRetention,
		Now: lf.srv.Now})
	require.NoError(t, err)
	_, err = f.olog.Qualify(context.Background())
	require.NoError(t, err)
	f.start(1)
	f.provider = f.newProvider(ns, "ch")
	f.other = f.newProvider(ns, "other")
	grantRecovery(t, admin, ns, alice.name, bob.name, carol.name)
	time.Sleep(1100 * time.Millisecond)
	return f
}

// start starts a manager term at generation g (a restart): a new lock and
// authority, the custody at g, and a reconciler with a fresh executor.
func (f *restoreFixture) start(g uint64) {
	f.t.Helper()
	l, err := NewLeaseLock(LeaseLockConfig{Client: f.admin.CoordinationV1(), Namespace: f.ns, Identity: "manager-" + newUID()[:8],
		Generation: g, LeaseDuration: testLeaseDuration})
	require.NoError(f.t, err)
	becomeLeader(f.t, l)
	f.lock = l
	f.custody.restart(g)
	f.auth = logAuthority(f.t, f.admin, l, f.olog, nil, func(c *Config) {
		c.RevocationEffect = func(context.Context, string, Revocation) error { return nil }
	})
	ns := f.ns
	f.x = &RestoreExecutor{Authority: f.auth, Surveyor: f.olog, Custody: f.custody,
		Issuers: IssuerVerifier{Anchors: []*x509.Certificate{f.log.anchor.cert}, TrustDomain: testAuthorityTD, InstallID: testInstallID},
		RetireEnrolments: func(_ context.Context, p ProviderRef, ids []string) error {
			f.retired[p.UID] = append(f.retired[p.UID], ids...)
			return nil
		},
		Providers: func(ctx context.Context) ([]ProviderRef, error) {
			list := &infrav1beta1.ProviderList{}
			if err := f.cl.List(ctx, list, client.InNamespace(ns)); err != nil {
				return nil, err
			}
			var out []ProviderRef
			for _, p := range list.Items {
				out = append(out, ProviderRef{Namespace: p.Namespace, Name: p.Name, UID: string(p.UID)})
			}
			return out, nil
		},
		Monotonic: func() time.Time { return f.mono },
	}
	f.r = &RecoveryReconciler{Client: f.cl, APIReader: f.cl, SAR: f.admin.AuthorizationV1().SubjectAccessReviews(),
		Log: f.auth, InstallID: testInstallID, Profile: RecoveryProfileStandard, Restore: f.x}
}

// settle moves the settle clock past the settle interval.
func (f *restoreFixture) settle() { f.mono = f.mono.Add(APIServiceSettleInterval + time.Second) }

// reconcile reconciles req once and returns the error.
func (f *restoreFixture) reconcile(req *infrav1alpha1.FencingRecoveryRequest) error {
	_, err := f.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: req.Namespace,
		Name: req.Name}})
	return err
}

// principal certifies generation g for req as the ceremony principal does:
// the custody gets the issuer, the manager namespace the ConfigMap.
func (f *restoreFixture) principal(req *infrav1alpha1.FencingRecoveryRequest, g uint64) *x509.Certificate {
	f.t.Helper()
	cert := f.custody.certify(g)
	digest, err := SpecDigest(req.Spec)
	require.NoError(f.t, err)
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw})
	_, err = f.admin.CoreV1().ConfigMaps(f.ns).Create(context.Background(),
		IssuerConfigMap(f.ns, g, certPEM, string(req.UID), digest), metav1.CreateOptions{})
	require.NoError(f.t, err)
	return cert
}

// leaseGen reads the Lease's generation.
func leaseGen(t *testing.T, cs kubernetes.Interface, ns string) uint64 {
	t.Helper()
	g, err := strconv.ParseUint(getLease(t, cs, ns).Annotations[GenerationAnnotation], 10, 64)
	require.NoError(t, err)
	return g
}

// execCondition is req's Execution condition (nil when absent).
func execCondition(req *infrav1alpha1.FencingRecoveryRequest) *metav1.Condition {
	return meta.FindStatusCondition(req.Status.Conditions, RecoveryConditionExecution)
}

// runToAwaitingIssuer files and approves an authority_restore of ch (edit
// adjusts it) and reconciles it to AwaitingIssuer.
func (f *restoreFixture) runToAwaitingIssuer(edit func(*infrav1alpha1.FencingRecoveryRequest)) *infrav1alpha1.FencingRecoveryRequest {
	f.t.Helper()
	req := f.file(alice, "restore-"+newUID()[:6], edit)
	f.approve(bob, req, infrav1alpha1.DecisionApprove, nil)
	require.NoError(f.t, f.reconcile(req))
	req = f.get(req)
	require.Equal(f.t, infrav1alpha1.PhaseApproved, req.Status.Phase, "%+v", req.Status.Conditions)
	c := execCondition(req)
	require.NotNil(f.t, c)
	require.Equal(f.t, ReasonAPIServiceSettling, c.Reason, c.Message)
	f.settle()
	require.NoError(f.t, f.reconcile(req))
	req = f.get(req)
	require.Equal(f.t, infrav1alpha1.PhaseAwaitingIssuer, req.Status.Phase, "%+v", execCondition(req))
	return req
}

// A jammed but consistent log (a delete marker after its head, etcd
// intact) is restored without the margin: the request is consumed in the
// other log only... wait for the issuer, then incarnation 2 opens past the
// jam, the other Provider's log advances, the Lease, the floor records and
// the grant key move to generation 2, and both Providers acquire again.
func TestRestore_JamExitEndToEnd(t *testing.T) {
	ctx := context.Background()
	f := newRestoreFixture(t)
	uid, other := string(f.provider.UID), string(f.other.UID)
	head := floorOf(t, f.admin, f.ns, uid).applied
	f.log.srv.PutDeleteMarker(f.log.key(uid, head.Next()))
	requireHeld(t, f.auth, uid, HeldLogJammed)

	req := f.runToAwaitingIssuer(nil)
	gs := req.Status.Generation
	require.NotNil(t, gs)
	assert.Equal(t, int64(2), gs.Proposed, "verified current: the next generation, no margin")
	assert.False(t, gs.Margin)
	require.Len(t, gs.Providers, 2)
	for _, p := range gs.Providers {
		if p.UID == uid {
			assert.True(t, p.Restored)
			assert.True(t, p.Jammed)
			assert.True(t, p.VerifiedCurrent, p.Reason)
			require.NotNil(t, p.Head)
			assert.Equal(t, int64(head.Seq), p.Head.Seq)
		}
	}
	st := f.auth.Evaluate(ctx, uid)
	assert.Equal(t, HeldAwaitingIssuer, st.Reason, "the ceremony holds the restored Provider")

	// Reconciled again before the certificate: still waiting, the same g.
	require.NoError(t, f.reconcile(req))
	assert.Equal(t, int64(2), f.get(req).Status.Generation.Proposed)

	f.principal(req, 2)
	require.NoError(t, f.reconcile(req))
	req = f.get(req)
	require.Equal(t, infrav1alpha1.PhaseCompleted, req.Status.Phase, "%+v", execCondition(req))
	assert.Equal(t, infrav1alpha1.StepMarkersGated, req.Status.Execution.Step)
	assert.True(t, req.Status.Generation.Certified)

	assert.Equal(t, uint64(2), leaseGen(t, f.admin, f.ns))
	fl := floorOf(t, f.admin, f.ns, uid)
	assert.Equal(t, uint64(2), fl.generation)
	assert.Equal(t, at(2, 2), fl.applied)
	assert.GreaterOrEqual(t, fl.issued, uint64(2)<<regionShift)
	assert.Equal(t, fl.issued, leaseEpoch(t, f.admin, f.ns, uid), "the Lease carries the new counter floor")
	fo := floorOf(t, f.admin, f.ns, other)
	assert.Equal(t, uint64(2), fo.generation)
	assert.Less(t, fo.issued, uint64(2)<<regionShift, "the other Provider's counters stay in their region")
	assert.Equal(t, uint64(2), f.custody.AuthorityGeneration(), "grants at generation 2")
	assert.Equal(t, uint64(2), f.auth.Generation())

	// A new term: both Providers acquire at generation 2.
	require.NoError(t, renew(ctx, f.lock))
	e := requireEpoch(t, f.auth, uid)
	assert.Equal(t, fl.issued+1, e, "the restored Provider's next epoch is one above its counter floor")
	requireEpoch(t, f.auth, other)
	recs, err := f.log.readAll(t, uid)
	require.NoError(t, err, "the restored log reads past the jam")
	assert.Equal(t, uint64(2), recs[len(recs)-1].Position.Incarnation)
}
