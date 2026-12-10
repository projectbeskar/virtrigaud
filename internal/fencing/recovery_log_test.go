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
	"crypto/sha256"
	"encoding/hex"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/projectbeskar/virtrigaud/internal/operation"
	"github.com/projectbeskar/virtrigaud/internal/storage/s3lockfake"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// hexDigest is the hex SHA-256 digest of s.
func hexDigest(s string) string {
	d := sha256.Sum256([]byte(s))
	return hex.EncodeToString(d[:])
}

// testConsumed is a well-formed consumed request: the requester and one
// approver.
func testConsumed(uid string) ConsumedRequest {
	spec := hexDigest("spec-" + uid)
	return ConsumedRequest{RequestUID: uid, SpecDigest: spec, Approvals: []LogApproval{
		{ApprovalUID: uid, ApprovalDigest: spec, IdentityDigest: hexDigest("alice")},
		{ApprovalUID: "approval-" + uid, ApprovalDigest: hexDigest("approval-" + uid), IdentityDigest: hexDigest("bob")},
	}}
}

// testPolicy is a recovery policy whose seal policy is at generation gen.
func testPolicy(gen int64, at time.Time) RecoveryPolicy {
	return RecoveryPolicy{EffectiveSince: at, Objects: []RecoveryPolicyObject{
		{Role: "approval_crd", Name: "approvals", UID: "u-approval-crd", Generation: 1},
		{Role: "seal_policy", Name: "seal", UID: "u-seal", Generation: gen},
	}}
}

// The record codec refuses a consumed request record that does not name at
// least two distinct people with the requester first, and a policy record
// without objects in role order or an effective time.
func TestRecoveryRecordShapes(t *testing.T) {
	good := testConsumed("req-1")
	require.NoError(t, checkConsumed(good))

	one := good
	one.Approvals = good.Approvals[:1]
	assert.ErrorIs(t, checkConsumed(one), errRecordInvalid, "the requester alone")

	twice := testConsumed("req-1")
	twice.Approvals[1].IdentityDigest = twice.Approvals[0].IdentityDigest
	assert.ErrorIs(t, checkConsumed(twice), errRecordInvalid, "one person twice")

	notFirst := testConsumed("req-1")
	notFirst.Approvals[0], notFirst.Approvals[1] = notFirst.Approvals[1], notFirst.Approvals[0]
	assert.ErrorIs(t, checkConsumed(notFirst), errRecordInvalid, "the requester not first")

	badDigest := testConsumed("req-1")
	badDigest.SpecDigest = "00"
	assert.ErrorIs(t, checkConsumed(badDigest), errRecordInvalid)

	now := time.Now()
	require.NoError(t, checkPolicy(testPolicy(1, now)))
	unordered := testPolicy(1, now)
	unordered.Objects[0], unordered.Objects[1] = unordered.Objects[1], unordered.Objects[0]
	assert.ErrorIs(t, checkPolicy(unordered), errRecordInvalid)
	assert.ErrorIs(t, checkPolicy(testPolicy(1, time.Time{})), errRecordInvalid)
	assert.ErrorIs(t, checkPolicy(testPolicy(0, now)), errRecordInvalid)
	assert.ErrorIs(t, checkPolicy(RecoveryPolicy{EffectiveSince: now}), errRecordInvalid)
}

// forgeBody signs body with signer and stores it at key, bypassing the
// codec's checks (a record no honest manager writes).
func (f *logFixture) forgeBody(t *testing.T, signer *testRecordSigner, key string, body []byte) {
	t.Helper()
	input, err := operation.AuthorityRecordSignatureInput(body)
	require.NoError(t, err)
	signer.mu.Lock()
	signer.unchecked = true
	signer.mu.Unlock()
	sig, cert, err := signer.SignAuthorityRecord(context.Background(), input)
	require.NoError(t, err)
	signer.mu.Lock()
	signer.unchecked = false
	signer.mu.Unlock()
	blob, err := sealRecord(sig, cert, body)
	require.NoError(t, err)
	f.srv.PutVersion(key, blob, s3lockfake.ModeCompliance, f.srv.Now().Add(MinLogRetention+logRetentionSkewMargin))
}

