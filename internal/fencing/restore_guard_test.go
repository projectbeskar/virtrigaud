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

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	infrav1alpha1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1alpha1"
)

// staticEvidence answers one acknowledged counter for every Provider.
type staticEvidence uint64

// HighestAckedCounter implements HostEvidence.
func (s staticEvidence) HighestAckedCounter(context.Context, string) (uint64, error) {
	return uint64(s), nil
}

// A counter a host acknowledged in a later generation's region raises the
// proposed generation above that region (guard
// fencing-exec-generation-above-evidence).
func TestRestore_GenerationAboveHostEvidence(t *testing.T) {
	f := newRestoreFixture(t)
	uid := string(f.provider.UID)
	f.log.srv.PutDeleteMarker(f.log.key(uid, floorOf(t, f.admin, f.ns, uid).applied.Next()))
	f.x.HostEvidence = staticEvidence(5<<regionShift + 7)
	req := f.file(alice, "restore", acknowledge)
	f.approve(bob, req, infrav1alpha1.DecisionApprove, nil)
	require.NoError(t, f.reconcile(req))
	f.settle()
	require.NoError(t, f.reconcile(req))
	req = f.get(req)
	c := execCondition(req)
	require.NotNil(t, c)
	gs := req.Status.Generation
	require.NotNil(t, gs, "%+v", c)
	assert.Equal(t, int64(6), gs.Proposed, "above the acknowledged counter's region")
}

// The ceremony's floor record write tests every field it read (guard
// fencing-exec-floor-tests), and its Lease write the holder, the term
// nonce and the resourceVersion read (guard fencing-exec-lease-tests): a
// write from a stale read fails.
func TestRestore_MovesTestWhatTheyRead(t *testing.T) {
	ctx := context.Background()
	f := newRestoreFixture(t)
	uid := string(f.provider.UID)
	stale := floorOf(t, f.admin, f.ns, uid)
	cur := floorOf(t, f.admin, f.ns, uid)
	setFloor(t, f.admin, f.ns, uid, cur.issued+1, cur.applied, cur.writeCounter+1)
	tgt := ceremonyTarget{p: ProviderRef{Namespace: f.ns, Name: "ch", UID: uid}, restored: true, issued: 2<<regionShift + 1,
		applied: at(2, 2), checkpoint: hexDigest("cp"), restore: hexDigest("rs")}
	require.Error(t, f.x.moveFloorFrom(ctx, tgt, 2, "2026-12-10T00:00:00Z", stale), "a floor record changed since it was read")
	assert.Equal(t, uint64(1), floorOf(t, f.admin, f.ns, uid).generation)

	lease, err := f.admin.CoordinationV1().Leases(f.ns).Get(ctx, LeaderElectionID, metav1.GetOptions{})
	require.NoError(t, err)
	require.NoError(t, renew(ctx, f.lock))
	require.Error(t, f.x.moveLeaseFrom(ctx, []ceremonyTarget{tgt}, 2, lease), "a Lease changed since it was read")
	assert.Equal(t, uint64(1), leaseGen(t, f.admin, f.ns))
}

// A generation proposed without the margin opens only logs whose heads are
// still verified current: a valid record that appears under the jam's
// delete marker after the certification was recorded fails the request
// (guard fencing-exec-current-at-open).
func TestRestore_NoMarginNeedsCurrentAtOpen(t *testing.T) {
	ctx := context.Background()
	f := newRestoreFixture(t)
	uid := string(f.provider.UID)
	head := floorOf(t, f.admin, f.ns, uid).applied
	f.log.srv.PutDeleteMarker(f.log.key(uid, head.Next()))
	req := f.runToAwaitingIssuer(nil)
	require.Equal(t, int64(2), req.Status.Generation.Proposed)
	f.principal(req, 2)
	f.x.hook = func(p restorePoint) error {
		if p == pointAfterCertify {
			return errRestoreStopped
		}
		return nil
	}
	require.ErrorIs(t, f.reconcile(req), errRestoreStopped)
	recs, err := f.log.newLog(t, f.log.signer).Survey(ctx, uid)
	require.NoError(t, err)
	prev := digestOf(t, recs.Head())
	f.log.forge(t, f.log.signer, f.log.key(uid, head.Next()), LogRecord{Kind: LogRecordReserve, InstallID: testInstallHex,
		ProviderUID: uid, Position: head.Next(), Generation: 1, Counter: 99, TermNonce: testNonce}, prev, 0)
	f.start(leaseGen(t, f.admin, f.ns))
	require.NoError(t, f.reconcile(req))
	req = f.get(req)
	require.Equal(t, infrav1alpha1.PhaseFailed, req.Status.Phase, "%+v", execCondition(req))
	assert.Contains(t, execCondition(req).Message, "no longer verified current")
	assert.Equal(t, uint64(1), leaseGen(t, f.admin, f.ns))
}
