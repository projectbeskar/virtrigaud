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
	"errors"
	"fmt"
	"sync"

	"golang.org/x/sys/unix"
)

// ByteLock is an OFD write lock on one byte of a lock file. It owns its own
// open file description: the lock is released by closing the fd, so two
// goroutines never share one (OFD locks belong to the open file description
// and would not exclude each other through a shared fd).
type ByteLock struct {
	once sync.Once
	fd   int
	off  int64
}

// Offset returns the locked byte offset.
func (l *ByteLock) Offset() int64 { return l.off }

// Release drops the lock by closing its fd. It is idempotent.
func (l *ByteLock) Release() {
	l.once.Do(func() { _ = unix.Close(l.fd) })
}

// openLockFile opens the existing lock file rel afresh (never creating it)
// and checks that the inode opened is the inode currently at that path: a
// second, independent resolution is compared by device and inode, and a
// mismatch is ErrLockReplaced. The fd is closed on every error.
func (r *Root) openLockFile(rel string) (int, unix.Stat_t, error) {
	fd, err := r.openAtRoot(rel, unix.O_RDWR, 0)
	if err != nil {
		return -1, unix.Stat_t{}, fmt.Errorf("open lock file %q: %w", rel, err)
	}
	st, err := r.sameInode(fd, rel, nil)
	if err != nil {
		_ = unix.Close(fd)
		return -1, unix.Stat_t{}, err
	}
	return fd, st, nil
}

// sameInode fstats fd and resolves rel again with O_PATH, requiring the same
// device and inode; want, when non-nil, is a previous fstat to compare with.
func (r *Root) sameInode(fd int, rel string, want *unix.Stat_t) (unix.Stat_t, error) {
	var a, b unix.Stat_t
	if err := unix.Fstat(fd, &a); err != nil {
		return a, fmt.Errorf("fstat lock file %q: %w", rel, err)
	}
	if a.Mode&unix.S_IFMT != unix.S_IFREG {
		return a, fmt.Errorf("%w: lock file %q", ErrNotRegular, rel)
	}
	pfd, err := r.openAtRoot(rel, unix.O_PATH, 0)
	if err != nil {
		return a, fmt.Errorf("re-resolve lock file %q: %w", rel, err)
	}
	defer func() { _ = unix.Close(pfd) }()
	if err := unix.Fstat(pfd, &b); err != nil {
		return a, fmt.Errorf("fstat lock file %q: %w", rel, err)
	}
	if a.Dev != b.Dev || a.Ino != b.Ino || (want != nil && (want.Dev != a.Dev || want.Ino != a.Ino)) {
		return a, fmt.Errorf("%w: %q", ErrLockReplaced, rel)
	}
	return a, nil
}

func flockAt(off int64) *unix.Flock_t {
	return &unix.Flock_t{Type: unix.F_WRLCK, Whence: 0, Start: off, Len: 1}
}

// TryByteLock opens the lock file rel afresh, checks its inode and takes the
// write lock on byte off without waiting (F_OFD_SETLK). A conflicting
// holder yields ErrLockBusy.
func (r *Root) TryByteLock(rel string, off int64) (*ByteLock, error) {
	fd, st, err := r.openLockFile(rel)
	if err != nil {
		return nil, err
	}
	r.note("fcntl-ofd-setlk", "")
	if err := unix.FcntlFlock(uintptr(fd), unix.F_OFD_SETLK, flockAt(off)); err != nil {
		_ = unix.Close(fd)
		return nil, lockErr(err, rel)
	}
	return r.finishLock(fd, rel, off, &st)
}

// AcquireByteLock opens the lock file rel afresh, checks its inode and
// takes the write lock on byte off, waiting in F_OFD_SETLKW until it is
// granted or ctx is done. A blocked wait cannot be interrupted in the
// kernel: when ctx ends first, the waiter is abandoned and a helper
// goroutine, parked in the kernel on an OS thread, closes the fd the moment
// the kernel returns (it ends when the current holder releases), so the lock
// is never left held. Those helpers are bounded only by the Semaphore of a
// Locker, which keeps its slot until the helper is done; call this directly
// only when the number of waiters is bounded some other way.
func (r *Root) AcquireByteLock(ctx context.Context, rel string, off int64) (*ByteLock, error) {
	bl, _, err := r.acquireByteLock(ctx, rel, off, nil)
	return bl, err
}

// acquireByteLock is AcquireByteLock with a hand-off: when the wait is
// abandoned and onAbandonDone is non-nil, handedOff is true and the helper
// calls onAbandonDone after it has closed the fd.
func (r *Root) acquireByteLock(ctx context.Context, rel string, off int64, onAbandonDone func()) (bl *ByteLock, handedOff bool, err error) {
	if err := ctx.Err(); err != nil {
		return nil, false, fmt.Errorf("lock %q: %w", rel, err)
	}
	fd, st, err := r.openLockFile(rel)
	if err != nil {
		return nil, false, err
	}
	r.note("fcntl-ofd-setlkw", "")
	res := make(chan error, 1)
	go func() { res <- unix.FcntlFlock(uintptr(fd), unix.F_OFD_SETLKW, flockAt(off)) }()
	select {
	case err := <-res:
		if err != nil {
			_ = unix.Close(fd)
			return nil, false, lockErr(err, rel)
		}
	case <-ctx.Done():
		go func() {
			<-res
			_ = unix.Close(fd)
			if onAbandonDone != nil {
				onAbandonDone()
			}
		}()
		return nil, onAbandonDone != nil, fmt.Errorf("lock %q: %w", rel, ctx.Err())
	}
	bl, err = r.finishLock(fd, rel, off, &st)
	return bl, false, err
}

