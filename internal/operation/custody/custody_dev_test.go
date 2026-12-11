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
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/projectbeskar/virtrigaud/internal/operation"
	"github.com/projectbeskar/virtrigaud/internal/operation/grantverify"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// testTD is the trust domain of the test authority.
const testTD = "custody.test"

// fakeClock is a settable clock.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// fixture is an anchor, its installation and a custody directory.
type fixture struct {
	clock     *fakeClock
	anchor    *Anchor
	installID []byte
	dir       string
}

// newFixture writes a custody directory with an issuer for each of gens,
// valid a day each side of the clock.
func newFixture(t *testing.T, gens ...uint64) *fixture {
	t.Helper()
	clock := &fakeClock{t: time.Now().UTC().Truncate(time.Second)}
	a, err := NewAnchor(clock.now().Add(-48 * time.Hour))
	require.NoError(t, err)
	id, err := operation.NewRandomID()
	require.NoError(t, err)
	f := &fixture{clock: clock, anchor: a, installID: id, dir: t.TempDir()}
	require.NoError(t, os.WriteFile(filepath.Join(f.dir, FileAnchor), EncodeCert(a.Cert), 0o444))
	for _, g := range gens {
		f.issue(t, g, a, id)
	}
	return f
}

// issue writes generation g's issuer, certified by a for installID.
func (f *fixture) issue(t *testing.T, g uint64, a *Anchor, installID []byte) {
	t.Helper()
	f.issueIn(t, testTD, g, a, installID)
}

// issueIn is issue in trust domain td.
func (f *fixture) issueIn(t *testing.T, td string, g uint64, a *Anchor, installID []byte) {
	t.Helper()
	now := f.clock.now()
	c, k, err := IssueGeneration(a.Cert, a.Key, td, installID, g, now.Add(-24*time.Hour), now.Add(24*time.Hour))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(f.dir, IssuerCertFile(g)), c, 0o444))
	require.NoError(t, os.WriteFile(filepath.Join(f.dir, IssuerKeyFile(g)), k, 0o400))
}

// backend loads f's directory.
func (f *fixture) backend(t *testing.T) *SecretBackend {
	t.Helper()
	b, err := LoadSecretBackend(f.dir, f.clock.now())
	require.NoError(t, err)
	return b
}

// shortSocket returns a socket path short enough for sun_path.
func shortSocket(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "vrc")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return filepath.Join(dir, "s.sock")
}

// serve starts a sidecar for cfg on a fresh socket and returns its path.
func serve(t *testing.T, cfg ServerConfig) string {
	t.Helper()
	path := shortSocket(t)
	if cfg.AllowedPeerUID == nil && !cfg.AllowAnyPeer {
		me := uint32(os.Getuid()) // #nosec G115 -- a Unix uid fits in uint32
		cfg.AllowedPeerUID = &me
	}
	srv, err := NewServer(cfg)
	require.NoError(t, err)
	l, err := ListenUnix(path)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = srv.Serve(ctx, l) }()
	t.Cleanup(func() { cancel(); <-done })
	return path
}

// serveHandler serves h on a fresh socket (a fake sidecar).
func serveHandler(t *testing.T, h http.Handler) string {
	t.Helper()
	path := shortSocket(t)
	l, err := ListenUnix(path)
	require.NoError(t, err)
	srv := &http.Server{Handler: h, ReadHeaderTimeout: time.Second}
	done := make(chan struct{})
	go func() { defer close(done); _ = srv.Serve(l) }()
	t.Cleanup(func() { _ = srv.Close(); <-done })
	return path
}

// testIntentAuth is an intent authenticator for signers under test.
func testIntentAuth(t *testing.T) operation.IntentAuthenticator {
	t.Helper()
	a, err := operation.NewIntentAuthenticator(bytes.Repeat([]byte{7}, 32))
	require.NoError(t, err)
	return a
}

// newSignerFor builds a manager-side signer against the sidecar at path.
func newSignerFor(t *testing.T, path string, clock *fakeClock) *Signer {
	t.Helper()
	s, err := NewSigner(context.Background(), SignerConfig{Client: NewClient(path), IntentAuth: testIntentAuth(t), Now: clock.now})
	require.NoError(t, err)
	return s
}

