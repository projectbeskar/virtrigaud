//go:build virtrigaud_dev && linux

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

package cloudhypervisor

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"
	"golang.org/x/sys/unix"
	"google.golang.org/protobuf/proto"

	"github.com/projectbeskar/virtrigaud/internal/agent/executor"
	"github.com/projectbeskar/virtrigaud/internal/agent/executor/fakestorage"
	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/binding"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/ready"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// Name is the executor's name.
const Name = "cloudhypervisor"

// Step names.
const (
	// StepPrepareStorage prepares the binding's disks and seed.
	StepPrepareStorage = executor.StepPrepareStorage
	// StepLaunch verifies the binding for a boot, spawns the VMM and
	// creates the VM (Once).
	StepLaunch = "launch"
	// StepBoot boots the VM and releases the binding lock once the VMM
	// holds its own locks; a VMM the agent lost the handle of is launched
	// again first.
	StepBoot = "boot"
	// StepWaitRunning waits, bounded, until vm.info reports Running.
	StepWaitRunning = "wait-running"
	// StepStop presses the power button and waits, bounded, for the VMM to
	// exit; a guest that does not stop in time is left to the kill.
	StepStop = "stop"
	// StepKill kills the VM's leaf (Irreversible).
	StepKill = "kill"
	// StepStorageDelete removes the binding (Irreversible).
	StepStorageDelete = "storage-delete"
	// StepForget removes the VM record, its uid claim and its runtime
	// directory.
	StepForget = "forget"
	// StepPowerOff stops the VM at once (vmm.shutdown, then a kill).
	StepPowerOff = "power-off"
	// StepReboot reboots a running VM, or boots a stopped one.
	StepReboot = "reboot"
	// StepShutdown presses the power button and waits, bounded, for the
	// VMM to exit; a guest that does not stop in time fails the step.
	StepShutdown = "shutdown"
)

// Defaults of Options.
const (
	DefaultMaxVCPUs     = 16
	DefaultMaxMemoryMiB = 64 << 10
	DefaultSocketWait   = 10 * time.Second
	DefaultBootWait     = time.Minute
	DefaultShutdownWait = time.Minute
	DefaultPowerOffWait = 10 * time.Second
	DefaultLockWait     = 10 * time.Second
	DefaultPoll         = 200 * time.Millisecond
	// DefaultSerialTrimEvery is the period of the serial output trim.
	DefaultSerialTrimEvery = time.Second

	defaultVCPUs     = 1
	defaultMemoryMiB = 1024
	minMemoryMiB     = 128
	mib              = 1 << 20
	apiDirName       = "api"
	unixNoFollow     = unix.O_NOFOLLOW
)

var (
	// ErrNotAttached is returned by a step before the agent attached the
	// storage: the step's outcome is unknown, never "not performed".
	ErrNotAttached = errors.New("cloudhypervisor: storage not attached yet")
	// ErrShutdownTimeout is a graceful shutdown the guest did not finish in
	// time.
	ErrShutdownTimeout = errors.New("cloudhypervisor: the guest did not shut down in time")
	// errRequest reports a Create request this executor cannot serve. Its
	// text never quotes request content.
	errRequest = errors.New("cloudhypervisor: create request")
)

// Options configure the executor.
type Options struct {
	// StateDir is the executor's durable directory (VM records, uid
	// claims), inside the agent's state directory.
	StateDir string
	// RuntimeDir holds each VM's runtime directory (its API socket
	// directory and its serial output), named by its VM UID.
	RuntimeDir string
	// Pool is the pool every binding is placed on.
	Pool string
	// UIDBase and UIDCount are the VM unix uid range claims are made from.
	UIDBase, UIDCount uint32
	// Firmware is the firmware every VM boots.
	Firmware string
	// MaxVCPUs and MaxMemoryMiB bound a VM's size; zero means the
	// defaults.
	MaxVCPUs     uint32
	MaxMemoryMiB uint64
	// SerialMaxBytes bounds a VM's serial output; zero means
	// DefaultSerialMaxBytes.
	SerialMaxBytes int64
	// SerialRateBytes is the rate (bytes per second) a VM's serial output
	// and its VMM log are each written at; zero means
	// DefaultSerialRateBytes.
	SerialRateBytes int64
	// The bounded waits; zero means the defaults.
	SocketWait, BootWait, ShutdownWait, PowerOffWait, LockWait, Poll time.Duration
	// SerialTrimEvery is the period of RunMaintenance's trim.
	SerialTrimEvery time.Duration
	// Client bounds the API calls.
	Client ClientOptions
}

func (o *Options) defaults() {
	set := func(d *time.Duration, v time.Duration) {
		if *d <= 0 {
			*d = v
		}
	}
	set(&o.SocketWait, DefaultSocketWait)
	set(&o.BootWait, DefaultBootWait)
	set(&o.ShutdownWait, DefaultShutdownWait)
	set(&o.PowerOffWait, DefaultPowerOffWait)
	set(&o.LockWait, DefaultLockWait)
	set(&o.Poll, DefaultPoll)
	set(&o.SerialTrimEvery, DefaultSerialTrimEvery)
	if o.MaxVCPUs == 0 {
		o.MaxVCPUs = DefaultMaxVCPUs
	}
	if o.MaxMemoryMiB == 0 {
		o.MaxMemoryMiB = DefaultMaxMemoryMiB
	}
	if o.SerialMaxBytes <= 0 {
		o.SerialMaxBytes = DefaultSerialMaxBytes
	}
	if o.SerialRateBytes <= 0 {
		o.SerialRateBytes = DefaultSerialRateBytes
	}
}

// held is a boot handle the launch step left for the boot step.
type held struct {
	op []byte
	h  BootHandle
}

// Executor is the cloud-hypervisor executor.
type Executor struct {
	o   Options
	rec *records

	mu      sync.Mutex
	storage Storage
	j       *journal.Store
	vmm     VMM
	held    map[string]*held
	// outputs keeps the VMs' output pipes outside the agent (nil: none).
	outputs OutputStore
	// log reports the output drains' waits and ends (discards before
	// AttachOutputs).
	log logr.Logger
}

var (
	_ executor.Executor        = (*Executor)(nil)
	_ executor.Stopper         = (*Executor)(nil)
	_ executor.Describer       = (*Executor)(nil)
	_ executor.RequestOptional = (*Executor)(nil)
	_ executor.TraceScanner    = (*Executor)(nil)
)

func cleanAbs(p string) bool { return filepath.IsAbs(p) && filepath.Clean(p) == p && p != "/" }

