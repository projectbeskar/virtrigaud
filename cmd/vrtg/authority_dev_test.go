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
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	infrav1alpha1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1alpha1"
	infrav1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/fencing"
	"github.com/projectbeskar/virtrigaud/internal/operation/custody"
)

const (
	testTD        = "ceremony.test"
	mgrNS         = "vr"
	tenantNS      = "tenant"
	testProvUID   = "prov-uid-1"
	testReqUID    = "req-uid-1"
	custodySecret = "custody"
)

// fakeSAR allows the users in allow; err fails every review; undecided
// answers every review with an evaluation error.
type fakeSAR struct {
	allow     map[string]bool
	err       error
	undecided bool
	calls     int
}

// Create answers.
func (f *fakeSAR) Create(_ context.Context, r *authorizationv1.SubjectAccessReview, _ metav1.CreateOptions) (*authorizationv1.SubjectAccessReview, error) {
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	out := r.DeepCopy()
	if f.undecided {
		out.Status.EvaluationError = "webhook timed out"
		return out, nil
	}
	out.Status.Allowed = f.allow[r.Spec.User]
	return out, nil
}

// fakeLogs returns recs for every Provider; a Provider in surveys is a
// jammed log (ReadRecords fails, Survey answers it).
type fakeLogs struct {
	recs    map[string][]fencing.LogRecord
	err     error
	surveys map[string]fencing.LogSurvey
	// maxGen is the highest generation a readable log's survey reports.
	maxGen uint64
}

// ReadRecords returns the Provider's records.
func (f fakeLogs) ReadRecords(_ context.Context, uid string) ([]fencing.LogRecord, error) {
	if _, ok := f.surveys[uid]; ok {
		return nil, fencing.ErrLogJammed
	}
	return f.recs[uid], f.err
}

// Survey returns the Provider's survey.
func (f fakeLogs) Survey(_ context.Context, uid string) (fencing.LogSurvey, error) {
	s, ok := f.surveys[uid]
	if !ok {
		return fencing.LogSurvey{Records: f.recs[uid], MaxGeneration: f.maxGen}, f.err
	}
	return s, nil
}

// hexd is a SHA-256 digest of s in hex.
func hexd(s string) string {
	d := sha256.Sum256([]byte(s))
	return hex.EncodeToString(d[:])
}

// certifyFixture is a cluster with a request proposing generation 2, its
// approval, a custody Secret holding generation 1, and an authority log
// that consumed the request.
type certifyFixture struct {
	t       *testing.T
	c       client.Client
	sar     *fakeSAR
	logs    fakeLogs
	anchor  *custody.Anchor
	keyFile string
	install []byte
	digest  string
	co      certifyOptions
	in      string
	input   io.Reader
	now     time.Time
}

func newCertifyFixture(t *testing.T, proposed int64) *certifyFixture {
	t.Helper()
	return newCertifyFixtureWith(t, proposed, nil)
}

