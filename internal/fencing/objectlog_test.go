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
	"bytes"
	"context"
	"crypto/x509"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/projectbeskar/virtrigaud/internal/operation"
	"github.com/projectbeskar/virtrigaud/internal/storage/s3lockfake"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// pos is a position in incarnation 1.
func pos(seq uint64) LogPosition { return LogPosition{Incarnation: 1, Seq: seq} }

// Appended records read back verified, in order, chained, with their
// digests, stored one object per record at the documented key as signed
// records under COMPLIANCE retention of at least the configured period.
func TestObjectLog_AppendAndRead(t *testing.T) {
	f := newLogFixture(t)
	ctx := context.Background()
	uid := newUID()
	g := f.appendRec(t, uid, LogRecordGenesis, pos(1), 0)
	r := f.appendRec(t, uid, LogRecordReserve, pos(2), 7)
	v := f.appendRec(t, uid, LogRecordRevokeHost, pos(3), 0)
	assert.Len(t, g.Digest, 64)
	recs, err := f.log.Records(ctx, uid)
	require.NoError(t, err)
	require.Len(t, recs, 3)
	assert.Equal(t, g.Digest, recs[0].Digest)
	assert.Equal(t, uint64(7), recs[1].Counter)
	assert.Equal(t, r.Digest, recs[1].Digest)
	assert.Equal(t, "host-a", recs[2].HostID)
	assert.Equal(t, v.EnrolmentID, recs[2].EnrolmentID)
	assert.Equal(t, testNonce, recs[1].TermNonce)
	assert.Equal(t, f.srv.Now(), recs[2].StoredAt.UTC())

	key := f.key(uid, pos(2))
	assert.Equal(t, testLogPrefix+"/"+testInstallHex+"/"+uid+"/inc-00000000000000000001/00000000000000000002", key)
	vs := f.srv.Versions(key)
	require.Len(t, vs, 1)
	assert.Equal(t, s3lockfake.ModeCompliance, vs[0].Mode)
	assert.GreaterOrEqual(t, vs[0].RetainUntil.Sub(vs[0].LastModified), MinLogRetention)
	var sb providerv1.SignedBlob
	require.NoError(t, proto.Unmarshal(vs[0].Body, &sb))
	assert.Equal(t, operation.BodyTypeEALRecord, sb.GetBodyType())
	rec, err := operation.DecodeAuthorityRecord(sb.GetBody())
	require.NoError(t, err)
	assert.Equal(t, providerv1.EALRecordKind_EAL_RECORD_KIND_RESERVE, rec.GetKind())
	assert.True(t, bytes.Equal(digestOf(t, g), rec.GetPrevDigest()), "chained to the genesis")

	// A second log (another manager) reads the same and appends after.
	other := f.newLog(t, f.signer)
	recs2, err := other.Records(ctx, uid)
	require.NoError(t, err)
	assert.Equal(t, recs, recs2)
	_, err = other.Append(ctx, LogRecord{Kind: LogRecordReserve, InstallID: testInstallHex, ProviderUID: uid, Position: pos(3),
		Generation: 1, Counter: 8, TermNonce: testNonce})
	require.ErrorIs(t, err, ErrLogPositionTaken, "a taken position is a lost conditional create")
	// A log that never read the Provider chains through the store.
	third := f.newLog(t, f.signer)
	_, err = third.Qualify(ctx)
	require.NoError(t, err)
	_, err = third.Append(ctx, LogRecord{Kind: LogRecordReserve, InstallID: testInstallHex, ProviderUID: uid, Position: pos(4),
		Generation: 1, Counter: 8, TermNonce: testNonce})
	require.NoError(t, err)
	recs, err = f.log.Records(ctx, uid)
	require.NoError(t, err)
	assert.Len(t, recs, 4)

	empty, err := f.log.Records(ctx, newUID())
	require.NoError(t, err)
	assert.Empty(t, empty)
}