// New returns the executor. It performs no step until the agent attached
// its storage (Attach or AttachStorage) and its VMM (AttachVMM).
func New(o Options) (*Executor, error) {
	o.defaults()
	switch {
	case !cleanAbs(o.StateDir) || !cleanAbs(o.RuntimeDir):
		return nil, errors.New("cloudhypervisor: the state and runtime directories must be clean absolute paths")
	case checkSocketPath(filepath.Join(o.RuntimeDir, strings.Repeat("v", 36), apiDirName, APISocketName)) != nil:
		return nil, errors.New("cloudhypervisor: the runtime directory is too long for a VM's API socket path")
	case !cleanAbs(o.Firmware):
		return nil, errors.New("cloudhypervisor: the firmware must be a clean absolute path")
	case o.Pool == "" || o.UIDCount == 0 || o.UIDBase == 0 || uint64(o.UIDBase)+uint64(o.UIDCount) > 1<<32-2:
		return nil, errors.New("cloudhypervisor: a pool and a non-empty VM uid range above 0 are required")
	}
	if euid := uint64(os.Geteuid()); euid >= uint64(o.UIDBase) && euid < uint64(o.UIDBase)+uint64(o.UIDCount) {
		return nil, errors.New("cloudhypervisor: the agent's uid is inside the VM uid range: a VMM must never run as the agent")
	}
	if err := checkFirmware(o.Firmware); err != nil {
		return nil, err
	}
	if err := checkParents(filepath.Dir(o.Firmware)); err != nil {
		return nil, fmt.Errorf("cloudhypervisor: the firmware: %w", err)
	}
	if err := checkParents(filepath.Dir(o.RuntimeDir)); err != nil {
		return nil, fmt.Errorf("cloudhypervisor: the runtime directory: %w", err)
	}
	if err := ownDir(o.RuntimeDir); err != nil {
		return nil, err
	}
	rec, err := newRecords(o.StateDir, o.UIDBase, o.UIDCount)
	if err != nil {
		return nil, err
	}
	return &Executor{o: o, rec: rec, held: map[string]*held{}}, nil
}

// checkParents checks dir and every directory above it, up to /, both as
// written and with its symbolic links resolved: each must be owned by root
// or the agent, and each directory not writable by group or others (a
// symbolic link's own mode means nothing; its directory is checked). No one
// else can then replace anything below them.
func checkParents(dir string) error {
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return fmt.Errorf("resolve %s: %w", dir, err)
	}
	euid := uint32(os.Geteuid()) // #nosec G115 -- an euid fits
	for _, start := range []string{dir, real} {
		for p := start; ; p = filepath.Dir(p) {
			var st unix.Stat_t
			if err := unix.Lstat(p, &st); err != nil {
				return fmt.Errorf("stat %s: %w", p, err)
			}
			owned := st.Uid == 0 || st.Uid == euid
			kind := st.Mode & unix.S_IFMT
			if (!owned || (kind != unix.S_IFLNK && (kind != unix.S_IFDIR || st.Mode&0o022 != 0))) && !guard.Off(guard.CHPathParentsPrivate) {
				return fmt.Errorf("%s must be a directory owned by root or the agent and not writable by group or others", p)
			}
			if p == "/" {
				break
			}
		}
	}
	return nil
}

// checkFirmware refuses a firmware that is not a regular file owned by root
// and writable by no one else: every VM boots it.
func checkFirmware(path string) error {
	var st unix.Stat_t
	if err := unix.Stat(path, &st); err != nil {
		return fmt.Errorf("cloudhypervisor: the firmware: %w", err)
	}
	if (st.Mode&unix.S_IFMT != unix.S_IFREG || st.Uid != 0 || st.Mode&0o022 != 0) && !guard.Off(guard.CHFirmwareRootOwned) {
		return errors.New("cloudhypervisor: the firmware must be a regular file owned by root and not writable by group or others")
	}
	return nil
}

// Attach gives the executor the storage and the store it reads step
// references from. The agent calls it after it opened the storage, before
// the operation store's recovery.
func (e *Executor) Attach(s Storage, j *journal.Store) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.storage, e.j = s, j
}

// AttachStorage is Attach with the agent's bindings.
func (e *Executor) AttachStorage(m *binding.Manager, j *journal.Store) error {
	if m == nil || j == nil {
		return errors.New("cloudhypervisor: the bindings and the store are required")
	}
	e.Attach(ManagerStorage(m), j)
	return nil
}

