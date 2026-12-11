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

// Package fakestorage is a development executor: fake VMs (the fake
// executor's files, no process) on real local storage (the agent's disk
// bindings on its pools), so that the storage protocols run end to end
// before a real hypervisor executor exists.
//
// Plans:
//
//   - Create: prepare-storage (reversible), define (Once), start. The
//     storage step is the last reversible step before the first Once step
//     (executor.CheckPlanOrder), so no clean failure can follow a published
//     binding.
//   - Delete: destroy (Irreversible), storage-delete (Irreversible).
//   - Reconfigure: storage-grow (Irreversible), reconfigure. The grow target
//     is the request's class default disk size; without one the step does
//     nothing. A Reconfigure needs its request bytes, like a Create.
//   - Power: the fake executor's plans.
//
// A Create needs its request bytes (the image, the seed) and a Reconfigure
// its disk size: an accepted one that lost them waits for a redelivery. The executor's name is
// "fakestorage", distinct from "fake", so the store's executor check refuses
// a switch between them.
//
// The whole package is part of the development build only (virtrigaud_dev)
// and needs Linux.
package fakestorage

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"strings"
	"sync"

	"google.golang.org/protobuf/proto"

	"github.com/projectbeskar/virtrigaud/internal/agent/executor"
	"github.com/projectbeskar/virtrigaud/internal/agent/executor/fake"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/binding"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/cache"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// Name is the executor's name.
const Name = "fakestorage"

// Step names of the storage steps.
const (
	// StepPrepareStorage prepares the binding's disks and seed.
	StepPrepareStorage = executor.StepPrepareStorage
	// StepStorageDelete removes the binding (fenced).
	StepStorageDelete = "storage-delete"
	// StepStorageGrow grows the binding's root disk (offline grow) to the
	// request's disk size; a request that names none leaves it a no-op.
	StepStorageGrow = "storage-grow"
	stepDefine      = "define"
	stepStart       = "start"
	stepDestroy     = "destroy"
	stepReconfigure = "reconfigure"
)

const gib = 1 << 30

// ErrNotAttached is returned by a storage step before the agent attached
// the storage: the step's outcome is unknown, never "not performed".
var ErrNotAttached = errors.New("fakestorage: storage not attached yet")

// Options configure the executor.
type Options struct {
	// Dir is the fake VMs' directory.
	Dir string
	// Pool is the pool every binding is placed on.
	Pool string
	// UIDBase and UIDCount are the development VM uid range: a VM's uid is
	// UIDBase plus a hash of its VM uid modulo UIDCount.
	UIDBase, UIDCount uint32
}

// Storage is the storage API the executor calls; *binding.Manager
// satisfies it.
type Storage interface {
	PrepareBinding(ctx context.Context, ref binding.StepRef, spec *binding.BindingSpec) error
	ResolvePrepare(ctx context.Context, ref binding.StepRef) (executor.Evidence, error)
	DeleteBinding(ctx context.Context, ref binding.StepRef, vm string, b []byte) error
	DeleteGoal(ctx context.Context, ref binding.StepRef, vm string, b []byte) (bool, error)
	GrowOffline(ctx context.Context, ref binding.StepRef, vm string, b []byte, target uint64) error
	GrowGoal(ctx context.Context, ref binding.StepRef, vm string, b []byte, target uint64) (bool, error)
	Traces(ctx context.Context, op executor.Operation) (executor.Trace, error)
}

var _ Storage = (*binding.Manager)(nil)

// Executor is the development executor with real storage.
type Executor struct {
	o    Options
	fake *fake.Executor

	mu      sync.RWMutex
	storage Storage
	j       *journal.Store
}

var (
	_ executor.Executor        = (*Executor)(nil)
	_ executor.Stopper         = (*Executor)(nil)
	_ executor.Describer       = (*Executor)(nil)
	_ executor.RequestOptional = (*Executor)(nil)
	_ executor.TraceScanner    = (*Executor)(nil)
)

// New returns the executor; its storage steps answer unknown until Attach.
func New(o Options) (*Executor, error) {
	if o.Pool == "" || o.UIDCount == 0 || o.UIDBase == 0 || uint64(o.UIDBase)+uint64(o.UIDCount) > 1<<32-2 {
		return nil, errors.New("fakestorage: a pool and a non-empty VM uid range above 0 are required")
	}
	f, err := fake.New(o.Dir)
	if err != nil {
		return nil, err
	}
	return &Executor{o: o, fake: f}, nil
}

