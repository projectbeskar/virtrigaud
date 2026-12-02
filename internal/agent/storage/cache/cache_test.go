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

package cache

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/journal/journalpb"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage"
)

func readAll(t *testing.T, img *Image) []byte {
	t.Helper()
	b := make([]byte, img.Size)
	n, err := img.File.ReadAt(b, 0)
	require.NoError(t, err)
	return b[:n]
}

// A miss downloads, verifies and publishes the image, in the write-ahead
// order with every durability point; a second request is a verified hit.
func TestPublishAndHit(t *testing.T) {
	x := newCx(t)
	img := testImage()
	x.serve("/img/a.raw", img)
	r := x.req("/img/a.raw", img)
	got := x.mustAcquire(r)
	assert.Equal(t, img, readAll(t, got))
	assert.Equal(t, uint64(len(img)), got.Size)
	require.NoError(t, got.Close())

	pubs := x.opsOf(pb.StorageOpKind_STORAGE_OP_KIND_CACHE_PUBLISH)
	require.Len(t, pubs, 1)
	op := pubs[0]
	assert.Equal(t, pb.StorageSubStep_STORAGE_SUB_STEP_DONE, op.GetSubStep())
	urlSum := sha256.Sum256([]byte(r.URL))
	assert.Equal(t, urlSum[:], op.GetUrlSha256(), "the URL's digest is recorded, never the URL")
	op32 := opName(op.GetOpId())
	rec, ok := x.cacheEntry(r)
	require.True(t, ok)
	assert.Equal(t, pb.StorageCacheState_STORAGE_CACHE_STATE_PUBLISHED, rec.GetState())
	assert.Equal(t, r.Digest[:], rec.GetRawSha256())
	assert.Equal(t, stampPrefix+op32, rec.GetFile().GetStamp())

	name := entryName(r.Digest[:], FormatRaw)
	fi, err := os.Stat(x.path(dirSha256, name, imageName))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o400), fi.Mode().Perm())
	stamp := make([]byte, 64)
	n, err := unix.Getxattr(x.path(dirSha256, name, imageName), StampXattr, stamp)
	require.NoError(t, err)
	assert.Equal(t, stampPrefix+op32, string(stamp[:n]))
	assert.Empty(t, x.names(dirTmp))

	requireOrder(t, x.trace(), []string{
		"commit:publish-intent",
		"fs:mkdirat:" + op32,
		"sync:" + string(guard.CacheSyncTmpMkdir),
		"fs:renameat2:" + partName,
		"sync:" + string(guard.CacheSyncImage),
		"sync:" + string(guard.CacheSyncTmpOp),
		"commit:publish-publishing",
		"fs:renameat2:" + op32,
		"sync:" + string(guard.CacheSyncSha256Publish),
		"sync:" + string(guard.CacheSyncTmpPublish),
		"commit:publish-done",
	})
	assert.True(t, x.hasAudit(evPublished))

	again := x.mustAcquire(r)
	assert.Equal(t, img, readAll(t, again))
	require.NoError(t, again.Close())
	assert.Equal(t, 1, x.hitCount("/img/a.raw"), "the second request is a hit")
	assert.True(t, x.hasAudit(evHit))
}

// Concurrent requesters of one image share one download.
func TestConcurrentRequestersShareOneDownload(t *testing.T) {
	x := newCx(t)
	img := testImage()
	g := x.serveGated("/img/a.raw", img)
	var waiting sync.WaitGroup
	waiting.Add(3)
	x.h.waiting = waiting.Done
	x.open()
	r := x.req("/img/a.raw", img)
	var wg sync.WaitGroup
	errs := make(chan error, 3)
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got, err := x.acquire(r)
			if err == nil {
				_ = got.Close()
			}
			errs <- err
		}()
	}
	waiting.Wait()
	close(g.open)
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	assert.Equal(t, int32(1), g.n.Load(), "one download")
}

// slotWaiter holds a one-slot semaphore and a binding mutex, like a disk
// preparation step.
type slotWaiter struct {
	slot      chan struct{}
	lock      *sync.Mutex
	released  int
	reacquire int
}

