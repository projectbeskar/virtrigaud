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

package storage_test

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/projectbeskar/virtrigaud/internal/agent/executor"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/journal/journalpb"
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
)

// stubExec is an executor whose steps are controlled by the test: a create on
// a blocked VM waits (the operation stays Executing); a power-on fails with a
// probe error (OutcomeUnknown); a power-off fails with its goal not reached
// (FailedDirty); everything else succeeds.
type stubExec struct {
	mu      sync.Mutex
	blocked map[string]chan struct{}
	started chan string
}

func newStubExec() *stubExec {
	return &stubExec{blocked: map[string]chan struct{}{}, started: make(chan string, 16)}
}

var errProbe = errors.New("probe failed")

func (e *stubExec) Plan(k providerv1.OperationKind) ([]executor.Step, error) {
	switch k {
	case kCreate:
		return []executor.Step{{Name: "prepare"}}, nil
	case kDelete:
		return []executor.Step{{Name: "stop", Irreversible: true}, {Name: "remove", Once: true, Irreversible: true}}, nil
	case kPowerOn:
		return []executor.Step{{Name: "power", Once: true}}, nil
	case kPowerOff:
		return []executor.Step{{Name: "off", Irreversible: true}}, nil
	}
	return nil, fmt.Errorf("%w: %v", executor.ErrUnsupportedKind, k)
}

