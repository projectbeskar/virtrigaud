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
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"sort"
)

// BindingLockOffset returns the byte offset of a binding's lock in the
// shared lock file: the first 60 bits of SHA-256(vm_uid || binding_id),
// big-endian. bindingID must be exactly 16 bytes, which also keeps the
// concatenation unambiguous.
func BindingLockOffset(vmUID string, bindingID []byte) (int64, error) {
	if len(bindingID) != 16 {
		return 0, fmt.Errorf("binding id must be 16 bytes, have %d", len(bindingID))
	}
	h := sha256.New()
	h.Write([]byte(vmUID))
	h.Write(bindingID)
	sum := h.Sum(nil)
	return int64(binary.BigEndian.Uint64(sum[:8]) >> 4), nil
}

// Semaphore bounds the number of concurrent storage operations (and so the
// threads parked in blocking lock calls). The zero value is unusable; use
// NewSemaphore.
type Semaphore struct {
	slots chan struct{}
}

// NewSemaphore returns a semaphore admitting n concurrent holders. n < 1 is
// treated as 1.
func NewSemaphore(n int) *Semaphore {
	if n < 1 {
		n = 1
	}
	return &Semaphore{slots: make(chan struct{}, n)}
}

// Acquire takes a slot, waiting until one is free or ctx is done.
func (s *Semaphore) Acquire(ctx context.Context) error {
	select {
	case s.slots <- struct{}{}:
		return nil
	default:
	}
	select {
	case s.slots <- struct{}{}:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("acquire storage slot: %w", ctx.Err())
	}
}

// Release returns a slot taken by Acquire. A release without a matching
// acquire is ignored.
func (s *Semaphore) Release() {
	select {
	case <-s.slots:
	default:
	}
}

// InUse reports the number of slots currently held.
func (s *Semaphore) InUse() int { return len(s.slots) }

// SortDedupeOffsets returns offs in ascending order with duplicates removed.
// Acquiring byte locks in this order, and once per distinct offset, is what
// keeps multi-binding operations deadlock free: OFD locks have no deadlock
// detection, and a hash collision must yield one lock, not a self-deadlock.
func SortDedupeOffsets(offs []int64) []int64 {
	out := append([]int64(nil), offs...)
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	n := 0
	for i, o := range out {
		if i == 0 || o != out[n-1] {
			out[n] = o
			n++
		}
	}
	return out[:n]
}
