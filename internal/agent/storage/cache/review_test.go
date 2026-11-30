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
	"errors"
	"net/http"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/journal/journalpb"
)

// A requester never inherits another requester's source: one whose URL is
// slow (and wrong) does not hold up another that names a good URL for the
// same image.
func TestRequesterUsesItsOwnURL(t *testing.T) {
	x := newCx(t)
	img := testImage()
	bad := x.serveGated("/img/slow.raw", imageN(7))
	x.serve("/img/a.raw", img)
	slow := x.req("/img/slow.raw", img)
	doneA := make(chan error, 1)
	go func() { _, err := x.acquire(slow); doneA <- err }()
	<-bad.started
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	got, err := x.c.Acquire(ctx, x.req("/img/a.raw", img), nil)
	require.NoError(t, err, "the good URL is fetched on its own")
	require.NoError(t, got.Close())
	close(bad.open)
	err = <-doneA
	if err != nil {
		// The slow download lost: its bytes are not the image.
		requireReason(t, err, ReasonDigestMismatch, "")
	}
}

// Once the body is complete, the publish is no longer abandoned: it
// finishes on its own context.
func TestCompletedDownloadIsNotAbandoned(t *testing.T) {
	x := newCx(t)
	img := testImage()
	x.serve("/img/a.raw", img)
	x.h.afterStream = func(abandon func()) { abandon() }
	x.open()
	r := x.req("/img/a.raw", img)
	got := x.mustAcquire(r)
	require.NoError(t, got.Close())
	rec, ok := x.cacheEntry(r)
	require.True(t, ok)
	assert.Equal(t, pb.StorageCacheState_STORAGE_CACHE_STATE_PUBLISHED, rec.GetState())
	assert.Empty(t, x.names(dirTmp))
}

// A publishing commit that fails discards the staged image at once.
func TestPublishingCommitFailureDiscards(t *testing.T) {
	x := newCx(t)
	img := testImage()
	x.serve("/img/a.raw", img)
	x.h.failCommit = map[string]error{"publish-publishing": errors.New("injected")}
	x.open()
	_, err := x.acquire(x.req("/img/a.raw", img))
	requireReason(t, err, ReasonInternal, "")
	assert.Empty(t, x.names(dirTmp))
	ops := x.opsOf(pb.StorageOpKind_STORAGE_OP_KIND_CACHE_PUBLISH)
	require.Len(t, ops, 1)
	assert.Equal(t, pb.StorageSubStep_STORAGE_SUB_STEP_NOT_PERFORMED, ops[0].GetSubStep())
}

// A publish rename that fails without a fault discards the staged image at
// once.
func TestRenameFailureDiscards(t *testing.T) {
	x := newCx(t)
	img := testImage()
	x.serve("/img/a.raw", img)
	r := x.req("/img/a.raw", img)
	require.NoError(t, os.Mkdir(x.path(dirSha256, entryName(r.Digest[:], FormatRaw)), 0o700))
	require.NoError(t, os.Remove(x.path(dirTrash)))
	_, err := x.acquire(r)
	requireReason(t, err, ReasonInternal, "")
	assert.Empty(t, x.names(dirTmp))
	ops := x.opsOf(pb.StorageOpKind_STORAGE_OP_KIND_CACHE_PUBLISH)
	require.Len(t, ops, 1)
	assert.Equal(t, pb.StorageSubStep_STORAGE_SUB_STEP_NOT_PERFORMED, ops[0].GetSubStep())
	assert.Equal(t, npRenameFailed, ops[0].GetHoldReason())
	assert.Zero(t, x.pools.faultCount())
}

// A closed cache starts no download.
func TestClosedCacheStartsNothing(t *testing.T) {
	x := newCx(t)
	img := testImage()
	x.serve("/img/a.raw", img)
	x.c.Close()
	_, err := x.acquire(x.req("/img/a.raw", img))
	requireReason(t, err, ReasonStorageNotReady, "")
	assert.Zero(t, x.hitCount("/img/a.raw"))
	assert.Empty(t, x.internalOps())
}

