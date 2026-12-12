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

package cloudhypervisor_test

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/projectbeskar/virtrigaud/internal/agent/executor"
	ch "github.com/projectbeskar/virtrigaud/internal/agent/executor/cloudhypervisor"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal/journaltest"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

var (
	kCreate   = providerv1.OperationKind_OPERATION_KIND_CREATE
	kDelete   = providerv1.OperationKind_OPERATION_KIND_DELETE
	kPowerOn  = providerv1.OperationKind_OPERATION_KIND_POWER_ON
	kPowerOff = providerv1.OperationKind_OPERATION_KIND_POWER_OFF
	kReboot   = providerv1.OperationKind_OPERATION_KIND_REBOOT
	kShutdown = providerv1.OperationKind_OPERATION_KIND_SHUTDOWN_GRACEFUL
)

// firmware is a regular file owned by root and writable by no one else on
// any Linux host; the fake VMM never reads it.
const firmware = "/etc/passwd"

func rid() []byte {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return b
}

// crashing wraps the executor: the first Run of the named step cancels the
// operation store's context before it returns, as a crash would, so the
// store leaves the step to recovery.
type crashing struct {
	*ch.Executor
	mu     sync.Mutex
	step   string
	before bool // crash before running the step (else after it)
	cancel context.CancelFunc
}

func (c *crashing) Run(ctx context.Context, op executor.Operation, step executor.Step) error {
	c.mu.Lock()
	hit := c.step == step.Name && c.cancel != nil
	cancel := c.cancel
	if hit {
		c.step = ""
	}
	before := c.before
	c.mu.Unlock()
	if hit && before {
		cancel()
		return errors.New("crash")
	}
	err := c.Executor.Run(ctx, op, step)
	if hit {
		cancel()
		return errors.New("crash")
	}
	return err
}

// hx is an agent-like harness: the operation store over a crash-capable
// in-memory file system, the executor on fake storage and a fake VMM.
type hx struct {
	t       *testing.T
	mem     *journaltest.MemFS
	dir     string
	enrol   []byte
	opts    ch.Options
	vmm     *fakeVMM
	stor    *fakeStorage
	exec    *ch.Executor
	wrap    *crashing
	s       *opstore.Store
	attempt map[string]uint64
}

func testOptions(t *testing.T) ch.Options {
	return ch.Options{StateDir: t.TempDir(), RuntimeDir: shortDir(t), Pool: "pool-a", UIDBase: 300000, UIDCount: 100,
		Firmware: firmware, SocketWait: 2 * time.Second, BootWait: 2 * time.Second, ShutdownWait: 300 * time.Millisecond,
		PowerOffWait: 300 * time.Millisecond, LockWait: time.Second, Poll: 10 * time.Millisecond,
		Client: ch.ClientOptions{RequestTimeout: 300 * time.Millisecond, BootTimeout: time.Second}}
}

func newHx(t *testing.T) *hx {
	t.Helper()
	x := &hx{t: t, mem: journaltest.NewMemFS(), dir: journaltest.FastTempDir(t), enrol: rid(), opts: testOptions(t),
		attempt: map[string]uint64{}}
	x.vmm = newFakeVMM(t)
	x.stor = newFakeStorage(t, x.vmm)
	t.Cleanup(x.vmm.stopAll)
	x.boot(true)
	t.Cleanup(func() { _ = x.s.Close() })
	return x
}

// newExec is a fresh executor (the agent's memory is lost) on the same
// directories, storage and VMMs.
func (x *hx) newExec() {
	e, err := ch.New(x.opts)
	require.NoError(x.t, err)
	require.NoError(x.t, e.AttachVMM(x.vmm))
	x.exec = e
	x.wrap = &crashing{Executor: e}
}

func (x *hx) boot(fresh bool) {
	t := x.t
	ctx := context.Background()
	x.newExec()
	o := opstore.Options{Journal: storage.JournalOptions(journal.Options{Dir: x.dir, FS: x.mem, OpenTimeout: 200 * time.Millisecond}),
		Executor: x.wrap}
	s, err := opstore.Open(ctx, o)
	require.NoError(t, err)
	x.s = s
	x.exec.Attach(x.stor, s.Journal())
	require.NoError(t, s.EstablishContinuity(ctx))
	refs, err := s.Recover(ctx)
	require.NoError(t, err)
	if fresh {
		require.NoError(t, s.Enrol(ctx, opstore.Enrolment{HostID: "host-1", ID: x.enrol, ProviderUID: "p", InstallID: rid(), StartEpoch: 2}))
	}
	for _, r := range refs {
		_, _ = s.Execute(ctx, r, nil)
	}
}

// restart is an agent crash and restart: the store's unsynced writes are
// lost, the executor's memory too; the VMMs keep running.
func (x *hx) restart() {
	_ = x.s.Close()
	x.stor.crash()
	x.mem.Crash()
	x.boot(false)
}

// crashAt makes the next Run of step crash, before or after its effect.
func (x *hx) crashAt(step string, before bool) context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	x.wrap.mu.Lock()
	x.wrap.step, x.wrap.before, x.wrap.cancel = step, before, cancel
	x.wrap.mu.Unlock()
	return ctx
}

func payload(t *testing.T, class string) []byte {
	d := sha256.Sum256([]byte("image"))
	img := `{"URL":"https://images.example.com/base.raw","Format":"raw","Checksum":"` + strings.ToLower(hexs(d[:])) + `","ChecksumType":"sha256"}`
	b, err := proto.Marshal(&providerv1.CreateRequest{Name: "vm", ImageJson: img, ClassJson: class, UserData: []byte("#cloud-config\n")})
	require.NoError(t, err)
	return b
}

func hexs(b []byte) string {
	const digits = "0123456789abcdef"
	out := make([]byte, 0, len(b)*2)
	for _, c := range b {
		out = append(out, digits[c>>4], digits[c&15])
	}
	return string(out)
}