// Append refuses records it must never write.
func TestObjectLog_AppendRefusals(t *testing.T) {
	f := newLogFixture(t)
	ctx := context.Background()
	uid := newUID()
	base := LogRecord{InstallID: testInstallHex, ProviderUID: uid, Generation: 1, TermNonce: testNonce}
	for name, mutate := range map[string]func(*LogRecord){
		"another install":         func(r *LogRecord) { r.InstallID = strings.Repeat("ab", 16) },
		"another generation":      func(r *LogRecord) { r.Generation = 2 },
		"reserve opening":         func(r *LogRecord) { r.Kind, r.Position = LogRecordReserve, pos(1) },
		"genesis later":           func(r *LogRecord) { r.Kind, r.Position = LogRecordGenesis, pos(2) },
		"unwritable kind":         func(r *LogRecord) { r.Kind, r.Position = LogRecordKind("ceremony"), pos(2) },
		"revocation without host": func(r *LogRecord) { r.Kind, r.Position = LogRecordRevokeHost, pos(2) },
		"zero position":           func(r *LogRecord) { r.Position = LogPosition{} },
	} {
		rec := base
		rec.Kind, rec.Position = LogRecordGenesis, pos(1)
		mutate(&rec)
		if rec.Position.Seq == 2 {
			f.appendRec(t, newUID(), LogRecordGenesis, pos(1), 0)
		}
		_, err := f.log.Append(ctx, rec)
		assert.Error(t, err, name)
	}
	// A signer outage is unavailable.
	f.signer.setFail(errors.New("custody down"))
	_, err := f.log.Append(ctx, LogRecord{Kind: LogRecordGenesis, InstallID: testInstallHex, ProviderUID: uid, Position: pos(1),
		Generation: 1, TermNonce: testNonce})
	require.ErrorIs(t, err, ErrLogUnavailable)
}

// A delete marker at the head + 1 with nothing valid under it is a jam that
// is consistent; a delete marker placed over a valid record is a jam that
// masks a valid record (guards fencing-log-delete-marker and
// fencing-jam-exit-version-aware).
func TestObjectLog_DeleteMarkers(t *testing.T) {
	f := newLogFixture(t)
	ctx := context.Background()
	uid := newUID()
	f.appendRec(t, uid, LogRecordGenesis, pos(1), 0)
	f.appendRec(t, uid, LogRecordReserve, pos(2), 2)

	f.srv.PutDeleteMarker(f.key(uid, pos(3)))
	_, err := f.log.Records(ctx, uid)
	j := requireJam(t, err, "delete marker")
	assert.Equal(t, pos(3), j.Position)
	assert.False(t, j.MaskedValidRecord, "nothing valid lies under the marker")

	uid2 := newUID()
	f.appendRec(t, uid2, LogRecordGenesis, pos(1), 0)
	f.appendRec(t, uid2, LogRecordReserve, pos(2), 2)
	f.appendRec(t, uid2, LogRecordRevokeHost, pos(3), 0)
	f.srv.PutDeleteMarker(f.key(uid2, pos(3)))
	_, err = f.log.Records(ctx, uid2)
	j = requireJam(t, err, "delete marker")
	assert.True(t, j.MaskedValidRecord, "a valid revocation is masked by the marker")
	assert.Contains(t, err.Error(), "not a consistent jam")

	// A create that lands over a marker is a second version.
	uid3 := newUID()
	f.appendRec(t, uid3, LogRecordGenesis, pos(1), 0)
	f.srv.PutDeleteMarker(f.key(uid3, pos(2)))
	f.appendRec(t, uid3, LogRecordReserve, pos(2), 2)
	_, err = f.log.Records(ctx, uid3)
	_ = requireJam(t, err, "delete marker")
}

// A second version of a record key is a jam (guard
// fencing-log-second-version).
func TestObjectLog_SecondVersion(t *testing.T) {
	f := newLogFixture(t)
	uid := newUID()
	f.appendRec(t, uid, LogRecordGenesis, pos(1), 0)
	f.appendRec(t, uid, LogRecordReserve, pos(2), 2)
	k := f.key(uid, pos(2))
	vs := f.srv.Versions(k)
	f.srv.PutVersion(k, vs[0].Body, s3lockfake.ModeCompliance, vs[0].RetainUntil)
	_, err := f.log.Records(context.Background(), uid)
	j := requireJam(t, err, "second version")
	assert.True(t, j.MaskedValidRecord, "the first version is valid and no longer current")
}

