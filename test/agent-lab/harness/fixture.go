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

package harness

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/go-logr/logr"

	"github.com/projectbeskar/virtrigaud/internal/agent/config"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostcheck"
	"github.com/projectbeskar/virtrigaud/internal/agent/trust"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
	"github.com/projectbeskar/virtrigaud/test/agent-lab/internal/labpki"
)

// Layout of a harness directory.
const (
	// DirFixture holds the lab identity (package labpki's layout).
	DirFixture = "fixture"
	// DirState is the pristine state directory of the agent.
	DirState = "state"
	// DirPool is the pristine storage pool of the fakestorage executor.
	DirPool = "pool"
	// FileManifest is the harness manifest (Manifest, JSON).
	FileManifest = "harness.json"
)

// ManifestVersion is the version of the harness manifest this package writes
// and reads.
const ManifestVersion = 1

// PoolName is the name of the fixture's one storage pool, the fakestorage
// executor's default pool.
const PoolName = "pool-a"

// Fakestorage VM uid range of the fixture.
const (
	// VMUIDBase is the first development VM unix uid.
	VMUIDBase = 200000
	// VMUIDCount is the number of development VM unix uids.
	VMUIDCount = 1000
)

// Directory and file modes the agent's host checks expect.
const (
	modeStateDir fs.FileMode = 0o700
	modePoolDir  fs.FileMode = 0o711
	modeFile     fs.FileMode = 0o600
)

// Position is a position in the agent's operation store, as the harness
// Provider records it: the store identifier and chain head in hexadecimal.
type Position struct {
	// StoreID is the store's 16-byte identifier.
	StoreID string `json:"storeId"`
	// Seq is the number of chained commits.
	Seq uint64 `json:"seq"`
	// Head is the 32-byte chain head at Seq.
	Head string `json:"head"`
}

// positionOf is the Position of a verified answer's chain position.
func positionOf(p hostidentity.ChainPosition) *Position {
	return &Position{StoreID: hex.EncodeToString(p.StoreID[:]), Seq: p.Seq, Head: hex.EncodeToString(p.Head[:])}
}

// ledger is p as the ledger position of an attestation grant.
func (p *Position) ledger() (*providerv1.LedgerPosition, error) {
	id, err := hex.DecodeString(p.StoreID)
	if err != nil || len(id) != 16 {
		return nil, fmt.Errorf("ledger position: store id %q is not 16 bytes of hex", p.StoreID)
	}
	head, err := hex.DecodeString(p.Head)
	if err != nil || len(head) != 32 {
		return nil, fmt.Errorf("ledger position: head %q is not 32 bytes of hex", p.Head)
	}
	if p.Seq == 0 {
		return nil, errors.New("ledger position: seq 0")
	}
	return &providerv1.LedgerPosition{StoreId: id, Seq: p.Seq, Head: head}, nil
}

// ReadPosition reads a Position from a JSON file.
func ReadPosition(path string) (*Position, error) {
	raw, err := os.ReadFile(path) // #nosec G304 -- a harness path given on the command line
	if err != nil {
		return nil, fmt.Errorf("read the ledger position: %w", err)
	}
	var p Position
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, fmt.Errorf("decode the ledger position %s: %w", path, err)
	}
	if _, err := p.ledger(); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &p, nil
}

// Manifest describes a harness directory.
type Manifest struct {
	// Version is ManifestVersion.
	Version int `json:"version"`
	// Host is the host's name in its URI identity.
	Host string `json:"host"`
	// HostURI is the host's URI identity.
	HostURI string `json:"hostUri"`
	// Pool is the fixture's storage pool name.
	Pool string `json:"pool"`
	// Pristine is the pristine store's position, signed by the agent when
	// its first run reached ready (nil until Init finished).
	Pristine *Position `json:"pristine,omitempty"`
}

// Fixture is a loaded harness directory.
type Fixture struct {
	// Dir is the harness directory.
	Dir string
	// Manifest is the harness manifest.
	Manifest Manifest
	// Record is the enrolment record the host certificate carries.
	Record labpki.Record
}

// IdentityDir is the lab identity directory.
func (f *Fixture) IdentityDir() string { return filepath.Join(f.Dir, DirFixture) }

// TrustDir is the trust configuration directory of the fixture.
func (f *Fixture) TrustDir() string { return filepath.Join(f.IdentityDir(), labpki.DirTrust) }

// SignerKeyFile is the host private key file (the signer's).
func (f *Fixture) SignerKeyFile() string {
	return filepath.Join(f.IdentityDir(), labpki.DirSigner, trust.FileHostKey)
}

// StateDir is the pristine state directory.
func (f *Fixture) StateDir() string { return filepath.Join(f.Dir, DirState) }

// PoolDir is the pristine storage pool.
func (f *Fixture) PoolDir() string { return filepath.Join(f.Dir, DirPool) }

// Load reads the harness directory dir.
func Load(dir string) (*Fixture, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("load the harness %s: %w", dir, err)
	}
	raw, err := os.ReadFile(filepath.Join(abs, FileManifest)) // #nosec G304 -- a harness path given on the command line
	if err != nil {
		return nil, fmt.Errorf("load the harness %s: %w", abs, err)
	}
	f := &Fixture{Dir: abs}
	if err := json.Unmarshal(raw, &f.Manifest); err != nil {
		return nil, fmt.Errorf("decode the harness manifest: %w", err)
	}
	if f.Manifest.Version != ManifestVersion {
		return nil, fmt.Errorf("harness manifest version %d, this harness reads %d", f.Manifest.Version, ManifestVersion)
	}
	if f.Record, err = labpki.LoadRecord(f.IdentityDir()); err != nil {
		return nil, fmt.Errorf("load the harness %s: %w", abs, err)
	}
	if f.Record.Host != f.Manifest.Host {
		return nil, fmt.Errorf("the harness manifest names host %q, the enrolment record %q", f.Manifest.Host, f.Record.Host)
	}
	return f, nil
}