// finishLock re-checks the inode after the lock is held, which closes the
// window between the first check and the lock.
func (r *Root) finishLock(fd int, rel string, off int64, st *unix.Stat_t) (*ByteLock, error) {
	if _, err := r.sameInode(fd, rel, st); err != nil {
		_ = unix.Close(fd)
		return nil, err
	}
	return &ByteLock{fd: fd, off: off}, nil
}

func lockErr(err error, rel string) error {
	if errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.EACCES) {
		return fmt.Errorf("%w: %q", ErrLockBusy, rel)
	}
	return fmt.Errorf("lock %q: %w", rel, err)
}

// Locker takes binding locks: an optional semaphore slot first, then the
// byte locks in ascending offset order, each on its own freshly opened fd.
type Locker struct {
	root *Root
	rel  string
	sem  *Semaphore
}

// NewLocker returns a Locker for the lock file rel under root. sem, when
// non-nil, is acquired before any byte lock.
func NewLocker(root *Root, rel string, sem *Semaphore) *Locker {
	return &Locker{root: root, rel: rel, sem: sem}
}

// Held is a set of locks taken together.
type Held struct {
	once  sync.Once
	locks []*ByteLock
	sem   *Semaphore
}

// Offsets returns the locked offsets, ascending.
func (h *Held) Offsets() []int64 {
	out := make([]int64, len(h.locks))
	for i, l := range h.locks {
		out[i] = l.off
	}
	return out
}

// Release drops the byte locks in reverse order and then the semaphore
// slot. It is idempotent.
func (h *Held) Release() {
	h.once.Do(func() {
		h.releaseLocks()
		if h.sem != nil {
			h.sem.Release()
		}
	})
}

func (h *Held) releaseLocks() {
	for i := len(h.locks) - 1; i >= 0; i-- {
		h.locks[i].Release()
	}
	h.locks = nil
}

// Lock takes the semaphore slot and then the byte locks for offsets in
// ascending order, once per distinct offset, so a hash collision yields one
// lock and no self-deadlock (OFD locks have no deadlock detection). On any
// error everything taken is released.
func (l *Locker) Lock(ctx context.Context, offsets ...int64) (*Held, error) {
	if l.sem != nil {
		if err := l.sem.Acquire(ctx); err != nil {
			return nil, err
		}
	}
	h := &Held{sem: l.sem}
	for _, off := range SortDedupeOffsets(offsets) {
		var onDone func()
		if l.sem != nil {
			onDone = l.sem.Release
		}
		bl, handedOff, err := l.root.acquireByteLock(ctx, l.rel, off, onDone)
		if err != nil {
			// An abandoned waiter still occupies an OS thread in the
			// kernel: its slot is released by the helper, not here.
			h.releaseLocks()
			if l.sem != nil && !handedOff {
				l.sem.Release()
			}
			return nil, err
		}
		h.locks = append(h.locks, bl)
	}
	return h, nil
}

// Pin takes the disk pin: an F_OFD_SETLK write lock on the whole file
// (l_start 0, l_len 0) on this fd, which must be open for writing. It is
// held until Unpin or Close, across every rename or unlink of the inode and
// across an offline ftruncate. ErrLockBusy means another open file
// description, such as a running VMM, holds a lock on the inode.
func (f *File) Pin() error {
	fd, done, err := f.use()
	if err != nil {
		return err
	}
	defer done()
	f.r.note("fcntl-ofd-setlk", "")
	lk := unix.Flock_t{Type: unix.F_WRLCK, Whence: 0, Start: 0, Len: 0}
	if err := unix.FcntlFlock(uintptr(fd), unix.F_OFD_SETLK, &lk); err != nil {
		return lockErr(err, f.rel)
	}
	return nil
}

// Unpin releases the pin taken with Pin.
func (f *File) Unpin() error {
	fd, done, err := f.use()
	if err != nil {
		return err
	}
	defer done()
	f.r.note("fcntl-ofd-setlk", "")
	lk := unix.Flock_t{Type: unix.F_UNLCK, Whence: 0, Start: 0, Len: 0}
	if err := unix.FcntlFlock(uintptr(fd), unix.F_OFD_SETLK, &lk); err != nil {
		return fmt.Errorf("unpin %q: %w", f.rel, err)
	}
	return nil
}

// Probe asks with F_OFD_GETLK whether any other open file description
// holds a lock on the whole file, read or write, and reports it. It is the
// only lock probe: flock is blind to Cloud Hypervisor's fcntl locks. A lock
// held through this same handle is not reported.
func (f *File) Probe() (held bool, err error) {
	fd, done, err := f.use()
	if err != nil {
		return false, err
	}
	defer done()
	f.r.note("fcntl-ofd-getlk", "")
	lk := unix.Flock_t{Type: unix.F_WRLCK, Whence: 0, Start: 0, Len: 0}
	if err := unix.FcntlFlock(uintptr(fd), unix.F_OFD_GETLK, &lk); err != nil {
		return false, fmt.Errorf("probe lock of %q: %w", f.rel, err)
	}
	return lk.Type != unix.F_UNLCK, nil
}
