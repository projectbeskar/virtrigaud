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
	"crypto/sha256"
	"crypto/x509"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"

	"github.com/projectbeskar/virtrigaud/internal/operation"
	"github.com/projectbeskar/virtrigaud/internal/operation/grantverify"
)

// ErrNoGrantKey is returned by Signer.Sign while the manager holds no
// certified grant key: it is not the leader, the sidecar has not certified
// one yet, or the custody preflight refuses.
var ErrNoGrantKey = errors.New("no certified grant key (this manager is not the leader, the authority signer has not " +
	"certified one yet, or the custody preflight refuses)")

// Timing of the grant-key loop.
const (
	// checkInterval is the longest wait between two rounds of the loop (the
	// preflight runs every round).
	checkInterval = 5 * time.Minute
	// retryMin and retryMax bound the back-off after a failed round.
	retryMin = 10 * time.Second
	retryMax = 2 * time.Minute
	// RoundCallTimeout bounds each call of a round: the preflight and the
	// sidecar's certification. A preflight that does not answer in time
	// refuses, so a hung access review drops the grant key instead of
	// leaving the leader signing with it.
	RoundCallTimeout = 30 * time.Second
)

// SignerConfig configures a Signer.
type SignerConfig struct {
	// Client calls the sidecar. Required.
	Client *Client
	// IntentAuth authenticates operation intents. Required: the manager
	// holds no long-lived key of the authority, so the intent MAC key is
	// its own.
	IntentAuth operation.IntentAuthenticator
	// Preflight, when not nil, runs before every round of the grant-key
	// loop; while it fails the signer drops its grant key and refuses to
	// sign. The manager passes its check that it cannot read the custody
	// key Secret.
	Preflight func(context.Context) error
	// Logger receives the loop's lines (generations and public digests
	// only).
	Logger logr.Logger
	// Now is the signer's clock; nil means time.Now.
	Now func() time.Time
	// CallTimeout replaces RoundCallTimeout when not 0 (tests).
	CallTimeout time.Duration
}

// grantKey is a certified grant key and its chain.
type grantKey struct {
	key      *ecdsa.PrivateKey
	leaf     *x509.Certificate
	issuer   *x509.Certificate
	obtained time.Time
	// generation is the generation it was certified under.
	generation uint64
}

// Signer is the manager's operation-grant signer under custody: it holds a
// grant key in memory that the authority signer sidecar certified, under the
// issuer of one authority generation, for one hour. It obtains the key only
// once started (Start, which a controller-runtime manager runs on the
// leader only) and replaces it every GrantKeyRenewAfter; it forgets it when
// stopped. Sign refuses (ErrNoGrantKey) while it holds none. It is safe for
// concurrent use.
type Signer struct {
	cfg         SignerConfig
	now         func() time.Time
	anchor      *x509.Certificate
	anchors     *x509.CertPool
	trustDomain string
	installID   []byte

	mu sync.Mutex
	// generation is the generation whose issuer certifies the grant keys,
	// and recordGen the one whose issuer signs authority log records; a
	// restore ceremony moves the record generation first (its records
	// are written before any grant at the new generation) and the grant
	// generation last.
	generation uint64
	recordGen  uint64
	// nextGen, when not 0, is a prepared next generation: the ceremony's
	// own records (restore records, their checkpoints, generation
	// advances) are signed at it while every other record stays at
	// recordGen.
	nextGen uint64
	current *grantKey
	// isDeclared reports that the generations were declared to the
	// authority signer.
	isDeclared bool
	// grantGate, when set, refuses a grant generation (an open generation
	// batch at or below it): no grant key is moved to it or used at it.
	grantGate func(g uint64) error
}

// SetGrantGate makes the signer ask gate before it moves its grant key to a
// generation and before every signature: a refused generation is neither
// moved to nor signed at (the fencing authority refuses a generation at or
// above an open generation batch's until the batch is closed).
func (s *Signer) SetGrantGate(gate func(g uint64) error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.grantGate = gate
}

// checkGrantGate asks the grant gate about generation g.
func (s *Signer) checkGrantGate(g uint64) error {
	s.mu.Lock()
	gate := s.grantGate
	s.mu.Unlock()
	if gate == nil || mutationOff(guardGrantGate) {
		return nil
	}
	if err := gate(g); err != nil {
		return fmt.Errorf("custody signer: grants at generation %d: %w", g, err)
	}
	return nil
}

