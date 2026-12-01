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

package controller

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/fencing"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
)

// failingRevocations answers every revocation check with an error.
type failingRevocations struct{ revocationRecorder }

func (*failingRevocations) Revoked(context.Context, string, string) (bool, error) {
	return false, errors.New("log unreadable")
}

// TestFencingManager_RevocationThroughLog: revocations of a fencing
// Provider's hosts go through the external authority log when the manager
// has one (guard revocation-through-log); other Provider types, and a
// manager without one, revoke locally.
func TestFencingManager_RevocationThroughLog(t *testing.T) {
	ch := &infravirtrigaudiov1beta1.Provider{Spec: infravirtrigaudiov1beta1.ProviderSpec{Type: infravirtrigaudiov1beta1.ProviderTypeCloudHypervisor}}
	lv := &infravirtrigaudiov1beta1.Provider{Spec: infravirtrigaudiov1beta1.ProviderSpec{Type: infravirtrigaudiov1beta1.ProviderTypeLibvirt}}
	r := &HostEnrolmentReconciler{Revocations: &revocationRecorder{}}
	assert.True(t, r.fencingRevocations(ch))
	assert.False(t, r.fencingRevocations(lv))
	assert.False(t, (&HostEnrolmentReconciler{}).fencingRevocations(ch))
}

// TestFencingManager_RetireEnrolmentByID: the revocation effect retires the
// current enrolment (pins removed, open records retired) or an open record,
// by id, and is idempotent.
func TestFencingManager_RetireEnrolmentByID(t *testing.T) {
	st := &hostEnrolmentState{Current: &currentEnrolment{Record: enrolmentRecord{EnrolmentID: "aa"}, KeyPins: []string{"pin"}},
		Pending: &enrolmentRecord{EnrolmentID: "bb"}}
	assert.False(t, retireEnrolmentByID(st, "cc"))
	require.True(t, retireEnrolmentByID(st, "aa"))
	assert.Nil(t, st.Current)
	assert.Nil(t, st.Pending)
	assert.ElementsMatch(t, []string{"aa", "bb"}, st.RetiredEnrolmentIDs)
	assert.False(t, retireEnrolmentByID(st, "aa"), "already retired")
}

// TestFencingManager_NoRepinRevokedEnrolment: a fencing-mode record the
// external authority log revokes is refused before it is pinned; a log that
// cannot say stops the pin (fail closed); a record in identity mode, or a
// manager without revocations, is not checked (guard
// no-repin-revoked-enrolment).
func TestFencingManager_NoRepinRevokedEnrolment(t *testing.T) {
	ctx := context.Background()
	rec := enrolmentRecord{EnrolmentID: "0123456789abcdef0123456789abcdef", ProviderUID: "p-uid", Mode: hostidentity.ModeFencing}
	revs := &revocationRecorder{known: map[string]bool{rec.EnrolmentID: true}}
	refused, err := revokedBeforePin(ctx, revs, rec)
	require.NoError(t, err)
	require.Error(t, refused)
	assert.Contains(t, refused.Error(), "revoked in the external authority log")

	_, err = revokedBeforePin(ctx, &failingRevocations{}, rec)
	require.Error(t, err, "fail closed")

	other := rec
	other.EnrolmentID = "ffffffffffffffffffffffffffffffff"
	refused, err = revokedBeforePin(ctx, revs, other)
	require.NoError(t, err)
	assert.NoError(t, refused)

	identity := rec
	identity.Mode = hostidentity.ModeIdentity
	refused, err = revokedBeforePin(ctx, revs, identity)
	require.NoError(t, err)
	assert.NoError(t, refused)
	refused, err = revokedBeforePin(ctx, nil, rec)
	require.NoError(t, err)
	assert.NoError(t, refused)
}

// revocationFixture is a fake API with one Host of a fencing Provider whose
// pins Secret holds a current enrolment.
func revocationFixture(t *testing.T) (*HostEnrolmentReconciler, *infravirtrigaudiov1beta1.Host, *infravirtrigaudiov1beta1.Provider) {
	t.Helper()
	host := &infravirtrigaudiov1beta1.Host{ObjectMeta: metav1.ObjectMeta{Name: "h", Namespace: "ns", UID: "host-uid"},
		Spec: infravirtrigaudiov1beta1.HostSpec{Identity: "serial-1"}}
	c := fake.NewClientBuilder().WithScheme(cloudInitScheme(t)).WithObjects(host).Build()
	r := &HostEnrolmentReconciler{Client: c, Config: &HostEnrolmentConfig{Namespace: "enrol"}}
	l, err := loadHostEnrolment(context.Background(), c, r.Config, host)
	require.NoError(t, err)
	l.state.Current = &currentEnrolment{Record: enrolmentRecord{EnrolmentID: "0123456789abcdef0123456789abcdef", ProviderUID: "p-uid"},
		KeyPins: []string{"pin"}}
	require.NoError(t, saveHostEnrolment(context.Background(), c, r.Config, host, &l))
	provider := &infravirtrigaudiov1beta1.Provider{ObjectMeta: metav1.ObjectMeta{UID: "p-uid"},
		Spec: infravirtrigaudiov1beta1.ProviderSpec{Type: infravirtrigaudiov1beta1.ProviderTypeCloudHypervisor}}
	return r, host, provider
}

// stateOf reads the Host's enrolment state.
func stateOf(t *testing.T, r *HostEnrolmentReconciler, host *infravirtrigaudiov1beta1.Host) hostEnrolmentState {
	t.Helper()
	l, err := loadHostEnrolment(context.Background(), r.Client, r.Config, host)
	require.NoError(t, err)
	return l.state
}

