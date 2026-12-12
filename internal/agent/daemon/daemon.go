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

// Package daemon runs the per-host agent: its start-up sequence, its gRPC
// server and its signal handling.
//
// # Start-up order
//
//  0. Host checks (package hostcheck): initial namespaces, cgroup v2, a
//     private state directory owned by the agent's user on persistent
//     storage, private key material, a trust configuration the agent cannot
//     write; then the trust configuration and the host identity are loaded
//     and the state directory's provisioning marker must name the host. Any
//     failure refuses the start; nothing on the host is changed.
//  1. The single-writer lock of the operation store: a second agent on the
//     same state directory exits.
//  2. The store opens with full fsync, a schema check (a store that needs a
//     newer agent refuses the start, naming the version) and
//  3. its local continuity checks (chain, anchor log, marker, quarantine
//     record). A store that fails them is quarantined: it answers reads and
//     refuses every mutation.
//  4. The clock floor is read and raised from the host's own clocks. A
//     floor that is missing for an enrolled store, or unreadable, quarantines
//     the store (inconsistent_store: a state file beside a store that
//     verifies is gone or damaged, like a missing store marker).
//  5. The server starts serving in the unattested state: reads, Hello and
//     GetHostInfo answer; every mutation is refused UNATTESTED. Nothing is
//     committed before step 6. A development build then awaits its
//     attestation against the manager's host ledger (HostAuthority Challenge
//     and Attest; see package server): systemd is notified READY=1 with the
//     status "awaiting attestation", and steps 6 to 8 run only once the
//     first attestation was applied. The only commits before it are those
//     without which the agent could sign no answer at all, so could never be
//     attested: when the store's active enrolment is not the one the host
//     certificate carries, continuity is established, the clock floor
//     committed and the store enrolled (step 6) before the attestation; no
//     operation step runs and recovery still waits for it. The first
//     attestation a store ever receives commits too, once its ledger
//     position passed the checks: the store's attestation record, preceded,
//     when continuity is not established yet, by step 6 up to recovery (see
//     attestation.Attest). An attestation
//     that quarantines the store ends the start-up as a quarantine. A
//     release build does not take part in the ledger protocol and runs
//     steps 6 to 8 at once.
//  6. Continuity is established (with the local store, the checks of step
//     3). The store's active enrolment is brought to the one the host
//     certificate carries (syncEnrolment): a fresh store is enrolled, and a
//     store with another or no active enrolment is re-enrolled, which
//     freezes the previous enrolment's open operations first. A release
//     build does neither of the certificate-derived steps: it enrols a fresh
//     store only from a development enrolment (never set outside tests), and
//     otherwise leaves answers unsigned.
//  7. Recovery resolves every interrupted operation by the store's recovery
//     table. A development build starts a runner for every operation that
//     recovery left runnable, so that no operation stays running without
//     one.
//  8. Ready: systemd is notified (READY=1), and the trust state turns
//     READY. A development build then serves the operation path: it
//     verifies each mutating call's operation grant, has the operation store
//     admit it, runs it through the configured executor and answers
//     TaskStatus and Describe from the store (see package server). A release
//     build refuses every mutation (Unimplemented).
//
// A quarantined store also notifies READY=1, with the quarantine in STATUS=,
// so that systemd keeps the agent running to answer reads instead of
// restarting it.
//
// # Scrub
//
// While the agent runs, the operation store is scrubbed every
// --scrub-interval (default one hour; it cannot be switched off, because the
// scrub is what finds a damaged record that nothing reads). A scrub reads
// every record, compares their digest sum with the store's recorded live-state
// digest and verifies the chain's commitment to it. One goroutine runs it, so
// scrubs never overlap, and it stops with the agent's context. A scrub that
// finds damage quarantines the store (journal_corrupt): the loss is logged and
// the service status shows it, like any other quarantine.
//
// # Compaction
//
// A development build compacts the operation store (opstore.Store.Compact)
// once the agent is ready, then every DefaultCompactEvery, and at once when
// the store reaches three quarters of its size threshold (see compactLoop).
// A release build runs no operation and does not compact.
//
// # Signals
//
// SIGTERM or SIGINT drains: the server stops accepting calls and waits for
// running calls up to the drain timeout, the clock floor is saved, the store
// is closed, and the process exits 0. A stop during recovery cancels it; the
// next start resumes it. SIGHUP reloads the key material and the trust
// configuration after checking them again; a reload that fails, or that
// names another host, or a new enrolment of this host that the store refuses
// (an enrolment id it has used before), keeps the running credentials. A
// certificate that names a new enrolment of this host re-enrols the store
// first, then replaces the credentials.
package daemon

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/go-logr/logr"

	"github.com/projectbeskar/virtrigaud/internal/agent/answer"
	"github.com/projectbeskar/virtrigaud/internal/agent/clockfloor"
	"github.com/projectbeskar/virtrigaud/internal/agent/config"
	"github.com/projectbeskar/virtrigaud/internal/agent/enrol"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostcheck"
	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/agent/inventory"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	"github.com/projectbeskar/virtrigaud/internal/agent/runner"
	"github.com/projectbeskar/virtrigaud/internal/agent/server"
	"github.com/projectbeskar/virtrigaud/internal/agent/signer"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage"
	"github.com/projectbeskar/virtrigaud/internal/agent/systemd"
	"github.com/projectbeskar/virtrigaud/internal/agent/trust"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
	"github.com/projectbeskar/virtrigaud/internal/operation/grantverify"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// DefaultObserveEvery is the period at which the clock floor is raised.
const DefaultObserveEvery = 5 * time.Second

// ReasonIdentityInvalid is the start refusal reason for a trust
// configuration or host identity that does not load.
const ReasonIdentityInvalid = "IdentityInvalid"

// ReasonSignerUnavailable is the start refusal reason for a signer process
// that cannot be reached, is not the signer's user, or does not serve a key
// of the host certificate. The agent cannot sign without it and starts
// nothing.
const ReasonSignerUnavailable = "SignerUnavailable"

// ReasonExecutorChanged is the start refusal reason for a store that was last
// started with another executor and cannot be served by this one: it holds
// storage records, or an enrolment has an operation that is not terminal (a
// development build only; a release build runs no executor).
const ReasonExecutorChanged = "ExecutorChanged"

// ReasonStorageConfig is the start refusal reason for a fakestorage executor
// whose local storage configuration cannot be read (development builds
// only).
const ReasonStorageConfig = "StorageConfigInvalid"

// ReasonExecutorUnverified is the start refusal reason for a store whose
// executor check could not read the store. The agent starts nothing it cannot
// verify, and records no executor for the run.
const ReasonExecutorUnverified = "ExecutorUnverified"

// executorsWithStorage names the executors that keep the storage records they
// find in the store: only the development fakestorage and cloudhypervisor
// executors (a development build on Linux). A store that holds a pool,
// binding or storage operation record is refused for every other executor,
// so that an executor that does not know them never answers for the disks
// they describe.
var executorsWithStorage = map[string]bool{config.ExecutorFakeStorage: config.DevBuild, config.ExecutorCloudHypervisor: config.DevBuild}

// executorPlanVersion is the version of the plans the agent's executors
// return. It changes when a plan of any executor changes in a way an
// operation already in progress could not follow.
const executorPlanVersion uint32 = 2

// signerPollEvery is the pause between start-up attempts to reach the
// signer. The start waits for the signer without a limit, in a not-ready
// state that the service status names, because the signer is a separate unit
// that may be down for as long as it takes to restart or repair it, and an
// agent that exited instead would exhaust its start rate limit and stay
// failed. A variable so that this package's tests can shorten it.
var signerPollEvery = 2 * time.Second

// signerWaitLogEvery is the shortest interval between two log lines about a
// signer that is not there yet.
const signerWaitLogEvery = 30 * time.Second

// signerWaitStatus is the notification while the start waits for the
// signer: READY=1 with a status line. The wait can last as long as the signer
// is down, and an agent that sent nothing would hold up the boot
// (multi-user.target) and `systemctl start` for as long. Nothing is served
// while it waits: the agent has not opened its listener or its store, so
// "ready" here means the unit has started and is waiting, never that it
// answers; every call fails (connection refused) until the signer arrives,
// which is failing closed. READY=1 is sent again, with the trust state, when
// the start-up sequence ends.
const (
	// signerStartingStatus replaces the waiting status once the signer is
	// reached.
	signerStartingStatus = "STATUS=starting"
	signerWaitStatus     = systemd.NotifyReady + "\nSTATUS=waiting for the host key signer"
	signerWaitMessage    = "waiting for the host key signer"
)

// ErrRunPanicked is returned by Run after an operation run panicked: the
// agent drained and stopped, and its next start's recovery resolves the
// interrupted operation.
var ErrRunPanicked = errors.New("an operation run panicked")

// ErrStartRefused is wrapped by every refused start.
var ErrStartRefused = errors.New("the agent refused to start")

// FloorSources replace the clock floor's clock sources; nil fields use the
// host's own.
type FloorSources struct {
	// Wall is the wall clock.
	Wall grantverify.Clock
	// Boot reads CLOCK_BOOTTIME.
	Boot clockfloor.BootClock
	// BootID reads the boot_id.
	BootID clockfloor.BootIDSource
	// TimeNS checks the time namespace.
	TimeNS clockfloor.TimeNamespaceCheck
	// Raw reads CLOCK_MONOTONIC_RAW (the corroborated rules of a host in
	// fencing mode).
	Raw clockfloor.RawClock
}

