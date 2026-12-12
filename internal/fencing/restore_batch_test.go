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
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The generation batch records and what an open batch refuses (guards
// fencing-batch-*, fencing-reset-*).

// testBatch is a clock-floor reset batch to generation g of requests uids
// (ascending), led by the first.
func testBatch(g uint64, uids ...string) GenerationBatchOpen {
	return GenerationBatchOpen{Generation: g, Cause: CauseClockFloorReset, RequestUIDs: uids, LeadRequestUID: uids[0]}
}

// testSourceKeys are the key digests of testReset's custody sources.
var testSourceKeys = []string{strings.Repeat("a1", 32), strings.Repeat("b2", 32)}

// testReset is a reset record of request uid for host at generation g.
func testReset(uid, host string, g uint64, issuerDigest string) LogRecord {
	pre := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	return LogRecord{Kind: LogRecordClockFloorReset, HostID: host, EnrolmentID: testEnrolment(3),
		Reset: &ClockFloorReset{ChallengeNonce: "0102030405060708090a0b0c0d0e0f10", PreconditionFloor: pre,
			ResetFloor: time.Date(2026, 12, 15, 11, 0, 0, 0, time.UTC), GenerationFloor: g - 1, CustodySource: "roughtime-a,hsm-b",
			CustodySourceKeyDigests: testSourceKeys, IssuerCertDigest: issuerDigest, Request: testConsumed(uid)}}
}

// batchAdvance moves f's Provider uid's log to generation g for batch b:
// the issuer certification, then the batch's generation advance signed at
// g (the custody prepared). It returns g's issuer digest.
func (f *restoreFixture) batchAdvance(t *testing.T, uid string, b GenerationBatchOpen) string {
	t.Helper()
	ctx := context.Background()
	digest := CertDigest(f.custody.f.genSigner(t, b.Generation).cert)
	_, err := f.auth.AppendIssuerCertified(ctx, uid, IssuerCertification{Generation: b.Generation, CertificateDigest: digest,
		CauseRequestUID: b.LeadRequestUID, CauseSpecDigest: hexDigest("spec-" + b.LeadRequestUID)})
	require.NoError(t, err)
	_, err = f.auth.appendAdvance(ctx, uid, GenerationAdvance{Generation: b.Generation, Cause: b.Cause,
		CauseRequestUID: GenerationBatchUID(b.Generation), VerifiedCurrent: true, IssuerCertDigest: digest})
	require.NoError(t, err)
	return digest
}

// logRecords reads uid's log through the authority's own log.
func (f *restoreFixture) logRecords(t *testing.T, uid string) []LogRecord {
	t.Helper()
	recs, err := f.olog.Records(context.Background(), uid)
	require.NoError(t, err)
	return recs
}

// ordinaryAt appends an ordinary record (a recovery policy) at generation g
// to uid's head through the append choke point.
func (f *restoreFixture) ordinaryAt(t *testing.T, uid string, g uint64) error {
	t.Helper()
	recs := f.logRecords(t, uid)
	p := testPolicy(9, time.Now().UTC().Truncate(time.Second))
	_, err := f.auth.logAppend(context.Background(), recs, LogRecord{Kind: LogRecordRecoveryPolicy, InstallID: testInstallHex,
		ProviderUID: uid, Position: recs[len(recs)-1].Position.Next(), Generation: g, TermNonce: testNonce, Policy: &p})
	return err
}

// An open batch blocks every ordinary record and grant key at or above its
// generation, lets only its own advance, reset records and close through,
// refuses a second batch, and its close re-enables both (guards
// fencing-batch-blocks-minting, -advance-is-batch, -reset-member,
// -one-open, -close-matches, -grant-gate).
func TestBatch_OpenBlocksMintingAndCloseReenables(t *testing.T) {
	ctx := context.Background()
	f := newRestoreFixture(t)
	uid := string(f.provider.UID)
	f.custody.certify(2)
	b := testBatch(2, "req-a", "req-b")
	for _, u := range b.RequestUIDs {
		_, err := f.auth.ConsumeRequest(ctx, uid, testConsumed(u))
		require.NoError(t, err)
	}

	require.NoError(t, f.auth.CheckGrantGeneration(2))
	open, err := f.auth.OpenGenerationBatch(ctx, uid, b)
	require.NoError(t, err)
	assert.Equal(t, uint64(1), open.Generation, "the open record is signed below the batch's generation")
	again, err := f.auth.OpenGenerationBatch(ctx, uid, b)
	require.NoError(t, err, "the same batch again is the record already there")
	assert.Equal(t, open.Position, again.Position)
	_, err = f.auth.OpenGenerationBatch(ctx, uid, testBatch(3, "req-c"))
	require.ErrorIs(t, err, ErrGenerationBatchOpen)

	// A second open past the authority's own check: the choke point.
	recs := f.logRecords(t, uid)
	second := testBatch(3, "req-c")
	_, err = f.auth.logAppend(ctx, recs, LogRecord{Kind: LogRecordGenerationBatchOpen, InstallID: testInstallHex, ProviderUID: uid,
		Position: recs[len(recs)-1].Position.Next(), Generation: 1, TermNonce: testNonce, BatchOpen: &second})
	require.ErrorIs(t, err, errBatchRefused, "no second batch while one is open")

	// The grant gate: nothing at or above 2; the current generation is fine.
	require.ErrorIs(t, f.auth.CheckGrantGeneration(2), ErrGenerationBatchOpen)
	require.ErrorIs(t, f.auth.CheckGrantGeneration(5), ErrGenerationBatchOpen)
	require.NoError(t, f.auth.CheckGrantGeneration(1))
	got, ok := f.auth.OpenBatch()
	require.True(t, ok)
	assert.True(t, got.Equal(b))

	// A close before the batch's advance is refused.
	require.NoError(t, f.custody.PrepareRecordGeneration(ctx, 2))
	_, err = f.auth.CloseGenerationBatch(ctx, uid, b, nil)
	require.Error(t, err, "closed before the batch's generation advance")

	// Below the batch's generation, ordinary records go on.
	require.NoError(t, f.ordinaryAt(t, uid, 1))
	// An advance to the batch's generation naming a request (even the
	// lead) rather than the batch is not the batch's: a host journals the
	// advance's cause request, and the lead's own reset must not find it.
	digest := CertDigest(f.custody.f.genSigner(t, 2).cert)
	_, err = f.auth.AppendIssuerCertified(ctx, uid, IssuerCertification{Generation: 2, CertificateDigest: digest,
		CauseRequestUID: "req-a", CauseSpecDigest: hexDigest("spec-req-a")})
	require.NoError(t, err)
	for _, cause := range []string{"req-z", "req-a", GenerationBatchUID(3)} {
		_, err = f.auth.appendAdvance(ctx, uid, GenerationAdvance{Generation: 2, Cause: CauseClockFloorReset, CauseRequestUID: cause,
			VerifiedCurrent: true, IssuerCertDigest: digest})
		require.ErrorIs(t, err, errBatchRefused, "an advance naming %s is not the batch's", cause)
	}
	assert.Equal(t, "generation-batch-2", GenerationBatchUID(2))
	_, err = f.auth.appendAdvance(ctx, uid, GenerationAdvance{Generation: 2, Cause: CauseClockFloorReset,
		CauseRequestUID: GenerationBatchUID(2), VerifiedCurrent: true, IssuerCertDigest: digest})
	require.NoError(t, err)

	// At the batch's generation: no ordinary record, no reset of another
	// request; the batch's own reset records are taken.
	require.ErrorIs(t, f.ordinaryAt(t, uid, 2), errBatchRefused, "no ordinary record at the batch's generation")
	_, err = f.auth.AppendClockFloorReset(ctx, uid, 2, testReset("req-z", "h1", 2, digest))
	require.Error(t, err, "a reset of a request outside the batch")
	recs = f.logRecords(t, uid)
	stray := testReset("req-z", "h1", 2, digest)
	stray.InstallID, stray.ProviderUID, stray.Position, stray.Generation, stray.TermNonce = testInstallHex, uid,
		recs[len(recs)-1].Position.Next(), 2, testNonce
	_, err = f.auth.logAppend(ctx, recs, stray)
	require.ErrorIs(t, err, errBatchRefused, "the choke point refuses a reset of a request outside the batch")
	r1, err := f.auth.AppendClockFloorReset(ctx, uid, 2, testReset("req-a", "h1", 2, digest))
	require.NoError(t, err)
	r1again, err := f.auth.AppendClockFloorReset(ctx, uid, 2, testReset("req-a", "h1", 2, digest))
	require.NoError(t, err)
	assert.Equal(t, r1.Position, r1again.Position, "resumed: the record already there")

	// A close naming a request it did not reset is refused.
	_, err = f.auth.CloseGenerationBatch(ctx, uid, b, []string{"req-a", "req-b"})
	require.Error(t, err, "req-b has no reset record")
	_, err = f.auth.AbandonGenerationBatch(ctx, uid, b)
	require.Error(t, err, "a batch past its advance is closed, never abandoned")
	cl, err := f.auth.CloseGenerationBatch(ctx, uid, b, []string{"req-a"})
	require.NoError(t, err)
	assert.Equal(t, uint64(2), cl.Generation)

	// Closed: the grant gate and the choke point let generation 2 through.
	require.NoError(t, f.auth.CheckGrantGeneration(2))
	_, ok = f.auth.OpenBatch()
	assert.False(t, ok)
	require.NoError(t, f.ordinaryAt(t, uid, 2), "ordinary records at generation 2 once the batch is closed")

	// The records read back with their content.
	recs = f.logRecords(t, uid)
	var reset, closed *LogRecord
	for i := range recs {
		switch recs[i].Kind {
		case LogRecordClockFloorReset:
			reset = &recs[i]
		case LogRecordGenerationBatchClose:
			closed = &recs[i]
		}
	}
	require.NotNil(t, reset)
	require.NotNil(t, closed)
	assert.Equal(t, "h1", reset.HostID)
	assert.Equal(t, testEnrolment(3), reset.EnrolmentID)
	assert.Equal(t, uint64(1), reset.Reset.GenerationFloor)
	assert.Equal(t, "roughtime-a,hsm-b", reset.Reset.CustodySource)
	assert.Equal(t, testSourceKeys, reset.Reset.CustodySourceKeyDigests, "the key digests round-trip")
	assert.Equal(t, "req-a", reset.Reset.Request.RequestUID)
	assert.True(t, reset.Reset.ResetFloor.Before(reset.Reset.PreconditionFloor))
	assert.Equal(t, []string{"req-a"}, closed.BatchClose.RequestUIDs)
	assert.False(t, closed.BatchClose.Abandoned)
	h, err := f.auth.RecoveryHistory(ctx, uid)
	require.NoError(t, err)
	assert.True(t, h.Consumed["req-a"], "a reset record consumes its request")
}

// A batch closed before its advance is abandoned: nothing was written at
// its generation, and a new batch may open (guard
// fencing-batch-close-matches).
func TestBatch_Abandon(t *testing.T) {
	ctx := context.Background()
	f := newRestoreFixture(t)
	uid := string(f.provider.UID)
	b := testBatch(2, "req-a")
	_, err := f.auth.OpenGenerationBatch(ctx, uid, b)
	require.NoError(t, err)
	_, err = f.auth.AbandonGenerationBatch(ctx, uid, testBatch(3, "req-x"))
	require.NoError(t, err, "another batch than the open one: nothing to do")
	_, ok := f.auth.OpenBatch()
	require.True(t, ok)
	recs := f.logRecords(t, uid)
	wrong := GenerationBatchClose{Generation: 3, Cause: CauseClockFloorReset, Abandoned: true}
	_, err = f.auth.logAppend(ctx, recs, LogRecord{Kind: LogRecordGenerationBatchClose, InstallID: testInstallHex, ProviderUID: uid,
		Position: recs[len(recs)-1].Position.Next(), Generation: 1, TermNonce: testNonce, BatchClose: &wrong})
	require.ErrorIs(t, err, errBatchRefused, "a close of a batch that is not open")

	ab, err := f.auth.AbandonGenerationBatch(ctx, uid, b)
	require.NoError(t, err)
	require.NotNil(t, ab.BatchClose)
	assert.True(t, ab.BatchClose.Abandoned)
	assert.Equal(t, uint64(1), ab.Generation)
	require.NoError(t, f.auth.CheckGrantGeneration(2))
	_, err = f.auth.OpenGenerationBatch(ctx, uid, b)
	require.Error(t, err, "a batch closed in the log is never opened again")
	_, err = f.auth.OpenGenerationBatch(ctx, uid, testBatch(2, "req-b"))
	require.Error(t, err, "a new batch lies above every batch the log records")
	_, err = f.auth.OpenGenerationBatch(ctx, uid, testBatch(3, "req-b"))
	require.NoError(t, err, "a new batch opens once the abandoned one is closed")
}

// A checkpoint carries an open batch forward: read from the checkpoint on,
// the batch is still open; a checkpoint that drops it does not verify
// (guards fencing-batch-carried, fencing-batch-checkpoint-verified).
func TestBatch_CheckpointCarriesOpenBatch(t *testing.T) {
	ctx := context.Background()
	f := newRestoreFixture(t)
	uid, other := string(f.provider.UID), string(f.other.UID)
	b := testBatch(2, "req-a")
	for _, u := range []string{uid, other} {
		_, err := f.auth.OpenGenerationBatch(ctx, u, b)
		require.NoError(t, err)
	}

	// The checkpoint the authority writes carries the batch.
	recs := f.logRecords(t, uid)
	cp := checkpointOf(recs)
	require.NotNil(t, cp.OpenBatch)
	_, err := f.auth.logAppend(ctx, recs, LogRecord{Kind: LogRecordCheckpoint, InstallID: testInstallHex, ProviderUID: uid,
		Position: recs[len(recs)-1].Position.Next(), Generation: 1, TermNonce: testNonce, Checkpoint: &cp})
	require.NoError(t, err)
	recs, err = f.log.readAll(t, uid)
	require.NoError(t, err)
	require.Equal(t, LogRecordCheckpoint, recs[0].Kind, "read from the checkpoint on")
	require.Len(t, recs, 1, "the open record lies before the checkpoint")
	ob := openBatchOf(recs)
	require.NotNil(t, ob, "the checkpoint carries the open batch")
	assert.True(t, ob.Equal(b))
	f.auth.noteBatch(other, nil)
	f.auth.noteBatch(uid, recs)
	require.ErrorIs(t, f.auth.CheckGrantGeneration(2), ErrGenerationBatchOpen, "still open after the checkpoint")
	_, err = f.auth.OpenGenerationBatch(ctx, uid, testBatch(3, "req-b"))
	require.ErrorIs(t, err, ErrGenerationBatchOpen)

	// A checkpoint that leaves the open batch out does not verify.
	recs = f.logRecords(t, other)
	forged := checkpointOf(recs)
	forged.OpenBatch = nil
	_, err = f.olog.Append(ctx, LogRecord{Kind: LogRecordCheckpoint, InstallID: testInstallHex, ProviderUID: other,
		Position: recs[len(recs)-1].Position.Next(), Generation: 1, TermNonce: testNonce, Checkpoint: &forged})
	require.NoError(t, err)
	_, err = f.log.readAll(t, other)
	require.ErrorIs(t, err, ErrLogJammed, "a checkpoint that drops the open batch is a jam")
}

// The record codec refuses malformed batch and reset records (guards
// fencing-batch-open-above, fencing-reset-floor-below,
// fencing-reset-generation-floor).
func TestBatch_RecordChecks(t *testing.T) {
	ctx := context.Background()
	f := newRestoreFixture(t)
	uid := string(f.provider.UID)
	_, err := f.auth.OpenGenerationBatch(ctx, uid, testBatch(1, "req-a"))
	require.Error(t, err, "a batch to the authority's own generation")
	bad := testBatch(2, "req-b", "req-a")
	require.Error(t, checkBatchOpen(bad, 1), "requests out of order")
	bad = testBatch(2, "req-a")
	bad.LeadRequestUID = "req-z"
	require.Error(t, checkBatchOpen(bad, 1), "a lead outside the batch")
	require.Error(t, checkBatchClose(GenerationBatchClose{Generation: 2, Cause: CauseClockFloorReset, Abandoned: true,
		RequestUIDs: []string{"a"}}, 1), "an abandoned batch names no request")
	require.Error(t, checkBatchClose(GenerationBatchClose{Generation: 2, Cause: CauseClockFloorReset}, 1),
		"a close that is not abandoned is at the batch's generation")

	b := testBatch(2, "req-a")
	f.custody.certify(2)
	require.NoError(t, f.custody.PrepareRecordGeneration(ctx, 2))
	_, err = f.auth.OpenGenerationBatch(ctx, uid, b)
	require.NoError(t, err)
	digest := f.batchAdvance(t, uid, b)

	r := testReset("req-a", "h1", 2, digest)
	r.Reset.ResetFloor = r.Reset.PreconditionFloor
	_, err = f.auth.AppendClockFloorReset(ctx, uid, 2, r)
	require.Error(t, err, "a reset floor not below the precondition floor")
	r = testReset("req-a", "h1", 2, digest)
	r.Reset.GenerationFloor = 0
	_, err = f.auth.AppendClockFloorReset(ctx, uid, 2, r)
	require.Error(t, err, "a generation floor that is not the generation - 1")
	r = testReset("req-a", "h1", 2, digest)
	r.Reset.ChallengeNonce = "0102"
	_, err = f.auth.AppendClockFloorReset(ctx, uid, 2, r)
	require.Error(t, err, "a short challenge nonce")
	r = testReset("req-a", "h1", 2, hexDigest("another issuer"))
	_, err = f.auth.AppendClockFloorReset(ctx, uid, 2, r)
	require.ErrorIs(t, err, errRecordInvalid, "a reset record naming another issuer than its signer does not verify")
}
