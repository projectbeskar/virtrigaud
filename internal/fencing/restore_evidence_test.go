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
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	infrav1alpha1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1alpha1"
)

// keepRecoveryGrant leaves only users in the namespace's recovery role
// binding: every other user's authorisation is withdrawn.
func (f *restoreFixture) keepRecoveryGrant(users ...string) {
	f.t.Helper()
	ctx := context.Background()
	rb, err := f.admin.RbacV1().RoleBindings(f.ns).Get(ctx, "recovery", metav1.GetOptions{})
	require.NoError(f.t, err)
	rb.Subjects = nil
	for _, u := range users {
		rb.Subjects = append(rb.Subjects, rbacv1.Subject{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: u})
	}
	_, err = f.admin.RbacV1().RoleBindings(f.ns).Update(ctx, rb, metav1.UpdateOptions{})
	require.NoError(f.t, err)
}

// settleRuns reconciles req n times, letting the APIService settle in
// between, and returns it.
func (f *restoreFixture) settleRuns(req *infrav1alpha1.FencingRecoveryRequest, n int) *infrav1alpha1.FencingRecoveryRequest {
	f.t.Helper()
	for i := 0; i < n; i++ {
		require.NoError(f.t, f.reconcile(req))
		f.settle()
	}
	return f.get(req)
}

// An issuer ConfigMap bound to a request is no evidence that the request
// was consumed (guard fencing-exec-resume-needs-log-evidence): anyone in the
// ceremony group can create one. A request that no approval approves stays
// pending, and nothing moves.
func TestRestore_BoundConfigMapIsNoConsumptionEvidence(t *testing.T) {
	f := newRestoreFixture(t)
	f.jamCh()
	req := f.file(alice, "restore-unapproved", nil)
	f.principal(req, 2)
	req = f.settleRuns(req, 4)
	assert.Equal(t, infrav1alpha1.PhasePending, req.Status.Phase, "%+v", req.Status.Conditions)
	assert.Equal(t, uint64(1), leaseGen(t, f.admin, f.ns))
	assert.Equal(t, uint64(1), f.custody.AuthorityGeneration())
}

// With an issuer ConfigMap bound to the request and no log evidence of its
// consumption, the request is evaluated in full: a requester or an approver
// whose authorisation is withdrawn stops it, and nothing moves.
func TestRestore_BoundConfigMapKeepsEveryAuthorisation(t *testing.T) {
	for _, tc := range []struct {
		name  string
		keep  []string
		phase infrav1alpha1.FencingRecoveryPhase
	}{
		{name: "requester withdrawn", keep: []string{bob.name, carol.name}, phase: infrav1alpha1.PhaseRejected},
		{name: "approver withdrawn", keep: []string{alice.name, carol.name}, phase: infrav1alpha1.PhasePending},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRestoreFixture(t)
			f.jamCh()
			req := f.file(alice, "restore-sar", nil)
			f.approve(bob, req, infrav1alpha1.DecisionApprove, nil)
			f.keepRecoveryGrant(tc.keep...)
			f.principal(req, 2)
			req = f.settleRuns(req, 4)
			assert.Equal(t, tc.phase, req.Status.Phase, "%+v", req.Status.Conditions)
			assert.Equal(t, uint64(1), leaseGen(t, f.admin, f.ns))
			assert.Equal(t, uint64(1), f.custody.AuthorityGeneration())
		})
	}
}

