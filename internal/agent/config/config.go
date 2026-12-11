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

// Package config is the per-host agent's configuration: its flags, their
// defaults and validation, the executor it runs with and the development
// enrolment stand-in.
//
// A release build (no virtrigaud_dev build tag) has the no-op executor only
// and reads its trust configuration from the fixed signed-image location; it
// refuses to start when a development-only flag is set, rather than run
// without the refusal a release build promises. A development build can
// choose the fake executor, another trust directory and a development
// enrolment file.
//
// It imports no Kubernetes package.
package config

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"path/filepath"
	"time"

	"github.com/projectbeskar/virtrigaud/internal/agent/executor"
	"github.com/projectbeskar/virtrigaud/internal/agent/inventory"
)

// Defaults.
const (
	// DefaultStateDir is the agent's state directory.
	DefaultStateDir = "/var/lib/virtrigaud-agent"
	// DefaultListenAddress is where the agent serves the Provider.
	DefaultListenAddress = ":9460"
	// DefaultDrainTimeout bounds how long a stop waits for running calls.
	DefaultDrainTimeout = 30 * time.Second
	// DefaultScrubInterval is the period of the operation store's scrub: a
	// read of every record against the store's live-state digest.
	DefaultScrubInterval = time.Hour
	// DefaultInventoryInterval is the period of the host inventory collection.
	DefaultInventoryInterval = 60 * time.Second
	// PKIDirName is the key material directory inside the state directory.
	PKIDirName = "pki"
	// DefaultSignerSocket is the Unix socket of the signer process, which
	// holds the host private key.
	DefaultSignerSocket = "/run/virtrigaud-signer/signer.sock"
	// DefaultSignerUser is the user the signer process runs as.
	DefaultSignerUser = "virtrigaud-signer"
	// DefaultSignerKeyFile is the host private key file. It belongs to the
	// signer's user; the agent only checks that it cannot read it.
	DefaultSignerKeyFile = "/var/lib/virtrigaud-signer/host.key"
	// FakeExecutorDirName is the fake executor's directory inside the state
	// directory (development builds).
	FakeExecutorDirName = "fake-executor"
	// FakeStorageExecutorDirName is the fakestorage executor's directory of
	// fake VMs inside the state directory (development builds).
	FakeStorageExecutorDirName = "fakestorage-executor"
	// CloudHypervisorExecutorDirName is the cloudhypervisor executor's
	// directory of VM records and uid claims inside the state directory
	// (development builds).
	CloudHypervisorExecutorDirName = "cloudhypervisor-executor"
)

// Flag names.
const (
	// FlagStateDir names the state directory flag.
	FlagStateDir = "state-dir"
	// FlagListenAddress names the listen address flag.
	FlagListenAddress = "listen-address"
	// FlagDrainTimeout names the drain timeout flag.
	FlagDrainTimeout = "drain-timeout"
	// FlagScrubInterval names the scrub interval flag.
	FlagScrubInterval = "scrub-interval"
	// FlagInventoryInterval names the host inventory interval flag.
	FlagInventoryInterval = "inventory-interval"
	// FlagSignerSocket names the signer socket flag.
	FlagSignerSocket = "signer-socket"
	// FlagSignerUser names the signer user flag.
	FlagSignerUser = "signer-user"
	// FlagSignerKeyFile names the signer key file flag.
	FlagSignerKeyFile = "signer-key-file"
	// FlagExecutor names the executor flag.
	FlagExecutor = "executor"
	// FlagDevTrustDir names the development-only trust directory flag.
	FlagDevTrustDir = "dev-trust-dir"
	// FlagDevEnrolmentFile names the development-only enrolment file flag.
	FlagDevEnrolmentFile = "dev-enrolment-file"
	// FlagAuditRetainEvents names the development-only audit retention
	// event bound flag.
	FlagAuditRetainEvents = "audit-retain-events"
	// FlagAuditRetainBytes names the development-only audit retention byte
	// bound flag.
	FlagAuditRetainBytes = "audit-retain-bytes"
	// FlagDevStorageConfig names the development-only local storage
	// configuration file flag.
	FlagDevStorageConfig = "dev-storage-config"
	// FlagDevHostHelper names the development-only host helper flag.
	FlagDevHostHelper = "dev-host-helper"
)

// ExecutorNone is the no-op executor's name.
const ExecutorNone = "none"

// ExecutorFake is the development-only fake executor's name.
const ExecutorFake = "fake"

// ExecutorFakeStorage is the development-only executor of fake VMs on real
// local storage (Linux only).
const ExecutorFakeStorage = "fakestorage"

