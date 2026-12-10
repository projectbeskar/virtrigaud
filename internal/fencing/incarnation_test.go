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
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/projectbeskar/virtrigaud/internal/operation"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// at is a position in incarnation inc.
func at(inc, seq uint64) LogPosition { return LogPosition{Incarnation: inc, Seq: seq} }

// testAdvance is a well-formed advance to generation g.
func testAdvance(g uint64) GenerationAdvance {
	return GenerationAdvance{Generation: g, Cause: CauseAuthorityRestore, CauseRequestUID: "req-restore",
		VerifiedCurrent: true, IssuerCertDigest: hexDigest("issuer-" + strconv.FormatUint(g, 10))}
}

// testRestore is a well-formed restore into generation g.
func testRestore(g uint64, oldHead LogPosition) IncarnationRestore {
	return IncarnationRestore{Action: CauseAuthorityRestore, CounterFloor: g << regionShift, OldHead: oldHead,
		VerifiedCurrent: true, ExcludedHosts: []string{"host-a", "host-b"}, IssuerCertDigest: hexDigest("issuer-g"),
		Request: testConsumed("req-restore")}
}

// genSigner returns f's issuer of generation g (one per generation, so
// that records name one certificate per generation).
func (f *logFixture) genSigner(t *testing.T, g uint64) *testRecordSigner {
	t.Helper()
	if g == 1 {
		return f.signer
	}
	if f.gens == nil {
		f.gens = map[uint64]*testRecordSigner{}
	}
	if s := f.gens[g]; s != nil {
		return s
	}
	s := newTestRecordSigner(t, f.anchor, testInstallID, g)
	f.gens[g] = s
	return s
}

// advance is a well-formed advance to g naming f's issuer of g.
func (f *logFixture) advance(t *testing.T, g uint64) GenerationAdvance {
	t.Helper()
	a := testAdvance(g)
	a.IssuerCertDigest = CertDigest(f.genSigner(t, g).cert)
	return a
}

// restore is a well-formed restore into g naming f's issuer of g.
func (f *logFixture) restore(t *testing.T, g uint64, oldHead LogPosition) IncarnationRestore {
	t.Helper()
	r := testRestore(g, oldHead)
	r.IssuerCertDigest = CertDigest(f.genSigner(t, g).cert)
	return r
}

// certification is the issuer certification of f's issuer of g, made for
// the restore request.
func (f *logFixture) certification(t *testing.T, g uint64) IssuerCertification {
	t.Helper()
	c := testConsumed("req-restore")
	return IssuerCertification{Generation: g, CertificateDigest: CertDigest(f.genSigner(t, g).cert),
		CauseRequestUID: c.RequestUID, CauseSpecDigest: c.SpecDigest}
}

// certOf is an issuer certification of generation g with digest d, made
// for the restore request.
func certOf(g uint64, d string) IssuerCertification {
	c := testConsumed("req-restore")
	return IssuerCertification{Generation: g, CertificateDigest: d, CauseRequestUID: c.RequestUID, CauseSpecDigest: c.SpecDigest}
}

// genLog returns an object log on f's bucket whose signer is generation g's
// issuer.
func (f *logFixture) genLog(t *testing.T, g uint64) *ObjectLog {
	t.Helper()
	l := f.newLog(t, f.genSigner(t, g))
	_, err := l.Qualify(context.Background())
	require.NoError(t, err)
	return l
}

// forgeMsg signs m with a generation issuer at m's generation, without the
// codec's checks, and stores it at m's position.
func (f *logFixture) forgeMsg(t *testing.T, uid string, m *providerv1.EALRecord) {
	t.Helper()
	m.RecordVersion, m.InstallId, m.ProviderUid = operation.AuthorityRecordVersion, testInstallID, uid
	m.WrittenAt = timestamppb.New(f.srv.Now())
	signer := f.genSigner(t, m.GetAuthorityGeneration())
	if r := m.GetAuthorityRestore(); r != nil && r.IssuerCertDigest == nil {
		r.IssuerCertDigest = mustHex(t, CertDigest(signer.cert))
	}
	if a := m.GetGenerationAdvance(); a != nil && a.IssuerCertDigest == nil {
		a.IssuerCertDigest = mustHex(t, CertDigest(signer.cert))
	}
	body, err := proto.MarshalOptions{Deterministic: true}.Marshal(m)
	require.NoError(t, err)
	f.forgeBody(t, signer, f.key(uid, at(m.GetIncarnation(), m.GetSeq())), body)
}

// readAll reads uid's log with a fresh reader.
func (f *logFixture) readAll(t *testing.T, uid string) ([]LogRecord, error) {
	t.Helper()
	return f.newLog(t, f.signer).Records(context.Background(), uid)
}

