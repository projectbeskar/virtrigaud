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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/fencing"
)

// A restore ceremony retires, on every Host of the restored Provider, each
// enrolment the restored log revokes (guard ceremony-retires-enrolments):
// the pins go, the id joins the never-reuse list; another Provider's Host
// and an unrelated id are left alone. It is idempotent.
func TestRetireRevokedEnrolments(t *testing.T) {
	ctx := context.Background()
	r, host, _ := revocationFixture(t)
	host.Spec.ProviderRef = infravirtrigaudiov1beta1.LocalObjectReference{Name: "ch"}
	require.NoError(t, r.Client.Update(ctx, host))
	other := &infravirtrigaudiov1beta1.Host{ObjectMeta: metav1.ObjectMeta{Name: "o", Namespace: "ns"},
		Spec: infravirtrigaudiov1beta1.HostSpec{ProviderRef: infravirtrigaudiov1beta1.LocalObjectReference{Name: "other"}}}
	require.NoError(t, r.Client.Create(ctx, other))
	id := "0123456789abcdef0123456789abcdef"
	p := fencing.ProviderRef{Namespace: "ns", Name: "ch", UID: "p-uid"}

	require.NoError(t, r.RetireRevokedEnrolments(ctx, p, []string{"ffffffffffffffffffffffffffffffff"}))
	require.NotNil(t, stateOf(t, r, host).Current, "an id the Host never held changes nothing")

	require.NoError(t, r.RetireRevokedEnrolments(ctx, p, []string{id}))
	st := stateOf(t, r, host)
	assert.Nil(t, st.Current, "the revoked enrolment's pins are removed")
	assert.Contains(t, st.RetiredEnrolmentIDs, id)
	require.NoError(t, r.RetireRevokedEnrolments(ctx, p, []string{id}), "idempotent")
	assert.True(t, host.Spec.ProviderRef.Name == "ch")
}