// ExecutorCloudHypervisor is the development-only executor of real
// cloud-hypervisor VMs on real local storage (Linux only).
const ExecutorCloudHypervisor = "cloudhypervisor"

// Values of FlagDevHostHelper.
const (
	// HostHelperOff: the agent does not talk to the host helpers.
	HostHelperOff = "off"
	// HostHelperIdentify: the agent identifies every host helper at start.
	HostHelperIdentify = "identify"
	// HostHelperStorage: the agent identifies every host helper at start,
	// then runs the VM scope watcher and has the filesystem helper set the
	// per-binding project quotas and security labels of its local storage
	// (the fakestorage or cloudhypervisor executor).
	HostHelperStorage = "storage"
)

// ErrDevOnly is returned when a release build is asked for a
// development-only setting.
var ErrDevOnly = errors.New("this setting needs a development build of the agent (virtrigaud_dev build tag)")

// Config is the agent's configuration.
type Config struct {
	// StateDir is the state directory.
	StateDir string
	// ListenAddress is the gRPC listen address.
	ListenAddress string
	// DrainTimeout bounds a graceful stop.
	DrainTimeout time.Duration
	// ScrubInterval is the period of the operation store's scrub. It must be
	// positive: the scrub cannot be switched off, because it is what finds a
	// damaged record that nothing reads.
	ScrubInterval time.Duration
	// InventoryInterval is the period of the host inventory collection, from
	// 30 s to 600 s; zero uses DefaultInventoryInterval.
	InventoryInterval time.Duration
	// SignerSocket is the Unix socket of the signer process; the agent signs
	// only through it.
	SignerSocket string
	// SignerUser is the signer process's user (a name or a numeric uid): the
	// only peer the agent talks to on SignerSocket.
	SignerUser string
	// SignerKeyFile is the host private key file the signer reads. The agent
	// refuses to start when it can read it.
	SignerKeyFile string
	// Executor names the executor: ExecutorNone, or ExecutorFake in a
	// development build.
	Executor string
	// DevTrustDir replaces the trust configuration directory (development
	// builds only; empty uses the signed-image location).
	DevTrustDir string
	// DevEnrolmentFile names the development enrolment file (development
	// builds only).
	DevEnrolmentFile string
	// AuditRetainEvents and AuditRetainBytes bound the audit events the
	// operation store keeps (development builds only; zero uses the store's
	// defaults, opstore.DefaultAuditRetainEvents and
	// DefaultAuditRetainBytes). The system journal is the durable audit
	// record; the store keeps a bounded recent window.
	AuditRetainEvents int
	// AuditRetainBytes bounds the record bytes of the audit events kept.
	AuditRetainBytes int64
	// DevStorageConfig names the local storage configuration file (pools,
	// image sources, the development VM uid range); required by the
	// fakestorage executor (development builds only).
	DevStorageConfig string
	// DevHostHelper says what the agent does with the privileged host
	// helpers at start (development builds only): unset or HostHelperOff,
	// nothing; HostHelperIdentify, ask each helper who it is and refuse to
	// start unless every one authenticates as root and matches the
	// protocol version and the helper configuration; HostHelperStorage,
	// identify them, then wire them into the local storage.
	DevHostHelper string
}

