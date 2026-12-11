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
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	infrav1alpha1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1alpha1"
	infrav1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
)

// restoreEtcd leaves ch's log two records ahead of its floor record, as an
// etcd restore to before them does: a reservation and a revocation. It
// returns the revoked enrolment id.
func (f *restoreFixture) restoreEtcd() string {
	f.t.Helper()
	ctx := context.Background()
	uid := string(f.provider.UID)
	head := floorOf(f.t, f.admin, f.ns, uid).applied
	_, err := f.olog.Append(ctx, LogRecord{Kind: LogRecordReserve, InstallID: testInstallHex, ProviderUID: uid, Position: head.Next(),
		Generation: 1, Counter: 40, TermNonce: testNonce})
	require.NoError(f.t, err)
	id := testEnrolment(9)
	_, err = f.olog.Append(ctx, LogRecord{Kind: LogRecordRevokeHost, InstallID: testInstallHex, ProviderUID: uid,
		Position: head.Next().Next(), Generation: 1, HostID: f.ns + "/h-ch", EnrolmentID: id, TermNonce: testNonce})
	require.NoError(f.t, err)
	requireHeld(f.t, f.auth, uid, HeldLogAhead)
	return id
}

// newHost creates a Host of provider p named name.
func (f *restoreFixture) newHost(p *infrav1beta1.Provider, name string) {
	f.t.Helper()
	h := &infrav1beta1.Host{ObjectMeta: metav1.ObjectMeta{Namespace: f.ns, Name: name},
		Spec: infrav1beta1.HostSpec{ProviderRef: infrav1beta1.LocalObjectReference{Name: p.Name},
			PoolRef: infrav1beta1.LocalObjectReference{Name: "pool"}, Endpoint: "grpc://" + name + ".invalid:443"}}
	require.NoError(f.t, f.cl.Create(context.Background(), h))
}

// acknowledge makes a request acknowledge an unverified head.
func acknowledge(r *infrav1alpha1.FencingRecoveryRequest) {
	r.Spec.Parameters = &infrav1alpha1.RecoveryParameters{AuthorityRestore: &infrav1alpha1.AuthorityRestoreParameters{
		AcknowledgeUnverifiedHead: true}}
}

// After an etcd restore the restored head is not verified current: a
// request that does not acknowledge it is not consumed (guard
// fencing-exec-unverified-acknowledged); one that does takes the margin
// (guards fencing-exec-verdict-applied, fencing-exec-margin-when-unverified),
// retires the revocation the log holds past the floor record (guard
// fencing-exec-replay-revocations), carries the request and the recovery
// policy into the new incarnation's checkpoint, marks the hosts (one
// excluded) and records the ceremony time.
func TestRestore_EtcdRestoreTakesMargin(t *testing.T) {
	ctx := context.Background()
	f := newRestoreFixture(t)
	uid := string(f.provider.UID)
	revoked := f.restoreEtcd()
	f.newHost(f.provider, "h-ch")
	f.newHost(f.other, "h-other")
	f.newHost(f.other, "h-away")

	plain := f.file(alice, "plain", nil)
	f.approve(bob, plain, infrav1alpha1.DecisionApprove, nil)
	f.settle()
	require.NoError(t, f.reconcile(plain))
	plain = f.get(plain)
	require.Equal(t, infrav1alpha1.PhaseApproved, plain.Status.Phase)
	c := execCondition(plain)
	require.NotNil(t, c)
	assert.Equal(t, ReasonPreconditionFailed, c.Reason)
	assert.Contains(t, c.Message, "acknowledgeUnverifiedHead")
	h, err := f.auth.RecoveryHistory(ctx, uid)
	require.NoError(t, err)
	assert.False(t, h.Consumed[string(plain.UID)], "not consumed")

	req := f.runToAwaitingIssuer(func(r *infrav1alpha1.FencingRecoveryRequest) {
		acknowledge(r)
		r.Spec.ExcludedHosts = []string{"h-away"}
	})
	gs := req.Status.Generation
	require.NotNil(t, gs)
	assert.Equal(t, int64(1+GenerationMargin+1), gs.Proposed, "the margin")
	assert.True(t, gs.Margin)
	assert.Equal(t, int64(1), gs.Base)
	h, err = f.auth.RecoveryHistory(ctx, uid)
	require.NoError(t, err)
	assert.True(t, h.Consumed[string(req.UID)], "consumed in the restored log")

	g := uint64(gs.Proposed)
	f.principal(req, g)
	require.NoError(t, f.reconcile(req))
	req = f.get(req)
	require.Equal(t, infrav1alpha1.PhaseCompleted, req.Status.Phase, "%+v", execCondition(req))
	assert.Equal(t, g, leaseGen(t, f.admin, f.ns))
	assert.Contains(t, f.retired[uid], revoked, "the revocation past the floor record is retired")
	assert.True(t, f.auth.RevokedKnown(uid, revoked))

	recs, err := f.log.readAll(t, uid)
	require.NoError(t, err)
	cp := recs[0]
	require.Equal(t, at(g, 2), cp.Position)
	assert.Contains(t, cp.Checkpoint.ConsumedRequests, string(req.UID))
	assert.Contains(t, cp.Checkpoint.RevokedEnrolments, revoked)
	require.NotNil(t, cp.Checkpoint.Policy, "the recovery policy in force is carried forward")
	assert.Len(t, cp.Checkpoint.Policy.Objects, 7)

	require.Len(t, req.Status.Hosts, 3)
	steps := map[string]infrav1alpha1.RecoveryHostStep{}
	for _, hs := range req.Status.Hosts {
		steps[hs.Name] = hs.Step
	}
	assert.Equal(t, infrav1alpha1.HostStepExcluded, steps["h-away"])
	assert.Equal(t, infrav1alpha1.HostStepPending, steps["h-ch"])
	host := &infrav1beta1.Host{}
	require.NoError(t, f.cl.Get(ctx, client.ObjectKey{Namespace: f.ns, Name: "h-other"}, host))
	hc := meta.FindStatusCondition(host.Status.Conditions, HostConditionAwaitingGenerationAttestation)
	require.NotNil(t, hc)
	assert.Equal(t, metav1.ConditionTrue, hc.Status)
	assert.Equal(t, HostReasonGenerationAdvanced, hc.Reason)

	cut, ok, err := f.auth.CeremonyCutoff(ctx, string(f.other.UID))
	require.NoError(t, err)
	assert.True(t, ok)
	assert.False(t, cut.IsZero())
}