func (x *hx) admit(vm string, b []byte, kind providerv1.OperationKind, pl []byte) opstore.OpRef {
	x.t.Helper()
	d := sha256.Sum256(rid())
	key := vm + kind.String()
	x.attempt[key]++
	r := opstore.Request{ProviderUID: "p", EnrolmentID: x.enrol, OpID: rid(), VMUID: vm, BindingID: b, Kind: kind, Attempt: x.attempt[key],
		IntentDigest: d[:], MintEpoch: opstore.Epoch{Counter: 2, Holder: rid()}, Actor: "test", RequestBytes: pl}
	dec, err := x.s.Admit(context.Background(), r)
	require.NoError(x.t, err)
	require.Equal(x.t, opstore.OutcomeAccepted, dec.Outcome, "refusal %v", dec.Refusal)
	return opstore.OpRef{EnrolmentID: r.EnrolmentID, OpID: r.OpID}
}

func (x *hx) run(vm string, b []byte, kind providerv1.OperationKind, pl []byte) opstore.OpView {
	x.t.Helper()
	return x.runCtx(context.Background(), vm, b, kind, pl)
}

func (x *hx) runCtx(ctx context.Context, vm string, b []byte, kind providerv1.OperationKind, pl []byte) opstore.OpView {
	x.t.Helper()
	ref := x.admit(vm, b, kind, pl)
	v, _ := x.s.Execute(ctx, ref, pl)
	return v
}

func (x *hx) view(ref opstore.OpRef) opstore.OpView {
	v, ok, err := x.s.Lookup(context.Background(), ref)
	require.NoError(x.t, err)
	require.True(x.t, ok)
	return v
}

func (x *hx) describe(vm string) executor.VMState {
	x.t.Helper()
	st, err := x.exec.Describe(context.Background(), vm)
	require.NoError(x.t, err)
	return st
}

const smallClass = `{"CPU":2,"MemoryMiB":512}`

// Every plan keeps the storage ordering rule; a Create needs its request
// bytes, every other kind runs from the VM record.
func TestPlans(t *testing.T) {
	e, err := ch.New(testOptions(t))
	require.NoError(t, err)
	for k := range providerv1.OperationKind_name {
		plan, err := e.Plan(providerv1.OperationKind(k))
		if err != nil {
			assert.ErrorIs(t, err, executor.ErrUnsupportedKind)
			continue
		}
		assert.NoError(t, executor.CheckPlanOrder(plan), providerv1.OperationKind(k).String())
	}
	create, err := e.Plan(kCreate)
	require.NoError(t, err)
	assert.Equal(t, []executor.Step{{Name: ch.StepPrepareStorage}, {Name: ch.StepLaunch, Once: true}, {Name: ch.StepBoot}, {Name: ch.StepWaitRunning}}, create)
	del, err := e.Plan(kDelete)
	require.NoError(t, err)
	assert.Equal(t, []executor.Step{{Name: ch.StepStop}, {Name: ch.StepKill, Irreversible: true}, {Name: ch.StepStorageDelete, Irreversible: true}, {Name: ch.StepForget}}, del)
	assert.False(t, e.RunsWithoutRequest(kCreate))
	for _, k := range []providerv1.OperationKind{kDelete, kPowerOn, kPowerOff, kReboot, kShutdown} {
		assert.True(t, e.RunsWithoutRequest(k), k.String())
	}
	_, err = e.Plan(providerv1.OperationKind_OPERATION_KIND_RECONFIGURE)
	assert.ErrorIs(t, err, executor.ErrUnsupportedKind)
}

// A Create through the operation store prepares the binding, spawns one VMM
// with the VM's uid and files, creates the VM over the API with the
// agent's configuration, boots it, confirms the VMM's locks and releases
// the binding. Describe reports it running. A Delete stops it, kills the
// leaf, removes the binding and forgets the VM: nothing is left.
func TestCreateAndDelete(t *testing.T) {
	x := newHx(t)
	vm, b := "vm-a", rid()
	v := x.run(vm, b, kCreate, payload(t, smallClass))
	require.Equal(t, opstore.StateCompleted, v.State, "reason %s", v.Reason)
	spawns, _, _, populated := x.vmm.counts()
	assert.Equal(t, 1, spawns)
	assert.Zero(t, populated)
	assert.Equal(t, executor.VMState{Exists: true, Running: true}, x.describe(vm))
	boots, open, released, aborted := x.stor.handles()
	assert.Equal(t, 1, boots)
	assert.Zero(t, open, "the boot handle is released")
	assert.Equal(t, 1, released)
	assert.Zero(t, aborted)

	// The spawn request: the claimed uid (inside the range), the derived
	// socket directory, the firmware and the verified files.
	sp := x.vmm.lastSpawn
	assert.Equal(t, vm, sp.VMUID)
	assert.GreaterOrEqual(t, sp.UnixUID, x.opts.UIDBase)
	assert.Less(t, sp.UnixUID, x.opts.UIDBase+x.opts.UIDCount)
	sock := filepath.Join(x.opts.RuntimeDir, vm, "api", ch.APISocketName)
	assert.Equal(t, sock, x.vmm.lastSocket, "the VMM serves the agent's listener")
	si, err := os.Lstat(sock)
	require.NoError(t, err)
	assert.Equal(t, os.ModeSocket|0o600, si.Mode()&(os.ModeType|os.ModePerm), "the agent's socket, mode 0600")
	di, err := os.Lstat(filepath.Dir(sock))
	require.NoError(t, err)
	assert.Equal(t, os.ModeDir|0o700, di.Mode()&(os.ModeType|os.ModePerm))
	assert.Equal(t, firmware, sp.Firmware)
	assert.Equal(t, uint32(2), sp.VCPUs)
	assert.Equal(t, uint64(512), sp.MemoryMiB)
	assert.Equal(t, filepath.Join(x.stor.vmDir(vm), "disk.raw"), sp.RootDisk)
	assert.Equal(t, filepath.Join(x.stor.vmDir(vm), "seed.iso"), sp.Seed)

	// The VM configuration the VMM received.
	p := x.vmm.proc(vm)
	require.NotNil(t, p)
	var raw map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(p.cfg, &raw))
	assert.NotContains(t, raw, "net", "no network device")
	var cfg ch.VMConfig
	require.NoError(t, json.Unmarshal(p.cfg, &cfg))
	assert.Equal(t, ch.CPUsConfig{BootVCPUs: 2, MaxVCPUs: 2}, cfg.CPUs)
	assert.Equal(t, uint64(512<<20), cfg.Memory.Size)
	assert.Equal(t, firmware, cfg.Payload.Firmware)
	assert.Equal(t, ch.ConsoleConfig{Mode: ch.ModeTty}, cfg.Serial)
	assert.Equal(t, ch.ConsoleConfig{Mode: ch.ModeOff}, cfg.Console)
	require.Len(t, cfg.Disks, 2)
	assert.Equal(t, ch.DiskConfig{Path: sp.RootDisk, ImageType: ch.ImageTypeRaw, ID: "root"}, cfg.Disks[0])
	assert.Equal(t, ch.DiskConfig{Path: sp.Seed, ReadOnly: true, ImageType: ch.ImageTypeRaw, ID: "seed"}, cfg.Disks[1])

	// The serial output reached the agent's file, mode 0600, through the
	// pipe the agent drains.
	require.Eventually(t, func() bool {
		tail, err := x.exec.SerialTail(vm, 1<<10)
		return err == nil && strings.Contains(string(tail), "booting "+vm)
	}, 5*time.Second, 5*time.Millisecond)
	fi, err := os.Stat(filepath.Join(x.opts.RuntimeDir, vm, ch.SerialFileName))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), fi.Mode().Perm())
	// The VMM's log is the agent's file too, mode 0600.
	require.NotNil(t, sp.Log)
	fi, err = os.Stat(filepath.Join(x.opts.RuntimeDir, vm, ch.LogFileName))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), fi.Mode().Perm())

	v = x.run(vm, b, kDelete, nil)
	require.Equal(t, opstore.StateCompleted, v.State, "reason %s", v.Reason)
	assert.Nil(t, x.vmm.proc(vm), "no VMM is left")
	assert.False(t, x.stor.has(vm), "no binding is left")
	assert.NoDirExists(t, filepath.Join(x.opts.RuntimeDir, vm))
	assert.NoFileExists(t, filepath.Join(x.opts.StateDir, "vms", vm+".json"))
	entries, err := os.ReadDir(filepath.Join(x.opts.StateDir, "uids"))
	require.NoError(t, err)
	assert.Empty(t, entries, "the uid claim is released")
	assert.Equal(t, executor.VMState{}, x.describe(vm))
}

