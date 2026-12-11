//go:build virtrigaud_dev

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

package custody

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/projectbeskar/virtrigaud/internal/operation"
	"github.com/projectbeskar/virtrigaud/internal/operation/grantverify"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// certifiedInput is the signature input of an issuer_certified record of
// generation certified's issuer, written at generation at.
func certifiedInput(t *testing.T, installID []byte, at, certified uint64) []byte {
	t.Helper()
	body, err := proto.MarshalOptions{Deterministic: true}.Marshal(&providerv1.EALRecord{
		RecordVersion: operation.AuthorityRecordVersion, InstallId: installID, ProviderUid: "p-uid",
		Incarnation: at, Seq: 3, Kind: providerv1.EALRecordKind_EAL_RECORD_KIND_ISSUER_CERTIFIED, AuthorityGeneration: at,
		Payload: &providerv1.EALRecord_IssuerCertified{IssuerCertified: &providerv1.IssuerCertified{Generation: certified}},
	})
	require.NoError(t, err)
	in, err := operation.AuthorityRecordSignatureInput(body)
	require.NoError(t, err)
	return in
}

// serveDeclared starts a sidecar for cfg and declares records and grants
// at g.
func serveDeclared(t *testing.T, cfg ServerConfig, g uint64) string {
	t.Helper()
	path := serve(t, cfg)
	require.NoError(t, NewClient(path).Declare(context.Background(), DeclareRequest{Records: g, Grants: g}))
	return path
}

// ceremonyInput is the signature input of a record of kind at position
// (inc, seq) and generation g (an advance names advance).
func ceremonyInput(t *testing.T, installID []byte, kind providerv1.EALRecordKind, inc, seq, g, advance uint64) []byte {
	t.Helper()
	m := &providerv1.EALRecord{RecordVersion: operation.AuthorityRecordVersion, InstallId: installID, ProviderUid: "p-uid",
		Incarnation: inc, Seq: seq, Kind: kind, AuthorityGeneration: g}
	if advance != 0 {
		m.Payload = &providerv1.EALRecord_GenerationAdvance{GenerationAdvance: &providerv1.GenerationAdvance{Generation: advance}}
	}
	body, err := proto.MarshalOptions{Deterministic: true}.Marshal(m)
	require.NoError(t, err)
	in, err := operation.AuthorityRecordSignatureInput(body)
	require.NoError(t, err)
	return in
}

// batchInput is the signature input of a generation batch record (a
// clock-floor reset ceremony or a close, by its payload) at position (inc,
// seq) and generation g.
func batchInput(t *testing.T, installID []byte, inc, seq, g uint64, payload any) []byte {
	t.Helper()
	m := &providerv1.EALRecord{RecordVersion: operation.AuthorityRecordVersion, InstallId: installID, ProviderUid: "p-uid",
		Incarnation: inc, Seq: seq, AuthorityGeneration: g}
	switch p := payload.(type) {
	case *providerv1.EALRecord_ClockFloorReset:
		m.Kind, m.Payload = providerv1.EALRecordKind_EAL_RECORD_KIND_CEREMONY, p
	case *providerv1.EALRecord_GenerationBatchClose:
		m.Kind, m.Payload = providerv1.EALRecordKind_EAL_RECORD_KIND_GENERATION_BATCH_CLOSE, p
	default:
		t.Fatalf("batchInput: payload %T", payload)
	}
	body, err := proto.MarshalOptions{Deterministic: true}.Marshal(m)
	require.NoError(t, err)
	in, err := operation.AuthorityRecordSignatureInput(body)
	require.NoError(t, err)
	return in
}