// A fencing Provider the request does not cover must not be held for an
// authority log reason (guard fencing-exec-others-healthy).
func TestRestore_OtherProviderMustBeCovered(t *testing.T) {
	f := newRestoreFixture(t)
	uid, other := string(f.provider.UID), string(f.other.UID)
	f.log.srv.PutDeleteMarker(f.log.key(uid, floorOf(t, f.admin, f.ns, uid).applied.Next()))
	f.log.srv.PutDeleteMarker(f.log.key(other, floorOf(t, f.admin, f.ns, other).applied.Next()))
	req := f.file(alice, "restore", nil)
	f.approve(bob, req, infrav1alpha1.DecisionApprove, nil)
	f.settle()
	require.NoError(t, f.reconcile(req))
	req = f.get(req)
	require.Equal(t, infrav1alpha1.PhaseApproved, req.Status.Phase)
	c := execCondition(req)
	require.NotNil(t, c)
	assert.Equal(t, ReasonPreconditionFailed, c.Reason)
	assert.Contains(t, c.Message, "does not cover it")
}

// The issuer certification must be bound to the request (guard
// fencing-exec-cert-binding), carry the custody's key of the generation
// (guard fencing-exec-cert-key-matches-custody), and no log may certify
// another issuer of the generation (guard fencing-exec-cert-once); each
// failure ends the request as Failed.
func TestRestore_CertificateChecks(t *testing.T) {
	for name, tc := range map[string]struct {
		certify func(f *restoreFixture, req *infrav1alpha1.FencingRecoveryRequest)
		want    string
	}{
		"not the custody's key": {func(f *restoreFixture, req *infrav1alpha1.FencingRecoveryRequest) {
			other := f.custody.certify(2)
			f.custody.certify(2) // the custody now holds another key for 2
			digest, err := SpecDigest(req.Spec)
			require.NoError(f.t, err)
			pemCert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: other.Raw})
			_, err = f.admin.CoreV1().ConfigMaps(f.ns).Create(context.Background(),
				IssuerConfigMap(f.ns, 2, pemCert, string(req.UID), digest), metav1.CreateOptions{})
			require.NoError(f.t, err)
		}, "custody's key"},
		"another certification in a log": {func(f *restoreFixture, req *infrav1alpha1.FencingRecoveryRequest) {
			_, err := f.auth.AppendIssuerCertified(context.Background(), string(f.other.UID),
				IssuerCertification{Generation: 2, CertificateDigest: hexDigest("rogue"), CauseRequestUID: "someone",
					CauseSpecDigest: hexDigest("someone")})
			require.NoError(f.t, err)
			f.principal(req, 2)
		}, "another issuer of generation 2"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newRestoreFixture(t)
			uid := string(f.provider.UID)
			f.log.srv.PutDeleteMarker(f.log.key(uid, floorOf(t, f.admin, f.ns, uid).applied.Next()))
			req := f.runToAwaitingIssuer(nil)
			require.Equal(t, int64(2), req.Status.Generation.Proposed)
			tc.certify(f, req)
			require.NoError(t, f.reconcile(req))
			req = f.get(req)
			require.Equal(t, infrav1alpha1.PhaseFailed, req.Status.Phase, "%+v", execCondition(req))
			assert.Contains(t, execCondition(req).Message, tc.want)
			assert.Equal(t, uint64(1), leaseGen(t, f.admin, f.ns), "nothing moved")
			st := f.auth.Evaluate(context.Background(), uid)
			assert.NotEqual(t, HeldAwaitingIssuer, st.Reason, "the ceremony hold is released")
		})
	}
}