// Two VMs get two distinct uids; a VM keeps its uid across steps.
func TestDistinctUIDs(t *testing.T) {
	x := newHx(t)
	uids := map[uint32]string{}
	for _, vm := range []string{"vm-a", "vm-b", "vm-c"} {
		v := x.run(vm, rid(), kCreate, payload(t, smallClass))
		require.Equal(t, opstore.StateCompleted, v.State, "reason %s", v.Reason)
		uid := x.vmm.lastSpawn.UnixUID
		assert.NotContains(t, uids, uid, "uid %d reused", uid)
		uids[uid] = vm
	}
}

// A size outside the bounds fails the Create without any effect.
func TestCreateSizeBounds(t *testing.T) {
	x := newHx(t)
	for _, class := range []string{`{"CPU":99,"MemoryMiB":512}`, `{"CPU":1,"MemoryMiB":64}`, `{"CPU":-1}`, `not json`} {
		v := x.run("vm-"+hexs(rid()[:4]), rid(), kCreate, payload(t, class))
		assert.Equal(t, opstore.StateFailedClean, v.State, class)
	}
	spawns, attempts, _, _ := x.vmm.counts()
	assert.Zero(t, spawns+attempts)
}

// A crash after the launch, before the boot, with the agent still running
// (the step retried in process): the boot step boots the VMM that was
// spawned, under the kept boot handle, and spawns nothing.
func TestBootAfterLaunchInProcess(t *testing.T) {
	x := newHx(t)
	vm, b := "vm-a", rid()
	ctx := x.crashAt(ch.StepBoot, true)
	v := x.runCtx(ctx, vm, b, kCreate, payload(t, smallClass))
	assert.False(t, opstore.Terminal(v.State), "the crash left the operation to recovery: %s", v.State)
	p := x.vmm.proc(vm)
	require.NotNil(t, p)
	assert.Equal(t, ch.StateCreated, p.state)
	assert.Equal(t, executor.VMState{Exists: true}, x.describe(vm), "created, not running")

	// The same agent retries the boot step.
	op := executor.Operation{OpID: rid(), VMUID: vm, BindingID: b, Kind: kCreate}
	require.NoError(t, x.exec.Run(context.Background(), op, executor.Step{Name: ch.StepBoot}))
	spawns, _, kills, _ := x.vmm.counts()
	assert.Equal(t, 1, spawns, "no respawn")
	assert.Zero(t, kills)
	assert.Same(t, p, x.vmm.proc(vm))
	assert.Equal(t, executor.VMState{Exists: true, Running: true}, x.describe(vm))
	_, open, released, _ := x.stor.handles()
	assert.Zero(t, open)
	assert.Equal(t, 1, released)
}

// A crash after the launch, before the boot, with an agent restart: the
// boot handle is gone with the agent, and the VMM never opened a disk. The
// recovered boot step kills it, sees its leaf empty, verifies the binding
// again and launches and boots a new VMM: one VMM at a time, never two.
func TestBootAfterLaunchRestart(t *testing.T) {
	x := newHx(t)
	vm, b := "vm-a", rid()
	ctx := x.crashAt(ch.StepBoot, true)
	ref := x.admit(vm, b, kCreate, payload(t, smallClass))
	_, _ = x.s.Execute(ctx, ref, payload(t, smallClass))
	first := x.vmm.proc(vm)
	require.NotNil(t, first)
	assert.Equal(t, ch.StateCreated, first.state)

	x.restart()
	v := x.view(ref)
	require.Equal(t, opstore.StateCompleted, v.State, "reason %s", v.Reason)
	spawns, _, kills, populated := x.vmm.counts()
	assert.Equal(t, 2, spawns, "the never-booted VMM is replaced")
	assert.Equal(t, 1, kills)
	assert.Zero(t, populated, "never two VMMs of the VM")
	assert.True(t, first.exited)
	assert.Equal(t, executor.VMState{Exists: true, Running: true}, x.describe(vm))
	boots, open, released, _ := x.stor.handles()
	assert.Equal(t, 2, boots, "the binding is verified again")
	assert.Zero(t, open)
	assert.Equal(t, 1, released)
}