func (e *stubExec) Run(ctx context.Context, op executor.Operation, _ executor.Step) error {
	e.mu.Lock()
	ch := e.blocked[op.VMUID]
	e.mu.Unlock()
	if ch != nil {
		e.started <- op.VMUID
		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	switch op.Kind {
	case kPowerOn, kPowerOff:
		return errors.New("hypervisor error")
	}
	return nil
}

func (e *stubExec) Inspect(_ context.Context, op executor.Operation, _ executor.Step) (executor.Evidence, error) {
	if op.Kind == kPowerOn {
		return executor.EvidenceUnknown, errProbe
	}
	return executor.EvidenceAbsent, nil
}

func (e *stubExec) Goal(context.Context, executor.Operation, executor.Step) (bool, error) {
	return false, nil
}

// fx is an enrolled operation store with the storage buckets.
type fx struct {
	t        *testing.T
	exec     *stubExec
	s        *opstore.Store
	j        *journal.Store
	enrol    []byte
	provider string
	holder   []byte
	start    uint64
	hook     func(ctx context.Context, id []byte) error
	wg       sync.WaitGroup
	created  map[string]bool
	// fold is what the discard hook is built with; tests set its fields
	// before the first confirmation.
	fold storage.FoldOptions
}

func rid() []byte {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return b
}

// newFx opens a store (storage options, the discard hook wired to the store's
// journal), establishes continuity, recovers and enrols.
func newFx(t *testing.T) *fx { return newFxWith(t, nil) }

// newFxWith is newFx with the store's options adjusted by edit.
func newFxWith(t *testing.T, edit func(*opstore.Options)) *fx {
	t.Helper()
	f := &fx{t: t, exec: newStubExec(), enrol: rid(), provider: "provider-uid-1", holder: rid(), start: 2, created: map[string]bool{}}
	o := opstore.Options{
		Journal:       storage.JournalOptions(journal.Options{Dir: journaltest.FastTempDir(t), FS: journaltest.NewMemFS(), OpenTimeout: 200 * time.Millisecond}),
		Executor:      f.exec,
		BeforeDiscard: func(ctx context.Context, id []byte) error { return f.callHook(ctx, id) },
	}
	if edit != nil {
		edit(&o)
	}
	s, err := opstore.Open(context.Background(), o)
	require.NoError(t, err)
	f.s, f.j = s, s.Journal()
	f.hook = func(ctx context.Context, id []byte) error {
		return storage.BeforeDiscard(func() *journal.Store { return f.j }, f.fold)(ctx, id)
	}
	t.Cleanup(func() {
		f.releaseAll()
		f.wg.Wait()
		_ = s.Close()
	})
	ctx := context.Background()
	require.NoError(t, s.EstablishContinuity(ctx))
	_, err = s.Recover(ctx)
	require.NoError(t, err)
	require.NoError(t, s.Enrol(ctx, opstore.Enrolment{HostID: "host-1", ID: f.enrol, ProviderUID: f.provider, InstallID: rid(), StartEpoch: f.start}))
	return f
}

func (f *fx) callHook(ctx context.Context, id []byte) error { return f.hook(ctx, id) }

func (f *fx) releaseAll() {
	f.exec.mu.Lock()
	defer f.exec.mu.Unlock()
	for vm, ch := range f.exec.blocked {
		close(ch)
		delete(f.exec.blocked, vm)
	}
}

func (f *fx) req(vm string, binding []byte, kind providerv1.OperationKind) opstore.Request {
	d := sha256.Sum256(rid())
	return opstore.Request{ProviderUID: f.provider, EnrolmentID: f.enrol, OpID: rid(), VMUID: vm, BindingID: binding,
		Kind: kind, Attempt: 1, IntentDigest: d[:], MintEpoch: opstore.Epoch{Counter: f.start, Holder: f.holder}, Actor: "test"}
}

// run admits and runs a request to its end and returns its reference and
// final state.
func (f *fx) run(vm string, binding []byte, kind providerv1.OperationKind) (opstore.OpRef, opstore.OpState) {
	f.t.Helper()
	if kind != kCreate && !f.created[vm] {
		// Every other kind needs the VM to exist.
		f.run(vm, binding, kCreate)
	}
	if kind == kCreate {
		f.created[vm] = true
	}
	r := f.req(vm, binding, kind)
	d, err := f.s.Admit(context.Background(), r)
	require.NoError(f.t, err)
	require.Equal(f.t, opstore.OutcomeAccepted, d.Outcome)
	ref := opstore.OpRef{EnrolmentID: r.EnrolmentID, OpID: r.OpID}
	v, err := f.s.Execute(context.Background(), ref, nil)
	require.NoError(f.t, err)
	return ref, v.State
}

// executing starts a create on vm that blocks inside its step, so that the
// operation stays Executing until the fixture ends.
func (f *fx) executing(vm string, binding []byte) opstore.OpRef {
	f.t.Helper()
	ch := make(chan struct{})
	f.exec.mu.Lock()
	f.exec.blocked[vm] = ch
	f.exec.mu.Unlock()
	r := f.req(vm, binding, kCreate)
	d, err := f.s.Admit(context.Background(), r)
	require.NoError(f.t, err)
	require.Equal(f.t, opstore.OutcomeAccepted, d.Outcome)
	ref := opstore.OpRef{EnrolmentID: r.EnrolmentID, OpID: r.OpID}
	f.wg.Add(1)
	go func() {
		defer f.wg.Done()
		_, _ = f.s.Execute(context.Background(), ref, nil)
	}()
	select {
	case <-f.exec.started:
	case <-time.After(5 * time.Second):
		f.t.Fatal("the blocked step did not start")
	}
	return ref
}

// update commits fn.
func (f *fx) update(fn func(tx *journal.Tx) error) {
	f.t.Helper()
	_, err := f.j.Update(context.Background(), fn)
	require.NoError(f.t, err)
}

// view reads in a transaction.
func (f *fx) view(fn func(tx *journal.Tx) error) {
	f.t.Helper()
	require.NoError(f.t, f.j.View(context.Background(), fn))
}

// putOp writes a binding storage operation.
func (f *fx) putOp(ref opstore.OpRef, sub uint16, op *pb.StorageOp) {
	f.t.Helper()
	f.update(func(tx *journal.Tx) error { return storage.PutOp(tx, ref, sub, op) })
}

func (f *fx) hasOp(ref opstore.OpRef, sub uint16) bool {
	f.t.Helper()
	var ok bool
	f.view(func(tx *journal.Tx) error {
		var err error
		_, ok, err = storage.GetOp(tx, ref, sub)
		return err
	})
	return ok
}

func (f *fx) binding(vm string, b []byte) (*pb.StorageBinding, bool) {
	f.t.Helper()
	var out *pb.StorageBinding
	var ok bool
	f.view(func(tx *journal.Tx) error {
		var err error
		out, ok, err = storage.GetBinding(tx, vm, b)
		return err
	})
	return out, ok
}

func (f *fx) compact(o storage.CompactOptions) storage.CompactResult {
	f.t.Helper()
	res, err := storage.Compact(context.Background(), f.j, o)
	require.NoError(f.t, err)
	return res
}

// bindingOp is a finished or held binding storage operation record.
func bindingOp(kind pb.StorageOpKind, vm string, binding []byte, step pb.StorageSubStep) *pb.StorageOp {
	return &pb.StorageOp{Kind: kind, Pool: "pool-a", VmUid: vm, BindingId: binding, SubStep: step}
}

const (
	done    = pb.StorageSubStep_STORAGE_SUB_STEP_DONE
	notPerf = pb.StorageSubStep_STORAGE_SUB_STEP_NOT_PERFORMED
	hold    = pb.StorageSubStep_STORAGE_SUB_STEP_HOLD
	staged  = pb.StorageSubStep_STORAGE_SUB_STEP_STAGED
	opCr    = pb.StorageOpKind_STORAGE_OP_KIND_CREATE
	opDel   = pb.StorageOpKind_STORAGE_OP_KIND_DELETE
	opRes   = pb.StorageOpKind_STORAGE_OP_KIND_RESIZE
)
