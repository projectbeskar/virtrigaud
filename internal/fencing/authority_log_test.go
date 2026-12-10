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
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// revocationSink is a revocation effect that records what it retired.
type revocationSink struct {
	mu      sync.Mutex
	retired map[string]int
	queued  []Revocation
	fail    error
}

func newRevocationSink() *revocationSink { return &revocationSink{retired: map[string]int{}} }

// effect is Config.RevocationEffect.
func (s *revocationSink) effect(_ context.Context, _ string, r Revocation) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fail != nil {
		return s.fail
	}
	s.retired[r.EnrolmentID]++
	return nil
}

// onQueued is Config.OnRevocationQueued.
func (s *revocationSink) onQueued(_ string, r Revocation) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.queued = append(s.queued, r)
}

// count is how often enrolment was retired.
func (s *revocationSink) count(enrolment string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.retired[enrolment]
}

// logAuthority returns an authority on l with the object log, the sink and
// options.
func logAuthority(t *testing.T, cs kubernetes.Interface, l *LeaseLock, log AuthorityLog, sink *revocationSink,
	tune func(*Config)) *Authority {
	t.Helper()
	cfg := Config{Client: cs, Lock: l, InstallID: testInstallID, Log: log,
		PolicyCheck: func(context.Context) error { return nil }}
	if sink != nil {
		cfg.RevocationEffect, cfg.OnRevocationQueued = sink.effect, sink.onQueued
	}
	if tune != nil {
		tune(&cfg)
	}
	a, err := NewAuthority(cfg)
	require.NoError(t, err)
	return a
}

// logTerm starts a new term with an authority on f's object log.
func logTerm(t *testing.T, cs kubernetes.Interface, ns string, log AuthorityLog, sink *revocationSink,
	tune func(*Config)) (*LeaseLock, *Authority) {
	t.Helper()
	l := newTestLock(t, cs, ns, "manager-"+newUID()[:8])
	becomeLeader(t, l)
	return l, logAuthority(t, cs, l, log, sink, tune)
}

// testEnrolment is an enrolment id (hex).
func testEnrolment(n byte) string {
	b := make([]byte, 16)
	b[15] = n
	return hex.EncodeToString(b)
}

// kinds lists the kinds of uid's records in f's log.
func kinds(t *testing.T, f *logFixture, uid string) []LogRecordKind {
	t.Helper()
	recs, err := f.newLog(t, f.signer).Records(context.Background(), uid)
	require.NoError(t, err)
	out := make([]LogRecordKind, 0, len(recs))
	for _, r := range recs {
		out = append(out, r.Kind)
	}
	return out
}

// A qualified object log un-holds a fencing Provider: the acquisition writes
// the genesis and the reservation to the store, and the evaluation reports
// the store's retention mode. Every log failure holds with its reason.
func TestAuthority_ObjectLog(t *testing.T) {
	cs, ns := testClient(t)
	f := newLogFixture(t)
	_, a := logTerm(t, cs, ns, f.log, nil, nil)
	uid := newUID()
	c := requireEpoch(t, a, uid)
	assert.Equal(t, uint64(2), c)
	st := a.Evaluate(context.Background(), uid)
	assert.Equal(t, LogRetentionCompliance, st.LogObjectLock)
	assert.Equal(t, []LogRecordKind{LogRecordGenesis, LogRecordReserve}, kinds(t, f, uid))

	// A new term reserves the next counter in the store.
	_, b := logTerm(t, cs, ns, f.log, nil, nil)
	assert.Equal(t, uint64(3), requireEpoch(t, b, uid))

	// Outage: held unreadable.
	f.srv.FailWith("", http.StatusServiceUnavailable)
	requireHeld(t, b, uid, HeldLogUnreadable)
	f.srv.FailWith("", 0)

	// A delete marker at head + 1: held jammed.
	f.srv.PutDeleteMarker(f.key(uid, pos(4)))
	requireHeld(t, b, uid, HeldLogJammed)

	// A lifecycle rule added later: held unconfigured at the next
	// configuration read.
	uid2 := newUID()
	f.srv.SetLifecycleXML(`<LifecycleConfiguration><Rule><ID>x</ID><Status>Enabled</Status><Filter></Filter>` +
		`<Expiration><Days>1</Days></Expiration></Rule></LifecycleConfiguration>`)
	f.srv.Advance(logConfigRecheck)
	requireHeld(t, b, uid2, HeldLogUnconfigured)
	st = b.Evaluate(context.Background(), uid2)
	assert.Empty(t, st.LogObjectLock)
}

