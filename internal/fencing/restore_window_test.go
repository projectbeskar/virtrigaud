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

	infrav1alpha1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1alpha1"
)

// Revocations that land while the ceremony moves the install (after the
// restored log's new incarnation, after the other log's generation advance,
// and after the floor records moved but before the authority did) never
// put a record of the old generation into a log already at the new one
// (guard fencing-append-at-log-generation): they are queued, the ceremony
// completes, and they are written at the new generation afterwards.
func TestRestore_RevocationsDuringTheMove(t *testing.T) {
	ctx := context.Background()
	f := newRestoreFixture(t)
	uid, other := string(f.provider.UID), string(f.other.UID)
	f.restoreEtcd()
	req := f.runToAwaitingIssuer(acknowledge)
	g := uint64(req.Status.Generation.Proposed)
	f.principal(req, g)
	ids := map[restorePoint]Revocation{
		pointAfterOpen:    {HostID: f.ns + "/h1", EnrolmentID: testEnrolment(21)},
		pointAfterAdvance: {HostID: f.ns + "/h2", EnrolmentID: testEnrolment(22)},
		pointAfterFloors:  {HostID: f.ns + "/h3", EnrolmentID: testEnrolment(23)},
	}
	f.x.hook = func(p restorePoint) error {
		if r, ok := ids[p]; ok {
			for _, u := range []string{uid, other} {
				out, err := f.auth.Revoke(ctx, u, r)
				require.NoError(t, err)
				assert.Contains(t, []RevocationOutcome{RevocationQueued, RevocationLogged}, out)
			}
		}
		return nil
	}
	require.NoError(t, f.reconcile(req))
	req = f.get(req)
	require.Equal(t, infrav1alpha1.PhaseCompleted, req.Status.Phase, "%+v", execCondition(req))

	require.NoError(t, renew(ctx, f.lock))
	for _, u := range []string{uid, other} {
		requireEpoch(t, f.auth, u)
		requireEpoch(t, f.auth, u) // drain anything still queued
		recs, err := f.log.readAll(t, u)
		require.NoError(t, err, "the log reads: nothing of the old generation landed in it after the move")
		for _, r := range ids {
			revoked, err := f.auth.Revoked(ctx, u, r.EnrolmentID)
			require.NoError(t, err)
			assert.True(t, revoked, "%s on %s", r.EnrolmentID, u)
		}
		for _, r := range recs {
			if r.Position.Incarnation == g || r.Generation == g {
				assert.Equal(t, g, r.Generation, "every record after the move is at the new generation")
			}
		}
		assert.Empty(t, floorOf(t, f.admin, f.ns, u).pending, "the queue drained")
	}
}