// AttachVMM gives the executor its VMM implementation. A nil one is
// refused: the executor never runs without one.
func (e *Executor) AttachVMM(v VMM) error {
	if v == nil && !guard.Off(guard.CHVMMRequired) {
		return ErrNoVMM
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.vmm = v
	return nil
}

// attached returns the storage, the store and the VMM; it refuses before
// the agent attached all three.
func (e *Executor) attached() (Storage, *journal.Store, VMM, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.vmm == nil && !guard.Off(guard.CHVMMRequired) {
		return nil, nil, nil, ErrNoVMM
	}
	if e.storage == nil || e.j == nil {
		return nil, nil, nil, ErrNotAttached
	}
	return e.storage, e.j, e.vmm, nil
}

// vmmOnly returns the VMM; it refuses before the agent attached one.
func (e *Executor) vmmOnly() (VMM, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.vmm == nil && !guard.Off(guard.CHVMMRequired) {
		return nil, ErrNoVMM
	}
	return e.vmm, nil
}

// takeHeld removes and returns vm's boot handle, if any.
func (e *Executor) takeHeld(vm string) *held {
	e.mu.Lock()
	defer e.mu.Unlock()
	h := e.held[vm]
	delete(e.held, vm)
	return h
}

// hasHeld reports whether vm has a kept boot handle.
func (e *Executor) hasHeld(vm string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.held[vm] != nil
}

// putHeld keeps h as vm's boot handle.
func (e *Executor) putHeld(vm string, h *held) {
	if h == nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.held[vm] = h
}

// Plan implements executor.Executor.
func (e *Executor) Plan(kind providerv1.OperationKind) ([]executor.Step, error) {
	switch kind {
	case providerv1.OperationKind_OPERATION_KIND_CREATE:
		return []executor.Step{{Name: StepPrepareStorage}, {Name: StepLaunch, Once: true}, {Name: StepBoot}, {Name: StepWaitRunning}}, nil
	case providerv1.OperationKind_OPERATION_KIND_DELETE:
		return []executor.Step{{Name: StepStop}, {Name: StepKill, Irreversible: true}, {Name: StepStorageDelete, Irreversible: true}, {Name: StepForget}}, nil
	case providerv1.OperationKind_OPERATION_KIND_POWER_ON:
		return []executor.Step{{Name: StepBoot}, {Name: StepWaitRunning}}, nil
	case providerv1.OperationKind_OPERATION_KIND_POWER_OFF:
		return []executor.Step{{Name: StepPowerOff}}, nil
	case providerv1.OperationKind_OPERATION_KIND_REBOOT:
		return []executor.Step{{Name: StepReboot}, {Name: StepWaitRunning}}, nil
	case providerv1.OperationKind_OPERATION_KIND_SHUTDOWN_GRACEFUL:
		return []executor.Step{{Name: StepShutdown}}, nil
	}
	return nil, fmt.Errorf("%s: %w", kind, executor.ErrUnsupportedKind)
}

// RunsWithoutRequest implements executor.RequestOptional: a Create needs its
// image, seed and size; every other kind runs from the VM record alone.
func (e *Executor) RunsWithoutRequest(kind providerv1.OperationKind) bool {
	return kind != providerv1.OperationKind_OPERATION_KIND_CREATE
}

// stepRef returns the storage reference of op's step: the step's index in
// the plan, and the enrolment of op's existing storage record or, without
// one, the active enrolment (a step runs only in it).
func (e *Executor) stepRef(ctx context.Context, j *journal.Store, op executor.Operation, step executor.Step) (binding.StepRef, error) {
	plan, err := e.Plan(op.Kind)
	if err != nil {
		return binding.StepRef{}, err
	}
	idx := -1
	for i, st := range plan {
		if st.Name == step.Name {
			idx = i
		}
	}
	if idx < 0 {
		return binding.StepRef{}, fmt.Errorf("cloudhypervisor: step %q is not in the %v plan", step.Name, op.Kind)
	}
	sub, err := storage.StepSubKey(idx)
	if err != nil {
		return binding.StepRef{}, err
	}
	ref := binding.StepRef{OpID: append([]byte(nil), op.OpID...), Step: sub}
	err = j.View(ctx, func(tx *journal.Tx) error {
		if err := tx.ForEach(storage.BucketOps, nil, func(k, _ []byte) error {
			r, s, err := storage.ParseOpKey(k)
			if err == nil && s == sub && bytes.Equal(r.OpID, op.OpID) {
				ref.EnrolmentID = r.EnrolmentID
			}
			return nil
		}); err != nil {
			return err
		}
		if ref.EnrolmentID != nil {
			return nil
		}
		act, _, ok, err := opstore.ActiveEnrolmentTx(tx)
		if err != nil {
			return err
		}
		if !ok {
			return errors.New("cloudhypervisor: no active enrolment")
		}
		ref.EnrolmentID = act
		return nil
	})
	return ref, err
}

// paths returns vm's runtime directory, API socket directory and API socket
// path, all derived from the VM UID under the runtime directory.
func (e *Executor) paths(vm string) (dir, apiDir, socket string, err error) {
	if !vmUIDRE.MatchString(vm) {
		return "", "", "", fmt.Errorf("cloudhypervisor: %q is not a VM UID", vm)
	}
	dir = filepath.Join(e.o.RuntimeDir, vm)
	apiDir = filepath.Join(dir, apiDirName)
	socket = filepath.Join(apiDir, APISocketName)
	if err := checkSocketPath(socket); err != nil {
		return "", "", "", err
	}
	return dir, apiDir, socket, nil
}

// client returns an API client of vm's VMM. Its connections must reach the
// listener the agent itself created (listenAPI).
func (e *Executor) client(vm string) (*Client, error) {
	_, _, socket, err := e.paths(vm)
	if err != nil {
		return nil, err
	}
	o := e.o.Client
	o.Peer = &Peer{UID: uint32(os.Geteuid())} // #nosec G115 -- an euid fits
	return NewClient(socket, o)
}

// ownDir creates dir (mode 0700) when it is missing and checks that it is a
// directory, not a symbolic link, owned by the agent and reachable by no
// one else.
func ownDir(dir string) error {
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return fmt.Errorf("cloudhypervisor: create %s: %w", filepath.Base(dir), err)
	}
	var st unix.Stat_t
	if err := unix.Lstat(dir, &st); err != nil {
		return fmt.Errorf("cloudhypervisor: stat %s: %w", filepath.Base(dir), err)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR || int(st.Uid) != os.Geteuid() || st.Mode&0o077 != 0 {
		return fmt.Errorf("cloudhypervisor: %s is not a private directory of the agent", filepath.Base(dir))
	}
	return nil
}

// listenAPI binds and listens on the VMM's API socket in apiDir (removing a
// stale one first) and returns the listening descriptor, for the VMM. The
// socket file is the agent's, mode 0600.
func listenAPI(apiDir string) (*os.File, error) {
	sock := filepath.Join(apiDir, APISocketName)
	if err := os.Remove(sock); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("cloudhypervisor: remove a stale API socket: %w", err)
	}
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: sock, Net: "unix"})
	if err != nil {
		return nil, fmt.Errorf("cloudhypervisor: listen on the API socket: %w", err)
	}
	ln.SetUnlinkOnClose(false)
	defer func() { _ = ln.Close() }()
	if err := os.Chmod(sock, 0o600); err != nil {
		return nil, fmt.Errorf("cloudhypervisor: the API socket's mode: %w", err)
	}
	f, err := ln.File()
	if err != nil {
		return nil, fmt.Errorf("cloudhypervisor: the API socket's descriptor: %w", err)
	}
	return f, nil
}

// state is what the executor reads about vm's VMM: whether it is found and,
// when it is, vm.info's state ("" for a VMM without a VM).
type state struct {
	found bool
	state string
}

// running reports a booted VM.
func (s state) running() bool {
	return s.found && (s.state == StateRunning || s.state == StatePaused)
}

// find asks v for vm's VMM, expecting the uid vm claims (0 when it claims
// none, so any process in its leaf is unknown, never its VMM).
func (e *Executor) find(ctx context.Context, v VMM, vm string) (Process, bool, error) {
	uid, _, _, err := e.rec.claimOf(vm)
	if err != nil {
		return Process{}, false, err
	}
	return v.Find(ctx, vm, uid)
}

// read reads vm's VMM. An error means unknown.
func (e *Executor) read(ctx context.Context, v VMM, vm string) (state, error) {
	_, found, err := e.find(ctx, v, vm)
	if err != nil || !found {
		return state{}, err
	}
	c, err := e.client(vm)
	if err != nil {
		return state{}, err
	}
	defer c.Close()
	info, err := c.Info(ctx)
	if errors.Is(err, ErrNotCreated) {
		return state{found: true}, nil
	}
	if err != nil {
		return state{}, err
	}
	return state{found: true, state: info.State}, nil
}