// openTwoIncarnations writes genesis and a reservation in incarnation 1,
// then a restore record and its checkpoint opening incarnation 3. It
// returns the records written.
func openTwoIncarnations(t *testing.T, f *logFixture, uid string, withCheckpoint bool) []LogRecord {
	t.Helper()
	ctx := context.Background()
	g := f.appendRec(t, uid, LogRecordGenesis, pos(1), 0)
	r := f.appendRec(t, uid, LogRecordReserve, pos(2), 2)
	l3 := f.genLog(t, 3)
	restore := f.restore(t, 3, r.Position)
	rs, err := l3.Append(ctx, LogRecord{Kind: LogRecordCeremony, InstallID: testInstallHex, ProviderUID: uid,
		Position: at(3, 1), Generation: 3, TermNonce: testNonce, Restore: &restore})
	require.NoError(t, err)
	out := []LogRecord{g, r, rs}
	if withCheckpoint {
		cp := checkpointOf(out)
		c, err := l3.Append(ctx, LogRecord{Kind: LogRecordCheckpoint, InstallID: testInstallHex, ProviderUID: uid,
			Position: at(3, 2), Generation: 3, TermNonce: testNonce, Checkpoint: &cp})
		require.NoError(t, err)
		out = append(out, c)
	}
	return out
}

// A new incarnation's restore record chains to the previous incarnation's
// head and is read across the boundary; once its checkpoint is written,
// reads start there and the checkpoint is verified against the previous
// incarnation's records (not taken as unverified). The head is in the
// newest incarnation.
func TestObjectLog_IncarnationAcrossBoundary(t *testing.T) {
	f := newLogFixture(t)
	uid := newUID()
	written := openTwoIncarnations(t, f, uid, false)
	recs, err := f.readAll(t, uid)
	require.NoError(t, err)
	require.Len(t, recs, 3, "read back to the genesis across the boundary")
	rs := recs[2]
	require.Equal(t, LogRecordCeremony, rs.Kind)
	require.NotNil(t, rs.Restore)
	assert.Equal(t, written[1].Position, rs.Restore.OldHead)
	assert.Equal(t, uint64(3)<<regionShift, rs.Restore.CounterFloor)
	assert.Equal(t, "req-restore", rs.Restore.Request.RequestUID)
	assert.Equal(t, []string{"host-a", "host-b"}, rs.Restore.ExcludedHosts)

	l3 := f.genLog(t, 3)
	cp := checkpointOf(recs)
	assert.Equal(t, uint64(3)<<regionShift, cp.HighestCounter, "the counter floor counts as the highest counter")
	_, err = l3.Append(context.Background(), LogRecord{Kind: LogRecordCheckpoint, InstallID: testInstallHex, ProviderUID: uid,
		Position: at(3, 2), Generation: 3, TermNonce: testNonce, Checkpoint: &cp})
	require.NoError(t, err)
	recs, err = f.readAll(t, uid)
	require.NoError(t, err)
	require.Len(t, recs, 1)
	assert.Equal(t, at(3, 2), recs[0].Position)
	assert.False(t, recs[0].Unverified, "verified against the previous incarnation's records")
	incs := LogIncarnations(recs)
	require.Len(t, incs, 1)
	assert.Equal(t, at(3, 2), incs[0].Head)

	// The next record follows in incarnation 3.
	_, err = l3.Append(context.Background(), LogRecord{Kind: LogRecordReserve, InstallID: testInstallHex, ProviderUID: uid,
		Position: at(3, 3), Generation: 3, Counter: 3<<regionShift + 1, TermNonce: testNonce})
	require.NoError(t, err)
	recs, err = f.readAll(t, uid)
	require.NoError(t, err)
	assert.Equal(t, at(3, 3), recs[len(recs)-1].Position)
}

// LogIncarnations groups a read by incarnation.
func TestLogIncarnations(t *testing.T) {
	recs := []LogRecord{
		{Kind: LogRecordCheckpoint, Position: at(1, 5)}, {Kind: LogRecordReserve, Position: at(1, 6)},
		{Kind: LogRecordCeremony, Position: at(3, 1)},
	}
	assert.Equal(t, []LogIncarnation{
		{Incarnation: 1, First: at(1, 5), Head: at(1, 6), Checkpoint: at(1, 5)},
		{Incarnation: 3, First: at(3, 1), Head: at(3, 1)},
	}, LogIncarnations(recs))
}