// A crash after the boot, before wait-running: after the restart Describe
// reports the VM running, and the recovered operation completes without a
// respawn.
func TestCrashAfterBoot(t *testing.T) {
	x := newHx(t)
	vm, b := "vm-a", rid()
	ctx := x.crashAt(ch.StepWaitRunning, true)
	ref := x.admit(vm, b, kCreate, payload(t, smallClass))
	_, _ = x.s.Execute(ctx, ref, payload(t, smallClass))
	x.restart()
	assert.Equal(t, executor.VMState{Exists: true, Running: true}, x.describe(vm))
	v := x.view(ref)
	require.Equal(t, opstore.StateCompleted, v.State, "reason %s", v.Reason)
	spawns, _, kills, _ := x.vmm.counts()
	assert.Equal(t, 1, spawns)
	assert.Zero(t, kills)
}

// A crash after the launch step's effect, before its result was recorded:
// the witness exists, so the step is resolved by inspection (the VM record
// names the spawn), never run again; the boot step then replaces the
// never-booted VMM.
func TestCrashAfterLaunchEffect(t *testing.T) {
	x := newHx(t)
	vm, b := "vm-a", rid()
	ctx := x.crashAt(ch.StepLaunch, false)
	ref := x.admit(vm, b, kCreate, payload(t, smallClass))
	_, _ = x.s.Execute(ctx, ref, payload(t, smallClass))
	x.restart()
	v := x.view(ref)
	require.Equal(t, opstore.StateCompleted, v.State, "reason %s", v.Reason)
	spawns, _, _, populated := x.vmm.counts()
	assert.Equal(t, 2, spawns)
	assert.Zero(t, populated)
	assert.Equal(t, executor.VMState{Exists: true, Running: true}, x.describe(vm))
}

// A VMM that does not lock the verified files fails the boot: it is killed
// and the boot handle dropped, never released.
func TestBootWithoutLocksFails(t *testing.T) {
	x := newHx(t)
	x.vmm.knobs(func(f *fakeVMM) { f.noLock = true })
	vm := "vm-a"
	v := x.run(vm, rid(), kCreate, payload(t, smallClass))
	assert.Equal(t, opstore.StateFailedDirty, v.State)
	assert.Nil(t, x.vmm.proc(vm))
	_, open, released, aborted := x.stor.handles()
	assert.Zero(t, open)
	assert.Zero(t, released)
	assert.Equal(t, 1, aborted)
}

// A vm.create the VMM refuses fails the launch as not performed: the VMM is
// killed and seen gone, the boot handle dropped.
func TestCreateRefusedIsDiscarded(t *testing.T) {
	x := newHx(t)
	x.vmm.knobs(func(f *fakeVMM) { f.failCreate = true })
	v := x.run("vm-a", rid(), kCreate, payload(t, smallClass))
	assert.Equal(t, opstore.StateFailedDirty, v.State)
	assert.Equal(t, opstore.ReasonNotPerformed, v.Reason)
	assert.Nil(t, x.vmm.proc("vm-a"))
	_, open, _, aborted := x.stor.handles()
	assert.Zero(t, open)
	assert.Equal(t, 1, aborted)
}

// nothingLeft checks that no host resource of vm is left: no VMM, no leaf,
// no binding, no runtime directory, no VM record and no uid claim.
func (x *hx) nothingLeft(vm string) {
	t := x.t
	t.Helper()
	assert.Nil(t, x.vmm.proc(vm), "no VMM is left")
	assert.False(t, x.vmm.hasLeaf(vm), "no VM leaf is left")
	assert.False(t, x.stor.has(vm), "no binding is left")
	assert.NoDirExists(t, filepath.Join(x.opts.RuntimeDir, vm))
	assert.NoFileExists(t, filepath.Join(x.opts.StateDir, "vms", vm+".json"))
	entries, err := os.ReadDir(filepath.Join(x.opts.StateDir, "uids"))
	require.NoError(t, err)
	assert.Empty(t, entries, "no uid claim is left")
	assert.Equal(t, executor.VMState{}, x.describe(vm))
}

// A Create whose launch was not performed (the VMM's helper died during the
// spawn, or the VMM refused vm.create: the leaf is killed and seen empty)
// fails dirty but does not hold the VM: the prepared binding, the uid
// claim, the leaf and the runtime directory are there, and the VM's Delete
// is admitted and removes every one of them.
func TestLaunchNotPerformedThenDelete(t *testing.T) {
	for _, tc := range []struct {
		name string
		knob func(f *fakeVMM)
	}{
		{"helper died during the spawn", func(f *fakeVMM) { f.failSpawn = true }},
		{"vm.create refused", func(f *fakeVMM) { f.failCreate = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x := newHx(t)
			x.vmm.knobs(tc.knob)
			vm, b := "vm-a", rid()
			v := x.run(vm, b, kCreate, payload(t, smallClass))
			require.Equal(t, opstore.StateFailedDirty, v.State)
			require.Equal(t, opstore.ReasonNotPerformed, v.Reason)
			assert.Nil(t, x.vmm.proc(vm))
			assert.True(t, x.vmm.hasLeaf(vm), "the empty leaf is there")
			assert.True(t, x.stor.has(vm), "the binding is there")
			_, open, _, aborted := x.stor.handles()
			assert.Zero(t, open)
			assert.Equal(t, 1, aborted)

			x.vmm.knobs(func(f *fakeVMM) { f.failSpawn, f.failCreate = false, false })
			v = x.run(vm, b, kDelete, nil)
			require.Equal(t, opstore.StateCompleted, v.State, "reason %s", v.Reason)
			x.nothingLeft(vm)
		})
	}
}

// A prepare-storage step that is definitely not performed releases the uid
// claim it made: the clean failure forgets the placement, and after it the
// manager releases the VirtualMachine without a Delete, so nothing may be
// left on the host. A later attempt claims again and runs.
func TestPrepareNotPerformedReleasesItsClaim(t *testing.T) {
	x := newHx(t)
	x.stor.mu.Lock()
	x.stor.notPerformed = true
	x.stor.mu.Unlock()
	vm, b := "vm-a", rid()
	v := x.run(vm, b, kCreate, payload(t, smallClass))
	require.Equal(t, opstore.StateFailedClean, v.State)
	require.Equal(t, opstore.ReasonNotPerformed, v.Reason)
	x.nothingLeft(vm)

	x.stor.mu.Lock()
	x.stor.notPerformed = false
	x.stor.mu.Unlock()
	v = x.run(vm, b, kCreate, payload(t, smallClass))
	require.Equal(t, opstore.StateCompleted, v.State, "reason %s", v.Reason)
	v = x.run(vm, b, kDelete, nil)
	require.Equal(t, opstore.StateCompleted, v.State, "reason %s", v.Reason)
	x.nothingLeft(vm)
}