// Hooks are test hooks. Production code sets none.
type Hooks struct {
	// BeforeRecover runs just before recovery (step 7).
	BeforeRecover func(ctx context.Context)
	// Started receives the trust state once the start-up sequence ends.
	Started func(state providerv1.AgentState)
	// RenewalStep runs at each step of a certificate activation
	// (RenewalStep* constants); an error stops the activation there, as a
	// crash would.
	RenewalStep func(step string) error
	// HealConnected runs when a tick that finishes an interrupted
	// activation has reached the signer, before it takes the renewal lock.
	HealConnected func()
	// AwaitingAttestation runs when a development build starts awaiting its
	// first attestation (step 5), once the server answers.
	AwaitingAttestation func()
	// JournalPoint, in a development build, runs at every crash point of
	// the operation store's journal and never crashes it (the
	// development crash hook of DevCrashEnv still does). Power-loss replay
	// tests use it to pause the agent and mark their device logs at commit
	// boundaries. It runs synchronously with the journal store's lock
	// (journal.Store.mu) held, and at journal.PointBeforeStoreCommit also
	// inside the bbolt write transaction: it must not call the agent or its
	// store. A release build refuses it at start, like every hook, and its
	// journal hook set ignores it.
	JournalPoint func(p journal.Point)
}

// Options configures Run.
//
// Probe, UID, SignerUID, Listener, TrustDir, TrustFileOwner, JournalFS, Floor, Hooks and
// Now are test overrides: they replace what the host itself provides, the
// agent binary never sets them, and a release build refuses to start when
// any of them is set.
type Options struct {
	// Config is the validated configuration. Required.
	Config *config.Config
	// Executor runs operations. Required.
	Executor config.Executor
	// DevEnrolment is the development enrolment stand-in: the start epoch
	// and the predecessors of a store's first enrolment. Nil: epoch 1, no
	// predecessors. The enrolment record itself always comes from the host
	// certificate.
	DevEnrolment *config.DevEnrolment
	// Notifier receives systemd notifications; nil sends none. When it is
	// also a file descriptor store (systemd.SocketNotifier is), the
	// cloudhypervisor executor keeps its VMs' output pipes in it.
	Notifier systemd.Notifier
	// HeldFDs are the descriptors systemd gave back from the agent's file
	// descriptor store at start (systemd.ListenFDs). The cloudhypervisor
	// executor takes its VMs' output pipes; every other one is closed and
	// dropped from the store.
	HeldFDs []systemd.NamedFD
	// Log is the agent's logger: one structured line per start-up step,
	// refusal, quarantine and operation event; never request bytes, keys or
	// secrets.
	Log logr.Logger
	// Version is the agent's build version.
	Version string
	// ObserveEvery is the clock floor's raise period; zero uses
	// DefaultObserveEvery.
	ObserveEvery time.Duration

	// Probe reads the host for the start-up checks (test override); nil
	// uses hostcheck.System.
	Probe hostcheck.Probe
	// UID is the agent user's id, the owner the state directory and the key
	// material must have (test override); nil uses the process's effective
	// uid.
	UID *uint32
	// SignerUID is the signer user's id (test override); nil resolves
	// Config.SignerUser.
	SignerUID *uint32
	// AllowSignerSameUser lets the signer's user be the agent's own (test
	// override): a signer that is the agent's user protects nothing, so the
	// agent refuses it otherwise. Root is always refused.
	AllowSignerSameUser bool
	// Listener replaces listening on Config.ListenAddress (test override).
	Listener net.Listener
	// TrustDir replaces the configured trust directory, for example the
	// trust directory of a test PKI (test override).
	TrustDir string
	// TrustFileOwner replaces root as the owner the trust configuration's
	// files must have (test override).
	TrustFileOwner *uint32
	// JournalFS replaces the journal's file system (test override).
	JournalFS journal.FS
	// Floor replaces the clock floor's sources (test override).
	Floor FloorSources
	// Hooks are test hooks (test override).
	Hooks Hooks
	// InventoryRoot is a directory the host inventory reads its manifests,
	// extensions and components under, in place of the host's root (test
	// override).
	InventoryRoot string
	// Now is the clock for certificate validity at load and reload (test
	// override); nil uses time.Now.
	Now func() time.Time
	// StepDeadlines bounds each operation step's run per kind (test
	// override); nil uses opstore.DefaultStepDeadline for every kind.
	StepDeadlines map[providerv1.OperationKind]time.Duration
	// CompactEvery replaces DefaultCompactEvery, the period of the store
	// compaction (test override).
	CompactEvery time.Duration
	// MaxStoreBytes replaces opstore.DefaultMaxStoreBytes, the store size
	// above which new operations are refused (test override).
	MaxStoreBytes int64
}

// agentState is what the server reads about the agent.
type agentState struct {
	store *opstore.Store
	floor atomic.Pointer[clockfloor.Floor]
	// renewal is the certificate renewal (nil: none, a release build).
	renewal *renewer
	// auth is the attestation against the manager's host ledger (nil: none,
	// a release build).
	auth *attestation
}

// attestation is the server's Authority in a development build: the
// operation store's attestation, which also tells the start-up when the
// first attestation was decided (applied, or quarantined the store).
type attestation struct {
	st      *opstore.Store
	decided chan struct{}
	once    sync.Once
	// prepare carries a request to the start-up goroutine to run prepare
	// (continuity, the clock floor and the enrolment from the certificate),
	// which answers on the request's channel whether the store can commit.
	prepare chan chan bool
	// stopped is closed when the start-up goroutine no longer serves
	// prepare requests.
	stopped chan struct{}
}

// newAttestation returns the attestation of st.
func newAttestation(st *opstore.Store) *attestation {
	return &attestation{st: st, decided: make(chan struct{}), prepare: make(chan chan bool), stopped: make(chan struct{})}
}

// Attestation implements server.Authority.
func (a *attestation) Attestation() (opstore.Attestation, bool) { return a.st.Attestation() }

// Attest implements server.Authority: opstore.Store.Attest, and the first
// attestation applied or a quarantine it recorded ends the wait of the
// start-up.
//
// The first attestation of a store that records none must commit the
// store's attestation record before it is applied. When the store has not
// established continuity yet (an enrolled store restarted before its first
// attestation ever), opstore.Store.Attest checked the ledger position,
// changed nothing and returned opstore.ErrContinuityPending: the start-up
// goroutine then runs prepare (the commits that precede any other: the
// continuity, the clock floor, the enrolment), and the attestation is
// applied again. When prepare fails, the attestation fails and no session
// exists.
func (a *attestation) Attest(ctx context.Context, r opstore.AttestRequest) (opstore.AttestResult, error) {
	res, err := a.st.Attest(ctx, r)
	if errors.Is(err, opstore.ErrContinuityPending) && a.runPrepare(ctx) {
		res, err = a.st.Attest(ctx, r)
	}
	if err == nil && (res.First || res.Quarantined != "") {
		a.once.Do(func() { close(a.decided) })
	}
	return res, err
}

// runPrepare asks the start-up goroutine to run prepare and reports whether
// the store can commit. It reports false when ctx ends or the start-up
// goroutine stopped first.
func (a *attestation) runPrepare(ctx context.Context) bool {
	reply := make(chan bool, 1)
	select {
	case a.prepare <- reply:
	case <-ctx.Done():
		return false
	case <-a.stopped:
		return false
	}
	select {
	case ok := <-reply:
		return ok
	case <-ctx.Done():
		return false
	case <-a.stopped:
		return false
	}
}

// LedgerMark implements server.Authority: opstore.Store.LedgerMark.
func (a *attestation) LedgerMark(ctx context.Context, r opstore.LedgerMarkRequest) (opstore.LedgerMarkResult, error) {
	return a.st.LedgerMark(ctx, r)
}

// RetireIfUnknown implements server.Authority: opstore.Store.RetireIfUnknown.
func (a *attestation) RetireIfUnknown(ctx context.Context, r opstore.RetireRequest) (opstore.RetireResult, error) {
	return a.st.RetireIfUnknown(ctx, r)
}

// Backlog implements server.Authority: opstore.Store.Backlog.
func (a *attestation) Backlog() opstore.LedgerBacklog { return a.st.Backlog() }

// Activate implements server.Authority: opstore.Store.Activate.
func (a *attestation) Activate(ctx context.Context, r opstore.ActivateRequest) (opstore.ActivateResult, error) {
	return a.st.Activate(ctx, r)
}

// Admin implements server.Authority: opstore.Store.Admin.
func (a *attestation) Admin(ctx context.Context, r opstore.AdminRequest) (opstore.AdminResult, error) {
	return a.st.Admin(ctx, r)
}

// Inherited implements server.Authority: opstore.Store.Inherited.
func (a *attestation) Inherited(ctx context.Context, after []byte) ([]opstore.InheritedOp, bool, error) {
	return a.st.Inherited(ctx, after)
}

// TimeSync implements server.Authority: opstore.Store.TimeSync.
func (a *attestation) TimeSync(ctx context.Context, r opstore.TimeSyncRequest) (opstore.TimeSyncResult, error) {
	return a.st.TimeSync(ctx, r)
}

// ClockPins implements server.Authority: opstore.Store.ClockPins.
func (a *attestation) ClockPins(ctx context.Context) (reset, timePins []grantverify.ClockPin, ok bool, err error) {
	return a.st.ClockPins(ctx)
}

// ClockResetApplied implements server.Authority:
// opstore.Store.ClockResetApplied.
func (a *attestation) ClockResetApplied(ctx context.Context, digest []byte) (bool, error) {
	return a.st.ClockResetApplied(ctx, digest)
}