// Register registers the agent's flags on fs with their defaults and returns
// the Config they fill.
func Register(fs *flag.FlagSet) *Config {
	c := &Config{}
	fs.StringVar(&c.StateDir, FlagStateDir, DefaultStateDir, "the agent's state directory (persistent, owned by the agent's user, mode 0700)")
	fs.StringVar(&c.ListenAddress, FlagListenAddress, DefaultListenAddress, "the address the agent serves the Provider on")
	fs.DurationVar(&c.DrainTimeout, FlagDrainTimeout, DefaultDrainTimeout, "how long a stop waits for running calls")
	fs.DurationVar(&c.ScrubInterval, FlagScrubInterval, DefaultScrubInterval, "how often the operation store reads every record to verify it (cannot be disabled)")
	fs.DurationVar(&c.InventoryInterval, FlagInventoryInterval, DefaultInventoryInterval, "how often the agent collects its host inventory (30s to 600s); manifest changes also trigger a collection")
	fs.StringVar(&c.SignerSocket, FlagSignerSocket, DefaultSignerSocket, "the Unix socket of the signer process that holds the host key")
	fs.StringVar(&c.SignerUser, FlagSignerUser, DefaultSignerUser, "the signer process's user (name or uid); the agent talks to no other peer")
	fs.StringVar(&c.SignerKeyFile, FlagSignerKeyFile, DefaultSignerKeyFile, "the host key file the signer reads; the agent refuses to start when it can read it")
	fs.StringVar(&c.Executor, FlagExecutor, ExecutorNone, "the executor: none (every build), fake, fakestorage or cloudhypervisor (development builds only)")
	fs.StringVar(&c.DevTrustDir, FlagDevTrustDir, "", "development builds only: read the trust configuration from this directory")
	fs.StringVar(&c.DevEnrolmentFile, FlagDevEnrolmentFile, "", "development builds only: enrol a fresh store from this file and the host certificate")
	fs.IntVar(&c.AuditRetainEvents, FlagAuditRetainEvents, 0, "development builds only: the newest audit events the operation store keeps (0: 100000); the system journal keeps every event")
	fs.Int64Var(&c.AuditRetainBytes, FlagAuditRetainBytes, 0, "development builds only: the record bytes of the audit events the operation store keeps (0: 32 MiB)")
	fs.StringVar(&c.DevStorageConfig, FlagDevStorageConfig, "", "development builds only: the local storage configuration file (pools, image sources, VM uid range) of the fakestorage and cloudhypervisor executors")
	fs.StringVar(&c.DevHostHelper, FlagDevHostHelper, "", "development builds only: off; identify (at start, identify the privileged host helpers and refuse to start unless each one authenticates and matches); or storage (identify them, then run the VM scope watcher and set the local storage's per-binding project quotas and labels through them; needs --executor=fakestorage or cloudhypervisor)")
	return c
}

// Validate checks the configuration and refuses a development-only setting in
// a release build.
func (c *Config) Validate() error {
	if c.StateDir == "" || !filepath.IsAbs(c.StateDir) || filepath.Clean(c.StateDir) != c.StateDir {
		return fmt.Errorf("--%s must be a clean absolute path", FlagStateDir)
	}
	if c.ListenAddress == "" {
		return fmt.Errorf("--%s is empty", FlagListenAddress)
	}
	if c.SignerSocket == "" || !filepath.IsAbs(c.SignerSocket) || filepath.Clean(c.SignerSocket) != c.SignerSocket {
		return fmt.Errorf("--%s must be a clean absolute path", FlagSignerSocket)
	}
	if c.SignerUser == "" {
		return fmt.Errorf("--%s is empty", FlagSignerUser)
	}
	if c.SignerKeyFile == "" || !filepath.IsAbs(c.SignerKeyFile) || filepath.Clean(c.SignerKeyFile) != c.SignerKeyFile {
		return fmt.Errorf("--%s must be a clean absolute path", FlagSignerKeyFile)
	}
	if c.DrainTimeout <= 0 {
		return fmt.Errorf("--%s must be positive", FlagDrainTimeout)
	}
	if c.ScrubInterval <= 0 {
		return fmt.Errorf("--%s must be positive", FlagScrubInterval)
	}
	if c.InventoryInterval != 0 && (c.InventoryInterval < inventory.MinInterval || c.InventoryInterval > inventory.MaxInterval) {
		return fmt.Errorf("--%s must be between %v and %v", FlagInventoryInterval, inventory.MinInterval, inventory.MaxInterval)
	}
	if _, err := c.TrustDir(); err != nil {
		return err
	}
	switch c.Executor {
	case ExecutorNone:
	case ExecutorFake:
		if !DevBuild {
			return fmt.Errorf("--%s=%s: %w", FlagExecutor, ExecutorFake, ErrDevOnly)
		}
	case ExecutorFakeStorage:
		if !DevBuild {
			return fmt.Errorf("--%s=%s: %w", FlagExecutor, ExecutorFakeStorage, ErrDevOnly)
		}
		if c.DevStorageConfig == "" {
			return fmt.Errorf("--%s=%s needs --%s", FlagExecutor, ExecutorFakeStorage, FlagDevStorageConfig)
		}
	case ExecutorCloudHypervisor:
		if !DevBuild {
			return fmt.Errorf("--%s=%s: %w", FlagExecutor, ExecutorCloudHypervisor, ErrDevOnly)
		}
		if c.DevStorageConfig == "" {
			return fmt.Errorf("--%s=%s needs --%s", FlagExecutor, ExecutorCloudHypervisor, FlagDevStorageConfig)
		}
		// The VMMs are started through the host helpers, and the fence of
		// the disk bindings is the real one (the VM scope).
		if c.DevHostHelper != HostHelperStorage {
			return fmt.Errorf("--%s=%s needs --%s=%s", FlagExecutor, ExecutorCloudHypervisor, FlagDevHostHelper, HostHelperStorage)
		}
	default:
		return fmt.Errorf("--%s=%q is not an executor", FlagExecutor, c.Executor)
	}
	if c.DevEnrolmentFile != "" && !DevBuild {
		return fmt.Errorf("--%s: %w", FlagDevEnrolmentFile, ErrDevOnly)
	}
	if c.DevStorageConfig != "" && !DevBuild {
		return fmt.Errorf("--%s: %w", FlagDevStorageConfig, ErrDevOnly)
	}
	if c.DevHostHelper != "" {
		if !DevBuild {
			return fmt.Errorf("--%s: %w", FlagDevHostHelper, ErrDevOnly)
		}
		switch c.DevHostHelper {
		case HostHelperOff, HostHelperIdentify:
		case HostHelperStorage:
			if c.Executor != ExecutorFakeStorage && c.Executor != ExecutorCloudHypervisor {
				return fmt.Errorf("--%s=%s needs --%s=%s or %s", FlagDevHostHelper, HostHelperStorage, FlagExecutor, ExecutorFakeStorage, ExecutorCloudHypervisor)
			}
		default:
			return fmt.Errorf("--%s=%q is not %s, %s or %s", FlagDevHostHelper, c.DevHostHelper, HostHelperOff, HostHelperIdentify, HostHelperStorage)
		}
	}
	for name, v := range map[string]int64{FlagAuditRetainEvents: int64(c.AuditRetainEvents), FlagAuditRetainBytes: c.AuditRetainBytes} {
		switch {
		case v < 0:
			return fmt.Errorf("--%s must not be negative", name)
		case v > 0 && !DevBuild:
			return fmt.Errorf("--%s: %w", name, ErrDevOnly)
		}
	}
	return nil
}

