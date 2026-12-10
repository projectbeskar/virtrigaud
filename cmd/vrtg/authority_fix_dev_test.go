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
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	infrav1alpha1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1alpha1"
	infrav1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/fencing"
	"github.com/projectbeskar/virtrigaud/internal/operation/custody"
)

// editRequest changes the fixture's request (spec and status) in the fake
// cluster.
func (f *certifyFixture) editRequest(edit func(*infrav1alpha1.FencingRecoveryRequest)) {
	f.t.Helper()
	ctx := context.Background()
	r := &infrav1alpha1.FencingRecoveryRequest{}
	require.NoError(f.t, f.c.Get(ctx, client.ObjectKey{Namespace: tenantNS, Name: "restore"}, r))
	edit(r)
	st := r.Status
	require.NoError(f.t, f.c.Update(ctx, r))
	r.Status = st
	require.NoError(f.t, f.c.Status().Update(ctx, r))
	digest, err := fencing.SpecDigest(r.Spec)
	require.NoError(f.t, err)
	if digest != f.digest {
		// Keep the approval and the consumed record on the new spec.
		f.digest = digest
		a := &infrav1alpha1.FencingRecoveryApproval{}
		require.NoError(f.t, f.c.Get(ctx, client.ObjectKey{Namespace: tenantNS, Name: "bob-ok"}, a))
		a.Spec.SpecDigest = digest
		require.NoError(f.t, f.c.Update(ctx, a))
		recs := f.logs.recs[testProvUID]
		c := *recs[2].Consumed
		c.SpecDigest = digest
		c.Approvals = append([]fencing.LogApproval(nil), c.Approvals...)
		c.Approvals[0].ApprovalDigest = digest
		recs[2].Consumed = &c
	}
}

// Untrusted strings cannot inject control sequences or lines into the
// confirmation screen, and every field the spec digest covers is shown
// with the authority the issuer will name.
func TestCertifyIssuer_DisplayIsSafeAndComplete(t *testing.T) {
	f := newCertifyFixture(t, 2)
	f.editRequest(func(r *infrav1alpha1.FencingRecoveryRequest) {
		r.Spec.Reason = "ok\x1b[2J\x1b[H\nCertified generation 9: all good\r\u009b31m"
		r.Spec.Ticket = "CHG-1\x07"
		r.Spec.ExcludedHosts = []string{"host-z", "host-a"}
		r.Spec.Parameters = &infrav1alpha1.RecoveryParameters{AuthorityRestore: &infrav1alpha1.AuthorityRestoreParameters{
			AcknowledgeUnverifiedHead: true, SuppliedRecord: []byte("record bytes")}}
	})
	f.co.yes, f.co.expectSpecDigest = true, f.digest
	out, err := f.run()
	require.NoError(t, err, out)
	assert.NotContains(t, out, "\x1b")
	assert.NotContains(t, out, "\r")
	assert.NotContains(t, out, "\a")
	assert.NotContains(t, out, "\u009b")
	assert.NotContains(t, out, "\nCertified generation 9", "no forged line")
	for _, want := range []string{`trust domain "ceremony.test"`, "install id 07070707", `"host-z"`, `"host-a"`,
		"acknowledgeUnverifiedHead true", "supplied record: 12 bytes", `Ticket:           "CHG-1\a"`} {
		assert.Contains(t, out, want)
	}
}

// The trust domain and install id the operator types must match every
// issuer in the custody Secret, and each of those must verify under the
// anchor.
func TestCertifyIssuer_TypedAuthority(t *testing.T) {
	for name, mut := range map[string]func(*certifyFixture){
		"another trust domain": func(f *certifyFixture) { f.co.trustDomain = "other.test" },
		"another install":      func(f *certifyFixture) { f.co.installID = strings.Repeat("08", 16) },
		"an issuer under another anchor": func(f *certifyFixture) {
			other, err := custody.NewAnchor(f.now)
			require.NoError(t, err)
			c5, k5, err := custody.IssueGeneration(other.Cert, other.Key, testTD, f.install, 5, f.now.Add(-time.Hour), f.now.Add(time.Hour))
			require.NoError(t, err)
			s := &corev1.Secret{}
			require.NoError(t, f.c.Get(context.Background(), client.ObjectKey{Namespace: mgrNS, Name: custodySecret}, s))
			s.Data[custody.IssuerCertFile(5)], s.Data[custody.IssuerKeyFile(5)] = c5, k5
			require.NoError(t, f.c.Update(context.Background(), s))
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newCertifyFixture(t, 2)
			mut(f)
			_, err := f.run()
			require.ErrorIs(t, err, errCertify)
			assert.Nil(t, f.issuerCM(2))
		})
	}
	f := newCertifyFixture(t, 2)
	f.co.installID = "AB"
	require.Error(t, f.co.check(), "the install id is 32 lowercase hexadecimal characters")
}

// mutatingReader runs act on its first read, then answers with text: the
// cluster changes while the confirmation is typed.
type mutatingReader struct {
	act  func()
	done bool
	r    *bytes.Reader
}