// A uid claim that was already there when prepare-storage ran is never
// released by its failure: it may be a launched placement's.
func TestPrepareNotPerformedKeepsAnEarlierClaim(t *testing.T) {
	x := newHx(t)
	vm, b := "vm-a", rid()
	claim := filepath.Join(x.opts.StateDir, "uids", fmt.Sprint(x.opts.UIDBase+7))
	body, err := json.Marshal(map[string]string{"vm": vm, "binding": hex.EncodeToString(b)})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(claim, body, 0o600))
	x.stor.mu.Lock()
	x.stor.notPerformed = true
	x.stor.mu.Unlock()
	v := x.run(vm, b, kCreate, payload(t, smallClass))
	require.Equal(t, opstore.StateFailedClean, v.State)
	assert.FileExists(t, claim, "the earlier claim is kept")
}

// A guest that ignores the power button: the Delete's stop step waits its
// bound and the kill stops the VMM; the Delete completes. A graceful
// shutdown of such a guest fails and never forces it.
func TestShutdownTimeoutThenKill(t *testing.T) {
	x := newHx(t)
	vm, b := "vm-a", rid()
	require.Equal(t, opstore.StateCompleted, x.run(vm, b, kCreate, payload(t, smallClass)).State)
	x.vmm.knobs(func(f *fakeVMM) { f.ignoreButton = true })

	v := x.run(vm, b, kShutdown, nil)
	assert.NotEqual(t, opstore.StateCompleted, v.State, "the guest did not stop")
	assert.NotNil(t, x.vmm.proc(vm), "a graceful shutdown never forces")
	_, _, kills, _ := x.vmm.counts()
	assert.Zero(t, kills)
}

func TestDeleteForcesAfterTimeout(t *testing.T) {
	x := newHx(t)
	vm, b := "vm-a", rid()
	require.Equal(t, opstore.StateCompleted, x.run(vm, b, kCreate, payload(t, smallClass)).State)
	x.vmm.knobs(func(f *fakeVMM) { f.ignoreButton = true })
	start := time.Now()
	v := x.run(vm, b, kDelete, nil)
	require.Equal(t, opstore.StateCompleted, v.State, "reason %s", v.Reason)
	assert.GreaterOrEqual(t, time.Since(start), x.opts.ShutdownWait, "the stop step waited its bound")
	_, _, kills, _ := x.vmm.counts()
	assert.Equal(t, 1, kills)
	assert.Nil(t, x.vmm.proc(vm))
	assert.False(t, x.stor.has(vm))
	assert.Equal(t, executor.VMState{}, x.describe(vm))
}

// A cooperative guest stops at the power button: the graceful shutdown
// completes, Describe reports it off, power on boots it again (a new VMM,
// the binding verified again) and power off stops it at once.
func TestPowerCycle(t *testing.T) {
	x := newHx(t)
	vm, b := "vm-a", rid()
	require.Equal(t, opstore.StateCompleted, x.run(vm, b, kCreate, payload(t, smallClass)).State)

	require.Equal(t, opstore.StateCompleted, x.run(vm, b, kShutdown, nil).State)
	assert.Equal(t, executor.VMState{Exists: true}, x.describe(vm))

	v := x.run(vm, b, kPowerOn, nil)
	require.Equal(t, opstore.StateCompleted, v.State, "reason %s", v.Reason)
	assert.Equal(t, executor.VMState{Exists: true, Running: true}, x.describe(vm))
	assert.Equal(t, uint32(2), x.vmm.lastSpawn.VCPUs, "the size comes from the VM record")

	require.Equal(t, opstore.StateCompleted, x.run(vm, b, kReboot, nil).State)
	assert.Equal(t, 1, x.vmm.proc(vm).reboots)

	require.Equal(t, opstore.StateCompleted, x.run(vm, b, kPowerOff, nil).State)
	assert.Equal(t, executor.VMState{Exists: true}, x.describe(vm))

	// Reboot of a stopped VM boots it.
	require.Equal(t, opstore.StateCompleted, x.run(vm, b, kReboot, nil).State)
	assert.Equal(t, executor.VMState{Exists: true, Running: true}, x.describe(vm))
	spawns, _, _, populated := x.vmm.counts()
	assert.Equal(t, 3, spawns)
	assert.Zero(t, populated)
	_, open, _, _ := x.stor.handles()
	assert.Zero(t, open)
}

// Power on of a VM that is not on the host fails without effect.
func TestPowerOnUnknownVM(t *testing.T) {
	x := newHx(t)
	op := executor.Operation{OpID: rid(), VMUID: "vm-x", BindingID: rid(), Kind: kPowerOn}
	assert.ErrorIs(t, x.exec.Run(context.Background(), op, executor.Step{Name: ch.StepBoot}), executor.ErrNotPerformed)
	spawns, attempts, _, _ := x.vmm.counts()
	assert.Zero(t, spawns+attempts)
}