// pkix returns key's PKIX DER public key.
func pkixOf(t *testing.T, key *ecdsa.PrivateKey) []byte {
	t.Helper()
	der, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	require.NoError(t, err)
	return der
}

// postRaw posts body to the sidecar's certify path and returns the status.
func postRaw(t *testing.T, path string, body []byte) int {
	t.Helper()
	c := NewClient(path)
	req, err := http.NewRequest(http.MethodPost, baseURL+PathGrantKeys, bytes.NewReader(body))
	require.NoError(t, err)
	resp, err := c.http.Do(req)
	require.NoError(t, err)
	_ = resp.Body.Close()
	return resp.StatusCode
}

// verifyWith checks that a grant signed by s verifies at an agent pinning
// anchor at now.
func verifyWith(t *testing.T, s operation.Signer, anchor *x509.Certificate, installID []byte, minGen uint64, now time.Time) error {
	t.Helper()
	enrolment := bytes.Repeat([]byte{0xE1}, 16)
	g, err := operation.MintLedgerMarkGrant(context.Background(), s, operation.LedgerMarkMintRequest{
		ProviderUID: "p-uid", HostID: "host-a", EnrolmentID: enrolment,
		Epoch:         operation.Epoch{Counter: 1, Holder: bytes.Repeat([]byte{1}, 16)},
		AttestationID: bytes.Repeat([]byte{0xA8}, 16),
		Ledger:        operation.LedgerPosition{StoreID: bytes.Repeat([]byte{0x5E}, 16), Seq: 3, Head: bytes.Repeat([]byte{0x4F}, 32)},
		IssuedAt:      now,
	})
	if err != nil {
		return err
	}
	v, err := grantverify.NewVerifier(grantverify.VerifierConfig{Anchors: []*x509.Certificate{anchor}, InstallID: installID,
		ProviderUID: "p-uid", HostID: "host-a", EnrolmentID: enrolment, MinAuthorityGeneration: minGen,
		GrantVersion: grantverify.LedgerGrantVersion, Now: func() time.Time { return now }})
	require.NoError(t, err)
	_, err = v.VerifyAuthority(providerv1.HostAuthority_LedgerMark_FullMethodName,
		&providerv1.LedgerMarkRequest{TargetHostId: "host-a", AnswerNonce: bytes.Repeat([]byte{1}, 16), Grant: g}, nil)
	return err
}

func TestSecretBackend_Loads(t *testing.T) {
	f := newFixture(t, 1, 2)
	b := f.backend(t)
	assert.Equal(t, []uint64{1, 2}, b.Generations())
	assert.Equal(t, testTD, b.TrustDomain())
	assert.Equal(t, f.installID, b.InstallID())
	assert.True(t, b.Anchor().Equal(f.anchor.Cert))
	_, _, ok := b.Issuer(3)
	assert.False(t, ok)
}