// Attach gives the executor the storage and the store it reads step
// references from. The agent calls it after it opened the storage, before
// the operation store's recovery.
func (e *Executor) Attach(s Storage, j *journal.Store) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.storage, e.j = s, j
}

// AttachStorage is Attach with the agent's bindings: the agent's local
// storage attaches every storage executor this way.
func (e *Executor) AttachStorage(m *binding.Manager, j *journal.Store) error {
	if m == nil || j == nil {
		return errors.New("fakestorage: the bindings and the store are required")
	}
	e.Attach(m, j)
	return nil
}

func (e *Executor) attached() (Storage, *journal.Store, error) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	if e.storage == nil || e.j == nil {
		return nil, nil, ErrNotAttached
	}
	return e.storage, e.j, nil
}

// Plan implements executor.Executor.
func (e *Executor) Plan(kind providerv1.OperationKind) ([]executor.Step, error) {
	switch kind {
	case providerv1.OperationKind_OPERATION_KIND_CREATE:
		return []executor.Step{{Name: StepPrepareStorage}, {Name: stepDefine, Once: true}, {Name: stepStart}}, nil
	case providerv1.OperationKind_OPERATION_KIND_DELETE:
		return []executor.Step{{Name: stepDestroy, Irreversible: true}, {Name: StepStorageDelete, Irreversible: true}}, nil
	case providerv1.OperationKind_OPERATION_KIND_RECONFIGURE:
		return []executor.Step{{Name: StepStorageGrow, Irreversible: true}, {Name: stepReconfigure}}, nil
	}
	return e.fake.Plan(kind)
}

// RunsWithoutRequest implements executor.RequestOptional: a Create needs its
// image and seed and a Reconfigure its disk size; every other kind runs from
// the operation alone.
func (e *Executor) RunsWithoutRequest(kind providerv1.OperationKind) bool {
	return kind != providerv1.OperationKind_OPERATION_KIND_CREATE && kind != providerv1.OperationKind_OPERATION_KIND_RECONFIGURE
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
		return binding.StepRef{}, fmt.Errorf("fakestorage: step %q is not in the %v plan", step.Name, op.Kind)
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
			return errors.New("fakestorage: no active enrolment")
		}
		ref.EnrolmentID = act
		return nil
	})
	return ref, err
}

// Run implements executor.Executor.
func (e *Executor) Run(ctx context.Context, op executor.Operation, step executor.Step) error {
	switch step.Name {
	case StepPrepareStorage:
		s, j, err := e.attached()
		if err != nil {
			return err
		}
		ref, err := e.stepRef(ctx, j, op, step)
		if err != nil {
			return err
		}
		spec, serr := e.Spec(op)
		err = s.PrepareBinding(ctx, ref, spec)
		if serr != nil && binding.ReasonOf(err) == binding.ReasonNoRequest {
			return fmt.Errorf("%w: %w", executor.ErrNotPerformed, serr)
		}
		return err
	case StepStorageDelete:
		s, j, err := e.attached()
		if err != nil {
			return err
		}
		ref, err := e.stepRef(ctx, j, op, step)
		if err != nil {
			return err
		}
		return s.DeleteBinding(ctx, ref, op.VMUID, op.BindingID)
	case StepStorageGrow:
		if op.Payload == nil {
			return fmt.Errorf("%w: the reconfigure request bytes are not present", executor.ErrNotPerformed)
		}
		target, err := growTarget(op)
		if err != nil {
			return fmt.Errorf("%w: %w", executor.ErrNotPerformed, err)
		}
		if target == 0 {
			return nil // the request names no disk size: nothing to grow
		}
		s, j, err := e.attached()
		if err != nil {
			return err
		}
		ref, err := e.stepRef(ctx, j, op, step)
		if err != nil {
			return err
		}
		return s.GrowOffline(ctx, ref, op.VMUID, op.BindingID, target)
	}
	return e.fake.Run(ctx, op, step)
}

