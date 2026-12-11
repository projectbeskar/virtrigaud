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

// A log that reads surveys to the same records, with no jam and no tail.
func TestSurvey_ReadableLog(t *testing.T) {
	ctx := context.Background()
	f := newLogFixture(t)
	uid := newUID()
	f.appendRec(t, uid, LogRecordGenesis, pos(1), 0)
	f.appendRec(t, uid, LogRecordReserve, pos(2), 7)
	s, err := f.log.Survey(ctx, uid)
	require.NoError(t, err)
	assert.Nil(t, s.Jam)
	require.Len(t, s.Records, 2)
	assert.Equal(t, pos(2), s.Head().Position)
	assert.Equal(t, uint64(7), s.MaxCounter)
	assert.Equal(t, uint64(1), s.MaxGeneration)
	assert.Empty(t, s.Tails)
}

// A delete marker at the key after the head, with no valid version there
// in any version, is a jammed but consistent log: the prefix ends at the
// last valid record and the marker's key is a tail.
func TestSurvey_JammedButConsistent(t *testing.T) {
	ctx := context.Background()
	f := newLogFixture(t)
	uid := newUID()
	f.appendRec(t, uid, LogRecordGenesis, pos(1), 0)
	f.appendRec(t, uid, LogRecordReserve, pos(2), 7)
	f.srv.PutDeleteMarker(f.key(uid, pos(3)))
	s, err := f.log.Survey(ctx, uid)
	require.NoError(t, err)
	require.NotNil(t, s.Jam)
	assert.True(t, s.Consistent)
	assert.Equal(t, pos(2), s.Head().Position)
	assert.Equal(t, []AcknowledgedTail{{Incarnation: 1, AfterSeq: 2, LastSeq: 3, Seqs: []uint64{3}, AfterGeneration: 1}}, s.Tails,
		"the tail names the generation of the head it follows")
	assert.Equal(t, uint64(1), s.TailIncarnation)
}

// A delete marker placed over a valid record makes the jam not consistent
// (guard fencing-survey-masked-unverified), and the masked record's counter
// still counts (guard fencing-survey-noncurrent-max).
func TestSurvey_MaskedRecord(t *testing.T) {
	ctx := context.Background()
	f := newLogFixture(t)
	uid := newUID()
	f.appendRec(t, uid, LogRecordGenesis, pos(1), 0)
	f.appendRec(t, uid, LogRecordReserve, pos(2), 7)
	f.appendRec(t, uid, LogRecordReserve, pos(3), 9)
	f.srv.PutDeleteMarker(f.key(uid, pos(3)))
	s, err := f.log.Survey(ctx, uid)
	require.NoError(t, err)
	require.NotNil(t, s.Jam)
	assert.False(t, s.Consistent, "a valid record hides under the marker")
	assert.Equal(t, pos(2), s.Head().Position)
	assert.Equal(t, uint64(9), s.MaxCounter, "the masked reservation counts")
}

// A record a deposed writer left after the head a newer incarnation chained
// to is a tail of the old incarnation; the newest incarnation still reads,
// and the revocation there counts.
func TestSurvey_OldIncarnationTail(t *testing.T) {
	ctx := context.Background()
	f := newLogFixture(t)
	uid := newUID()
	openTwoIncarnations(t, f, uid, true)
	rev := f.appendRec(t, uid, LogRecordRevokeHost, pos(3), 0)
	s, err := f.log.Survey(ctx, uid)
	require.NoError(t, err)
	require.NotNil(t, s.Jam)
	assert.True(t, s.Consistent, "an old incarnation's tail does not unverify the newest incarnation")
	assert.Equal(t, at(3, 2), s.Head().Position)
	assert.Equal(t, []AcknowledgedTail{{Incarnation: 1, AfterSeq: 2, LastSeq: 3, RevokedEnrolments: []string{rev.EnrolmentID}, Seqs: []uint64{3},
		MaxGeneration: 1}}, s.Tails, "the tail names the highest generation its records were signed under")
	assert.Contains(t, s.Revoked, rev.EnrolmentID)
	assert.Equal(t, uint64(3), s.MaxGeneration)
}