// Records that do not form the chain are jams, each with its own reason.
func TestObjectLog_ChainAndPositionAnomalies(t *testing.T) {
	cases := []struct {
		name  string
		guard mutationGuard
		build func(t *testing.T, f *logFixture, uid string, g, r LogRecord)
		want  string
	}{
		{"gap", guardLogGap, func(t *testing.T, f *logFixture, uid string, _, r LogRecord) {
			f.forge(t, f.signer, f.key(uid, pos(4)), LogRecord{Kind: LogRecordReserve, InstallID: testInstallHex, ProviderUID: uid,
				Position: pos(4), Generation: 1, Counter: 3, TermNonce: testNonce}, digestOf(t, r), 0)
		}, "gap"},
		{"chain", guardLogChain, func(t *testing.T, f *logFixture, uid string, g, _ LogRecord) {
			f.forge(t, f.signer, f.key(uid, pos(3)), LogRecord{Kind: LogRecordReserve, InstallID: testInstallHex, ProviderUID: uid,
				Position: pos(3), Generation: 1, Counter: 3, TermNonce: testNonce}, digestOf(t, g), 0)
		}, "does not chain"},
		{"position", guardLogRecordPosition, func(t *testing.T, f *logFixture, uid string, _, r LogRecord) {
			f.forge(t, f.signer, f.key(uid, pos(3)), LogRecord{Kind: LogRecordReserve, InstallID: testInstallHex, ProviderUID: uid,
				Position: pos(4), Generation: 1, Counter: 3, TermNonce: testNonce}, digestOf(t, r), 0)
		}, "another position"},
		{"retention at write", guardLogRetentionAtWrite, func(t *testing.T, f *logFixture, uid string, _, r LogRecord) {
			f.forge(t, f.signer, f.key(uid, pos(3)), LogRecord{Kind: LogRecordReserve, InstallID: testInstallHex, ProviderUID: uid,
				Position: pos(3), Generation: 1, Counter: 3, TermNonce: testNonce}, digestOf(t, r), MinLogRetention-time.Hour)
		}, "retention"},
		{"anchor", guardLogRecordAnchor, func(t *testing.T, f *logFixture, uid string, _, r LogRecord) {
			rogue := newTestRecordSigner(t, newTestAnchor(t), testInstallID, 1)
			f.forge(t, rogue, f.key(uid, pos(3)), LogRecord{Kind: LogRecordReserve, InstallID: testInstallHex, ProviderUID: uid,
				Position: pos(3), Generation: 1, Counter: 3, TermNonce: testNonce}, digestOf(t, r), 0)
		}, "authority anchor"},
		{"generation", guardLogRecordGeneration, func(t *testing.T, f *logFixture, uid string, _, r LogRecord) {
			f.forge(t, f.signer, f.key(uid, pos(3)), LogRecord{Kind: LogRecordReserve, InstallID: testInstallHex, ProviderUID: uid,
				Position: pos(3), Generation: 2, Counter: 3, TermNonce: testNonce}, digestOf(t, r), 0)
		}, "generation is not its signer's"},
		{"signature", guardLogRecordSignature, func(t *testing.T, f *logFixture, uid string, _, r LogRecord) {
			id := f.forge(t, f.signer, f.key(uid, pos(3)), LogRecord{Kind: LogRecordReserve, InstallID: testInstallHex,
				ProviderUID: uid, Position: pos(3), Generation: 1, Counter: 3, TermNonce: testNonce}, digestOf(t, r), 0)
			var sb providerv1.SignedBlob
			blob := f.srv.Versions(f.key(uid, pos(3)))[0].Body
			require.NoError(t, proto.Unmarshal(blob, &sb))
			sb.Body = append([]byte(nil), sb.Body...)
			sb.Body[len(sb.Body)-1] ^= 1
			forged, err := proto.Marshal(&sb)
			require.NoError(t, err)
			f.srv.RemoveVersion(f.key(uid, pos(3)), id)
			f.srv.PutVersion(f.key(uid, pos(3)), forged, s3lockfake.ModeCompliance, f.srv.Now().Add(2*MinLogRetention))
		}, "signature does not verify"},
		{"issuer profile", guardLogRecordIssuerProfile, func(t *testing.T, f *logFixture, uid string, _, r LogRecord) {
			leaf := newTestRecordSignerCA(t, f.anchor, testInstallID, 1, false)
			f.forge(t, leaf, f.key(uid, pos(3)), LogRecord{Kind: LogRecordReserve, InstallID: testInstallHex, ProviderUID: uid,
				Position: pos(3), Generation: 1, Counter: 3, TermNonce: testNonce}, digestOf(t, r), 0)
		}, "not an authority generation issuer"},
		{"provider", guardLogRecordProvider, func(t *testing.T, f *logFixture, uid string, _, r LogRecord) {
			f.forge(t, f.signer, f.key(uid, pos(3)), LogRecord{Kind: LogRecordReserve, InstallID: testInstallHex, ProviderUID: "other",
				Position: pos(3), Generation: 1, Counter: 3, TermNonce: testNonce}, digestOf(t, r), 0)
		}, "another Provider"},
		{"foreign object", "", func(t *testing.T, f *logFixture, uid string, _, _ LogRecord) {
			f.srv.PutVersion(testLogPrefix+"/"+testInstallHex+"/"+uid+"/stray", []byte("x"), "", time.Time{})
		}, "not a record"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newLogFixture(t)
			uid := newUID()
			g := f.appendRec(t, uid, LogRecordGenesis, pos(1), 0)
			r := f.appendRec(t, uid, LogRecordReserve, pos(2), 2)
			c.build(t, f, uid, g, r)
			_, err := f.newLog(t, f.signer).Records(context.Background(), uid)
			_ = requireJam(t, err, c.want)
		})
	}
}

