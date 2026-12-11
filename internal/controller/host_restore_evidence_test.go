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
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/projectbeskar/virtrigaud/internal/operation"
)

// TestHostLedger_HighestAckedCounter: the restore ceremony's host evidence
// is the highest activated epoch counter any verifying ledger of the
// Provider's hosts acknowledges, in the manager's namespace only; a ledger
// whose tag fails, another Provider's, one with no acknowledgement and a
// Secret that is not a ledger prove nothing; a failed list is an error.
func TestHostLedger_HighestAckedCounter(t *testing.T) {
	ctx := context.Background()
	keys := newTestLedgerKeys(t)
	ledger := func(ns string, store byte, provider string, acked uint64, tamper bool) *corev1.Secret {
		r := sampleLedgerRecord()
		r.StoreID, r.ProviderUID = [16]byte{store}, provider
		if acked != 0 {
			require.NoError(t, r.setHWAcked(HostLedgerHWAcked{EnrolmentID: fid(store),
				Epoch: operation.Epoch{Counter: acked, Holder: fid(0xE1)}}))
		}
		r.sign(keys)
		if tamper {
			r.Position.Seq++
		}
		data, err := r.encode()
		require.NoError(t, err)
		return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: hostLedgerSecretName(r.StoreID),
			Labels: map[string]string{k8sLabelComponent: hostLedgerComponent, LabelHostLedger: "x"}},
			Data: map[string][]byte{hostLedgerDataKey: data}}
	}
	plain := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "mgr", Name: "other",
		Labels: map[string]string{k8sLabelComponent: hostLedgerComponent}}, Data: map[string][]byte{hostLedgerDataKey: []byte("{}")}}
	c := fake.NewClientBuilder().WithScheme(clientgoscheme.Scheme).WithObjects(
		ledger("mgr", 1, "p", 50, false),
		ledger("mgr", 2, "p", 70, false),
		ledger("mgr", 3, "p", 1000, true),
		ledger("mgr", 4, "p", 0, false),
		ledger("mgr", 5, "q", 999, false),
		ledger("elsewhere", 6, "p", 2000, false),
		plain,
	).Build()
	l := &HostLedger{APIReader: c, Keys: keys, Config: &HostEnrolmentConfig{Namespace: "mgr"}, ManagerVersion: func() string { return "v0.5.0" }}
	for provider, want := range map[string]uint64{"p": 70, "q": 999, "none": 0} {
		got, err := l.HighestAckedCounter(ctx, provider)
		require.NoError(t, err)
		assert.Equal(t, want, got, provider)
	}
	l.APIReader = failingReader{Reader: client.Reader(c)}
	_, err := l.HighestAckedCounter(ctx, "p")
	require.Error(t, err)
}