func TestSecretBackend_Refusals(t *testing.T) {
	cases := map[string]func(t *testing.T, f *fixture){
		"issuer under another anchor": func(t *testing.T, f *fixture) {
			other, err := NewAnchor(f.clock.now().Add(-48 * time.Hour))
			require.NoError(t, err)
			f.issue(t, 2, other, f.installID)
		},
		"certificate without key": func(t *testing.T, f *fixture) {
			require.NoError(t, os.Remove(filepath.Join(f.dir, IssuerKeyFile(1))))
		},
		"key without certificate": func(t *testing.T, f *fixture) {
			require.NoError(t, os.Remove(filepath.Join(f.dir, IssuerCertFile(1))))
		},
		"key of another issuer": func(t *testing.T, f *fixture) {
			f.issue(t, 2, f.anchor, f.installID)
			k2, err := os.ReadFile(filepath.Join(f.dir, IssuerKeyFile(2)))
			require.NoError(t, err)
			require.NoError(t, os.Chmod(filepath.Join(f.dir, IssuerKeyFile(1)), 0o600))
			require.NoError(t, os.WriteFile(filepath.Join(f.dir, IssuerKeyFile(1)), k2, 0o400))
		},
		"file named for another generation": func(t *testing.T, f *fixture) {
			for _, n := range []string{IssuerCertFile(1), IssuerKeyFile(1)} {
				require.NoError(t, os.Rename(filepath.Join(f.dir, n), filepath.Join(f.dir, strings.Replace(n, "g1", "g3", 1))))
			}
		},
		"another installation": func(t *testing.T, f *fixture) {
			f.issue(t, 2, f.anchor, bytes.Repeat([]byte{9}, 16))
		},
		"another trust domain": func(t *testing.T, f *fixture) {
			f.issueIn(t, "other.test", 2, f.anchor, f.installID)
		},
		"key readable by others": func(t *testing.T, f *fixture) {
			require.NoError(t, os.Chmod(filepath.Join(f.dir, IssuerKeyFile(1)), 0o444))
		},
		"unexpected file": func(t *testing.T, f *fixture) {
			require.NoError(t, os.WriteFile(filepath.Join(f.dir, "notes.txt"), []byte("x"), 0o400))
		},
		"generation 0": func(t *testing.T, f *fixture) {
			require.NoError(t, os.WriteFile(filepath.Join(f.dir, "issuer-g0.crt"), []byte("x"), 0o400))
		},
		"no issuer": func(t *testing.T, f *fixture) {
			require.NoError(t, os.Remove(filepath.Join(f.dir, IssuerKeyFile(1))))
			require.NoError(t, os.Remove(filepath.Join(f.dir, IssuerCertFile(1))))
		},
		"issuer expired": func(t *testing.T, f *fixture) {
			f.clock.add(48 * time.Hour)
		},
	}
	for name, edit := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, 1)
			edit(t, f)
			_, err := LoadSecretBackend(f.dir, f.clock.now())
			require.Error(t, err)
			assert.NotContains(t, err.Error(), "PRIVATE KEY")
		})
	}
}

// The sidecar sets the grant key's validity from its own clock; the leaf
// names the generation and the agent's verifier accepts grants signed with
// it.
func TestServer_CertifySetsValidity(t *testing.T) {
	f := newFixture(t, 1, 2)
	path := serveDeclared(t, ServerConfig{Backend: f.backend(t), Now: f.clock.now}, 2)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	resp, err := NewClient(path).CertifyGrantKey(context.Background(), 2, pkixOf(t, key))
	require.NoError(t, err)
	leaf, err := x509.ParseCertificate(resp.Leaf)
	require.NoError(t, err)
	now := f.clock.now()
	assert.Equal(t, now.Add(-GrantKeyBackdate), leaf.NotBefore)
	assert.Equal(t, now.Add(GrantKeyLifetime), leaf.NotAfter)
	assert.Equal(t, grantverify.MaxLeafLifetime, leaf.NotAfter.Sub(leaf.NotBefore), "the backdate fills the skew allowance")
	name, err := grantverify.CertAuthorityName(leaf, grantverify.GrantRole)
	require.NoError(t, err)
	assert.Equal(t, uint64(2), name.Generation)
	assert.True(t, grantverify.IsGrantSigningLeaf(leaf))
}

// A caller cannot choose the validity: a request with any field the sidecar
// does not know, such as notAfter, is refused.
func TestServer_RefusesAValidityField(t *testing.T) {
	f := newFixture(t, 1)
	path := serveDeclared(t, ServerConfig{Backend: f.backend(t), Now: f.clock.now}, 1)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	body, err := json.Marshal(map[string]any{"generation": 1, "publicKey": pkixOf(t, key),
		"notAfter": f.clock.now().Add(30 * 24 * time.Hour)})
	require.NoError(t, err)
	assert.Equal(t, http.StatusBadRequest, postRaw(t, path, body))
	// Trailing data after the request is refused as well.
	good, err := json.Marshal(CertifyRequest{Generation: 1, PublicKey: pkixOf(t, key)})
	require.NoError(t, err)
	assert.Equal(t, http.StatusBadRequest, postRaw(t, path, append(good, []byte(`{"generation":1}`)...)))
	assert.Equal(t, http.StatusOK, postRaw(t, path, good))
}