// newCertifyFixtureWith is newCertifyFixture with the request edited by
// edit before anything is derived from it.
func newCertifyFixtureWith(t *testing.T, proposed int64, edit func(*infrav1alpha1.FencingRecoveryRequest)) *certifyFixture {
	t.Helper()
	now := time.Now()
	a, err := custody.NewAnchor(now)
	require.NoError(t, err)
	install := bytes.Repeat([]byte{7}, 16)
	c1, k1, err := custody.IssueGeneration(a.Cert, a.Key, testTD, install, 1, now.Add(-time.Hour), now.Add(24*time.Hour))
	require.NoError(t, err)
	keyPEM, err := custody.EncodeKey(a.Key)
	require.NoError(t, err)
	keyFile := filepath.Join(t.TempDir(), "anchor.key")
	require.NoError(t, os.WriteFile(keyFile, keyPEM, 0o600))

	alice := infrav1alpha1.RecoveryIdentity{Username: "alice", UID: "u-alice", Groups: []string{"team-a"}}
	req := &infrav1alpha1.FencingRecoveryRequest{
		ObjectMeta: metav1.ObjectMeta{Namespace: tenantNS, Name: "restore", UID: types.UID(testReqUID)},
		Spec: infrav1alpha1.FencingRecoveryRequestSpec{Requester: alice, Action: infrav1alpha1.ActionAuthorityRestore,
			ProviderRef: infrav1alpha1.RecoveryProviderRef{Name: "ch"}, ProviderUID: testProvUID, Reason: "etcd restored",
			NotAfter: metav1.NewTime(now.Add(time.Hour))},
		Status: infrav1alpha1.FencingRecoveryRequestStatus{Phase: infrav1alpha1.PhaseAwaitingIssuer,
			Generation: &infrav1alpha1.RecoveryGenerationStatus{Proposed: proposed, Providers: []infrav1alpha1.RecoveryProviderLogStatus{{
				UID: testProvUID, Namespace: tenantNS, Name: "ch", Restored: true, VerifiedCurrent: proposed == 2,
				Reason: "the head is not the floor record's applied position",
				Head:   &infrav1alpha1.RecoveryLogPosition{Incarnation: 1, Seq: 2, Digest: hexd("r")}}}}},
	}
	if edit != nil {
		edit(req)
	}
	digest, err := fencing.SpecDigest(req.Spec)
	require.NoError(t, err)
	appr := &infrav1alpha1.FencingRecoveryApproval{
		ObjectMeta: metav1.ObjectMeta{Namespace: tenantNS, Name: "bob-ok"},
		Spec: infrav1alpha1.FencingRecoveryApprovalSpec{Approver: infrav1alpha1.RecoveryIdentity{Username: "bob", UID: "u-bob"},
			RequestRef: infrav1alpha1.RecoveryRequestRef{Name: "restore", UID: testReqUID}, SpecDigest: digest,
			Decision: infrav1alpha1.DecisionApprove},
	}
	prov := &infrav1beta1.Provider{ObjectMeta: metav1.ObjectMeta{Namespace: tenantNS, Name: "ch", UID: types.UID(testProvUID)}}
	sec := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: mgrNS, Name: custodySecret}, Data: map[string][]byte{
		custody.FileAnchor: custody.EncodeCert(a.Cert), custody.IssuerCertFile(1): c1, custody.IssuerKeyFile(1): k1}}
	s := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(s))
	require.NoError(t, infrav1alpha1.AddToScheme(s))
	require.NoError(t, infrav1beta1.AddToScheme(s))
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(req, appr, prov, sec).WithStatusSubresource(req).Build()
	// The fake client drops status on create: write it.
	require.NoError(t, c.Status().Update(context.Background(), req))

	consumed := fencing.ConsumedRequest{RequestUID: testReqUID, SpecDigest: digest, Approvals: []fencing.LogApproval{
		{ApprovalUID: testReqUID, ApprovalDigest: digest, IdentityDigest: hexd("alice")},
		{ApprovalUID: "appr", ApprovalDigest: hexd("appr"), IdentityDigest: hexd("bob")}}}
	recs := []fencing.LogRecord{
		{Kind: fencing.LogRecordGenesis, Position: fencing.LogPosition{Incarnation: 1, Seq: 1}, Generation: 1, Digest: hexd("g")},
		{Kind: fencing.LogRecordReserve, Position: fencing.LogPosition{Incarnation: 1, Seq: 2}, Generation: 1, Counter: 2, Digest: hexd("r")},
		{Kind: fencing.LogRecordRequestConsumed, Position: fencing.LogPosition{Incarnation: 1, Seq: 3}, Generation: 1,
			Consumed: &consumed, Digest: hexd("c")},
	}
	return &certifyFixture{t: t, c: c, sar: &fakeSAR{allow: map[string]bool{"alice": true, "bob": true}},
		logs: fakeLogs{recs: map[string][]fencing.LogRecord{testProvUID: recs}}, anchor: a, keyFile: keyFile, install: install,
		digest: digest, in: "certify 2\n", now: now,
		co: certifyOptions{request: tenantNS + "/restore", managerNamespace: mgrNS, custodySecret: mgrNS + "/" + custodySecret,
			anchorKeyFile: keyFile, validity: 24 * time.Hour, profile: string(fencing.RecoveryProfileStandard),
			trustDomain: testTD, installID: hex.EncodeToString(install),
			log: fencing.LogFlags{Bucket: "b", Prefix: fencing.DefaultLogPrefix}}}
}

