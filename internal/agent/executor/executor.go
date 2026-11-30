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

// Package executor defines how the per-host agent's operation store drives
// the component that performs an operation's effects on the host.
//
// This package holds the interface only. The store calls an Executor for each
// step of an operation, in order, after the step's intent is durable; it
// never calls one before the store's continuity is established and its
// recovery has run.
//
// Every step has a class:
//
//   - idempotent (neither Once nor Irreversible): re-running it is safe;
//   - Once: its effect must happen at most once. The store creates the
//     step's witness file, durably, before calling Run, and after a crash it
//     asks Inspect, by the operation's launch identity, whether the effect
//     exists; it never runs the step again;
//   - Irreversible: its effect cannot be undone (data loss, a guest-visible
//     effect). After a crash the store asks Goal whether the step's goal
//     state holds; it never runs the step again.
//
// A step may be both Once and Irreversible.
package executor

import (
	"context"
	"errors"
	"fmt"

	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// Step is one step of an operation's plan.
type Step struct {
	// Name identifies the step within its plan. Names are unique in a plan.
	Name string
	// Once marks a step whose effect must happen at most once.
	Once bool
	// Irreversible marks a step whose effect cannot be undone.
	Irreversible bool
}

// Operation identifies the operation a step belongs to. It carries no
// request bytes except Payload, which the store never writes anywhere.
type Operation struct {
	// OpID is the operation's 16-byte identifier. It is the launch identity
	// an executor stamps on everything it creates for the operation, so that
	// Inspect can find the operation's effects.
	OpID []byte
	// VMUID is the VirtualMachine metadata.uid.
	VMUID string
	// BindingID is the VM's placement identifier on this host.
	BindingID []byte
	// Kind is the operation kind.
	Kind providerv1.OperationKind
	// Attempt is the attempt number.
	Attempt uint64
	// Payload is the verified request, held in memory only for the duration
	// of the call. It is nil when the store resumes an operation after a
	// restart (its recovery runs, and the runners that recovery starts): the
	// store never writes request bytes, so nothing can give them back. An
	// executor whose step needs the request must then resolve that step by
	// inspection only (Inspect or Goal, reporting the effect present or
	// absent), or park it by failing without ErrNotPerformed, which leaves
	// the effect in doubt; it must never perform an effect it cannot
	// reconstruct, nor report a nil-payload step not performed unless that
	// is true. The development fake executor needs no payload.
	Payload []byte
}

// Evidence is what an inspection found.
type Evidence int

const (
	// EvidenceUnknown: the inspection could not decide. The store never
	// guesses from it.
	EvidenceUnknown Evidence = iota
	// EvidencePresent: the step's effect for this operation exists.
	EvidencePresent
	// EvidenceAbsent: the step's effect for this operation positively does
	// not exist.
	EvidenceAbsent
)

// ErrNotPerformed is returned (wrapped) by Run when the step definitely did
// not perform its effect. Any other error leaves the effect in doubt.
var ErrNotPerformed = errors.New("step not performed")

// ErrUnsupportedKind is returned (wrapped) by Plan for a kind the executor
// does not implement.
var ErrUnsupportedKind = errors.New("operation kind not supported by this executor")

// Executor performs operation steps on the host.
//
// Implementations must be safe for concurrent use for different operations.
// The store never calls Run twice concurrently for the same operation.
type Executor interface {
	// Plan returns the steps of an operation of kind, in order. It returns
	// the same plan for the same kind for the life of an enrolment.
	Plan(kind providerv1.OperationKind) ([]Step, error)
	// Run performs step of op. It returns nil only when the effect is done.
	Run(ctx context.Context, op Operation, step Step) error
	// Inspect reports, by op's launch identity, whether step's effect for op
	// exists. It is asked about Once steps whose witness exists, and about
	// steps whose Run did not finish cleanly.
	Inspect(ctx context.Context, op Operation, step Step) (Evidence, error)
	// Goal reports whether the goal state of an Irreversible step holds for
	// op (for example: the file is absent, the process positively absent).
	Goal(ctx context.Context, op Operation, step Step) (bool, error)
}

// VMState is what an executor can read about one VM on the host.
type VMState struct {
	// Exists reports whether the VM is on the host.
	Exists bool
	// Running reports whether it is powered on.
	Running bool
}

// Describer is implemented by an executor that can read a VM's state, for the
// agent's Describe answers.
type Describer interface {
	// Describe reads the state of the VM vmUID. A VM that is not on the
	// host is the zero VMState and no error.
	Describe(ctx context.Context, vmUID string) (VMState, error)
}

// RequestOptional is implemented by an executor that runs some kinds of
// operation without their request bytes (Operation.Payload). A store with
// the ledger gate starts an accepted operation without its request bytes
// (lost by a restart) only for such a kind; for any other kind, or an
// executor that does not implement it, the operation waits for a delivery of
// the same op_id to bring them again.
type RequestOptional interface {
	// RunsWithoutRequest reports whether every step of kind can be run
	// without the request bytes.
	RunsWithoutRequest(kind providerv1.OperationKind) bool
}

// Trace is what a trace scan found among the objects an executor owns on
// the host.
type Trace struct {
	// Op reports an object stamped with the operation's launch identity
	// (its op_id): an effect, or the record of an effect begun.
	Op bool
	// Placement reports, for a Create, a VM with the operation's VM UID and
	// binding: the placement the Create would have made.
	Placement bool
}

// Found reports whether the scan found anything.
func (t Trace) Found() bool { return t.Op || t.Placement }

// TraceScanner is implemented by an executor that can scan the objects it
// owns on the host for a trace of one operation. The operation store asks
// it before it retires an operation it has no record of: a trace means the
// store lost a record whose operation left an effect. An executor that does
// not implement it, or whose scan fails, gives no retirement: the store
// never retires what it cannot scan for.
//
// Hard rules for an implementation:
//
//   - every object it stamps with an op_id (an effect, a log of an effect
//     begun) is created only after the operation's record is committed:
//     the store reads its records after the scan and treats a trace no
//     record explains as a lost record, so an object created before its
//     record would quarantine a healthy store;
//   - a scan must not block the operations it runs for long: it reads
//     without holding the locks its steps take (or holds them only for
//     bounded, short reads), because a Provider may ask for retirements as
//     often as the agent's per-Provider retirement limit allows.
type TraceScanner interface {
	// Traces scans every object the executor owns for op (its OpID, and for
	// a Create its VMUID and BindingID). It reads only; it never changes an
	// object. op carries no Payload.
	Traces(ctx context.Context, op Operation) (Trace, error)
}

// Stopper stops every VM an executor runs. The agent's shutdown command calls
// it only while the host itself is shutting down, rebooting, halting or
// powering off.
type Stopper interface {
	// StopAll stops every VM. It returns nil when nothing runs.
	StopAll(ctx context.Context) error
}

// StepPrepareStorage is the name of the step that prepares a VM's disks on
// the host (the Create plan's storage step).
const StepPrepareStorage = "prepare-storage"

// ErrPlanOrder reports a plan that breaks the storage ordering rule.
var ErrPlanOrder = errors.New("plan breaks the storage ordering rule")

// CheckPlanOrder enforces the storage ordering rule on a plan: the step that
// prepares storage is the last reversible step before the first step that
// is Once or Irreversible. That step's intent marks the operation
// irreversible before it runs, so no clean (definite) failure can be
// recorded after the disks were published while nothing marks the
// operation as having effects. A plan without the storage step passes.
func CheckPlanOrder(steps []Step) error {
	for i, st := range steps {
		if st.Name != StepPrepareStorage {
			continue
		}
		if st.Once || st.Irreversible {
			return fmt.Errorf("%w: %s must be a reversible step", ErrPlanOrder, StepPrepareStorage)
		}
		if i+1 >= len(steps) {
			return fmt.Errorf("%w: %s is the last step", ErrPlanOrder, StepPrepareStorage)
		}
		if next := steps[i+1]; !next.Once && !next.Irreversible {
			return fmt.Errorf("%w: the reversible step %q follows %s", ErrPlanOrder, next.Name, StepPrepareStorage)
		}
	}
	return nil
}
