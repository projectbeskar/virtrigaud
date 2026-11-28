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
	"fmt"
	"os"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/leaderelection/resourcelock"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

// childMain, when set (development builds: the multi-process election
// test), runs a child manager process instead of the tests when the
// environment asks for one.
var childMain func() int

// childEnv selects childMain.
const childEnv = "VIRTRIGAUD_FENCING_ELECTION_CHILD"

var (
	envOnce sync.Once
	env     *envtest.Environment
	envCfg  *rest.Config
	envErr  error
)

func TestMain(m *testing.M) {
	if os.Getenv(childEnv) != "" && childMain != nil {
		os.Exit(childMain())
	}
	code := m.Run()
	if env != nil {
		_ = env.Stop()
	}
	os.Exit(code)
}

// testEnv starts (once) an envtest API server; it skips the test without
// KUBEBUILDER_ASSETS.
func testEnv(t *testing.T) *rest.Config {
	t.Helper()
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS is not set")
	}
	envOnce.Do(func() {
		env = &envtest.Environment{}
		envCfg, envErr = env.Start()
	})
	require.NoError(t, envErr)
	return envCfg
}

// testClient returns an admin clientset and a fresh namespace.
func testClient(t *testing.T) (kubernetes.Interface, string) {
	t.Helper()
	cs, err := kubernetes.NewForConfig(testEnv(t))
	require.NoError(t, err)
	ns := "fencing-" + rand.String(8)
	_, err = cs.CoreV1().Namespaces().Create(context.Background(),
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}, metav1.CreateOptions{})
	require.NoError(t, err)
	return cs, ns
}

// testInstallID is the install id of the tests' authorities.
var testInstallID = []byte("0123456789abcdef")

// testLeaseDuration is the tests' lease duration.
const testLeaseDuration = 15 * time.Second

// newTestLock returns a lock for identity on cs's Lease in ns.
func newTestLock(t *testing.T, cs kubernetes.Interface, ns, identity string) *LeaseLock {
	t.Helper()
	l, err := NewLeaseLock(LeaseLockConfig{
		Client: cs.CoordinationV1(), Namespace: ns, Identity: identity, Generation: 1, LeaseDuration: testLeaseDuration,
	})
	require.NoError(t, err)
	return l
}

// becomeLeader makes l the holder the way client-go acquires: Get, then
// Create when there is no Lease, else Update with one more transition.
func becomeLeader(t *testing.T, l *LeaseLock) {
	t.Helper()
	ctx := context.Background()
	now := metav1.NewTime(time.Now())
	rec, _, err := l.Get(ctx)
	ler := resourcelock.LeaderElectionRecord{
		HolderIdentity: l.Identity(), LeaseDurationSeconds: int(testLeaseDuration / time.Second),
		AcquireTime: now, RenewTime: now,
	}
	if err != nil {
		require.NoError(t, l.Create(ctx, ler))
		return
	}
	ler.LeaderTransitions = rec.LeaderTransitions + 1
	require.NoError(t, l.Update(ctx, ler))
	_, ok := l.Term()
	require.True(t, ok)
}

// renew renews l's term the way client-go does.
func renew(ctx context.Context, l *LeaseLock) error {
	rec, _, err := l.Get(ctx)
	if err != nil {
		return err
	}
	rec.RenewTime = metav1.NewTime(time.Now())
	return l.Update(ctx, *rec)
}

// newTestAuthority returns an authority on l with log.
func newTestAuthority(t *testing.T, cs kubernetes.Interface, l *LeaseLock, log AuthorityLog) *Authority {
	t.Helper()
	cfg := Config{Client: cs, Lock: l, InstallID: testInstallID, PolicyCheck: func(context.Context) error { return nil }}
	if log != nil {
		cfg.Log = log
	}
	a, err := NewAuthority(cfg)
	require.NoError(t, err)
	return a
}

// getLease reads the Lease in ns.
func getLease(t *testing.T, cs kubernetes.Interface, ns string) *coordinationv1.Lease {
	t.Helper()
	l, err := cs.CoordinationV1().Leases(ns).Get(context.Background(), LeaderElectionID, metav1.GetOptions{})
	require.NoError(t, err)
	return l
}

// leaseEpoch returns the Lease's epoch for uid (0 when absent).
func leaseEpoch(t *testing.T, cs kubernetes.Interface, ns, uid string) uint64 {
	t.Helper()
	v, ok := getLease(t, cs, ns).Annotations[EpochAnnotation(uid)]
	if !ok {
		return 0
	}
	n, err := strconv.ParseUint(v, 10, 64)
	require.NoError(t, err)
	return n
}

// floorOf reads uid's floor record.
func floorOf(t *testing.T, cs kubernetes.Interface, ns, uid string) floorRecord {
	t.Helper()
	f, err := (&objects{client: cs, namespace: ns, leaseName: LeaderElectionID}).readFloor(context.Background(), uid)
	require.NoError(t, err)
	return f
}

// setFloor overwrites uid's floor record (an admin write, as a restore or
// another writer would leave it).
func setFloor(t *testing.T, cs kubernetes.Interface, ns, uid string, issued uint64, applied LogPosition, wc uint64) {
	t.Helper()
	ctx := context.Background()
	cm, err := cs.CoreV1().ConfigMaps(ns).Get(ctx, FloorName(uid), metav1.GetOptions{})
	require.NoError(t, err)
	cm.Data = floorData(uid, issued, 1, applied, wc)
	_, err = cs.CoreV1().ConfigMaps(ns).Update(ctx, cm, metav1.UpdateOptions{})
	require.NoError(t, err)
}

// setLeaseEpoch overwrites (or, with 0, removes) uid's epoch on the Lease.
func setLeaseEpoch(t *testing.T, cs kubernetes.Interface, ns, uid string, epoch uint64) {
	t.Helper()
	ctx := context.Background()
	l := getLease(t, cs, ns)
	if epoch == 0 {
		delete(l.Annotations, EpochAnnotation(uid))
	} else {
		l.Annotations[EpochAnnotation(uid)] = fmt.Sprint(epoch)
	}
	_, err := cs.CoordinationV1().Leases(ns).Update(ctx, l, metav1.UpdateOptions{})
	require.NoError(t, err)
}

// newUID returns a fresh Provider uid.
func newUID() string {
	return fmt.Sprintf("%s-%s-%s-%s-%s", rand.String(8), rand.String(4), rand.String(4), rand.String(4), rand.String(12))
}
