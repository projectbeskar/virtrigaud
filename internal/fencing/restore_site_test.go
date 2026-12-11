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
	"crypto/x509"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	infrav1alpha1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1alpha1"
)

// A site_restore request is carried out as an authority restore whose
// records name the site_restore action (guard fencing-site-restore-recorded):
// the restore record that opens the restored Provider's new incarnation and
// the other Provider's generation advance both say site_restore, so every
// host of the restored Provider enters restored mode when it accepts the
// record. It may carry the authority restore parameters.
func TestRestore_SiteRestoreRecordsTheAction(t *testing.T) {
	f := newRestoreFixture(t)
	uid, other := string(f.provider.UID), string(f.other.UID)
	head := floorOf(t, f.admin, f.ns, uid).applied
	f.log.srv.PutDeleteMarker(f.log.key(uid, head.Next()))
	requireHeld(t, f.auth, uid, HeldLogJammed)

	req := f.runToAwaitingIssuer(func(r *infrav1alpha1.FencingRecoveryRequest) {
		r.Spec.Action = infrav1alpha1.ActionSiteRestore
		r.Spec.Parameters = &infrav1alpha1.RecoveryParameters{AuthorityRestore: &infrav1alpha1.AuthorityRestoreParameters{}}
	})
	f.principal(req, 2)
	require.NoError(t, f.reconcile(req))
	req = f.get(req)
	require.Equal(t, infrav1alpha1.PhaseCompleted, req.Status.Phase, "%+v", execCondition(req))

	blob, err := f.olog.RecordBlob(context.Background(), uid, at(2, 1))
	require.NoError(t, err)
	o, err := openRecord(blob, []*x509.Certificate{f.log.anchor.cert}, testAuthorityTD, testInstallID)
	require.NoError(t, err)
	restore := o.rec.Restore
	require.NotNil(t, restore, "the restored log opens incarnation 2")
	assert.Equal(t, CauseSiteRestore, restore.Action)
	assert.Equal(t, string(req.UID), restore.Request.RequestUID)

	orecs, err := f.log.readAll(t, other)
	require.NoError(t, err)
	var adv *GenerationAdvance
	for _, r := range orecs {
		if r.Kind == LogRecordGenerationAdvance && r.Advance != nil && r.Advance.Generation == 2 {
			adv = r.Advance
		}
	}
	require.NotNil(t, adv, "the other Provider's log advances to generation 2")
	assert.Equal(t, CauseSiteRestore, adv.Cause)
}