// Compile-time assertions: a Signer signs grants, authenticates intents and
// names its grant anchor.
var (
	_ operation.Signer                    = (*Signer)(nil)
	_ operation.IntentAuthenticatorSource = (*Signer)(nil)
)

// NewSigner asks the sidecar for its certified generations, takes the
// highest, and pins that generation's anchor after checking that its issuer
// verifies to it and names the sidecar's installation and trust domain. It
// obtains no grant key (Start does).
func NewSigner(ctx context.Context, cfg SignerConfig) (*Signer, error) {
	if cfg.Client == nil {
		return nil, errors.New("custody signer: no authority signer client")
	}
	if cfg.IntentAuth == nil {
		return nil, errors.New("custody signer: no operation-intent authenticator")
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	gens, err := cfg.Client.Generations(ctx)
	if err != nil {
		return nil, fmt.Errorf("custody signer: %w", err)
	}
	if len(gens.Generations) == 0 {
		return nil, errors.New("custody signer: the authority signer holds no certified generation")
	}
	g := gens.Generations[len(gens.Generations)-1]
	chain, err := cfg.Client.Chain(ctx, g)
	if err != nil {
		return nil, fmt.Errorf("custody signer: %w", err)
	}
	anchor, err := x509.ParseCertificate(chain.Anchor)
	if err != nil || !anchor.IsCA || !isP256(anchor.PublicKey) {
		return nil, errors.New("custody signer: the anchor is not a CA certificate with an ECDSA P-256 key")
	}
	issuer, err := x509.ParseCertificate(chain.Issuer)
	if err != nil {
		return nil, errors.New("custody signer: the issuer does not parse")
	}
	pool := x509.NewCertPool()
	pool.AddCert(anchor)
	s := &Signer{cfg: cfg, now: now, anchor: anchor, anchors: pool, trustDomain: gens.TrustDomain,
		installID: append([]byte(nil), gens.InstallID...), generation: g, recordGen: g}
	if err := s.checkIssuer(issuer, g, now()); err != nil {
		return nil, fmt.Errorf("custody signer: generation %d: %w", g, err)
	}
	return s, nil
}

// grantGen is the generation whose issuer certifies grant keys.
func (s *Signer) grantGen() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.generation
}

// RecordGeneration is the generation whose issuer signs authority log
// records.
func (s *Signer) RecordGeneration() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.recordGen
}

// ErrGenerationNotHeld reports a generation the authority signer does not
// hold, even after reloading its keys.
var ErrGenerationNotHeld = errors.New("the authority signer holds no issuer of that generation")

// IssuerCertificate returns generation g's issuer certificate as the
// authority signer holds it, asking the signer to reload its keys first
// when it does not hold g yet (the ceremony principal just added it). The
// issuer must verify to the pinned anchor and name generation g of this
// signer's authority.
func (s *Signer) IssuerCertificate(ctx context.Context, g uint64) (*x509.Certificate, error) {
	cctx, cancel := s.callContext(ctx)
	defer cancel()
	gens, err := s.cfg.Client.Generations(cctx)
	if err != nil {
		return nil, fmt.Errorf("custody signer: %w", err)
	}
	if !slices.Contains(gens.Generations, g) {
		if gens, err = s.cfg.Client.Reload(cctx); err != nil {
			return nil, fmt.Errorf("custody signer: reload the issuer keys: %w", err)
		}
		if !slices.Contains(gens.Generations, g) {
			return nil, fmt.Errorf("custody signer: generation %d: %w", g, ErrGenerationNotHeld)
		}
	}
	chain, err := s.cfg.Client.Chain(cctx, g)
	if err != nil {
		return nil, fmt.Errorf("custody signer: %w", err)
	}
	issuer, err := x509.ParseCertificate(chain.Issuer)
	if err != nil {
		return nil, fmt.Errorf("custody signer: generation %d's issuer does not parse", g)
	}
	if !mutationOff(guardLoadIssuerChecked) {
		anchor, err := x509.ParseCertificate(chain.Anchor)
		if err != nil || !anchor.Equal(s.anchor) {
			return nil, fmt.Errorf("custody signer: generation %d comes with another anchor", g)
		}
		if err := s.checkIssuer(issuer, g, s.now()); err != nil {
			return nil, fmt.Errorf("custody signer: generation %d: %w", g, err)
		}
	}
	return issuer, nil
}