// ClockReset implements server.Authority: opstore.Store.ClockReset.
func (a *attestation) ClockReset(ctx context.Context, r opstore.ClockResetRequest) (opstore.ClockResetResult, error) {
	return a.st.ClockReset(ctx, r)
}

// errNoCorroboratedFloor: the agent has no clock floor under the
// corroborated rules.
var errNoCorroboratedFloor = errors.New("the host has no clock floor under the corroborated rules")

var _ server.Corroborator = (*agentState)(nil)

// Stamp implements server.Corroborator: the clock floor's Stamp (the zero
// stamp, which corroborates nothing, without a floor).
func (a *agentState) Stamp() clockfloor.Stamp {
	if f := a.floor.Load(); f != nil {
		return f.Stamp()
	}
	return clockfloor.Stamp{}
}

// BeginCatchUp implements server.Corroborator.
func (a *agentState) BeginCatchUp(at clockfloor.Stamp, issuedAt time.Time) (*clockfloor.CatchUpPlan, error) {
	f := a.floor.Load()
	if f == nil {
		return nil, errNoCorroboratedFloor
	}
	return f.BeginCatchUp(at, issuedAt)
}

// Status implements server.Corroborator: the clock floor's status (the
// zero status without a floor).
func (a *agentState) Status() clockfloor.Status {
	if f := a.floor.Load(); f != nil {
		return f.Status()
	}
	return clockfloor.Status{}
}

// BeginReset implements server.Corroborator.
func (a *agentState) BeginReset(resetFloor time.Time) (*clockfloor.CatchUpPlan, error) {
	f := a.floor.Load()
	if f == nil {
		return nil, errNoCorroboratedFloor
	}
	return f.BeginReset(resetFloor)
}

// Alarms implements server.Corroborator: the clock floor's alarms.
func (a *agentState) Alarms() clockfloor.Alarms {
	if f := a.floor.Load(); f != nil {
		return f.Status().Alarms
	}
	return 0
}

var _ server.Authority = (*attestation)(nil)

var _ server.Agent = (*agentState)(nil)

// HostView implements server.Agent.
func (a *agentState) HostView(ctx context.Context, continuitySeq uint64) (opstore.HostView, error) {
	return a.store.HostView(ctx, continuitySeq)
}

// TrustState implements server.Agent. A store that is ready and recovered
// reports READY only while nothing keeps the host from running operations
// (UnattestedCause); otherwise it reports UNATTESTED. The signed answer
// carries no state reason for these causes: they reach the operator through
// the service status and the logs, and a refused call through its ErrorInfo
// metadata.
func (a *agentState) TrustState() (providerv1.AgentState, string) {
	st, lost := a.store.Journal().State()
	state, reason := answer.StoreState(st, lost, a.store.Recovered())
	if state == providerv1.AgentState_AGENT_STATE_READY && a.UnattestedCause() != "" {
		return providerv1.AgentState_AGENT_STATE_UNATTESTED, ""
	}
	return state, reason
}

// StoreCapacity implements server.Agent: how full the store is, in a
// development build; not measured (the zero Capacity, answered NOT_MEASURED
// to a request that asks for it) in a release build, which runs no
// operation.
func (a *agentState) StoreCapacity() opstore.Capacity {
	if !config.DevBuild {
		return opstore.Capacity{}
	}
	return a.store.Capacity()
}

// UnattestedCause implements server.Agent: why a ready store still refuses
// operations, or "".
func (a *agentState) UnattestedCause() string {
	if st, _ := a.store.Journal().State(); st == journal.StateLost {
		return "" // a quarantine says why
	}
	if a.store.Freezing() {
		return server.CauseFreezeIncomplete
	}
	if a.renewal.activationIncomplete() {
		return server.CauseRenewalIncomplete
	}
	if a.auth != nil {
		if _, ok := a.auth.Attestation(); !ok {
			return server.CauseAwaitingAttestation
		}
	}
	switch a.ClockFloorState() {
	case clockfloor.StateOK:
		return ""
	case clockfloor.StateClockFloorAhead:
		return server.CauseClockFloorAhead
	}
	return server.CauseClockFloorUnavailable
}

// ClockFloorState implements server.Agent.
func (a *agentState) ClockFloorState() clockfloor.StateKind {
	f := a.floor.Load()
	if f == nil {
		return ""
	}
	return f.Status().State
}

// ClockFloor implements server.Agent.
func (a *agentState) ClockFloor() time.Time {
	f := a.floor.Load()
	if f == nil {
		return time.Time{}
	}
	return f.Status().Floor
}

// Start-up progress in the service status (development builds only).
const (
	statusOpening    = "STATUS=opening the operation store"
	statusRecovering = "STATUS=establishing continuity and recovering interrupted operations"
	// statusAwaiting is sent with READY=1 while a development build awaits
	// its first attestation: the unit has started and answers reads, and
	// the wait lasts as long as no manager attests it.
	statusAwaiting = systemd.NotifyReady + "\nSTATUS=awaiting attestation by the manager; operations are refused until then"
)

// allowTestOverrides lets this package's tests use the test overrides of
// Options in a release build; only export_test.go sets it.
var allowTestOverrides = false

// testOverrides names the Options fields that replace what the host itself
// provides. A release build refuses every one of them: the agent binary
// never sets them.
func (o Options) testOverrides() []string {
	var set []string
	for name, on := range map[string]bool{
		"Probe": o.Probe != nil, "UID": o.UID != nil, "SignerUID": o.SignerUID != nil, "AllowSignerSameUser": o.AllowSignerSameUser, "TrustDir": o.TrustDir != "", "JournalFS": o.JournalFS != nil,
		"TrustFileOwner": o.TrustFileOwner != nil, "InventoryRoot": o.InventoryRoot != "", "Listener": o.Listener != nil, "Now": o.Now != nil,
		"Floor": o.Floor.Wall != nil || o.Floor.Boot != nil || o.Floor.BootID != nil || o.Floor.TimeNS != nil || o.Floor.Raw != nil, "Hooks": o.Hooks.BeforeRecover != nil || o.Hooks.Started != nil || o.Hooks.RenewalStep != nil || o.Hooks.HealConnected != nil || o.Hooks.AwaitingAttestation != nil || o.Hooks.JournalPoint != nil,
		"StepDeadlines": o.StepDeadlines != nil, "CompactEvery": o.CompactEvery != 0, "MaxStoreBytes": o.MaxStoreBytes != 0,
	} {
		if on {
			set = append(set, name)
		}
	}
	sort.Strings(set)
	return set
}

// daemon is one run of the agent.
type daemon struct {
	// executorChecked is set when the executor check passed for this run.
	executorChecked atomic.Bool
	o               Options
	log             logr.Logger
	uid             uint32
	// signerUID is the signer process's user: the only peer the agent signs
	// through.
	signerUID uint32
	// trustOwner is the owner the trust configuration's files must have:
	// root.
	trustOwner uint32
	trustDir   string
	creds      *server.CredentialStore
	notifier   systemd.Notifier
	// started is set once the start-up sequence ended and READY was sent: a
	// scrub before it leaves the status to the start-up notification.
	started atomic.Bool
	// pendingEnrolLog is the enrolment log line syncEnrolment left, written
	// by logEnrolment once the credentials naming the enrolment are in use.
	// Used only by the goroutine that runs the start-up and the reloads.
	pendingEnrolLog func()
	// renewal is the certificate renewal; nil in a release build.
	renewal *renewer
	// agent is what the server reads about the agent, once the store is
	// open.
	agent *agentState
	// stor is the local storage of the fakestorage executor; nil for every
	// other executor (and in a release build).
	stor *agentStorage
}

// Run runs the agent until ctx ends or a stop signal arrives on signals, and
// returns nil after a graceful stop. It returns an error wrapping
// ErrStartRefused when a start-up check refuses, and an error when the store
// cannot be opened (another agent holds it, or it needs a newer agent).
func Run(ctx context.Context, o Options, signals <-chan os.Signal) error {
	if o.Config == nil || o.Executor == nil {
		return errors.New("run agent: configuration and executor are required")
	}
	d := &daemon{o: o, log: o.Log, notifier: o.Notifier}
	if d.o.Probe == nil {
		d.o.Probe = hostcheck.System{}
	}
	if d.notifier == nil {
		d.notifier = systemd.SocketNotifier{}
	}
	if d.o.Now == nil {
		d.o.Now = time.Now
	}
	if d.o.ObserveEvery == 0 {
		d.o.ObserveEvery = DefaultObserveEvery
	}
	if d.o.JournalFS == nil {
		d.o.JournalFS = journal.OSFS{}
	}
	if set := o.testOverrides(); len(set) > 0 && !config.DevBuild && !allowTestOverrides {
		return fmt.Errorf("%w: %v can be set only in a development build", ErrStartRefused, set)
	}
	d.uid = d.o.Probe.EUID()
	if o.UID != nil {
		d.uid = *o.UID
	}
	if o.TrustFileOwner != nil {
		d.trustOwner = *o.TrustFileOwner
	}
	var err error
	if o.SignerUID != nil {
		d.signerUID = *o.SignerUID
	} else if d.signerUID, err = signer.ResolveUID(o.Config.SignerUser); err != nil {
		return fmt.Errorf("%w: %s: %v", ErrStartRefused, ReasonSignerUnavailable, err)
	}
	if d.trustDir, err = o.Config.TrustDir(); err != nil {
		return fmt.Errorf("%w: %v", ErrStartRefused, err)
	}
	if o.TrustDir != "" {
		d.trustDir = o.TrustDir
	}

	runCtx, stop := context.WithCancel(ctx)
	defer stop()
	reload := make(chan struct{}, 1)
	go func() {
		for {
			select {
			case <-runCtx.Done():
				return
			case sig, ok := <-signals:
				if !ok {
					return
				}
				if sig == syscall.SIGHUP {
					select {
					case reload <- struct{}{}:
					default:
					}
					continue
				}
				d.log.Info("stop requested", "signal", sig.String())
				stop()
			}
		}
	}()
	return d.run(runCtx, reload)
}