// A jammed but consistent log is opened past its jam: the restore record
// chains to the last valid record, acknowledges the tail and carries the
// request (no consumed or certified record could be appended to the jammed
// log); the log reads again, and the new checkpoint carries the request as
// consumed. An object at or above the new incarnation refuses (guard
// fencing-open-past-jam-tails-below).
func TestAuthority_OpenIncarnationPastJam(t *testing.T) {
	ctx := context.Background()
	cs, ns := testClient(t)
	f := newLogFixture(t)
	_, a := logTerm(t, cs, ns, f.log, nil, nil)
	uid := newUID()
	requireEpoch(t, a, uid)
	head := floorOf(t, cs, ns, uid).applied
	f.srv.PutDeleteMarker(f.key(uid, head.Next()))
	requireHeld(t, a, uid, HeldLogJammed)
	uid2 := newUID()
	requireEpoch(t, a, uid2)
	head2 := floorOf(t, cs, ns, uid2).applied
	f.srv.PutDeleteMarker(f.key(uid2, head2.Next()))
	f.srv.PutDeleteMarker(f.key(uid2, at(2, 1)))

	b := genTerm(t, cs, ns, 2, f.genLog(t, 2), nil)
	s, err := f.log.Survey(ctx, uid)
	require.NoError(t, err)
	require.True(t, s.Consistent)
	r := f.restore(t, 2, head)
	r.CounterFloor = 2<<regionShift + 1
	out, err := b.openIncarnation(ctx, uid, r, openOptions{survey: &s})
	require.NoError(t, err)
	require.NotNil(t, out.Restore.Restore)
	assert.Equal(t, head, out.Restore.Restore.OldHead)
	assert.Equal(t, s.Tails, out.Restore.Restore.AcknowledgedTails)
	assert.Equal(t, at(2, 2), out.Checkpoint.Position)
	assert.Contains(t, out.Checkpoint.Checkpoint.ConsumedRequests, r.Request.RequestUID)
	recs, err := f.readAll(t, uid)
	require.NoError(t, err, "the log reads past the acknowledged jam")
	assert.Equal(t, at(2, 2), recs[len(recs)-1].Position)

	again, err := b.openIncarnation(ctx, uid, r, openOptions{survey: &s})
	require.NoError(t, err, "a repeated call finds the incarnation open")
	assert.Equal(t, out.Checkpoint.Digest, again.Checkpoint.Digest)

	// An object at the new incarnation's generation in the tail refuses.
	s2, err := f.log.Survey(ctx, uid2)
	require.NoError(t, err)
	_, err = b.openIncarnation(ctx, uid2, f.restore(t, 2, head2), openOptions{survey: &s2})
	require.ErrorIs(t, err, ErrLogGenerationConflict)
}

// A delete marker in an incarnation newer than the head's, past its first
// keys, is a tail that follows sequence 0 of that incarnation: no record
// the survey read precedes it, so a host position at that incarnation
// before the marker's key names a record nobody found and the restore
// record must not cover it (guard fencing-suffix-tail-after-zero).
func TestSurvey_NewerIncarnationTailFollowsZero(t *testing.T) {
	ctx := context.Background()
	f := newLogFixture(t)
	uid := newUID()
	f.appendRec(t, uid, LogRecordGenesis, pos(1), 0)
	f.appendRec(t, uid, LogRecordReserve, pos(2), 7)
	f.srv.PutDeleteMarker(f.key(uid, at(2, 3)))
	s, err := f.log.Survey(ctx, uid)
	require.NoError(t, err)
	require.NotNil(t, s.Jam)
	assert.Equal(t, pos(2), s.Head().Position)
	assert.Equal(t, []AcknowledgedTail{{Incarnation: 2, AfterSeq: 0, LastSeq: 3, Seqs: []uint64{3}}}, s.Tails,
		"a newer incarnation's tail follows no record the survey read")
}