// A store that does not qualify keeps every Provider held, unconfigured.
func TestAuthority_UnqualifiedStoreHeld(t *testing.T) {
	cs, ns := testClient(t)
	srv, st := newFakeLogStore(t)
	srv.SetObjectLock(true, "GOVERNANCE")
	a := newTestAnchor(t)
	l, err := NewObjectLog(ObjectLogConfig{Store: st, Prefix: testLogPrefix, TrustDomain: testAuthorityTD, InstallID: testInstallID,
		Signer: newTestRecordSigner(t, a, testInstallID, 1), Anchors: anchorsOf(a), Retention: MinLogRetention, Now: srv.Now})
	require.NoError(t, err)
	_, auth := logTerm(t, cs, ns, l, nil, nil)
	requireHeld(t, auth, newUID(), HeldLogUnconfigured)
	assert.Empty(t, srv.Keys(), "nothing but no probe is written to a misconfigured store")
}

// A checkpoint is written once due (here every 3 records), absorbed like
// any record when the writer stopped before the floor record, and later
// reads start at it (guard fencing-checkpoint-due).
func TestAuthority_Checkpoints(t *testing.T) {
	cs, ns := testClient(t)
	f := newLogFixture(t)
	tune := func(c *Config) { c.CheckpointEvery = 3 }
	uid := newUID()
	for i := 0; i < 4; i++ {
		_, a := logTerm(t, cs, ns, f.log, nil, tune)
		requireEpoch(t, a, uid)
	}
	ks := kinds(t, f, uid)
	require.Equal(t, LogRecordCheckpoint, ks[0], "reads start at the newest checkpoint: %v", ks)
	recs, err := f.newLog(t, f.signer).Records(context.Background(), uid)
	require.NoError(t, err)
	assert.Equal(t, uint64(4), recs[0].Checkpoint.HighestCounter, "the checkpoint carries the highest counter reserved before it")

	// A checkpoint the writer stopped after (log ahead by one) is absorbed.
	_, a := logTerm(t, cs, ns, f.log, nil, tune)
	requireEpoch(t, a, uid)
	recs, err = f.newLog(t, f.signer).Records(context.Background(), uid)
	require.NoError(t, err)
	head := recs[len(recs)-1]
	cp := checkpointOf(recs)
	_, err = f.log.Append(context.Background(), LogRecord{Kind: LogRecordCheckpoint, InstallID: testInstallHex, ProviderUID: uid,
		Position: head.Position.Next(), Generation: 1, TermNonce: testNonce, Checkpoint: &cp})
	require.NoError(t, err)
	_, b := logTerm(t, cs, ns, f.log, nil, tune)
	requireEpoch(t, b, uid)
	assert.Equal(t, head.Position.Next().Next(), floorOf(t, cs, ns, uid).applied, "absorbed, then reserved after it")

	// Age: a checkpoint older than the age is due when records follow it.
	uid2 := newUID()
	ageTune := func(c *Config) { c.CheckpointAge = time.Hour }
	_, c := logTerm(t, cs, ns, f.log, nil, ageTune)
	requireEpoch(t, c, uid2)
	f.srv.Advance(2 * time.Hour)
	f.log.mu.Lock()
	f.log.configAt = f.srv.Now()
	f.log.mu.Unlock()
	_, d := logTerm(t, cs, ns, f.log, nil, ageTune)
	requireEpoch(t, d, uid2)
	assert.NotContains(t, kinds(t, f, uid2), LogRecordCheckpoint, "the late record was the reservation just written")
	requireEpoch(t, d, uid2)
	assert.Equal(t, LogRecordCheckpoint, kinds(t, f, uid2)[0], "due at the next evaluation")
}