func TestServer_Refusals(t *testing.T) {
	f := newFixture(t, 1)
	path := serveDeclared(t, ServerConfig{Backend: f.backend(t), Now: f.clock.now}, 1)
	c := NewClient(path)
	p384, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	require.NoError(t, err)
	_, err = c.CertifyGrantKey(context.Background(), 1, pkixOf(t, p384))
	assert.ErrorContains(t, err, "P-256")
	p256, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	_, err = c.CertifyGrantKey(context.Background(), 2, pkixOf(t, p256))
	assert.ErrorContains(t, err, "409")
	_, err = c.CertifyGrantKey(context.Background(), 1, []byte("not a key"))
	assert.ErrorContains(t, err, "400")
	_, err = c.Chain(context.Background(), 7)
	assert.ErrorContains(t, err, "404")
}

// The issuer must cover a new grant key's whole validity.
func TestServer_IssuerMustCoverTheLeaf(t *testing.T) {
	f := newFixture(t, 1)
	b := f.backend(t)
	f.clock.add(24*time.Hour - 30*time.Minute) // the issuer expires in 30 minutes
	path := serve(t, ServerConfig{Backend: b, Now: f.clock.now})
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	_, err = NewClient(path).CertifyGrantKey(context.Background(), 1, pkixOf(t, key))
	assert.ErrorContains(t, err, "409")
}

func TestServer_RateLimit(t *testing.T) {
	f := newFixture(t, 1)
	path := serveDeclared(t, ServerConfig{Backend: f.backend(t), Now: f.clock.now}, 1)
	c := NewClient(path)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	for i := 0; i < certifyBurst; i++ {
		_, err := c.CertifyGrantKey(context.Background(), 1, pkixOf(t, key))
		require.NoError(t, err, "call %d", i)
	}
	_, err = c.CertifyGrantKey(context.Background(), 1, pkixOf(t, key))
	assert.ErrorContains(t, err, "429")
	f.clock.add(certifyRefill)
	_, err = c.CertifyGrantKey(context.Background(), 1, pkixOf(t, key))
	assert.NoError(t, err)
}

// Only the allowed peer user may connect.
func TestServer_PeerUser(t *testing.T) {
	f := newFixture(t, 1)
	b := f.backend(t)
	me := uint32(os.Getuid()) // #nosec G115 -- a Unix uid fits in uint32
	other := me + 1
	refusedPath := serve(t, ServerConfig{Backend: b, AllowedPeerUID: &other, Now: f.clock.now})
	_, err := NewClient(refusedPath).Generations(context.Background())
	assert.Error(t, err)
	allowedPath := serve(t, ServerConfig{Backend: b, AllowedPeerUID: &me, Now: f.clock.now})
	_, err = NewClient(allowedPath).Generations(context.Background())
	assert.NoError(t, err)
}

// The sidecar's log names kinds, generations and public digests only.
func TestServer_LogCarriesNoKeyMaterial(t *testing.T) {
	f := newFixture(t, 1)
	var mu sync.Mutex
	var lines []string
	log := funcr.New(func(prefix, args string) {
		mu.Lock()
		lines = append(lines, prefix+" "+args)
		mu.Unlock()
	}, funcr.Options{})
	path := serveDeclared(t, ServerConfig{Backend: f.backend(t), Logger: log, Now: f.clock.now}, 1)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	pub := pkixOf(t, key)
	resp, err := NewClient(path).CertifyGrantKey(context.Background(), 1, pub)
	require.NoError(t, err)
	mu.Lock()
	defer mu.Unlock()
	require.NotEmpty(t, lines)
	all := strings.Join(lines, "\n")
	assert.Contains(t, all, "certify_grant_key")
	for _, secret := range [][]byte{pub, resp.Leaf} {
		b, _ := json.Marshal(secret) // base64, as a log encoder would render bytes
		assert.NotContains(t, all, strings.Trim(string(b), `"`))
	}
	assert.NotContains(t, all, "PRIVATE")
}

// ListenUnix replaces a stale socket and refuses to remove anything else.
func TestListenUnix(t *testing.T) {
	path := shortSocket(t)
	l, err := ListenUnix(path)
	require.NoError(t, err)
	fi, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o660), fi.Mode().Perm())
	_ = l.Close()
	// A leftover socket file (Close removes it; recreate one).
	l2, err := net.Listen("unix", path)
	require.NoError(t, err)
	if ul, ok := l2.(*net.UnixListener); ok {
		ul.SetUnlinkOnClose(false)
	}
	_ = l2.Close()
	l3, err := ListenUnix(path)
	require.NoError(t, err)
	_ = l3.Close()
	regular := filepath.Join(filepath.Dir(path), "file")
	require.NoError(t, os.WriteFile(regular, nil, 0o600))
	_, err = ListenUnix(regular)
	assert.Error(t, err)
}