// run is the start-up sequence and the main loop.
func (d *daemon) run(ctx context.Context, reload <-chan struct{}) error {
	// Step 0: host checks, trust configuration, identity.
	creds, err := d.loadCredentials(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return nil // stopped while waiting for the signer
		}
		reason := ReasonIdentityInvalid
		if f, ok := hostcheck.AsFailure(err); ok {
			reason = f.Reason
		} else if errors.Is(err, signer.ErrSigner) {
			reason = ReasonSignerUnavailable
		}
		d.log.Error(err, "start refused", "reason", reason)
		return fmt.Errorf("%w: %s: %v", ErrStartRefused, reason, err)
	}
	d.creds = server.NewCredentialStore(creds)
	d.log.Info("host checks passed", "host", creds.Identity.HostURI)
	// The privileged host helpers (development builds, when asked): each
	// one must authenticate and match before the agent serves anything.
	helpers, err := d.checkHostHelpers(ctx)
	if err != nil {
		d.log.Error(err, "start refused", "reason", hostcheck.ReasonUnsupportedHost)
		return fmt.Errorf("%w: %s: %v", ErrStartRefused, hostcheck.ReasonUnsupportedHost, err)
	}
	var renewals server.Renewals
	if config.DevBuild {
		d.renewal = newRenewer(ctx, d)
		renewals = d.renewal
	}

	// Steps 1 to 3: single writer, open, local continuity checks. A large
	// store takes a while to open; the service status says what start-up
	// is doing until READY=1.
	if config.DevBuild {
		_ = d.notifier.Notify(statusOpening)
	}
	hooks, rotate := devJournalHooks(d.log, d.o.Hooks.JournalPoint)
	// The fakestorage executor's local storage (development builds): its
	// buckets, its discard hook and its step deadlines go into the store's
	// options.
	stor, err := d.newStorage(helpers)
	if err != nil {
		d.log.Error(err, "start refused", "reason", ReasonStorageConfig)
		return fmt.Errorf("%w: %s: %v", ErrStartRefused, ReasonStorageConfig, err)
	}
	d.stor = stor
	d.releaseHeldFDs()
	var opened *opstore.Store
	deadlines := stor.stepDeadlines(d.o.StepDeadlines)
	st, err := opstore.Open(ctx, opstore.Options{
		Journal: scopeJournalOptions(d.o.Config.DevHostHelper, stor.journalOptions(journal.Options{Dir: d.o.Config.StateDir, FS: d.o.JournalFS, Events: d.journalEvent,
			Hooks: hooks, AnchorRotateBytes: rotate, LedgerRetention: config.DevBuild})),
		Executor: d.o.Executor,
		BeforeDiscard: stor.beforeDiscard(func() *journal.Store {
			if opened == nil {
				return nil
			}
			return opened.Journal()
		}),
		Audit:         d.auditEvent,
		StepTrace:     d.stepEvent,
		StepDeadlines: deadlines,
		MaxStoreBytes: d.o.MaxStoreBytes,
		ReplayAudit:   config.DevBuild,
		// A development build speaks the host ledger protocol: no accepted
		// operation starts before the ledger mark covers its acceptance.
		LedgerGate: config.DevBuild,
		// A development build implements host-scoped fencing: the store
		// keeps the fencing state of a fencing-mode enrolment (journal
		// schema 4). A release build cannot load a fencing-mode
		// certificate at all.
		Fencing:           config.DevBuild,
		AuditRetainEvents: d.o.Config.AuditRetainEvents,
		AuditRetainBytes:  d.o.Config.AuditRetainBytes,
	})
	if err != nil {
		if ctx.Err() != nil {
			return nil
		}
		switch {
		case errors.Is(err, journal.ErrLocked):
			d.log.Error(err, "another agent holds the state directory")
		case errors.Is(err, journal.ErrSchemaTooNew):
			d.log.Error(err, "the operation store needs a newer agent")
		default:
			d.log.Error(err, "the operation store cannot be opened")
		}
		return fmt.Errorf("open the operation store: %w", err)
	}
	opened = st
	// The executor is part of the store's recorded state: another one is
	// refused while it could answer wrongly for effects the first one made.
	if err := d.checkExecutor(ctx, st); err != nil {
		_ = st.Close()
		reason := ReasonExecutorUnverified
		if errors.Is(err, opstore.ErrExecutorChanged) {
			reason = ReasonExecutorChanged
		}
		d.log.Error(err, "start refused", "reason", reason)
		return fmt.Errorf("%w: %s: %v", ErrStartRefused, reason, err)
	}
	// A write in the key material directory that was killed leaves a
	// temporary file that nothing else removes. The store's lock is held, so
	// no write of this agent's is in flight.
	if config.DevBuild {
		if removed := enrol.RemoveStrayTemps(d.o.Config.PKIDir()); len(removed) > 0 {
			d.log.Info("removed temporary files left by an interrupted write", "directory", d.o.Config.PKIDir(), "files", removed)
		}
	}
	// Orphan storage helpers are killed before attestation: no commit is
	// needed for it.
	stor.preAttest(ctx)
	agent := &agentState{store: st, renewal: d.renewal}
	var authority server.Authority
	if config.DevBuild {
		agent.auth = newAttestation(st)
		authority = agent.auth
	}
	d.agent = agent
	closeStore := func() {
		if err := st.Close(); err != nil {
			d.log.Error(err, "close the operation store")
		}
	}
	if js, lost := st.Journal().State(); js == journal.StateLost {
		d.log.Error(nil, "the operation store is quarantined; it answers reads and refuses every mutation", "reason", string(lost))
	}

	// Step 4: clock floor.
	if err := d.openFloor(ctx, agent); err != nil {
		closeStore()
		if ctx.Err() != nil {
			return nil
		}
		return err
	}

	// Step 5: serve, unattested.
	schema := uint32(0)
	if info, err := st.Journal().Schema(ctx); err == nil {
		schema = info.SchemaVersion
	}
	// The runner pool lives until the drain; only a development build has an
	// operation path.
	poolCtx, stopPool := context.WithCancel(context.WithoutCancel(ctx))
	defer stopPool()
	// A run that panicked leaves its executor's state unknown: the agent
	// drains and exits, and the next start's recovery resolves the step by
	// its evidence (see package runner).
	fatal := make(chan any, 1)
	giveUp := opstore.DefaultStepDeadline
	for _, dl := range deadlines {
		giveUp = max(giveUp, dl)
	}
	pool := runner.New(poolCtx, st, d.log.WithName("runner"), runner.Options{GiveUpAfter: giveUp, OnPanic: func(r any) {
		select {
		case fatal <- r:
		default:
		}
	}})
	var ops server.Operations
	var freezes server.FreezeConfirmer
	if config.DevBuild {
		ops = &operations{store: st, exec: d.o.Executor, pool: pool}
		freezes = st
	}
	coll, err := d.newInventory()
	if err != nil {
		closeStore()
		return err
	}
	var corroborator server.Corroborator
	if config.DevBuild {
		corroborator = agent
	}
	srv, err := server.New(server.Options{Agent: agent, Credentials: d.creds, Version: d.o.Version,
		JournalSchemaVersion: schema, Log: d.log.WithName("server"), Operations: ops, Inventory: coll, Freezes: freezes,
		Renewals: renewals, LogProviderRefusals: config.DevBuild, Authority: authority, Storage: d.stor.source(),
		Clock: corroborator})
	if err != nil {
		closeStore()
		return err
	}
	lis := d.o.Listener
	if lis == nil {
		if lis, err = net.Listen("tcp", d.o.Config.ListenAddress); err != nil {
			closeStore()
			return fmt.Errorf("listen on %s: %w", d.o.Config.ListenAddress, err)
		}
	}
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(lis) }()
	d.log.Info("serving", "address", lis.Addr().String())

	// The scrub runs until the agent drains; the drain waits for it, so it
	// never reads a closed store.
	scrubCtx, stopScrub := context.WithCancel(ctx)
	scrubDone := make(chan struct{})
	go func() {
		defer close(scrubDone)
		d.scrubLoop(scrubCtx, agent)
	}()

	// The host inventory is collected in the background until the agent
	// drains; the answers read its latest snapshot.
	invCtx, stopInv := context.WithCancel(ctx)
	invDone := make(chan struct{})
	go func() {
		defer close(invDone)
		coll.Run(invCtx)
	}()

	// The store compaction (development builds) starts once the agent is
	// ready and runs until it drains; the drain waits for it, so it never
	// writes a closed store.
	compactCtx, stopCompact := context.WithCancel(ctx)
	compactDone := make(chan struct{})
	compactStarted := false

	drain := func() {
		stopScrub()
		stopInv()
		stopCompact()
		_ = d.notifier.Notify(systemd.NotifyStopping)
		dctx, cancel := context.WithTimeout(context.Background(), d.o.Config.DrainTimeout)
		defer cancel()
		select {
		case <-scrubDone:
		case <-dctx.Done():
			d.log.Error(dctx.Err(), "the store scrub did not stop within the drain timeout; abandoned")
		}
		select {
		case <-invDone:
		case <-dctx.Done():
			d.log.Error(dctx.Err(), "the host inventory collector did not stop within the drain timeout; abandoned")
		}
		if !compactStarted {
			close(compactDone)
		}
		select {
		case <-compactDone:
		case <-dctx.Done():
			d.log.Error(dctx.Err(), "the store compaction did not stop within the drain timeout; abandoned")
		}
		srv.Shutdown(dctx)
		// No more calls: summarise what the non-stored limit held back.
		st.FlushNonStored(true)
		// Runs stop between steps; an interrupted step is left to the next
		// start's recovery.
		stopPool()
		if !pool.Drain(dctx) {
			d.log.Error(dctx.Err(), "operation runs did not stop within the drain timeout; abandoned to the next start's recovery")
		}
		// The local storage stops after the runs: its operations reach a
		// durable sub-step and the image cache's downloads stop, bounded by
		// the drain timeout.
		stor.close(dctx)
		if f := agent.floor.Load(); f != nil {
			if js, _ := st.Journal().State(); js == journal.StateLost {
				f.StopPersisting()
			}
			if err := f.Drain(dctx); err != nil {
				d.log.Error(err, "save the clock floor")
			}
		}
		closeStore()
		d.log.Info("stopped")
	}

	// Steps 6 to 8: at once in a release build, or for a store that cannot
	// be attested (quarantined at open); after the first attestation in a
	// development build.
	startUp := func() {
		if config.DevBuild {
			_ = d.notifier.Notify(statusRecovering)
		}
		for _, ref := range d.establish(ctx, st, agent.floor.Load()) {
			if ops != nil && !guard.Off(guard.RecoveredOpsRun) {
				_ = pool.Start(ref, nil)
			}
		}
		if ctx.Err() == nil {
			state, reason := agent.TrustState()
			if err := d.notifier.Notify(systemd.NotifyReady + "\nSTATUS=" + trustStatus(agent)); err != nil {
				d.log.Error(err, "notify systemd")
			}
			d.log.Info("started", "state", state.String(), "reason", reason)
			d.started.Store(true)
			if d.o.Hooks.Started != nil {
				d.o.Hooks.Started(state)
			}
		}
		if config.DevBuild && ctx.Err() == nil {
			compactStarted = true
			go func() {
				defer close(compactDone)
				d.compactLoop(compactCtx, st)
			}()
		}
	}
	var attested <-chan struct{}
	if js, _ := st.Journal().State(); agent.auth != nil && js != journal.StateLost && !guard.Off(guard.NoCommitBeforeAttest) {
		attested = agent.auth.decided
		d.awaitAttestation(ctx, st, agent)
	} else {
		startUp()
	}

	// The cause that keeps a ready host from running operations (an incomplete
	// freeze, the clock floor's state) is logged when it appears or goes, and
	// shown in the service status.
	var staleSaves staleSaveWatch
	lastCause := agent.UnattestedCause()
	if lastCause != "" {
		d.log.Error(nil, "the host refuses operations", "cause", lastCause)
	}
	if d.renewal != nil && ctx.Err() == nil {
		d.renewal.tick(ctx)
	}
	ticker := time.NewTicker(d.o.ObserveEvery)
	defer ticker.Stop()
	// A first attestation of a store that records none asks this goroutine
	// to prepare the store (see attestation.Attest); nil in a release build.
	var prepareReq chan chan bool
	if agent.auth != nil {
		prepareReq = agent.auth.prepare
		defer close(agent.auth.stopped)
	}
	for {
		select {
		case <-ctx.Done():
			drain()
			return nil
		case err := <-serveErr:
			drain()
			return err
		case r := <-fatal:
			d.log.Error(fmt.Errorf("%v", r), "an operation run panicked; the agent stops so that recovery resolves it")
			drain()
			return fmt.Errorf("%w: %v", ErrRunPanicked, r)
		case reply := <-prepareReq:
			d.log.Info("the store records no attestation; establishing continuity before the attestation record is committed")
			reply <- d.prepare(ctx, st, agent.floor.Load())
		case <-attested:
			attested = nil
			d.log.Info("attested by the manager; establishing continuity and recovering interrupted operations")
			startUp()
		case <-reload:
			_ = d.notifier.Notify(systemd.NotifyReloading)
			if err := d.renewal.exclusive(func() error { return d.reload(ctx, st) }); err != nil {
				reason := reloadRefusalReason(err)
				d.log.Error(err, "reload refused; the running credentials stay in use", "reason", reason)
				_ = d.notifier.Notify(systemd.NotifyReady + "\nSTATUS=" + trustStatus(agent) + "; reload refused: " + reason)
			} else {
				d.log.Info("credentials reloaded")
				_ = d.notifier.Notify(systemd.NotifyReady + "\nSTATUS=" + trustStatus(agent) + "; credentials reloaded")
			}
		case <-ticker.C:
			// The summary of a flood of non-stored audit events whose
			// window has closed (no goroutine of its own).
			st.FlushNonStored(false)
			if d.renewal != nil {
				d.renewal.tick(ctx)
			}
			if f := agent.floor.Load(); f != nil {
				if js, _ := st.Journal().State(); js == journal.StateLost {
					// The store can no longer commit; the floor goes on in memory.
					f.StopPersisting()
				}
				if err := f.Observe(ctx); err != nil {
					d.log.Error(err, "raise the clock floor")
				}
				staleSaves.observe(d.log, f.Status().StaleSaves)
			}
			if js, _ := st.Journal().State(); attested != nil && js == journal.StateLost {
				// Quarantined while awaiting (a scrub): it can no longer be
				// attested; the start-up ends as a quarantine.
				attested = nil
				startUp()
			}
			if c := agent.UnattestedCause(); c != lastCause {
				if c != "" {
					d.log.Error(nil, "the host refuses operations", "cause", c)
				} else {
					d.log.Info("the host accepts operations again", "was", lastCause)
				}
				lastCause = c
				if d.started.Load() {
					_ = d.notifier.Notify(systemd.NotifyReady + "\nSTATUS=" + trustStatus(agent))
				}
			}
		}
	}
}