// Incarnation anomalies and chain breaks across incarnations jam the log.
func TestObjectLog_IncarnationAnomalies(t *testing.T) {
	type forged func(t *testing.T, f *logFixture, uid string, head LogRecord)
	reserveAt := func(inc, seq, gen uint64, prev []byte) *providerv1.EALRecord {
		return &providerv1.EALRecord{Incarnation: inc, Seq: seq, PrevDigest: prev, AuthorityGeneration: gen,
			Kind: providerv1.EALRecordKind_EAL_RECORD_KIND_RESERVE, Counter: gen<<regionShift + 7}
	}
	restoreAt := func(t *testing.T, inc, seq, gen uint64, prev []byte, oldHead LogPosition, floor uint64) *providerv1.EALRecord {
		c := testConsumed("req-restore")
		m := &providerv1.EALRecord{Incarnation: inc, Seq: seq, PrevDigest: prev, AuthorityGeneration: gen,
			Kind: providerv1.EALRecordKind_EAL_RECORD_KIND_CEREMONY}
		require.NoError(t, setConsumed(m, c))
		m.Payload = &providerv1.EALRecord_AuthorityRestore{AuthorityRestore: &providerv1.AuthorityRestore{
			Action: CauseAuthorityRestore, CounterFloor: floor,
			OldHead: &providerv1.EALPosition{Generation: oldHead.Incarnation, Seq: oldHead.Seq},
		}}
		return m
	}
	advanceAt := func(t *testing.T, seq, gen, payloadGen uint64, prev []byte) *providerv1.EALRecord {
		return &providerv1.EALRecord{Incarnation: 1, Seq: seq, PrevDigest: prev, AuthorityGeneration: gen,
			Kind: providerv1.EALRecordKind_EAL_RECORD_KIND_GENERATION_ADVANCE,
			Payload: &providerv1.EALRecord_GenerationAdvance{GenerationAdvance: &providerv1.GenerationAdvance{
				Generation: payloadGen, Cause: CauseWKeyRotate, CauseRequestUid: "req-w",
			}}}
	}
	cases := map[string]struct {
		forge forged
		want  string
	}{
		// guard fencing-log-incarnation-opener
		"a reservation opens an incarnation": {func(t *testing.T, f *logFixture, uid string, head LogRecord) {
			f.forgeMsg(t, uid, reserveAt(3, 1, 3, digestOf(t, head)))
		}, "neither a genesis nor a restore"},
		// guard fencing-restore-counter-region
		"a restore below the counter region": {func(t *testing.T, f *logFixture, uid string, head LogRecord) {
			f.forgeMsg(t, uid, restoreAt(t, 3, 1, 3, digestOf(t, head), head.Position, 9))
		}, "counter region"},
		// guard fencing-log-genesis-first
		"a genesis in a later incarnation": {func(t *testing.T, f *logFixture, uid string, _ LogRecord) {
			f.forgeMsg(t, uid, &providerv1.EALRecord{Incarnation: 3, Seq: 1, AuthorityGeneration: 3,
				Kind: providerv1.EALRecordKind_EAL_RECORD_KIND_GENESIS})
		}, "a genesis after older records"},
		// guard fencing-log-chain
		"a restore chained to another record": {func(t *testing.T, f *logFixture, uid string, head LogRecord) {
			recs, err := f.readAll(t, uid)
			require.NoError(t, err)
			f.forgeMsg(t, uid, restoreAt(t, 3, 1, 3, digestOf(t, recs[0]), head.Position, 3<<regionShift))
		}, "does not chain"},
		// guard fencing-log-gap
		"an incarnation without its first record": {func(t *testing.T, f *logFixture, uid string, head LogRecord) {
			adv := f.advance(t, 3)
			a, err := f.genLog(t, 3).Append(context.Background(), LogRecord{Kind: LogRecordGenerationAdvance,
				InstallID: testInstallHex, ProviderUID: uid, Position: head.Position.Next(), Generation: 3, TermNonce: testNonce,
				Advance: &adv})
			require.NoError(t, err)
			f.forgeMsg(t, uid, reserveAt(3, 2, 3, digestOf(t, a)))
		}, "gap"},
		// guard fencing-record-advance-signed-by-new
		"an advance signed by an older issuer": {func(t *testing.T, f *logFixture, uid string, head LogRecord) {
			f.forgeMsg(t, uid, advanceAt(t, head.Position.Seq+1, 2, 3, digestOf(t, head)))
		}, "not signed by the new generation's issuer"},
		// guard fencing-log-generation-only-advances
		"a generation change without an advance": {func(t *testing.T, f *logFixture, uid string, head LogRecord) {
			f.forgeMsg(t, uid, reserveAt(1, head.Position.Seq+1, 2, digestOf(t, head)))
		}, "without a generation advance"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f := newLogFixture(t)
			uid := newUID()
			f.appendRec(t, uid, LogRecordGenesis, pos(1), 0)
			head := f.appendRec(t, uid, LogRecordReserve, pos(2), 2)
			tc.forge(t, f, uid, head)
			_, err := f.readAll(t, uid)
			_ = requireJam(t, err, tc.want)
		})
	}

	// guard fencing-log-generation-only-advances: an advance must raise the
	// generation.
	t.Run("an advance that does not raise the generation", func(t *testing.T) {
		f := newLogFixture(t)
		uid := newUID()
		f.appendRec(t, uid, LogRecordGenesis, pos(1), 0)
		head := f.appendRec(t, uid, LogRecordReserve, pos(2), 2)
		adv := f.advance(t, 2)
		a, err := f.genLog(t, 2).Append(context.Background(), LogRecord{Kind: LogRecordGenerationAdvance, InstallID: testInstallHex,
			ProviderUID: uid, Position: pos(3), Generation: 2, TermNonce: testNonce, Advance: &adv})
		require.NoError(t, err)
		_ = head
		f.forgeMsg(t, uid, advanceAt(t, 4, 2, 2, digestOf(t, a)))
		_, err = f.readAll(t, uid)
		_ = requireJam(t, err, "does not raise the generation")
	})

	// guard fencing-log-incarnation-above: a new incarnation must lie above
	// the generation an advance reached.
	t.Run("an incarnation at the generation already reached", func(t *testing.T) {
		f := newLogFixture(t)
		uid := newUID()
		f.appendRec(t, uid, LogRecordGenesis, pos(1), 0)
		f.appendRec(t, uid, LogRecordReserve, pos(2), 2)
		adv := f.advance(t, 3)
		a, err := f.genLog(t, 3).Append(context.Background(), LogRecord{Kind: LogRecordGenerationAdvance, InstallID: testInstallHex,
			ProviderUID: uid, Position: pos(3), Generation: 3, TermNonce: testNonce, Advance: &adv})
		require.NoError(t, err)
		f.forgeMsg(t, uid, restoreAt(t, 3, 1, 3, digestOf(t, a), a.Position, 3<<regionShift))
		_, err = f.readAll(t, uid)
		_ = requireJam(t, err, "not above every generation")
	})

	// A record written into the old incarnation after the new one opened
	// breaks the chain at the new incarnation's first record.
	t.Run("a record after the old head", func(t *testing.T) {
		f := newLogFixture(t)
		uid := newUID()
		openTwoIncarnations(t, f, uid, false)
		f.appendRec(t, uid, LogRecordReserve, pos(3), 3)
		_, err := f.readAll(t, uid)
		_ = requireJam(t, err, "older incarnation after the head")
	})
}