// Run implements executor.Executor.
func (e *Executor) Run(ctx context.Context, op executor.Operation, step executor.Step) error {
	switch step.Name {
	case StepPrepareStorage:
		return e.runPrepare(ctx, op, step)
	case StepLaunch:
		return e.runLaunch(ctx, op)
	case StepBoot:
		return e.ensureBooted(ctx, op)
	case StepWaitRunning:
		return e.waitRunning(ctx, op.VMUID)
	case StepStop:
		return e.powerButton(ctx, op.VMUID, false)
	case StepShutdown:
		return e.powerButton(ctx, op.VMUID, true)
	case StepKill:
		return e.kill(ctx, op.VMUID)
	case StepPowerOff:
		return e.powerOff(ctx, op.VMUID)
	case StepReboot:
		return e.reboot(ctx, op)
	case StepStorageDelete:
		s, j, _, err := e.attached()
		if err != nil {
			return err
		}
		ref, err := e.stepRef(ctx, j, op, step)
		if err != nil {
			return err
		}
		return s.DeleteBinding(ctx, ref, op.VMUID, op.BindingID)
	case StepForget:
		return e.forget(ctx, op)
	}
	return fmt.Errorf("%w: unknown step %q", executor.ErrNotPerformed, step.Name)
}

// runPrepare claims the VM's uid and prepares its binding.
func (e *Executor) runPrepare(ctx context.Context, op executor.Operation, step executor.Step) error {
	s, j, _, err := e.attached()
	if err != nil {
		return err
	}
	ref, err := e.stepRef(ctx, j, op, step)
	if err != nil {
		return err
	}
	var spec *binding.BindingSpec
	var serr error
	claimed := false
	b := hex.EncodeToString(op.BindingID)
	if op.Payload != nil {
		if _, _, err := e.shape(op); err != nil {
			return fmt.Errorf("%w: %w", executor.ErrNotPerformed, err)
		}
		_, _, had, err := e.rec.claimOf(op.VMUID)
		if err != nil {
			return fmt.Errorf("%w: %w", executor.ErrNotPerformed, err)
		}
		uid, err := e.rec.claim(op.VMUID, b)
		if err != nil {
			return fmt.Errorf("%w: %w", executor.ErrNotPerformed, err)
		}
		claimed = !had
		spec, serr = fakestorage.BindingSpec(op, e.o.Pool, uid)
	}
	err = s.PrepareBinding(ctx, ref, spec)
	if serr != nil && binding.ReasonOf(err) == binding.ReasonNoRequest {
		err = fmt.Errorf("%w: %w", executor.ErrNotPerformed, serr)
	}
	if errors.Is(err, executor.ErrNotPerformed) && (claimed || guard.Off(guard.CHPrepareReleasesOwnClaim)) {
		// Nothing of the binding remains, and the uid was claimed by this
		// run: release it, or the clean failure that follows (which
		// forgets the placement, and after which the manager sends no
		// Delete) would leave it claimed for ever. A claim that was
		// already there is never released here: it may be a launched
		// placement's.
		if rerr := e.rec.release(op.VMUID, b); rerr != nil {
			// The claim is left: report the step in doubt (no longer
			// definitely not performed) rather than hide the claim.
			return fmt.Errorf("cloudhypervisor: release the uid claim of a binding not prepared (%v): %w", err, rerr)
		}
	}
	return err
}

// classJSON is the part of the Create request's class this executor reads.
type classJSON struct {
	CPU       int32
	MemoryMiB int32
}

// shape is the VM's size from a Create request: the class's CPU and memory,
// with defaults for zero values, bounded by the options.
func (e *Executor) shape(op executor.Operation) (uint32, uint64, error) {
	var req providerv1.CreateRequest
	if err := proto.Unmarshal(op.Payload, &req); err != nil {
		return 0, 0, fmt.Errorf("%w: does not decode", errRequest)
	}
	var class classJSON
	if c := req.GetClassJson(); c != "" {
		if err := json.Unmarshal([]byte(c), &class); err != nil {
			return 0, 0, fmt.Errorf("%w: class does not decode", errRequest)
		}
	}
	vcpus, mem := int64(class.CPU), int64(class.MemoryMiB)
	if vcpus == 0 {
		vcpus = defaultVCPUs
	}
	if mem == 0 {
		mem = defaultMemoryMiB
	}
	if vcpus < 1 || vcpus > int64(e.o.MaxVCPUs) {
		return 0, 0, fmt.Errorf("%w: the vCPU count is outside [1, %d]", errRequest, e.o.MaxVCPUs)
	}
	if mem < minMemoryMiB || uint64(mem) > e.o.MaxMemoryMiB {
		return 0, 0, fmt.Errorf("%w: the memory size is outside [%d, %d] MiB", errRequest, minMemoryMiB, e.o.MaxMemoryMiB)
	}
	return uint32(vcpus), uint64(mem), nil
}

// runLaunch is the launch step: the VM record, the binding verified for a
// boot, the VMM spawned and vm.create. The boot handle is kept for the boot
// step. A failure after the spawn kills the VMM; once its leaf is seen
// empty, the handle is dropped and the step reports that it did nothing.
func (e *Executor) runLaunch(ctx context.Context, op executor.Operation) error {
	s, _, v, err := e.attached()
	if err != nil {
		return fmt.Errorf("%w: %w", executor.ErrNotPerformed, err)
	}
	if op.Payload == nil {
		return fmt.Errorf("%w: the create request bytes are not present", executor.ErrNotPerformed)
	}
	vcpus, mem, err := e.shape(op)
	if err != nil {
		return fmt.Errorf("%w: %w", executor.ErrNotPerformed, err)
	}
	b := hex.EncodeToString(op.BindingID)
	uid, c, ok, err := e.rec.claimOf(op.VMUID)
	switch {
	case err != nil:
		return fmt.Errorf("%w: %w", executor.ErrNotPerformed, err)
	case !ok || c.Binding != b:
		return fmt.Errorf("%w: the VM holds no uid for this placement", executor.ErrNotPerformed)
	}
	if _, found, err := e.find(ctx, v, op.VMUID); err != nil {
		return fmt.Errorf("%w: find the VMM: %w", executor.ErrNotPerformed, err)
	} else if found && !guard.Off(guard.CHLaunchRefusesLive) {
		return fmt.Errorf("%w: a VMM of VM %s already runs", executor.ErrNotPerformed, op.VMUID)
	}
	rec := vmRecord{Binding: b, UnixUID: uid, VCPUs: vcpus, MemoryMiB: mem, LaunchOp: hex.EncodeToString(op.OpID)}
	if err := e.rec.write(op.VMUID, rec); err != nil {
		return err
	}
	h, err := s.Boot(ctx, op.VMUID, op.BindingID, uid)
	if err != nil {
		return err
	}
	if err := e.spawnCreate(ctx, v, op.OpID, op.VMUID, &rec, h); err != nil {
		return err
	}
	e.putHeld(op.VMUID, &held{op: append([]byte(nil), op.OpID...), h: h})
	return nil
}

