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

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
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