func (w *slotWaiter) take(ctx context.Context) error {
	select {
	case w.slot <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	if !w.lock.TryLock() {
		<-w.slot
		return errors.New("binding lock busy")
	}
	return nil
}

func (w *slotWaiter) Release() {
	w.released++
	w.lock.Unlock()
	<-w.slot
}

func (w *slotWaiter) Reacquire(ctx context.Context) error {
	w.reacquire++
	return w.take(ctx)
}

// A requester waiting for a download holds neither its slot nor its binding
// lock: another storage operation (a delete, say) runs meanwhile.
func TestWaiterReleasesSlotAndLock(t *testing.T) {
	x := newCx(t)
	img := testImage()
	g := x.serveGated("/img/a.raw", img)
	waitingCh := make(chan struct{}, 1)
	x.h.waiting = func() { waitingCh <- struct{}{} }
	x.open()
	slot := make(chan struct{}, 1)
	var lock sync.Mutex
	w := &slotWaiter{slot: slot, lock: &lock}
	require.NoError(t, w.take(context.Background()))
	done := make(chan error, 1)
	go func() {
		got, err := x.c.Acquire(context.Background(), x.req("/img/a.raw", img), w)
		if err == nil {
			_ = got.Close()
		}
		done <- err
	}()
	<-waitingCh
	other := &slotWaiter{slot: slot, lock: &lock}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	require.NoError(t, other.take(ctx), "another operation takes the slot and the lock while the requester waits")
	other.Release()
	close(g.open)
	require.NoError(t, <-done)
	assert.Equal(t, 1, w.released)
	assert.Equal(t, 1, w.reacquire)
	assert.False(t, lock.TryLock(), "the requester holds its lock again")
}

// A requester's deadline never stops the download another requester waits
// for.
func TestRequesterDeadlineDoesNotStopDownload(t *testing.T) {
	x := newCx(t)
	img := testImage()
	g := x.serveGated("/img/a.raw", img)
	var waiting sync.WaitGroup
	waiting.Add(2)
	x.h.waiting = waiting.Done
	x.open()
	r := x.req("/img/a.raw", img)
	ctxA, cancelA := context.WithCancel(context.Background())
	doneA := make(chan error, 1)
	go func() { _, err := x.c.Acquire(ctxA, r, nil); doneA <- err }()
	doneB := make(chan error, 1)
	go func() {
		got, err := x.acquire(r)
		if err == nil {
			_ = got.Close()
		}
		doneB <- err
	}()
	waiting.Wait()
	cancelA()
	requireReason(t, <-doneA, ReasonDeadline, "")
	close(g.open)
	require.NoError(t, <-doneB)
}

// A download nobody waits for any more is abandoned after the grace
// period: its scratch is removed and it ends not performed.
func TestAbandonedDownload(t *testing.T) {
	x := newCx(t)
	img := testImage()
	g := x.serveGated("/img/a.raw", img)
	waitingCh := make(chan struct{}, 1)
	x.h.waiting = func() { waitingCh <- struct{}{} }
	x.o.AbandonGrace = 50 * time.Millisecond
	x.open()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { _, err := x.c.Acquire(ctx, x.req("/img/a.raw", img), nil); done <- err }()
	<-waitingCh
	<-g.started
	cancel()
	requireReason(t, <-done, ReasonDeadline, "")
	select {
	case <-g.ended:
	case <-time.After(5 * time.Second):
		t.Fatal("the abandoned download is still running")
	}
	require.Eventually(t, func() bool {
		ops := x.opsOf(pb.StorageOpKind_STORAGE_OP_KIND_CACHE_PUBLISH)
		return len(ops) == 1 && ops[0].GetSubStep() == pb.StorageSubStep_STORAGE_SUB_STEP_NOT_PERFORMED
	}, 5*time.Second, 10*time.Millisecond)
	assert.Equal(t, npAbandoned, x.opsOf(pb.StorageOpKind_STORAGE_OP_KIND_CACHE_PUBLISH)[0].GetHoldReason())
	assert.Empty(t, x.names(dirTmp))
}

// A download that has a waiter again when the grace period ends is not
// abandoned.
func TestAbandonOnlyWithoutWaiter(t *testing.T) {
	x := newCx(t)
	img := testImage()
	g := x.serveGated("/img/a.raw", img)
	waitingCh := make(chan struct{}, 2)
	x.h.waiting = func() { waitingCh <- struct{}{} }
	checked := make(chan struct{}, 4)
	x.h.abandonChecked = func(bool) { checked <- struct{}{} }
	x.o.AbandonGrace = 300 * time.Millisecond
	x.open()
	r := x.req("/img/a.raw", img)
	ctx, cancel := context.WithCancel(context.Background())
	doneA := make(chan error, 1)
	go func() { _, err := x.c.Acquire(ctx, r, nil); doneA <- err }()
	<-waitingCh
	cancel()
	requireReason(t, <-doneA, ReasonDeadline, "")
	doneB := make(chan error, 1)
	go func() {
		got, err := x.acquire(r)
		if err == nil {
			_ = got.Close()
		}
		doneB <- err
	}()
	<-waitingCh
	<-checked
	close(g.open)
	require.NoError(t, <-doneB)
}

// Downloads per pool are bounded by the fetch limit.
func TestFetchLimit(t *testing.T) {
	x := newCx(t)
	a, b := imageN(1), imageN(2)
	ga := x.serveGated("/img/a.raw", a)
	gb := x.serveGated("/img/b.raw", b)
	x.o.FetchLimit = 1
	x.open()
	doneA := make(chan error, 1)
	go func() {
		got, err := x.acquire(x.req("/img/a.raw", a))
		if err == nil {
			_ = got.Close()
		}
		doneA <- err
	}()
	<-ga.started
	doneB := make(chan error, 1)
	go func() {
		got, err := x.acquire(x.req("/img/b.raw", b))
		if err == nil {
			_ = got.Close()
		}
		doneB <- err
	}()
	require.Never(t, func() bool { return gb.n.Load() > 0 }, 300*time.Millisecond, 10*time.Millisecond,
		"a second download started beyond the limit")
	close(ga.open)
	require.NoError(t, <-doneA)
	close(gb.open)
	require.NoError(t, <-doneB)
}

// A download reserves its expected size; concurrent downloads cannot all
// pass the free-space check, and a download needs its size plus headroom
// free.
func TestSpaceReservation(t *testing.T) {
	x := newCx(t)
	a, b := imageN(1), imageN(2)
	size := uint64(len(a))
	ga := x.serveGated("/img/a.raw", a)
	x.serve("/img/b.raw", b)
	x.pools.setSpace(size+1024+size/2, 1<<40)
	doneA := make(chan error, 1)
	go func() {
		got, err := x.acquire(x.req("/img/a.raw", a))
		if err == nil {
			_ = got.Close()
		}
		doneA <- err
	}()
	<-ga.started
	require.Eventually(t, func() bool {
		av, err := x.c.Available(testPool)
		return err == nil && av < size
	}, 5*time.Second, 5*time.Millisecond, "the running download reserved its size")
	_, err := x.acquire(x.req("/img/b.raw", b))
	requireReason(t, err, ReasonInsufficientSpace, "")
	close(ga.open)
	require.NoError(t, <-doneA)
	av, err := x.c.Available(testPool)
	require.NoError(t, err)
	assert.Equal(t, size+1024+size/2, av, "the reservation is released")

	x.pools.setSpace(size, 1<<40)
	_, err = x.acquire(x.req("/img/b.raw", b))
	requireReason(t, err, ReasonInsufficientSpace, "")
	assert.Empty(t, x.names(dirTmp))
}

// A digest mismatch removes the scratch and ends the publish not performed
// (definite); nothing is published.
func TestDigestMismatchDiscards(t *testing.T) {
	x := newCx(t)
	img := testImage()
	x.serve("/img/a.raw", img)
	r := x.req("/img/a.raw", img)
	r.Digest = sha256.Sum256([]byte("another image"))
	_, err := x.acquire(r)
	requireReason(t, err, ReasonDigestMismatch, "")
	ops := x.opsOf(pb.StorageOpKind_STORAGE_OP_KIND_CACHE_PUBLISH)
	require.Len(t, ops, 1)
	assert.Equal(t, pb.StorageSubStep_STORAGE_SUB_STEP_NOT_PERFORMED, ops[0].GetSubStep())
	assert.Equal(t, string(ReasonDigestMismatch), ops[0].GetHoldReason())
	_, ok := x.cacheEntry(r)
	assert.False(t, ok)
	assert.Empty(t, x.names(dirTmp))
	requireOrder(t, x.trace(), []string{"commit:publish-intent", "sync:" + string(guard.CacheSyncDiscardTmp), "commit:publish-not-performed"})
}

// A hit is served only from the file the record names, unchanged; anything
// else is quarantined and fetched again.
func TestHitVerification(t *testing.T) {
	cases := map[string]func(t *testing.T, x *cx, file string){
		"size": func(t *testing.T, _ *cx, file string) {
			require.NoError(t, os.Chmod(file, 0o600))
			require.NoError(t, os.Truncate(file, 10))
			require.NoError(t, os.Chmod(file, 0o400))
		},
		"mode":  func(t *testing.T, _ *cx, file string) { require.NoError(t, os.Chmod(file, 0o440)) },
		"stamp": func(t *testing.T, _ *cx, file string) { setStamp(t, file, "cache/other") },
		"inode": func(t *testing.T, _ *cx, file string) {
			b, err := os.ReadFile(file)
			require.NoError(t, err)
			tmp := file + ".new"
			require.NoError(t, os.WriteFile(tmp, b, 0o600))
			v := make([]byte, 128)
			n, err := unix.Getxattr(file, StampXattr, v)
			require.NoError(t, err)
			setStamp(t, tmp, string(v[:n]))
			require.NoError(t, os.Chmod(tmp, 0o400))
			require.NoError(t, os.Rename(tmp, file))
		},
		"links": func(t *testing.T, x *cx, file string) {
			require.NoError(t, os.Link(file, x.path("cache", "extra-link")))
		},
	}
	for name, tamper := range cases {
		t.Run(name, func(t *testing.T) {
			x := newCx(t)
			img := testImage()
			x.serve("/img/a.raw", img)
			r := x.req("/img/a.raw", img)
			require.NoError(t, x.mustAcquire(r).Close())
			tamper(t, x, x.path(dirSha256, entryName(r.Digest[:], FormatRaw), imageName))
			got := x.mustAcquire(r)
			assert.Equal(t, img, readAll(t, got))
			require.NoError(t, got.Close())
			assert.Equal(t, 2, x.hitCount("/img/a.raw"), "the tampered entry is not served")
			assert.True(t, x.hasAudit(evCorrupt))
		})
	}
}

// A directory without a record at the entry's name is moved to the trash
// before the publish rename.
func TestPublishQuarantinesStaleEntry(t *testing.T) {
	x := newCx(t)
	img := testImage()
	x.serve("/img/a.raw", img)
	r := x.req("/img/a.raw", img)
	stale := x.path(dirSha256, entryName(r.Digest[:], FormatRaw))
	require.NoError(t, os.Mkdir(stale, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(stale, imageName), []byte("junk"), 0o400))
	got := x.mustAcquire(r)
	assert.Equal(t, img, readAll(t, got))
	require.NoError(t, got.Close())
	assert.True(t, x.hasAudit(evUnexplained))
	requireOrder(t, x.trace(), []string{"commit:publish-publishing", "sync:" + string(guard.CacheSyncQuarantineSha256),
		"sync:" + string(guard.CacheSyncQuarantineTrash), "sync:" + string(guard.CacheSyncSha256Publish), "commit:publish-done"})
}

// An fsync fault holds the publish and is recorded with the pool layer; the
// fd is never synced again.
func TestFsyncFaultHolds(t *testing.T) {
	x := newCx(t)
	img := testImage()
	x.serve("/img/a.raw", img)
	x.h.failSync = map[guard.Name]error{guard.CacheSyncImage: unix.EIO}
	x.open()
	_, err := x.acquire(x.req("/img/a.raw", img))
	requireReason(t, err, ReasonStorageNotReady, "")
	ops := x.opsOf(pb.StorageOpKind_STORAGE_OP_KIND_CACHE_PUBLISH)
	require.Len(t, ops, 1)
	assert.Equal(t, pb.StorageSubStep_STORAGE_SUB_STEP_HOLD, ops[0].GetSubStep())
	assert.Equal(t, holdFsync, ops[0].GetHoldReason())
	assert.Equal(t, 1, x.pools.faultCount(), "the fault is recorded with the pool")
	assert.NotContains(t, x.trace(), "sync:"+string(guard.CacheSyncTmpOp), "nothing is synced after the fault")
	_, err = x.acquire(x.req("/img/a.raw", img))
	requireReason(t, err, ReasonStorageNotReady, "")

	// After the operator acknowledged the fault, recovery decides the held
	// publish (before its publishing record: discard).
	x.restart()
	ops = x.opsOf(pb.StorageOpKind_STORAGE_OP_KIND_CACHE_PUBLISH)
	assert.Equal(t, pb.StorageSubStep_STORAGE_SUB_STEP_NOT_PERFORMED, ops[0].GetSubStep())
	assert.Empty(t, x.names(dirTmp))
	require.NoError(t, x.mustAcquire(x.req("/img/a.raw", img)).Close())
}

// Requests refused before any download: format, allow-list, pool state.
func TestRequestsRefusedUpFront(t *testing.T) {
	x := newCx(t)
	img := testImage()
	x.serve("/img/a.raw", img)
	r := x.req("/img/a.raw", img)
	q := r
	q.Format = FormatQCOW2
	_, err := x.acquire(q)
	requireReason(t, err, ReasonFormatUnsupported, "")
	q.Format = "vmdk"
	_, err = x.acquire(q)
	requireReason(t, err, ReasonFormatUnsupported, "")
	off := r
	off.URL = x.f.url("/elsewhere/a.raw")
	_, err = x.acquire(off)
	requireReason(t, err, ReasonSourceNotAllowed, SubURL)
	x.pools.setState(false, true)
	_, err = x.acquire(r)
	requireReason(t, err, ReasonStorageNotReady, "")
	assert.Equal(t, 0, x.hitCount("/img/a.raw"))
	assert.Empty(t, x.internalOps())
}

// Least recently used entries are evicted down to the quota, never a pinned
// one (an open image, or one a storage operation's intent names), in the
// write-ahead order.
func TestEvict(t *testing.T) {
	type setup struct{ handleA, intentB bool }
	for name, tc := range map[string]struct {
		s       setup
		evicted int
	}{
		"oldest":       {setup{}, 0},
		"open image":   {setup{handleA: true}, 1},
		"intent named": {setup{handleA: true, intentB: true}, 2},
	} {
		t.Run(name, func(t *testing.T) {
			x := newCx(t)
			var reqs []Request
			for i := 0; i < 3; i++ {
				img := imageN(i)
				p := "/img/" + string(rune('a'+i)) + ".raw"
				x.serve(p, img)
				x.setNow(time.Unix(1_800_000_000+int64(i)*7200, 0))
				r := x.req(p, img)
				require.NoError(t, x.mustAcquire(r).Close())
				reqs = append(reqs, r)
			}
			size := uint64(len(imageN(0)))
			require.NoError(t, update(x.j, func(tx *journal.Tx) error {
				return storage.PutPool(tx, testPool, &pb.StoragePool{PoolUuid: "u-1", CacheQuotaBytes: 2*size + 100})
			}))
			// A hit refreshes last use at most hourly: at the first
			// entry's time the open image leaves the order unchanged.
			x.setNow(time.Unix(1_800_000_000, 0))
			if tc.s.handleA {
				h := x.mustAcquire(reqs[0])
				defer func() { _ = h.Close() }()
			}
			if tc.s.intentB {
				require.NoError(t, update(x.j, func(tx *journal.Tx) error {
					return storage.PutOp(tx, opstore.OpRef{EnrolmentID: x.enrol, OpID: rid()}, 0, &pb.StorageOp{
						Kind: pb.StorageOpKind_STORAGE_OP_KIND_CREATE, Pool: testPool, VmUid: "vm-1", BindingId: rid(),
						SubStep: pb.StorageSubStep_STORAGE_SUB_STEP_INTENT, Target: &pb.StorageTarget{Digest: reqs[1].Digest[:], Format: string(FormatRaw)}})
				}))
			}
			x.resetEvents()
			n, err := x.c.Evict(context.Background(), testPool)
			require.NoError(t, err)
			assert.Equal(t, 1, n)
			for i, r := range reqs {
				_, ok := x.cacheEntry(r)
				assert.Equal(t, i != tc.evicted, ok, "entry %d", i)
			}
			name := entryName(reqs[tc.evicted].Digest[:], FormatRaw)
			ev := x.opsOf(pb.StorageOpKind_STORAGE_OP_KIND_CACHE_EVICT)
			require.Len(t, ev, 1)
			op32 := opName(ev[0].GetOpId())
			assert.Equal(t, pb.StorageSubStep_STORAGE_SUB_STEP_DONE, ev[0].GetSubStep())
			requireOrder(t, x.trace(), []string{"commit:evict-intent", "fs:renameat2:" + name,
				"sync:" + string(guard.CacheSyncEvictSha256), "sync:" + string(guard.CacheSyncEvictTrash),
				"fs:unlinkat:" + op32, "sync:" + string(guard.CacheSyncEvictRmtree), "commit:evict-done"})
			assert.Empty(t, x.names(dirTrash))
			assert.NotContains(t, x.names(dirSha256), name)
			assert.True(t, x.hasAudit(evEvicted))
		})
	}
}

// The free-space low watermark evicts even below the quota.
func TestEvictLowWatermark(t *testing.T) {
	x := newCx(t)
	img := testImage()
	x.serve("/img/a.raw", img)
	r := x.req("/img/a.raw", img)
	require.NoError(t, x.mustAcquire(r).Close())
	n, err := x.c.Evict(context.Background(), testPool)
	require.NoError(t, err)
	assert.Zero(t, n, "under quota with space to spare")
	x.pools.setSpace(1<<20, 1<<40)
	n, err = x.c.Evict(context.Background(), testPool)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
}

// Trash collection removes entries of terminal or unknown operations and
// garbage, and keeps those of open operations.
func TestCollectTrash(t *testing.T) {
	x := newCx(t)
	done, open, unknown := rid(), rid(), rid()
	require.NoError(t, update(x.j, func(tx *journal.Tx) error {
		if err := storage.PutInternalOp(tx, done, &pb.StorageOp{Kind: pb.StorageOpKind_STORAGE_OP_KIND_CACHE_EVICT, Pool: testPool, SubStep: pb.StorageSubStep_STORAGE_SUB_STEP_DONE}); err != nil {
			return err
		}
		return storage.PutInternalOp(tx, open, &pb.StorageOp{Kind: pb.StorageOpKind_STORAGE_OP_KIND_CACHE_PUBLISH, Pool: testPool, SubStep: pb.StorageSubStep_STORAGE_SUB_STEP_PUBLISHING})
	}))
	for _, n := range []string{opName(done), opName(open) + quarantineSuffix, opName(unknown), "junk"} {
		require.NoError(t, os.MkdirAll(x.path(dirTrash, n, "sub"), 0o700))
		require.NoError(t, os.WriteFile(x.path(dirTrash, n, "sub", "f"), []byte("x"), 0o600))
	}
	ok, err := x.c.Referenced(context.Background(), testPool, open)
	require.NoError(t, err)
	assert.True(t, ok)
	n, err := x.c.CollectTrash(context.Background(), testPool)
	require.NoError(t, err)
	assert.Equal(t, 3, n)
	assert.Equal(t, []string{opName(open) + quarantineSuffix}, x.names(dirTrash))
	assert.Contains(t, x.trace(), "sync:"+string(guard.CacheSyncGCTrash))
	ok, err = x.c.Referenced(context.Background(), testPool, done)
	require.NoError(t, err)
	assert.False(t, ok)
}

// The deep scrub quarantines an entry whose content changed in place
// (identity and size intact: what a hit cannot see).
func TestScrubQuarantinesCorruptEntry(t *testing.T) {
	x := newCx(t)
	img := testImage()
	x.serve("/img/a.raw", img)
	r := x.req("/img/a.raw", img)
	require.NoError(t, x.mustAcquire(r).Close())
	res, err := x.c.Scrub(context.Background(), testPool)
	require.NoError(t, err)
	assert.Equal(t, ScrubResult{Checked: 1}, res)
	file := x.path(dirSha256, entryName(r.Digest[:], FormatRaw), imageName)
	require.NoError(t, os.Chmod(file, 0o600))
	f, err := os.OpenFile(file, os.O_WRONLY, 0)
	require.NoError(t, err)
	_, err = f.WriteAt([]byte("rot"), 5)
	require.NoError(t, err)
	require.NoError(t, f.Close())
	require.NoError(t, os.Chmod(file, 0o400))
	res, err = x.c.Scrub(context.Background(), testPool)
	require.NoError(t, err)
	assert.Equal(t, ScrubResult{Checked: 1, Corrupt: 1}, res)
	_, ok := x.cacheEntry(r)
	assert.False(t, ok)
	assert.True(t, x.hasAudit(evCorrupt))
}

// The deep scrub of a verification pass runs on a pool whose recovery runs
// (not ready), where the maintenance scrub refuses, and quarantines a corrupt
// entry the same way.
func TestPassScrubRunsWhileRecovering(t *testing.T) {
	x := newCx(t)
	img := testImage()
	x.serve("/img/a.raw", img)
	r := x.req("/img/a.raw", img)
	require.NoError(t, x.mustAcquire(r).Close())
	file := x.path(dirSha256, entryName(r.Digest[:], FormatRaw), imageName)
	require.NoError(t, os.Chmod(file, 0o600))
	f, err := os.OpenFile(file, os.O_WRONLY, 0)
	require.NoError(t, err)
	_, err = f.WriteAt([]byte("rot"), 5)
	require.NoError(t, err)
	require.NoError(t, f.Close())
	require.NoError(t, os.Chmod(file, 0o400))
	x.pools.setState(false, true)
	_, err = x.c.Scrub(context.Background(), testPool)
	require.Error(t, err, "the maintenance scrub needs a ready pool")
	res, err := x.c.PassScrub(context.Background(), testPool)
	require.NoError(t, err)
	assert.Equal(t, ScrubResult{Checked: 1, Corrupt: 1}, res)
	_, ok := x.cacheEntry(r)
	assert.False(t, ok)
}

// The scrub keeps to its rate.
func TestScrubPacing(t *testing.T) {
	x := newCx(t)
	x.o.ScrubBytesPerSecond = 1 << 20
	x.open()
	img := testImage()
	x.serve("/img/a.raw", img)
	require.NoError(t, x.mustAcquire(x.req("/img/a.raw", img)).Close())
	start := time.Now()
	_, err := x.c.Scrub(context.Background(), testPool)
	require.NoError(t, err)
	want := time.Duration(float64(len(img)) / float64(1<<20) * float64(time.Second))
	assert.GreaterOrEqual(t, time.Since(start), want*9/10)
}

// Recovery of a publish stopped before its publishing record: the scratch
// is removed and it ends not performed.
func TestRecoverPublishBeforePublishing(t *testing.T) {
	for _, point := range []string{"publish-intent", "publish-streamed"} {
		t.Run(point, func(t *testing.T) {
			x := newCx(t)
			img := testImage()
			x.serve("/img/a.raw", img)
			x.h.crash = func(p string) bool { return p == point }
			x.open()
			_, err := x.acquire(x.req("/img/a.raw", img))
			requireReason(t, err, ReasonInternal, "")
			op := x.opsOf(pb.StorageOpKind_STORAGE_OP_KIND_CACHE_PUBLISH)[0]
			ref, err := x.c.Referenced(context.Background(), testPool, op.GetOpId())
			require.NoError(t, err)
			assert.Equal(t, point != "publish-intent", ref)
			x.restart()
			op = x.opsOf(pb.StorageOpKind_STORAGE_OP_KIND_CACHE_PUBLISH)[0]
			assert.Equal(t, pb.StorageSubStep_STORAGE_SUB_STEP_NOT_PERFORMED, op.GetSubStep())
			assert.Empty(t, x.names(dirTmp))
		})
	}
}

// Recovery rolls a publish forward from its publishing record when the
// staged or the final image verifies.
func TestRecoverPublishRollsForward(t *testing.T) {
	for _, point := range []string{"publish-publishing", "publish-renamed"} {
		t.Run(point, func(t *testing.T) {
			x := newCx(t)
			img := testImage()
			x.serve("/img/a.raw", img)
			x.h.crash = func(p string) bool { return p == point }
			x.open()
			r := x.req("/img/a.raw", img)
			_, err := x.acquire(r)
			require.Error(t, err)
			x.restart()
			op := x.opsOf(pb.StorageOpKind_STORAGE_OP_KIND_CACHE_PUBLISH)[0]
			assert.Equal(t, pb.StorageSubStep_STORAGE_SUB_STEP_DONE, op.GetSubStep())
			rec, ok := x.cacheEntry(r)
			require.True(t, ok)
			assert.Equal(t, op.GetOpId(), rec.GetPublishOp())
			got := x.mustAcquire(r)
			assert.Equal(t, img, readAll(t, got))
			require.NoError(t, got.Close())
			assert.Equal(t, 1, x.hitCount("/img/a.raw"), "no second download")
			assert.Empty(t, x.names(dirTmp))
		})
	}
}

// A staged image that does not verify is never rolled forward: it is
// quarantined and the publish ends not performed.
func TestRecoverPublishUnverifiable(t *testing.T) {
	x := newCx(t)
	img := testImage()
	x.serve("/img/a.raw", img)
	x.h.crash = func(p string) bool { return p == "publish-publishing" }
	x.open()
	r := x.req("/img/a.raw", img)
	_, err := x.acquire(r)
	require.Error(t, err)
	op32 := opName(x.opsOf(pb.StorageOpKind_STORAGE_OP_KIND_CACHE_PUBLISH)[0].GetOpId())
	staged := x.path(dirTmp, op32, imageName)
	setStamp(t, staged, "cache/forged")
	x.restart()
	op := x.opsOf(pb.StorageOpKind_STORAGE_OP_KIND_CACHE_PUBLISH)[0]
	assert.Equal(t, pb.StorageSubStep_STORAGE_SUB_STEP_NOT_PERFORMED, op.GetSubStep())
	assert.Equal(t, npLost, op.GetHoldReason())
	_, ok := x.cacheEntry(r)
	assert.False(t, ok)
	assert.Empty(t, x.names(dirTmp))
	assert.Empty(t, x.names(dirTrash), "the quarantined scratch is collected once its operation ended")
	requireOrder(t, x.trace(), []string{"sync:" + string(guard.CacheSyncRecoverQuarantineTmp),
		"sync:" + string(guard.CacheSyncRecoverQuarantineTrash), "commit:publish-not-performed"})
}

// Recovery removes scratch no open operation owns and quarantines entries
// without a record.
func TestRecoverGarbage(t *testing.T) {
	x := newCx(t)
	for _, n := range []string{opName(rid()), "junk"} {
		require.NoError(t, os.MkdirAll(x.path(dirTmp, n), 0o700))
		require.NoError(t, os.WriteFile(x.path(dirTmp, n, partName), []byte("x"), 0o600))
	}
	stray := entryName(bytes.Repeat([]byte{7}, 32), FormatRaw)
	for _, n := range []string{stray, "not-an-entry"} {
		require.NoError(t, os.MkdirAll(x.path(dirSha256, n), 0o700))
		require.NoError(t, os.WriteFile(x.path(dirSha256, n, imageName), []byte("x"), 0o400))
	}
	x.restart()
	assert.Empty(t, x.names(dirTmp))
	assert.Empty(t, x.names(dirSha256))
	assert.Empty(t, x.names(dirTrash))
	assert.Contains(t, x.trace(), "sync:"+string(guard.CacheSyncRecoverTmp))
	assert.True(t, x.hasAudit(evUnexplained))
}

// An eviction stopped after its intent or its move is finished by recovery,
// or by the next request for the image.
func TestRecoverEviction(t *testing.T) {
	for _, point := range []string{"evict-intent", "evict-renamed"} {
		for _, via := range []string{"recovery", "request"} {
			t.Run(point+"/"+via, func(t *testing.T) {
				x := newCx(t)
				img := testImage()
				x.serve("/img/a.raw", img)
				r := x.req("/img/a.raw", img)
				require.NoError(t, x.mustAcquire(r).Close())
				x.h.crash = func(p string) bool { return p == point }
				x.open()
				x.pools.setSpace(1<<20, 1<<40)
				_, err := x.c.Evict(context.Background(), testPool)
				require.ErrorIs(t, err, errCrashed)
				rec, ok := x.cacheEntry(r)
				require.True(t, ok)
				assert.Equal(t, pb.StorageCacheState_STORAGE_CACHE_STATE_EVICTING, rec.GetState())
				x.pools.setSpace(1<<40, 4<<40)
				if via == "recovery" {
					x.restart()
					_, ok = x.cacheEntry(r)
					assert.False(t, ok)
				} else {
					x.h.crash = nil
					x.open()
					got := x.mustAcquire(r)
					require.NoError(t, got.Close())
					assert.Equal(t, 2, x.hitCount("/img/a.raw"))
				}
				ev := x.opsOf(pb.StorageOpKind_STORAGE_OP_KIND_CACHE_EVICT)
				require.Len(t, ev, 1)
				assert.Equal(t, pb.StorageSubStep_STORAGE_SUB_STEP_DONE, ev[0].GetSubStep())
				assert.Empty(t, x.names(dirTrash))
			})
		}
	}
}

// No URL (and so no token in it) reaches a record, an audit event, a log
// line or an error, on success or on any failure.
func TestNoURLAnywhere(t *testing.T) {
	x := newCx(t)
	img := testImage()
	x.serve("/img/a.raw", img)
	x.f.mux.HandleFunc("/img/away.raw", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://evil.test/x?CANARY-TOKEN", http.StatusFound)
	})
	stall := x.serveGated("/img/stall.raw", img)
	defer close(stall.open)
	x.f.o.IdleTimeout = 200 * time.Millisecond
	x.open()
	const q = "?token=CANARY-TOKEN"
	ok := x.req("/img/a.raw"+q, img)
	got := x.mustAcquire(ok)
	require.NoError(t, got.Close())
	other := imageN(9)
	for _, r := range []Request{
		x.req("/img/missing.raw"+q, other),
		x.req("/img/away.raw"+q, other),
		x.req("/img/stall.raw"+q, other),
		{Pool: testPool, URL: x.f.url("/img/a.raw" + q), Digest: sha256.Sum256([]byte("x")), Format: FormatRaw},
		{Pool: testPool, URL: "http://evil.test/img/a.raw" + q, Digest: sha256.Sum256(other), Format: FormatRaw},
	} {
		_, err := x.acquire(r)
		require.Error(t, err)
		assert.NotContains(t, err.Error(), "CANARY")
	}
	x.mu.Lock()
	logs := x.logs.String()
	x.mu.Unlock()
	assert.NotContains(t, logs, "CANARY")
	assert.NotContains(t, logs, testHost)
	for _, a := range x.auditEvents() {
		assert.NotContains(t, a.Detail+a.Reason+a.Source, "CANARY")
	}
	require.NoError(t, x.j.View(context.Background(), func(tx *journal.Tx) error {
		for _, b := range storage.Buckets() {
			if err := tx.ForEach(b, nil, func(k, v []byte) error {
				assert.NotContains(t, string(k)+string(v), "CANARY", b)
				assert.NotContains(t, string(v), testHost, b)
				return nil
			}); err != nil {
				return err
			}
		}
		return nil
	}))
}

func update(j *journal.Store, fn func(tx *journal.Tx) error) error {
	_, err := j.Update(context.Background(), fn)
	return err
}

// setStamp sets a file's stamp, whatever its mode.
func setStamp(t *testing.T, file, v string) {
	t.Helper()
	fi, err := os.Stat(file)
	require.NoError(t, err)
	require.NoError(t, os.Chmod(file, 0o600))
	require.NoError(t, unix.Setxattr(file, StampXattr, []byte(v), 0))
	require.NoError(t, os.Chmod(file, fi.Mode().Perm()))
}