// Revocation write order and crash points: the record, then the effect, then
// the floor record; a crash after the record or after the effect leaves the
// log one ahead, and the next evaluation applies the effect (again) and
// raises the floor record (guard fencing-revoke-effect-before-applied).
func TestFencing_RevokeCrashPoints(t *testing.T) {
	for _, point := range []hookPoint{hookAfterRevokeRecord, hookAfterRevokeEffect} {
		cs, ns := testClient(t)
		f := newLogFixture(t)
		sink := newRevocationSink()
		_, a := logTerm(t, cs, ns, f.log, sink, nil)
		uid := newUID()
		requireEpoch(t, a, uid)
		e := testEnrolment(1)
		a.hook = func(p hookPoint) error {
			if p == point {
				return errHookAbort
			}
			return nil
		}
		_, err := a.Revoke(context.Background(), uid, Revocation{HostID: "host-a", EnrolmentID: e})
		require.ErrorIs(t, err, errHookAbort)
		a.hook = nil
		before := sink.count(e)
		if point == hookAfterRevokeRecord {
			assert.Zero(t, before, "the crash came before the effect")
		}
		// The next leader absorbs the revocation: the effect runs.
		_, b := logTerm(t, cs, ns, f.log, sink, nil)
		requireEpoch(t, b, uid)
		assert.Greater(t, sink.count(e), before, "crash point %d: the effect is applied by the absorb", point)
		assert.Equal(t, []LogRecordKind{LogRecordGenesis, LogRecordReserve, LogRecordRevokeHost, LogRecordReserve}, kinds(t, f, uid))
		revoked, err := b.Revoked(context.Background(), uid, e)
		require.NoError(t, err)
		assert.True(t, revoked)
	}

	// No crash: logged, applied once, the floor record at the record.
	cs, ns := testClient(t)
	f := newLogFixture(t)
	sink := newRevocationSink()
	_, a := logTerm(t, cs, ns, f.log, sink, nil)
	uid := newUID()
	requireEpoch(t, a, uid)
	e := testEnrolment(2)
	out, err := a.Revoke(context.Background(), uid, Revocation{HostID: "host-b", EnrolmentID: e})
	require.NoError(t, err)
	assert.Equal(t, RevocationLogged, out)
	assert.Equal(t, 1, sink.count(e))
	assert.Equal(t, pos(3), floorOf(t, cs, ns, uid).applied)
	out, err = a.Revoke(context.Background(), uid, Revocation{HostID: "host-b", EnrolmentID: e})
	require.NoError(t, err)
	assert.Equal(t, RevocationAlreadyLogged, out)
	assert.Equal(t, 2, sink.count(e), "the effect is applied again (idempotent)")
}

// During an authority log outage a revocation is applied at once and
// queued, reported in the state and to the manager; once the log is back the
// queue is appended before any other record (guards
// fencing-revoke-queue-first and fencing-revocation-queued-event).
func TestFencing_RevokeDuringOutage(t *testing.T) {
	cs, ns := testClient(t)
	f := newLogFixture(t)
	sink := newRevocationSink()
	_, a := logTerm(t, cs, ns, f.log, sink, nil)
	uid := newUID()
	requireEpoch(t, a, uid)
	e := testEnrolment(3)

	f.srv.FailWith("", http.StatusServiceUnavailable)
	out, err := a.Revoke(context.Background(), uid, Revocation{HostID: "host-c", EnrolmentID: e})
	require.NoError(t, err)
	assert.Equal(t, RevocationQueued, out)
	assert.Equal(t, 1, sink.count(e), "fail-safe: the effect is applied at once")
	require.Len(t, sink.queued, 1)
	assert.Equal(t, e, sink.queued[0].EnrolmentID)
	fl := floorOf(t, cs, ns, uid)
	require.Len(t, fl.pending, 1)
	st := a.Evaluate(context.Background(), uid)
	assert.True(t, st.Held)
	assert.Equal(t, 1, st.RevocationsUnlogged)
	revoked, err := a.Revoked(context.Background(), uid, e)
	require.NoError(t, err)
	assert.True(t, revoked, "the queue says revoked")
	_, err = a.Revoked(context.Background(), uid, testEnrolment(99))
	require.Error(t, err, "fails closed while the log is unreadable")
	// Queuing the same enrolment again keeps one entry.
	out, err = a.Revoke(context.Background(), uid, Revocation{HostID: "host-c", EnrolmentID: e})
	require.NoError(t, err)
	assert.Equal(t, RevocationQueued, out)
	assert.Len(t, floorOf(t, cs, ns, uid).pending, 1)

	// Back: a new term drains the queue before it reserves.
	f.srv.FailWith("", 0)
	_, b := logTerm(t, cs, ns, f.log, sink, nil)
	requireEpoch(t, b, uid)
	assert.Equal(t, []LogRecordKind{LogRecordGenesis, LogRecordReserve, LogRecordRevokeHost, LogRecordReserve}, kinds(t, f, uid),
		"the queued revocation is the first record appended after the outage")
	assert.Empty(t, floorOf(t, cs, ns, uid).pending)
	st = b.Evaluate(context.Background(), uid)
	assert.Zero(t, st.RevocationsUnlogged)
	revoked, err = b.Revoked(context.Background(), uid, e)
	require.NoError(t, err)
	assert.True(t, revoked)
}