// PKIDir is the key material directory.
func (c *Config) PKIDir() string { return filepath.Join(c.StateDir, PKIDirName) }

// TrustDir is the trust configuration directory.
func (c *Config) TrustDir() (string, error) { return trustDir(c.DevTrustDir) }

// Executor is what the agent runs operations with and stops VMs with.
type Executor interface {
	executor.Executor
	executor.Stopper
}

// NewExecutor returns the configured executor.
func (c *Config) NewExecutor() (Executor, error) {
	return newExecutor(c, filepath.Join(c.StateDir, FakeExecutorDirName))
}

// DevEnrolment is the development enrolment stand-in for what the host
// certificate does not carry: the first enrolment's start epoch and any
// predecessors the store never held. The enrolment record itself (enrolment
// id, Provider uid, install id) is always derived from the host certificate;
// without this file a fresh store starts at epoch 1.
type DevEnrolment struct {
	// StartEpoch is the epoch counter the enrolment starts at: the counter
	// of the manager's development enrolment file. At least 1.
	StartEpoch uint64
	// Predecessors are earlier enrolment ids of this host, never activated
	// in this store.
	Predecessors [][]byte
}

// devEnrolmentFile is the JSON form of a development enrolment file:
//
//	{"startEpoch": 2, "predecessors": ["<32 hex>"]}
type devEnrolmentFile struct {
	StartEpoch   uint64   `json:"startEpoch"`
	Predecessors []string `json:"predecessors"`
}

// ParseDevEnrolment parses a development enrolment file. Unknown fields and
// trailing data are refused; startEpoch must be at least 1 and every
// predecessor 32 hexadecimal characters.
func ParseDevEnrolment(data []byte) (*DevEnrolment, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var f devEnrolmentFile
	if err := dec.Decode(&f); err != nil {
		return nil, fmt.Errorf("parse development enrolment file: %w", err)
	}
	if dec.More() {
		return nil, errors.New("parse development enrolment file: trailing data")
	}
	if f.StartEpoch == 0 {
		return nil, errors.New("parse development enrolment file: startEpoch must be at least 1")
	}
	out := &DevEnrolment{StartEpoch: f.StartEpoch}
	for i, p := range f.Predecessors {
		b, err := hex.DecodeString(p)
		if err != nil || len(b) != 16 {
			return nil, fmt.Errorf("parse development enrolment file: predecessors[%d] is not 32 hexadecimal characters", i)
		}
		out.Predecessors = append(out.Predecessors, b)
	}
	return out, nil
}

// LoadDevEnrolment reads the development enrolment file; nil when none is
// configured. A release build refuses a configured file.
func (c *Config) LoadDevEnrolment() (*DevEnrolment, error) {
	if c.DevEnrolmentFile == "" {
		return nil, nil
	}
	return loadDevEnrolment(c.DevEnrolmentFile)
}
