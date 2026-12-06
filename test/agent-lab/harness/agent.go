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
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/go-logr/logr"

	"github.com/projectbeskar/virtrigaud/internal/agent/config"
	"github.com/projectbeskar/virtrigaud/internal/agent/daemon"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostcheck"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostcheck/hostchecktest"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	"github.com/projectbeskar/virtrigaud/internal/agent/signer"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// Names inside an agent run's private directory.
const (
	runSignerSocket  = "signer.sock"
	runAdminSocket   = "admin.sock"
	runStorageConfig = "storage.json"
	runInventory     = "inventory"
	// runDirPattern is the pattern of a run's private directory under the
	// system temporary directory: short, because Unix socket paths are
	// bounded.
	runDirPattern = "vrtg-harness-"
)

// DefaultDrainTimeout is the agent's drain timeout in a harness run.
const DefaultDrainTimeout = 10 * time.Second

// AgentOptions configures StartAgent.
type AgentOptions struct {
	// StateDir is the agent's state directory; empty uses the fixture's
	// pristine state directory. A crash image is started by naming it here.
	StateDir string
	// PoolDir is the storage pool's mount point; empty uses the fixture's
	// pool.
	PoolDir string
	// ListenAddress is the address the agent serves on; empty uses a free
	// loopback port.
	ListenAddress string
	// Log is the agent's logger; the zero logger discards.
	Log logr.Logger
	// ImageSources is the image source allow-list of the storage
	// configuration; empty denies every image download (enough for a run
	// that only recovers).
	ImageSources []config.ImageSource
	// JournalPoint, when set, runs at every crash point of the agent's
	// journal, synchronously, with the journal locked (daemon.Hooks): a
	// power-loss replay workload uses it to pause the agent and mark its
	// device logs at commit boundaries. It must not call the agent.
	JournalPoint func(p journal.Point)
}

// Agent is one in-process run of the agent.
type Agent struct {
	addr     string
	stateDir string
	admin    string
	signals  chan os.Signal
	done     chan struct{}
	err      error
	awaiting chan struct{}
	started  chan providerv1.AgentState
	notes    *notes
	cleanup  func()
	stopOnce sync.Once
}

// notes records the agent's service notifications.
type notes struct {
	mu   sync.Mutex
	sent []string
}

// Notify implements systemd.Notifier.
func (n *notes) Notify(state string) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.sent = append(n.sent, state)
	return nil
}

// Addr is the agent's listen address.
func (a *Agent) Addr() string { return a.addr }

// StateDir is the agent's state directory.
func (a *Agent) StateDir() string { return a.stateDir }

// AdminSocket is the agent's pool administration socket. It serves root
// only: a pool registration is run as root through it (vrtg-agent pool
// register, or pool.CallAdmin).
func (a *Agent) AdminSocket() string { return a.admin }

// Awaiting is closed when the agent starts awaiting its first attestation.
func (a *Agent) Awaiting() <-chan struct{} { return a.awaiting }

// Started receives the agent's state once its start-up sequence ended.
func (a *Agent) Started() <-chan providerv1.AgentState { return a.started }

// Done is closed when the agent stopped; Err then returns why.
func (a *Agent) Done() <-chan struct{} { return a.done }

// Err is the agent's result once Done is closed: nil after a graceful stop,
// an error wrapping daemon.ErrStartRefused for a refused start.
func (a *Agent) Err() error {
	select {
	case <-a.done:
		return a.err
	default:
		return nil
	}
}

// Notifications are the service notifications the agent sent so far.
func (a *Agent) Notifications() []string {
	a.notes.mu.Lock()
	defer a.notes.mu.Unlock()
	return append([]string(nil), a.notes.sent...)
}

// Stop asks the agent to drain and stop, as SIGTERM does, waits for it and
// returns its result. Stop is safe to call more than once.
func (a *Agent) Stop() error {
	a.stopOnce.Do(func() {
		select {
		case a.signals <- syscall.SIGTERM:
		case <-a.done:
		}
	})
	<-a.done
	return a.err
}

