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
	"crypto"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/go-logr/logr"

	"github.com/projectbeskar/virtrigaud/internal/operation"
	"github.com/projectbeskar/virtrigaud/internal/operation/grantverify"
)

// Backend holds the authority's issuer keys for the sidecar. The
// Secret-minimum backend (SecretBackend) is the only one so far.
type Backend interface {
	// Anchor is the authority anchor certificate.
	Anchor() *x509.Certificate
	// TrustDomain is the trust domain every issuer names.
	TrustDomain() string
	// InstallID is the install_id every issuer names.
	InstallID() []byte
	// Generations are the certified generations, ascending.
	Generations() []uint64
	// Issuer is generation g's issuer certificate and signer.
	Issuer(g uint64) (*x509.Certificate, crypto.Signer, bool)
}

// Compile-time assertion that SecretBackend is a Backend.
var _ Backend = (*SecretBackend)(nil)

// Rate limit of grant-key certifications. A leader asks about twice an hour;
// the burst absorbs restarts and leader changes.
const (
	// certifyBurst is the number of certifications allowed at once.
	certifyBurst = 10
	// certifyRefill is the interval at which one more is allowed.
	certifyRefill = time.Minute
)

// Rate limit of record signatures: a manager signs a record per acquisition,
// revocation, retirement and checkpoint, a burst of them at a term's start
// (one or two per fencing Provider).
const (
	// recordBurst is the number of record signatures allowed at once.
	recordBurst = 200
	// recordRefill is the interval at which one more is allowed.
	recordRefill = 500 * time.Millisecond
)

// ServerConfig configures a Server.
type ServerConfig struct {
	// Backend holds the issuer keys. Required.
	Backend Backend
	// AllowedPeerUID, when not nil, is the only Unix user that may connect
	// (Linux only: other platforms refuse to serve with it set). It is
	// required unless AllowAnyPeer is set.
	AllowedPeerUID *uint32
	// AllowAnyPeer is the explicit opt-out of the peer user check: every
	// user the socket's mode admits may connect. NewServer refuses a config
	// with neither AllowedPeerUID nor AllowAnyPeer, or with both.
	AllowAnyPeer bool
	// Logger receives one line per call: its kind, generation and public
	// digests, never key material or request bytes.
	Logger logr.Logger
	// Now is the sidecar's clock; nil means time.Now.
	Now func() time.Time
	// Reload, when set, loads the backend again (the Secret-minimum
	// directory read anew, after the ceremony principal added a
	// generation's issuer); the manager asks for it (PathReload). Nil: a
	// reload is refused.
	Reload func() (Backend, error)
}

// Server is the authority signer sidecar. It serves on a Unix socket only.
type Server struct {
	cfg ServerConfig
	now func() time.Time

	// backendMu guards backend, which a reload replaces.
	backendMu sync.RWMutex
	backend   Backend

	mu     sync.Mutex
	tokens float64
	last   time.Time
	// recordTokens and recordLast are the record signatures' bucket.
	recordTokens float64
	recordLast   time.Time
	// reloadTokens and reloadLast are the reloads' bucket.
	reloadTokens float64
	reloadLast   time.Time
	// decl is what the manager declared.
	decl declaration
}