// The manager holds no grant key until its loop runs, signs with the key
// the sidecar certified, and its grants verify at an agent.
func TestSigner_ObtainsAndSigns(t *testing.T) {
	f := newFixture(t, 1, 2)
	path := serve(t, ServerConfig{Backend: f.backend(t), Now: f.clock.now})
	s := newSignerFor(t, path, f.clock)
	assert.Equal(t, uint64(2), s.AuthorityGeneration(), "the highest certified generation")
	assert.Equal(t, f.installID, s.InstallID())
	assert.True(t, s.Anchor().Equal(f.anchor.Cert))
	assert.True(t, s.NeedLeaderElection())

	_, err := s.Sign(context.Background(), []byte("body"), f.clock.now().Add(time.Minute))
	assert.ErrorIs(t, err, ErrNoGrantKey)

	wait, err := s.Round(context.Background())
	require.NoError(t, err)
	assert.Equal(t, checkInterval, wait)
	require.True(t, s.HasGrantKey())
	require.NoError(t, verifyWith(t, s, f.anchor.Cert, f.installID, 2, f.clock.now()))
	// An agent whose minimum is above the signer's generation refuses.
	assert.Error(t, verifyWith(t, s, f.anchor.Cert, f.installID, 3, f.clock.now()))
	// A grant valid past the key's leaf is refused at signing.
	_, err = s.Sign(context.Background(), []byte("body"), f.clock.now().Add(2*time.Hour))
	assert.Error(t, err)
}

// The grant key is replaced once it is 30 minutes old, not before.
func TestSigner_RenewsAtHalfLife(t *testing.T) {
	f := newFixture(t, 1)
	path := serve(t, ServerConfig{Backend: f.backend(t), Now: f.clock.now})
	s := newSignerFor(t, path, f.clock)
	_, err := s.Round(context.Background())
	require.NoError(t, err)
	first := s.current.leaf
	f.clock.add(GrantKeyRenewAfter - time.Second)
	wait, err := s.Round(context.Background())
	require.NoError(t, err)
	assert.Equal(t, time.Second, wait)
	assert.True(t, s.current.leaf.Equal(first), "renewed early")
	f.clock.add(time.Second)
	_, err = s.Round(context.Background())
	require.NoError(t, err)
	assert.False(t, s.current.leaf.Equal(first), "not renewed at 30 minutes")
	require.NoError(t, verifyWith(t, s, f.anchor.Cert, f.installID, 1, f.clock.now()))
}

// A failing preflight drops the grant key: the manager stops signing.
func TestSigner_PreflightRefusalDropsTheKey(t *testing.T) {
	f := newFixture(t, 1)
	path := serve(t, ServerConfig{Backend: f.backend(t), Now: f.clock.now})
	s := newSignerFor(t, path, f.clock)
	var fail bool
	s.SetPreflight(func(context.Context) error {
		if fail {
			return errors.New("the manager may read the custody key Secret")
		}
		return nil
	})
	_, err := s.Round(context.Background())
	require.NoError(t, err)
	require.True(t, s.HasGrantKey())
	fail = true
	_, err = s.Round(context.Background())
	require.Error(t, err)
	assert.False(t, s.HasGrantKey())
	_, err = s.Sign(context.Background(), []byte("body"), f.clock.now().Add(time.Minute))
	assert.ErrorIs(t, err, ErrNoGrantKey)
}

// Start obtains the key and forgets it when stopped.
func TestSigner_StartAndStop(t *testing.T) {
	f := newFixture(t, 1)
	path := serve(t, ServerConfig{Backend: f.backend(t), Now: f.clock.now})
	s := newSignerFor(t, path, f.clock)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Start(ctx) }()
	require.Eventually(t, s.HasGrantKey, 5*time.Second, 10*time.Millisecond)
	cancel()
	require.NoError(t, <-done)
	assert.False(t, s.HasGrantKey())
}

