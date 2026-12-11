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

package main

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/go-logr/logr/funcr"

	"github.com/projectbeskar/virtrigaud/internal/operation"
	"github.com/projectbeskar/virtrigaud/internal/operation/custody"
)

// Files init-anchor writes (and issue reads).
const (
	// fileAnchorKey holds the anchor's PKCS#8 key: keep it offline.
	fileAnchorKey = "anchor.key"
	// fileInstallID holds the 16-byte install_id as 32 hexadecimal
	// characters.
	fileInstallID = "install-id"
)

// defaultIssuerValidity is how long issue certifies a generation's issuer
// for when --valid-for is not given.
const defaultIssuerValidity = 90 * 24 * time.Hour

// usage is the command's help.
const usage = `vrtg-authority-signer (development builds only)

  serve        --socket PATH --key-dir DIR (--allowed-peer-uid UID | --allow-any-peer)
               run the sidecar: certify the leader manager's grant keys
  init-anchor  --out-dir DIR
               offline: draw the authority anchor and an install id
  issue        --anchor-dir DIR --trust-domain TD --generation G [--valid-for D] --out-dir DIR
               offline: certify generation G's issuer under the anchor

See docs/authority-custody.md.
`

// run dispatches a subcommand and returns the exit code.
func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		_, _ = fmt.Fprint(stderr, usage)
		return 2
	}
	var err error
	switch args[0] {
	case "serve":
		err = serve(ctx, args[1:], stderr)
	case "init-anchor":
		err = initAnchor(args[1:], stdout, stderr)
	case "issue":
		err = issue(args[1:], stdout, stderr)
	default:
		_, _ = fmt.Fprint(stderr, usage)
		return 2
	}
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "vrtg-authority-signer %s: %v\n", args[0], err)
		return 1
	}
	return 0
}

// newFlags returns a flag set that reports to stderr.
func newFlags(name string, stderr io.Writer) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	return fs
}

// serve runs the sidecar until ctx is done.
func serve(ctx context.Context, args []string, stderr io.Writer) error {
	fs := newFlags("serve", stderr)
	socket := fs.String("socket", "", "Unix socket to listen on (its directory is shared with the manager container)")
	keyDir := fs.String("key-dir", "", "directory of the mounted custody key Secret")
	peerUID := fs.Int64("allowed-peer-uid", -1, "the only Unix user that may connect (Linux; the manager's user). Required unless --allow-any-peer")
	anyPeer := fs.Bool("allow-any-peer", false, "opt out of the peer user check: every user the socket's mode admits may connect")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *socket == "" || *keyDir == "" || fs.NArg() != 0 {
		return errors.New("--socket and --key-dir are required, and nothing else")
	}
	log := funcr.NewJSON(func(obj string) { _, _ = fmt.Fprintln(stderr, obj) }, funcr.Options{})
	backend, err := custody.LoadSecretBackend(*keyDir, time.Now())
	if err != nil {
		return err
	}
	cfg := custody.ServerConfig{Backend: backend, Logger: log, AllowAnyPeer: *anyPeer,
		Reload: func() (custody.Backend, error) { return custody.LoadSecretBackend(*keyDir, time.Now()) }}
	if *peerUID < 0 && !*anyPeer {
		return errors.New("--allowed-peer-uid (the manager's user) is required; --allow-any-peer opts out of the check")
	}
	if *peerUID >= 0 {
		if *peerUID > int64(^uint32(0)) {
			return errors.New("--allowed-peer-uid is not a Unix user id")
		}
		uid := uint32(*peerUID) // #nosec G115 -- bounded above
		cfg.AllowedPeerUID = &uid
	}
	srv, err := custody.NewServer(cfg)
	if err != nil {
		return err
	}
	l, err := custody.ListenUnix(*socket)
	if err != nil {
		return err
	}
	log.Info("WARNING: the development authority signer is serving; it is not for production use",
		"socket", *socket, "generations", backend.Generations(), "peerUserChecked", cfg.AllowedPeerUID != nil)
	return srv.Serve(ctx, l)
}