// A revoked enrolment stays revoked: by its record, by a checkpoint after
// the record expired, and by the queue; whatever the Host's spec says now
// (guard fencing-no-repin-revoked).
func TestFencing_RevokeNotUndoneBySpec(t *testing.T) {
	cs, ns := testClient(t)
	f := newLogFixture(t)
	sink := newRevocationSink()
	_, a := logTerm(t, cs, ns, f.log, sink, func(c *Config) { c.CheckpointEvery = 2 })
	uid := newUID()
	requireEpoch(t, a, uid)
	e, other := testEnrolment(4), testEnrolment(5)
	_, err := a.Revoke(context.Background(), uid, Revocation{HostID: "host-d", EnrolmentID: e})
	require.NoError(t, err)
	for _, x := range []string{e, other} {
		revoked, err := a.Revoked(context.Background(), uid, x)
		require.NoError(t, err)
		assert.Equal(t, x == e, revoked)
	}
	// A checkpoint follows; the revocation record expires behind it.
	_, b := logTerm(t, cs, ns, f.log, sink, func(c *Config) { c.CheckpointEvery = 2 })
	requireEpoch(t, b, uid)
	recs, err := f.newLog(t, f.signer).Records(context.Background(), uid)
	require.NoError(t, err)
	require.Equal(t, LogRecordCheckpoint, recs[0].Kind)
	assert.Equal(t, []string{e}, recs[0].Checkpoint.RevokedEnrolments)
	k := f.key(uid, pos(3))
	require.True(t, f.srv.RemoveVersion(k, f.srv.Versions(k)[0].ID))
	revoked, err := b.Revoked(context.Background(), uid, e)
	require.NoError(t, err)
	assert.True(t, revoked, "the checkpoint keeps the revocation")
}

// Revoke refuses a malformed revocation and, without an effect, does
// nothing; a revocation one position ahead is absorbed only with an effect.
func TestFencing_RevokeRefusals(t *testing.T) {
	cs, ns := testClient(t)
	f := newLogFixture(t)
	_, a := logTerm(t, cs, ns, f.log, nil, nil)
	uid := newUID()
	requireEpoch(t, a, uid)
	_, err := a.Revoke(context.Background(), uid, Revocation{HostID: "h", EnrolmentID: testEnrolment(1)})
	require.Error(t, err, "no effect configured")
	sink := newRevocationSink()
	b := logAuthority(t, cs, a.cfg.Lock, f.log, sink, nil)
	for _, r := range []Revocation{{HostID: "", EnrolmentID: testEnrolment(1)}, {HostID: "h", EnrolmentID: "abc"},
		{HostID: "h", EnrolmentID: "AA" + testEnrolment(1)[2:]}} {
		_, err := b.Revoke(context.Background(), uid, r)
		require.Error(t, err)
	}
	// A revocation record ahead of the floor record holds a manager with no
	// effect, and is absorbed by one with an effect.
	recs, err := f.log.Records(context.Background(), uid)
	require.NoError(t, err)
	_, err = f.log.Append(context.Background(), LogRecord{Kind: LogRecordRevokeHost, InstallID: testInstallHex, ProviderUID: uid,
		Position: recs[len(recs)-1].Position.Next(), Generation: 1, TermNonce: testNonce, HostID: "h", EnrolmentID: testEnrolment(9)})
	require.NoError(t, err)
	requireHeld(t, a, uid, HeldLogAhead)
	requireEpoch(t, b, uid)
	assert.Equal(t, 1, sink.count(testEnrolment(9)))

	// The effect fails: the error is returned, nothing is recorded as
	// applied.
	sink.fail = errors.New("pins unavailable")
	_, err = b.Revoke(context.Background(), uid, Revocation{HostID: "h", EnrolmentID: testEnrolment(7)})
	require.Error(t, err)
}

