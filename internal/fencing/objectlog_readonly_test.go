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
)

// A read-only log needs no signer, reads and verifies like Records across
// incarnations (a jam is still a jam), and refuses every write and the
// qualification.
func TestObjectLog_ReadOnly(t *testing.T) {
	ctx := context.Background()
	f := newLogFixture(t)
	uid := newUID()
	openTwoIncarnations(t, f, uid, true)
	ro, err := NewObjectLog(ObjectLogConfig{Store: f.store, Prefix: testLogPrefix, TrustDomain: testAuthorityTD, InstallID: testInstallID,
		Anchors: anchorsOf(f.anchor), ReadOnly: true})
	require.NoError(t, err)
	recs, err := ro.ReadRecords(ctx, uid)
	require.NoError(t, err)
	require.Len(t, recs, 1)
	assert.Equal(t, at(3, 2), recs[0].Position)
	assert.False(t, recs[0].Unverified)

	_, err = ro.Append(ctx, LogRecord{})
	require.ErrorIs(t, err, errLogReadOnly)
	_, err = ro.Records(ctx, uid)
	require.ErrorIs(t, err, errLogReadOnly)
	_, err = ro.Qualify(ctx)
	require.ErrorIs(t, err, errLogReadOnly)

	_, err = NewObjectLog(ObjectLogConfig{Store: f.store, Prefix: testLogPrefix, TrustDomain: testAuthorityTD, InstallID: testInstallID,
		Anchors: anchorsOf(f.anchor)})
	require.Error(t, err, "a writing log needs a signer")

	// A record written into the old incarnation after the new one opened
	// breaks the chain when the new incarnation's checkpoint is verified
	// (by a reader that has not verified it before).
	f.appendRec(t, uid, LogRecordReserve, pos(3), 3)
	fresh, err := NewObjectLog(ObjectLogConfig{Store: f.store, Prefix: testLogPrefix, TrustDomain: testAuthorityTD, InstallID: testInstallID,
		Anchors: anchorsOf(f.anchor), ReadOnly: true})
	require.NoError(t, err)
	_, err = fresh.ReadRecords(ctx, uid)
	_ = requireJam(t, err, "older incarnation after the head")
}