// NewServer returns a sidecar server for cfg.
func NewServer(cfg ServerConfig) (*Server, error) {
	if cfg.Backend == nil {
		return nil, errors.New("authority signer: no backend")
	}
	if cfg.AllowedPeerUID != nil && cfg.AllowAnyPeer {
		return nil, errors.New("authority signer: an allowed peer user and allow-any-peer are exclusive")
	}
	if cfg.AllowedPeerUID == nil && !cfg.AllowAnyPeer && !mutationOff(guardPeerUIDRequired) {
		return nil, errors.New("authority signer: no allowed peer user; name the manager's user, or opt out of the check explicitly")
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	t := now()
	return &Server{cfg: cfg, now: now, backend: cfg.Backend, tokens: certifyBurst, last: t, recordTokens: recordBurst,
		recordLast: t}, nil
}

// currentBackend is the backend in use.
func (s *Server) currentBackend() Backend {
	s.backendMu.RLock()
	defer s.backendMu.RUnlock()
	return s.backend
}

// reload loads the backend again and puts it in use when it names the same
// anchor, trust domain and install and still holds every generation the
// current one holds (a reload adds generations, never removes one).
func (s *Server) reload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		refuse(w, http.StatusMethodNotAllowed, "POST only")
		return
	}
	if s.cfg.Reload == nil {
		refuse(w, http.StatusNotFound, "this authority signer cannot reload its keys")
		return
	}
	if !s.allowReload() {
		refuse(w, http.StatusTooManyRequests, "rate limited")
		return
	}
	next, err := s.cfg.Reload()
	if err != nil {
		s.cfg.Logger.Info("Reload refused: the keys do not load", "kind", "reload", "reason", err.Error())
		refuse(w, http.StatusConflict, "the keys do not load")
		return
	}
	s.backendMu.Lock()
	defer s.backendMu.Unlock()
	cur := s.backend
	same := next.Anchor().Equal(cur.Anchor()) && next.TrustDomain() == cur.TrustDomain() &&
		string(next.InstallID()) == string(cur.InstallID())
	// Every generation held stays, with the very same issuer certificate:
	// a reload adds generations, it never replaces one.
	kept := true
	for _, g := range cur.Generations() {
		c, _, _ := cur.Issuer(g)
		n, _, ok := next.Issuer(g)
		kept = kept && ok && c != nil && n != nil && c.Equal(n)
	}
	if (!same || !kept) && !mutationOff(guardReloadSameAuthority) {
		s.cfg.Logger.Info("Reload refused: the keys name another authority or lost a generation", "kind", "reload")
		refuse(w, http.StatusConflict, "the reloaded keys name another authority or lack a generation the signer holds")
		return
	}
	s.backend = next
	s.cfg.Logger.Info("Keys reloaded", "kind", "reload", "generations", next.Generations())
	reply(w, GenerationsResponse{TrustDomain: next.TrustDomain(), InstallID: next.InstallID(), Generations: next.Generations()})
}

// Handler returns the sidecar's HTTP handler.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc(PathGrantKeys, s.certify)
	mux.HandleFunc(PathGenerations, s.generations)
	mux.HandleFunc(PathChain, s.chain)
	mux.HandleFunc(PathAuthorityRecords, s.signRecord)
	mux.HandleFunc(PathReload, s.reload)
	mux.HandleFunc(PathDeclare, s.declare)
	return mux
}

// ListenUnix listens on the Unix socket at path, removing a stale socket
// there first (but refusing to remove anything else), and makes it
// connectable by its owner and group only (mode 0660).
func ListenUnix(path string) (net.Listener, error) {
	if fi, err := os.Lstat(path); err == nil {
		if fi.Mode().Type() != fs.ModeSocket {
			return nil, fmt.Errorf("authority signer: %s exists and is not a socket", path)
		}
		if err := os.Remove(path); err != nil {
			return nil, fmt.Errorf("authority signer: remove the stale socket: %w", err)
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("authority signer: stat %s: %w", path, err)
	}
	l, err := net.Listen("unix", path)
	if err != nil {
		return nil, fmt.Errorf("authority signer: listen: %w", err)
	}
	if err := os.Chmod(path, 0o660); err != nil {
		_ = l.Close()
		return nil, fmt.Errorf("authority signer: chmod the socket: %w", err)
	}
	return l, nil
}

// Serve serves on l until ctx is done. With AllowedPeerUID set, every
// connection from another user is closed before a byte is read.
func (s *Server) Serve(ctx context.Context, l net.Listener) error {
	if s.cfg.AllowedPeerUID != nil {
		pl, err := newPeerListener(l, *s.cfg.AllowedPeerUID, s.cfg.Logger)
		if err != nil {
			return err
		}
		l = pl
	}
	srv := &http.Server{Handler: s.Handler(), ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second,
		WriteTimeout: 30 * time.Second, IdleTimeout: time.Minute, MaxHeaderBytes: 8 << 10}
	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(l) }()
	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
		<-errc
		return nil
	case err := <-errc:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return fmt.Errorf("authority signer: serve: %w", err)
	}
}