// spawnCreate spawns vm's VMM for rec on the verified files of h, records
// the process, waits for the API and creates the VM. On failure the VMM is
// discarded (discard).
func (e *Executor) spawnCreate(ctx context.Context, v VMM, opID []byte, vm string, rec *vmRecord, h BootHandle) error {
	cfg, sp, err := e.config(vm, rec, h.Disks())
	if err != nil {
		h.Abort()
		return fmt.Errorf("%w: %w", executor.ErrNotPerformed, err)
	}
	dir, apiDir, _, err := e.paths(vm)
	if err != nil {
		h.Abort()
		return fmt.Errorf("%w: %w", executor.ErrNotPerformed, err)
	}
	for _, d := range []string{dir, apiDir} {
		if err := ownDir(d); err != nil {
			h.Abort()
			return fmt.Errorf("%w: %w", executor.ErrNotPerformed, err)
		}
	}
	api, err := listenAPI(apiDir)
	if err != nil {
		h.Abort()
		return fmt.Errorf("%w: %w", executor.ErrNotPerformed, err)
	}
	defer func() { _ = api.Close() }()
	lim := e.outputLimits()
	serial, err := startSerial(dir, lim, e.keepOutput(vm, serialFDSuffix))
	if err != nil {
		h.Abort()
		return fmt.Errorf("%w: %w", executor.ErrNotPerformed, err)
	}
	defer func() { _ = serial.Close() }()
	vlog, err := startLog(dir, lim, e.keepOutput(vm, logFDSuffix))
	if err != nil {
		h.Abort()
		return fmt.Errorf("%w: %w", executor.ErrNotPerformed, err)
	}
	defer func() { _ = vlog.Close() }()
	if err := v.EnsureLeaf(ctx, vm, rec.UnixUID, rec.MemoryMiB); err != nil {
		h.Abort()
		return fmt.Errorf("%w: the VM leaf: %w", executor.ErrNotPerformed, err)
	}
	sp.OpID, sp.APIListener, sp.Serial, sp.Log = append([]byte(nil), opID...), api, serial, vlog
	p, err := v.Spawn(ctx, sp)
	if err != nil {
		return e.discard(ctx, v, vm, h, fmt.Errorf("spawn the VMM: %w", err))
	}
	rec.PID, rec.StartTime = p.PID, p.StartTime
	if err := e.rec.write(vm, *rec); err != nil {
		return e.discard(ctx, v, vm, h, err)
	}
	c, err := e.client(vm)
	if err != nil {
		return e.discard(ctx, v, vm, h, err)
	}
	defer c.Close()
	if err := e.waitAPI(ctx, c); err != nil {
		return e.discard(ctx, v, vm, h, err)
	}
	if err := c.Create(ctx, cfg); err != nil {
		return e.discard(ctx, v, vm, h, err)
	}
	return nil
}

// config builds the VM's configuration and spawn request from rec and the
// verified files: the root disk (raw, read-write) first, then the data
// disks, then the seed (raw, read-only); serial output to the VMM's
// standard output, no console, no network.
func (e *Executor) config(vm string, rec *vmRecord, disks []binding.Attachment) (VMConfig, VMSpawn, error) {
	var root, seed *binding.Attachment
	var data []binding.Attachment
	for i := range disks {
		switch d := &disks[i]; {
		case d.ID == ready.RoleRoot && !d.ReadOnly:
			root = d
		case d.ID == ready.RoleSeed && d.ReadOnly:
			seed = d
		case strings.HasPrefix(d.ID, ready.RoleData+"-") && !d.ReadOnly:
			data = append(data, *d)
		default:
			return VMConfig{}, VMSpawn{}, fmt.Errorf("cloudhypervisor: unexpected verified file %q", d.ID)
		}
	}
	if root == nil || seed == nil {
		return VMConfig{}, VMSpawn{}, errors.New("cloudhypervisor: the verified files lack the root disk or the seed")
	}
	cfg := VMConfig{
		CPUs:    CPUsConfig{BootVCPUs: rec.VCPUs, MaxVCPUs: rec.VCPUs},
		Memory:  MemoryConfig{Size: rec.MemoryMiB * mib},
		Payload: PayloadConfig{Firmware: e.o.Firmware},
		Serial:  ConsoleConfig{Mode: ModeTty},
		Console: ConsoleConfig{Mode: ModeOff},
	}
	sp := VMSpawn{VMUID: vm, UnixUID: rec.UnixUID, VCPUs: rec.VCPUs, MemoryMiB: rec.MemoryMiB, Firmware: e.o.Firmware,
		RootDisk: root.Path, Seed: seed.Path}
	cfg.Disks = append(cfg.Disks, DiskConfig{Path: root.Path, ImageType: ImageTypeRaw, ID: root.ID})
	for _, d := range data {
		cfg.Disks = append(cfg.Disks, DiskConfig{Path: d.Path, ImageType: ImageTypeRaw, ID: d.ID})
		sp.DataDisks = append(sp.DataDisks, d.Path)
	}
	cfg.Disks = append(cfg.Disks, DiskConfig{Path: seed.Path, ReadOnly: true, ImageType: ImageTypeRaw, ID: seed.ID})
	return cfg, sp, nil
}

// waitAPI waits, bounded by SocketWait, until the VMM answers vmm.ping.
func (e *Executor) waitAPI(ctx context.Context, c *Client) error {
	ctx, cancel := context.WithTimeout(ctx, e.o.SocketWait)
	defer cancel()
	t := time.NewTicker(e.o.Poll)
	defer t.Stop()
	for {
		_, err := c.Ping(ctx)
		if err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("cloudhypervisor: the VMM API did not answer: %w", err)
		case <-t.C:
		}
	}
}

// discard kills vm's VMM after a failed launch or boot. Once the leaf is seen
// empty the handle is dropped and cause is returned as not performed;
// otherwise the handle is kept (the binding stays locked: no storage
// operation may run on files a VMM may still hold) and the effect is in
// doubt.
func (e *Executor) discard(ctx context.Context, v VMM, vm string, h BootHandle, cause error) error {
	if err := e.killConfirmed(ctx, v, vm); err != nil {
		e.putHeld(vm, &held{h: h})
		return errors.Join(cause, err)
	}
	h.Abort()
	return fmt.Errorf("%w: %w", executor.ErrNotPerformed, cause)
}

