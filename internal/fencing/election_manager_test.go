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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

// A controller-runtime manager elects through the fencing lock passed as
// LeaderElectionResourceLockInterface: once elected the lock holds a
// current term and the authority acquires; when the manager stops it
// releases the Lease (empty holder, new nonce) because release on cancel is
// set, and the next manager's term commits a higher counter.
func TestElection_ControllerRuntimeManager(t *testing.T) {
	cs, ns := testClient(t)
	cfg := testEnv(t)
	log := &DirLog{Dir: t.TempDir()}
	uid := newUID()

	run := func(identity string) (uint64, string) {
		l := newTestLock(t, cs, ns, identity)
		leaseDuration, renewDeadline, retryPeriod := testLeaseDuration, 10*time.Second, time.Second
		mgr, err := ctrl.NewManager(cfg, ctrl.Options{
			Scheme:                              clientgoscheme.Scheme,
			Metrics:                             metricsserver.Options{BindAddress: "0"},
			HealthProbeBindAddress:              "0",
			LeaderElection:                      true,
			LeaderElectionID:                    LeaderElectionID,
			LeaderElectionResourceLockInterface: l,
			LeaderElectionReleaseOnCancel:       true,
			LeaseDuration:                       &leaseDuration,
			RenewDeadline:                       &renewDeadline,
			RetryPeriod:                         &retryPeriod,
		})
		require.NoError(t, err)
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- mgr.Start(ctx) }()
		select {
		case <-mgr.Elected():
		case <-time.After(30 * time.Second):
			cancel()
			t.Fatal("not elected")
		}
		nonce, ok := l.Term()
		require.True(t, ok)
		st := newTestAuthority(t, cs, l, log).Evaluate(ctx, uid)
		require.False(t, st.Held, "%s: %s", st.Reason, st.Message)
		cancel()
		require.NoError(t, <-done)
		lease := getLease(t, cs, ns)
		assert.Empty(t, *lease.Spec.HolderIdentity, "released on cancel")
		assert.NotEqual(t, nonce, lease.Annotations[TermNonceAnnotation], "the release rotated the nonce")
		return st.Epoch.Counter, nonce
	}
	first, n1 := run("manager-a")
	start := time.Now()
	second, n2 := run("manager-b")
	assert.Less(t, time.Since(start), testLeaseDuration, "a released Lease is taken without waiting for it to expire")
	assert.Greater(t, second, first)
	assert.NotEqual(t, n1, n2)
}