// allow takes one certification token, refilled at certifyRefill up to
// certifyBurst.
func (s *Server) allow() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if elapsed := now.Sub(s.last); elapsed > 0 {
		s.tokens = min(certifyBurst, s.tokens+float64(elapsed)/float64(certifyRefill))
	}
	s.last = now
	if s.tokens < 1 {
		return false
	}
	s.tokens--
	return true
}

// refuse writes a refusal with status code and a short reason.
func refuse(w http.ResponseWriter, code int, reason string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(errorResponse{Error: reason})
}

// reply writes v as JSON.
func reply(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// certify certifies a grant key: the validity comes from the sidecar's
// clock (GrantKeyBackdate before now to GrantKeyLifetime after), never from
// the request.
func (s *Server) certify(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		refuse(w, http.StatusMethodNotAllowed, "POST only")
		return
	}
	var req CertifyRequest
	dec := json.NewDecoder(io.LimitReader(r.Body, maxRequestBytes))
	if !mutationOff(guardUnknownRequestField) {
		dec.DisallowUnknownFields()
	}
	if err := dec.Decode(&req); err != nil || dec.More() {
		refuse(w, http.StatusBadRequest, "the request is not a certify request (unknown fields, such as a validity, are refused)")
		return
	}
	pubAny, err := x509.ParsePKIXPublicKey(req.PublicKey)
	if err != nil {
		refuse(w, http.StatusBadRequest, "the public key does not parse")
		return
	}
	pub, ok := pubAny.(*ecdsa.PublicKey)
	if !mutationOff(guardKeyCurve) && (!ok || !isP256(pub)) {
		refuse(w, http.StatusBadRequest, "the public key is not an ECDSA P-256 key")
		return
	}
	if d := s.declared(); (!d.set || req.Generation != d.grants) && !mutationOff(guardCertifyDeclaredOnly) {
		reason := "grant keys are certified only under the declared grant generation"
		if !d.set {
			reason = errNotDeclared
		}
		refuse(w, http.StatusConflict, reason)
		return
	}
	backend := s.currentBackend()
	issuerCert, issuerKey, ok := backend.Issuer(req.Generation)
	if !ok {
		refuse(w, http.StatusNotFound, "no certified issuer for that generation")
		return
	}
	if !s.allow() {
		s.cfg.Logger.Info("Grant-key certification refused: rate limit", "kind", "certify_grant_key", "generation", req.Generation)
		refuse(w, http.StatusTooManyRequests, "rate limited")
		return
	}
	now := s.now()
	notBefore, notAfter := now.Add(-GrantKeyBackdate), now.Add(GrantKeyLifetime)
	if notAfter.After(issuerCert.NotAfter) || notBefore.Before(issuerCert.NotBefore) {
		refuse(w, http.StatusConflict, "the generation's issuer does not cover a new grant key's validity")
		return
	}
	leafURI, err := grantverify.GrantLeafURI(backend.TrustDomain(), backend.InstallID(), req.Generation)
	if err != nil {
		refuse(w, http.StatusInternalServerError, "the grant key cannot be named")
		return
	}
	serial, err := newSerial()
	if err != nil {
		refuse(w, http.StatusInternalServerError, "no serial number")
		return
	}
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{Organization: []string{"VirtRigaud operation grants"}, CommonName: "virtrigaud-grant-key-g" + strconv.FormatUint(req.Generation, 10)},
		NotBefore:             notBefore,
		NotAfter:              notAfter,
		KeyUsage:              x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		URIs:                  []*url.URL{leafURI},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, issuerCert, pubAny, issuerKey)
	if err != nil {
		refuse(w, http.StatusInternalServerError, "the grant key cannot be certified")
		return
	}
	s.cfg.Logger.Info("Grant key certified", "kind", "certify_grant_key", "generation", req.Generation,
		"leafDigest", digest(der), "publicKeyDigest", digest(req.PublicKey), "notAfter", notAfter.UTC())
	reply(w, CertifyResponse{Leaf: der, Issuer: issuerCert.Raw})
}

