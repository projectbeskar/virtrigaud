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
	"encoding/hex"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// genFixture is a log fixture whose current issuer is generation 2 and
// which also holds generation 1's (retired) issuer key under the same
// anchor.
func genFixture(t *testing.T) (*logFixture, *testRecordSigner) {
	t.Helper()
	srv, st := newFakeLogStore(t)
	a := newTestAnchor(t)
	cur := newTestRecordSigner(t, a, testInstallID, 2)
	old := newTestRecordSigner(t, a, testInstallID, 1)
	f := &logFixture{srv: srv, store: st, anchor: a, signer: cur}
	f.log = f.newLog(t, cur)
	_, err := f.log.Qualify(context.Background())
	require.NoError(t, err)
	return f, old
}

// pos2 is a position in incarnation 2.
func pos2(seq uint64) LogPosition { return LogPosition{Incarnation: 2, Seq: seq} }

// A retired generation's issuer key cannot forge a checkpoint that drops a
// revocation: the record's generation is not its incarnation's (guard
// fencing-log-generation-is-incarnation), and even signed by the current
// issuer such a checkpoint does not summarise the records before it (guard
// fencing-log-checkpoint-content).
func TestObjectLog_ForgedCheckpointRefused(t *testing.T) {
	ctx := context.Background()
	enr := hex.EncodeToString([]byte("enrolment-0001ab"))
	setup := func(t *testing.T) (*logFixture, *testRecordSigner, string, LogRecord) {
		f, old := genFixture(t)
		uid := newUID()
		_, err := f.log.Append(ctx, LogRecord{Kind: LogRecordGenesis, InstallID: testInstallHex, ProviderUID: uid,
			Position: pos2(1), Generation: 2, TermNonce: testNonce})
		require.NoError(t, err)
		rv, err := f.log.Append(ctx, LogRecord{Kind: LogRecordRevokeHost, InstallID: testInstallHex, ProviderUID: uid,
			Position: pos2(2), Generation: 2, TermNonce: testNonce, HostID: "ns/h", EnrolmentID: enr})
		require.NoError(t, err)
		recs, err := f.log.Records(ctx, uid)
		require.NoError(t, err)
		require.True(t, revokedIn(recs, enr))
		return f, old, uid, rv
	}

	t.Run("old generation", func(t *testing.T) {
		f, old, uid, rv := setup(t)
		f.forge(t, old, f.key(uid, pos2(3)), LogRecord{Kind: LogRecordCheckpoint, InstallID: testInstallHex, ProviderUID: uid,
			Position: pos2(3), Generation: 1, Checkpoint: &LogCheckpoint{Head: rv.Position, HeadDigest: rv.Digest, HighestGeneration: 1}},
			digestOf(t, rv), 0)
		_, err := f.newLog(t, f.signer).Records(ctx, uid)
		_ = requireJam(t, err, "generation is not its incarnation's")
	})

	t.Run("current generation, wrong content", func(t *testing.T) {
		f, _, uid, rv := setup(t)
		f.forge(t, f.signer, f.key(uid, pos2(3)), LogRecord{Kind: LogRecordCheckpoint, InstallID: testInstallHex, ProviderUID: uid,
			Position: pos2(3), Generation: 2, Checkpoint: &LogCheckpoint{Head: rv.Position, HeadDigest: rv.Digest, HighestGeneration: 2}},
			digestOf(t, rv), 0)
		_, err := f.newLog(t, f.signer).Records(ctx, uid)
		_ = requireJam(t, err, "does not summarise the records before it")
	})

	t.Run("a genesis of a retired generation", func(t *testing.T) {
		f, old := genFixture(t)
		uid := newUID()
		f.forge(t, old, f.key(uid, pos2(1)), LogRecord{Kind: LogRecordGenesis, InstallID: testInstallHex, ProviderUID: uid,
			Position: pos2(1), Generation: 1, TermNonce: testNonce}, nil, 0)
		_, err := f.log.Records(ctx, uid)
		_ = requireJam(t, err, "generation is not its incarnation's")
	})
}