// newInventory returns the host inventory collector: the host's own manifests,
// extensions and kernel, or the tree under Options.InventoryRoot.
func (d *daemon) newInventory() (*inventory.Collector, error) {
	layout := inventory.DefaultLayout()
	if d.o.InventoryRoot != "" {
		layout.AgentExecutable = "" // the running image is not under a test root
	}
	var boot clockfloor.BootClock = clockfloor.SystemBootClock{}
	if d.o.Floor.Boot != nil {
		boot = d.o.Floor.Boot
	}
	interval := d.o.Config.InventoryInterval
	c, err := inventory.New(inventory.Options{
		FS: inventory.OSFS{Root: d.o.InventoryRoot}, Host: inventory.SystemHost{}, Boot: boot, Layout: layout,
		AgentVersion: d.o.Version, Log: d.log.WithName("inventory"), Interval: interval,
		AllowShortTimings: d.o.InventoryRoot != "", WatchRoot: d.o.InventoryRoot,
	})
	if err != nil {
		return nil, fmt.Errorf("host inventory: %w", err)
	}
	return c, nil
}

// scrubInterval is the period of the store scrub.
func (d *daemon) scrubInterval() time.Duration {
	if d.o.Config.ScrubInterval > 0 {
		return d.o.Config.ScrubInterval
	}
	return config.DefaultScrubInterval
}

// scrubLoop scrubs the operation store every scrub interval until ctx ends.
// It is one goroutine, so a scrub never overlaps the next one: a tick that
// arrives during a scrub waits for it. A scrub that finds damage has
// quarantined the store; the loss is logged by the store's event and the
// service status reflects it like any other loss. A store that is already
// lost is not scrubbed again.
func (d *daemon) scrubLoop(ctx context.Context, agent *agentState) {
	log := d.log.WithName("scrub")
	ticker := time.NewTicker(d.scrubInterval())
	defer ticker.Stop()
	j := agent.store.Journal()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		before, _ := j.State()
		if before == journal.StateLost {
			continue
		}
		err := j.Scrub(ctx)
		switch {
		case err == nil:
			log.V(1).Info("journal scrub passed")
		case ctx.Err() != nil:
			return
		default:
			after, reason := j.State()
			log.Error(err, "journal scrub failed", "state", after.String(), "reason", string(reason))
			if after == journal.StateLost && d.started.Load() {
				_ = d.notifier.Notify(systemd.NotifyReady + "\nSTATUS=" + trustStatus(agent))
			}
		}
	}
}

// loadCredentials runs the start-up host checks and loads the trust
// configuration and the host identity.
func (d *daemon) loadCredentials(ctx context.Context) (*server.Credentials, error) {
	cfg := d.o.Config
	if err := hostcheck.Run(d.o.Probe, d.hostcheckConfig()); err != nil {
		return nil, err
	}
	// The host key is in the signer process; the agent only reaches it. The
	// start waits for a signer that is not there yet, without a limit.
	if d.signerUID == 0 || (d.signerUID == d.uid && !d.o.AllowSignerSameUser) {
		return nil, fmt.Errorf("%w: the signer's user (uid %d) must be neither root nor the agent's own user: %w", signer.ErrSigner, d.signerUID, signer.ErrPeer)
	}
	var lastLog time.Time
	sg, err := signer.ConnectWithRetry(ctx, d.signerOptions(ctx), signerPollEvery, func(err error) {
		_ = d.notifier.Notify(signerWaitStatus)
		if now := d.o.Now(); lastLog.IsZero() || now.Sub(lastLog) >= signerWaitLogEvery {
			lastLog = now
			d.log.Info(signerWaitMessage, "error", err.Error())
		}
	})
	if err != nil {
		return nil, fmt.Errorf("reach the signer: %w", err)
	}
	// The wait is over: do not leave the waiting status standing through the
	// rest of the start-up.
	_ = d.notifier.Notify(signerStartingStatus)
	tc, err := trust.LoadConfig(d.trustDir, trust.TrustFileReader(d.trustOwner))
	if err != nil {
		return nil, err
	}
	if config.DevBuild {
		d.recoverRenewal(tc, sg)
	}
	id, err := trust.LoadIdentity(cfg.PKIDir(), tc, d.o.Now(), trust.KeyFileReader(d.uid), sg)
	if err != nil {
		return nil, err
	}
	if err := hostcheck.CheckHostMarker(d.o.Probe, cfg.StateDir, id.HostURI, d.uid); err != nil {
		return nil, err
	}
	return &server.Credentials{Identity: id, Trust: tc}, nil
}