// A generation advance round-trips; inside the incarnation the next records
// carry the new generation, and an older generation after it jams the log.
func TestObjectLog_GenerationAdvance(t *testing.T) {
	ctx := context.Background()
	f := newLogFixture(t)
	uid := newUID()
	f.appendRec(t, uid, LogRecordGenesis, pos(1), 0)
	f.appendRec(t, uid, LogRecordReserve, pos(2), 2)
	l2 := f.genLog(t, 2)
	adv := f.advance(t, 2)
	_, err := l2.Append(ctx, LogRecord{Kind: LogRecordGenerationAdvance, InstallID: testInstallHex, ProviderUID: uid,
		Position: pos(3), Generation: 1, TermNonce: testNonce, Advance: &adv})
	require.Error(t, err, "an advance is written at its own generation")
	a, err := l2.Append(ctx, LogRecord{Kind: LogRecordGenerationAdvance, InstallID: testInstallHex, ProviderUID: uid,
		Position: pos(3), Generation: 2, TermNonce: testNonce, Advance: &adv})
	require.NoError(t, err)
	_, err = l2.Append(ctx, LogRecord{Kind: LogRecordReserve, InstallID: testInstallHex, ProviderUID: uid,
		Position: pos(4), Generation: 2, Counter: 3, TermNonce: testNonce})
	require.NoError(t, err)
	recs, err := f.readAll(t, uid)
	require.NoError(t, err)
	require.Len(t, recs, 4)
	require.NotNil(t, recs[2].Advance)
	assert.Equal(t, adv, *recs[2].Advance)
	assert.Equal(t, a.Digest, recs[2].Digest)
	assert.Equal(t, uint64(2), checkpointOf(recs).HighestGeneration)

	// A record of the old generation after it.
	f.forgeMsg(t, uid, &providerv1.EALRecord{Incarnation: 1, Seq: 5, PrevDigest: digestOf(t, recs[3]), AuthorityGeneration: 1,
		Kind: providerv1.EALRecordKind_EAL_RECORD_KIND_RESERVE, Counter: 4})
	_, err = f.readAll(t, uid)
	_ = requireJam(t, err, "older generation")
}

