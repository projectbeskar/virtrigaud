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

// Package helper is the storage side of the privileged helper workloads
// (development builds only): the runner that will run an image conversion
// through the vmm helper and the pinned launcher.
//
// A runner exists only next to the real fence. Recovery kills an
// operation's helper leaf before it removes anything a helper may have
// written, and the default fence (vmmfence.Unknown) answers that kill with
// success because, without a fence, no helper can run. New therefore takes
// the real fence by type (*vmmfence.Scope) and refuses a nil one, so a
// runner can never be wired next to a fence whose helper kill does nothing;
// a Scope not built by vmmfence.NewScope is refused too.
//
// This version builds the runner and its wiring only: Run refuses with
// ErrNotImplemented until the spawn and wait verbs exist.
package helper

import (
	"context"
	"errors"

	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/client"
	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/vmmfence"
)

// Errors.
var (
	// ErrNoFence: a runner was asked for without the real fence.
	ErrNoFence = errors.New("a helper runner needs the real VMM fence")
	// ErrNoHelper: a runner was asked for without the vmm helper.
	ErrNoHelper = errors.New("a helper runner needs the vmm helper")
	// ErrNotImplemented: running a workload is not available yet.
	ErrNotImplemented = errors.New("helper workloads are not available yet")
)

// Request is one helper workload.
type Request struct {
	// OpID is the storage operation the workload belongs to; its leaf is
	// helpers/<OpID in hex>.
	OpID [16]byte
}

// Result is a workload's outcome.
type Result struct {
	// ExitCode is the workload's exit status.
	ExitCode int
}

// Runner runs helper workloads.
type Runner interface {
	// Run runs one workload to its end.
	Run(ctx context.Context, req Request) (Result, error)
}

// runner is the vmm-helper-backed Runner.
type runner struct {
	vmm   client.VMM
	fence *vmmfence.Scope
}

// New returns a runner over the vmm helper, next to the real fence.
func New(v client.VMM, fence *vmmfence.Scope) (Runner, error) {
	if !fence.Valid() && !guard.Off(guard.RunnerRequiresFence) {
		return nil, ErrNoFence
	}
	if v == nil {
		return nil, ErrNoHelper
	}
	return &runner{vmm: v, fence: fence}, nil
}

// Run implements Runner.
func (r *runner) Run(ctx context.Context, _ Request) (Result, error) {
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	return Result{}, ErrNotImplemented
}