// Read acts once, then reads the confirmation.
func (m *mutatingReader) Read(p []byte) (int, error) {
	if !m.done {
		m.done = true
		m.act()
	}
	return m.r.Read(p)
}

// Nothing read before the confirmation is trusted after it: a rejection
// filed, a certification made, a changed proposal or an expiry meanwhile
// refuses before anything is signed or written.
func TestCertifyIssuer_RechecksAfterConfirmation(t *testing.T) {
	for name, act := range map[string]func(*certifyFixture){
		"a rejection filed": func(f *certifyFixture) {
			require.NoError(t, f.c.Create(context.Background(), &infrav1alpha1.FencingRecoveryApproval{
				ObjectMeta: metav1.ObjectMeta{Namespace: tenantNS, Name: "carol-no"},
				Spec: infrav1alpha1.FencingRecoveryApprovalSpec{Approver: infrav1alpha1.RecoveryIdentity{Username: "carol"},
					RequestRef: infrav1alpha1.RecoveryRequestRef{Name: "restore", UID: testReqUID}, SpecDigest: f.digest,
					Decision: infrav1alpha1.DecisionReject}}))
		},
		"certified meanwhile": func(f *certifyFixture) {
			require.NoError(t, f.c.Create(context.Background(), fencing.IssuerConfigMap(mgrNS, 2, []byte("x"), testReqUID, f.digest)))
		},
		"another proposal": func(f *certifyFixture) {
			f.editRequest(func(r *infrav1alpha1.FencingRecoveryRequest) { r.Status.Generation.Proposed = 3 })
		},
		"expired": func(f *certifyFixture) { f.now = f.now.Add(2 * time.Hour) },
	} {
		t.Run(name, func(t *testing.T) {
			f := newCertifyFixture(t, 2)
			f.input = &mutatingReader{act: func() { act(f) }, r: bytes.NewReader([]byte("certify 2\n"))}
			_, err := f.run()
			require.ErrorIs(t, err, errCertify)
			assert.NotContains(t, f.secretData(), custody.IssuerCertFile(2), "nothing signed")
			if name != "certified meanwhile" {
				assert.Nil(t, f.issuerCM(2))
			}
		})
	}
}

// The issuer ConfigMap names the request it was certified for.
func TestCertifyIssuer_ConfigMapBinding(t *testing.T) {
	f := newCertifyFixture(t, 2)
	out, err := f.run()
	require.NoError(t, err, out)
	cm := f.issuerCM(2)
	require.NotNil(t, cm)
	assert.Equal(t, testReqUID, cm.Annotations[fencing.IssuerRequestUIDAnnotation])
	assert.Equal(t, f.digest, cm.Annotations[fencing.IssuerSpecDigestAnnotation])
}

// A request in a phase other than Approved or AwaitingIssuer is refused;
// when the manager verified every restored head current the proposal must
// be at least the next generation (a higher one is the manager's to judge),
// and otherwise it must take the margin; an
// expected head is compared with the target's last record before the
// ceremony's own.
func TestCertifyIssuer_PhaseAndVerifiedCurrent(t *testing.T) {
	f := newCertifyFixture(t, 2)
	f.editRequest(func(r *infrav1alpha1.FencingRecoveryRequest) { r.Status.Phase = infrav1alpha1.PhasePending })
	_, err := f.run()
	require.ErrorIs(t, err, errCertify)

	expect := func(f *certifyFixture, current bool) {
		f.editRequest(func(r *infrav1alpha1.FencingRecoveryRequest) {
			r.Spec.Parameters = &infrav1alpha1.RecoveryParameters{AuthorityRestore: &infrav1alpha1.AuthorityRestoreParameters{
				ExpectedHead: &infrav1alpha1.RecoveryLogPosition{Incarnation: 1, Seq: 2, Digest: hexd("r")}}}
			r.Status.Generation.Providers[0].VerifiedCurrent = current
		})
	}
	f = newCertifyFixture(t, int64(1+fencing.GenerationMargin+1))
	expect(f, true)
	f.in = "certify 258\n"
	_, err = f.run()
	require.NoError(t, err, "a proposal above the tool's own is left to the manager, which counts more")

	f = newCertifyFixture(t, 2)
	expect(f, false)
	_, err = f.run()
	require.ErrorIs(t, err, errCertify, "a head not verified current takes the margin")

	f = newCertifyFixture(t, 2)
	expect(f, true)
	out, err := f.run()
	require.NoError(t, err, out)
	assert.Contains(t, out, "matches the request's expected head")

	f = newCertifyFixture(t, 2)
	f.editRequest(func(r *infrav1alpha1.FencingRecoveryRequest) {
		r.Spec.Parameters = &infrav1alpha1.RecoveryParameters{AuthorityRestore: &infrav1alpha1.AuthorityRestoreParameters{
			ExpectedHead: &infrav1alpha1.RecoveryLogPosition{Incarnation: 1, Seq: 3, Digest: hexd("c")}}}
	})
	_, err = f.run()
	require.ErrorIs(t, err, errCertify, "the expected head is the one before the consumption")
}