// vm.info errors, hangs and oversized answers are unknown: Describe
// reports the error (bounded by the request timeout), Inspect answers
// unknown, nothing is decided from them.
func TestInfoFaults(t *testing.T) {
	x := newHx(t)
	vm, b := "vm-a", rid()
	require.Equal(t, opstore.StateCompleted, x.run(vm, b, kCreate, payload(t, smallClass)).State)
	op := executor.Operation{OpID: rid(), VMUID: vm, BindingID: b, Kind: kPowerOn}
	for name, knob := range map[string]func(f *fakeVMM){
		"status": func(f *fakeVMM) { f.infoStatus = 500 },
		"hang":   func(f *fakeVMM) { f.infoHang = true },
		"huge":   func(f *fakeVMM) { f.infoHuge = true },
		"find":   func(f *fakeVMM) { f.findErr = errors.New("scan unknown") },
	} {
		t.Run(name, func(t *testing.T) {
			x.vmm.knobs(knob)
			defer x.vmm.knobs(func(f *fakeVMM) { f.infoStatus, f.infoHang, f.infoHuge, f.findErr = 0, false, false, nil })
			start := time.Now()
			_, err := x.exec.Describe(context.Background(), vm)
			assert.Error(t, err)
			assert.Less(t, time.Since(start), 2*time.Second, "bounded")
			if name == "huge" {
				assert.ErrorIs(t, err, ch.ErrResponseTooLarge)
			}
			ev, err := x.exec.Inspect(context.Background(), op, executor.Step{Name: ch.StepBoot})
			assert.Error(t, err)
			assert.Equal(t, executor.EvidenceUnknown, ev)
			// A boot step that cannot read the VMM does nothing.
			assert.Error(t, x.exec.Run(context.Background(), op, executor.Step{Name: ch.StepBoot}))
			spawns, _, kills, _ := x.vmm.counts()
			assert.Equal(t, 1, spawns)
			assert.Zero(t, kills)
		})
	}
}

// Without a VMM implementation the executor refuses: the attachment, every
// step (a launch reports that it did nothing), Describe and StopAll.
func TestFailsClosedWithoutVMM(t *testing.T) {
	e, err := ch.New(testOptions(t))
	require.NoError(t, err)
	assert.ErrorIs(t, e.AttachVMM(nil), ch.ErrNoVMM)
	vmm := newFakeVMM(t)
	e.Attach(newFakeStorage(t, vmm), nil)
	op := executor.Operation{OpID: rid(), VMUID: "vm-a", BindingID: rid(), Kind: kCreate, Payload: payload(t, smallClass)}
	err = e.Run(context.Background(), op, executor.Step{Name: ch.StepLaunch, Once: true})
	assert.ErrorIs(t, err, ch.ErrNoVMM)
	assert.ErrorIs(t, err, executor.ErrNotPerformed)
	for _, st := range []string{ch.StepBoot, ch.StepKill, ch.StepPowerOff, ch.StepWaitRunning} {
		assert.ErrorIs(t, e.Run(context.Background(), op, executor.Step{Name: st}), ch.ErrNoVMM, st)
	}
	_, err = e.Describe(context.Background(), "vm-a")
	assert.ErrorIs(t, err, ch.ErrNoVMM)
	assert.ErrorIs(t, e.StopAll(context.Background()), ch.ErrNoVMM)
	ev, err := e.Inspect(context.Background(), op, executor.Step{Name: ch.StepLaunch})
	assert.ErrorIs(t, err, ch.ErrNoVMM)
	assert.Equal(t, executor.EvidenceUnknown, ev)
	_, err = e.Goal(context.Background(), op, executor.Step{Name: ch.StepKill})
	assert.ErrorIs(t, err, ch.ErrNoVMM)
	spawns, attempts, _, _ := vmm.counts()
	assert.Zero(t, spawns+attempts)
}

// A launch refuses, having done nothing (no verification, no spawn), while
// a VMM of the VM is found.
func TestLaunchRefusesLiveVMM(t *testing.T) {
	x := newHx(t)
	vm, b := "vm-a", rid()
	require.Equal(t, opstore.StateCompleted, x.run(vm, b, kCreate, payload(t, smallClass)).State)
	live := x.vmm.proc(vm)
	boots, _, _, _ := x.stor.handles()
	op := executor.Operation{OpID: rid(), VMUID: vm, BindingID: b, Kind: kCreate, Payload: payload(t, smallClass)}
	err := x.exec.Run(context.Background(), op, executor.Step{Name: ch.StepLaunch, Once: true})
	assert.ErrorIs(t, err, executor.ErrNotPerformed)
	after, _, _, _ := x.stor.handles()
	assert.Equal(t, boots, after, "the binding was not touched")
	assert.Same(t, live, x.vmm.proc(vm))
	assert.False(t, live.exited)
	_, attempts, kills, _ := x.vmm.counts()
	assert.Equal(t, 1, attempts)
	assert.Zero(t, kills)
}

// A never-booted VMM whose kill does not empty its leaf is never launched
// again: the boot step fails without verifying the binding or spawning.
func TestRelaunchNeedsConfirmedKill(t *testing.T) {
	x := newHx(t)
	vm, b := "vm-a", rid()
	ctx := x.crashAt(ch.StepBoot, true)
	ref := x.admit(vm, b, kCreate, payload(t, smallClass))
	_, _ = x.s.Execute(ctx, ref, payload(t, smallClass))
	x.vmm.knobs(func(f *fakeVMM) { f.killNoop = true })
	boots, _, _, _ := x.stor.handles()
	x.restart()
	v := x.view(ref)
	assert.NotEqual(t, opstore.StateCompleted, v.State)
	after, _, _, _ := x.stor.handles()
	assert.Equal(t, boots, after, "the binding is not verified while the VMM may live")
	_, attempts, _, populated := x.vmm.counts()
	assert.Equal(t, 1, attempts, "no second spawn")
	assert.Zero(t, populated)
}

// A launch whose cleanup cannot confirm the VMM gone keeps the boot handle
// (the binding stays locked) and reports the effect in doubt; a later kill
// that empties the leaf drops it.
func TestDiscardKeepsHandleUntilKillConfirmed(t *testing.T) {
	x := newHx(t)
	x.vmm.knobs(func(f *fakeVMM) { f.failCreate, f.killNoop = true, true })
	vm, b := "vm-a", rid()
	v := x.run(vm, b, kCreate, payload(t, smallClass))
	assert.NotEqual(t, opstore.ReasonNotPerformed, v.Reason, "in doubt, not a clean failure")
	_, open, _, aborted := x.stor.handles()
	assert.Equal(t, 1, open, "the binding stays locked")
	assert.Zero(t, aborted)
	// A launch whose effect is not confirmed gone keeps holding the VM.
	d, err := x.s.Admit(context.Background(), opstore.Request{ProviderUID: "p", EnrolmentID: x.enrol, OpID: rid(), VMUID: vm,
		BindingID: b, Kind: kDelete, Attempt: 1, IntentDigest: make([]byte, 32), MintEpoch: opstore.Epoch{Counter: 2, Holder: rid()},
		Actor: "test"})
	require.NoError(t, err)
	assert.True(t, d.IsRefusal(opstore.RefusalVMBusy), "decision %+v", d)

	x.vmm.knobs(func(f *fakeVMM) { f.killNoop = false })
	op := executor.Operation{OpID: rid(), VMUID: vm, BindingID: b, Kind: kDelete}
	require.NoError(t, x.exec.Run(context.Background(), op, executor.Step{Name: ch.StepKill, Irreversible: true}))
	_, open, _, aborted = x.stor.handles()
	assert.Zero(t, open)
	assert.Equal(t, 1, aborted)
}