// UseRecordGeneration makes authority log records signed by generation g's
// issuer (loaded and checked as IssuerCertificate does), ending a prepared
// next generation.
func (s *Signer) UseRecordGeneration(ctx context.Context, g uint64) error {
	if _, err := s.IssuerCertificate(ctx, g); err != nil {
		return err
	}
	s.mu.Lock()
	s.recordGen, s.nextGen = g, 0
	s.mu.Unlock()
	return s.declare(ctx)
}

// PrepareRecordGeneration lets the ceremony's own records be signed at
// generation g (above the record generation) while every other record stays
// at the record generation; the authority signer is told, and signs at g
// only those kinds.
func (s *Signer) PrepareRecordGeneration(ctx context.Context, g uint64) error {
	if g <= s.RecordGeneration() {
		return fmt.Errorf("custody signer: generation %d is not above the record generation", g)
	}
	if _, err := s.IssuerCertificate(ctx, g); err != nil {
		return err
	}
	s.mu.Lock()
	s.nextGen = g
	s.mu.Unlock()
	return s.declare(ctx)
}

// SignsRecordsAt reports whether the signer signs authority log records at
// generation g: the record generation, or a prepared next one.
func (s *Signer) SignsRecordsAt(g uint64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return g == s.recordGen || (s.nextGen != 0 && g == s.nextGen)
}

// UseGrantGeneration moves grant keys to generation g: the current grant
// key is dropped first (nothing is signed under the old generation any
// more), then a key certified under g's issuer is obtained. When that fails
// the signer holds no key until the grant-key loop obtains one at g.
func (s *Signer) UseGrantGeneration(ctx context.Context, g uint64) error {
	if err := s.checkGrantGate(g); err != nil {
		return err
	}
	if _, err := s.IssuerCertificate(ctx, g); err != nil {
		return err
	}
	s.mu.Lock()
	if !mutationOff(guardGrantKeyDroppedFirst) {
		s.current = nil
	}
	s.generation = g
	cur := s.current
	s.mu.Unlock()
	if err := s.declare(ctx); err != nil {
		return err
	}
	if cur != nil && cur.issuer != nil {
		if name, err := grantverify.CertAuthorityName(cur.issuer, ""); err == nil && name.Generation == g {
			return nil
		}
	}
	k, err := s.obtain(ctx, s.now())
	if err != nil {
		return fmt.Errorf("custody signer: obtain a grant key at generation %d: %w", g, err)
	}
	s.mu.Lock()
	s.current = k
	s.mu.Unlock()
	s.cfg.Logger.Info("Grant key moved to a new authority generation", "generation", g, "leafDigest", digest(k.leaf.Raw))
	return nil
}

// UseGeneration runs the signer at generation g for grants and records, as a
// manager does at start when the install's generation (the Lease's) is
// below the highest the authority signer holds (a restore ceremony is in
// progress). It holds no grant key until the grant-key loop obtains one.
func (s *Signer) UseGeneration(ctx context.Context, g uint64) error {
	if err := s.checkGrantGate(g); err != nil {
		return err
	}
	if _, err := s.IssuerCertificate(ctx, g); err != nil {
		return err
	}
	s.mu.Lock()
	s.generation, s.recordGen, s.nextGen, s.current = g, g, 0, nil
	s.mu.Unlock()
	return s.declare(ctx)
}

// declare tells the authority signer the generations this signer signs at:
// the record generation, a prepared next one, and the grant generation.
func (s *Signer) declare(ctx context.Context) error {
	s.mu.Lock()
	req := DeclareRequest{Records: s.recordGen, Next: s.nextGen, Grants: s.generation}
	s.mu.Unlock()
	cctx, cancel := s.callContext(ctx)
	defer cancel()
	if err := s.cfg.Client.Declare(cctx, req); err != nil {
		return fmt.Errorf("custody signer: declare the generations: %w", err)
	}
	s.mu.Lock()
	s.isDeclared = true
	s.mu.Unlock()
	return nil
}