// Strict parsing: payloads only on their kind, and the restore and advance
// fields checked.
func TestGenerationRecordShapes(t *testing.T) {
	require.NoError(t, checkAdvance(testAdvance(2)))
	bad := testAdvance(2)
	bad.Cause = "fence"
	assert.ErrorIs(t, checkAdvance(bad), errRecordInvalid)
	bad = testAdvance(2)
	bad.IssuerCertDigest = "00"
	assert.ErrorIs(t, checkAdvance(bad), errRecordInvalid)
	assert.ErrorIs(t, checkAdvance(testAdvance(maxGeneration)), errRecordInvalid)
	bad = testAdvance(2)
	bad.CauseRequestUID = ""
	assert.ErrorIs(t, checkAdvance(bad), errRecordInvalid)

	require.NoError(t, checkCertification(certOf(4, hexDigest("c"))))
	assert.ErrorIs(t, checkCertification(certOf(0, hexDigest("c"))), errRecordInvalid)
	noReq := certOf(4, hexDigest("c"))
	noReq.CauseRequestUID = ""
	assert.ErrorIs(t, checkCertification(noReq), errRecordInvalid)
	noSpec := certOf(4, hexDigest("c"))
	noSpec.CauseSpecDigest = "00"
	assert.ErrorIs(t, checkCertification(noSpec), errRecordInvalid)

	r := testRestore(3, at(1, 7))
	require.NoError(t, checkRestore(r, at(3, 1)))
	for name, mut := range map[string]func(*IncarnationRestore){
		"unknown action":        func(r *IncarnationRestore) { r.Action = "fence" },
		"old head not older":    func(r *IncarnationRestore) { r.OldHead = at(3, 1) },
		"no old head":           func(r *IncarnationRestore) { r.OldHead = LogPosition{} },
		"hosts out of order":    func(r *IncarnationRestore) { r.ExcludedHosts = []string{"b", "a"} },
		"host twice":            func(r *IncarnationRestore) { r.ExcludedHosts = []string{"a", "a"} },
		"no requester first":    func(r *IncarnationRestore) { r.Request.Approvals = r.Request.Approvals[1:] },
		"bad issuer digest":     func(r *IncarnationRestore) { r.IssuerCertDigest = "" },
		"counter below region":  func(r *IncarnationRestore) { r.CounterFloor = 3<<regionShift - 1 },
		"counter floor missing": func(r *IncarnationRestore) { r.CounterFloor = 0 },
	} {
		c := testRestore(3, at(1, 7))
		c.Request = testConsumed("req-restore")
		mut(&c)
		assert.ErrorIs(t, checkRestore(c, at(3, 1)), errRecordInvalid, name)
	}

	// Payloads on another kind, or request fields on an advance.
	head := []byte(hexDigest("h"))[:32]
	for name, m := range map[string]*providerv1.EALRecord{
		"advance payload on a reservation": {Kind: providerv1.EALRecordKind_EAL_RECORD_KIND_RESERVE, Counter: 3,
			Payload: &providerv1.EALRecord_GenerationAdvance{GenerationAdvance: &providerv1.GenerationAdvance{Generation: 1}}},
		"issuer payload on a policy record": {Kind: providerv1.EALRecordKind_EAL_RECORD_KIND_RECOVERY_POLICY,
			Payload: &providerv1.EALRecord_IssuerCertified{IssuerCertified: &providerv1.IssuerCertified{Generation: 1}}},
		"restore payload on a checkpoint": {Kind: providerv1.EALRecordKind_EAL_RECORD_KIND_CHECKPOINT,
			Payload: &providerv1.EALRecord_AuthorityRestore{AuthorityRestore: &providerv1.AuthorityRestore{}}},
		"advance without payload":           {Kind: providerv1.EALRecordKind_EAL_RECORD_KIND_GENERATION_ADVANCE},
		"ceremony without payload":          {Kind: providerv1.EALRecordKind_EAL_RECORD_KIND_CEREMONY, Seq: 1},
		"request fields on a certification": {Kind: providerv1.EALRecordKind_EAL_RECORD_KIND_ISSUER_CERTIFIED, RequestUid: "r"},
	} {
		m.Incarnation, m.AuthorityGeneration, m.PrevDigest, m.ProviderUid = 1, 1, head, "p"
		if m.Seq == 0 {
			m.Seq = 2
		}
		_, err := logRecordOf(m, testInstallHex)
		assert.ErrorIs(t, err, errRecordInvalid, name)
	}
}

// setGenerations sets the Lease's and uid's floor record's generation to g
// (the effect of a generation advance, as an administrator would write it).
func setGenerations(t *testing.T, cs kubernetes.Interface, ns, uid string, g uint64) {
	t.Helper()
	ctx := context.Background()
	l := getLease(t, cs, ns)
	l.Annotations[GenerationAnnotation] = strconv.FormatUint(g, 10)
	_, err := cs.CoordinationV1().Leases(ns).Update(ctx, l, metav1.UpdateOptions{})
	require.NoError(t, err)
	cm, err := cs.CoreV1().ConfigMaps(ns).Get(ctx, FloorName(uid), metav1.GetOptions{})
	require.NoError(t, err)
	cm.Data[floorKeyGeneration] = strconv.FormatUint(g, 10)
	_, err = cs.CoreV1().ConfigMaps(ns).Update(ctx, cm, metav1.UpdateOptions{})
	require.NoError(t, err)
}

// genTerm starts a new term of an authority at generation g on log.
func genTerm(t *testing.T, cs kubernetes.Interface, ns string, g uint64, log AuthorityLog, tune func(*Config)) *Authority {
	t.Helper()
	l, err := NewLeaseLock(LeaseLockConfig{Client: cs.CoordinationV1(), Namespace: ns, Identity: "manager-g" + newUID()[:6],
		Generation: g, LeaseDuration: testLeaseDuration})
	require.NoError(t, err)
	becomeLeader(t, l)
	return logAuthority(t, cs, l, log, nil, tune)
}