// run runs certify-issuer and returns its output.
func (f *certifyFixture) run() (string, error) {
	f.t.Helper()
	ctx := context.Background()
	require.NoError(f.t, f.co.check())
	key, err := readAnchorKey(f.co.anchorKeyFile)
	if err != nil {
		return "", err
	}
	install, err := hex.DecodeString(f.co.installID)
	require.NoError(f.t, err)
	cust, err := loadSecretCustody(ctx, f.c, mgrNS, custodySecret, key, f.co.trustDomain, install)
	if err != nil {
		return "", err
	}
	var out bytes.Buffer
	var in io.Reader = strings.NewReader(f.in)
	if f.input != nil {
		in = f.input
	}
	env := certifyEnv{c: f.c, sar: f.sar, custody: cust, now: func() time.Time { return f.now }, in: in, out: &out,
		logs: func(string, []byte, *x509.Certificate) (recordReader, error) { return f.logs, nil }}
	err = runCertifyIssuer(ctx, env, f.co)
	return out.String(), err
}

// issuerCM reads generation g's issuer ConfigMap (nil when absent).
func (f *certifyFixture) issuerCM(g uint64) *corev1.ConfigMap {
	f.t.Helper()
	cm := &corev1.ConfigMap{}
	if err := f.c.Get(context.Background(), client.ObjectKey{Namespace: mgrNS, Name: fencing.IssuerConfigMapName(g)}, cm); err != nil {
		return nil
	}
	return cm
}

// secretData reads the custody Secret's data.
func (f *certifyFixture) secretData() map[string][]byte {
	f.t.Helper()
	s := &corev1.Secret{}
	require.NoError(f.t, f.c.Get(context.Background(), client.ObjectKey{Namespace: mgrNS, Name: custodySecret}, s))
	return s.Data
}

// The ceremony shows what it rests on, and on confirmation signs generation
// 2's issuer with the anchor: the key goes into the custody Secret (and
// the sidecar's loader accepts the directory it makes), the certificate
// into the issuer ConfigMap, and both verify.
func TestCertifyIssuer_Certifies(t *testing.T) {
	f := newCertifyFixture(t, 2)
	out, err := f.run()
	require.NoError(t, err, out)
	for _, want := range []string{testReqUID, f.digest, "authority_restore", "alice", `"bob-ok" by "bob"`, "counted",
		"request_consumed at 1/3", "old head 1/2", "verified current", "Proposed g is the next generation", "Certified generation 2"} {
		assert.Contains(t, out, want)
	}
	cm := f.issuerCM(2)
	require.NotNil(t, cm)
	cert, err := fencing.ParseIssuerCertPEM([]byte(cm.Data[fencing.IssuerConfigMapKey]))
	require.NoError(t, err)
	_, err = fencing.VerifyIssuerCertificate(cert, []*x509.Certificate{f.anchor.Cert}, testTD, f.install, 2, f.now)
	require.NoError(t, err)
	data := f.secretData()
	require.Contains(t, data, custody.IssuerKeyFile(2))
	assert.Equal(t, cm.Data[fencing.IssuerConfigMapKey], string(data[custody.IssuerCertFile(2)]))
	assert.NotContains(t, out, "PRIVATE KEY", "no key material in the output")

	dir := t.TempDir()
	for k, v := range data {
		require.NoError(t, os.WriteFile(filepath.Join(dir, k), v, 0o400))
	}
	b, err := custody.LoadSecretBackend(dir, f.now)
	require.NoError(t, err)
	assert.Equal(t, []uint64{1, 2}, b.Generations(), "the signer sidecar loads the new generation")

	_, err = f.run()
	require.ErrorIs(t, err, errCertify, "a second run finds generation 2 certified")
}