// StartAgent starts the agent in process on o.StateDir with the fixture's
// trust configuration, the fakestorage executor over o.PoolDir, and the
// host key served by the real signer protocol on a Unix socket of the run's
// private directory. It returns once the agent's start-up runs; it does not
// wait for any step of it (see RunToStart). ctx bounds the run: when it ends
// the agent stops as on SIGTERM.
//
// The agent's own checks all run. What the harness replaces is what needs a
// provisioned host, through the development-build overrides of
// daemon.Options: the host probe (a healthy host whose provisioning marker
// is the state directory's own), the agent's and the signer's user (this
// process's), the trust files' owner (this process's user instead of root)
// and the inventory root (an empty directory).
func StartAgent(ctx context.Context, f *Fixture, o AgentOptions) (*Agent, error) {
	if !config.DevBuild {
		return nil, errors.New("the harness needs a development build")
	}
	if o.StateDir == "" {
		o.StateDir = f.StateDir()
	}
	if o.PoolDir == "" {
		o.PoolDir = f.PoolDir()
	}
	var err error
	if o.StateDir, err = filepath.Abs(o.StateDir); err != nil {
		return nil, fmt.Errorf("start the agent: %w", err)
	}
	if o.PoolDir, err = filepath.Abs(o.PoolDir); err != nil {
		return nil, fmt.Errorf("start the agent: %w", err)
	}
	if o.ListenAddress == "" {
		o.ListenAddress = "127.0.0.1:0"
	}
	runDir, err := os.MkdirTemp("", runDirPattern)
	if err != nil {
		return nil, fmt.Errorf("start the agent: %w", err)
	}
	ok := false
	var cleanups []func()
	cleanup := func() {
		for i := len(cleanups) - 1; i >= 0; i-- {
			cleanups[i]()
		}
		_ = os.RemoveAll(runDir)
	}
	defer func() {
		if !ok {
			cleanup()
		}
	}()
	uid := uint32(os.Getuid()) // #nosec G115 -- a uid is 32 bits
	if uid == 0 {
		// The agent refuses to run as root and refuses a signer that is
		// root; the in-process agent and signer both run as this process's
		// user.
		return nil, errors.New("start the agent: run the harness as an unprivileged user, not root")
	}

	stopSigner, err := serveSigner(f, filepath.Join(runDir, runSignerSocket), uid)
	if err != nil {
		return nil, fmt.Errorf("start the agent: %w", err)
	}
	cleanups = append(cleanups, stopSigner)

	storageCfg := filepath.Join(runDir, runStorageConfig)
	if err := writeStorageConfig(storageCfg, o.PoolDir, filepath.Join(runDir, runAdminSocket), o.ImageSources); err != nil {
		return nil, fmt.Errorf("start the agent: %w", err)
	}
	inv := filepath.Join(runDir, runInventory)
	if err := os.Mkdir(inv, modeStateDir); err != nil {
		return nil, fmt.Errorf("start the agent: %w", err)
	}
	cfg := &config.Config{
		StateDir: o.StateDir, ListenAddress: o.ListenAddress, DrainTimeout: DefaultDrainTimeout,
		ScrubInterval: config.DefaultScrubInterval, SignerSocket: filepath.Join(runDir, runSignerSocket),
		SignerUser: strconv.FormatUint(uint64(uid), 10), SignerKeyFile: f.SignerKeyFile(),
		Executor: config.ExecutorFakeStorage, DevTrustDir: f.TrustDir(), DevStorageConfig: storageCfg,
	}
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("start the agent: %w", err)
	}
	exec, err := cfg.NewExecutor()
	if err != nil {
		return nil, fmt.Errorf("start the agent: executor: %w", err)
	}
	lis, err := net.Listen("tcp", o.ListenAddress)
	if err != nil {
		return nil, fmt.Errorf("start the agent: %w", err)
	}

	a := &Agent{addr: lis.Addr().String(), stateDir: o.StateDir, admin: filepath.Join(runDir, runAdminSocket), signals: make(chan os.Signal, 1), done: make(chan struct{}),
		awaiting: make(chan struct{}), started: make(chan providerv1.AgentState, 1), notes: &notes{}, cleanup: cleanup}
	var awaitOnce sync.Once
	opts := daemon.Options{
		Config: cfg, Executor: exec, Notifier: a.notes, Log: o.Log, Version: "harness",
		Probe: hostProbe(f, cfg, uid), UID: &uid, SignerUID: &uid, AllowSignerSameUser: true,
		Listener: lis, TrustFileOwner: &uid, InventoryRoot: inv,
		Hooks: daemon.Hooks{
			AwaitingAttestation: func() { awaitOnce.Do(func() { close(a.awaiting) }) },
			Started: func(s providerv1.AgentState) {
				select {
				case a.started <- s:
				default:
				}
			},
			JournalPoint: o.JournalPoint,
		},
	}
	ok = true
	go func() {
		// daemon.Run stops when ctx ends or on the SIGTERM Stop sends.
		a.err = daemon.Run(ctx, opts, a.signals)
		a.cleanup()
		close(a.done)
	}()
	return a, nil
}