// declared runs call (bounded by the call timeout) after declaring the
// generations when this signer has not yet, and declares and runs it once
// more when the authority signer answers that nothing is declared (it
// restarted).
func (s *Signer) declared(ctx context.Context, call func(context.Context) error) error {
	s.mu.Lock()
	done := s.isDeclared
	s.mu.Unlock()
	if !done {
		if err := s.declare(ctx); err != nil {
			return err
		}
	}
	cctx, cancel := s.callContext(ctx)
	err := call(cctx)
	cancel()
	if err == nil || !strings.Contains(err.Error(), errNotDeclared) {
		return err
	}
	if err := s.declare(ctx); err != nil {
		return err
	}
	cctx, cancel = s.callContext(ctx)
	defer cancel()
	return call(cctx)
}

// checkIssuer refuses an issuer that does not verify to the pinned anchor at
// now or does not name generation g of this signer's authority.
func (s *Signer) checkIssuer(issuer *x509.Certificate, g uint64, now time.Time) error {
	if _, err := issuer.Verify(x509.VerifyOptions{Roots: s.anchors, CurrentTime: now,
		KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny}}); err != nil {
		return errors.New("the issuer does not verify to the anchor")
	}
	name, err := grantverify.CertAuthorityName(issuer, "")
	if err != nil {
		return fmt.Errorf("the issuer names no authority: %w", err)
	}
	if !s.names(name, g) {
		return errors.New("the issuer names another authority")
	}
	return nil
}

// names reports whether name is generation g of this signer's authority.
func (s *Signer) names(name grantverify.AuthorityName, g uint64) bool {
	return name.TrustDomain == s.trustDomain && name.Generation == g && string(name.InstallID) == string(s.installID)
}

// InstallID implements operation.Signer.
func (s *Signer) InstallID() []byte { return append([]byte(nil), s.installID...) }

// TrustDomain returns the trust domain the custody's issuers name.
func (s *Signer) TrustDomain() string { return s.trustDomain }

// AuthorityGeneration implements operation.Signer: the generation whose
// issuer certifies the grant keys.
func (s *Signer) AuthorityGeneration() uint64 { return s.grantGen() }

// Anchor returns the authority anchor, for the host-answer trust separation
// check.
func (s *Signer) Anchor() *x509.Certificate { return s.anchor }

// IntentAuthenticator implements operation.IntentAuthenticatorSource.
func (s *Signer) IntentAuthenticator() operation.IntentAuthenticator { return s.cfg.IntentAuth }

// NeedLeaderElection implements controller-runtime's
// LeaderElectionRunnable: only the leader holds a grant key.
func (s *Signer) NeedLeaderElection() bool { return true }

// Start runs the grant-key loop until ctx is done, then forgets the key.
// It implements controller-runtime's Runnable.
func (s *Signer) Start(ctx context.Context) error {
	defer s.drop()
	backoff := retryMin
	for {
		wait, err := s.Round(ctx)
		if err != nil {
			s.cfg.Logger.Error(err, "Grant-key round failed; retrying", "generation", s.grantGen(), "retryIn", backoff)
			wait, backoff = backoff, min(2*backoff, retryMax)
		} else {
			backoff = retryMin
		}
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil
		case <-t.C:
		}
	}
}

// Round runs one round of the grant-key loop: the preflight (a failure drops
// the key), then a new grant key when there is none or the current one is
// GrantKeyRenewAfter old. It returns how long to wait before the next round.
func (s *Signer) Round(ctx context.Context) (time.Duration, error) {
	s.mu.Lock()
	preflight := s.cfg.Preflight
	s.mu.Unlock()
	if preflight != nil {
		pctx, cancel := s.callContext(ctx)
		err := preflight(pctx)
		cancel()
		if err != nil && !mutationOff(guardPreflightRefusal) {
			s.drop()
			return 0, fmt.Errorf("custody preflight: %w", err)
		}
	}
	now := s.now()
	s.mu.Lock()
	cur := s.current
	s.mu.Unlock()
	due := cur == nil
	if cur != nil && !mutationOff(guardRenewAtHalfLife) {
		due = !now.Before(cur.obtained.Add(GrantKeyRenewAfter))
	}
	if due {
		k, err := s.obtain(ctx, now)
		if err != nil {
			return 0, err
		}
		s.mu.Lock()
		s.current = k
		s.mu.Unlock()
		s.cfg.Logger.Info("Grant key certified by the authority signer", "generation", k.generation,
			"leafDigest", digest(k.leaf.Raw), "notAfter", k.leaf.NotAfter.UTC())
		cur = k
	}
	return min(checkInterval, cur.obtained.Add(GrantKeyRenewAfter).Sub(now)), nil
}