// Nothing is written without the confirmation, or with --yes and a spec
// digest other than the request's.
func TestCertifyIssuer_Confirmation(t *testing.T) {
	f := newCertifyFixture(t, 2)
	f.in = "yes\n"
	_, err := f.run()
	require.ErrorIs(t, err, errCertify)
	assert.Nil(t, f.issuerCM(2))
	assert.NotContains(t, f.secretData(), custody.IssuerCertFile(2))

	f.co.yes = false
	f.co.expectSpecDigest = hexd("other")
	_, err = f.run()
	require.ErrorIs(t, err, errCertify)

	f.co.yes, f.co.expectSpecDigest = true, ""
	require.Error(t, f.co.check(), "--yes needs --expect-spec-digest")
	f.co.expectSpecDigest = f.digest
	f.in = ""
	out, err := f.run()
	require.NoError(t, err, out)
	assert.NotNil(t, f.issuerCM(2))
}

// The authorisation checks run with the user's own credentials and fail
// closed: a review that cannot be made, an undecided one, a requester the
// authorizer denies, and too few authorised approvers refuse.
func TestCertifyIssuer_AuthorisationFailsClosed(t *testing.T) {
	for name, mut := range map[string]func(*certifyFixture){
		"reviews forbidden": func(f *certifyFixture) { f.sar.err = errors.New("forbidden: cannot create subjectaccessreviews") },
		"undecided":         func(f *certifyFixture) { f.sar.undecided = true },
		"requester denied":  func(f *certifyFixture) { f.sar.allow["alice"] = false },
		"approver denied":   func(f *certifyFixture) { f.sar.allow["bob"] = false },
		"regulated profile": func(f *certifyFixture) { f.co.profile = string(fencing.RecoveryProfileRegulated) },
	} {
		t.Run(name, func(t *testing.T) {
			f := newCertifyFixture(t, 2)
			mut(f)
			_, err := f.run()
			require.ErrorIs(t, err, errCertify)
			assert.Nil(t, f.issuerCM(2))
		})
	}
}

// The authority log and the generation checks refuse: a request no log
// records as consumed, a consumed record for another spec, a log that
// cannot be read, a proposal not above the certified generations or beyond
// the margin, no proposal, a Provider with another uid.
func TestCertifyIssuer_Refusals(t *testing.T) {
	for name, tc := range map[string]struct {
		proposed int64
		mut      func(*certifyFixture)
	}{
		"not consumed": {2, func(f *certifyFixture) {
			f.logs.recs[testProvUID] = f.logs.recs[testProvUID][:2]
		}},
		"consumed for another spec": {2, func(f *certifyFixture) {
			r := f.logs.recs[testProvUID][2]
			c := *r.Consumed
			c.SpecDigest = hexd("other")
			r.Consumed = &c
			f.logs.recs[testProvUID][2] = r
		}},
		"log unreadable":  {2, func(f *certifyFixture) { f.logs.err = errors.New("authority log jammed") }},
		"not above":       {1, nil},
		"beyond margin":   {int64(1 + fencing.GenerationMargin + 2), nil},
		"no proposal":     {0, nil},
		"expired request": {2, func(f *certifyFixture) { f.now = f.now.Add(2 * time.Hour) }},
		"another provider uid": {2, func(f *certifyFixture) {
			p := &infrav1beta1.Provider{}
			require.NoError(t, f.c.Get(context.Background(), client.ObjectKey{Namespace: tenantNS, Name: "ch"}, p))
			require.NoError(t, f.c.Delete(context.Background(), p))
			require.NoError(t, f.c.Create(context.Background(), &infrav1beta1.Provider{
				ObjectMeta: metav1.ObjectMeta{Namespace: tenantNS, Name: "ch", UID: "another"}}))
		}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newCertifyFixture(t, tc.proposed)
			if tc.mut != nil {
				tc.mut(f)
			}
			_, err := f.run()
			require.Error(t, err)
			assert.Nil(t, f.issuerCM(uint64(max(tc.proposed, 1))))
		})
	}

	// Within the margin is accepted (an unverified restore).
	f := newCertifyFixture(t, int64(1+fencing.GenerationMargin+1))
	f.in = "certify 258\n"
	out, err := f.run()
	require.NoError(t, err, out)
	assert.Contains(t, out, "NOT verified current")
}