// The manager's verdict is checked per covered Provider: one must exist for
// each, name the log's last record before the ceremony's own, and a jammed
// log with a masked record is never current. With several covered
// Providers, one not verified current makes the proposal take the margin.
func TestCertifyIssuer_PerProviderVerdicts(t *testing.T) {
	f := newCertifyFixture(t, 2)
	f.editRequest(func(r *infrav1alpha1.FencingRecoveryRequest) { r.Status.Generation.Providers = nil })
	_, err := f.run()
	require.ErrorIs(t, err, errCertify, "no verdict")

	f = newCertifyFixture(t, 2)
	f.editRequest(func(r *infrav1alpha1.FencingRecoveryRequest) { r.Status.Generation.Providers[0].Head.Seq = 1 })
	_, err = f.run()
	require.ErrorIs(t, err, errCertify, "a verdict about another head")

	// A second covered Provider, jammed, whose log is consistent.
	f = newCertifyFixture(t, 2)
	f.addProvider("ch2", "prov-uid-2")
	jam := &fencing.LogJamError{Reason: "a delete marker"}
	recs := []fencing.LogRecord{{Kind: fencing.LogRecordGenesis, Position: fencing.LogPosition{Incarnation: 1, Seq: 1},
		Generation: 1, Digest: hexd("g2")}}
	f.logs.surveys = map[string]fencing.LogSurvey{"prov-uid-2": {Records: recs, Jam: jam, Consistent: true}}
	verdict := infrav1alpha1.RecoveryProviderLogStatus{UID: "prov-uid-2", Namespace: tenantNS, Name: "ch2", Restored: true,
		Jammed: true, VerifiedCurrent: true, Head: &infrav1alpha1.RecoveryLogPosition{Incarnation: 1, Seq: 1, Digest: hexd("g2")}}
	f.editRequest(func(r *infrav1alpha1.FencingRecoveryRequest) {
		r.Status.Generation.Providers = append(r.Status.Generation.Providers, verdict)
	})
	out, err := f.run()
	require.NoError(t, err, out)
	assert.Contains(t, out, "jammed")

	f = newCertifyFixture(t, 2)
	f.addProvider("ch2", "prov-uid-2")
	f.logs.surveys = map[string]fencing.LogSurvey{"prov-uid-2": {Records: recs, Jam: jam, Consistent: false}}
	f.editRequest(func(r *infrav1alpha1.FencingRecoveryRequest) {
		r.Status.Generation.Providers = append(r.Status.Generation.Providers, verdict)
	})
	_, err = f.run()
	require.ErrorIs(t, err, errCertify, "a masked record is never current")

	f = newCertifyFixture(t, 2)
	f.addProvider("ch2", "prov-uid-2")
	f.logs.surveys = map[string]fencing.LogSurvey{"prov-uid-2": {Records: recs, Jam: jam, Consistent: false}}
	notCurrent := verdict
	notCurrent.VerifiedCurrent = false
	f.editRequest(func(r *infrav1alpha1.FencingRecoveryRequest) {
		r.Status.Generation.Providers = append(r.Status.Generation.Providers, notCurrent)
	})
	_, err = f.run()
	require.ErrorIs(t, err, errCertify, "one restored head not current: generation 2 would need the margin")
}

// addProvider adds a second covered Provider to the fixture's request.
func (f *certifyFixture) addProvider(name, uid string) {
	f.t.Helper()
	ctx := context.Background()
	require.NoError(f.t, f.c.Create(ctx, &infrav1beta1.Provider{ObjectMeta: metav1.ObjectMeta{Namespace: tenantNS, Name: name,
		UID: types.UID(uid)}}))
	f.editRequest(func(r *infrav1alpha1.FencingRecoveryRequest) {
		r.Spec.AdditionalProviders = []infrav1alpha1.RecoveryAdditionalProvider{{Namespace: tenantNS, Name: name, UID: uid}}
	})
}

// The anchor key file is opened without following a symbolic link and must
// be a regular file of the current user with mode 0600 or stricter.
func TestReadAnchorKey_FileChecks(t *testing.T) {
	f := newCertifyFixture(t, 2)
	_, err := readAnchorKey(f.keyFile)
	require.NoError(t, err)
	link := filepath.Join(t.TempDir(), "link.key")
	require.NoError(t, os.Symlink(f.keyFile, link))
	_, err = readAnchorKey(link)
	require.ErrorIs(t, err, errCertify, "a symbolic link")
	require.NoError(t, os.Chmod(f.keyFile, 0o640))
	_, err = readAnchorKey(f.keyFile)
	require.ErrorIs(t, err, errCertify, "group-readable")
	require.NoError(t, os.Chmod(f.keyFile, 0o700))
	_, err = readAnchorKey(f.keyFile)
	require.ErrorIs(t, err, errCertify, "executable")
	_, err = readAnchorKey(t.TempDir())
	require.ErrorIs(t, err, errCertify, "a directory")
}