// touchingReader touches the v1alpha1 APIService (a write that changes its
// resourceVersion) whenever approvals are listed through it.
type touchingReader struct {
	client.Client
	t *testing.T
	n int
}

// List lists, touching the APIService on an approval list.
func (r *touchingReader) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if _, ok := list.(*infrav1alpha1.FencingRecoveryApprovalList); ok {
		r.n++
		u := &unstructured.Unstructured{}
		u.SetGroupVersionKind(apiServiceGVK)
		u.SetName(RecoveryAPIServiceName)
		patch := fmt.Sprintf(`{"metadata":{"labels":{"virtrigaud.io/test-touch":"t%d"}}}`, r.n)
		require.NoError(r.t, r.Patch(ctx, u, client.RawPatch(types.MergePatchType, []byte(patch))))
	}
	return r.Client.List(ctx, list, opts...)
}

// A generation certified for another request is never reused: the proposal
// moves past it. The issuer ConfigMap the executor verifies must be bound to
// the request it carries out (guard fencing-exec-cert-binding).
func TestRestore_CertificateBoundToTheRequest(t *testing.T) {
	ctx := context.Background()
	f := newRestoreFixture(t)
	uid := string(f.provider.UID)
	f.log.srv.PutDeleteMarker(f.log.key(uid, floorOf(t, f.admin, f.ns, uid).applied.Next()))
	req := f.runToAwaitingIssuer(nil)
	require.Equal(t, int64(2), req.Status.Generation.Proposed)
	cert := f.custody.certify(2)
	pemCert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw})
	_, err := f.admin.CoreV1().ConfigMaps(f.ns).Create(ctx, IssuerConfigMap(f.ns, 2, pemCert, "another-request",
		hexDigest("another")), metav1.CreateOptions{})
	require.NoError(t, err)
	require.NoError(t, f.reconcile(req))
	assert.Equal(t, int64(3), f.get(req).Status.Generation.Proposed, "generation 2 is certified for another request")

	cur := f.get(req)
	digest, err := SpecDigest(cur.Spec)
	require.NoError(t, err)
	w, err := f.x.observe(ctx, f.r, cur, digest)
	require.NoError(t, err)
	rr := &restoreRun{x: f.x, r: f.r, fr: cur, st: cur.Status}
	_, done, ev := rr.certify(ctx, w, restorePlan{g: 2, base: 1})
	require.False(t, done)
	assert.Equal(t, infrav1alpha1.PhaseFailed, ev.Status.Phase)
	assert.Contains(t, meta.FindStatusCondition(ev.Status.Conditions, RecoveryConditionExecution).Message, "bound to another request")
}

// A change of the APIService while the request and its approvals are read
// refuses the consumption (guard fencing-exec-api-service-same-rv); nothing
// is consumed.
func TestRestore_APIServiceChangedDuringConsume(t *testing.T) {
	ctx := context.Background()
	f := newRestoreFixture(t)
	uid := string(f.provider.UID)
	f.restoreEtcd()
	req := f.file(alice, "restore", acknowledge)
	f.approve(bob, req, infrav1alpha1.DecisionApprove, nil)
	require.NoError(t, f.reconcile(req))
	f.settle()
	f.r.APIReader = &touchingReader{Client: f.cl, t: t}
	err := f.reconcile(req)
	require.ErrorIs(t, err, errAPIServiceChanged)
	h, err := f.auth.RecoveryHistory(ctx, uid)
	require.NoError(t, err)
	assert.False(t, h.Consumed[string(req.UID)])
}