// A run that stopped after writing the custody Secret resumes: the issuer
// already there is checked and its certificate published.
func TestCertifyIssuer_Resumes(t *testing.T) {
	f := newCertifyFixture(t, 2)
	c2, k2, err := custody.IssueGeneration(f.anchor.Cert, f.anchor.Key, testTD, f.install, 2, f.now.Add(-time.Hour),
		f.now.Add(time.Hour))
	require.NoError(t, err)
	s := &corev1.Secret{}
	require.NoError(t, f.c.Get(context.Background(), client.ObjectKey{Namespace: mgrNS, Name: custodySecret}, s))
	s.Data[custody.IssuerCertFile(2)], s.Data[custody.IssuerKeyFile(2)] = c2, k2
	require.NoError(t, f.c.Update(context.Background(), s))
	out, err := f.run()
	require.NoError(t, err, out)
	assert.Contains(t, out, "resumed run")
	assert.Equal(t, string(c2), f.issuerCM(2).Data[fencing.IssuerConfigMapKey])
}

// The anchor key file must be private and match the custody Secret's
// anchor.
func TestCertifyIssuer_AnchorKey(t *testing.T) {
	f := newCertifyFixture(t, 2)
	require.NoError(t, os.Chmod(f.keyFile, 0o644))
	_, err := readAnchorKey(f.keyFile)
	require.ErrorIs(t, err, errCertify)

	other, err := custody.NewAnchor(f.now)
	require.NoError(t, err)
	pemKey, err := custody.EncodeKey(other.Key)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(f.keyFile, pemKey, 0o600))
	_, err = f.run()
	require.ErrorIs(t, err, errCertify)
}

// The flags are checked before anything is read.
func TestCertifyOptions_Check(t *testing.T) {
	f := newCertifyFixture(t, 2)
	co := f.co
	co.log.Bucket = ""
	require.Error(t, co.check(), "the tool reads the log itself")
	co = f.co
	co.request = ""
	require.Error(t, co.check())
	co = f.co
	co.profile = "lax"
	require.Error(t, co.check())
	_, _, err := splitRef("a/b/c", flagRequest)
	require.Error(t, err)
}

// newResetCertifyFixture is a clock_floor_reset request proposing
// generation 2 that leads the batch of generation 2 its Provider's log
// leaves open; the manager publishes no verdict on a head.
func newResetCertifyFixture(t *testing.T) *certifyFixture {
	t.Helper()
	f := newCertifyFixtureWith(t, 2, func(r *infrav1alpha1.FencingRecoveryRequest) {
		r.Spec.Action = infrav1alpha1.ActionClockFloorReset
		r.Spec.Parameters = &infrav1alpha1.RecoveryParameters{ClockFloorReset: &infrav1alpha1.ClockFloorResetParameters{
			Host: "h1", ObservedFloor: metav1.NewTime(time.Now().Add(365 * 24 * time.Hour).Truncate(time.Second))}}
		r.Status.Generation.Providers = nil
	})
	b := fencing.GenerationBatchOpen{Generation: 2, Cause: fencing.CauseClockFloorReset, RequestUIDs: []string{testReqUID},
		LeadRequestUID: testReqUID}
	f.logs.recs[testProvUID] = append(f.logs.recs[testProvUID], fencing.LogRecord{Kind: fencing.LogRecordGenerationBatchOpen,
		Position: fencing.LogPosition{Incarnation: 1, Seq: 4}, Generation: 1, BatchOpen: &b, Digest: hexd("o")})
	return f
}

