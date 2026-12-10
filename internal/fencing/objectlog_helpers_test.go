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
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"errors"
	"math/big"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/projectbeskar/virtrigaud/internal/operation"
	"github.com/projectbeskar/virtrigaud/internal/operation/grantverify"
	"github.com/projectbeskar/virtrigaud/internal/storage/s3lockfake"
)

// testAuthorityTD is the tests' trust domain.
const testAuthorityTD = "fencing.test"

// testAnchor is a self-signed authority anchor.
type testAnchor struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
}

// newTestAnchor draws an anchor.
func newTestAnchor(t *testing.T) *testAnchor {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test anchor"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageCertSign, BasicConstraintsValid: true, IsCA: true, MaxPathLen: 1,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return &testAnchor{cert: cert, key: key}
}

// testRecordSigner is a generation issuer that signs records, like the
// development signer: the issuer certificate is short-lived (records are
// verified long after it expires).
type testRecordSigner struct {
	install []byte
	gen     uint64
	cert    *x509.Certificate
	key     *ecdsa.PrivateKey

	mu   sync.Mutex
	fail error
	// unchecked skips the record-role input check (to forge records).
	unchecked bool
}

// newTestRecordSigner issues generation gen's issuer under a for install.
func newTestRecordSigner(t *testing.T, a *testAnchor, install []byte, gen uint64) *testRecordSigner {
	t.Helper()
	return newTestRecordSignerCA(t, a, install, gen, true)
}

// newTestRecordSignerCA is newTestRecordSigner whose certificate is a CA
// (an issuer) or not (a leaf naming the issuer's authority).
func newTestRecordSignerCA(t *testing.T, a *testAnchor, install []byte, gen uint64, ca bool) *testRecordSigner {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	u, err := grantverify.AuthorityIssuerURI(testAuthorityTD, install, gen)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(int64(gen) + 100), Subject: pkix.Name{CommonName: "test issuer"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageCertSign, BasicConstraintsValid: true, IsCA: ca, MaxPathLen: 0, MaxPathLenZero: ca,
		URIs: []*url.URL{u},
	}
	if !ca {
		tmpl.KeyUsage = x509.KeyUsageDigitalSignature
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, a.cert, &key.PublicKey, a.key)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return &testRecordSigner{install: install, gen: gen, cert: cert, key: key}
}

// InstallID implements operation.AuthorityRecordSigner.
func (s *testRecordSigner) InstallID() []byte { return append([]byte(nil), s.install...) }

// AuthorityGeneration implements operation.AuthorityRecordSigner.
func (s *testRecordSigner) AuthorityGeneration() uint64 { return s.gen }

// setFail makes every signature fail with err (nil: succeed).
func (s *testRecordSigner) setFail(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fail = err
}

// SignAuthorityRecord implements operation.AuthorityRecordSigner.
func (s *testRecordSigner) SignAuthorityRecord(_ context.Context, input []byte) ([]byte, []byte, error) {
	s.mu.Lock()
	fail, unchecked := s.fail, s.unchecked
	s.mu.Unlock()
	if fail != nil {
		return nil, nil, fail
	}
	if !unchecked {
		if err := operation.CheckAuthorityRecordInput(input, s.install, s.gen); err != nil {
			return nil, nil, err
		}
	}
	d := sha256.Sum256(input)
	sig, err := ecdsa.SignASN1(rand.Reader, s.key, d[:])
	if err != nil {
		return nil, nil, err
	}
	sig, err = grantverify.NormalizeLowS(sig, elliptic.P256())
	return sig, s.cert.Raw, err
}

// logFixture is a fake bucket, its store and an object log on it whose clock
// is the bucket's.
type logFixture struct {
	srv    *s3lockfake.Server
	store  *S3LogStore
	anchor *testAnchor
	signer *testRecordSigner
	log    *ObjectLog
	// gens are the issuers of generations above 1 (genSigner).
	gens map[uint64]*testRecordSigner
}

// testInstallHex is the tests' install id in hex.
var testInstallHex = hex.EncodeToString(testInstallID)

// newLogFixture returns a qualified object log on a fresh fake bucket.
func newLogFixture(t *testing.T) *logFixture {
	t.Helper()
	srv, st := newFakeLogStore(t)
	a := newTestAnchor(t)
	s := newTestRecordSigner(t, a, testInstallID, 1)
	f := &logFixture{srv: srv, store: st, anchor: a, signer: s}
	f.log = f.newLog(t, s)
	_, err := f.log.Qualify(context.Background())
	require.NoError(t, err)
	return f
}

// newLog returns another object log on f's bucket, with signer.
func (f *logFixture) newLog(t *testing.T, signer *testRecordSigner) *ObjectLog {
	t.Helper()
	l, err := NewObjectLog(ObjectLogConfig{
		Store: f.store, Prefix: testLogPrefix, TrustDomain: testAuthorityTD, InstallID: testInstallID, Signer: signer,
		Anchors: []*x509.Certificate{f.anchor.cert}, Retention: MinLogRetention, Now: f.srv.Now,
	})
	require.NoError(t, err)
	return l
}

// key is the key of providerUID's record at pos.
func (f *logFixture) key(providerUID string, pos LogPosition) string {
	return recordKey(testLogPrefix, testInstallHex, providerUID, pos)
}

// testNonce is a term nonce.
const testNonce = "00112233445566778899aabbccddeeff"

// appendRec appends a record of kind at pos (reservations reserve counter).
func (f *logFixture) appendRec(t *testing.T, uid string, kind LogRecordKind, pos LogPosition, counter uint64) LogRecord {
	t.Helper()
	rec := LogRecord{Kind: kind, InstallID: testInstallHex, ProviderUID: uid, Position: pos, Generation: 1,
		Counter: counter, TermNonce: testNonce}
	if kind == LogRecordRevokeHost {
		rec.HostID, rec.EnrolmentID = "host-a", hex.EncodeToString([]byte("enrolment-0001ab"))
	}
	if kind == LogRecordCheckpoint {
		rec.Checkpoint = &LogCheckpoint{HighestCounter: counter, HighestGeneration: 1}
	}
	out, err := f.log.Append(context.Background(), rec)
	require.NoError(t, err)
	return out
}

// forge signs a record body built by build (and chained to prev) with
// signer, without the record-role check, and stores it at key as a new
// version with retention retain (zero: the configured period).
func (f *logFixture) forge(t *testing.T, signer *testRecordSigner, key string, rec LogRecord, prev []byte,
	retain time.Duration) string {
	t.Helper()
	body, err := encodeRecord(rec, testInstallID, prev, f.srv.Now())
	require.NoError(t, err)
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
	if retain == 0 {
		retain = MinLogRetention + logRetentionSkewMargin
	}
	return f.srv.PutVersion(key, blob, s3lockfake.ModeCompliance, f.srv.Now().Add(retain))
}

// digestOf decodes a record's hex digest.
func digestOf(t *testing.T, r LogRecord) []byte {
	t.Helper()
	d, err := hex.DecodeString(r.Digest)
	require.NoError(t, err)
	return d
}

// requireJam asserts err is a jam whose reason contains want, and returns it.
func requireJam(t *testing.T, err error, want string) *LogJamError {
	t.Helper()
	require.ErrorIs(t, err, ErrLogJammed)
	var j *LogJamError
	require.True(t, errors.As(err, &j), "%v", err)
	require.Contains(t, j.Reason, want)
	return j
}

// anchorsOf is a's certificate as an anchor list.
func anchorsOf(a *testAnchor) []*x509.Certificate { return []*x509.Certificate{a.cert} }
