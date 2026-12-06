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

// Package vmmfence is the no-VMM evidence the per-host agent's disk
// bindings need before they rename, unlink or truncate a disk: positive
// evidence that no virtual machine monitor of a VM runs now, and the kill
// that a fenced Delete performs first.
//
// The package holds the Fence interface and two implementations:
//
//   - Unknown, the default: every probe is unknown. A Delete then holds and
//     an operation that needs the evidence is refused; nothing is ever
//     decided from it.
//   - Dev, for the development executor that keeps fake VMs (no process
//     exists for them): the evidence is "absent, verified" and the kill does
//     nothing. NewDev refuses any executor other than that one, and the
//     whole package is part of the development build only (virtrigaud_dev),
//     so no release binary can link it.
//
// Scope (scope_linux.go) is the real fence: the VM scope, the per-VM leaf,
// the vmm helper's kill and the helper leaves.
//
// The evidence is of "no VMM now", never of "never ran": it licenses a
// mutation, not a conclusion that an effect did not happen.
package vmmfence

import (
	"context"
	"errors"
	"fmt"
)

// DevExecutor is the name of the only executor Dev serves.
const DevExecutor = "fakestorage"

// ErrUnknown reports a probe that could not decide. Callers treat it as
// unknown, never as absent.
var ErrUnknown = errors.New("vmmfence: no-VMM evidence unknown")

// Fence is the no-VMM evidence source. Every method is safe for concurrent
// use. Any error means unknown: a caller never reads absence from an error.
type Fence interface {
	// Absent reports positive evidence that no VMM of the VM vmUID runs now:
	// the VM scope root is verified and the VM's leaf is absent or
	// unpopulated. false means a VMM is present.
	Absent(ctx context.Context, vmUID string) (bool, error)
	// KillAndWait kills every process of the VM's leaf and waits, bounded
	// by ctx, until the leaf is unpopulated. It is idempotent.
	KillAndWait(ctx context.Context, vmUID string) error
	// KillHelpers kills, and waits for, the helper leaf of the storage
	// operation opID (every helper leaf when opID is nil). Recovery calls it
	// before it removes anything a helper may have written.
	KillHelpers(ctx context.Context, opID []byte) error
}

// Unknown is the Fence that knows nothing: every probe is unknown and every
// kill fails. It is the default until a real fence is configured.
type Unknown struct{}

// Absent always reports unknown.
func (Unknown) Absent(context.Context, string) (bool, error) {
	return false, fmt.Errorf("%w: no fence is configured", ErrUnknown)
}

// KillAndWait always fails.
func (Unknown) KillAndWait(context.Context, string) error {
	return fmt.Errorf("%w: no fence is configured", ErrUnknown)
}

// KillHelpers succeeds: without a fence there is no helper runner, so no
// helper leaf can exist. That holds because a runner is built only next to
// the real fence (helper.New takes *Scope).
func (Unknown) KillHelpers(context.Context, []byte) error { return nil }

// Dev is the development fence of the executor that keeps fake VMs: no VMM
// process ever exists for them, so the evidence is "absent, verified" and
// the kill has nothing to do. No helper runs either.
type Dev struct{ _ struct{} }

// NewDev returns the development fence. It refuses any executor other than
// DevExecutor: the fence answers "absent" without looking, which is true
// only for VMs that have no process.
func NewDev(executorName string) (*Dev, error) {
	if executorName != DevExecutor {
		return nil, fmt.Errorf("vmmfence: the development fence serves only the %s executor, not %q", DevExecutor, executorName)
	}
	return &Dev{}, nil
}

// Absent reports absent: a fake VM has no process.
func (*Dev) Absent(ctx context.Context, _ string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, fmt.Errorf("%w: %w", ErrUnknown, err)
	}
	return true, nil
}

// KillAndWait does nothing: a fake VM has no process.
func (*Dev) KillAndWait(ctx context.Context, _ string) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%w: %w", ErrUnknown, err)
	}
	return nil
}

// KillHelpers does nothing: no helper runs in the development executor.
func (*Dev) KillHelpers(context.Context, []byte) error { return nil }

var (
	_ Fence = Unknown{}
	_ Fence = (*Dev)(nil)
)
