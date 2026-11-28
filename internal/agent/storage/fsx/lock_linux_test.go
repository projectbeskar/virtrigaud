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

package fsx

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

const lockRel = "locks/bindings.lock"

// newLockRoot returns a state-directory stand-in holding locks/bindings.lock.
func newLockRoot(t *testing.T) (*Root, string) {
	t.Helper()
	r, _, dir := newRoot(t)
	require.NoError(t, os.Mkdir(filepath.Join(dir, "locks"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, lockRel), nil, 0o600))
	return r, dir
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	require.Eventually(t, cond, 5*time.Second, 5*time.Millisecond, what)
}

func TestTryByteLockBusyAndRelease(t *testing.T) {
	r, _ := newLockRoot(t)
	a, err := r.TryByteLock(lockRel, 42)
	require.NoError(t, err)
	_, err = r.TryByteLock(lockRel, 42)
	require.ErrorIs(t, err, ErrLockBusy, "a second open file description in this process conflicts")
	b, err := r.TryByteLock(lockRel, 43)
	require.NoError(t, err, "another byte does not conflict")
	b.Release()
	a.Release()
	a.Release() // idempotent
	c, err := r.TryByteLock(lockRel, 42)
	require.NoError(t, err)
	c.Release()
}

func TestAcquireByteLockSerialisesGoroutines(t *testing.T) {
	r, _ := newLockRoot(t)
	ctx := context.Background()
	a, err := r.AcquireByteLock(ctx, lockRel, 7)
	require.NoError(t, err)

	got := make(chan *ByteLock, 1)
	go func() {
		b, err := r.AcquireByteLock(ctx, lockRel, 7)
		if err == nil {
			got <- b
		}
	}()
	select {
	case <-got:
		t.Fatal("two goroutines of one process held the same binding lock")
	case <-time.After(150 * time.Millisecond):
	}
	a.Release()
	select {
	case b := <-got:
		b.Release()
	case <-time.After(5 * time.Second):
		t.Fatal("the waiter never got the lock after release")
	}
}

func TestAcquireByteLockCancelledWaiterLeavesNoLock(t *testing.T) {
	r, _ := newLockRoot(t)
	a, err := r.AcquireByteLock(context.Background(), lockRel, 11)
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err = r.AcquireByteLock(ctx, lockRel, 11)
	require.ErrorIs(t, err, context.DeadlineExceeded)

	a.Release()
	// The abandoned waiter takes the lock the moment the holder leaves and
	// closes its fd at once; the lock must come free again.
	eventually(t, "abandoned waiter releases the lock", func() bool {
		l, err := r.TryByteLock(lockRel, 11)
		if err != nil {
			return false
		}
		l.Release()
		return true
	})
	_, err = r.AcquireByteLock(ctx, lockRel, 12)
	require.ErrorIs(t, err, context.DeadlineExceeded, "an expired context never starts a wait")
}

func TestLockFileReplacementIsRefused(t *testing.T) {
	r, dir := newLockRoot(t)
	fd, st, err := r.openLockFile(lockRel)
	require.NoError(t, err)
	defer func() { _ = unix.Close(fd) }()

	// Replace the lock file under the opened fd.
	require.NoError(t, os.WriteFile(filepath.Join(dir, "locks", "new"), nil, 0o600))
	require.NoError(t, os.Rename(filepath.Join(dir, "locks", "new"), filepath.Join(dir, lockRel)))
	_, err = r.sameInode(fd, lockRel, &st)
	require.ErrorIs(t, err, ErrLockReplaced)

	// A fresh acquisition opens the replacement and works.
	l, err := r.TryByteLock(lockRel, 1)
	require.NoError(t, err)
	l.Release()
}

func TestLockFileSymlinkAndMissingRefused(t *testing.T) {
	r, dir := newLockRoot(t)
	require.NoError(t, os.Symlink("bindings.lock", filepath.Join(dir, "locks", "ln")))
	_, err := r.TryByteLock("locks/ln", 1)
	require.ErrorIs(t, err, ErrEscape)
	_, err = r.TryByteLock("locks/absent", 1)
	require.ErrorIs(t, err, unix.ENOENT, "the lock file is never created by an acquisition")
	_, err = os.Stat(filepath.Join(dir, "locks", "absent"))
	require.True(t, os.IsNotExist(err))
}

func TestLockerOrdersDedupesAndDoesNotDeadlock(t *testing.T) {
	r, _ := newLockRoot(t)
	lk := NewLocker(r, lockRel, NewSemaphore(8))
	ctx := context.Background()

	h, err := lk.Lock(ctx, 9, 3, 9, 3)
	require.NoError(t, err, "a collision yields one lock, not a self-deadlock")
	assert.Equal(t, []int64{3, 9}, h.Offsets())
	h.Release()
	h.Release()

	// Opposite request orders over the same pair must both finish.
	var wg sync.WaitGroup
	for _, order := range [][]int64{{1, 2}, {2, 1}, {1, 2}, {2, 1}} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 25; i++ {
				h, err := lk.Lock(ctx, order...)
				if !assert.NoError(t, err) {
					return
				}
				h.Release()
			}
		}()
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("multi-lock deadlocked")
	}
}