// Consumed request and policy records round-trip through the object log
// with their content, and a signed consumed request record naming only the
// requester jams the log on read (guard fencing-record-approver-list).
func TestObjectLog_RecoveryRecords(t *testing.T) {
	ctx := context.Background()
	f := newLogFixture(t)
	uid := newUID()
	f.appendRec(t, uid, LogRecordGenesis, pos(1), 0)
	c := testConsumed("req-1")
	_, err := f.log.Append(ctx, LogRecord{Kind: LogRecordRequestConsumed, InstallID: testInstallHex, ProviderUID: uid,
		Position: pos(2), Generation: 1, TermNonce: testNonce, Consumed: &c})
	require.NoError(t, err)
	p := testPolicy(3, time.Unix(1_800_000_000, 0).UTC())
	_, err = f.log.Append(ctx, LogRecord{Kind: LogRecordRecoveryPolicy, InstallID: testInstallHex, ProviderUID: uid,
		Position: pos(3), Generation: 1, TermNonce: testNonce, Policy: &p})
	require.NoError(t, err)

	recs, err := f.newLog(t, f.signer).Records(ctx, uid)
	require.NoError(t, err)
	require.Len(t, recs, 3)
	assert.Equal(t, &c, recs[1].Consumed)
	require.NotNil(t, recs[2].Policy)
	assert.True(t, samePolicy(&p, recs[2].Policy))
	h := historyOf(recs)
	assert.True(t, h.Consumed["req-1"])
	assert.True(t, samePolicy(&p, h.Policy))

	// The codec refuses to write a record naming the requester alone.
	one := testConsumed("req-2")
	one.Approvals = one.Approvals[:1]
	_, err = f.log.Append(ctx, LogRecord{Kind: LogRecordRequestConsumed, InstallID: testInstallHex, ProviderUID: uid,
		Position: pos(4), Generation: 1, TermNonce: testNonce, Consumed: &one})
	require.ErrorIs(t, err, errRecordInvalid)

	// Signed anyway (a compromised writer), the log refuses to read it.
	head := recs[2]
	m := &providerv1.EALRecord{RecordVersion: operation.AuthorityRecordVersion, InstallId: testInstallID, ProviderUid: uid,
		Incarnation: 1, Seq: 4, PrevDigest: digestOf(t, head), Kind: providerv1.EALRecordKind_EAL_RECORD_KIND_REQUEST_CONSUMED,
		AuthorityGeneration: 1, RequestUid: "req-2", SpecDigest: mustHex(t, one.SpecDigest),
		Approvals: []*providerv1.EALApproval{{ApprovalUid: "req-2", ApprovalDigest: mustHex(t, one.SpecDigest),
			IdentityDigest: mustHex(t, one.Approvals[0].IdentityDigest)}},
		WrittenAt: timestamppb.New(f.srv.Now())}
	body, err := proto.MarshalOptions{Deterministic: true}.Marshal(m)
	require.NoError(t, err)
	f.forgeBody(t, f.signer, f.key(uid, pos(4)), body)
	_, err = f.newLog(t, f.signer).Records(ctx, uid)
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrLogJammed)
}

// mustHex decodes s.
func mustHex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	require.NoError(t, err)
	return b
}

// A checkpoint summarises the consumed requests and the newest policy, and
// a checkpoint that drops a consumed request does not summarise the records
// before it (guard fencing-log-checkpoint-content).
func TestCheckpointSummarisesRecoveryHistory(t *testing.T) {
	ctx := context.Background()
	f := newLogFixture(t)
	uid := newUID()
	f.appendRec(t, uid, LogRecordGenesis, pos(1), 0)
	c := testConsumed("req-9")
	_, err := f.log.Append(ctx, LogRecord{Kind: LogRecordRequestConsumed, InstallID: testInstallHex, ProviderUID: uid,
		Position: pos(2), Generation: 1, TermNonce: testNonce, Consumed: &c})
	require.NoError(t, err)
	p := testPolicy(1, time.Unix(1_800_000_000, 0).UTC())
	pr, err := f.log.Append(ctx, LogRecord{Kind: LogRecordRecoveryPolicy, InstallID: testInstallHex, ProviderUID: uid,
		Position: pos(3), Generation: 1, TermNonce: testNonce, Policy: &p})
	require.NoError(t, err)
	recs, err := f.log.Records(ctx, uid)
	require.NoError(t, err)
	cp := checkpointOf(recs)
	assert.Equal(t, []string{"req-9"}, cp.ConsumedRequests)
	assert.True(t, samePolicy(&p, cp.Policy))

	// Forged without the consumed request: a jam.
	f.forge(t, f.signer, f.key(uid, pos(4)), LogRecord{Kind: LogRecordCheckpoint, InstallID: testInstallHex, ProviderUID: uid,
		Position: pos(4), Generation: 1, Checkpoint: &LogCheckpoint{Head: pos(3), HeadDigest: pr.Digest, HighestGeneration: 1,
			Policy: &p}}, digestOf(t, pr), 0)
	_, err = f.newLog(t, f.signer).Records(ctx, uid)
	_ = requireJam(t, err, "does not summarise the records before it")
}