// The sidecar signs relative to the declared generations, never to the
// highest it holds: nothing before a declaration, every record at the
// declared record generation (guard custody-record-current-generation),
// only a ceremony's own records at a declared next generation (guard
// custody-record-next-only-ceremony), grant keys only under the declared
// grant generation (guard custody-certify-declared-only), and declarations
// never go down (guard custody-declare-monotone).
func TestServer_SignsAtDeclaredGenerations(t *testing.T) {
	f := newFixture(t, 1, 2)
	path := serve(t, ServerConfig{Backend: f.backend(t), Now: f.clock.now})
	c := NewClient(path)
	ctx := context.Background()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	_, err = c.SignAuthorityRecord(ctx, 1, recordInput(t, f.installID, 1))
	require.ErrorContains(t, err, errNotDeclared)
	_, err = c.CertifyGrantKey(ctx, 1, pkixOf(t, key))
	require.ErrorContains(t, err, errNotDeclared)

	// Generation 2 is held but not declared: generation 1 still signs.
	require.NoError(t, c.Declare(ctx, DeclareRequest{Records: 1, Grants: 1}))
	_, err = c.SignAuthorityRecord(ctx, 1, certifiedInput(t, f.installID, 1, 2))
	require.NoError(t, err)
	_, err = c.SignAuthorityRecord(ctx, 1, recordInput(t, f.installID, 1))
	require.NoError(t, err)
	_, err = c.SignAuthorityRecord(ctx, 2, recordInput(t, f.installID, 2))
	require.ErrorContains(t, err, "(409)", "an undeclared generation signs nothing")
	_, err = c.CertifyGrantKey(ctx, 2, pkixOf(t, key))
	require.ErrorContains(t, err, "(409)")
	_, err = c.CertifyGrantKey(ctx, 1, pkixOf(t, key))
	require.NoError(t, err)

	// Generation 2 prepared as next: its ceremony records only.
	require.NoError(t, c.Declare(ctx, DeclareRequest{Records: 1, Next: 2, Grants: 1}))
	for name, in := range map[string][]byte{
		"restore":    ceremonyInput(t, f.installID, providerv1.EALRecordKind_EAL_RECORD_KIND_CEREMONY, 2, 1, 2, 0),
		"checkpoint": ceremonyInput(t, f.installID, providerv1.EALRecordKind_EAL_RECORD_KIND_CHECKPOINT, 2, 2, 2, 0),
		"advance":    ceremonyInput(t, f.installID, providerv1.EALRecordKind_EAL_RECORD_KIND_GENERATION_ADVANCE, 1, 5, 2, 2),
	} {
		_, err = c.SignAuthorityRecord(ctx, 2, in)
		require.NoError(t, err, name)
	}
	for name, in := range map[string][]byte{
		"reset": batchInput(t, f.installID, 1, 6, 2, &providerv1.EALRecord_ClockFloorReset{
			ClockFloorReset: &providerv1.ClockFloorReset{GenerationFloor: 1}}),
		"close": batchInput(t, f.installID, 1, 7, 2, &providerv1.EALRecord_GenerationBatchClose{
			GenerationBatchClose: &providerv1.GenerationBatchClose{Generation: 2}}),
	} {
		_, err = c.SignAuthorityRecord(ctx, 2, in)
		require.NoError(t, err, "a generation batch's %s at its generation", name)
	}
	for name, in := range map[string][]byte{
		"reset opening an incarnation": batchInput(t, f.installID, 2, 1, 2, &providerv1.EALRecord_ClockFloorReset{
			ClockFloorReset: &providerv1.ClockFloorReset{GenerationFloor: 1}}),
		"abandoned close": batchInput(t, f.installID, 1, 7, 2, &providerv1.EALRecord_GenerationBatchClose{
			GenerationBatchClose: &providerv1.GenerationBatchClose{Generation: 2, Abandoned: true}}),
		"close of another batch": batchInput(t, f.installID, 1, 7, 2, &providerv1.EALRecord_GenerationBatchClose{
			GenerationBatchClose: &providerv1.GenerationBatchClose{Generation: 3}}),
	} {
		_, err = c.SignAuthorityRecord(ctx, 2, in)
		require.ErrorContains(t, err, "(409)", name)
	}
	_, err = c.SignAuthorityRecord(ctx, 2, ceremonyInput(t, f.installID, providerv1.EALRecordKind_EAL_RECORD_KIND_RESERVE, 2, 3, 2, 0))
	require.ErrorContains(t, err, "(409)", "an ordinary record at the next generation")
	_, err = c.SignAuthorityRecord(ctx, 2, ceremonyInput(t, f.installID, providerv1.EALRecordKind_EAL_RECORD_KIND_CHECKPOINT, 2, 7, 2, 0))
	require.ErrorContains(t, err, "(409)", "a later checkpoint at the next generation")

	require.NoError(t, c.Declare(ctx, DeclareRequest{Records: 2, Grants: 2}))
	_, err = c.SignAuthorityRecord(ctx, 1, recordInput(t, f.installID, 1))
	require.ErrorContains(t, err, "(409)", "the old generation signs nothing once moved")
	require.ErrorContains(t, c.Declare(ctx, DeclareRequest{Records: 1, Grants: 2}), "(409)", "never down")
	require.ErrorContains(t, c.Declare(ctx, DeclareRequest{Records: 2, Grants: 1}), "(409)", "never down")
	require.ErrorContains(t, c.Declare(ctx, DeclareRequest{Records: 2, Next: 3, Grants: 2}), "(409)", "not held")
}

