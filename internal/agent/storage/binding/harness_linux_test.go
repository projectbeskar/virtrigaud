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

package binding

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/projectbeskar/virtrigaud/internal/agent/executor"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/journal/journalpb"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal/journaltest"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/binding/bindingtest"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/cache"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/fsx"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

const (
	testPool = bindingtest.PoolName
	testUID  = 61234
)

func rid() []byte {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return b
}

// parkExec parks every step of every operation until the test releases the
// operation's VM, so that an operation stays Executing (runnable) while the
// test calls the storage API with its reference.
type parkExec struct {
	mu      sync.Mutex
	parked  map[string]chan struct{}
	started chan string
}

func (e *parkExec) Plan(providerv1.OperationKind) ([]executor.Step, error) {
	return []executor.Step{{Name: "park"}}, nil
}

func (e *parkExec) Run(ctx context.Context, op executor.Operation, _ executor.Step) error {
	e.mu.Lock()
	ch := e.parked[op.VMUID]
	e.mu.Unlock()
	if ch == nil {
		return nil
	}
	e.started <- op.VMUID
	select {
	case <-ch:
	case <-ctx.Done():
	}
	return nil
}

func (e *parkExec) Inspect(context.Context, executor.Operation, executor.Step) (executor.Evidence, error) {
	return executor.EvidencePresent, nil
}

func (e *parkExec) Goal(context.Context, executor.Operation, executor.Step) (bool, error) {
	return true, nil
}

// fakePools is the test pool layer.
type fakePools = bindingtest.Pools

var _ Pools = (*fakePools)(nil)

// fakeImages serves images from the pool's cache directory. Every acquire
// releases the requester's slot and lock, runs the wait hook, and takes them
// back, as a cache download would.
type fakeImages struct {
	p      *fakePools
	mu     sync.Mutex
	images map[[32]byte][]byte
	wait   func()
	err    error
	after  func()
	// hit serves without releasing the requester's lock (a cache hit).
	hit bool
}

func (f *fakeImages) add(img []byte) [32]byte {
	d := sha256.Sum256(img)
	f.mu.Lock()
	f.images[d] = img
	f.mu.Unlock()
	return d
}

func (f *fakeImages) Acquire(ctx context.Context, req cache.Request, w cache.Waiter) (*cache.Image, error) {
	f.mu.Lock()
	img, ok := f.images[req.Digest]
	wait, ferr, after, hit := f.wait, f.err, f.after, f.hit
	f.mu.Unlock()
	if ferr != nil {
		return nil, ferr
	}
	if !ok {
		return nil, &cache.Error{Reason: cache.ReasonDigestMismatch}
	}
	if w != nil && !hit {
		w.Release()
		if wait != nil {
			wait()
		}
		if err := w.Reacquire(ctx); err != nil {
			return nil, errors.Join(&cache.Error{Reason: cache.ReasonDeadline}, err)
		}
	}
	name := "cache/sha256/" + hex.EncodeToString(req.Digest[:]) + ".raw"
	path := filepath.Join(f.p.Dir(), name)
	if _, err := os.Stat(path); err != nil {
		if err := os.MkdirAll(path, 0o700); err != nil {
			return nil, err
		}
		if err := os.WriteFile(filepath.Join(path, "image.raw"), img, 0o400); err != nil {
			return nil, err
		}
	}
	root, err := f.p.Root(testPool, true)
	if err != nil {
		return nil, err
	}
	file, err := root.OpenFile(name+"/image.raw", unix.O_RDONLY)
	if err != nil {
		return nil, err
	}
	if after != nil {
		after()
	}
	return &cache.Image{File: file, Size: uint64(len(img)), Digest: req.Digest, Format: req.Format}, nil
}

func (f *fakeImages) Available(pool string) (uint64, error) {
	free, _, err := f.p.Space(pool)
	return free, err
}

// fakeFence is a controllable no-VMM evidence source.
type fakeFence struct {
	mu        sync.Mutex
	absent    bool
	err       error
	kills     int
	helpers   int
	helperOps [][]byte
	rec       func(string)
	// flipAt, when positive, makes every Absent call from the flipAt-th on
	// report a VMM present (one that started after the first looks).
	flipAt, calls int
}

func (f *fakeFence) Absent(context.Context, string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.flipAt > 0 && f.calls >= f.flipAt {
		return false, nil
	}
	return f.absent, f.err
}

func (f *fakeFence) KillAndWait(context.Context, string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.kills++
	return f.err
}

func (f *fakeFence) KillHelpers(_ context.Context, op []byte) error {
	f.mu.Lock()
	f.helpers++
	f.helperOps = append(f.helperOps, append([]byte(nil), op...))
	f.mu.Unlock()
	if f.rec != nil {
		f.rec("fence:kill-helpers")
	}
	return nil
}

func (f *fakeFence) set(absent bool, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.absent, f.err = absent, err
}