// ConsumeRequest writes the log first and then the floor record, refuses a
// request already consumed (guard fencing-consumed-once), keeps it consumed
// behind a checkpoint (guard fencing-consumed-from-checkpoint), and a record
// the writer stopped after is absorbed by the next evaluation.
func TestAuthority_ConsumeRequest(t *testing.T) {
	ctx := context.Background()
	cs, ns := testClient(t)
	f := newLogFixture(t)
	tune := func(c *Config) { c.CheckpointEvery = 3 }
	_, a := logTerm(t, cs, ns, f.log, nil, tune)
	uid := newUID()
	requireEpoch(t, a, uid)

	rec, err := a.ConsumeRequest(ctx, uid, testConsumed("req-a"))
	require.NoError(t, err)
	assert.Equal(t, LogRecordRequestConsumed, rec.Kind)
	assert.Equal(t, rec.Position, floorOf(t, cs, ns, uid).applied, "the floor record follows the log")
	h, err := a.RecoveryHistory(ctx, uid)
	require.NoError(t, err)
	assert.True(t, h.Consumed["req-a"])

	_, err = a.ConsumeRequest(ctx, uid, testConsumed("req-a"))
	require.ErrorIs(t, err, ErrRequestConsumed)
	requireEpoch(t, a, uid)

	// A record appended without the floor record (a crash after the log
	// write) is absorbed.
	recs, err := f.log.Records(ctx, uid)
	require.NoError(t, err)
	head := recs[len(recs)-1]
	c := testConsumed("req-b")
	_, err = f.log.Append(ctx, LogRecord{Kind: LogRecordRequestConsumed, InstallID: testInstallHex, ProviderUID: uid,
		Position: head.Position.Next(), Generation: 1, TermNonce: testNonce, Consumed: &c})
	require.NoError(t, err)
	_, b := logTerm(t, cs, ns, f.log, nil, tune)
	requireEpoch(t, b, uid)

	// Checkpoints carry consumed requests forward.
	for i := 0; i < 3; i++ {
		_, n := logTerm(t, cs, ns, f.log, nil, tune)
		requireEpoch(t, n, uid)
	}
	recs, err = f.newLog(t, f.signer).Records(ctx, uid)
	require.NoError(t, err)
	require.Equal(t, LogRecordCheckpoint, recs[0].Kind, "reads start at a checkpoint")
	for _, r := range recs {
		require.NotEqual(t, LogRecordRequestConsumed, r.Kind, "the consumed records lie before the checkpoint")
	}
	_, z := logTerm(t, cs, ns, f.log, nil, tune)
	h, err = z.RecoveryHistory(ctx, uid)
	require.NoError(t, err)
	assert.True(t, h.Consumed["req-a"] && h.Consumed["req-b"], "kept by the checkpoint")
	_, err = z.ConsumeRequest(ctx, uid, testConsumed("req-b"))
	require.ErrorIs(t, err, ErrRequestConsumed)
}

