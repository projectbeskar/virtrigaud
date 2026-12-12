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
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/projectbeskar/virtrigaud/internal/operation/grantverify"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// The development time source: a STAND-IN for an authenticated time source
// independent of the fleet's time distribution (a Roughtime server with a
// pinned key, or an HSM clock). It reads the clock of the process that
// holds its Ed25519 key and signs time proofs with it, in the Roughtime
// style of one signature over a challenge nonce, a midpoint and a radius;
// hosts pin its public key by name (the trust configuration's time pins).
// It is for development and test installs only: it is exactly as
// independent as the clock of the machine it runs on. A Roughtime client
// and an HSM clock are not implemented.

// DefaultDevTimeRadius is the radius a development time source claims.
const DefaultDevTimeRadius = 100 * time.Millisecond

// DevTimeSource is a development authenticated time source
// (ResetTimeSource) that also proves the time to a host (a time proof
// bound to the host's time challenge).
type DevTimeSource struct {
	name   string
	key    ed25519.PrivateKey
	radius time.Duration
	now    func() time.Time
}

var _ ResetTimeSource = (*DevTimeSource)(nil)

// NewDevTimeSource returns a development time source named name signing
// with key, reading now (time.Now when nil).
func NewDevTimeSource(name string, key ed25519.PrivateKey, now func() time.Time) (*DevTimeSource, error) {
	if !validSourceName(name) {
		return nil, fmt.Errorf("development time source: %q is not a lower-case name", name)
	}
	if len(key) != ed25519.PrivateKeySize {
		return nil, errors.New("development time source: not an Ed25519 key")
	}
	if now == nil {
		now = time.Now
	}
	return &DevTimeSource{name: name, key: key, radius: DefaultDevTimeRadius, now: now}, nil
}

// LoadDevTimeSource reads a PKCS#8 Ed25519 private key (PEM "PRIVATE KEY")
// from path, which group and others may not read, and returns the
// development time source name signing with it.
func LoadDevTimeSource(name, path string) (*DevTimeSource, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("development time source %s: %w", name, err)
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("development time source %s: key file %s has mode %#o: group and others must have no access", name,
			path, fi.Mode().Perm())
	}
	data, err := os.ReadFile(path) // #nosec G304 -- an administrator-chosen development key file
	if err != nil {
		return nil, fmt.Errorf("development time source %s: %w", name, err)
	}
	b, rest := pem.Decode(data)
	if b == nil || b.Type != "PRIVATE KEY" || strings.TrimSpace(string(rest)) != "" {
		return nil, fmt.Errorf("development time source %s: the key file is not one PEM PRIVATE KEY block", name)
	}
	k, err := x509.ParsePKCS8PrivateKey(b.Bytes)
	key, ok := k.(ed25519.PrivateKey)
	if err != nil || !ok {
		return nil, fmt.Errorf("development time source %s: the key is not a PKCS#8 Ed25519 key", name)
	}
	return NewDevTimeSource(name, key, nil)
}

// ParseTimeSourceFlag splits a "name=path" flag value.
func ParseTimeSourceFlag(v string) (name, path string, err error) {
	name, path, ok := strings.Cut(v, "=")
	if !ok || name == "" || path == "" {
		return "", "", fmt.Errorf("%q is not name=key-file", v)
	}
	return name, path, nil
}

// Name implements ResetTimeSource.
func (s *DevTimeSource) Name() string { return s.name }

// PublicKey is the key hosts pin for the source.
func (s *DevTimeSource) PublicKey() ed25519.PublicKey {
	pub, _ := s.key.Public().(ed25519.PublicKey)
	return pub
}

// KeyDigest implements ResetTimeSource: the SHA-256 digest of PublicKey.
func (s *DevTimeSource) KeyDigest() []byte {
	d := sha256.Sum256(s.PublicKey())
	return d[:]
}

// ReadTime implements ResetTimeSource: the source's clock, with its radius.
func (s *DevTimeSource) ReadTime(ctx context.Context) (TimeReading, error) {
	if err := ctx.Err(); err != nil {
		return TimeReading{}, fmt.Errorf("development time source %s: %w", s.name, err)
	}
	return TimeReading{Midpoint: s.now().UTC(), Radius: s.radius}, nil
}

// Prove signs a time proof for a host's time challenge nonce at the
// source's clock (grantverify.TimeProofSignatureInput).
func (s *DevTimeSource) Prove(ctx context.Context, nonce []byte) (*providerv1.TimeProof, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("development time source %s: %w", s.name, err)
	}
	if len(nonce) != grantverify.IDLen {
		return nil, fmt.Errorf("development time source %s: a time challenge nonce of %d bytes", s.name, len(nonce))
	}
	mid := s.now().UTC()
	radius := uint32(s.radius.Milliseconds()) // #nosec G115 -- a small constant
	p := &providerv1.TimeProof{Source: s.name, Nonce: append([]byte(nil), nonce...), Midpoint: timestamppb.New(mid), RadiusMs: radius}
	p.Signature = ed25519.Sign(s.key, grantverify.TimeProofSignatureInput(s.name, p.GetNonce(), mid, radius))
	return p, nil
}