// A ceremony that an authority log records (here the issuer certification
// in the other Provider's log; the restored log is jammed and takes no
// consumed record) resumes after a restart and completes, even once its
// notAfter passed and its requester's authorisation was withdrawn.
func TestRestore_LoggedCertificationResumes(t *testing.T) {
	f := newRestoreFixture(t)
	f.jamCh()
	req := f.runToAwaitingIssuer(func(r *infrav1alpha1.FencingRecoveryRequest) {
		r.Spec.NotAfter = metav1.NewTime(time.Now().Add(4 * time.Second))
	})
	require.Equal(t, int64(2), req.Status.Generation.Proposed)
	stopped := false
	f.x.hook = func(at restorePoint) error {
		if at == pointAfterCertify && !stopped {
			stopped = true
			return errors.New("crash")
		}
		return nil
	}
	f.principal(req, 2)
	require.ErrorIs(t, f.reconcile(req), errRestoreStopped)
	_, certified := certifiedIn(t, f, string(f.other.UID), string(req.UID))
	require.True(t, certified, "the other Provider's log records the certification")

	time.Sleep(5 * time.Second) // notAfter is compared with the wall clock
	f.keepRecoveryGrant(bob.name, carol.name)
	f.start(leaseGen(t, f.admin, f.ns))
	req, wasStopped := f.drive(req, 2)
	require.False(t, wasStopped)
	require.Equal(t, infrav1alpha1.PhaseCompleted, req.Status.Phase, "%+v", execCondition(req))
	assert.Equal(t, uint64(2), leaseGen(t, f.admin, f.ns))
}

// A resumed consumption that no log backs is refused (guard
// fencing-exec-resume-needs-log-evidence).
func TestRestore_ResumeWithoutLogEvidenceRefused(t *testing.T) {
	f := newRestoreFixture(t)
	f.jamCh()
	req := f.file(alice, "restore-resume", nil)
	f.approve(bob, req, infrav1alpha1.DecisionApprove, nil)
	digest, err := SpecDigest(req.Spec)
	require.NoError(t, err)
	w, err := f.x.observe(context.Background(), f.r, req, digest)
	require.NoError(t, err)
	f.settle()
	_, err = f.x.consume(context.Background(), f.r, req, w, false, true, time.Time{})
	require.ErrorIs(t, err, errNoConsumptionEvidence)
}

// certifiedIn reports whether Provider uid's log records an issuer
// certification for request requestUID, and its generation.
func certifiedIn(t *testing.T, f *restoreFixture, uid, requestUID string) (uint64, bool) {
	t.Helper()
	recs, err := f.log.readAll(t, uid)
	require.NoError(t, err)
	for _, r := range recs {
		if r.Kind == LogRecordIssuerCertified && r.Certified != nil && r.Certified.CauseRequestUID == requestUID {
			return r.Certified.Generation, true
		}
	}
	return 0, false
}

// Only a generation advance or a restore record names its own generation
// in an authority append; any other record carries the authority's.
func TestAppendLogRecord_OnlyAdvanceNamesItsGeneration(t *testing.T) {
	f := newRestoreFixture(t)
	_, err := f.auth.appendLogRecord(context.Background(), string(f.other.UID), true,
		func(view, RecoveryHistory) (*LogRecord, *LogRecord, error) {
			return &LogRecord{Kind: LogRecordIssuerCertified, Generation: 5,
				Certified: &IssuerCertification{Generation: 5, CertificateDigest: hexDigest("c"), CauseRequestUID: "r",
					CauseSpecDigest: hexDigest("r")}}, nil, nil
		})
	require.ErrorIs(t, err, ErrRecoveryHistoryUnavailable)
	assert.ErrorContains(t, err, "names generation 5")
}

// While an issuer ConfigMap created by the request's notAfter keeps the
// request from expiring, an approval filed after notAfter does not count
// (guard fencing-exec-approval-before-cutoff): the request stays pending
// and nothing moves.
func TestRestore_LateApprovalDoesNotCount(t *testing.T) {
	f := newRestoreFixture(t)
	f.jamCh()
	req := f.file(alice, "restore-late", func(r *infrav1alpha1.FencingRecoveryRequest) {
		r.Spec.NotAfter = metav1.NewTime(time.Now().Add(3 * time.Second))
	})
	f.principal(req, 2)
	time.Sleep(4 * time.Second) // the approval's creation time is the API server's
	f.approve(bob, req, infrav1alpha1.DecisionApprove, nil)
	req = f.settleRuns(req, 4)
	assert.Equal(t, infrav1alpha1.PhasePending, req.Status.Phase, "%+v", req.Status.Conditions)
	assert.Equal(t, uint64(1), leaseGen(t, f.admin, f.ns))
	assert.Equal(t, uint64(1), f.custody.AuthorityGeneration())
}