// Raising the configured retention (or a rolling upgrade with mixed
// settings) does not jam records written under the old one: the read check
// is against MinLogRetention, the guaranteed floor.
func TestObjectLog_RaisedRetentionReadsOldRecords(t *testing.T) {
	f := newLogFixture(t)
	uid := newUID()
	f.appendRec(t, uid, LogRecordGenesis, pos(1), 0)
	f.appendRec(t, uid, LogRecordReserve, pos(2), 5)
	l, err := NewObjectLog(ObjectLogConfig{Store: f.store, Prefix: testLogPrefix, TrustDomain: testAuthorityTD, InstallID: testInstallID, Signer: f.signer,
		Anchors: anchorsOf(f.anchor), Retention: DefaultLogRetention, Now: f.srv.Now})
	require.NoError(t, err)
	_, err = l.Qualify(context.Background())
	require.NoError(t, err)
	recs, err := l.Records(context.Background(), uid)
	require.NoError(t, err)
	assert.Len(t, recs, 2)
	_, err = l.Append(context.Background(), LogRecord{Kind: LogRecordReserve, InstallID: testInstallHex, ProviderUID: uid,
		Position: pos(3), Generation: 1, Counter: 6, TermNonce: testNonce})
	require.NoError(t, err)
	v := f.srv.Versions(f.key(uid, pos(3)))[0]
	assert.GreaterOrEqual(t, v.RetainUntil.Sub(v.LastModified), DefaultLogRetention, "writes use the configured period")
	// And the manager with the shorter setting still reads the longer one.
	_, err = f.log.Records(context.Background(), uid)
	require.NoError(t, err)
}