// A host position beyond the head holds the Provider only with a verified
// grant naming it; otherwise only the host is quarantined (guard
// fencing-signed-position-only).
func TestJudgeHostPosition(t *testing.T) {
	head := pos(5)
	ok := func(at LogPosition) func([]byte) (LogPosition, error) {
		return func([]byte) (LogPosition, error) { return at, nil }
	}
	bad := func([]byte) (LogPosition, error) { return LogPosition{}, errors.New("does not verify") }
	assert.Equal(t, HostPositionConsistent, JudgeHostPosition(head, LogPosition{}, nil, nil))
	assert.Equal(t, HostPositionConsistent, JudgeHostPosition(head, pos(5), nil, nil))
	assert.Equal(t, HostPositionConsistent, JudgeHostPosition(head, pos(3), []byte("g"), bad))
	assert.Equal(t, HostPositionQuarantineHost, JudgeHostPosition(head, pos(6), nil, ok(pos(6))), "a bare claim")
	assert.Equal(t, HostPositionQuarantineHost, JudgeHostPosition(head, pos(6), []byte("g"), bad), "a grant that does not verify")
	assert.Equal(t, HostPositionQuarantineHost, JudgeHostPosition(head, pos(7), []byte("g"), ok(pos(6))), "a grant naming another position")
	assert.Equal(t, HostPositionHoldProvider, JudgeHostPosition(head, pos(6), []byte("g"), ok(pos(6))))
	// Another incarnation (generations do not advance yet) or a claim
	// beyond the bound only quarantines the host (guard
	// fencing-position-ahead-bound).
	assert.Equal(t, HostPositionQuarantineHost, JudgeHostPosition(head, LogPosition{Incarnation: 2, Seq: 1}, []byte("g"),
		ok(LogPosition{Incarnation: 2, Seq: 1})))
	far := LogPosition{Incarnation: 1, Seq: head.Seq + MaxProvenPositionAhead + 1}
	assert.Equal(t, HostPositionQuarantineHost, JudgeHostPosition(head, far, []byte("g"), ok(far)))
	huge := LogPosition{Incarnation: 1, Seq: 1 << 63}
	assert.Equal(t, HostPositionQuarantineHost, JudgeHostPosition(head, huge, []byte("g"), ok(huge)))
	edge := LogPosition{Incarnation: 1, Seq: head.Seq + MaxProvenPositionAhead}
	assert.Equal(t, HostPositionHoldProvider, JudgeHostPosition(head, edge, []byte("g"), ok(edge)))
}

// While the outage grace stands in for an unreadable log, an evaluation
// neither drains queued revocations nor writes a due checkpoint (both are
// appends that would fail and hold the Provider); once the log is back, the
// queue is drained first (guard fencing-no-upkeep-in-grace).
func TestAuthority_NoUpkeepInGrace(t *testing.T) {
	cs, ns := testClient(t)
	f := newLogFixture(t)
	sink := newRevocationSink()
	clock := time.Hour
	_, a := logTerm(t, cs, ns, f.log, sink, func(c *Config) { c.LogOutageGrace = 5 * time.Minute; c.CheckpointEvery = 1 })
	a.now = func() (time.Duration, bool) { return clock, true }
	uid := newUID()
	e := requireEpoch(t, a, uid)
	// The checkpoint was written while the log was readable.
	requireEpoch(t, a, uid)

	f.srv.FailWith("", http.StatusServiceUnavailable)
	out, err := a.Revoke(context.Background(), uid, Revocation{HostID: "host-g", EnrolmentID: testEnrolment(8)})
	require.NoError(t, err)
	require.Equal(t, RevocationQueued, out)
	clock += time.Minute
	st := a.Evaluate(context.Background(), uid)
	require.False(t, st.Held, "within the grace: %s: %s", st.Reason, st.Message)
	assert.True(t, st.LogGrace)
	assert.Equal(t, e, st.Epoch.Counter)
	assert.Equal(t, 1, st.RevocationsUnlogged, "still queued")

	f.srv.FailWith("", 0)
	requireEpoch(t, a, uid)
	assert.Empty(t, floorOf(t, cs, ns, uid).pending, "drained once the log is back")
	revoked, err := a.Revoked(context.Background(), uid, testEnrolment(8))
	require.NoError(t, err)
	assert.True(t, revoked)
}