// fakeSidecar answers the generations and chain calls from b and the
// certify call with mint's leaf.
func fakeSidecar(b *SecretBackend, mint func(req CertifyRequest) []byte) http.Handler {
	real, _ := NewServer(ServerConfig{Backend: b, AllowAnyPeer: true})
	mux := http.NewServeMux()
	mux.Handle(PathGenerations, real.Handler())
	mux.Handle(PathChain, real.Handler())
	mux.HandleFunc(PathGrantKeys, func(w http.ResponseWriter, r *http.Request) {
		var req CertifyRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		iss, _, _ := b.Issuer(req.Generation)
		reply(w, CertifyResponse{Leaf: mint(req), Issuer: iss.Raw})
	})
	return mux
}

// The manager refuses a certified leaf an agent would refuse, or one that
// does not carry its key.
func TestSigner_RefusesABadCertification(t *testing.T) {
	f := newFixture(t, 1, 2)
	b := f.backend(t)
	leafFor := func(pub any, g uint64, notBefore, notAfter time.Time, uris []*url.URL) []byte {
		iss, key, _ := b.Issuer(1)
		if g == 2 {
			iss, key, _ = b.Issuer(2)
		}
		serial, err := newSerial()
		require.NoError(t, err)
		der, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{SerialNumber: serial, Subject: pkix.Name{CommonName: "x"},
			NotBefore: notBefore, NotAfter: notAfter, KeyUsage: x509.KeyUsageDigitalSignature, BasicConstraintsValid: true,
			URIs: uris}, iss, pub, key)
		require.NoError(t, err)
		return der
	}
	g2Leaf, err := grantverify.GrantLeafURI(testTD, f.installID, 2)
	require.NoError(t, err)
	g1Leaf, err := grantverify.GrantLeafURI(testTD, f.installID, 1)
	require.NoError(t, err)
	now := f.clock.now()
	cases := map[string]func(req CertifyRequest) []byte{
		"another key": func(CertifyRequest) []byte {
			other, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
			require.NoError(t, err)
			return leafFor(&other.PublicKey, 2, now.Add(-time.Minute), now.Add(time.Hour), []*url.URL{g2Leaf})
		},
		"two hours": func(req CertifyRequest) []byte {
			pub, err := x509.ParsePKIXPublicKey(req.PublicKey)
			require.NoError(t, err)
			return leafFor(pub, 2, now.Add(-time.Minute), now.Add(2*time.Hour), []*url.URL{g2Leaf})
		},
		"too short for the next renewal": func(req CertifyRequest) []byte {
			pub, err := x509.ParsePKIXPublicKey(req.PublicKey)
			require.NoError(t, err)
			return leafFor(pub, 2, now.Add(-time.Minute), now.Add(10*time.Minute), []*url.URL{g2Leaf})
		},
		"another generation": func(req CertifyRequest) []byte {
			pub, err := x509.ParsePKIXPublicKey(req.PublicKey)
			require.NoError(t, err)
			return leafFor(pub, 1, now.Add(-time.Minute), now.Add(time.Hour), []*url.URL{g1Leaf})
		},
		"no authority name": func(req CertifyRequest) []byte {
			pub, err := x509.ParsePKIXPublicKey(req.PublicKey)
			require.NoError(t, err)
			return leafFor(pub, 2, now.Add(-time.Minute), now.Add(time.Hour), nil)
		},
	}
	for name, mint := range cases {
		t.Run(name, func(t *testing.T) {
			path := serveHandler(t, fakeSidecar(b, mint))
			s := newSignerFor(t, path, f.clock)
			_, err := s.Round(context.Background())
			require.Error(t, err)
			assert.False(t, s.HasGrantKey())
		})
	}
}