// allowRecord takes one record-signature token, refilled at recordRefill up
// to recordBurst.
func (s *Server) allowRecord() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if elapsed := now.Sub(s.recordLast); elapsed > 0 {
		s.recordTokens = min(recordBurst, s.recordTokens+float64(elapsed)/float64(recordRefill))
	}
	s.recordLast = now
	if s.recordTokens < 1 {
		return false
	}
	s.recordTokens--
	return true
}

// signRecord signs an external authority log record with generation g's
// issuer key: only an input that is the frame of a well-formed record of
// this install at g (the record role), so the key signs nothing else
// through this path.
func (s *Server) signRecord(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		refuse(w, http.StatusMethodNotAllowed, "POST only")
		return
	}
	var req RecordSignRequest
	dec := json.NewDecoder(io.LimitReader(r.Body, maxRecordRequestBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil || dec.More() {
		refuse(w, http.StatusBadRequest, "the request is not a record signing request")
		return
	}
	backend := s.currentBackend()
	if d := s.declared(); !recordAllowed(d, req.Generation, req.Input) && !mutationOff(guardRecordCurrentGeneration) {
		// Records are signed only at the generation the manager declared
		// (and the ceremony's own records at a declared next one): an
		// older generation's issuer key signs no record, since a record
		// of an older generation could otherwise rewrite history, and an
		// issuer merely held (not declared) signs nothing.
		reason := "records are signed only at the declared record generation"
		if !d.set {
			reason = errNotDeclared
		}
		refuse(w, http.StatusConflict, reason)
		return
	}
	issuerCert, issuerKey, ok := backend.Issuer(req.Generation)
	if !ok {
		refuse(w, http.StatusNotFound, "no certified issuer for that generation")
		return
	}
	if err := operation.CheckAuthorityRecordInput(req.Input, backend.InstallID(), req.Generation); err != nil &&
		!mutationOff(guardRecordInputShape) {
		refuse(w, http.StatusBadRequest, "the input is not an authority log record of this install and generation")
		return
	}
	pub, ok := issuerCert.PublicKey.(*ecdsa.PublicKey)
	if !ok {
		refuse(w, http.StatusInternalServerError, "the issuer key is not an ECDSA key")
		return
	}
	if !s.allowRecord() {
		s.cfg.Logger.Info("Record signature refused: rate limit", "kind", "sign_authority_record", "generation", req.Generation)
		refuse(w, http.StatusTooManyRequests, "rate limited")
		return
	}
	d := sha256.Sum256(req.Input)
	sig, err := issuerKey.Sign(rand.Reader, d[:], crypto.SHA256)
	if err == nil {
		sig, err = grantverify.NormalizeLowS(sig, pub.Curve)
	}
	if err != nil {
		refuse(w, http.StatusInternalServerError, "the record cannot be signed")
		return
	}
	s.cfg.Logger.Info("Authority record signed", "kind", "sign_authority_record", "generation", req.Generation,
		"inputDigest", digest(req.Input))
	reply(w, RecordSignResponse{Signature: sig, Issuer: issuerCert.Raw})
}

// generations lists the certified generations.
func (s *Server) generations(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		refuse(w, http.StatusMethodNotAllowed, "GET only")
		return
	}
	b := s.currentBackend()
	reply(w, GenerationsResponse{TrustDomain: b.TrustDomain(), InstallID: b.InstallID(), Generations: b.Generations()})
}

// chain returns a generation's issuer and the anchor.
func (s *Server) chain(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		refuse(w, http.StatusMethodNotAllowed, "GET only")
		return
	}
	g, err := strconv.ParseUint(r.URL.Query().Get(QueryGeneration), 10, 64)
	if err != nil {
		refuse(w, http.StatusBadRequest, "no generation")
		return
	}
	b := s.currentBackend()
	cert, _, ok := b.Issuer(g)
	if !ok {
		refuse(w, http.StatusNotFound, "no certified issuer for that generation")
		return
	}
	reply(w, ChainResponse{Issuer: cert.Raw, Anchor: b.Anchor().Raw})
}

// digest is a short public fingerprint of b for logs.
func digest(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:8])
}