// killConfirmed kills vm's leaf and checks that it is empty. It runs even
// when ctx has ended (a step past its deadline must still clean up),
// bounded by PowerOffWait.
func (e *Executor) killConfirmed(ctx context.Context, v VMM, vm string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), e.o.PowerOffWait)
	defer cancel()
	if err := v.Kill(ctx, vm); err != nil {
		return fmt.Errorf("cloudhypervisor: kill the VMM: %w", err)
	}
	_, found, err := e.find(ctx, v, vm)
	switch {
	case err != nil:
		return fmt.Errorf("cloudhypervisor: find the VMM after its kill: %w", err)
	case found && !guard.Off(guard.CHRelaunchKillConfirmed):
		return errors.New("cloudhypervisor: the VMM is still found after its kill")
	}
	return nil
}

// record returns vm's record and checks that it is op's placement.
func (e *Executor) record(op executor.Operation) (vmRecord, error) {
	rec, ok, err := e.rec.read(op.VMUID)
	switch {
	case err != nil:
		return vmRecord{}, err
	case !ok:
		return vmRecord{}, fmt.Errorf("%w: VM %s is not on this host", executor.ErrNotPerformed, op.VMUID)
	case rec.Binding != hex.EncodeToString(op.BindingID):
		return vmRecord{}, fmt.Errorf("%w: VM %s is on this host for another placement", executor.ErrNotPerformed, op.VMUID)
	}
	return rec, nil
}

// ensureBooted boots vm. A VMM found booted is done (its kept boot handle,
// if any, is confirmed and released). A VMM found created and never booted
// is booted under its kept handle; without one (lost with an agent restart)
// it never opened a disk, so it is killed and, once its leaf is seen empty,
// launched again under a fresh verification. Without a VMM, the VM is
// launched and booted.
func (e *Executor) ensureBooted(ctx context.Context, op executor.Operation) error {
	s, _, v, err := e.attached()
	if err != nil {
		return err
	}
	rec, err := e.record(op)
	if err != nil {
		return err
	}
	vm := op.VMUID
	hd := e.takeHeld(vm)
	st, err := e.read(ctx, v, vm)
	if err != nil {
		e.putHeld(vm, hd)
		return err
	}
	if st.found {
		switch {
		case st.running():
			if hd == nil {
				return nil
			}
			return e.confirm(ctx, v, vm, hd.h)
		case hd != nil:
			return e.bootHeld(ctx, v, vm, hd.h)
		}
		// Created (or a VMM without a VM, or shut down) and no handle: the
		// VMM opened no disk under a verification this agent holds.
		if err := e.killConfirmed(ctx, v, vm); err != nil {
			return err
		}
	} else if hd != nil {
		// The VMM is gone; it holds nothing any more.
		hd.h.Abort()
	}
	h, err := s.Boot(ctx, vm, op.BindingID, rec.UnixUID)
	if err != nil {
		return err
	}
	if err := e.spawnCreate(ctx, v, op.OpID, vm, &rec, h); err != nil {
		return err
	}
	return e.bootHeld(ctx, v, vm, h)
}

// bootHeld boots vm's created VM, then confirms and releases h.
func (e *Executor) bootHeld(ctx context.Context, v VMM, vm string, h BootHandle) error {
	c, err := e.client(vm)
	if err != nil {
		return e.discard(ctx, v, vm, h, err)
	}
	defer c.Close()
	if err := c.Boot(ctx); err != nil {
		return e.discard(ctx, v, vm, h, err)
	}
	return e.confirm(ctx, v, vm, h)
}

// confirm waits, bounded by LockWait, until the VMM holds its locks on the
// verified files, then releases h; on failure the VMM is discarded.
func (e *Executor) confirm(ctx context.Context, v VMM, vm string, h BootHandle) error {
	cctx, cancel := context.WithTimeout(ctx, e.o.LockWait)
	err := h.ConfirmLocked(cctx)
	cancel()
	if err == nil {
		err = h.Release()
	}
	if err != nil {
		return e.discard(ctx, v, vm, h, fmt.Errorf("the VMM does not hold the verified files: %w", err))
	}
	return nil
}

// poll calls fn every Poll until it reports done, fn fails, or wait ends
// (errTimeout).
func (e *Executor) poll(ctx context.Context, wait time.Duration, errTimeout error, fn func(context.Context) (bool, error)) error {
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	t := time.NewTicker(e.o.Poll)
	defer t.Stop()
	for {
		done, err := fn(ctx)
		if err != nil || done {
			return err
		}
		select {
		case <-ctx.Done():
			return errTimeout
		case <-t.C:
		}
	}
}

// waitRunning waits, bounded by BootWait, until vm.info reports Running.
func (e *Executor) waitRunning(ctx context.Context, vm string) error {
	v, err := e.vmmOnly()
	if err != nil {
		return err
	}
	return e.poll(ctx, e.o.BootWait, errors.New("cloudhypervisor: the VM is not running in time"), func(ctx context.Context) (bool, error) {
		st, err := e.read(ctx, v, vm)
		switch {
		case err != nil:
			return false, err
		case !st.found:
			return false, errors.New("cloudhypervisor: the VMM is gone")
		}
		return st.state == StateRunning, nil
	})
}

// powerButton presses vm's power button when it runs and waits, bounded by
// ShutdownWait, until it no longer runs. strict makes a guest that did not
// stop in time an error (ErrShutdownTimeout); otherwise the step is done
// and the kill that follows stops it.
func (e *Executor) powerButton(ctx context.Context, vm string, strict bool) error {
	v, err := e.vmmOnly()
	if err != nil {
		return err
	}
	st, err := e.read(ctx, v, vm)
	if err != nil || !st.running() {
		return err
	}
	c, err := e.client(vm)
	if err != nil {
		return err
	}
	defer c.Close()
	if err := c.PowerButton(ctx); err != nil {
		return err
	}
	err = e.poll(ctx, e.o.ShutdownWait, ErrShutdownTimeout, func(ctx context.Context) (bool, error) {
		st, err := e.read(ctx, v, vm)
		return err == nil && !st.running(), nil
	})
	if errors.Is(err, ErrShutdownTimeout) && !strict {
		return nil
	}
	return err
}