// A reload adds the generation the ceremony principal wrote into the
// custody directory; one that names another anchor or lost a generation is
// refused (guard custody-reload-same-authority).
func TestServer_Reload(t *testing.T) {
	f := newFixture(t, 1)
	dir := f.dir
	path := serve(t, ServerConfig{Backend: f.backend(t), Now: f.clock.now,
		Reload: func() (Backend, error) { return LoadSecretBackend(dir, f.clock.now()) }})
	c := NewClient(path)
	ctx := context.Background()
	f.issue(t, 2, f.anchor, f.installID)
	gens, err := c.Reload(ctx)
	require.NoError(t, err)
	assert.Equal(t, []uint64{1, 2}, gens.Generations)
	require.NoError(t, c.Declare(ctx, DeclareRequest{Records: 2, Grants: 2}))
	_, err = c.SignAuthorityRecord(ctx, 2, recordInput(t, f.installID, 2))
	require.NoError(t, err, "the new generation signs after the reload and the declaration")

	// Another issuer certificate for a generation already held is refused.
	require.NoError(t, os.Remove(filepath.Join(dir, IssuerCertFile(2))))
	require.NoError(t, os.Remove(filepath.Join(dir, IssuerKeyFile(2))))
	f.issue(t, 2, f.anchor, f.installID)
	_, err = c.Reload(ctx)
	require.ErrorContains(t, err, "(409)", "generation 2's issuer replaced")
	f.clock.add(time.Minute)

	require.NoError(t, os.Remove(filepath.Join(dir, IssuerCertFile(1))))
	require.NoError(t, os.Remove(filepath.Join(dir, IssuerKeyFile(1))))
	_, err = c.Reload(ctx)
	require.Error(t, err, "a generation the signer held is gone")
	assert.Contains(t, err.Error(), "(409)")

	other := newFixture(t, 1, 2, 3)
	dir = other.dir
	_, err = c.Reload(ctx)
	require.Error(t, err, "another anchor and install")

	noReload := serve(t, ServerConfig{Backend: f.backend(t), Now: f.clock.now})
	_, err = NewClient(noReload).Reload(ctx)
	require.Error(t, err)
}