// Records before the newest checkpoint may expire; the log reads from the
// newest checkpoint on (remembering where it is) and a gap before it is no
// anomaly.
func TestObjectLog_CheckpointBoundsReads(t *testing.T) {
	f := newLogFixture(t)
	ctx := context.Background()
	uid := newUID()
	f.appendRec(t, uid, LogRecordGenesis, pos(1), 0)
	f.appendRec(t, uid, LogRecordReserve, pos(2), 2)
	f.appendRec(t, uid, LogRecordReserve, pos(3), 3)
	cp := f.appendRec(t, uid, LogRecordCheckpoint, pos(4), 3)
	require.NotNil(t, cp.Checkpoint)
	assert.Equal(t, pos(3), cp.Checkpoint.Head)
	f.appendRec(t, uid, LogRecordReserve, pos(5), 4)

	recs, err := f.log.Records(ctx, uid)
	require.NoError(t, err)
	require.Len(t, recs, 2, "from the checkpoint on")
	assert.Equal(t, LogRecordCheckpoint, recs[0].Kind)

	// The records before the checkpoint expire.
	for _, s := range []uint64{1, 2} {
		k := f.key(uid, pos(s))
		require.True(t, f.srv.RemoveVersion(k, f.srv.Versions(k)[0].ID))
	}
	before := len(f.srv.Requests())
	recs, err = f.log.Records(ctx, uid)
	require.NoError(t, err)
	assert.Len(t, recs, 2)
	var listed string
	for _, r := range f.srv.Requests()[before:] {
		if strings.Contains(r.Query, "versions") {
			listed = r.Query
		}
	}
	assert.Contains(t, listed, "key-marker=", "the listing starts after the remembered checkpoint")
	assert.Contains(t, listed, "00000000000000000003")

	// A fresh reader (no memory) reads the same records, but can no longer
	// verify the checkpoint's content (the records before it expired): it
	// says so, and the authority decides whether it applied it.
	recs2, err := f.newLog(t, f.signer).Records(ctx, uid)
	require.NoError(t, err)
	assert.False(t, recs[0].Unverified, "verified while its segment was listed")
	assert.True(t, recs2[0].Unverified)
	recs2[0].Unverified = false
	assert.Equal(t, recs, recs2)

	// A gap after the checkpoint is a jam.
	k := f.key(uid, pos(5))
	require.True(t, f.srv.RemoveVersion(k, f.srv.Versions(k)[0].ID))
	f.forge(t, f.signer, f.key(uid, pos(6)), LogRecord{Kind: LogRecordReserve, InstallID: testInstallHex, ProviderUID: uid,
		Position: pos(6), Generation: 1, Counter: 5, TermNonce: testNonce}, digestOf(t, cp), 0)
	_, err = f.newLog(t, f.signer).Records(ctx, uid)
	_ = requireJam(t, err, "gap")
}

// The retention of the newest checkpoint and every record after it is
// extended, extend-only, once it falls below half the configured period;
// records before the checkpoint are left to expire (guard
// fencing-log-retention-extend).
func TestObjectLog_RetentionExtension(t *testing.T) {
	f := newLogFixture(t)
	ctx := context.Background()
	uid := newUID()
	f.appendRec(t, uid, LogRecordGenesis, pos(1), 0)
	f.appendRec(t, uid, LogRecordCheckpoint, pos(2), 0)
	f.appendRec(t, uid, LogRecordReserve, pos(3), 2)
	first := f.srv.Versions(f.key(uid, pos(3)))[0].RetainUntil

	_, err := f.log.Records(ctx, uid)
	require.NoError(t, err)
	assert.Equal(t, first, f.srv.Versions(f.key(uid, pos(3)))[0].RetainUntil, "nothing to extend yet")

	f.srv.Advance(MinLogRetention/2 + 2*logRetentionSkewMargin)
	f.log.mu.Lock()
	f.log.configAt = f.srv.Now()
	f.log.mu.Unlock()
	_, err = f.log.Records(ctx, uid)
	require.NoError(t, err)
	for _, s := range []uint64{2, 3} {
		v := f.srv.Versions(f.key(uid, pos(s)))[0]
		assert.True(t, v.RetainUntil.After(first), "record %d extended", s)
		assert.GreaterOrEqual(t, v.RetainUntil.Sub(f.srv.Now()), MinLogRetention)
	}
	assert.False(t, f.srv.Versions(f.key(uid, pos(1)))[0].RetainUntil.After(first), "the record before the checkpoint is not extended")
}