// Close returns only once every download's goroutine has ended.
func TestCloseWaitsForDownloads(t *testing.T) {
	x := newCx(t)
	img := testImage()
	g := x.serveGated("/img/a.raw", img)
	release := make(chan struct{})
	x.h.flightExit = func() { <-release }
	x.open()
	go func() { _, _ = x.acquire(x.req("/img/a.raw", img)) }()
	<-g.started
	closed := make(chan struct{})
	go func() { x.c.Close(); close(closed) }()
	require.Never(t, func() bool {
		select {
		case <-closed:
			return true
		default:
			return false
		}
	}, 300*time.Millisecond, 10*time.Millisecond, "Close returned while a download's goroutine runs")
	close(release)
	<-closed
}

// A download's reservation shrinks by what it has written: those bytes are
// already gone from the free space, and must not be counted twice.
func TestReservationCountsWrittenBytes(t *testing.T) {
	x := newCx(t)
	img := bytes.Repeat([]byte("data"), 1<<18)
	half := make(chan struct{})
	x.f.mux.HandleFunc("/img/a.raw", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(len(img)))
		_, _ = w.Write(img[:len(img)/2])
		_ = http.NewResponseController(w).Flush()
		select {
		case <-half:
			_, _ = w.Write(img[len(img)/2:])
		case <-r.Context().Done():
		}
	})
	const free = 1 << 40
	need := uint64(len(img)) + 1024
	done := make(chan error, 1)
	go func() {
		got, err := x.acquire(x.req("/img/a.raw", img))
		if err == nil {
			_ = got.Close()
		}
		done <- err
	}()
	require.Eventually(t, func() bool {
		av, err := x.c.Available(testPool)
		return err == nil && av > free-need && av < free
	}, 5*time.Second, 5*time.Millisecond, "the written half no longer counts against the reservation")
	close(half)
	require.NoError(t, <-done)
}

// An entry evicted between the end of a download and the requester's hit
// check is fetched again instead of failing the request.
func TestRefetchWhenEvictedAfterWait(t *testing.T) {
	x := newCx(t)
	img := testImage()
	x.serve("/img/a.raw", img)
	var once atomic.Bool
	x.h.afterWait = func() {
		if once.Swap(true) {
			return
		}
		x.pools.setSpace(1<<20, 1<<40)
		n, err := x.c.Evict(context.Background(), testPool)
		assert.NoError(t, err)
		assert.Equal(t, 1, n)
		x.pools.setSpace(1<<40, 4<<40)
	}
	x.open()
	got := x.mustAcquire(x.req("/img/a.raw", img))
	require.NoError(t, got.Close())
	assert.Equal(t, 2, x.hitCount("/img/a.raw"))
}

// A hit needs the agent as the image's owner.
func TestHitRefusesForeignOwner(t *testing.T) {
	x := newCx(t)
	img := testImage()
	x.serve("/img/a.raw", img)
	r := x.req("/img/a.raw", img)
	require.NoError(t, x.mustAcquire(r).Close())
	x.o.AgentUID = os.Geteuid() + 1
	x.open()
	_, err := x.acquire(r)
	requireReason(t, err, ReasonInternal, "")
	assert.Greater(t, x.hitCount("/img/a.raw"), 1, "a file of another owner is never served")
	assert.True(t, x.hasAudit(evCorrupt))
}

// A download is abandoned only after a whole grace period without a
// waiter: a waiter that joined and left restarts it.
func TestAbandonNeedsWholeGrace(t *testing.T) {
	x := newCx(t)
	img := testImage()
	g := x.serveGated("/img/a.raw", img)
	defer close(g.open)
	waiting := make(chan struct{}, 2)
	x.h.waiting = func() { waiting <- struct{}{} }
	checks := make(chan bool, 4)
	x.h.abandonChecked = func(abandoned bool) { checks <- abandoned }
	x.o.AbandonGrace = 400 * time.Millisecond
	x.open()
	r := x.req("/img/a.raw", img)
	leaveOnce := func() {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { _, err := x.c.Acquire(ctx, r, nil); done <- err }()
		<-waiting
		cancel()
		requireReason(t, <-done, ReasonDeadline, "")
	}
	leaveOnce()
	<-time.After(150 * time.Millisecond) // a gap, so the first timer fires early relative to the second leave
	leaveOnce()
	assert.False(t, <-checks, "the first check comes before a whole grace period without a waiter")
	assert.True(t, <-checks, "the second check abandons")
}

