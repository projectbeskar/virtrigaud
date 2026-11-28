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

package fsx

import (
	"fmt"
	"sync"
)

// Latch is the sticky fsync-fault latch of one pool. The first error that
// reaches Record is kept for good: Linux marks pages clean after a writeback
// error, so a retried fsync could falsely succeed, and every durable helper
// of this package therefore refuses to fsync again once the latch is set.
// A Latch is safe for concurrent use and is never reset; a new one is
// created when an operator acknowledges the fault.
type Latch struct {
	mu    sync.Mutex
	fault *Fault
}

// NewLatch returns an unlatched Latch. initial, when non-nil, starts it
// latched (a fault restored from the journal).
func NewLatch(initial *Fault) *Latch { return &Latch{fault: initial} }

// Record latches the fault op/ref/err if none is latched yet and returns
// the latched fault (the first one). A nil err records nothing and returns
// the current state.
func (l *Latch) Record(op, ref string, err error) *Fault {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.fault == nil && err != nil {
		l.fault = &Fault{Op: op, Ref: ref, Err: err}
	}
	return l.fault
}

// Fault returns the latched fault, or nil.
func (l *Latch) Fault() *Fault {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.fault
}

// Check returns nil when the latch is clear, else an error wrapping
// ErrFaulted and the first fault.
func (l *Latch) Check() error {
	if f := l.Fault(); f != nil {
		return fmt.Errorf("%w: %w", ErrFaulted, f)
	}
	return nil
}