// hostcheckConfig is what the start-up host checks look at.
func (d *daemon) hostcheckConfig() hostcheck.Config {
	cfg := d.o.Config
	return hostcheck.Config{StateDir: cfg.StateDir, PKIDir: cfg.PKIDir(), TrustDir: d.trustDir, UID: d.uid,
		SignerKeyFile: cfg.SignerKeyFile, SignerSocketDir: filepath.Dir(cfg.SignerSocket), SignerUID: d.signerUID}
}

// signerOptions is how the agent reaches the signer: its socket, and only
// its user as the peer. The signing client lives as long as the run, so it
// takes the run's context, not that of the start-up wait.
func (d *daemon) signerOptions(run context.Context) signer.ClientOptions {
	return signer.ClientOptions{Socket: d.o.Config.SignerSocket, ServerUID: d.signerUID, Lifetime: run}
}

// reload checks and loads the key material and trust configuration again,
// and replaces the running credentials when they name the same enrolment.
func (d *daemon) reload(ctx context.Context, st *opstore.Store) error {
	cfg := d.o.Config
	hc := d.hostcheckConfig()
	if err := hostcheck.CheckPKI(d.o.Probe, cfg.PKIDir(), d.uid); err != nil {
		return err
	}
	if err := hostcheck.CheckHostKeyUnreadable(d.o.Probe, hc.PKIDir, hc.SignerKeyFile); err != nil {
		return err
	}
	// A reload fetches the signer's key again: a renewed certificate may name
	// a new key, which the signer loads on its own reload.
	sg, err := signer.Connect(ctx, d.signerOptions(ctx))
	if err != nil {
		return fmt.Errorf("reach the signer: %w", err)
	}
	if err := hostcheck.CheckTrustDir(d.o.Probe, d.trustDir); err != nil {
		return err
	}
	tc, err := trust.LoadConfig(d.trustDir, trust.TrustFileReader(d.trustOwner))
	if err != nil {
		return err
	}
	if config.DevBuild {
		d.recoverRenewal(tc, sg)
	}
	id, err := trust.LoadIdentity(cfg.PKIDir(), tc, d.o.Now(), trust.KeyFileReader(d.uid), sg)
	if err != nil {
		return err
	}
	if cur := d.creds.Load().Identity; !id.SameEnrolment(cur) {
		if id.HostURI != cur.HostURI || !config.DevBuild {
			return errEnrolmentChanged
		}
		if d.corroboratedFloor(id) != d.corroboratedFloor(cur) {
			// The clock floor's rules follow the enrolment's mode and are
			// chosen at the start: the new enrolment takes effect at the next
			// start, which opens the floor under its rules.
			return errFloorRulesChanged
		}
		// While the agent awaits its attestation the store does not commit
		// yet; a re-enrolment, without which the new credentials could sign
		// no answer, makes it ready first, as the start-up does.
		if d.agent != nil && !d.commitReady(ctx, st, d.agent.floor.Load()) {
			return fmt.Errorf("%w: the store cannot commit", errReenrolmentRefused)
		}
		// A new enrolment of this host (vrtg-agent enroll install --replace):
		// the store is re-enrolled first, then the credentials are swapped, so
		// an answer never names an enrolment the store has not activated.
		if err := d.syncEnrolment(ctx, st, id); err != nil {
			return fmt.Errorf("%w: %w", errReenrolmentRefused, err)
		}
		d.recordStartEpoch(ctx, st)
	}
	d.creds.Store(&server.Credentials{Identity: id, Trust: tc})
	d.logEnrolment()
	return nil
}

// trustStatus renders the agent's trust state for the service status, for
// example "AGENT_STATE_QUARANTINED (rolled_back)", so that no status line
// hides a quarantine.
func trustStatus(a *agentState) string {
	state, reason := a.TrustState()
	if reason == "" {
		reason = a.UnattestedCause()
	}
	if reason == "" {
		return state.String()
	}
	return state.String() + " (" + reason + ")"
}

// ReasonEnrolmentChanged is the reload refusal reason for a certificate that
// names another host, or, in a release build, another enrolment.
const ReasonEnrolmentChanged = "EnrolmentChanged"

// ReasonReenrolmentRefused is the reload refusal reason for a certificate that
// names a new enrolment of this host which the store refused: an enrolment
// id it has used before, a store that cannot commit, or a freeze that could
// not finish. The running credentials stay, and a freeze that was cut short
// resumes at the next reload or start.
const ReasonReenrolmentRefused = "ReenrolmentRefused"

// errEnrolmentChanged refuses a reload that would change the host.
var errEnrolmentChanged = errors.New("the reloaded certificate names another host or enrolment")

// errReenrolmentRefused marks a reload whose re-enrolment the store refused.
var errReenrolmentRefused = errors.New("the store refused the new enrolment")

// errFloorRulesChanged refuses a reload whose new enrolment would change the
// clock floor's rules (an enrolment of the other mode): it takes effect at
// the next start.
var errFloorRulesChanged = fmt.Errorf("%w: the new enrolment changes the clock floor's rules; restart the agent", errReenrolmentRefused)

// reloadRefusalReason is the one-word reason of a refused reload, for the
// service status: never a path or a secret.
func reloadRefusalReason(err error) string {
	if f, ok := hostcheck.AsFailure(err); ok {
		return f.Reason
	}
	if errors.Is(err, errEnrolmentChanged) {
		return ReasonEnrolmentChanged
	}
	if errors.Is(err, errReenrolmentRefused) {
		return ReasonReenrolmentRefused
	}
	return ReasonIdentityInvalid
}

// corroboratedFloor reports whether the clock floor of a host whose
// certificate is id follows the corroborated rules: a host enrolled in
// fencing mode, in a development build. The rules are chosen at the start;
// a reload that would change them is refused (errFloorRulesChanged).
func (d *daemon) corroboratedFloor(id *trust.Identity) bool {
	return config.DevBuild && id != nil && answer.FencingMode(id.Record)
}

// openFloor opens the clock floor (step 4): it reads the floor record of the
// store and raises it in memory, and writes nothing, because the store does
// not commit before continuity is established (startFloor commits it). A floor
// record that is missing for an enrolled store, or cannot be read,
// quarantines the store; a clock source the floor cannot use refuses the
// start.
func (d *daemon) openFloor(ctx context.Context, agent *agentState) error {
	if left, err := d.o.JournalFS.Exists(filepath.Join(d.o.Config.StateDir, "clock.floor")); err == nil && left {
		d.log.Info("ignoring a clock.floor file in the state directory: the clock floor is kept in the operation store")
	}
	firstUse := false
	if v, err := agent.store.HostView(ctx, 0); err == nil {
		firstUse = v.LastStartEpoch == 0
	}
	f, err := clockfloor.Open(ctx, clockfloor.Config{
		Store: floorStore{st: agent.store}, FirstUse: firstUse, PersistInterval: FloorPersistInterval,
		NewBootSlack: FloorPersistInterval + d.o.ObserveEvery,
		Wall:         d.o.Floor.Wall, Boot: d.o.Floor.Boot, BootID: d.o.Floor.BootID, TimeNS: d.o.Floor.TimeNS,
		Raw: d.o.Floor.Raw, Corroborated: d.corroboratedFloor(d.creds.Load().Identity),
	})
	switch {
	case err == nil:
		agent.floor.Store(f)
		return nil
	case errors.Is(err, clockfloor.ErrFloorMissing), errors.Is(err, clockfloor.ErrCorrupt), errors.Is(err, errFloorUnreadable):
		d.log.Error(err, "the clock floor cannot be read; the store is quarantined")
		// Not journal_corrupt: the journal verified. A state file beside it is
		// gone or damaged, the same shape as a missing store marker.
		agent.store.Journal().Quarantine(journal.LostInconsistentStore, "clock floor unreadable")
		return nil
	}
	d.log.Error(err, "start refused: the host's clocks cannot keep a floor", "reason", hostcheck.ReasonUnsupportedHost)
	return fmt.Errorf("%w: %s: %v", ErrStartRefused, hostcheck.ReasonUnsupportedHost, err)
}

// awaitAttestation is step 5 of a development build: it commits the
// enrolment change the agent needs to sign any answer (prepare), when the
// store's active enrolment is not the certificate's, notifies systemd that
// the agent awaits its attestation, and runs the AwaitingAttestation hook.
func (d *daemon) awaitAttestation(ctx context.Context, st *opstore.Store, agent *agentState) {
	if d.enrolmentPending(ctx, st) {
		d.log.Info("the store's active enrolment is not the host certificate's; enrolling before the attestation")
		d.prepare(ctx, st, agent.floor.Load())
	}
	if ctx.Err() != nil {
		return
	}
	_ = d.notifier.Notify(statusAwaiting)
	d.log.Info("awaiting attestation by the manager; operations are refused and recovery waits until then")
	if d.o.Hooks.AwaitingAttestation != nil {
		d.o.Hooks.AwaitingAttestation()
	}
}