// bx is the bindings test harness: an enrolled store with the storage
// buckets, a fake pool, fake images and fence, a lock directory and a
// Manager.
type bx struct {
	t      *testing.T
	s      *opstore.Store
	j      *journal.Store
	exec   *parkExec
	enrol  []byte
	pools  *fakePools
	images *fakeImages
	fence  *fakeFence
	locks  *fsx.Root
	m      *Manager
	h      hooks
	o      Options

	mu     sync.Mutex
	events []string
	audits []AuditEvent
	logs   bytes.Buffer
	wg     sync.WaitGroup
}

func newBx(t *testing.T) *bx {
	t.Helper()
	x := &bx{t: t, exec: &parkExec{parked: map[string]chan struct{}{}, started: make(chan string, 64)}, enrol: rid()}
	x.pools = bindingtest.NewPools(t, x.record)
	x.images = &fakeImages{p: x.pools, images: map[[32]byte][]byte{}}
	x.fence = &fakeFence{absent: true, rec: x.record}
	o := opstore.Options{Journal: storage.JournalOptions(journal.Options{Dir: journaltest.FastTempDir(t), FS: journaltest.NewMemFS(), OpenTimeout: 200 * time.Millisecond}),
		Executor: x.exec}
	s, err := opstore.Open(context.Background(), o)
	require.NoError(t, err)
	x.s, x.j = s, s.Journal()
	x.pools.SetJournal(x.j)
	t.Cleanup(func() {
		x.releaseAll()
		x.wg.Wait()
		_ = s.Close()
	})
	ctx := context.Background()
	require.NoError(t, s.EstablishContinuity(ctx))
	_, err = s.Recover(ctx)
	require.NoError(t, err)
	require.NoError(t, s.Enrol(ctx, opstore.Enrolment{HostID: "host-1", ID: x.enrol, ProviderUID: "p", InstallID: rid(), StartEpoch: 2}))
	ldir := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(ldir, "locks"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(ldir, "locks", "bindings.lock"), nil, 0o600))
	x.locks, err = fsx.OpenRoot(ldir, fsx.Options{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = x.locks.Close() })
	x.h = hooks{trace: x.record}
	x.o = Options{Journal: x.j, Pools: x.pools, Images: x.images, Fence: x.fence, Locks: x.locks, AgentUID: -1,
		HeadroomBytes: 1024, CleanupTimeout: 5 * time.Second, ConfirmPoll: 5 * time.Millisecond,
		Audit: func(ev AuditEvent) { x.mu.Lock(); x.audits = append(x.audits, ev); x.mu.Unlock() },
		Log: funcr.New(func(prefix, args string) {
			x.mu.Lock()
			x.logs.WriteString(prefix + " " + args + "\n")
			x.mu.Unlock()
		}, funcr.Options{Verbosity: 9})}
	x.open()
	return x
}

// open (re)opens the manager with the current options and hooks.
func (x *bx) open() {
	x.t.Helper()
	m, err := openWith(x.o, x.h)
	require.NoError(x.t, err)
	x.m = m
}

// restart is an agent restart: a fresh pool root (and latch), the pool
// recovering, a fresh manager whose recovery runs, then the pool ready.
func (x *bx) restart() {
	x.t.Helper()
	x.h.crash = nil
	x.h.failSync = nil
	x.pools.Reopen()
	x.pools.SetState(false, true)
	x.open()
	require.NoError(x.t, x.m.Recover(context.Background(), testPool))
	x.pools.SetState(true, false)
}

func (x *bx) record(ev string) {
	x.mu.Lock()
	x.events = append(x.events, ev)
	x.mu.Unlock()
}

func (x *bx) resetEvents() {
	x.mu.Lock()
	x.events, x.audits = nil, nil
	x.mu.Unlock()
}

func (x *bx) trace() []string {
	x.mu.Lock()
	defer x.mu.Unlock()
	return append([]string(nil), x.events...)
}

func (x *bx) hasAudit(event, reason string) bool {
	x.mu.Lock()
	defer x.mu.Unlock()
	for _, a := range x.audits {
		if a.Event == event && (reason == "" || a.Reason == reason) {
			return true
		}
	}
	return false
}

func (x *bx) releaseAll() {
	x.exec.mu.Lock()
	defer x.exec.mu.Unlock()
	for vm, ch := range x.exec.parked {
		close(ch)
		delete(x.exec.parked, vm)
	}
}