// A generation advance is appended log first at the head without moving
// the floor record; it is not absorbed (by an evaluation or a history
// append) until the Lease and the floor record reflect the new generation
// (guard fencing-absorb-advance-reflected), and then it is. Appending it
// again returns it; another advance to a generation the log reached is
// refused (guard fencing-advance-above-log).
func TestAuthority_GenerationAdvance(t *testing.T) {
	ctx := context.Background()
	cs, ns := testClient(t)
	f := newLogFixture(t)
	_, a := logTerm(t, cs, ns, f.log, nil, nil)
	uid := newUID()
	requireEpoch(t, a, uid)
	uncertified := newUID()
	requireEpoch(t, a, uncertified)
	_, err := a.AppendIssuerCertified(ctx, uid, f.certification(t, 2))
	require.NoError(t, err)
	applied := floorOf(t, cs, ns, uid).applied

	_, err = a.AppendGenerationAdvance(ctx, uid, f.advance(t, 2))
	require.ErrorIs(t, err, ErrLogGenerationConflict, "an authority at generation 1 cannot sign an advance to 2")

	b := genTerm(t, cs, ns, 2, f.genLog(t, 2), nil)
	_, err = b.AppendGenerationAdvance(ctx, uncertified, f.advance(t, 2))
	require.ErrorIs(t, err, ErrLogGenerationConflict, "the log certifies no issuer of generation 2 (guard fencing-advance-issuer-certified)")
	rec, err := b.AppendGenerationAdvance(ctx, uid, f.advance(t, 2))
	require.NoError(t, err)
	assert.Equal(t, applied.Next(), rec.Position)
	assert.Equal(t, applied, floorOf(t, cs, ns, uid).applied, "the floor record waits for the effect")
	again, err := b.AppendGenerationAdvance(ctx, uid, f.advance(t, 2))
	require.NoError(t, err)
	assert.Equal(t, rec.Position, again.Position, "the same advance is not written twice")
	other := f.advance(t, 2)
	other.Cause = CauseWKeyRotate
	_, err = b.AppendGenerationAdvance(ctx, uid, other)
	require.ErrorIs(t, err, ErrLogGenerationConflict)

	// Not reflected yet: an effect-free history append refuses to absorb
	// it, and the evaluation holds on the generation mismatch.
	_, err = b.AppendIssuerCertified(ctx, uid, certOf(4, hexDigest("c4")))
	require.ErrorIs(t, err, ErrRecoveryHistoryUnavailable)
	requireHeld(t, b, uid, HeldStateMismatch)

	// The effect applied: the evaluation absorbs it and acquires at
	// generation 2.
	setGenerations(t, cs, ns, uid, 2)
	requireEpoch(t, b, uid)
	assert.False(t, floorOf(t, cs, ns, uid).applied.Less(rec.Position), "absorbed")
	recs, err := f.readAll(t, uid)
	require.NoError(t, err)
	assert.Equal(t, uint64(2), recs[len(recs)-1].Generation)

	// A further advance to 2 is refused (the log reached it).
	_, err = b.AppendGenerationAdvance(ctx, uid, other)
	require.ErrorIs(t, err, ErrLogGenerationConflict)
}

// A generation advance one record ahead that the Lease and floor record
// already reflect is absorbed by a history append too.
func TestAuthority_GenerationAdvanceAbsorbedByHistoryAppend(t *testing.T) {
	ctx := context.Background()
	cs, ns := testClient(t)
	f := newLogFixture(t)
	_, a := logTerm(t, cs, ns, f.log, nil, nil)
	uid := newUID()
	requireEpoch(t, a, uid)
	_, err := a.AppendIssuerCertified(ctx, uid, f.certification(t, 2))
	require.NoError(t, err)
	b := genTerm(t, cs, ns, 2, f.genLog(t, 2), nil)
	rec, err := b.AppendGenerationAdvance(ctx, uid, f.advance(t, 2))
	require.NoError(t, err)
	setGenerations(t, cs, ns, uid, 2)
	c, err := b.AppendIssuerCertified(ctx, uid, certOf(4, hexDigest("c4")))
	require.NoError(t, err)
	assert.Equal(t, rec.Position.Next(), c.Position)
	assert.Equal(t, c.Position, floorOf(t, cs, ns, uid).applied)
}

// Issuer certifications are recorded once per generation (guard
// fencing-issuer-certified-once), absorbed after a crash like a consumed
// request, and carried forward by checkpoints.
func TestAuthority_IssuerCertified(t *testing.T) {
	ctx := context.Background()
	cs, ns := testClient(t)
	f := newLogFixture(t)
	tune := func(c *Config) { c.CheckpointEvery = 3 }
	_, a := logTerm(t, cs, ns, f.log, nil, tune)
	uid := newUID()
	requireEpoch(t, a, uid)
	c2 := certOf(2, hexDigest("c2"))
	rec, err := a.AppendIssuerCertified(ctx, uid, c2)
	require.NoError(t, err)
	assert.Equal(t, rec.Position, floorOf(t, cs, ns, uid).applied)
	none, err := a.AppendIssuerCertified(ctx, uid, c2)
	require.NoError(t, err)
	assert.Zero(t, none.Position, "not written twice")
	_, err = a.AppendIssuerCertified(ctx, uid, certOf(2, hexDigest("other")))
	require.ErrorIs(t, err, ErrLogGenerationConflict)

	// Appended without the floor record: absorbed.
	recs, err := f.log.Records(ctx, uid)
	require.NoError(t, err)
	c3 := certOf(3, hexDigest("c3"))
	_, err = f.log.Append(ctx, LogRecord{Kind: LogRecordIssuerCertified, InstallID: testInstallHex, ProviderUID: uid,
		Position: recs[len(recs)-1].Position.Next(), Generation: 1, TermNonce: testNonce, Certified: &c3})
	require.NoError(t, err)
	requireEpoch(t, a, uid)

	for i := 0; i < 3; i++ {
		_, n := logTerm(t, cs, ns, f.log, nil, tune)
		requireEpoch(t, n, uid)
	}
	recs, err = f.readAll(t, uid)
	require.NoError(t, err)
	require.Equal(t, LogRecordCheckpoint, recs[0].Kind)
	h, err := a.RecoveryHistory(ctx, uid)
	require.NoError(t, err)
	assert.Equal(t, map[uint64]string{2: c2.CertificateDigest, 3: c3.CertificateDigest}, h.Certified, "kept by the checkpoint")
}