// enrolmentPending reports whether the store's active enrolment is not the
// one the host certificate carries (none, or another). A store that cannot
// be read reports false: nothing is committed on it.
func (d *daemon) enrolmentPending(ctx context.Context, st *opstore.Store) bool {
	v, err := st.HostView(ctx, 0)
	if err != nil {
		return false
	}
	return !activeIsCertificates(v.Enrolment, d.creds.Load().Identity)
}

// activeIsCertificates reports whether the active enrolment e is the one the
// host certificate of id carries.
func activeIsCertificates(e *opstore.ActiveEnrolment, id *trust.Identity) bool {
	return e != nil && bytes.Equal(e.ID, id.Record.EnrolmentID) && e.ProviderUID == id.Record.ProviderUID &&
		bytes.Equal(e.InstallID, id.Record.InstallID)
}

// prepare runs step 6 up to recovery: continuity, the first commit of the
// clock floor, and the enrolment from the host certificate. It reports
// whether the store is ready to commit; a store that is already (prepared
// before the attestation) reports true without running anything again.
func (d *daemon) prepare(ctx context.Context, st *opstore.Store, floor *clockfloor.Floor) bool {
	switch js, _ := st.Journal().State(); js {
	case journal.StateReady:
		return true
	case journal.StateUnattested:
	default:
		return false
	}
	if !d.commitReady(ctx, st, floor) {
		return false
	}
	d.enrol(ctx, st)
	return true
}

// commitReady establishes continuity and commits the clock floor, unless
// the store is ready already, and reports whether the store can commit.
func (d *daemon) commitReady(ctx context.Context, st *opstore.Store, floor *clockfloor.Floor) bool {
	switch js, _ := st.Journal().State(); js {
	case journal.StateReady:
		return true
	case journal.StateUnattested:
	default:
		return false
	}
	if err := st.EstablishContinuity(ctx); err != nil {
		d.log.Error(err, "continuity not established")
		return false
	}
	return d.startFloor(ctx, st, floor)
}

// establish runs steps 6 and 7: continuity, the first commit of the clock
// floor, the development enrolment stand-in (prepare, unless it ran before
// the attestation), and recovery. floor is nil when the floor could not be
// opened (the store is quarantined). It returns the operations recovery
// left runnable.
func (d *daemon) establish(ctx context.Context, st *opstore.Store, floor *clockfloor.Floor) []opstore.OpRef {
	if !d.prepare(ctx, st, floor) {
		return nil
	}
	if d.o.Hooks.BeforeRecover != nil {
		d.o.Hooks.BeforeRecover(ctx)
	}
	if ctx.Err() != nil {
		d.log.Info("recovery cancelled by a stop; the next start resumes it")
		return nil
	}
	// Only an executor that passed the start-up check is recorded: a check
	// that could not run (a read error, a quarantined store, a stop) records
	// nothing for this run.
	if config.DevBuild && d.executorChecked.Load() {
		if err := st.RecordExecutor(ctx, d.executorIdentity()); err != nil {
			if ctx.Err() == nil {
				d.log.Error(err, "the executor cannot be recorded in the store")
			}
			return nil
		}
	}
	// The local storage recovers first (pools, image cache, bindings): the
	// operation store's recovery then reads the storage outcomes through the
	// executor. Without it, no operation is recovered or run.
	if err := d.stor.start(ctx, st); err != nil {
		if ctx.Err() == nil {
			d.log.Error(err, "the local storage cannot be started; no operation is recovered or run")
		}
		return nil
	}
	refs, err := st.Recover(ctx)
	if err != nil {
		if ctx.Err() != nil {
			d.log.Info("recovery cancelled by a stop; the next start resumes it")
			return nil
		}
		d.log.Error(err, "recovery failed")
		return nil
	}
	if len(refs) > 0 {
		d.log.Info("operations remain runnable after recovery", "count", len(refs))
	}
	return refs
}

// startFloor commits the clock floor, raised in memory since step 4, as the
// first write after continuity is established, before an enrolment or any
// recovery commit. It reports whether start-up may go on. A floor that cannot
// be committed quarantines the store (io_error): nothing is run on a floor
// the store does not hold.
func (d *daemon) startFloor(ctx context.Context, st *opstore.Store, floor *clockfloor.Floor) bool {
	if floor == nil {
		return true
	}
	if err := floor.StartPersisting(ctx); err != nil {
		if ctx.Err() != nil {
			return false
		}
		if errors.Is(err, clockfloor.ErrStoreLost) {
			d.log.Error(err, "the store cannot commit the clock floor; it is quarantined")
			return false
		}
		d.log.Error(err, "the clock floor cannot be written; the store is quarantined")
		st.Journal().Quarantine(journal.LostIOError, "clock floor not written")
		return false
	}
	return true
}

// enrol brings the store's active enrolment to the one the host certificate
// carries (syncEnrolment) and logs what it did. A refusal leaves answers
// unsigned: the store keeps what it has and nothing is made up.
func (d *daemon) enrol(ctx context.Context, st *opstore.Store) {
	id := d.creds.Load().Identity
	err := d.syncEnrolment(ctx, st, id)
	d.recordStartEpoch(ctx, st)
	d.logEnrolment()
	switch {
	case err == nil:
	case errors.Is(err, errNotEnrolled):
		d.log.Info("the store is not enrolled; answers stay unsigned")
	case errors.Is(err, errReenrolDevOnly):
		d.log.Error(err, "answers stay unsigned until the host is enrolled again")
	case errors.Is(err, errStoreOfOtherHost):
		d.log.Error(err, "enrolment refused; answers stay unsigned until the host is enrolled again", "reason", "StoreOfOtherHost")
	default:
		d.log.Error(err, "enrolment from the host certificate failed; answers stay unsigned until the host is enrolled again",
			"enrolment", hex.EncodeToString(id.Record.EnrolmentID))
	}
}

// errNotEnrolled is returned by a release build for a store that was never
// enrolled: it has no development enrolment, and a release build derives no
// enrolment from the certificate until the manager's re-enrolment flow lands.
var errNotEnrolled = errors.New("the store is not enrolled; a release build does not enrol from the certificate")

// errReenrolDevOnly is returned by a release build for a certificate that
// names an enrolment the store does not have active: re-enrolling is for
// development builds until the manager's re-enrolment flow lands.
var errReenrolDevOnly = errors.New("the store's active enrolment is not the one the host certificate names; a release build does not re-enrol")

// errStoreOfOtherHost refuses to enrol a store whose active enrolment is for
// another host.
var errStoreOfOtherHost = errors.New("the store belongs to another host")