// A clock_floor_reset request is certified for the generation batch it
// leads: no restored head, no verdict, but every covered log must leave the
// batch of the proposed generation open, of cause clock_floor_reset, led by
// the request; the tool's own proposal counts the generation of every other
// batch the logs name.
func TestCertifyIssuer_ResetBatch(t *testing.T) {
	f := newResetCertifyFixture(t)
	out, err := f.run()
	require.NoError(t, err, out)
	for _, want := range []string{"clock_floor_reset", "open clock-floor reset batch 2 of 1 requests, led by this request",
		"Certified generation 2"} {
		assert.Contains(t, out, want)
	}
	assert.NotNil(t, f.issuerCM(2))

	for name, mut := range map[string]func(*certifyFixture){
		"no open batch": func(f *certifyFixture) {
			recs := f.logs.recs[testProvUID]
			f.logs.recs[testProvUID] = recs[:len(recs)-1]
		},
		"batch of another generation": func(f *certifyFixture) {
			recs := f.logs.recs[testProvUID]
			b := *recs[len(recs)-1].BatchOpen
			b.Generation = 3
			recs[len(recs)-1].BatchOpen = &b
		},
		"batch led by another request": func(f *certifyFixture) {
			recs := f.logs.recs[testProvUID]
			b := *recs[len(recs)-1].BatchOpen
			b.RequestUIDs, b.LeadRequestUID = []string{"other", testReqUID}, "other"
			recs[len(recs)-1].BatchOpen = &b
		},
		"an older batch took the generation": func(f *certifyFixture) {
			// A batch of generation 2 was abandoned earlier; its
			// generation is never used again, so the tool computes 3.
			recs := f.logs.recs[testProvUID]
			open := recs[len(recs)-1]
			old := fencing.GenerationBatchOpen{Generation: 2, Cause: fencing.CauseClockFloorReset, RequestUIDs: []string{"old"},
				LeadRequestUID: "old"}
			b := *open.BatchOpen
			b.Generation = 3
			open.BatchOpen = &b
			f.logs.recs[testProvUID] = append(recs[:len(recs)-1],
				fencing.LogRecord{Kind: fencing.LogRecordGenerationBatchOpen, Position: fencing.LogPosition{Incarnation: 1, Seq: 4},
					Generation: 1, BatchOpen: &old},
				fencing.LogRecord{Kind: fencing.LogRecordGenerationBatchClose, Position: fencing.LogPosition{Incarnation: 1, Seq: 5},
					Generation: 1, BatchClose: &fencing.GenerationBatchClose{Generation: 2, Cause: fencing.CauseClockFloorReset,
						Abandoned: true}})
			open.Position = fencing.LogPosition{Incarnation: 1, Seq: 6}
			f.logs.recs[testProvUID] = append(f.logs.recs[testProvUID], open)
		},
		"jammed log": func(f *certifyFixture) {
			f.logs.surveys = map[string]fencing.LogSurvey{testProvUID: {Records: f.logs.recs[testProvUID],
				Jam: &fencing.LogJamError{Reason: "a record does not verify"}, Consistent: true}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newResetCertifyFixture(t)
			mut(f)
			out, err := f.run()
			require.ErrorIs(t, err, errCertify, out)
			assert.Nil(t, f.issuerCM(2))
		})
	}
}
