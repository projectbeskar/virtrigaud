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

// A later restore record that acknowledges an old incarnation's tail ends
// the jam on it: reads skip the acknowledged keys, the revocation found
// there is carried into the new incarnation's checkpoint, and a record
// written into the old incarnation past the acknowledged range jams again
// (guards fencing-tail-ack-exact, fencing-tail-revocations-carried).
func TestObjectLog_AcknowledgedTail(t *testing.T) {
	ctx := context.Background()
	f := newLogFixture(t)
	uid := newUID()
	written := openTwoIncarnations(t, f, uid, true)
	rev := f.appendRec(t, uid, LogRecordRevokeHost, pos(3), 0)
	_, err := f.readAll(t, uid)
	_ = requireJam(t, err, "older incarnation after the head")

	l5 := f.genLog(t, 5)
	r := f.restore(t, 5, written[3].Position)
	r.AcknowledgedTails = []AcknowledgedTail{{Incarnation: 1, AfterSeq: 2, LastSeq: 3, RevokedEnrolments: []string{rev.EnrolmentID}, Seqs: []uint64{3}}}
	rs, err := l5.Append(ctx, LogRecord{Kind: LogRecordCeremony, InstallID: testInstallHex, ProviderUID: uid,
		Position: at(5, 1), Generation: 5, TermNonce: testNonce, Restore: &r})
	require.NoError(t, err)
	recs, err := f.readAll(t, uid)
	require.NoError(t, err, "the acknowledged tail no longer jams")
	assert.Equal(t, at(5, 1), recs[len(recs)-1].Position)
	require.NotNil(t, recs[len(recs)-1].Restore)
	assert.Equal(t, r.AcknowledgedTails, recs[len(recs)-1].Restore.AcknowledgedTails, "the tails round-trip")

	cp := checkpointOf([]LogRecord{written[3], rs})
	assert.Contains(t, cp.RevokedEnrolments, rev.EnrolmentID, "the tail's revocation is carried")
	assert.Contains(t, cp.ConsumedRequests, "req-restore", "the restore record consumes its request")
	_, err = l5.Append(ctx, LogRecord{Kind: LogRecordCheckpoint, InstallID: testInstallHex, ProviderUID: uid,
		Position: at(5, 2), Generation: 5, TermNonce: testNonce, Checkpoint: &cp})
	require.NoError(t, err)
	reader := f.newLog(t, f.signer)
	recs, err = reader.Records(ctx, uid)
	require.NoError(t, err)
	require.Len(t, recs, 1)
	assert.False(t, recs[0].Unverified, "verified across the acknowledged keys")
	assert.Contains(t, recs[0].Checkpoint.RevokedEnrolments, rev.EnrolmentID)

	f.appendRec(t, uid, LogRecordReserve, pos(4), 9)
	_, err = f.readAll(t, uid)
	_ = requireJam(t, err, "older incarnation after the head")
}

// A restore record's acknowledged tails must be ranges of older
// incarnations, one each, in order, with distinct revocations.
func TestCheckAckTails(t *testing.T) {
	id := testInstallHex
	at5 := at(5, 1)
	require.NoError(t, checkAckTails([]AcknowledgedTail{{Incarnation: 1, AfterSeq: 2, LastSeq: 5, Seqs: []uint64{3, 5}},
		{Incarnation: 3, LastSeq: 1, RevokedEnrolments: []string{id}, Seqs: []uint64{1}}}, at5))
	for _, bad := range [][]AcknowledgedTail{
		{{Incarnation: 5, AfterSeq: 1, LastSeq: 2, Seqs: []uint64{2}}},
		{{Incarnation: 1, AfterSeq: 2, LastSeq: 2, Seqs: []uint64{2}}},
		{{Incarnation: 3, LastSeq: 1, Seqs: []uint64{1}}, {Incarnation: 1, LastSeq: 1, Seqs: []uint64{1}}},
		{{Incarnation: 1, LastSeq: 1, RevokedEnrolments: []string{id, id}, Seqs: []uint64{1}}},
		{{Incarnation: 1, LastSeq: 1, RevokedEnrolments: []string{"zz"}, Seqs: []uint64{1}}},
		{{Incarnation: 1, AfterSeq: 2, LastSeq: 3}},
		{{Incarnation: 1, AfterSeq: 2, LastSeq: 5, Seqs: []uint64{3, 4}}},
		{{Incarnation: 1, AfterSeq: 2, LastSeq: 5, Seqs: []uint64{2, 5}}},
		{{Incarnation: 1, AfterSeq: 2, LastSeq: 5, Seqs: []uint64{4, 4, 5}}},
	} {
		require.ErrorIs(t, checkAckTails(bad, at5), errRecordInvalid, "%+v", bad)
	}
}

// An acknowledged tail covers exactly the keys the survey found, not the
// gaps between them (guard fencing-tail-ack-exact): a jam at two keys with a
// gap is exited, and a record that appears later in the gap jams again.
func TestAuthority_AcknowledgedTailWithGap(t *testing.T) {
	ctx := context.Background()
	cs, ns := testClient(t)
	f := newLogFixture(t)
	_, a := logTerm(t, cs, ns, f.log, nil, nil)
	uid := newUID()
	requireEpoch(t, a, uid)
	head := floorOf(t, cs, ns, uid).applied
	f.srv.PutDeleteMarker(f.key(uid, head.Next()))
	f.srv.PutDeleteMarker(f.key(uid, head.Next().Next().Next()))
	b := genTerm(t, cs, ns, 2, f.genLog(t, 2), nil)
	s, err := f.log.Survey(ctx, uid)
	require.NoError(t, err)
	require.Len(t, s.Tails, 1)
	assert.Equal(t, []uint64{head.Seq + 1, head.Seq + 3}, s.Tails[0].Seqs)
	r := f.restore(t, 2, head)
	r.CounterFloor = 2<<regionShift + 1
	_, err = b.openIncarnation(ctx, uid, r, openOptions{survey: &s})
	require.NoError(t, err)
	_, err = f.readAll(t, uid)
	require.NoError(t, err, "the acknowledged keys no longer jam")

	f.forge(t, f.signer, f.key(uid, head.Next().Next()), LogRecord{Kind: LogRecordReserve, InstallID: testInstallHex,
		ProviderUID: uid, Position: head.Next().Next(), Generation: 1, Counter: 77, TermNonce: testNonce}, nil, 0)
	_, err = f.readAll(t, uid)
	require.ErrorIs(t, err, ErrLogJammed, "a key that appears in the gap is not acknowledged")
}