// A log that returns every record, not only those from the newest
// checkpoint on (the stand-in logs), does not make a checkpoint due again
// right after one is written.
func TestAuthority_CheckpointDueFromNewestCheckpoint(t *testing.T) {
	cs, ns := testClient(t)
	log := &DirLog{Dir: t.TempDir()}
	uid := newUID()
	for i := 0; i < 5; i++ {
		_, a := logTerm(t, cs, ns, log, nil, func(c *Config) { c.CheckpointEvery = 2 })
		requireEpoch(t, a, uid)
	}
	recs, err := log.Records(context.Background(), uid)
	require.NoError(t, err)
	var checkpoints int
	for _, r := range recs {
		if r.Kind == LogRecordCheckpoint {
			checkpoints++
		}
	}
	assert.GreaterOrEqual(t, checkpoints, 2)
	assert.Less(t, checkpoints, len(recs)/2+1, "one checkpoint per due interval, not one per evaluation attempt")
}

// A log position a host proved beyond the head holds the Provider while the
// head is below it, and only that Provider (guard
// fencing-host-position-hold; the proof itself is tested with real grants in
// the development build).
func TestAuthority_ProvenHostPositionHolds(t *testing.T) {
	cs, ns := testClient(t)
	log := &DirLog{Dir: t.TempDir()}
	_, a := logTerm(t, cs, ns, log, nil, nil)
	uid, other := newUID(), newUID()
	st := a.Evaluate(context.Background(), uid)
	require.False(t, st.Held, st.Message)
	a.mu.Lock()
	a.hostAhead[uid] = LogPosition{Incarnation: st.LogHead.Incarnation, Seq: st.LogHead.Seq + 3}
	a.mu.Unlock()
	requireHeld(t, a, uid, HeldLogBehindHostPosition)
	requireEpoch(t, a, other)
	a.mu.Lock()
	a.hostAhead[uid] = st.LogHead
	a.mu.Unlock()
	requireEpoch(t, a, uid)
}

// The revocation hooks can be set after construction (the manager builds
// the authority before the Host controller), and an evaluation remembers
// which enrolments the log revokes (RevokedKnown, no read).
func TestAuthority_RevocationHooksAndRevokedKnown(t *testing.T) {
	cs, ns := testClient(t)
	f := newLogFixture(t)
	_, a := logTerm(t, cs, ns, f.log, nil, nil)
	uid := newUID()
	requireEpoch(t, a, uid)
	e := testEnrolment(6)
	_, err := a.Revoke(context.Background(), uid, Revocation{HostID: "ns/h", EnrolmentID: e})
	require.Error(t, err, "no effect yet")
	sink := newRevocationSink()
	a.SetRevocationHooks(sink.effect, sink.onQueued)
	out, err := a.Revoke(context.Background(), uid, Revocation{HostID: "ns/h", EnrolmentID: e})
	require.NoError(t, err)
	assert.Equal(t, RevocationLogged, out)
	assert.False(t, a.RevokedKnown(uid, e), "not read back yet")
	requireEpoch(t, a, uid)
	assert.True(t, a.RevokedKnown(uid, e))
	assert.False(t, a.RevokedKnown(uid, testEnrolment(7)))
}

// The revocation check says "not revoked" only from a log that has caught
// up with the floor record (guard fencing-revoked-head-caught-up), and an
// evaluation that holds because the log is behind does not update what is
// known revoked.
func TestAuthority_RevokedFailsClosedBehindFloor(t *testing.T) {
	cs, ns := testClient(t)
	lf := newLogFixture(t)
	log := lf.log
	sink := newRevocationSink()
	_, a := logTerm(t, cs, ns, log, sink, nil)
	uid := newUID()
	requireEpoch(t, a, uid)
	e := testEnrolment(5)
	_, err := a.Revoke(context.Background(), uid, Revocation{HostID: "ns/h", EnrolmentID: e})
	require.NoError(t, err)
	revoked, err := a.Revoked(context.Background(), uid, testEnrolment(6))
	require.NoError(t, err)
	assert.False(t, revoked)

	// The floor record is ahead of what the log lists (a listing that lags
	// a write, or a log taken back).
	fl := floorOf(t, cs, ns, uid)
	setFloor(t, cs, ns, uid, fl.issued, fl.applied.Next(), fl.writeCounter)
	_, err = a.Revoked(context.Background(), uid, testEnrolment(6))
	require.Error(t, err, "fails closed")
	revoked, err = a.Revoked(context.Background(), uid, e)
	require.NoError(t, err)
	assert.True(t, revoked, "what the log does list still counts")

	_, b := logTerm(t, cs, ns, log, sink, nil)
	requireHeld(t, b, uid, HeldLogBehind)
	assert.False(t, b.RevokedKnown(uid, e), "a held read is not taken as what the log revokes")
}