// kill kills vm's leaf, confirms it empty and drops any kept boot handle.
func (e *Executor) kill(ctx context.Context, vm string) error {
	v, err := e.vmmOnly()
	if err != nil {
		return err
	}
	if err := e.killConfirmed(ctx, v, vm); err != nil {
		return err
	}
	if hd := e.takeHeld(vm); hd != nil {
		hd.h.Abort()
	}
	return nil
}

// powerOff asks the VMM to shut down and exit, waits for it, bounded by
// PowerOffWait, then kills what remains.
func (e *Executor) powerOff(ctx context.Context, vm string) error {
	v, err := e.vmmOnly()
	if err != nil {
		return err
	}
	if _, found, err := e.find(ctx, v, vm); err != nil || !found {
		if err == nil {
			if hd := e.takeHeld(vm); hd != nil {
				hd.h.Abort()
			}
		}
		return err
	}
	if c, err := e.client(vm); err == nil {
		_ = c.ShutdownVMM(ctx)
		c.Close()
		_ = e.poll(ctx, e.o.PowerOffWait, errors.New("timeout"), func(ctx context.Context) (bool, error) {
			_, found, err := e.find(ctx, v, vm)
			return err == nil && !found, nil
		})
	}
	return e.kill(ctx, vm)
}

// reboot reboots vm when it runs, and boots it otherwise.
func (e *Executor) reboot(ctx context.Context, op executor.Operation) error {
	v, err := e.vmmOnly()
	if err != nil {
		return err
	}
	st, err := e.read(ctx, v, op.VMUID)
	if err != nil {
		return err
	}
	if !st.running() {
		return e.ensureBooted(ctx, op)
	}
	// A running VM whose boot is unconfirmed (a kept handle) is confirmed
	// first, or the reboot fails: a reboot never reports success for a VMM
	// that never proved it locked the verified files.
	if e.hasHeld(op.VMUID) && !guard.Off(guard.CHRebootConfirmsHeld) {
		if err := e.ensureBooted(ctx, op); err != nil {
			return err
		}
	}
	c, err := e.client(op.VMUID)
	if err != nil {
		return err
	}
	defer c.Close()
	return c.Reboot(ctx)
}

// forget removes the runtime directory, the VM leaf, the record and the uid
// claim of op's VM. It
// refuses while a VMM of the VM is found, and, removing nothing, when the
// record or the claim is another placement's.
func (e *Executor) forget(ctx context.Context, op executor.Operation) error {
	vm, b := op.VMUID, hex.EncodeToString(op.BindingID)
	v, err := e.vmmOnly()
	if err != nil {
		return err
	}
	if _, found, err := e.find(ctx, v, vm); err != nil || found {
		return errors.Join(errors.New("cloudhypervisor: a VMM of the VM may still run"), err)
	}
	if rec, ok, err := e.rec.read(vm); err != nil {
		return err
	} else if ok && rec.Binding != b {
		return fmt.Errorf("%w: VM %s is on this host for another placement", executor.ErrNotPerformed, vm)
	}
	if _, c, ok, err := e.rec.claimOf(vm); err != nil {
		return err
	} else if ok && c.Binding != b {
		return fmt.Errorf("%w: VM %s holds its uid for another placement", executor.ErrNotPerformed, vm)
	}
	dir, _, _, err := e.paths(vm)
	if err != nil {
		return err
	}
	if err := os.RemoveAll(dir); err != nil {
		return fmt.Errorf("cloudhypervisor: remove the runtime directory: %w", err)
	}
	e.dropOutputs(vm)
	// The leaf goes before the uid claim: the helper's binding of the uid
	// to this VM is released only once nothing of the VM is left.
	if err := v.Remove(ctx, vm); err != nil {
		return fmt.Errorf("cloudhypervisor: remove the VM leaf: %w", err)
	}
	if err := e.rec.remove(vm); err != nil {
		return err
	}
	return e.rec.release(vm, b)
}

// Inspect implements executor.Executor.
func (e *Executor) Inspect(ctx context.Context, op executor.Operation, step executor.Step) (executor.Evidence, error) {
	switch step.Name {
	case StepPrepareStorage:
		s, j, _, err := e.attached()
		if err != nil {
			return executor.EvidenceUnknown, err
		}
		ref, err := e.stepRef(ctx, j, op, step)
		if err != nil {
			return executor.EvidenceUnknown, err
		}
		return s.ResolvePrepare(ctx, ref)
	case StepStorageDelete, StepKill:
		return goalEvidence(e.Goal(ctx, op, step))
	case StepForget:
		_, rok, err := e.rec.read(op.VMUID)
		if err != nil {
			return executor.EvidenceUnknown, err
		}
		_, _, cok, err := e.rec.claimOf(op.VMUID)
		if err != nil {
			return executor.EvidenceUnknown, err
		}
		return evidence(!rok && !cok), nil
	}
	v, err := e.vmmOnly()
	if err != nil {
		return executor.EvidenceUnknown, err
	}
	switch step.Name {
	case StepLaunch:
		rec, ok, err := e.rec.read(op.VMUID)
		if err != nil {
			return executor.EvidenceUnknown, err
		}
		if !ok || rec.LaunchOp != hex.EncodeToString(op.OpID) {
			return executor.EvidenceAbsent, nil
		}
		if rec.PID != 0 {
			return executor.EvidencePresent, nil
		}
		_, found, err := e.find(ctx, v, op.VMUID)
		if err != nil {
			return executor.EvidenceUnknown, err
		}
		return evidence(found), nil
	case StepBoot, StepWaitRunning, StepReboot:
		// A kept boot handle means a boot whose lock confirmation did not
		// finish, or a failed VMM not confirmed gone: the VMM may run on
		// files it never proved it locked. Never done.
		if e.hasHeld(op.VMUID) && !guard.Off(guard.CHHeldBootUnknown) {
			return executor.EvidenceUnknown, errors.New("cloudhypervisor: a boot of the VM is unconfirmed")
		}
		st, err := e.read(ctx, v, op.VMUID)
		if err != nil {
			return executor.EvidenceUnknown, err
		}
		return evidence(st.running()), nil
	case StepStop, StepShutdown, StepPowerOff:
		st, err := e.read(ctx, v, op.VMUID)
		if err != nil {
			return executor.EvidenceUnknown, err
		}
		if step.Name == StepPowerOff {
			return evidence(!st.found), nil
		}
		return evidence(!st.running()), nil
	}
	return executor.EvidenceUnknown, fmt.Errorf("cloudhypervisor: unknown step %q", step.Name)
}

func evidence(present bool) executor.Evidence {
	if present {
		return executor.EvidencePresent
	}
	return executor.EvidenceAbsent
}