// initAnchor draws the authority anchor and an install id into a new
// directory.
func initAnchor(args []string, stdout, stderr io.Writer) error {
	fs := newFlags("init-anchor", stderr)
	out := fs.String("out-dir", "", "new directory to write the anchor into")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *out == "" || fs.NArg() != 0 {
		return errors.New("--out-dir is required, and nothing else")
	}
	if err := os.Mkdir(*out, 0o700); err != nil {
		return fmt.Errorf("create %s: %w", *out, err)
	}
	a, err := custody.NewAnchor(time.Now())
	if err != nil {
		return err
	}
	key, err := custody.EncodeKey(a.Key)
	if err != nil {
		return err
	}
	id, err := operation.NewRandomID()
	if err != nil {
		return err
	}
	for name, w := range map[string]struct {
		data []byte
		mode os.FileMode
	}{
		custody.FileAnchor: {custody.EncodeCert(a.Cert), 0o644},
		fileAnchorKey:      {key, 0o600},
		fileInstallID:      {[]byte(hex.EncodeToString(id) + "\n"), 0o644},
	} {
		if err := writeNew(filepath.Join(*out, name), w.data, w.mode); err != nil {
			return err
		}
	}
	_, _ = fmt.Fprintf(stdout, "Anchor written to %s. Keep %s offline; agents pin %s.\n", *out, fileAnchorKey, custody.FileAnchor)
	return nil
}

// issue certifies a generation's issuer under the anchor of an init-anchor
// directory.
func issue(args []string, stdout, stderr io.Writer) error {
	fs := newFlags("issue", stderr)
	anchorDir := fs.String("anchor-dir", "", "directory init-anchor wrote")
	td := fs.String("trust-domain", "", "the installation's trust domain")
	gen := fs.Uint64("generation", 0, "the authority generation to certify")
	validFor := fs.Duration("valid-for", defaultIssuerValidity, "the issuer's validity from now")
	out := fs.String("out-dir", "", "directory to write the issuer files into (the custody key Secret's content)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *anchorDir == "" || *td == "" || *gen == 0 || *out == "" || fs.NArg() != 0 {
		return errors.New("--anchor-dir, --trust-domain, --generation and --out-dir are required, and nothing else")
	}
	certPEM, err := os.ReadFile(filepath.Join(*anchorDir, custody.FileAnchor)) // #nosec G304 -- an operator-chosen directory
	if err != nil {
		return fmt.Errorf("read the anchor: %w", err)
	}
	block, _ := pem.Decode(certPEM)
	if block == nil {
		return errors.New("the anchor is not PEM")
	}
	anchor, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return errors.New("the anchor does not parse")
	}
	keyPEM, err := os.ReadFile(filepath.Join(*anchorDir, fileAnchorKey)) // #nosec G304 -- an operator-chosen directory
	if err != nil {
		return fmt.Errorf("read the anchor key: %w", err)
	}
	key, err := custody.DecodeKey(keyPEM)
	if err != nil {
		return fmt.Errorf("the anchor key: %w", err)
	}
	idText, err := os.ReadFile(filepath.Join(*anchorDir, fileInstallID)) // #nosec G304 -- an operator-chosen directory
	if err != nil {
		return fmt.Errorf("read the install id: %w", err)
	}
	id, err := hex.DecodeString(strings.TrimSpace(string(idText)))
	if err != nil || len(id) != operation.IDLen {
		return fmt.Errorf("the install id is not %d hexadecimal bytes", operation.IDLen)
	}
	now := time.Now()
	// Backdate the issuer at least as far as a grant key is backdated,
	// so that a freshly issued generation can certify a key at once.
	c, k, err := custody.IssueGeneration(anchor, key, *td, id, *gen, now.Add(-custody.GrantKeyBackdate-time.Minute), now.Add(*validFor))
	if err != nil {
		return err
	}
	if err := os.MkdirAll(*out, 0o700); err != nil {
		return fmt.Errorf("create %s: %w", *out, err)
	}
	// The anchor certificate may already be there from an earlier
	// generation; it must then be this anchor's.
	anchorOut := filepath.Join(*out, custody.FileAnchor)
	if existing, err := os.ReadFile(anchorOut); err == nil { // #nosec G304 -- an operator-chosen directory
		if !bytes.Equal(existing, certPEM) {
			return fmt.Errorf("%s in %s is another anchor's", custody.FileAnchor, *out)
		}
	} else if err := writeNew(anchorOut, certPEM, 0o644); err != nil {
		return err
	}
	if err := writeNew(filepath.Join(*out, custody.IssuerCertFile(*gen)), c, 0o644); err != nil {
		return err
	}
	if err := writeNew(filepath.Join(*out, custody.IssuerKeyFile(*gen)), k, 0o600); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(stdout, "Generation %d's issuer written to %s.\n", *gen, *out)
	return nil
}

// writeNew writes data to a file that must not exist yet (O_CREATE|O_EXCL),
// so that no step ever overwrites a key or certificate.
func writeNew(path string, data []byte, mode os.FileMode) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode) // #nosec G304 -- an operator-chosen directory
	if err != nil {
		return fmt.Errorf("create %s (it must not exist): %w", filepath.Base(path), err)
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return fmt.Errorf("write %s: %w", filepath.Base(path), err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("write %s: %w", filepath.Base(path), err)
	}
	return nil
}