// Load needs its three flags together and builds a signer once the sidecar
// answers.
func TestLoad(t *testing.T) {
	s, _, err := Load(context.Background(), Flags{}, logr.Discard())
	require.NoError(t, err)
	assert.Nil(t, s)
	_, _, err = Load(context.Background(), Flags{Socket: "/x"}, logr.Discard())
	assert.Error(t, err)

	f := newFixture(t, 1)
	path := serve(t, ServerConfig{Backend: f.backend(t)})
	keyFile := filepath.Join(t.TempDir(), "intent")
	require.NoError(t, os.WriteFile(keyFile, []byte(strings.Repeat("ab", 32)+"\n"), 0o400))
	_, _, err = Load(context.Background(), Flags{Socket: path, KeySecret: "bad", IntentKeyFile: keyFile}, logr.Discard())
	assert.Error(t, err)
	s, ref, err := Load(context.Background(), Flags{Socket: path, KeySecret: "vr-system/custody", IntentKeyFile: keyFile}, logr.Discard())
	require.NoError(t, err)
	require.NotNil(t, s)
	assert.Equal(t, SecretRef{Namespace: "vr-system", Name: "custody"}, ref)
	assert.NotNil(t, operation.IntentAuthenticatorOf(s))

	// A sidecar that never answers: Load gives up when ctx ends.
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_, _, err = Load(ctx, Flags{Socket: shortSocket(t), KeySecret: "a/b", IntentKeyFile: keyFile}, logr.Discard())
	assert.Error(t, err)
}

func TestReadIntentKeyFile(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string, mode os.FileMode) string {
		p := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(p, []byte(content), mode))
		return p
	}
	k, err := ReadIntentKeyFile(write("ok", strings.Repeat("0f", 32), 0o440))
	require.NoError(t, err)
	assert.Len(t, k, 32)
	for name, p := range map[string]string{
		"short":          write("short", strings.Repeat("0f", 31), 0o400),
		"upper case":     write("upper", strings.Repeat("0F", 32), 0o400),
		"not hex":        write("nothex", strings.Repeat("zz", 32), 0o400),
		"world readable": write("world", strings.Repeat("0f", 32), 0o444),
		"missing":        filepath.Join(dir, "none"),
	} {
		_, err := ReadIntentKeyFile(p)
		assert.Error(t, err, name)
		if err != nil {
			assert.NotContains(t, err.Error(), "0f0f", name)
		}
	}
}

// The peer user check is on unless explicitly opted out of.
func TestServer_PeerUserRequired(t *testing.T) {
	f := newFixture(t, 1)
	b := f.backend(t)
	_, err := NewServer(ServerConfig{Backend: b})
	assert.Error(t, err, "no allowed peer user and no opt-out")
	me := uint32(0)
	_, err = NewServer(ServerConfig{Backend: b, AllowedPeerUID: &me, AllowAnyPeer: true})
	assert.Error(t, err, "both")
	_, err = NewServer(ServerConfig{Backend: b, AllowAnyPeer: true})
	assert.NoError(t, err)
}

// A preflight that never answers (a hung access review) refuses once the
// round's call timeout passes: the grant key is dropped.
func TestSigner_HungPreflightDropsTheKey(t *testing.T) {
	f := newFixture(t, 1)
	path := serve(t, ServerConfig{Backend: f.backend(t), Now: f.clock.now})
	s, err := NewSigner(context.Background(), SignerConfig{Client: NewClient(path), IntentAuth: testIntentAuth(t),
		Now: f.clock.now, CallTimeout: 100 * time.Millisecond})
	require.NoError(t, err)
	_, err = s.Round(context.Background())
	require.NoError(t, err)
	require.True(t, s.HasGrantKey())
	s.SetPreflight(func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	})
	done := make(chan error, 1)
	go func() {
		_, err := s.Round(context.Background())
		done <- err
	}()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.DeadlineExceeded)
	case <-time.After(5 * time.Second):
		t.Fatal("the round hangs on the preflight")
	}
	assert.False(t, s.HasGrantKey())
	_, err = s.Sign(context.Background(), []byte("body"), f.clock.now().Add(time.Minute))
	assert.ErrorIs(t, err, ErrNoGrantKey)
}

// A sidecar that never answers a certification refuses within the call
// timeout.
func TestSigner_HungSidecarTimesOut(t *testing.T) {
	f := newFixture(t, 1)
	b := f.backend(t)
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	path := serveHandler(t, fakeSidecar(b, func(CertifyRequest) []byte {
		<-release
		return nil
	}))
	s, err := NewSigner(context.Background(), SignerConfig{Client: NewClient(path), IntentAuth: testIntentAuth(t),
		Now: f.clock.now, CallTimeout: 100 * time.Millisecond})
	require.NoError(t, err)
	start := time.Now()
	_, err = s.Round(context.Background())
	require.Error(t, err)
	assert.Less(t, time.Since(start), 5*time.Second)
	assert.False(t, s.HasGrantKey())
}