// RecordRecoveryPolicy records a policy once, keeps its effective time while
// the objects are unchanged (guard fencing-policy-continuity), records a
// changed one anew without moving its effective time back (guard
// fencing-policy-monotone), and keeps the newest policy behind a checkpoint.
func TestAuthority_RecordRecoveryPolicy(t *testing.T) {
	ctx := context.Background()
	cs, ns := testClient(t)
	f := newLogFixture(t)
	tune := func(c *Config) { c.CheckpointEvery = 3 }
	_, a := logTerm(t, cs, ns, f.log, nil, tune)
	uid := newUID()
	requireEpoch(t, a, uid)

	t0 := time.Unix(1_800_000_000, 0).UTC()
	// The first record takes force at its objects' own times.
	got, err := a.RecordRecoveryPolicy(ctx, uid, testPolicy(1, t0), t0.Add(10*time.Hour))
	require.NoError(t, err)
	assert.True(t, got.EffectiveSince.Equal(t0))
	got, err = a.RecordRecoveryPolicy(ctx, uid, testPolicy(1, t0.Add(time.Hour)), t0.Add(11*time.Hour))
	require.NoError(t, err)
	assert.True(t, got.EffectiveSince.Equal(t0), "unchanged objects keep the recorded time")
	n := 0
	for _, k := range kinds(t, f, uid) {
		if k == LogRecordRecoveryPolicy {
			n++
		}
	}
	assert.Equal(t, 1, n, "recorded once")

	// A change takes force no earlier than its observation (rounded up to
	// the second), whatever the objects' times say.
	seen := t0.Add(5*time.Minute + 500*time.Millisecond)
	got, err = a.RecordRecoveryPolicy(ctx, uid, testPolicy(2, t0.Add(-time.Hour)), seen)
	require.NoError(t, err)
	assert.Equal(t, int64(2), got.Objects[1].Generation)
	changed := t0.Add(5*time.Minute + time.Second)
	assert.True(t, got.EffectiveSince.Equal(changed), "%s", got.EffectiveSince)

	// A clock behind the last writer's does not move it back.
	got, err = a.RecordRecoveryPolicy(ctx, uid, testPolicy(3, t0.Add(-3*time.Hour)), t0.Add(-2*time.Hour))
	require.NoError(t, err)
	assert.Equal(t, int64(3), got.Objects[1].Generation)
	assert.True(t, got.EffectiveSince.Equal(changed), "%s", got.EffectiveSince)
	requireEpoch(t, a, uid)

	for i := 0; i < 3; i++ {
		_, n := logTerm(t, cs, ns, f.log, nil, tune)
		requireEpoch(t, n, uid)
	}
	require.Equal(t, LogRecordCheckpoint, kinds(t, f, uid)[0])
	_, z := logTerm(t, cs, ns, f.log, nil, tune)
	got, err = z.RecordRecoveryPolicy(ctx, uid, testPolicy(3, t0.Add(48*time.Hour)), t0.Add(49*time.Hour))
	require.NoError(t, err)
	assert.True(t, got.EffectiveSince.Equal(changed), "kept by the checkpoint")
}

// The recovery history fails closed: without a log, before the Provider's
// log exists, and while the log head is behind the floor record (guard
// fencing-history-caught-up); and appends need a term.
func TestAuthority_RecoveryHistoryFailsClosed(t *testing.T) {
	ctx := context.Background()
	cs, ns := testClient(t)
	l := newTestLock(t, cs, ns, "manager-nolog")
	becomeLeader(t, l)
	noLog := newTestAuthority(t, cs, l, nil)
	_, err := noLog.RecoveryHistory(ctx, newUID())
	require.ErrorIs(t, err, ErrRecoveryHistoryUnavailable)

	f := newLogFixture(t)
	_, a := logTerm(t, cs, ns, f.log, nil, nil)
	_, err = a.ConsumeRequest(ctx, newUID(), testConsumed("req-x"))
	require.ErrorIs(t, err, ErrRecoveryHistoryUnavailable, "a Provider whose log was never initialised")

	uid := newUID()
	requireEpoch(t, a, uid)
	fl := floorOf(t, cs, ns, uid)
	setFloor(t, cs, ns, uid, fl.issued, fl.applied.Next().Next(), fl.writeCounter+1)
	_, err = a.RecoveryHistory(ctx, uid)
	require.ErrorIs(t, err, ErrRecoveryHistoryUnavailable, "the head is behind the floor record")
}