func TestLockerSemaphoreBoundsWaitersAndFailureReleases(t *testing.T) {
	r, _ := newLockRoot(t)
	sem := NewSemaphore(1)
	lk := NewLocker(r, lockRel, sem)
	h, err := lk.Lock(context.Background(), 5)
	require.NoError(t, err)
	assert.Equal(t, 1, sem.InUse())

	short, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	_, err = lk.Lock(short, 6)
	require.ErrorIs(t, err, context.DeadlineExceeded, "no slot, so no lock wait")
	assert.Equal(t, 1, sem.InUse())
	h.Release()
	assert.Equal(t, 0, sem.InUse())

	// A byte-lock wait that is cancelled leaves a helper parked in the
	// kernel on an OS thread. The slot stays taken until that helper is done.
	held, err := r.TryByteLock(lockRel, 20)
	require.NoError(t, err)
	short2, cancel2 := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel2()
	_, err = lk.Lock(short2, 19, 20)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Equal(t, 1, sem.InUse(), "an abandoned waiter still holds its slot")
	held.Release()
	eventually(t, "abandoned waiter done, slot returned", func() bool { return sem.InUse() == 0 })
	eventually(t, "partial locks released", func() bool {
		h, err := lk.Lock(context.Background(), 19, 20)
		if err != nil {
			return false
		}
		h.Release()
		return true
	})
}

func TestPinAndProbe(t *testing.T) {
	r, _, _ := newRoot(t)
	a, err := r.CreateFile("disk", 0o600)
	require.NoError(t, err)
	defer func() { _ = a.Close() }()
	b, err := r.OpenFile("disk", unix.O_RDWR)
	require.NoError(t, err)
	defer func() { _ = b.Close() }()
	ro, err := r.OpenFile("disk", unix.O_RDONLY)
	require.NoError(t, err)
	defer func() { _ = ro.Close() }()

	held, err := b.Probe()
	require.NoError(t, err)
	assert.False(t, held)

	require.NoError(t, a.Pin())
	held, err = b.Probe()
	require.NoError(t, err)
	assert.True(t, held, "another open file description sees the pin")
	held, err = a.Probe()
	require.NoError(t, err)
	assert.False(t, held, "a lock held through the probing handle itself is not reported")
	require.ErrorIs(t, b.Pin(), ErrLockBusy)
	held, err = ro.Probe()
	require.NoError(t, err)
	assert.True(t, held, "probing needs no write access")

	require.NoError(t, a.Unpin())
	held, err = b.Probe()
	require.NoError(t, err)
	assert.False(t, held)

	// Closing the pinning handle drops the pin.
	require.NoError(t, a.Pin())
	require.NoError(t, a.Close())
	held, err = b.Probe()
	require.NoError(t, err)
	assert.False(t, held)

	require.Error(t, ro.Pin(), "a write pin needs a writable fd")
}

func TestPinSeesReadLockFromAnotherDescription(t *testing.T) {
	// Cloud Hypervisor takes a shared read lock on a read-only disk; the
	// write pin and the probe must both see it.
	r, _, _ := newRoot(t)
	a, err := r.CreateFile("seed", 0o600)
	require.NoError(t, err)
	defer func() { _ = a.Close() }()
	vmm, err := r.OpenFile("seed", unix.O_RDONLY)
	require.NoError(t, err)
	defer func() { _ = vmm.Close() }()
	vfd, done, err := vmm.use()
	require.NoError(t, err)
	defer done()
	rd := unix.Flock_t{Type: unix.F_RDLCK, Whence: 0, Start: 0, Len: 0}
	require.NoError(t, unix.FcntlFlock(uintptr(vfd), unix.F_OFD_SETLK, &rd))

	require.ErrorIs(t, a.Pin(), ErrLockBusy)
	held, err := a.Probe()
	require.NoError(t, err)
	assert.True(t, held)
}

func TestCancelledLocksAreBoundedBySemaphore(t *testing.T) {
	r, _ := newLockRoot(t)
	const size = 2
	sem := NewSemaphore(size)
	lk := NewLocker(r, lockRel, sem)
	held, err := r.TryByteLock(lockRel, 77)
	require.NoError(t, err)

	before := runtime.NumGoroutine()
	for i := 0; i < 50; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
		_, err := lk.Lock(ctx, 77)
		cancel()
		require.ErrorIs(t, err, context.DeadlineExceeded)
	}
	assert.Equal(t, size, sem.InUse(), "abandoned waiters count as in use")
	// Each abandoned wait costs two goroutines (the blocked call and its
	// closer); only `size` of them can exist however many retries happen.
	assert.LessOrEqual(t, runtime.NumGoroutine()-before, 2*size+2, "parked waiters stay bounded")

	held.Release()
	eventually(t, "all abandoned waiters finished", func() bool { return sem.InUse() == 0 })
	h, err := lk.Lock(context.Background(), 77)
	require.NoError(t, err, "no lock is left held by an abandoned waiter")
	h.Release()
}
