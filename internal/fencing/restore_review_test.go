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
	"encoding/pem"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	infrav1alpha1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1alpha1"
)

// jamCh puts a delete marker after ch's head (a jammed but consistent log).
func (f *restoreFixture) jamCh() {
	f.t.Helper()
	uid := string(f.provider.UID)
	f.log.srv.PutDeleteMarker(f.log.key(uid, floorOf(f.t, f.admin, f.ns, uid).applied.Next()))
}

// boundConfigMap creates generation g's issuer ConfigMap with cert, bound
// to req.
func (f *restoreFixture) boundConfigMap(req *infrav1alpha1.FencingRecoveryRequest, g uint64, certPEM []byte) {
	f.t.Helper()
	digest, err := SpecDigest(req.Spec)
	require.NoError(f.t, err)
	_, err = f.admin.CoreV1().ConfigMaps(f.ns).Create(context.Background(), IssuerConfigMap(f.ns, g, certPEM, string(req.UID), digest),
		metav1.CreateOptions{})
	require.NoError(f.t, err)
}

// An issuer ConfigMap bound to the request is accepted only for the
// generation the executor proposes itself (guard
// fencing-exec-fresh-generation): a ceremony principal who certifies
// another generation fails the request. The restored log takes the
// request's consumed record, so the ceremony resumes from the log.
func TestRestore_BoundGenerationMustBeFresh(t *testing.T) {
	f := newRestoreFixture(t)
	req := f.runToAwaitingIssuer(nil)
	require.Equal(t, int64(2), req.Status.Generation.Proposed)
	cert := f.custody.certify(5)
	f.boundConfigMap(req, 5, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw}))
	require.NoError(t, f.reconcile(req))
	req = f.get(req)
	require.Equal(t, infrav1alpha1.PhaseFailed, req.Status.Phase, "%+v", execCondition(req))
	assert.Contains(t, execCondition(req).Message, "proposes 2")
	assert.Equal(t, uint64(1), leaseGen(t, f.admin, f.ns))
}

// Every well-formed issuer ConfigMap name takes its generation, even when
// its certificate does not verify (guard fencing-exec-taken-names): the
// proposal moves past it.
func TestRestore_TakenIssuerNameIsSkipped(t *testing.T) {
	f := newRestoreFixture(t)
	f.jamCh()
	_, err := f.admin.CoreV1().ConfigMaps(f.ns).Create(context.Background(),
		IssuerConfigMap(f.ns, 2, []byte("not a certificate"), "someone", hexDigest("someone")), metav1.CreateOptions{})
	require.NoError(t, err)
	req := f.runToAwaitingIssuer(nil)
	assert.Equal(t, int64(3), req.Status.Generation.Proposed)
}

// One ceremony runs at a time (guard fencing-exec-one-ceremony): a second
// approved request is not consumed while the first waits for its issuer.
func TestRestore_OneCeremonyAtATime(t *testing.T) {
	f := newRestoreFixture(t)
	f.jamCh()
	first := f.runToAwaitingIssuer(nil)
	second := f.file(alice, "second", nil)
	f.approve(bob, second, infrav1alpha1.DecisionApprove, nil)
	require.NoError(t, f.reconcile(second))
	f.settle()
	require.NoError(t, f.reconcile(second))
	second = f.get(second)
	require.Equal(t, infrav1alpha1.PhaseApproved, second.Status.Phase)
	c := execCondition(second)
	require.NotNil(t, c)
	assert.Contains(t, c.Message, string(first.UID))
	assert.Contains(t, c.Message, "in progress")
}

// An issuer ConfigMap created after the request's notAfter is refused
// (guard fencing-exec-cert-before-not-after), also when the request's
// consumption is recorded in its log and the request is no longer expired.
func TestRestore_CertificateAfterNotAfter(t *testing.T) {
	f := newRestoreFixture(t)
	req := f.runToAwaitingIssuer(func(r *infrav1alpha1.FencingRecoveryRequest) {
		r.Spec.NotAfter = metav1.NewTime(time.Now().Add(3 * time.Second))
	})
	cert := f.custody.certify(2)
	time.Sleep(4 * time.Second) // the ConfigMap's creation time is the API server's
	f.boundConfigMap(req, 2, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw}))
	require.NoError(t, f.reconcile(req))
	req = f.get(req)
	require.Equal(t, infrav1alpha1.PhaseFailed, req.Status.Phase, "%+v", execCondition(req))
	assert.Contains(t, execCondition(req).Message, "after the request's notAfter")
	assert.NotEqual(t, HeldAwaitingIssuer, f.auth.Evaluate(context.Background(), string(f.provider.UID)).Reason)
}

// The ceremony never moves a floor record's applied position back (guard
// fencing-exec-floor-not-behind).
func TestRestore_FloorNeverMovesBack(t *testing.T) {
	f := newRestoreFixture(t)
	uid := string(f.other.UID)
	cur := floorOf(t, f.admin, f.ns, uid)
	tgt := ceremonyTarget{p: ProviderRef{Namespace: f.ns, Name: "other", UID: uid}, applied: at(1, 1)}
	require.Less(t, uint64(1), cur.applied.Seq)
	err := f.x.moveFloorFrom(context.Background(), tgt, 2, "2026-12-12T00:00:00Z", cur)
	require.Error(t, err)
	assert.Equal(t, cur.applied, floorOf(t, f.admin, f.ns, uid).applied)
}