// staticReader answers Get with one object.
type staticReader struct {
	client.Reader
	obj *unstructured.Unstructured
}

// Get copies the object.
func (s staticReader) Get(_ context.Context, _ client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	u, ok := obj.(*unstructured.Unstructured)
	if !ok {
		return errors.New("unexpected object")
	}
	s.obj.DeepCopyInto(u)
	return nil
}

// An APIService that delegates to an aggregated server is refused by the
// consumption's reads (guard fencing-exec-api-service-local).
func TestAPIServiceRV_RefusesDelegation(t *testing.T) {
	u := &unstructured.Unstructured{Object: map[string]any{"metadata": map[string]any{"name": RecoveryAPIServiceName,
		"resourceVersion": "7"}, "spec": map[string]any{}}}
	rv, err := apiServiceRV(context.Background(), staticReader{obj: u})
	require.NoError(t, err)
	assert.Equal(t, "/7", rv, "the uid and the resourceVersion")
	u.Object["spec"] = map[string]any{"service": map[string]any{"name": "evil", "namespace": "x"}}
	_, err = apiServiceRV(context.Background(), staticReader{obj: u})
	require.Error(t, err)
	assert.True(t, strings.Contains(err.Error(), "aggregated"))
}

// drive reconciles req until it is final or stopped by the hook, settling
// the APIService clock and certifying generation g (once) as needed.
func (f *restoreFixture) drive(req *infrav1alpha1.FencingRecoveryRequest, g uint64) (*infrav1alpha1.FencingRecoveryRequest, bool) {
	f.t.Helper()
	for i := 0; i < 12; i++ {
		err := f.reconcile(req)
		if errors.Is(err, errRestoreStopped) {
			return f.get(req), true
		}
		cur := f.get(req)
		if cur.Status.Phase.Terminal() {
			return cur, false
		}
		if cur.Status.Phase == infrav1alpha1.PhaseAwaitingIssuer && cur.Status.Generation != nil &&
			uint64(cur.Status.Generation.Proposed) == g {
			if _, gerr := f.admin.CoreV1().ConfigMaps(f.ns).Get(context.Background(), IssuerConfigMapName(g),
				metav1.GetOptions{}); gerr != nil {
				f.principal(cur, g)
			}
		}
		f.settle()
	}
	f.t.Fatalf("the request did not settle: %+v", f.get(req).Status)
	return nil, false
}

// A manager that stops at any step of the ceremony and restarts (a new
// term, the authority and the custody at the Lease's generation, nothing
// kept in memory) resumes from the authority log and completes it, with
// exactly one new incarnation and one generation advance.
func TestRestore_CrashPointsResume(t *testing.T) {
	g := uint64(1 + GenerationMargin + 1)
	for p := pointAfterConsume; p <= pointAfterGrant; p++ {
		t.Run(fmt.Sprintf("point-%d", p), func(t *testing.T) {
			f := newRestoreFixture(t)
			uid, other := string(f.provider.UID), string(f.other.UID)
			f.restoreEtcd()
			req := f.file(alice, "restore", acknowledge)
			f.approve(bob, req, infrav1alpha1.DecisionApprove, nil)
			stopped := false
			f.x.hook = func(at restorePoint) error {
				if at == p && !stopped {
					stopped = true
					return errors.New("crash")
				}
				return nil
			}
			req, wasStopped := f.drive(req, g)
			require.True(t, wasStopped, "the run reaches point %d", p)
			f.start(leaseGen(t, f.admin, f.ns))
			req, wasStopped = f.drive(req, g)
			require.False(t, wasStopped)
			require.Equal(t, infrav1alpha1.PhaseCompleted, req.Status.Phase, "%+v", execCondition(req))
			assert.Equal(t, g, leaseGen(t, f.admin, f.ns))
			fl := floorOf(t, f.admin, f.ns, uid)
			assert.Equal(t, at(g, 2), fl.applied)
			assert.Equal(t, fl.issued, leaseEpoch(t, f.admin, f.ns, uid))
			assert.Equal(t, g, floorOf(t, f.admin, f.ns, other).generation)
			recs, err := f.log.readAll(t, uid)
			require.NoError(t, err)
			assert.Equal(t, at(g, 2), recs[0].Position, "one new incarnation")
			advances := 0
			orecs, err := f.log.readAll(t, other)
			require.NoError(t, err)
			for _, r := range orecs {
				if r.Kind == LogRecordGenerationAdvance {
					advances++
				}
			}
			assert.Equal(t, 1, advances, "one generation advance")
			assert.Equal(t, g, f.custody.AuthorityGeneration())
		})
	}
}