// StopAll stops every VM: the power button, then a kill for a guest that
// ignores it.
func TestStopAll(t *testing.T) {
	x := newHx(t)
	require.Equal(t, opstore.StateCompleted, x.run("vm-a", rid(), kCreate, payload(t, smallClass)).State)
	require.Equal(t, opstore.StateCompleted, x.run("vm-b", rid(), kCreate, payload(t, smallClass)).State)
	x.vmm.knobs(func(f *fakeVMM) { f.ignoreButton = true })
	require.NoError(t, x.exec.StopAll(context.Background()))
	assert.Nil(t, x.vmm.proc("vm-a"))
	assert.Nil(t, x.vmm.proc("vm-b"))
}

// The trace scan finds a Create's launch and placement, and nothing for an
// unrelated operation.
func TestTraces(t *testing.T) {
	x := newHx(t)
	vm, b := "vm-a", rid()
	ref := x.admit(vm, b, kCreate, payload(t, smallClass))
	_, _ = x.s.Execute(context.Background(), ref, payload(t, smallClass))
	tr, err := x.exec.Traces(context.Background(), executor.Operation{OpID: ref.OpID, VMUID: vm, BindingID: b, Kind: kCreate})
	require.NoError(t, err)
	assert.True(t, tr.Op)
	assert.True(t, tr.Placement)
	tr, err = x.exec.Traces(context.Background(), executor.Operation{OpID: rid(), VMUID: "vm-z", BindingID: rid(), Kind: kCreate})
	require.NoError(t, err)
	assert.False(t, tr.Found())
}

// The API socket path is derived from a valid VM UID under the runtime
// directory, and the client refuses any other.
func TestSocketPaths(t *testing.T) {
	for _, p := range []string{"", "relative/api.sock", "/a/../b/api.sock", "/" + strings.Repeat("x", 120)} {
		_, err := ch.NewClient(p, ch.ClientOptions{})
		assert.ErrorIs(t, err, ch.ErrSocketPath, p)
	}
	_, err := ch.NewClient("/run/x/api.sock", ch.ClientOptions{Peer: &ch.Peer{}})
	assert.NoError(t, err)

	o := testOptions(t)
	o.RuntimeDir = "/" + strings.Repeat("r", 80)
	_, err = ch.New(o)
	assert.Error(t, err, "a runtime directory too long for a socket path")

	e, err := ch.New(testOptions(t))
	require.NoError(t, err)
	_, err = e.SerialTail("../etc", 10)
	assert.Error(t, err)
	_, err = e.SerialTail(strings.Repeat("a", 100), 10)
	assert.ErrorIs(t, err, ch.ErrSocketPath, "a VM UID whose socket path does not fit")
}

// forget for another placement removes nothing: the record, the uid claim
// and the runtime directory of the VM's own placement stay.
func TestForgetChecksPlacement(t *testing.T) {
	x := newHx(t)
	vm, b := "vm-a", rid()
	require.Equal(t, opstore.StateCompleted, x.run(vm, b, kCreate, payload(t, smallClass)).State)
	require.Equal(t, opstore.StateCompleted, x.run(vm, b, kPowerOff, nil).State)
	other := executor.Operation{OpID: rid(), VMUID: vm, BindingID: rid(), Kind: kDelete}
	err := x.exec.Run(context.Background(), other, executor.Step{Name: ch.StepForget})
	assert.ErrorIs(t, err, executor.ErrNotPerformed)
	assert.Zero(t, x.vmm.removeCount(), "the leaf of the VM's own placement stays")
	assert.FileExists(t, filepath.Join(x.opts.StateDir, "vms", vm+".json"))
	entries, err := os.ReadDir(filepath.Join(x.opts.StateDir, "uids"))
	require.NoError(t, err)
	assert.Len(t, entries, 1, "the claim is kept")
	assert.DirExists(t, filepath.Join(x.opts.RuntimeDir, vm))

	own := executor.Operation{OpID: rid(), VMUID: vm, BindingID: b, Kind: kDelete}
	// A leaf that cannot be removed keeps the record and the uid claim.
	x.vmm.mu.Lock()
	x.vmm.removeErr = errors.New("fake: helper down")
	x.vmm.mu.Unlock()
	require.Error(t, x.exec.Run(context.Background(), own, executor.Step{Name: ch.StepForget}))
	entries, err = os.ReadDir(filepath.Join(x.opts.StateDir, "uids"))
	require.NoError(t, err)
	assert.Len(t, entries, 1, "the claim outlives a leaf that was not removed")
	x.vmm.mu.Lock()
	x.vmm.removeErr = nil
	x.vmm.mu.Unlock()
	require.NoError(t, x.exec.Run(context.Background(), own, executor.Step{Name: ch.StepForget}))
	entries, err = os.ReadDir(filepath.Join(x.opts.StateDir, "uids"))
	require.NoError(t, err)
	assert.Empty(t, entries)
	assert.Equal(t, 1, x.vmm.removeCount(), "the leaf is removed before the uid claim is released")
}

// The firmware must be a regular file owned by root and writable by no one
// else: a file the agent's user owns, a directory and a missing file are
// refused.
func TestFirmwareChecked(t *testing.T) {
	mine := filepath.Join(t.TempDir(), "fw.bin")
	require.NoError(t, os.WriteFile(mine, []byte("fw"), 0o600))
	for name, fw := range map[string]string{"not root's": mine, "a directory": "/etc", "missing": "/nonexistent/fw.bin"} {
		o := testOptions(t)
		o.Firmware = fw
		_, err := ch.New(o)
		assert.ErrorContains(t, err, "firmware", name)
	}
	_, err := ch.New(testOptions(t))
	assert.NoError(t, err)
}