// serveSigner serves the fixture's host key on socket for uid, as the signer
// process does, and returns the function that stops it.
func serveSigner(f *Fixture, socket string, uid uint32) (func(), error) {
	key, err := signer.LoadKey(f.SignerKeyFile(), uid)
	if err != nil {
		return nil, fmt.Errorf("signer: %w", err)
	}
	srv, err := signer.NewServer(signer.ServerOptions{Key: key, AllowedUID: uid, Log: logr.Discard()})
	if err != nil {
		return nil, fmt.Errorf("signer: %w", err)
	}
	lis, err := signer.Listen(socket)
	if err != nil {
		return nil, fmt.Errorf("signer: %w", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		// Serve returns when cancel is called.
		_ = srv.Serve(ctx, lis)
		close(done)
	}()
	return func() { cancel(); <-done }, nil
}

// storageConfig is the fakestorage executor's storage configuration file.
type storageConfig struct {
	Pools       []config.StoragePool `json:"pools"`
	DefaultPool string               `json:"defaultPool"`
	VMUIDBase   uint32               `json:"vmUIDBase"`
	VMUIDCount  uint32               `json:"vmUIDCount"`
	AdminSocket string               `json:"adminSocket"`
	// ImageSources is the image source allow-list.
	ImageSources []config.ImageSource `json:"imageSources,omitempty"`
}

// writeStorageConfig writes the storage configuration of the fixture's one
// pool at pool, with the pool administration socket at admin and the image
// source allow-list sources.
func writeStorageConfig(path, pool, admin string, sources []config.ImageSource) error {
	raw, err := json.Marshal(storageConfig{Pools: []config.StoragePool{{Name: PoolName, Path: pool}}, DefaultPool: PoolName,
		VMUIDBase: VMUIDBase, VMUIDCount: VMUIDCount, AdminSocket: admin, ImageSources: sources})
	if err != nil {
		return fmt.Errorf("encode the storage configuration: %w", err)
	}
	if _, err := config.ParseStorageConfig(raw); err != nil {
		return err
	}
	if err := os.WriteFile(path, raw, modeFile); err != nil {
		return fmt.Errorf("write the storage configuration: %w", err)
	}
	return nil
}

// hostProbe is the host the agent's start-up checks read: healthy, with the
// state directory's own provisioning marker (a missing or damaged marker is
// refused as on a real host).
func hostProbe(f *Fixture, cfg *config.Config, uid uint32) hostcheck.Probe {
	p := hostchecktest.Healthy(hostcheck.Config{StateDir: cfg.StateDir, PKIDir: cfg.PKIDir(), TrustDir: f.TrustDir(), UID: uid,
		SignerKeyFile: cfg.SignerKeyFile, SignerSocketDir: filepath.Dir(cfg.SignerSocket), SignerUID: uid}, f.Manifest.HostURI)
	marker := filepath.Join(cfg.StateDir, hostcheck.HostMarkerFile)
	raw, ok := markerOf(cfg.StateDir)
	p.Edit(func(fk *hostchecktest.Fake) {
		if !ok {
			delete(fk.Files, marker)
			delete(fk.Content, marker)
			return
		}
		fk.Content[marker] = raw
	})
	return p
}
