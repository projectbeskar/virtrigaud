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
	"context"
	"errors"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/projectbeskar/virtrigaud/internal/agent/executor"
	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/journal/journalpb"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/fsx"
)

// The transaction that records the publish reads the owning operation: one
// that stopped executing meanwhile gets no publish; its staging is removed
// (guard storage-publish-owner-check).
func TestCreatePublishNeedsRunnableOwner(t *testing.T) {
	x := newBx(t)
	s := x.spec(4096)
	ref, finish := x.runnable()
	x.h.beforePublishing = finish
	x.open()
	err := x.m.PrepareBinding(context.Background(), ref, s)
	require.ErrorIs(t, err, executor.ErrNotPerformed)
	assert.Equal(t, ReasonOpNotRunnable, ReasonOf(err))
	assert.Empty(t, x.names("staging"))
	_, ok := x.binding(s.VMUID, s.BindingID)
	assert.False(t, ok)
	op, _ := x.op(ref)
	assert.Equal(t, pb.StorageSubStep_STORAGE_SUB_STEP_NOT_PERFORMED, op.GetSubStep())
}

// A tombstone written while the create prepared its staging refuses the
// publish in the same transaction (guard storage-tombstone-recheck).
func TestCreatePublishRechecksTombstone(t *testing.T) {
	x := newBx(t)
	s := x.spec(4096)
	x.h.beforePublishing = func() { x.tombstone(s.VMUID, s.BindingID) }
	x.open()
	_, err := x.create(s)
	require.ErrorIs(t, err, executor.ErrNotPerformed)
	assert.Equal(t, ReasonBindingTombstoned, ReasonOf(err))
	assert.Empty(t, x.names("staging"))
	assert.NoDirExists(t, x.bindingDir(s))
}

// While a create waits for the image cache it holds neither its slot nor
// its binding lock; afterwards it checks again that its operation runs and
// its binding is not tombstoned, before it creates anything (guard
// storage-recheck-after-wait).
func TestCreateWaitReleasesAndRechecks(t *testing.T) {
	x := newBx(t)
	s := x.spec(4096)
	off, err := fsx.BindingLockOffset(s.VMUID, s.BindingID)
	require.NoError(t, err)
	var lockedDuringWait bool
	x.images.wait = func() {
		bl, err := x.locks.TryByteLock(DefaultLockFile, off)
		if err == nil {
			lockedDuringWait = true
			bl.Release()
		}
		x.tombstone(s.VMUID, s.BindingID)
	}
	x.resetEvents()
	_, err = x.create(s)
	require.ErrorIs(t, err, executor.ErrNotPerformed)
	assert.Equal(t, ReasonBindingTombstoned, ReasonOf(err))
	assert.True(t, lockedDuringWait, "the binding lock is free while the create waits")
	assert.Equal(t, -1, index(x.trace(), "fs:mkdirat:"), "nothing is created after the re-check")
}

// An fsync fault holds the create (the pool is latched and the fault
// recorded), never discards it: the step is in doubt and inspected unknown
// (guard storage-fsync-latch).
func TestCreateFsyncFaultHolds(t *testing.T) {
	x := newBx(t)
	x.h.failSync = map[guard.Name]error{guard.StorageSyncDisk: errors.New("EIO")}
	x.open()
	s := x.spec(4096)
	ref, err := x.create(s)
	require.ErrorIs(t, err, ErrInDoubt)
	require.NotErrorIs(t, err, executor.ErrNotPerformed)
	assert.Equal(t, string(HoldFsyncError), ReasonOf(err))
	assert.Equal(t, 1, x.pools.Faults())
	op, _ := x.op(ref)
	assert.Equal(t, pb.StorageSubStep_STORAGE_SUB_STEP_HOLD, op.GetSubStep())
	ev, err := x.m.ResolvePrepare(context.Background(), ref)
	require.NoError(t, err)
	assert.Equal(t, executor.EvidenceUnknown, ev)
	assert.Len(t, x.names("staging"), 1, "the held staging stays, explained by its record")
}

// A deadline before the publish ends the step synchronously: the helpers
// are killed first, the staging is removed and fsynced, the step is not
// performed, and nothing keeps running (guard storage-helper-kill-first).
func TestCreateDeadlineDiscardsSynchronously(t *testing.T) {
	x := newBx(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	x.images.after = cancel
	s := x.spec(1 << 20)
	ref, _ := x.runnable()
	before := runtime.NumGoroutine()
	fds := openFDs(t)
	x.resetEvents()
	err := x.m.PrepareBinding(ctx, ref, s)
	require.ErrorIs(t, err, executor.ErrNotPerformed)
	assert.Equal(t, ReasonDeadline, ReasonOf(err))
	assert.Empty(t, x.names("staging"))
	tr := x.trace()
	kill, rm := index(tr, "fence:kill-helpers"), index(tr, "fs:rmtree:staging/")
	require.GreaterOrEqual(t, kill, 0, strings.Join(tr, "\n"))
	assert.Less(t, kill, rm, "helpers are killed before the staging is removed")
	requireOrder(t, tr, []string{"fs:rmtree:staging/", "sync:storage-sync-discard", "commit:not-performed"})
	assert.LessOrEqual(t, runtime.NumGoroutine(), before+1, "no goroutine is left running")
	assert.Equal(t, fds, openFDs(t), "no descriptor is left open")
	op, _ := x.op(ref)
	assert.Equal(t, pb.StorageSubStep_STORAGE_SUB_STEP_NOT_PERFORMED, op.GetSubStep())
}

// openFDs counts the process's open descriptors.
func openFDs(t *testing.T) int {
	t.Helper()
	es, err := os.ReadDir("/proc/self/fd")
	require.NoError(t, err)
	return len(es)
}

// Two operations on one binding in one process are serialised by the
// binding lock (one open file description per acquisition): a delete waits
// while a create holds the lock (guard storage-binding-lock).
func TestBindingLockSerialises(t *testing.T) {
	x := newBx(t)
	s := x.spec(4096)
	x.images.hit = true
	release := make(chan struct{})
	entered := make(chan struct{})
	x.h.afterIntent = func() {
		close(entered)
		<-release
	}
	x.open()
	ref, _ := x.runnable()
	res := make(chan error, 1)
	go func() { res <- x.m.PrepareBinding(context.Background(), ref, s) }()
	<-entered
	verified := make(chan struct{})
	dref, _ := x.runnable()
	go func() {
		_ = x.m.DeleteBinding(context.Background(), dref, s.VMUID, s.BindingID)
		close(verified)
	}()
	select {
	case <-verified:
		t.Fatal("a delete ran while the create held the binding lock")
	case <-time.After(200 * time.Millisecond):
	}
	close(release)
	require.NoError(t, <-res)
	select {
	case <-verified:
	case <-time.After(5 * time.Second):
		t.Fatal("the delete never ran")
	}
}