// No record is of an older generation than a checkpoint before it says the
// log reached (guard fencing-log-generation-monotone).
func TestObjectLog_GenerationNeverFalls(t *testing.T) {
	ctx := context.Background()
	f := newLogFixture(t)
	uid := newUID()
	g := f.appendRec(t, uid, LogRecordGenesis, pos(1), 0)
	cp := f.forge(t, f.signer, f.key(uid, pos(2)), LogRecord{Kind: LogRecordCheckpoint, InstallID: testInstallHex, ProviderUID: uid,
		Position: pos(2), Generation: 1, Checkpoint: &LogCheckpoint{Head: pos(1), HeadDigest: g.Digest, HighestGeneration: 2}},
		digestOf(t, g), 0)
	require.NotEmpty(t, cp)
	blob := f.srv.Versions(f.key(uid, pos(2)))[0].Body
	o, err := openRecord(blob, anchorsOf(f.anchor), testAuthorityTD, testInstallID)
	require.NoError(t, err)
	f.forge(t, f.signer, f.key(uid, pos(3)), LogRecord{Kind: LogRecordReserve, InstallID: testInstallHex, ProviderUID: uid,
		Position: pos(3), Generation: 1, Counter: 2, TermNonce: testNonce}, o.digest, 0)
	_, err = f.newLog(t, f.signer).Records(ctx, uid)
	_ = requireJam(t, err, "newer generation than its own")
}

// A checkpoint that names another record than the one before it is refused
// (guard fencing-log-checkpoint-head).
func TestObjectLog_CheckpointHeadMismatch(t *testing.T) {
	ctx := context.Background()
	f := newLogFixture(t)
	uid := newUID()
	g := f.appendRec(t, uid, LogRecordGenesis, pos(1), 0)
	r := f.appendRec(t, uid, LogRecordReserve, pos(2), 2)
	for name, cp := range map[string]*LogCheckpoint{
		"another position": {Head: pos(1), HeadDigest: r.Digest, HighestCounter: 2, HighestGeneration: 1},
		"another digest":   {Head: pos(2), HeadDigest: g.Digest, HighestCounter: 2, HighestGeneration: 1},
	} {
		t.Run(name, func(t *testing.T) {
			k := f.key(uid, pos(3))
			for _, v := range f.srv.Versions(k) {
				f.srv.RemoveVersion(k, v.ID)
			}
			f.forge(t, f.signer, k, LogRecord{Kind: LogRecordCheckpoint, InstallID: testInstallHex, ProviderUID: uid,
				Position: pos(3), Generation: 1, Checkpoint: cp}, digestOf(t, r), 0)
			_, err := f.newLog(t, f.signer).Records(ctx, uid)
			_ = requireJam(t, err, "does not summarise the record before it")
		})
	}
}

// Only a checkpoint or revocation of the current generation is absorbed one
// position ahead of the floor record (guard fencing-absorb-foreign).
func TestAuthority_AbsorbOnlyCurrentGeneration(t *testing.T) {
	cs, ns := testClient(t)
	log := &DirLog{Dir: t.TempDir()}
	sink := newRevocationSink()
	for _, kind := range []LogRecordKind{LogRecordCheckpoint, LogRecordRevokeHost} {
		_, a := logTerm(t, cs, ns, log, sink, nil)
		uid := newUID()
		requireEpoch(t, a, uid)
		recs, err := log.Records(context.Background(), uid)
		require.NoError(t, err)
		rec := LogRecord{Kind: kind, InstallID: testInstallHex, ProviderUID: uid, Position: recs[len(recs)-1].Position.Next(),
			Generation: 2, TermNonce: testNonce, HostID: "ns/h", EnrolmentID: testEnrolment(4)}
		_, err = log.Append(context.Background(), rec)
		require.NoError(t, err)
		requireHeld(t, a, uid, HeldLogJammed) // a generation change without an advance
		assert.Zero(t, sink.count(testEnrolment(4)), "no effect of a foreign generation's revocation")
	}
}
