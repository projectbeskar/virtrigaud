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

// An etcd restore harness without etcdutl, exercising an authority_restore
// (a site_restore is covered by restore_site_test.go and the operation
// store's unit tests): the envtest assets carry no
// etcdutl or etcdctl, and nothing is downloaded. A control plane is started
// whose etcd keeps its data in a directory the test owns; the etcd process
// is stopped cleanly and its data directory copied (the "snapshot"); the
// cluster then moves on from the original directory; finally a new control
// plane is started from the copy (the "restore"). This is what a restore
// without --bump-revision leaves: every object at the snapshot's
// resourceVersions, the Lease, the floor records and the initialised
// markers as they were, while the external authority log (outside etcd, in
// the test's object store) kept every record written since.
//
// What it does not cover: etcdutl snapshot restore itself (a new cluster ID
// and member, --bump-revision, --mark-compacted); a restore taken from a
// live member's snapshot rather than a stopped member's files; watch caches
// and informers of a manager that kept running across the restore (every
// manager here starts afresh against the restored API server); a multi-member
// etcd; and the agents' stores, which are not involved.

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	infrav1alpha1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1alpha1"
)

// startPlane starts a control plane whose etcd keeps its data in dir (which
// survives Stop), and stops it at the end of the test if still running.
func startPlane(t *testing.T, dir string) (*envtest.Environment, *rest.Config) {
	t.Helper()
	e := &envtest.Environment{ControlPlane: envtest.ControlPlane{Etcd: &envtest.Etcd{DataDir: dir}}}
	cfg, err := e.Start()
	require.NoError(t, err)
	t.Cleanup(func() { _ = e.Stop() })
	return e, cfg
}

// copyDir copies the regular files and directories under src to dst (a
// stopped etcd member's data directory), directories mode 0700.
func copyDir(t *testing.T, src, dst string) {
	t.Helper()
	require.NoError(t, filepath.Walk(src, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		to := filepath.Join(dst, rel)
		if info.IsDir() {
			return os.MkdirAll(to, 0o700)
		}
		in, err := os.Open(p) // #nosec G304 -- the test's own etcd data directory
		if err != nil {
			return err
		}
		defer func() { _ = in.Close() }()
		out, err := os.OpenFile(to, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600) // #nosec G304 -- under the test's temp dir
		if err != nil {
			return err
		}
		if _, err := io.Copy(out, in); err != nil {
			_ = out.Close()
			return err
		}
		return out.Close()
	}))
}

// moveTo points f at the API server of cfg and starts a new manager term
// there at generation g (a manager started against that API server).
func (f *restoreFixture) moveTo(cfg *rest.Config, g uint64) {
	f.t.Helper()
	admin, err := kubernetes.NewForConfig(cfg)
	require.NoError(f.t, err)
	cl, err := client.New(cfg, client.Options{Scheme: recoveryScheme(f.t)})
	require.NoError(f.t, err)
	f.cfg, f.admin, f.cl = cfg, admin, cl
	f.start(g)
}

// TestRestore_EtcdRestoreHarness: a control plane runs a fencing Provider;
// its etcd is stopped and its data directory copied; the cluster moves on
// (a new manager term acquires new epochs, recorded in the external log);
// a control plane started from the copy is the restored cluster. A manager
// started against it holds the Provider (its floor record is behind the
// log), and the restore ceremony, carried out against the restored API
// server, takes the generation margin (the head cannot be verified current),
// completes, and the Provider acquires again above every counter the lost
// cluster used.
func TestRestore_EtcdRestoreHarness(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS is not set")
	}
	ctx := context.Background()
	live := filepath.Join(t.TempDir(), "etcd")
	snap := filepath.Join(t.TempDir(), "etcd-snapshot")

	// The cluster as it was at the snapshot.
	e1, cfg1 := startPlane(t, live)
	require.NoError(t, installRecovery(cfg1))
	require.NoError(t, installHostCRD(cfg1))
	admin1, err := kubernetes.NewForConfig(cfg1)
	require.NoError(t, err)
	ns := "fencing-restore"
	_, err = admin1.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}, metav1.CreateOptions{})
	require.NoError(t, err)
	f := newRestoreFixtureOn(t, cfg1, admin1, ns)
	uid := string(f.provider.UID)
	atSnapshot := floorOf(t, f.admin, f.ns, uid)
	snapshotEpoch := leaseEpoch(t, f.admin, f.ns, uid)

	// The snapshot: a stopped member's data directory, copied.
	require.NoError(t, e1.Stop())
	copyDir(t, live, snap)

	// The cluster moves on: a new manager term acquires new epochs, whose
	// reservations land in the external log.
	e2, cfg2 := startPlane(t, live)
	f.moveTo(cfg2, 1)
	require.Greater(t, requireEpoch(t, f.auth, uid), snapshotEpoch)
	// A second acquisition, so the log is more than one absorbable record
	// ahead of the snapshot's floor record.
	movedEpoch, err := f.auth.ForceAcquire(ctx, uid)
	require.NoError(t, err)
	moved := movedEpoch.Counter
	after := floorOf(t, f.admin, f.ns, uid)
	require.True(t, atSnapshot.applied.Less(after.applied), "the log and the floor record moved on")
	require.NoError(t, e2.Stop())

	// The restore: a control plane from the copy. A manager started
	// against it holds the Provider.
	_, cfg3 := startPlane(t, snap)
	f.moveTo(cfg3, 1)
	restored := floorOf(t, f.admin, f.ns, uid)
	assert.Equal(t, atSnapshot.applied, restored.applied, "etcd is back at the snapshot")
	assert.Equal(t, snapshotEpoch, leaseEpoch(t, f.admin, f.ns, uid))
	st := f.auth.Evaluate(ctx, uid)
	require.True(t, st.Held, "a manager started after the restore holds the Provider")
	assert.Equal(t, HeldLogAhead, st.Reason, st.Message)

	// The ceremony against the restored cluster.
	req := f.runToAwaitingIssuer(func(r *infrav1alpha1.FencingRecoveryRequest) {
		r.Spec.Parameters = &infrav1alpha1.RecoveryParameters{AuthorityRestore: &infrav1alpha1.AuthorityRestoreParameters{
			AcknowledgeUnverifiedHead: true}}
	})
	gs := req.Status.Generation
	require.NotNil(t, gs)
	assert.True(t, gs.Margin, "a head ahead of the restored floor record is not verified current: the margin is taken")
	g := uint64(gs.Proposed) // #nosec G115 -- a proposed generation is positive
	f.principal(req, g)
	require.NoError(t, f.reconcile(req))
	req = f.get(req)
	require.Equal(t, infrav1alpha1.PhaseCompleted, req.Status.Phase, "%+v", execCondition(req))

	require.NoError(t, renew(ctx, f.lock))
	e := requireEpoch(t, f.auth, uid)
	assert.Greater(t, e, moved, "no counter the lost cluster used is issued again")
	assert.GreaterOrEqual(t, e, g<<regionShift)
	requireEpoch(t, f.auth, string(f.other.UID))
}