// OpenIncarnation writes the restore record chained to the head and the
// checkpoint that carries the log forward; a repeated call, or one after a
// crash between the two records, finishes without writing twice. It
// refuses a generation the log already names (guard
// fencing-open-incarnation-above), a counter floor not above the floor
// record (guard fencing-restore-counter-above) and one below the region.
func TestAuthority_OpenIncarnation(t *testing.T) {
	ctx := context.Background()
	cs, ns := testClient(t)
	f := newLogFixture(t)
	_, a := logTerm(t, cs, ns, f.log, nil, nil)
	uid, uid2, uid3, uid4 := newUID(), newUID(), newUID(), newUID()
	uncertified, unconsumed := newUID(), newUID()
	for _, u := range []string{uid, uid2, uid3, uid4, uncertified, unconsumed} {
		requireEpoch(t, a, u)
		if u != uncertified {
			_, err := a.AppendIssuerCertified(ctx, u, f.certification(t, 3))
			require.NoError(t, err)
		}
		if u != unconsumed {
			_, err := a.ConsumeRequest(ctx, u, testConsumed("req-restore"))
			require.NoError(t, err)
		}
	}
	head := floorOf(t, cs, ns, uid).applied

	b := genTerm(t, cs, ns, 3, f.genLog(t, 3), nil)
	low := f.restore(t, 3, LogPosition{})
	low.CounterFloor = 3<<regionShift - 1
	_, err := b.OpenIncarnation(ctx, uid, low)
	require.ErrorIs(t, err, errRecordInvalid)
	high := f.restore(t, 3, LogPosition{})
	high.CounterFloor = 4<<regionShift - 1
	_, err = b.OpenIncarnation(ctx, uid, high)
	require.ErrorIs(t, err, errRecordInvalid, "a counter floor at the end of the region")
	moved := f.restore(t, 3, at(1, 1))
	_, err = b.OpenIncarnation(ctx, uid, moved)
	require.ErrorIs(t, err, ErrLogGenerationConflict, "the expected old head is not the head")
	_, err = b.OpenIncarnation(ctx, uncertified, f.restore(t, 3, LogPosition{}))
	require.ErrorIs(t, err, ErrLogGenerationConflict, "no certification (guard fencing-restore-issuer-certified)")
	_, err = b.OpenIncarnation(ctx, unconsumed, f.restore(t, 3, LogPosition{}))
	require.ErrorIs(t, err, ErrLogGenerationConflict, "not consumed (guard fencing-restore-request-consumed)")
	otherSpec := f.restore(t, 3, LogPosition{})
	otherSpec.Request.SpecDigest = hexDigest("another spec")
	otherSpec.Request.Approvals[0].ApprovalDigest = otherSpec.Request.SpecDigest
	_, err = b.OpenIncarnation(ctx, uid, otherSpec)
	require.ErrorIs(t, err, ErrLogGenerationConflict, "consumed with another spec digest")

	setFloor(t, cs, ns, uid, 3<<regionShift, head, floorOf(t, cs, ns, uid).writeCounter+1)
	_, err = b.OpenIncarnation(ctx, uid, f.restore(t, 3, LogPosition{}))
	require.ErrorIs(t, err, ErrLogGenerationConflict, "the counter floor must exceed the floor record's")
	setFloor(t, cs, ns, uid, 2, head, floorOf(t, cs, ns, uid).writeCounter+1)

	out, err := b.OpenIncarnation(ctx, uid, f.restore(t, 3, head))
	require.NoError(t, err)
	assert.Equal(t, at(3, 1), out.Restore.Position)
	assert.Equal(t, head, out.Restore.Restore.OldHead)
	assert.Equal(t, at(3, 2), out.Checkpoint.Position)
	cp := out.Checkpoint.Checkpoint
	require.NotNil(t, cp)
	assert.Equal(t, uint64(3)<<regionShift, cp.HighestCounter)
	assert.Equal(t, uint64(3), cp.HighestGeneration)
	assert.Equal(t, []string{"req-restore"}, cp.ConsumedRequests, "consumed requests carried forward")
	require.Len(t, cp.CertifiedIssuers, 1, "certified issuers carried forward")

	again, err := b.OpenIncarnation(ctx, uid, f.restore(t, 3, head))
	require.NoError(t, err)
	assert.Equal(t, out.Checkpoint.Position, again.Checkpoint.Position)
	recs, err := f.readAll(t, uid)
	require.NoError(t, err)
	require.Len(t, recs, 1)
	assert.False(t, recs[0].Unverified)

	// A crash after the restore record: the next call writes the
	// checkpoint only.
	h2 := floorOf(t, cs, ns, uid2).applied
	r := f.restore(t, 3, h2)
	_, err = f.genLog(t, 3).Append(ctx, LogRecord{Kind: LogRecordCeremony, InstallID: testInstallHex, ProviderUID: uid2,
		Position: at(3, 1), Generation: 3, TermNonce: testNonce, Restore: &r})
	require.NoError(t, err)
	out2, err := b.OpenIncarnation(ctx, uid2, f.restore(t, 3, h2))
	require.NoError(t, err)
	assert.Equal(t, at(3, 2), out2.Checkpoint.Position)
	other := f.restore(t, 3, h2)
	other.Request = testConsumed("req-other")
	h3 := floorOf(t, cs, ns, uid3).applied
	r3 := f.restore(t, 3, h3)
	_, err = f.genLog(t, 3).Append(ctx, LogRecord{Kind: LogRecordCeremony, InstallID: testInstallHex, ProviderUID: uid3,
		Position: at(3, 1), Generation: 3, TermNonce: testNonce, Restore: &r3})
	require.NoError(t, err)
	_, err = b.OpenIncarnation(ctx, uid3, other)
	require.ErrorIs(t, err, ErrLogGenerationConflict, "another request opened it")

	// A log that already names generation 3 (an advance) is not reopened
	// at 3.
	_, err = b.AppendGenerationAdvance(ctx, uid4, f.advance(t, 3))
	require.NoError(t, err)
	_, err = b.OpenIncarnation(ctx, uid4, f.restore(t, 3, LogPosition{}))
	require.ErrorIs(t, err, ErrLogGenerationConflict)
	recs, err = f.readAll(t, uid4)
	require.NoError(t, err, "refused before anything was written (guard fencing-open-incarnation-above)")
	assert.Equal(t, uint64(1), recs[len(recs)-1].Position.Incarnation)
}