// syncEnrolment derives the host's active enrolment from its certificate and
// makes the store's agree. The enrolment record (enrolment id, Provider uid,
// install id) is read from the URI subject alternative names the
// subordinate CA signed, so it is authentic without any further message.
//
//   - The store's active enrolment already is the certificate's: nothing to
//     do.
//   - The store was never enrolled: it is enrolled with the certificate's
//     record. The start epoch is 1, or the development enrolment file's (a
//     development-only stand-in, which also supplies predecessors that this
//     store never held) when one is given.
//   - Any other case (another enrolment is active, or none is because a
//     freeze was cut short or the host was re-provisioned): a re-enrolment
//     (opstore.Store.Reenrol) with the next start epoch. It freezes every
//     open operation of the previous enrolment in bounded chunks, then
//     activates the new one; an enrolment id the store has used before is
//     refused and the store keeps its state.
//
// Development builds only (config.DevBuild): a release build enrols a fresh
// store only from a development enrolment, never re-enrols, and leaves the
// answers unsigned otherwise, until the manager's re-enrolment flow lands.
//
// A store that belongs to another host is never touched: the active
// enrolment's host, or with none active the store marker's and the newest
// held enrolment record's, must be the certificate's.
func (d *daemon) syncEnrolment(ctx context.Context, st *opstore.Store, id *trust.Identity) error {
	v, err := st.HostView(ctx, 0)
	if err != nil {
		return fmt.Errorf("read the store's enrolment: %w", err)
	}
	e := opstore.Enrolment{
		ID: id.Record.EnrolmentID, ProviderUID: id.Record.ProviderUID, HostID: id.HostID(), InstallID: id.Record.InstallID,
		// A fencing-mode record (development builds) starts the
		// enrolment's activated epoch at its fencing floor.
		FenceFloor: id.Record.FenceFloor,
	}
	if e.FenceFloor != 0 {
		// A fencing-mode enrolment takes the clock-floor reset pins of the
		// trust configuration (its signed image) when it starts; a later
		// image cannot widen what it trusts.
		pins, err := trust.LoadClockPins(d.trustDir, trust.TrustFileReader(d.trustOwner))
		if err != nil {
			return fmt.Errorf("read the clock-floor reset pins: %w", err)
		}
		pins = pins.AtEnrolment(d.o.Now())
		e.ResetPins, e.TimePins = pins.Reset, pins.Time
	}
	// Whose store is it? The active enrolment names its host; with none
	// active, the store marker and the newest enrolment record still held
	// (the frozen predecessor) do.
	var latest string
	if v.Enrolment == nil {
		if latest, err = st.LatestEnrolmentHostID(ctx); err != nil {
			return fmt.Errorf("read the store's enrolments: %w", err)
		}
	}
	if storeOwnerMismatch(v.Enrolment, st.Journal().Marker().HostID, latest, id.HostID()) {
		return errStoreOfOtherHost
	}
	switch {
	case v.Enrolment != nil && bytes.Equal(v.Enrolment.ID, e.ID) && v.Enrolment.ProviderUID == e.ProviderUID &&
		bytes.Equal(v.Enrolment.InstallID, e.InstallID):
		return nil
	case v.Enrolment == nil && v.LastStartEpoch == 0:
		// The store starts at the epoch the manager chose and the CA signed
		// into the certificate's record.
		e.StartEpoch = id.Record.Epoch()
		if dev := d.o.DevEnrolment; dev != nil {
			// The development enrolment file stands in for a record that
			// carries no start epoch (a certificate the enrolment flow did
			// not issue); a record that carries one must agree with it, or
			// the manager would mint below the store's epoch.
			if id.Record.StartEpoch > hostidentity.FirstStartEpoch && dev.StartEpoch != id.Record.StartEpoch {
				return fmt.Errorf("%w: the file says %d, the certificate's record %d", errDevEpochMismatch, dev.StartEpoch,
					id.Record.StartEpoch)
			}
			// A record without an epoch URI is either a development
			// certificate or a manager's first-enrolment record (epoch 1):
			// both carry the same names, so the agent cannot tell them
			// apart. For the latter the file must say 1, or every grant is
			// refused; say so loudly.
			if id.Record.StartEpoch <= hostidentity.FirstStartEpoch && dev.StartEpoch != hostidentity.FirstStartEpoch {
				d.log.Info("WARNING: the development enrolment file sets the start epoch above the certificate's record (epoch 1); "+
					"if the certificate came from the manager's enrolment flow, every operation grant will be refused: "+
					"remove the file or make it say 1", "fileStartEpoch", dev.StartEpoch)
			}
			e.StartEpoch, e.Predecessors = dev.StartEpoch, dev.Predecessors
		} else if !config.DevBuild {
			return errNotEnrolled
		}
		if err := st.Enrol(ctx, e); err != nil {
			return fmt.Errorf("enrol: %w", err)
		}
		d.pendingEnrolLog = func() {
			d.log.Info("enrolled from the host certificate", "enrolment", hex.EncodeToString(e.ID), "startEpoch", e.StartEpoch)
		}
		return nil
	}
	if !config.DevBuild {
		return errReenrolDevOnly
	}
	// A re-enrolment starts exactly at the certificate's epoch, which must be
	// after every epoch the store has started; the store is not touched
	// otherwise.
	e.StartEpoch = id.Record.Epoch()
	if e.StartEpoch <= v.LastStartEpoch && !guard.Off(guard.ReenrolEpochAhead) {
		return fmt.Errorf("%w: the certificate starts at epoch %d and the store's last start epoch is %d", errEpochNotAhead,
			e.StartEpoch, v.LastStartEpoch)
	}
	if err := st.Reenrol(ctx, e); err != nil {
		return fmt.Errorf("re-enrol: %w", err)
	}
	d.pendingEnrolLog = func() {
		d.log.Info("re-enrolled from the host certificate; the previous enrolment's operations are frozen",
			"enrolment", hex.EncodeToString(e.ID), "startEpoch", e.StartEpoch)
	}
	return nil
}

// errDevEpochMismatch refuses a development enrolment file whose start epoch
// differs from the one the certificate's record carries.
var errDevEpochMismatch = errors.New("the development enrolment file's start epoch differs from the certificate's record")

// logEnrolment writes the enrolment log line syncEnrolment left, once the
// credentials that name the enrolment are in use, so that the line never
// precedes answers signed for it.
func (d *daemon) logEnrolment() {
	if f := d.pendingEnrolLog; f != nil {
		d.pendingEnrolLog = nil
		f()
	}
}

// errEpochNotAhead refuses to re-enrol at a start epoch that is not after
// the store's last start epoch.
var errEpochNotAhead = errors.New("the host certificate's start epoch is not after the store's last start epoch")

// recordStartEpoch writes the store's last start epoch where enroll install
// reads it (enrol.FileStartEpoch), so that install refuses a certificate the
// daemon would refuse. A failure is logged only: the daemon's own check does
// not depend on the file.
func (d *daemon) recordStartEpoch(ctx context.Context, st *opstore.Store) {
	v, err := st.HostView(ctx, 0)
	if err != nil || v.LastStartEpoch == 0 {
		return
	}
	if err := enrol.WriteStartEpoch(d.o.Config.PKIDir(), v.LastStartEpoch); err != nil {
		d.log.Error(err, "the store's last start epoch could not be recorded for enroll install")
	}
}

// storeOwnerMismatch reports whether a store belongs to a host other than
// host. With an active enrolment, only its host counts. With none, the store
// marker's host and the newest enrolment record's host (latestHost, "" when
// none is held) each count when set. A store that names no host at all (a
// marker with none and every record discarded) belongs to nobody and is
// adopted by whichever host asks: nothing in the store says otherwise.
func storeOwnerMismatch(active *opstore.ActiveEnrolment, markerHost, latestHost, host string) bool {
	owners := []string{markerHost, latestHost}
	if active != nil {
		owners = []string{active.HostID}
	}
	for _, o := range owners {
		if o != "" && o != host {
			return true
		}
	}
	return false
}

// journalEvent logs a journal event.
func (d *daemon) journalEvent(ev journal.Event) {
	d.log.Error(nil, "operation store event", "kind", ev.Kind, "reason", string(ev.Reason), "seq", ev.Seq, "detail", ev.Detail)
}

// auditEvent logs an operation store event. It holds identity fields only.
func (d *daemon) auditEvent(ev opstore.AuditEvent) {
	switch ev.Event {
	case opstore.EventReplaySkipped:
		slog.New(logr.ToSlogHandler(d.log)).Warn("audit replay capped", "reason", ev.Reason, "firstSeq", ev.FirstSeq, "lastSeq", ev.Seq)
		return
	case opstore.EventAuditReplayFailed:
		d.log.Error(nil, "audit replay failed", "reason", ev.Reason, "seq", ev.Seq)
		return
	case opstore.EventNonStoredSuppressed:
		slog.New(logr.ToSlogHandler(d.log)).Warn("operation events not logged", "reason", ev.Reason, "topActor", ev.Actor)
		return
	}
	d.log.Info("operation event", "seq", ev.Seq, "event", ev.Event, "op", hex.EncodeToString(ev.Ref.OpID),
		"enrolment", hex.EncodeToString(ev.Ref.EnrolmentID), "vm", ev.VMUID, "kind", ev.Kind.String(),
		"actor", ev.Actor, "reason", ev.Reason, "state", ev.State.String(), "replayed", ev.Replayed)
}

// stepEvent logs an executor step's start and end: the trace an operator
// (or a crash-recovery harness) reads to see which step an operation is in.
func (d *daemon) stepEvent(ev opstore.StepEvent) {
	phase := "start"
	if ev.End {
		phase = "end"
	}
	d.log.Info("operation step", "op", hex.EncodeToString(ev.Ref.OpID), "vm", ev.VMUID, "kind", ev.Kind.String(),
		"step", ev.Step, "index", ev.Index, "phase", phase, "failed", ev.Failed)
}

// executorIdentity is the executor this agent runs with.
func (d *daemon) executorIdentity() opstore.ExecutorIdentity {
	return opstore.ExecutorIdentity{Name: d.o.Config.Executor, PlanVersion: executorPlanVersion}
}

// checkExecutor refuses a store that this agent's executor cannot serve, in
// every build: one that holds storage records while the executor does not keep
// them (opstore.Store.RefuseStorageRecords), and, in a development build, one
// that was last started with another executor (opstore.Store.CheckExecutor). A
// check that cannot read the store is an error (the start is refused), never a
// pass. A quarantined store is not checked: it serves reads and refuses every
// mutation whatever executor runs, and records nothing. The result is
// remembered in d.executorChecked, which gates RecordExecutor.
//
// The check runs when the store opens, before continuity: a store that was
// restored from a backup would show older records here, but continuity then
// quarantines it before any operation can run.
func (d *daemon) checkExecutor(ctx context.Context, st *opstore.Store) error {
	if js, _ := st.Journal().State(); js == journal.StateLost {
		return nil
	}
	var err error
	hasStorage := storage.HasRecords
	if executorsWithStorage[d.o.Config.Executor] {
		hasStorage = nil
	}
	if hasStorage != nil {
		err = st.RefuseStorageRecords(ctx, d.executorIdentity(), hasStorage)
	}
	if err == nil && config.DevBuild {
		err = st.CheckExecutor(ctx, d.executorIdentity(), hasStorage)
	}
	switch {
	case err == nil:
		d.executorChecked.Store(true)
		return nil
	case ctx.Err() != nil && !errors.Is(err, opstore.ErrExecutorChanged):
		return nil
	}
	return err
}

// fdRemover drops descriptors from systemd's file descriptor store.
type fdRemover interface {
	Remove(name string) error
}

// releaseHeldFDs closes the descriptors systemd gave back that nothing took
// (an executor without output pipes, or a name no VM of it has), and drops
// them from the store so that systemd does not hand them back again.
func (d *daemon) releaseHeldFDs() {
	if len(d.o.HeldFDs) == 0 {
		return
	}
	rm, _ := d.notifier.(fdRemover)
	names := make([]string, 0, len(d.o.HeldFDs))
	for _, h := range d.o.HeldFDs {
		_ = h.File.Close()
		if rm != nil {
			_ = rm.Remove(h.Name)
		}
		names = append(names, h.Name)
	}
	d.log.Info("dropped descriptors from the file descriptor store", "count", len(names), "names", names)
	d.o.HeldFDs = nil
}