// Inspect implements executor.Executor: the storage steps answer from their
// storage records (a hold or an unfinished record is unknown).
func (e *Executor) Inspect(ctx context.Context, op executor.Operation, step executor.Step) (executor.Evidence, error) {
	switch step.Name {
	case StepPrepareStorage:
		s, j, err := e.attached()
		if err != nil {
			return executor.EvidenceUnknown, err
		}
		ref, err := e.stepRef(ctx, j, op, step)
		if err != nil {
			return executor.EvidenceUnknown, err
		}
		return s.ResolvePrepare(ctx, ref)
	case StepStorageDelete:
		ok, err := e.Goal(ctx, op, step)
		switch {
		case err != nil:
			return executor.EvidenceUnknown, err
		case ok:
			return executor.EvidencePresent, nil
		}
		return executor.EvidenceUnknown, nil
	case StepStorageGrow:
		ok, err := e.Goal(ctx, op, step)
		switch {
		case err != nil:
			return executor.EvidenceUnknown, err
		case ok:
			return executor.EvidencePresent, nil
		}
		return executor.EvidenceAbsent, nil
	}
	return e.fake.Inspect(ctx, op, step)
}

// Goal implements executor.Executor.
func (e *Executor) Goal(ctx context.Context, op executor.Operation, step executor.Step) (bool, error) {
	switch step.Name {
	case StepStorageDelete:
		s, j, err := e.attached()
		if err != nil {
			return false, err
		}
		ref, err := e.stepRef(ctx, j, op, step)
		if err != nil {
			return false, err
		}
		return s.DeleteGoal(ctx, ref, op.VMUID, op.BindingID)
	case StepStorageGrow:
		target, err := growTarget(op)
		if err != nil {
			return false, err
		}
		if op.Payload != nil && target == 0 {
			return true, nil // the request names no disk size: the step has nothing to do
		}
		s, j, err := e.attached()
		if err != nil {
			return false, err
		}
		ref, err := e.stepRef(ctx, j, op, step)
		if err != nil {
			return false, err
		}
		return s.GrowGoal(ctx, ref, op.VMUID, op.BindingID, target)
	case StepPrepareStorage:
		ev, err := e.Inspect(ctx, op, step)
		if err != nil || ev == executor.EvidenceUnknown {
			return false, errors.Join(errors.New("fakestorage: storage step undecided"), err)
		}
		return ev == executor.EvidencePresent, nil
	}
	return e.fake.Goal(ctx, op, step)
}

// StopAll implements executor.Stopper.
func (e *Executor) StopAll(ctx context.Context) error { return e.fake.StopAll(ctx) }

// Describe implements executor.Describer.
func (e *Executor) Describe(ctx context.Context, vmUID string) (executor.VMState, error) {
	return e.fake.Describe(ctx, vmUID)
}

// Traces implements executor.TraceScanner: the fake VMs' traces and the
// storage's.
func (e *Executor) Traces(ctx context.Context, op executor.Operation) (executor.Trace, error) {
	t, err := e.fake.Traces(ctx, op)
	if err != nil {
		return t, err
	}
	s, _, err := e.attached()
	if err != nil {
		return t, err
	}
	st, err := s.Traces(ctx, op)
	if err != nil {
		return t, err
	}
	return executor.Trace{Op: t.Op || st.Op, Placement: t.Placement || st.Placement}, nil
}

// The JSON shapes of the Create request this executor reads (the field
// names the manager writes).
type imageJSON struct {
	URL          string
	Format       string
	Checksum     string
	ChecksumType string
}

type diskJSON struct {
	SizeGiB int32
	Name    string
}

type classJSON struct {
	DiskDefaults *struct {
		SizeGiB int32
	}
}

// errRequest reports a Create request this executor cannot serve. Its text
// never quotes request content.
var errRequest = errors.New("fakestorage: create request")

// Spec builds the binding spec of a Create from its request bytes
// (BindingSpec), on the executor's pool with the VM's development uid. It
// returns nil and no error without request bytes.
func (e *Executor) Spec(op executor.Operation) (*binding.BindingSpec, error) {
	return BindingSpec(op, e.o.Pool, e.vmUID(op.VMUID))
}