func goalEvidence(ok bool, err error) (executor.Evidence, error) {
	switch {
	case err != nil:
		return executor.EvidenceUnknown, err
	case ok:
		return executor.EvidencePresent, nil
	}
	return executor.EvidenceUnknown, nil
}

// Goal implements executor.Executor.
func (e *Executor) Goal(ctx context.Context, op executor.Operation, step executor.Step) (bool, error) {
	switch step.Name {
	case StepKill:
		v, err := e.vmmOnly()
		if err != nil {
			return false, err
		}
		_, found, err := e.find(ctx, v, op.VMUID)
		if err != nil {
			return false, err
		}
		if !found {
			if hd := e.takeHeld(op.VMUID); hd != nil {
				hd.h.Abort()
			}
		}
		return !found, nil
	case StepStorageDelete:
		s, j, _, err := e.attached()
		if err != nil {
			return false, err
		}
		ref, err := e.stepRef(ctx, j, op, step)
		if err != nil {
			return false, err
		}
		return s.DeleteGoal(ctx, ref, op.VMUID, op.BindingID)
	case StepPrepareStorage:
		ev, err := e.Inspect(ctx, op, step)
		if err != nil || ev == executor.EvidenceUnknown {
			return false, errors.Join(errors.New("cloudhypervisor: storage step undecided"), err)
		}
		return ev == executor.EvidencePresent, nil
	}
	return false, fmt.Errorf("cloudhypervisor: step %q has no goal check", step.Name)
}

// Describe implements executor.Describer: the VM exists while its record or
// its VMM does, and runs while vm.info reports it booted.
func (e *Executor) Describe(ctx context.Context, vm string) (executor.VMState, error) {
	v, err := e.vmmOnly()
	if err != nil {
		return executor.VMState{}, err
	}
	_, ok, err := e.rec.read(vm)
	if err != nil {
		return executor.VMState{}, err
	}
	st, err := e.read(ctx, v, vm)
	if err != nil {
		return executor.VMState{Exists: true}, err
	}
	if !ok && !st.found {
		return executor.VMState{}, nil
	}
	return executor.VMState{Exists: true, Running: st.running()}, nil
}

// StopAll implements executor.Stopper: every running VM gets its power
// button, then, once ShutdownWait passed (or ctx ended), every VMM still
// found is killed.
func (e *Executor) StopAll(ctx context.Context) error {
	v, err := e.vmmOnly()
	if err != nil {
		return err
	}
	all, err := e.rec.all()
	if err != nil {
		return err
	}
	var errs []error
	pressed := map[string]bool{}
	for vm := range all {
		st, err := e.read(ctx, v, vm)
		if err != nil || !st.running() {
			errs = append(errs, err)
			continue
		}
		c, err := e.client(vm)
		if err == nil {
			err = c.PowerButton(ctx)
			c.Close()
		}
		errs = append(errs, err)
		pressed[vm] = err == nil
	}
	_ = e.poll(ctx, e.o.ShutdownWait, ErrShutdownTimeout, func(ctx context.Context) (bool, error) {
		for vm, p := range pressed {
			if st, err := e.read(ctx, v, vm); p && (err != nil || st.running()) {
				return false, nil
			}
		}
		return true, nil
	})
	// The kills run even when ctx ended, bounded by PowerOffWait.
	kctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), e.o.PowerOffWait)
	defer cancel()
	for vm := range all {
		if _, found, err := e.find(kctx, v, vm); err != nil || found {
			errs = append(errs, err, e.kill(kctx, vm))
		}
	}
	return errors.Join(errs...)
}

// Traces implements executor.TraceScanner: a VM record whose launch was op's
// is an operation trace, a VM record (or a uid claim) of op's VM and
// binding is a Create's placement trace, and the storage's traces. It reads
// files replaced by a rename and takes no lock a step holds.
func (e *Executor) Traces(ctx context.Context, op executor.Operation) (executor.Trace, error) {
	if err := ctx.Err(); err != nil {
		return executor.Trace{}, fmt.Errorf("cloudhypervisor trace scan: %w", err)
	}
	all, err := e.rec.all()
	if err != nil {
		return executor.Trace{}, fmt.Errorf("cloudhypervisor trace scan: %w", err)
	}
	opHex, b := hex.EncodeToString(op.OpID), hex.EncodeToString(op.BindingID)
	var t executor.Trace
	for _, r := range all {
		if r.LaunchOp == opHex {
			t.Op = true
		}
	}
	if op.Kind == providerv1.OperationKind_OPERATION_KIND_CREATE {
		if r, ok := all[op.VMUID]; ok && r.Binding == b {
			t.Placement = true
		}
		if _, c, ok, err := e.rec.claimOf(op.VMUID); err != nil {
			return executor.Trace{}, fmt.Errorf("cloudhypervisor trace scan: %w", err)
		} else if ok && c.Binding == b {
			t.Placement = true
		}
	}
	e.mu.Lock()
	s := e.storage
	e.mu.Unlock()
	if s == nil {
		return t, ErrNotAttached
	}
	st, err := s.Traces(ctx, op)
	if err != nil {
		return t, err
	}
	return executor.Trace{Op: t.Op || st.Op, Placement: t.Placement || st.Placement}, nil
}

// SerialTail returns the last n bytes (at most the serial bound) of vm's
// serial output, for evidence and debugging. It is never put into a
// Kubernetes status.
func (e *Executor) SerialTail(vm string, n int64) ([]byte, error) {
	dir, _, _, err := e.paths(vm)
	if err != nil {
		return nil, err
	}
	return serialTail(dir, n, e.o.SerialMaxBytes)
}

// TrimSerial trims every VM's serial output and VMM log to the serial
// bound.
func (e *Executor) TrimSerial() error {
	entries, err := os.ReadDir(e.o.RuntimeDir)
	if err != nil {
		return fmt.Errorf("cloudhypervisor: list the runtime directory: %w", err)
	}
	var errs []error
	for _, en := range entries {
		if !en.IsDir() || !vmUIDRE.MatchString(en.Name()) {
			continue
		}
		dir := filepath.Join(e.o.RuntimeDir, en.Name())
		errs = append(errs, trimSerial(dir, e.o.SerialMaxBytes), trimOutput(dir, LogFileName, e.o.SerialMaxBytes))
	}
	return errors.Join(errs...)
}

// RunMaintenance trims the serial outputs every SerialTrimEvery until ctx
// ends.
func (e *Executor) RunMaintenance(ctx context.Context) {
	t := time.NewTicker(e.o.SerialTrimEvery)
	defer t.Stop()
	for {
		_ = e.TrimSerial()
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