// Every way a revocation's effect is applied without its record being held
// or queued returns an error (so the caller keeps the enrolment on its
// unlogged list): no term, no floor record, a crash after the fail-safe
// effect and before the queue write.
func TestFencing_UnrecordedRevocationsReturnErrors(t *testing.T) {
	cs, ns := testClient(t)
	f := newLogFixture(t)
	sink := newRevocationSink()
	ctx := context.Background()

	// No term: a manager that never became leader.
	idle := logAuthority(t, cs, ns2Lock(t, cs, ns), f.log, sink, nil)
	_, err := idle.Revoke(ctx, newUID(), Revocation{HostID: "ns/h", EnrolmentID: testEnrolment(1)})
	require.ErrorIs(t, err, ErrRevocationNotRecorded)
	assert.Equal(t, 1, sink.count(testEnrolment(1)), "fail-safe")

	// No floor record: a Provider never evaluated.
	_, a := logTerm(t, cs, ns, f.log, sink, nil)
	_, err = a.Revoke(ctx, newUID(), Revocation{HostID: "ns/h", EnrolmentID: testEnrolment(2)})
	require.ErrorIs(t, err, ErrRevocationNotRecorded)
	assert.Equal(t, 1, sink.count(testEnrolment(2)))

	// A crash between the fail-safe effect and the queue write.
	uid := newUID()
	requireEpoch(t, a, uid)
	f.srv.FailWith("", http.StatusServiceUnavailable)
	a.hook = func(p hookPoint) error {
		if p == hookAfterFailSafeEffect {
			return errHookAbort
		}
		return nil
	}
	_, err = a.Revoke(ctx, uid, Revocation{HostID: "ns/h", EnrolmentID: testEnrolment(3)})
	a.hook = nil
	require.Error(t, err)
	assert.Equal(t, 1, sink.count(testEnrolment(3)))
	assert.Empty(t, floorOf(t, cs, ns, uid).pending, "nothing queued: the caller keeps it")
	f.srv.FailWith("", 0)
	out, err := a.Revoke(ctx, uid, Revocation{HostID: "ns/h", EnrolmentID: testEnrolment(3)})
	require.NoError(t, err)
	assert.Equal(t, RevocationLogged, out, "recorded when asked again")
}

// ns2Lock is a lock in ns that never takes the Lease.
func ns2Lock(t *testing.T, cs kubernetes.Interface, ns string) *LeaseLock {
	t.Helper()
	return newTestLock(t, cs, ns, "idle-"+newUID()[:8])
}

// An unreadable log is an error even for a Provider whose floor record does
// not exist yet (so no "log behind the floor record" check could catch it):
// guard fencing-revoked-fail-closed.
func TestAuthority_RevokedFailsClosedWithoutFloor(t *testing.T) {
	cs, ns := testClient(t)
	f := newLogFixture(t)
	_, a := logTerm(t, cs, ns, f.log, nil, nil)
	uid := newUID()
	revoked, err := a.Revoked(context.Background(), uid, testEnrolment(1))
	require.NoError(t, err, "a readable, empty log: not revoked")
	assert.False(t, revoked)
	f.srv.FailWith("", http.StatusServiceUnavailable)
	_, err = a.Revoked(context.Background(), uid, testEnrolment(1))
	require.ErrorIs(t, err, ErrLogUnavailable)
}