// The manager's signer loads a generation the sidecar does not hold yet by
// asking it to reload; it then signs records at that generation, and moves
// its grant key there, dropping the old one first.
func TestSigner_MovesToANewGeneration(t *testing.T) {
	f := newFixture(t, 1)
	dir := f.dir
	path := serve(t, ServerConfig{Backend: f.backend(t), Now: f.clock.now,
		Reload: func() (Backend, error) { return LoadSecretBackend(dir, f.clock.now()) }})
	s := newSignerFor(t, path, f.clock)
	ctx := context.Background()
	_, err := s.Round(ctx)
	require.NoError(t, err)
	require.True(t, s.HasGrantKey())

	_, err = s.IssuerCertificate(ctx, 2)
	require.ErrorIs(t, err, ErrGenerationNotHeld, "nothing to load yet")
	f.issue(t, 2, f.anchor, f.installID)
	iss, err := s.IssuerCertificate(ctx, 2)
	require.NoError(t, err)
	name, err := grantverify.CertAuthorityName(iss, "")
	require.NoError(t, err)
	assert.Equal(t, uint64(2), name.Generation)

	// Generation 1 still signs (2 is held, not declared); the ceremony's
	// records at 2 are prepared, then the record generation moves; grants
	// stay at 1 meanwhile.
	_, _, err = s.SignAuthorityRecord(ctx, certifiedInput(t, f.installID, 1, 2))
	require.NoError(t, err)
	_, _, err = s.SignAuthorityRecord(ctx, recordInput(t, f.installID, 1))
	require.NoError(t, err)
	require.NoError(t, s.PrepareRecordGeneration(ctx, 2))
	assert.True(t, s.SignsRecordsAt(1))
	assert.True(t, s.SignsRecordsAt(2))
	_, _, err = s.SignAuthorityRecord(ctx, ceremonyInput(t, f.installID, providerv1.EALRecordKind_EAL_RECORD_KIND_CEREMONY, 2, 1, 2, 0))
	require.NoError(t, err)
	require.NoError(t, s.UseRecordGeneration(ctx, 2))
	assert.False(t, s.SignsRecordsAt(1))
	assert.Equal(t, uint64(2), s.RecordGeneration())
	assert.Equal(t, uint64(1), s.AuthorityGeneration())
	_, _, err = s.SignAuthorityRecord(ctx, recordInput(t, f.installID, 2))
	require.NoError(t, err)

	require.NoError(t, s.UseGrantGeneration(ctx, 2))
	assert.Equal(t, uint64(2), s.AuthorityGeneration())
	sig, err := s.Sign(ctx, []byte("body"), f.clock.now().Add(time.Minute))
	require.NoError(t, err)
	leaf, err := grantverify.CertAuthorityName(mustParse(t, sig.Chain[0]), grantverify.GrantRole)
	require.NoError(t, err)
	assert.Equal(t, uint64(2), leaf.Generation, "grants are signed under generation 2")
}

// The grant gate (an open generation batch) keeps the signer from moving its
// grant key to a refused generation and from signing at one; once the gate
// opens, both go ahead (guard custody-grant-gate).
func TestSigner_GrantGate(t *testing.T) {
	f := newFixture(t, 1)
	dir := f.dir
	path := serve(t, ServerConfig{Backend: f.backend(t), Now: f.clock.now,
		Reload: func() (Backend, error) { return LoadSecretBackend(dir, f.clock.now()) }})
	s := newSignerFor(t, path, f.clock)
	ctx := context.Background()
	_, err := s.Round(ctx)
	require.NoError(t, err)
	f.issue(t, 2, f.anchor, f.installID)
	errOpen := errors.New("a generation batch is open")
	from := uint64(2)
	s.SetGrantGate(func(g uint64) error {
		if g >= from {
			return errOpen
		}
		return nil
	})
	_, err = s.Sign(ctx, []byte("body"), f.clock.now().Add(time.Minute))
	require.NoError(t, err, "generation 1 is below the gate")
	require.ErrorIs(t, s.UseGrantGeneration(ctx, 2), errOpen)
	assert.Equal(t, uint64(1), s.AuthorityGeneration(), "the grant key did not move")
	require.ErrorIs(t, s.UseGeneration(ctx, 2), errOpen)

	from = 1
	_, err = s.Sign(ctx, []byte("body"), f.clock.now().Add(time.Minute))
	require.ErrorIs(t, err, errOpen, "nothing is signed at a refused generation")

	from = 3
	require.NoError(t, s.UseGrantGeneration(ctx, 2))
	_, err = s.Sign(ctx, []byte("body"), f.clock.now().Add(time.Minute))
	require.NoError(t, err)
}

// mustParse parses a DER certificate.
func mustParse(t *testing.T, der []byte) *x509.Certificate {
	t.Helper()
	c, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return c
}

