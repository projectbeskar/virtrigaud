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
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/projectbeskar/virtrigaud/internal/operation"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// recordInput is the signature input of a genesis record of installID at g.
func recordInput(t *testing.T, installID []byte, g uint64) []byte {
	t.Helper()
	body, err := proto.MarshalOptions{Deterministic: true}.Marshal(&providerv1.EALRecord{
		RecordVersion: operation.AuthorityRecordVersion, InstallId: installID, ProviderUid: "p-uid",
		Incarnation: g, Seq: 1, Kind: providerv1.EALRecordKind_EAL_RECORD_KIND_GENESIS, AuthorityGeneration: g,
	})
	require.NoError(t, err)
	in, err := operation.AuthorityRecordSignatureInput(body)
	require.NoError(t, err)
	return in
}

// The sidecar signs a well-formed record of its install at the generation
// with that generation's issuer key, and the manager checks the answer.
func TestSigner_SignsAuthorityRecords(t *testing.T) {
	f := newFixture(t, 1)
	path := serve(t, ServerConfig{Backend: f.backend(t), Now: f.clock.now})
	s := newSignerFor(t, path, f.clock)
	in := recordInput(t, f.installID, 1)
	sig, issuerDER, err := s.SignAuthorityRecord(context.Background(), in)
	require.NoError(t, err)
	issuer, err := x509.ParseCertificate(issuerDER)
	require.NoError(t, err)
	iss, _, _ := f.backend(t).Issuer(1)
	assert.True(t, issuer.Equal(iss), "signed by generation 1's issuer")
	d := sha256.Sum256(in)
	pub, ok := issuer.PublicKey.(*ecdsa.PublicKey)
	require.True(t, ok)
	assert.True(t, ecdsa.VerifyASN1(pub, d[:], sig))

	// The manager refuses to send anything else.
	_, _, err = s.SignAuthorityRecord(context.Background(), []byte("not a record"))
	require.Error(t, err)
}

// The sidecar's record role signs only a record frame of its install at the
// named generation (guard custody-record-input-shape).
func TestServer_RecordRoleRefusesOtherInputs(t *testing.T) {
	f := newFixture(t, 1, 2)
	path := serveDeclared(t, ServerConfig{Backend: f.backend(t), Now: f.clock.now}, 2)
	c := NewClient(path)
	ctx := context.Background()
	other := bytes.Repeat([]byte{9}, 16)
	for name, in := range map[string][]byte{
		"raw bytes":          []byte("arbitrary bytes the issuer must not sign"),
		"another install":    recordInput(t, other, 2),
		"another generation": recordInput(t, f.installID, 1),
		"a certificate":      iss1Raw(t, f),
	} {
		_, err := c.SignAuthorityRecord(ctx, 2, in)
		require.Error(t, err, name)
		assert.Contains(t, err.Error(), "(400)", name)
	}
	_, err := c.SignAuthorityRecord(ctx, 2, recordInput(t, f.installID, 2))
	require.NoError(t, err)
	_, err = c.SignAuthorityRecord(ctx, 3, recordInput(t, f.installID, 3))
	require.Error(t, err, "no issuer for generation 3")
	// A retired generation's issuer key signs nothing, even a well-formed
	// record of its own generation (guard custody-record-current-generation).
	_, err = c.SignAuthorityRecord(ctx, 1, recordInput(t, f.installID, 1))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "(409)")
}

// iss1Raw is generation 1's issuer certificate, DER.
func iss1Raw(t *testing.T, f *fixture) []byte {
	t.Helper()
	iss, _, _ := f.backend(t).Issuer(1)
	return iss.Raw
}

// The manager refuses a record signature that does not verify under its
// generation's issuer (guard custody-record-signature-check).
func TestSigner_RefusesABadRecordSignature(t *testing.T) {
	f := newFixture(t, 1, 2)
	b := f.backend(t)
	real, err := NewServer(ServerConfig{Backend: b, AllowAnyPeer: true, Now: f.clock.now})
	require.NoError(t, err)
	for name, forge := range map[string]func(resp *RecordSignResponse){
		"signature of other bytes": func(resp *RecordSignResponse) { resp.Signature[len(resp.Signature)-1] ^= 1 },
		"another generation's issuer": func(resp *RecordSignResponse) {
			iss, _, _ := b.Issuer(1)
			resp.Issuer = iss.Raw
		},
	} {
		t.Run(name, func(t *testing.T) {
			mux := http.NewServeMux()
			mux.Handle(PathGenerations, real.Handler())
			mux.Handle(PathChain, real.Handler())
			mux.HandleFunc(PathAuthorityRecords, func(w http.ResponseWriter, r *http.Request) {
				var req RecordSignRequest
				_ = json.NewDecoder(r.Body).Decode(&req)
				rec := &recorder{header: http.Header{}}
				real.signRecord(rec, cloneRequest(r, req))
				var resp RecordSignResponse
				_ = json.Unmarshal(rec.body.Bytes(), &resp)
				forge(&resp)
				reply(w, resp)
			})
			path := serveHandler(t, mux)
			s, err := NewSigner(context.Background(), SignerConfig{Client: NewClient(path), IntentAuth: testIntentAuth(t), Now: f.clock.now})
			require.NoError(t, err)
			require.Equal(t, uint64(2), s.AuthorityGeneration())
			_, _, err = s.SignAuthorityRecord(context.Background(), recordInput(t, f.installID, 2))
			require.Error(t, err)
		})
	}
}

// recorder is a minimal http.ResponseWriter.
type recorder struct {
	header http.Header
	code   int
	body   bytes.Buffer
}

func (r *recorder) Header() http.Header         { return r.header }
func (r *recorder) Write(b []byte) (int, error) { return r.body.Write(b) }
func (r *recorder) WriteHeader(code int)        { r.code = code }

// cloneRequest rebuilds r with req as its body.
func cloneRequest(r *http.Request, req RecordSignRequest) *http.Request {
	b, _ := json.Marshal(req)
	c := r.Clone(r.Context())
	c.Body = http.NoBody
	if len(b) > 0 {
		c.Body = readCloser{bytes.NewReader(b)}
	}
	return c
}

// readCloser adds a no-op Close.
type readCloser struct{ *bytes.Reader }

func (readCloser) Close() error { return nil }