// Eviction skips an entry replaced since it listed the entries.
func TestEvictSkipsReplacedEntry(t *testing.T) {
	x := newCx(t)
	img := testImage()
	x.serve("/img/a.raw", img)
	r := x.req("/img/a.raw", img)
	require.NoError(t, x.mustAcquire(r).Close())
	var once atomic.Bool
	x.h.afterList = func() {
		if once.Swap(true) {
			return
		}
		require.NoError(t, os.Chmod(x.path(dirSha256, entryName(r.Digest[:], FormatRaw), imageName), 0o440))
		got, err := x.acquire(r)
		if assert.NoError(t, err) {
			_ = got.Close()
		}
	}
	x.open()
	x.pools.setSpace(1<<20, 1<<40)
	n, err := x.c.Evict(context.Background(), testPool)
	require.NoError(t, err)
	assert.Zero(t, n)
	_, ok := x.cacheEntry(r)
	assert.True(t, ok, "the replacement is kept")
}

// The scrub quarantines only the entry it checked, not one that replaced
// it while it hashed.
func TestScrubSkipsReplacedEntry(t *testing.T) {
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
	var once atomic.Bool
	x.h.afterHash = func() {
		if once.Swap(true) {
			return
		}
		require.NoError(t, os.Chmod(file, 0o440))
		got, err := x.acquire(r)
		if assert.NoError(t, err) {
			_ = got.Close()
		}
	}
	x.open()
	_, err = x.c.Scrub(context.Background(), testPool)
	require.NoError(t, err)
	_, ok := x.cacheEntry(r)
	assert.True(t, ok, "the replacement is kept")
}

// A FIFO planted in the image's place never blocks a hit check.
func TestFIFOInPlaceOfImage(t *testing.T) {
	x := newCx(t)
	img := testImage()
	x.serve("/img/a.raw", img)
	r := x.req("/img/a.raw", img)
	require.NoError(t, x.mustAcquire(r).Close())
	file := x.path(dirSha256, entryName(r.Digest[:], FormatRaw), imageName)
	require.NoError(t, os.Remove(file))
	require.NoError(t, unix.Mkfifo(file, 0o400))
	done := make(chan error, 1)
	go func() {
		got, err := x.acquire(r)
		if err == nil {
			_ = got.Close()
		}
		done <- err
	}()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("the hit check blocked on a FIFO")
	}
	assert.Equal(t, 2, x.hitCount("/img/a.raw"))
}

// A quarantine eviction resumed after a crash still moves its entry to the
// quarantine name.
func TestResumedQuarantineKeepsItsName(t *testing.T) {
	x := newCx(t)
	img := testImage()
	x.serve("/img/a.raw", img)
	r := x.req("/img/a.raw", img)
	require.NoError(t, x.mustAcquire(r).Close())
	require.NoError(t, os.Chmod(x.path(dirSha256, entryName(r.Digest[:], FormatRaw), imageName), 0o440))
	x.h.crash = func(p string) bool { return p == "evict-intent" }
	x.open()
	_, err := x.acquire(r)
	require.Error(t, err)
	ev := x.opsOf(pb.StorageOpKind_STORAGE_OP_KIND_CACHE_EVICT)
	require.Len(t, ev, 1)
	x.restart()
	assert.Contains(t, x.trace(), "evict-trash:"+opName(ev[0].GetOpId())+quarantineSuffix)
	_, ok := x.cacheEntry(r)
	assert.False(t, ok)
}