// callContext bounds one call of a round by the call timeout.
func (s *Signer) callContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if mutationOff(guardRoundTimeout) {
		return context.WithCancel(ctx)
	}
	d := s.cfg.CallTimeout
	if d <= 0 {
		d = RoundCallTimeout
	}
	return context.WithTimeout(ctx, d)
}

// obtain draws a grant key and has the sidecar certify it, then checks what
// came back.
func (s *Signer) obtain(ctx context.Context, now time.Time) (*grantKey, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("draw a grant key: %w", err)
	}
	pub, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		return nil, fmt.Errorf("encode the grant key: %w", err)
	}
	g := s.grantGen()
	var resp CertifyResponse
	err = s.declared(ctx, func(cctx context.Context) error {
		var err error
		resp, err = s.cfg.Client.CertifyGrantKey(cctx, g, pub)
		return err
	})
	if err != nil {
		return nil, err
	}
	leaf, err := x509.ParseCertificate(resp.Leaf)
	if err != nil {
		return nil, errors.New("the certified grant key does not parse")
	}
	issuer, err := x509.ParseCertificate(resp.Issuer)
	if err != nil {
		return nil, errors.New("the certified grant key's issuer does not parse")
	}
	if err := s.checkLeaf(key, leaf, issuer, g, now); err != nil {
		return nil, fmt.Errorf("the authority signer's certificate is not usable: %w", err)
	}
	return &grantKey{key: key, leaf: leaf, issuer: issuer, obtained: now, generation: g}, nil
}

// checkLeaf checks a certified grant key as an agent will: the leaf carries
// key's public key, has the grant-signing profile, names this signer's
// authority with the grant role, is valid for at most
// grantverify.MaxLeafLifetime and at least GrantKeyRenewAfter from now, and
// verifies through issuer (which names the authority) to the pinned anchor.
func (s *Signer) checkLeaf(key *ecdsa.PrivateKey, leaf, issuer *x509.Certificate, g uint64, now time.Time) error {
	if !mutationOff(guardLeafKeyMatch) {
		pub, ok := leaf.PublicKey.(*ecdsa.PublicKey)
		if !ok || !pub.Equal(&key.PublicKey) {
			return errors.New("the leaf does not carry the grant key")
		}
	}
	if mutationOff(guardLeafChainCheck) {
		return nil
	}
	if !grantverify.IsGrantSigningLeaf(leaf) {
		return errors.New("the leaf does not have the grant-signing profile")
	}
	if leaf.NotAfter.Sub(leaf.NotBefore) > grantverify.MaxLeafLifetime {
		return fmt.Errorf("the leaf is valid for longer than %s, which agents refuse", grantverify.MaxLeafLifetime)
	}
	if now.Add(GrantKeyRenewAfter).After(leaf.NotAfter) || now.Before(leaf.NotBefore) {
		return errors.New("the leaf is not valid for the next renewal interval")
	}
	name, err := grantverify.CertAuthorityName(leaf, grantverify.GrantRole)
	if err != nil || !s.names(name, g) {
		return errors.New("the leaf does not name this signer's authority")
	}
	if err := s.checkIssuer(issuer, g, now); err != nil {
		return err
	}
	inter := x509.NewCertPool()
	inter.AddCert(issuer)
	chains, err := leaf.Verify(x509.VerifyOptions{Roots: s.anchors, Intermediates: inter, CurrentTime: now,
		KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny}})
	if err != nil {
		return errors.New("the leaf does not verify through its issuer to the anchor")
	}
	for _, c := range chains {
		if len(c) == 3 && c[1].Equal(issuer) {
			return nil
		}
	}
	return errors.New("the leaf does not verify through the issuer sent with it")
}

// drop forgets the grant key.
func (s *Signer) drop() {
	s.mu.Lock()
	s.current = nil
	s.mu.Unlock()
}

// HasGrantKey reports whether the signer holds a grant key.
func (s *Signer) HasGrantKey() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.current != nil
}