// writeManifest writes f's manifest.
func (f *Fixture) writeManifest() error {
	raw, err := json.MarshalIndent(f.Manifest, "", "  ")
	if err != nil {
		return fmt.Errorf("encode the harness manifest: %w", err)
	}
	if err := os.WriteFile(filepath.Join(f.Dir, FileManifest), append(raw, '\n'), modeFile); err != nil {
		return fmt.Errorf("write the harness manifest: %w", err)
	}
	return nil
}

// InitOptions configures Init.
type InitOptions struct {
	// Host is the host's name in its URI identity; empty uses
	// labpki.DefaultHost.
	Host string
	// Log is the agent's logger during the first run; the zero logger
	// discards.
	Log logr.Logger
}

// Init creates the harness directory dir: the lab identity, a state
// directory provisioned for the host (its certificate and provisioning
// marker), an empty storage pool and the manifest; then it runs the agent
// once in process, which enrols the fresh store from the host certificate,
// attests it with the harness Provider at the store's own position, waits for
// ready, records the signed position as the pristine position and stops the
// agent gracefully. dir must not exist or be empty.
func Init(ctx context.Context, dir string, o InitOptions) (*Fixture, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("init the harness %s: %w", dir, err)
	}
	if entries, err := os.ReadDir(abs); err == nil && len(entries) > 0 {
		return nil, fmt.Errorf("init the harness: %s is not empty", abs)
	} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("init the harness: %w", err)
	}
	if err := os.MkdirAll(abs, modeStateDir); err != nil {
		return nil, fmt.Errorf("init the harness: %w", err)
	}
	if o.Host == "" {
		o.Host = labpki.DefaultHost
	}
	hostURI, err := labpki.Generate(filepath.Join(abs, DirFixture), labpki.Options{Host: o.Host})
	if err != nil {
		return nil, fmt.Errorf("init the harness: %w", err)
	}
	f := &Fixture{Dir: abs, Manifest: Manifest{Version: ManifestVersion, Host: o.Host, HostURI: hostURI, Pool: PoolName}}
	if f.Record, err = labpki.LoadRecord(f.IdentityDir()); err != nil {
		return nil, fmt.Errorf("init the harness: %w", err)
	}
	if err := f.provisionState(); err != nil {
		return nil, fmt.Errorf("init the harness: %w", err)
	}
	if err := os.Mkdir(f.PoolDir(), modePoolDir); err != nil {
		return nil, fmt.Errorf("init the harness: create the pool: %w", err)
	}
	if err := f.writeManifest(); err != nil {
		return nil, fmt.Errorf("init the harness: %w", err)
	}

	p, err := NewProvider(f, ProviderOptions{})
	if err != nil {
		return nil, fmt.Errorf("init the harness: %w", err)
	}
	a, ev, err := RunToStart(ctx, p, AgentOptions{Log: o.Log}, RunOptions{})
	if err != nil {
		return nil, fmt.Errorf("init the harness: first run: %w", err)
	}
	stopErr := a.Stop()
	if ev.State != StateReady {
		return nil, fmt.Errorf("init the harness: the first run ended with %s %s %s %s %s", ev.Event, ev.State, ev.Outcome, ev.Reason, ev.Error)
	}
	if stopErr != nil {
		return nil, fmt.Errorf("init the harness: stop the first run: %w", stopErr)
	}
	f.Manifest.Pristine = ev.Position
	if err := f.writeManifest(); err != nil {
		return nil, fmt.Errorf("init the harness: %w", err)
	}
	return f, nil
}

// provisionState creates the state directory as a host's provisioning does:
// the host certificate in its key material directory and the provisioning
// marker naming the host.
func (f *Fixture) provisionState() error {
	pki := filepath.Join(f.StateDir(), config.PKIDirName)
	if err := os.MkdirAll(pki, modeStateDir); err != nil {
		return fmt.Errorf("create the state directory: %w", err)
	}
	if err := os.Chmod(f.StateDir(), modeStateDir); err != nil {
		return fmt.Errorf("create the state directory: %w", err)
	}
	for _, c := range []struct{ from, to string }{
		{filepath.Join(f.IdentityDir(), labpki.DirPKI, trust.FileHostCert), filepath.Join(pki, trust.FileHostCert)},
		{filepath.Join(f.IdentityDir(), labpki.FileHostID), filepath.Join(f.StateDir(), hostcheck.HostMarkerFile)},
	} {
		data, err := os.ReadFile(c.from) // #nosec G304 -- a file of the fixture just written
		if err != nil {
			return fmt.Errorf("provision the state directory: %w", err)
		}
		if err := os.WriteFile(c.to, data, modeFile); err != nil {
			return fmt.Errorf("provision the state directory: %w", err)
		}
	}
	return nil
}

// markerOf reads the provisioning marker of the state directory stateDir,
// exactly as it is on disk; ok is false when it cannot be read.
func markerOf(stateDir string) ([]byte, bool) {
	raw, err := os.ReadFile(filepath.Join(stateDir, hostcheck.HostMarkerFile)) // #nosec G304 -- a harness path
	return raw, err == nil
}