// The steps after a complete download run without a deadline: a slow image
// fsync (stood in for by a stall) never turns into a discarded image.
func TestSlowFinishAfterStreamCompletes(t *testing.T) {
	x := newCx(t)
	img := testImage()
	x.serve("/img/a.raw", img)
	x.h.cleanupBound = 50 * time.Millisecond
	x.h.afterStream = func(func()) { <-time.After(200 * time.Millisecond) }
	x.open()
	r := x.req("/img/a.raw", img)
	got := x.mustAcquire(r)
	require.NoError(t, got.Close())
	_, ok := x.cacheEntry(r)
	assert.True(t, ok)
}

// Once one download publishes the image, the others (other URLs of the
// same image) are cancelled and their waiters get the published entry.
func TestWinnerCancelsOtherDownloads(t *testing.T) {
	x := newCx(t)
	img := testImage()
	slow := x.serveGated("/img/slow.raw", img)
	defer close(slow.open)
	x.serve("/img/a.raw", img)
	doneA := make(chan error, 1)
	go func() {
		got, err := x.acquire(x.req("/img/slow.raw", img))
		if err == nil {
			_ = got.Close()
		}
		doneA <- err
	}()
	<-slow.started
	got := x.mustAcquire(x.req("/img/a.raw", img))
	require.NoError(t, got.Close())
	select {
	case <-slow.ended:
	case <-time.After(5 * time.Second):
		t.Fatal("the losing download kept running after the image was published")
	}
	require.NoError(t, <-doneA, "the loser's waiter gets the published entry")
	assert.Equal(t, 1, x.hitCount("/img/a.raw"))
}

// Two spellings of one URL share one download.
func TestSpellingsShareOneDownload(t *testing.T) {
	x := newCx(t)
	img := testImage()
	g := x.serveGated("/img/a.raw", img)
	waiting := make(chan struct{}, 2)
	x.h.waiting = func() { waiting <- struct{}{} }
	x.open()
	port := strconv.Itoa(x.f.port())
	urls := []string{"http://images.test:" + port + "/img/a.raw", "HTTP://IMAGES.test:" + port + "/img/a.raw"}
	done := make(chan error, 2)
	for _, u := range urls {
		r := x.req("/img/a.raw", img)
		r.URL = u
		go func() {
			got, err := x.acquire(r)
			if err == nil {
				_ = got.Close()
			}
			done <- err
		}()
		<-waiting
	}
	close(g.open)
	require.NoError(t, <-done)
	require.NoError(t, <-done)
	assert.Equal(t, int32(1), g.n.Load())
}

// A quarantine eviction held by an fsync fault keeps its quarantine
// marker, and resumes under the quarantine name.
func TestHeldQuarantineKeepsItsName(t *testing.T) {
	x := newCx(t)
	img := testImage()
	x.serve("/img/a.raw", img)
	r := x.req("/img/a.raw", img)
	require.NoError(t, x.mustAcquire(r).Close())
	require.NoError(t, os.Chmod(x.path(dirSha256, entryName(r.Digest[:], FormatRaw), imageName), 0o440))
	x.h.failSync = map[guard.Name]error{guard.CacheSyncEvictSha256: unix.EIO}
	x.open()
	_, err := x.acquire(r)
	require.Error(t, err)
	ev := x.opsOf(pb.StorageOpKind_STORAGE_OP_KIND_CACHE_EVICT)
	require.Len(t, ev, 1)
	assert.Equal(t, pb.StorageSubStep_STORAGE_SUB_STEP_HOLD, ev[0].GetSubStep())
	assert.True(t, isQuarantine(ev[0]), ev[0].GetHoldReason())
	x.restart()
	assert.Contains(t, x.trace(), "evict-resume:"+opName(ev[0].GetOpId())+quarantineSuffix)
}

// A download superseded just before it commits its intent ends without
// error: its waiter joins again and gets the image, never CACHE_INTERNAL.
func TestSupersededBeforeIntent(t *testing.T) {
	x := newCx(t)
	img := testImage()
	x.serve("/img/a.raw", img)
	var once sync.Once
	x.h.beforeIntent = func(supersede func()) { once.Do(supersede) }
	x.open()
	r := x.req("/img/a.raw", img)
	got := x.mustAcquire(r)
	require.NoError(t, got.Close())
	_, ok := x.cacheEntry(r)
	assert.True(t, ok)
}