// BindingSpec builds the binding spec of a Create from its request bytes:
// the image (URL, SHA-256, raw format), the root size (the class's default
// disk size, else the image's), the data disks and the seed (user data and
// meta data; meta data defaults to the instance id), on pool, for the VM
// unix uid vmUnixUID. It returns nil and no error without request bytes. An
// error's text never quotes request content.
func BindingSpec(op executor.Operation, pool string, vmUnixUID uint32) (*binding.BindingSpec, error) {
	if op.Payload == nil {
		return nil, nil
	}
	var req providerv1.CreateRequest
	if err := proto.Unmarshal(op.Payload, &req); err != nil {
		return nil, fmt.Errorf("%w: does not decode", errRequest)
	}
	var img imageJSON
	if err := json.Unmarshal([]byte(req.GetImageJson()), &img); err != nil {
		return nil, fmt.Errorf("%w: image does not decode", errRequest)
	}
	if t := strings.ToLower(img.ChecksumType); t != "" && t != "sha256" {
		return nil, fmt.Errorf("%w: the image digest must be sha256", errRequest)
	}
	d, err := hex.DecodeString(strings.TrimPrefix(strings.ToLower(img.Checksum), "sha256:"))
	if err != nil || len(d) != 32 {
		return nil, fmt.Errorf("%w: the image needs a sha256 digest", errRequest)
	}
	format := cache.Format(strings.ToLower(img.Format))
	if format == "" {
		format = cache.FormatRaw
	}
	spec := &binding.BindingSpec{Pool: pool, VMUID: op.VMUID, BindingID: append([]byte(nil), op.BindingID...),
		VMUnixUID: vmUnixUID, Image: binding.ImageRef{URL: img.URL, Format: format}}
	copy(spec.Image.Digest[:], d)
	if c := req.GetClassJson(); c != "" {
		var class classJSON
		if err := json.Unmarshal([]byte(c), &class); err != nil {
			return nil, fmt.Errorf("%w: class does not decode", errRequest)
		}
		if class.DiskDefaults != nil && class.DiskDefaults.SizeGiB > 0 {
			spec.RootSize = uint64(class.DiskDefaults.SizeGiB) * gib
		}
	}
	if ds := req.GetDisksJson(); ds != "" && ds != "null" {
		var disks []diskJSON
		if err := json.Unmarshal([]byte(ds), &disks); err != nil {
			return nil, fmt.Errorf("%w: disks do not decode", errRequest)
		}
		for _, dd := range disks {
			if dd.SizeGiB <= 0 {
				return nil, fmt.Errorf("%w: a data disk has no size", errRequest)
			}
			spec.DataDisks = append(spec.DataDisks, binding.DataDisk{Name: dd.Name, Size: uint64(dd.SizeGiB) * gib})
		}
	}
	meta := req.GetMetaData()
	if len(meta) == 0 {
		meta = []byte("instance-id: " + op.VMUID + "\n")
	}
	spec.Seed = &binding.SeedContent{UserData: req.GetUserData(), MetaData: meta}
	return spec, nil
}

// growTarget is the disk size, in bytes, a Reconfigure request asks for (the
// class's default disk size), or 0 when it names none or the request bytes
// are not present. A request that does not decode is an error whose text
// never quotes request content.
func growTarget(op executor.Operation) (uint64, error) {
	if op.Payload == nil {
		return 0, nil
	}
	var req providerv1.ReconfigureRequest
	if err := proto.Unmarshal(op.Payload, &req); err != nil {
		return 0, fmt.Errorf("%w: reconfigure request does not decode", errRequest)
	}
	var desired struct {
		Class classJSON
	}
	if d := req.GetDesiredJson(); d != "" {
		if err := json.Unmarshal([]byte(d), &desired); err != nil {
			return 0, fmt.Errorf("%w: desired configuration does not decode", errRequest)
		}
	}
	if dd := desired.Class.DiskDefaults; dd != nil && dd.SizeGiB > 0 {
		return uint64(dd.SizeGiB) * gib, nil
	}
	return 0, nil
}

// vmUID is the VM's development unix uid.
//
// WARNING: a hash modulo the range CAN COLLIDE: two VMs may get the same
// uid, and the ACL of one VM's disks would then let the other's VMM open
// them. This is acceptable only for fake VMs that never run. It must NEVER
// be carried over to a real executor, which takes the uid from the
// cluster-unique allocator.
func (e *Executor) vmUID(vm string) uint32 {
	h := fnv.New32a()
	_, _ = h.Write([]byte(vm))
	return e.o.UIDBase + h.Sum32()%e.o.UIDCount
}