// TestFencingManager_UnloggedRevocations: the revocation effect keeps the
// retired enrolment on the Host's unlogged list (guard
// unlogged-revocation-kept), so a revocation whose record the authority
// could not write (no term, no floor record, a crash before the queue write)
// is recorded later; it leaves the list only on an outcome that means the
// log holds or queues it (guard revocation-recorded-only), paced between
// attempts.
func TestFencingManager_UnloggedRevocations(t *testing.T) {
	ctx := context.Background()
	r, host, provider := revocationFixture(t)
	id := "0123456789abcdef0123456789abcdef"
	unrecorded := &scriptedRevocations{effect: r.RevocationEffect, errs: []error{errors.New("no current term"),
		errors.New("no floor record")}}
	r.Revocations = unrecorded
	now := time.Now()
	r.Now = func() time.Time { return now }

	d, recorded := r.revokeInLog(ctx, host, provider, id)
	assert.False(t, recorded)
	assert.Equal(t, revocationRetry, d)
	st := stateOf(t, r, host)
	assert.Nil(t, st.Current, "fail-safe: the effect is applied")
	assert.Equal(t, []string{id}, st.UnloggedRevocations, "kept until the log holds it")

	// Still unrecorded (no floor record yet): kept, paced.
	d = r.recordUnloggedRevocations(ctx, host, provider)
	assert.Positive(t, d)
	assert.Equal(t, []string{id}, stateOf(t, r, host).UnloggedRevocations)
	calls := len(unrecorded.calls)
	assert.Positive(t, r.recordUnloggedRevocations(ctx, host, provider), "within the pacing: no call")
	assert.Equal(t, calls, len(unrecorded.calls))

	// A term arrives, the floor record exists: logged, dropped.
	now = now.Add(unloggedRetryMax)
	assert.Zero(t, r.recordUnloggedRevocations(ctx, host, provider))
	assert.Empty(t, stateOf(t, r, host).UnloggedRevocations)
	assert.Equal(t, id, unrecorded.calls[len(unrecorded.calls)-1].EnrolmentID)
}

// TestFencingManager_RevocationRecorded: only logged, already logged,
// queued or (retired Provider) effect-only outcomes, without error, count as
// recorded (guard revocation-recorded-only).
func TestFencingManager_RevocationRecorded(t *testing.T) {
	for out, want := range map[fencing.RevocationOutcome]bool{fencing.RevocationLogged: true, fencing.RevocationAlreadyLogged: true,
		fencing.RevocationQueued: true, fencing.RevocationEffectOnly: true, "": false} {
		assert.Equal(t, want, revocationRecorded(out, nil), out)
	}
	assert.False(t, revocationRecorded(fencing.RevocationLogged, errors.New("raising the floor record failed")),
		"a record written whose floor write failed is confirmed later as already logged")
	assert.False(t, revocationRecorded("", errors.New("no term")))
}

// scriptedRevocations applies effect on every Revoke and answers the
// scripted errors in turn, then RevocationLogged.
type scriptedRevocations struct {
	revocationRecorder
	effect func(context.Context, string, fencing.Revocation) error
	errs   []error
	calls  []fencing.Revocation
}

func (s *scriptedRevocations) Revoke(ctx context.Context, providerUID string, rv fencing.Revocation) (fencing.RevocationOutcome, error) {
	s.calls = append(s.calls, rv)
	if err := s.effect(ctx, providerUID, rv); err != nil {
		return "", err
	}
	if len(s.errs) > 0 {
		err := s.errs[0]
		s.errs = s.errs[1:]
		return "", err
	}
	return fencing.RevocationLogged, nil
}

// TestFencingManager_UnloggedRevocationWarns: an enrolment that stays
// unrecorded for a day gets a Warning Event, repeated at most daily.
func TestFencingManager_UnloggedRevocationWarns(t *testing.T) {
	ctx := context.Background()
	r, host, provider := revocationFixture(t)
	id := "0123456789abcdef0123456789abcdef"
	errs := make([]error, 50)
	for i := range errs {
		errs[i] = errors.New("the log's store is unreachable")
	}
	r.Revocations = &scriptedRevocations{effect: r.RevocationEffect, errs: errs}
	rec := record.NewFakeRecorder(20)
	r.Recorder = rec
	now := time.Now()
	r.Now = func() time.Time { return now }
	_, recorded := r.revokeInLog(ctx, host, provider, id)
	require.False(t, recorded)
	drain := func() []string {
		var out []string
		for {
			select {
			case e := <-rec.Events:
				out = append(out, e)
			default:
				return out
			}
		}
	}
	drain()
	r.recordUnloggedRevocations(ctx, host, provider)
	assert.Empty(t, drain(), "not yet a day")
	now = now.Add(25 * time.Hour)
	r.recordUnloggedRevocations(ctx, host, provider)
	ev := drain()
	require.Len(t, ev, 1)
	assert.Contains(t, ev[0], eventReasonRevocationNotRecorded)
	assert.Contains(t, ev[0], id)
	now = now.Add(time.Hour)
	r.recordUnloggedRevocations(ctx, host, provider)
	assert.Empty(t, drain(), "at most daily")
	now = now.Add(24 * time.Hour)
	r.recordUnloggedRevocations(ctx, host, provider)
	assert.Len(t, drain(), 1)
}