// runnable admits an operation and parks it Executing; it returns the step
// reference the storage API is called with (step 0) and a function that
// lets the operation finish (it is then no longer runnable).
func (x *bx) runnable() (StepRef, func()) {
	x.t.Helper()
	vm := "park-" + hex.EncodeToString(rid()[:6])
	ch := make(chan struct{})
	x.exec.mu.Lock()
	x.exec.parked[vm] = ch
	x.exec.mu.Unlock()
	d := sha256.Sum256(rid())
	r := opstore.Request{ProviderUID: "p", EnrolmentID: x.enrol, OpID: rid(), VMUID: vm, BindingID: rid(),
		Kind: providerv1.OperationKind_OPERATION_KIND_CREATE, Attempt: 1, IntentDigest: d[:], MintEpoch: opstore.Epoch{Counter: 2, Holder: rid()}, Actor: "test"}
	dec, err := x.s.Admit(context.Background(), r)
	require.NoError(x.t, err)
	require.Equal(x.t, opstore.OutcomeAccepted, dec.Outcome)
	ref := opstore.OpRef{EnrolmentID: r.EnrolmentID, OpID: r.OpID}
	done := make(chan struct{})
	x.wg.Add(1)
	go func() {
		defer x.wg.Done()
		defer close(done)
		_, _ = x.s.Execute(context.Background(), ref, nil)
	}()
	select {
	case <-x.exec.started:
	case <-time.After(5 * time.Second):
		x.t.Fatal("the parked step did not start")
	}
	var once sync.Once
	finish := func() {
		once.Do(func() {
			x.exec.mu.Lock()
			if c, ok := x.exec.parked[vm]; ok {
				close(c)
				delete(x.exec.parked, vm)
			}
			x.exec.mu.Unlock()
			<-done
		})
	}
	return StepRef{EnrolmentID: ref.EnrolmentID, OpID: ref.OpID, Step: 0}, finish
}

// spec returns a binding spec for a fresh VM with an image of n bytes.
func (x *bx) spec(n int) *BindingSpec {
	img := make([]byte, n)
	for i := 0; i < n; i += 4096 {
		img[i] = byte(i/4096 + 1)
	}
	d := x.images.add(img)
	return &BindingSpec{Pool: testPool, VMUID: "vm-" + hex.EncodeToString(rid()[:6]), BindingID: rid(), VMUnixUID: testUID,
		Image:    ImageRef{URL: "https://images.example/img/a.raw?token=CANARY-URL", Digest: d, Format: cache.FormatRaw},
		RootSize: uint64(n) * 2, DataDisks: []DataDisk{{Name: "logs", Size: 1 << 20}, {Name: "data", Size: 2 << 20}},
		Seed: &SeedContent{UserData: []byte("#cloud-config\npassword: CANARY-SEED\n"), MetaData: []byte("instance-id: i-1\n")}}
}

// create runs PrepareBinding for a fresh runnable operation.
func (x *bx) create(spec *BindingSpec) (StepRef, error) {
	ref, _ := x.runnable()
	return ref, x.m.PrepareBinding(context.Background(), ref, spec)
}

func (x *bx) mustCreate(spec *BindingSpec) StepRef {
	x.t.Helper()
	ref, err := x.create(spec)
	require.NoError(x.t, err)
	return ref
}

func (x *bx) op(ref StepRef) (*pb.StorageOp, bool) {
	x.t.Helper()
	op, ok, err := getOp(context.Background(), x.j, ref)
	require.NoError(x.t, err)
	return op, ok
}

func (x *bx) binding(vm string, b []byte) (*pb.StorageBinding, bool) {
	x.t.Helper()
	br, ok, err := x.m.readBinding(context.Background(), vm, b)
	require.NoError(x.t, err)
	return br, ok
}

func (x *bx) tombstoned(vm string, b []byte) bool {
	x.t.Helper()
	var tomb bool
	require.NoError(x.t, x.j.View(context.Background(), func(tx *journal.Tx) error {
		var err error
		tomb, err = storage.Tombstoned(tx, vm, b)
		return err
	}))
	return tomb
}

func (x *bx) tombstone(vm string, b []byte) {
	x.t.Helper()
	_, err := x.j.Update(context.Background(), func(tx *journal.Tx) error {
		return storage.PutTombstone(tx, vm, b, &pb.StorageTombstone{DeleteOpId: rid(), EnrolmentId: x.enrol})
	})
	require.NoError(x.t, err)
}

func (x *bx) path(rel ...string) string {
	return filepath.Join(append([]string{x.pools.Dir()}, rel...)...)
}

func (x *bx) names(rel string) []string {
	x.t.Helper()
	es, err := os.ReadDir(x.path(rel))
	require.NoError(x.t, err)
	var out []string
	for _, e := range es {
		out = append(out, e.Name())
	}
	return out
}

func (x *bx) bindingDir(s *BindingSpec) string {
	return x.path("vms", s.VMUID, hex.EncodeToString(s.BindingID))
}

// requireOrder requires events starting with each of want to appear in
// trace in order (other events may come between).
func requireOrder(t *testing.T, trace, want []string) {
	t.Helper()
	i := 0
	for _, ev := range trace {
		if i < len(want) && strings.HasPrefix(ev, want[i]) {
			i++
		}
	}
	if i < len(want) {
		t.Fatalf("event %q missing or out of order in\n%s", want[i], strings.Join(trace, "\n"))
	}
}

func index(trace []string, prefix string) int {
	for i, ev := range trace {
		if strings.HasPrefix(ev, prefix) {
			return i
		}
	}
	return -1
}
