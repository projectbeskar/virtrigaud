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
	"context"

	"github.com/projectbeskar/virtrigaud/internal/agent/executor"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/binding"
)

// BootHandle keeps a binding locked from its boot verification until the
// VMM holds its own locks on the verified files (*binding.BootHandle's
// contract): ConfirmLocked, then Release; on any failure the VMM is killed,
// its absence confirmed, then Abort.
type BootHandle interface {
	// Disks are the verified files: the root disk first, then the data
	// disks, then the seed.
	Disks() []binding.Attachment
	// ConfirmLocked waits until the VMM holds a lock on every verified
	// file, or ctx ends.
	ConfirmLocked(ctx context.Context) error
	// Release drops the binding lock after ConfirmLocked succeeded.
	Release() error
	// Abort drops the binding lock after the VMM was killed and seen gone.
	Abort()
}

// Storage is the storage API the executor calls; ManagerStorage adapts
// *binding.Manager to it.
type Storage interface {
	PrepareBinding(ctx context.Context, ref binding.StepRef, spec *binding.BindingSpec) error
	ResolvePrepare(ctx context.Context, ref binding.StepRef) (executor.Evidence, error)
	DeleteBinding(ctx context.Context, ref binding.StepRef, vm string, b []byte) error
	DeleteGoal(ctx context.Context, ref binding.StepRef, vm string, b []byte) (bool, error)
	Traces(ctx context.Context, op executor.Operation) (executor.Trace, error)
	// Boot verifies the binding for a boot (no VMM of the VM may run) and
	// returns its handle. Every failure is definite (wraps
	// executor.ErrNotPerformed).
	Boot(ctx context.Context, vm string, b []byte, vmUnixUID uint32) (BootHandle, error)
}

// ManagerStorage adapts the agent's bindings to Storage.
func ManagerStorage(m *binding.Manager) Storage { return managerStorage{m} }

type managerStorage struct{ *binding.Manager }

// Boot implements Storage.
func (m managerStorage) Boot(ctx context.Context, vm string, b []byte, uid uint32) (BootHandle, error) {
	h, err := m.Manager.Boot(ctx, vm, b, uid)
	if err != nil {
		return nil, err
	}
	return managerHandle{h}, nil
}

type managerHandle struct{ *binding.BootHandle }

// Disks implements BootHandle.
func (h managerHandle) Disks() []binding.Attachment { return h.BootHandle.Disks }