// strayLog appends, right after a restore record, a record into the old
// incarnation after the old head (a concurrent writer that did not see the
// new incarnation).
type strayLog struct {
	AuthorityLog
	t *testing.T
	f *logFixture
}

// Append appends rec and then the stray record.
func (s strayLog) Append(ctx context.Context, rec LogRecord) (LogRecord, error) {
	out, err := s.AuthorityLog.Append(ctx, rec)
	if err == nil && rec.Kind == LogRecordCeremony {
		s.f.appendRec(s.t, rec.ProviderUID, LogRecordReserve, rec.Restore.OldHead.Next(), 9)
	}
	return out, err
}

// After the restore record, OpenIncarnation reads the log again: a record
// written into the old incarnation after the old head meanwhile fails it
// before the checkpoint (guard fencing-open-incarnation-recheck), and the
// log is jammed.
func TestAuthority_OpenIncarnationRechecksOldHead(t *testing.T) {
	ctx := context.Background()
	cs, ns := testClient(t)
	f := newLogFixture(t)
	_, a := logTerm(t, cs, ns, f.log, nil, nil)
	uid := newUID()
	requireEpoch(t, a, uid)
	_, err := a.AppendIssuerCertified(ctx, uid, f.certification(t, 3))
	require.NoError(t, err)
	_, err = a.ConsumeRequest(ctx, uid, testConsumed("req-restore"))
	require.NoError(t, err)
	b := genTerm(t, cs, ns, 3, strayLog{AuthorityLog: f.genLog(t, 3), t: t, f: f}, nil)
	out, err := b.OpenIncarnation(ctx, uid, f.restore(t, 3, LogPosition{}))
	require.ErrorIs(t, err, ErrLogGenerationConflict)
	assert.Zero(t, out.Checkpoint.Position, "no checkpoint after an anomaly")
	_, err = f.readAll(t, uid)
	require.ErrorIs(t, err, ErrLogJammed)
}

// A record written into an old incarnation after a newer incarnation's
// checkpoint is verified is found on every read (the newest boundary is
// listed each time), and a revocation there stays effective (guard
// fencing-log-old-incarnation-tail).
func TestObjectLog_OldIncarnationTail(t *testing.T) {
	ctx := context.Background()
	f := newLogFixture(t)
	uid := newUID()
	openTwoIncarnations(t, f, uid, true)
	reader := f.newLog(t, f.signer)
	_, err := reader.Records(ctx, uid)
	require.NoError(t, err, "verified once, the checkpoint verdict is kept")
	rev := f.appendRec(t, uid, LogRecordRevokeHost, pos(3), 0)
	_, err = reader.Records(ctx, uid)
	j := requireJam(t, err, "older incarnation after the head")
	assert.Equal(t, []string{rev.EnrolmentID}, j.RevokedEnrolments)
	_, err = f.readAll(t, uid)
	_ = requireJam(t, err, "older incarnation after the head")
}

// The authority treats a revocation found after an old head as effective
// although the log is jammed.
func TestAuthority_RevocationAfterOldHeadEffective(t *testing.T) {
	ctx := context.Background()
	cs, ns := testClient(t)
	f := newLogFixture(t)
	_, a := logTerm(t, cs, ns, f.log, nil, nil)
	uid := newUID()
	requireEpoch(t, a, uid)
	_, err := a.AppendIssuerCertified(ctx, uid, f.certification(t, 3))
	require.NoError(t, err)
	_, err = a.ConsumeRequest(ctx, uid, testConsumed("req-restore"))
	require.NoError(t, err)
	head := floorOf(t, cs, ns, uid).applied
	b := genTerm(t, cs, ns, 3, f.genLog(t, 3), nil)
	_, err = b.OpenIncarnation(ctx, uid, f.restore(t, 3, head))
	require.NoError(t, err)
	rev := f.appendRec(t, uid, LogRecordRevokeHost, head.Next(), 0)
	revoked, err := b.Revoked(ctx, uid, rev.EnrolmentID)
	require.NoError(t, err)
	assert.True(t, revoked)
	st := b.Evaluate(ctx, uid)
	require.True(t, st.Held)
	assert.True(t, b.RevokedKnown(uid, rev.EnrolmentID))
}