// Sign implements operation.Signer with the current grant key. It refuses
// (ErrNoGrantKey) while there is none, when the key's leaf does not cover
// [now, notAfter], and when the grant gate refuses the grant generation.
func (s *Signer) Sign(ctx context.Context, body []byte, notAfter time.Time) (operation.Signature, error) {
	if err := ctx.Err(); err != nil {
		return operation.Signature{}, fmt.Errorf("custody signer: %w", err)
	}
	s.mu.Lock()
	cur, g := s.current, s.generation
	s.mu.Unlock()
	if cur == nil {
		return operation.Signature{}, fmt.Errorf("custody signer: %w", ErrNoGrantKey)
	}
	if err := s.checkGrantGate(g); err != nil {
		return operation.Signature{}, err
	}
	now := s.now()
	if now.Before(cur.leaf.NotBefore) || notAfter.After(cur.leaf.NotAfter) {
		return operation.Signature{}, errors.New("custody signer: the grant key does not cover the grant's validity; it is renewed shortly")
	}
	d := sha256.Sum256(body)
	sig, err := ecdsa.SignASN1(rand.Reader, cur.key, d[:])
	if err != nil {
		return operation.Signature{}, fmt.Errorf("custody signer: sign: %w", err)
	}
	if sig, err = grantverify.NormalizeLowS(sig, elliptic.P256()); err != nil {
		return operation.Signature{}, fmt.Errorf("custody signer: sign: %w", err)
	}
	return operation.Signature{Signature: sig, Chain: [][]byte{cur.leaf.Raw, cur.issuer.Raw}}, nil
}

var _ operation.AuthorityRecordSigner = (*Signer)(nil)

// SignAuthorityRecord implements operation.AuthorityRecordSigner: the
// sidecar signs input with this signer's generation issuer key in its record
// role. The answer is checked before it is returned: the issuer verifies to
// the pinned anchor and names this signer's authority, and the signature
// verifies under it (low-S). It needs no grant key, so a manager signs
// records while it renews its grant key.
func (s *Signer) SignAuthorityRecord(ctx context.Context, input []byte) ([]byte, []byte, error) {
	m, err := operation.AuthorityRecordOfInput(input)
	if err != nil {
		return nil, nil, fmt.Errorf("custody signer: %w", err)
	}
	g := m.GetAuthorityGeneration()
	if !s.SignsRecordsAt(g) {
		return nil, nil, fmt.Errorf("custody signer: records are not signed at generation %d", g)
	}
	if err := operation.CheckAuthorityRecordInput(input, s.installID, g); err != nil {
		return nil, nil, fmt.Errorf("custody signer: %w", err)
	}
	var resp RecordSignResponse
	err = s.declared(ctx, func(cctx context.Context) error {
		var err error
		resp, err = s.cfg.Client.SignAuthorityRecord(cctx, g, input)
		return err
	})
	if err != nil {
		return nil, nil, fmt.Errorf("custody signer: %w", err)
	}
	if mutationOff(guardRecordSignatureCheck) {
		return resp.Signature, resp.Issuer, nil
	}
	issuer, err := x509.ParseCertificate(resp.Issuer)
	if err != nil {
		return nil, nil, errors.New("custody signer: the record signer's issuer does not parse")
	}
	if err := s.checkIssuer(issuer, g, s.now()); err != nil {
		return nil, nil, fmt.Errorf("custody signer: the record signer's issuer: %w", err)
	}
	pub, ok := issuer.PublicKey.(*ecdsa.PublicKey)
	d := sha256.Sum256(input)
	if !ok || !grantverify.IsLowS(resp.Signature, pub.Curve) || !ecdsa.VerifyASN1(pub, d[:], resp.Signature) {
		return nil, nil, errors.New("custody signer: the record signature does not verify under the issuer")
	}
	return resp.Signature, resp.Issuer, nil
}

// HeldGenerations lists the generations the authority signer holds.
func (s *Signer) HeldGenerations(ctx context.Context) ([]uint64, error) {
	cctx, cancel := s.callContext(ctx)
	defer cancel()
	gens, err := s.cfg.Client.Generations(cctx)
	if err != nil {
		return nil, fmt.Errorf("custody signer: %w", err)
	}
	return gens.Generations, nil
}