// The old grant key is dropped before a new one is asked for: when the new
// generation's key cannot be obtained, the signer signs nothing (guard
// custody-grant-key-dropped-first).
func TestSigner_GrantMoveDropsTheOldKeyFirst(t *testing.T) {
	f := newFixture(t, 1, 2)
	path := serve(t, ServerConfig{Backend: f.backend(t), Now: f.clock.now})
	s, err := NewSigner(context.Background(), SignerConfig{Client: NewClient(path), IntentAuth: testIntentAuth(t), Now: f.clock.now})
	require.NoError(t, err)
	ctx := context.Background()
	require.NoError(t, s.UseGeneration(ctx, 1))
	_, err = s.Round(ctx)
	require.NoError(t, err)
	require.True(t, s.HasGrantKey())
	// Generation 2's issuer cannot cover a new grant key a year on.
	f.clock.add(24*time.Hour - 30*time.Minute) // generation 2 cannot cover a one-hour key any more
	err = s.UseGrantGeneration(ctx, 2)
	require.Error(t, err)
	assert.False(t, s.HasGrantKey(), "the generation 1 key is gone")
}

// A generation's issuer is used only when it verifies to the pinned anchor
// and names that generation (guard custody-load-issuer-checked).
func TestSigner_LoadsOnlyACheckedIssuer(t *testing.T) {
	f := newFixture(t, 1)
	real, err := NewServer(ServerConfig{Backend: f.backend(t), AllowAnyPeer: true, Now: f.clock.now})
	require.NoError(t, err)
	other := newFixture(t, 2)
	oiss, _, _ := other.backend(t).Issuer(2)
	served := 1
	mux := http.NewServeMux()
	mux.HandleFunc(PathGenerations, func(w http.ResponseWriter, r *http.Request) {
		b := f.backend(t)
		gens := []uint64{1}
		if served > 1 {
			gens = append(gens, 2)
		}
		reply(w, GenerationsResponse{TrustDomain: b.TrustDomain(), InstallID: b.InstallID(), Generations: gens})
	})
	mux.HandleFunc(PathChain, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get(QueryGeneration) == "2" {
			reply(w, ChainResponse{Issuer: oiss.Raw, Anchor: other.anchor.Cert.Raw})
			return
		}
		real.Handler().ServeHTTP(w, r)
	})
	mux.HandleFunc(PathReload, func(w http.ResponseWriter, r *http.Request) {
		served = 2
		b := f.backend(t)
		reply(w, GenerationsResponse{TrustDomain: b.TrustDomain(), InstallID: b.InstallID(), Generations: []uint64{1, 2}})
	})
	path := serveHandler(t, mux)
	s := newSignerFor(t, path, f.clock)
	_, err = s.IssuerCertificate(context.Background(), 2)
	require.Error(t, err, "generation 2 comes with another anchor")
	require.Error(t, s.UseRecordGeneration(context.Background(), 2))
	assert.Equal(t, uint64(1), s.RecordGeneration())
}

// The current generation must be valid now, an earlier one need not be: a
// sidecar starts (and reloads) after the install's first issuer expired.
func TestSecretBackend_EarlierIssuerMayExpire(t *testing.T) {
	f := newFixture(t)
	now := f.clock.now()
	c, k, err := IssueGeneration(f.anchor.Cert, f.anchor.Key, testTD, f.installID, 1, now.Add(-47*time.Hour), now.Add(-time.Hour))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(f.dir, IssuerCertFile(1)), c, 0o444))
	require.NoError(t, os.WriteFile(filepath.Join(f.dir, IssuerKeyFile(1)), k, 0o400))
	_, err = LoadSecretBackend(f.dir, now)
	require.Error(t, err, "the only (current) generation expired")
	f.issue(t, 2, f.anchor, f.installID)
	b, err := LoadSecretBackend(f.dir, now)
	require.NoError(t, err)
	assert.Equal(t, []uint64{1, 2}, b.Generations())
}

// Reloads are rate limited (guard custody-reload-rate-limit).
func TestServer_ReloadRateLimit(t *testing.T) {
	f := newFixture(t, 1)
	dir := f.dir
	path := serve(t, ServerConfig{Backend: f.backend(t), Now: f.clock.now,
		Reload: func() (Backend, error) { return LoadSecretBackend(dir, f.clock.now()) }})
	c := NewClient(path)
	ctx := context.Background()
	for i := 0; i < reloadBurst; i++ {
		_, err := c.Reload(ctx)
		require.NoError(t, err)
	}
	_, err := c.Reload(ctx)
	require.ErrorContains(t, err, "(429)")
	f.clock.add(reloadRefill)
	_, err = c.Reload(ctx)
	require.NoError(t, err)
}
