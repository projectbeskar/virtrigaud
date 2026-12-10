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
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/projectbeskar/virtrigaud/internal/operation/grantverify"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// A generation advance or restore record that names another issuer
// certificate than its signer's does not verify (guard
// fencing-record-issuer-digest-is-signer).
func TestObjectLog_IssuerDigestIsSigner(t *testing.T) {
	f := newLogFixture(t)
	uid := newUID()
	f.appendRec(t, uid, LogRecordGenesis, pos(1), 0)
	head := f.appendRec(t, uid, LogRecordReserve, pos(2), 2)
	f.forgeMsg(t, uid, &providerv1.EALRecord{Incarnation: 1, Seq: 3, PrevDigest: digestOf(t, head), AuthorityGeneration: 2,
		Kind: providerv1.EALRecordKind_EAL_RECORD_KIND_GENERATION_ADVANCE,
		Payload: &providerv1.EALRecord_GenerationAdvance{GenerationAdvance: &providerv1.GenerationAdvance{
			Generation: 2, Cause: CauseWKeyRotate, CauseRequestUid: "req-w", IssuerCertDigest: mustHex(t, hexDigest("other issuer"))}}})
	_, err := f.readAll(t, uid)
	_ = requireJam(t, err, "another issuer certificate than its signer")
}

// otherTDSigner is generation g's issuer under f's anchor, naming another
// trust domain.
func otherTDSigner(t *testing.T, f *logFixture, g uint64) *testRecordSigner {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	u, err := grantverify.AuthorityIssuerURI("other.test", testInstallID, g)
	require.NoError(t, err)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(77), Subject: pkix.Name{CommonName: "other"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), KeyUsage: x509.KeyUsageCertSign,
		BasicConstraintsValid: true, IsCA: true, MaxPathLenZero: true, URIs: []*url.URL{u}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, f.anchor.cert, &key.PublicKey, f.anchor.key)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return &testRecordSigner{install: testInstallID, gen: g, cert: cert, key: key}
}

// A record whose signer names another trust domain does not verify, even
// under the right anchor and install (guard fencing-log-record-trust-domain).
func TestObjectLog_SignerTrustDomain(t *testing.T) {
	f := newLogFixture(t)
	uid := newUID()
	f.appendRec(t, uid, LogRecordGenesis, pos(1), 0)
	head := f.appendRec(t, uid, LogRecordReserve, pos(2), 2)
	f.forge(t, otherTDSigner(t, f, 1), f.key(uid, pos(3)), LogRecord{Kind: LogRecordReserve, InstallID: testInstallHex,
		ProviderUID: uid, Position: pos(3), Generation: 1, Counter: 3, TermNonce: testNonce}, digestOf(t, head), 0)
	_, err := f.readAll(t, uid)
	_ = requireJam(t, err, "does not name this install's authority")
}

// A restore record must follow the old head it names: one chained (by
// digest) to the record before it but naming an earlier old head jams
// (guard fencing-restore-old-head-is-previous).
func TestObjectLog_RestoreOldHeadIsPrevious(t *testing.T) {
	ctx := context.Background()
	f := newLogFixture(t)
	uid := newUID()
	f.appendRec(t, uid, LogRecordGenesis, pos(1), 0)
	f.appendRec(t, uid, LogRecordReserve, pos(2), 2)
	f.appendRec(t, uid, LogRecordCheckpoint, pos(3), 2)
	head := f.appendRec(t, uid, LogRecordReserve, pos(4), 3)
	// A reader that remembers the checkpoint lists from it, not the whole
	// log, so only the chain rule sees the restore's old head.
	reader := f.newLog(t, f.signer)
	_, err := reader.Records(ctx, uid)
	require.NoError(t, err)
	c := testConsumed("req-restore")
	m := &providerv1.EALRecord{Incarnation: 3, Seq: 1, PrevDigest: digestOf(t, head), AuthorityGeneration: 3,
		Kind: providerv1.EALRecordKind_EAL_RECORD_KIND_CEREMONY}
	require.NoError(t, setConsumed(m, c))
	m.Payload = &providerv1.EALRecord_AuthorityRestore{AuthorityRestore: &providerv1.AuthorityRestore{
		Action: CauseAuthorityRestore, CounterFloor: 3 << regionShift, OldHead: &providerv1.EALPosition{Generation: 1, Seq: 3}}}
	f.forgeMsg(t, uid, m)
	_, err = reader.Records(ctx, uid)
	_ = requireJam(t, err, "old head is not the record before it")
	_, err = f.readAll(t, uid)
	require.ErrorIs(t, err, ErrLogJammed, "a full listing refuses it too")
}

// The log refuses to write a record whose generation is below its
// incarnation.
func TestObjectLog_AppendGenerationBelowIncarnation(t *testing.T) {
	f := newLogFixture(t)
	uid := newUID()
	f.appendRec(t, uid, LogRecordGenesis, pos(1), 0)
	_, err := f.log.Append(context.Background(), LogRecord{Kind: LogRecordReserve, InstallID: testInstallHex, ProviderUID: uid,
		Position: at(3, 2), Generation: 1, Counter: 3, TermNonce: testNonce})
	require.ErrorContains(t, err, "below its incarnation")
}

// A resumed generation advance finds the same advance anywhere in the
// current incarnation, not only at the head.
func TestAuthority_GenerationAdvanceResumesBehindHead(t *testing.T) {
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
	requireEpoch(t, b, uid) // absorbs the advance and reserves after it
	again, err := b.AppendGenerationAdvance(ctx, uid, f.advance(t, 2))
	require.NoError(t, err)
	assert.Equal(t, rec.Position, again.Position)
}