// The runtime directory must be private and sit below directories only root
// or the agent can write; so must the firmware, as written and resolved.
// The agent's uid must not be a VM uid.
func TestPathsAndUIDsChecked(t *testing.T) {
	tmp, err := os.MkdirTemp("", "chq") // below the shared, world-writable temporary directory
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(tmp) })

	o := testOptions(t)
	o.RuntimeDir = filepath.Join(tmp, "rt")
	_, err = ch.New(o)
	assert.ErrorContains(t, err, "runtime directory", "below a world-writable directory")

	o = testOptions(t)
	require.NoError(t, os.Chmod(o.RuntimeDir, 0o755))
	_, err = ch.New(o)
	assert.ErrorContains(t, err, "private directory", "a runtime directory others can read")

	o = testOptions(t)
	link := filepath.Join(o.RuntimeDir, "fw-link")
	require.NoError(t, os.Symlink(firmware, link))
	o.Firmware = link
	_, err = ch.New(o)
	assert.NoError(t, err, "a link to a root-owned firmware in a private directory")
	tlink := filepath.Join(tmp, "fw-link")
	require.NoError(t, os.Symlink(firmware, tlink))
	o = testOptions(t)
	o.Firmware = tlink
	_, err = ch.New(o)
	assert.ErrorContains(t, err, "firmware", "a link others could replace")

	o = testOptions(t)
	o.UIDBase, o.UIDCount = uint32(os.Geteuid()), 1 // #nosec G115 -- an euid fits
	if o.UIDBase == 0 {
		t.Skip("running as root")
	}
	_, err = ch.New(o)
	assert.ErrorContains(t, err, "VM uid range")
}

// A boot whose lock confirmation fails and whose VMM cannot then be
// confirmed gone is never marked done: the inspection of the boot step is
// unknown while the boot handle is kept, although the VMM runs.
func TestUnconfirmedBootNeverDone(t *testing.T) {
	x := newHx(t)
	x.vmm.knobs(func(f *fakeVMM) { f.noLock, f.killNoop = true, true })
	vm := "vm-a"
	v := x.run(vm, rid(), kCreate, payload(t, smallClass))
	assert.Equal(t, opstore.StateOutcomeUnknown, v.State, "reason %s", v.Reason)
	require.NotNil(t, x.vmm.proc(vm), "the VMM still runs")
	_, open, released, _ := x.stor.handles()
	assert.Equal(t, 1, open, "the binding stays locked")
	assert.Zero(t, released)
}

// The same holds for a reboot that boots a stopped VM.
func TestUnconfirmedRebootNeverDone(t *testing.T) {
	x := newHx(t)
	vm, b := "vm-a", rid()
	require.Equal(t, opstore.StateCompleted, x.run(vm, b, kCreate, payload(t, smallClass)).State)
	require.Equal(t, opstore.StateCompleted, x.run(vm, b, kPowerOff, nil).State)
	x.vmm.knobs(func(f *fakeVMM) { f.noLock, f.killNoop = true, true })
	v := x.run(vm, b, kReboot, nil)
	assert.Equal(t, opstore.StateOutcomeUnknown, v.State, "reason %s", v.Reason)
	op := executor.Operation{OpID: rid(), VMUID: vm, BindingID: b, Kind: kReboot}
	for _, st := range []string{ch.StepReboot, ch.StepWaitRunning, ch.StepBoot} {
		ev, err := x.exec.Inspect(context.Background(), op, executor.Step{Name: st})
		assert.Error(t, err, st)
		assert.Equal(t, executor.EvidenceUnknown, ev, st)
	}
}

// A reboot of a running VM whose boot is unconfirmed (its handle kept)
// confirms first and fails with it: it never reboots that VMM and reports
// success, and the binding stays locked.
func TestRebootOfUnconfirmedRunningVM(t *testing.T) {
	x := newHx(t)
	x.vmm.knobs(func(f *fakeVMM) { f.noLock, f.killNoop = true, true })
	vm, b := "vm-a", rid()
	require.Equal(t, opstore.StateOutcomeUnknown, x.run(vm, b, kCreate, payload(t, smallClass)).State)
	p := x.vmm.proc(vm)
	require.NotNil(t, p)
	op := executor.Operation{OpID: rid(), VMUID: vm, BindingID: b, Kind: kReboot}
	assert.Error(t, x.exec.Run(context.Background(), op, executor.Step{Name: ch.StepReboot}))
	assert.Zero(t, p.reboots, "the unconfirmed VMM was not rebooted")
	_, open, released, _ := x.stor.handles()
	assert.Equal(t, 1, open, "the binding stays locked")
	assert.Zero(t, released)
}

// The kill of a failed VMM runs even when the step's context has ended.
func TestKillRunsAfterDeadline(t *testing.T) {
	x := newHx(t)
	vm, b := "vm-a", rid()
	require.Equal(t, opstore.StateCompleted, x.run(vm, b, kCreate, payload(t, smallClass)).State)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	op := executor.Operation{OpID: rid(), VMUID: vm, BindingID: b, Kind: kDelete}
	require.NoError(t, x.exec.Run(ctx, op, executor.Step{Name: ch.StepKill, Irreversible: true}))
	assert.Nil(t, x.vmm.proc(vm))
}

// TestFindExpectsClaimedUID: every Find names the uid the VM claims, and a
// process in the VM's leaf running as another uid is unknown: Describe
// fails and nothing is killed or spawned.
func TestFindExpectsClaimedUID(t *testing.T) {
	x := newHx(t)
	vm, b := "vm-a", rid()
	require.Equal(t, opstore.StateCompleted, x.run(vm, b, kCreate, payload(t, smallClass)).State)
	uid := x.vmm.lastSpawn.UnixUID
	var asked []uint32
	x.vmm.knobs(func(f *fakeVMM) { asked = append(asked, f.findUIDs...) })
	require.NotEmpty(t, asked)
	for _, u := range asked {
		assert.Equal(t, uid, u, "Find names the VM's claimed uid")
	}
	x.vmm.knobs(func(f *fakeVMM) { f.procs[vm].spawn.UnixUID = uid + 1 })
	_, err := x.exec.Describe(context.Background(), vm)
	assert.Error(t, err, "a VMM of another uid is unknown")
	spawns, _, kills, _ := x.vmm.counts()
	assert.Equal(t, 1, spawns)
	assert.Zero(t, kills)
}