// Nothing is served from a store that has not qualified, and a store whose
// configuration stops qualifying is refused at the next configuration read
// (guards fencing-log-qualified-only and fencing-log-config-recheck).
func TestObjectLog_QualifiedOnly(t *testing.T) {
	srv, st := newFakeLogStore(t)
	a := newTestAnchor(t)
	s := newTestRecordSigner(t, a, testInstallID, 1)
	l, err := NewObjectLog(ObjectLogConfig{Store: st, Prefix: testLogPrefix, TrustDomain: testAuthorityTD, InstallID: testInstallID, Signer: s,
		Anchors: []*x509.Certificate{a.cert}, Retention: MinLogRetention, Now: srv.Now})
	require.NoError(t, err)
	ctx := context.Background()
	srv.IgnoreIfNoneMatch(true)
	_, err = l.Records(ctx, newUID())
	require.ErrorIs(t, err, ErrLogUnconfigured)
	_, err = l.Append(ctx, LogRecord{Kind: LogRecordGenesis, InstallID: testInstallHex, ProviderUID: newUID(), Position: pos(1),
		Generation: 1, TermNonce: testNonce})
	require.ErrorIs(t, err, ErrLogUnconfigured)
	assert.Empty(t, l.ObjectLockMode())

	// Repaired: the next attempt after the back-off qualifies.
	srv.IgnoreIfNoneMatch(false)
	srv.Advance(logRequalifyAfter)
	_, err = l.Records(ctx, newUID())
	require.NoError(t, err)
	assert.Equal(t, LogRetentionCompliance, l.ObjectLockMode())

	// A lifecycle rule added later is noticed within ten minutes.
	srv.SetLifecycleXML(`<LifecycleConfiguration><Rule><ID>x</ID><Status>Enabled</Status><Filter></Filter>` +
		`<Expiration><Days>1</Days></Expiration></Rule></LifecycleConfiguration>`)
	_, err = l.Records(ctx, newUID())
	require.NoError(t, err, "within the recheck interval")
	srv.Advance(logConfigRecheck)
	_, err = l.Records(ctx, newUID())
	require.ErrorIs(t, err, ErrLogUnconfigured)
	assert.Empty(t, l.ObjectLockMode())
}

// A store outage is unavailable.
func TestObjectLog_Outage(t *testing.T) {
	f := newLogFixture(t)
	uid := newUID()
	f.appendRec(t, uid, LogRecordGenesis, pos(1), 0)
	f.srv.FailWith("", http.StatusServiceUnavailable)
	_, err := f.log.Records(context.Background(), uid)
	require.ErrorIs(t, err, ErrLogUnavailable)
	_, err = f.log.Append(context.Background(), LogRecord{Kind: LogRecordReserve, InstallID: testInstallHex, ProviderUID: uid,
		Position: pos(2), Generation: 1, Counter: 2, TermNonce: testNonce})
	require.ErrorIs(t, err, ErrLogUnavailable)
}

// A store that keeps failing qualification is probed again only after a
// back-off that doubles from a minute up to an hour, so it does not collect
// a locked probe object per evaluation (guard fencing-qualify-backoff).
func TestObjectLog_QualifyBackoff(t *testing.T) {
	srv, st := newFakeLogStore(t)
	a := newTestAnchor(t)
	l, err := NewObjectLog(ObjectLogConfig{Store: st, Prefix: testLogPrefix, TrustDomain: testAuthorityTD, InstallID: testInstallID,
		Signer: newTestRecordSigner(t, a, testInstallID, 1), Anchors: anchorsOf(a), Retention: MinLogRetention, Now: srv.Now})
	require.NoError(t, err)
	srv.UnversionedListing(true) // fails after writing its probe
	probes := func() int { return len(srv.Keys()) }
	ctx := context.Background()
	_, err = l.Records(ctx, newUID())
	require.ErrorIs(t, err, ErrLogUnconfigured)
	require.Equal(t, 1, probes())
	for _, step := range []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute} {
		srv.Advance(step - time.Second)
		_, _ = l.Records(ctx, newUID())
		n := probes()
		srv.Advance(time.Second)
		_, _ = l.Records(ctx, newUID())
		assert.Equal(t, n+1, probes(), "one more probe once the back-off of %s has passed", step)
	}
	for i := 0; i < 20; i++ {
		srv.Advance(time.Hour)
		_, _ = l.Records(ctx, newUID())
	}
	n := probes()
	srv.Advance(time.Hour - time.Second)
	_, _ = l.Records(ctx, newUID())
	assert.Equal(t, n, probes(), "the back-off is capped at an hour, and waited")
}
