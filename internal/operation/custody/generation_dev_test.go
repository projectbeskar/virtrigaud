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
	"crypto/x509"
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

// The generation before the current one signs only the record of the
// current generation's issuer certification (guard
// custody-record-previous-only-certifies); every other record stays the
// current generation's.
func TestServer_PreviousGenerationSignsOnlyTheCertification(t *testing.T) {
	f := newFixture(t, 1, 2)
	path := serve(t, ServerConfig{Backend: f.backend(t), Now: f.clock.now})
	c := NewClient(path)
	ctx := context.Background()
	_, err := c.SignAuthorityRecord(ctx, 1, certifiedInput(t, f.installID, 1, 2))
	require.NoError(t, err, "generation 1 records generation 2's certification")
	_, err = c.SignAuthorityRecord(ctx, 1, recordInput(t, f.installID, 1))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "(403)")
	_, err = c.SignAuthorityRecord(ctx, 1, certifiedInput(t, f.installID, 1, 3))
	require.Error(t, err, "a certification of a generation the signer is not at")
	assert.Contains(t, err.Error(), "(403)")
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
	_, err = c.SignAuthorityRecord(ctx, 2, recordInput(t, f.installID, 2))
	require.NoError(t, err, "the new generation signs after the reload")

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

	// The record generation moves first; grants stay at 1 meanwhile, and
	// generation 1 still signs generation 2's certification.
	_, _, err = s.SignAuthorityRecord(ctx, certifiedInput(t, f.installID, 1, 2))
	require.NoError(t, err)
	require.NoError(t, s.UseRecordGeneration(ctx, 2))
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