// expireBefore removes every version of uid's records before pos, as an
// expiry (or the store's operator after it) would.
func expireBefore(t *testing.T, f *logFixture, uid string, p LogPosition) {
	t.Helper()
	f.srv.Advance(MinLogRetention + 2*logRetentionSkewMargin)
	for s := uint64(1); s < p.Seq; s++ {
		k := f.key(uid, LogPosition{Incarnation: p.Incarnation, Seq: s})
		for _, v := range f.srv.Versions(k) {
			f.srv.RemoveVersion(k, v.ID)
		}
	}
}

// A forged checkpoint (the current key, an empty revoked set) jams the log,
// and stays jammed once the records before it expire: a checkpoint whose
// content cannot be verified is trusted only as one this authority applied
// (guard fencing-unverified-checkpoint).
func TestAuthority_ForgedCheckpointStaysJammedAfterExpiry(t *testing.T) {
	cs, ns := testClient(t)
	f := newLogFixture(t)
	sink := newRevocationSink()
	_, a := logTerm(t, cs, ns, f.log, sink, nil)
	uid := newUID()
	requireEpoch(t, a, uid)
	e := testEnrolment(1)
	_, err := a.Revoke(context.Background(), uid, Revocation{HostID: "ns/h", EnrolmentID: e})
	require.NoError(t, err)
	recs, err := f.log.Records(context.Background(), uid)
	require.NoError(t, err)
	head := recs[len(recs)-1]
	at := head.Position.Next()
	f.forge(t, f.signer, f.key(uid, at), LogRecord{Kind: LogRecordCheckpoint, InstallID: testInstallHex, ProviderUID: uid,
		Position: at, Generation: 1, Checkpoint: &LogCheckpoint{Head: head.Position, HeadDigest: head.Digest, HighestCounter: 2,
			HighestGeneration: 1}}, digestOf(t, head), 0)
	requireHeld(t, a, uid, HeldLogJammed)

	expireBefore(t, f, uid, at)
	fresh := f.newLog(t, f.signer)
	_, err = fresh.Qualify(context.Background())
	require.NoError(t, err)
	_, b := logTerm(t, cs, ns, fresh, sink, nil)
	requireHeld(t, b, uid, HeldLogJammed)
	_, err = b.Revoked(context.Background(), uid, e)
	require.Error(t, err, "nor does the revocation check take it")
}

// A checkpoint the authority wrote (its digest kept in the floor record) is
// trusted after the records before it expire; so is one at or before the
// applied position of a floor record written before the digest was kept.
func TestAuthority_OwnCheckpointTrustedAfterExpiry(t *testing.T) {
	cs, ns := testClient(t)
	f := newLogFixture(t)
	sink := newRevocationSink()
	tune := func(c *Config) { c.CheckpointEvery = 2 }
	uid := newUID()
	_, a := logTerm(t, cs, ns, f.log, sink, tune)
	requireEpoch(t, a, uid)
	_, err := a.Revoke(context.Background(), uid, Revocation{HostID: "ns/h", EnrolmentID: testEnrolment(2)})
	require.NoError(t, err)
	requireEpoch(t, a, uid) // writes the checkpoint
	recs, err := f.log.Records(context.Background(), uid)
	require.NoError(t, err)
	require.Equal(t, LogRecordCheckpoint, recs[0].Kind)
	fl := floorOf(t, cs, ns, uid)
	assert.Equal(t, recs[0].Digest, fl.checkpointDigest, "the floor record keeps the checkpoint it applied")

	expireBefore(t, f, uid, recs[0].Position)
	fresh := f.newLog(t, f.signer)
	_, err = fresh.Qualify(context.Background())
	require.NoError(t, err)
	_, b := logTerm(t, cs, ns, fresh, sink, tune)
	requireEpoch(t, b, uid)
	revoked, err := b.Revoked(context.Background(), uid, testEnrolment(2))
	require.NoError(t, err)
	assert.True(t, revoked, "kept by the trusted checkpoint")

	// A floor record from before the digest was kept: trusted when at or
	// before its applied position.
	cm, err := cs.CoreV1().ConfigMaps(ns).Get(context.Background(), FloorName(uid), metav1.GetOptions{})
	require.NoError(t, err)
	delete(cm.Data, floorKeyCheckpoint)
	_, err = cs.CoreV1().ConfigMaps(ns).Update(context.Background(), cm, metav1.UpdateOptions{})
	require.NoError(t, err)
	_, c := logTerm(t, cs, ns, f.newLog(t, f.signer), sink, tune)
	requireEpoch(t, c, uid)
}
