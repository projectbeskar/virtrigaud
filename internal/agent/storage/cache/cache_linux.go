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
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"
	"google.golang.org/protobuf/proto"

	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/fsx"
)

// The cache's part of a pool's layout (created at registration).
const (
	dirTmp    = "cache/tmp"
	dirSha256 = "cache/sha256"
	dirTrash  = "cache/trash"
	// partName is the download's file until it is complete and verified.
	partName = "source.part"
	// imageName is the published image file.
	imageName = "image.raw"
	// imageMode is the published image's mode: agent read-only.
	imageMode = 0o400
	// quarantineSuffix marks a trash entry moved aside because it did not
	// verify or had no record.
	quarantineSuffix = "q"
	// StampXattr is the extended attribute that stamps a cache image with
	// the operation that wrote it.
	StampXattr = "user.virtrigaud.stamp"
	// stampPrefix starts a cache image's stamp.
	stampPrefix = "cache/"
	// holdFsync is the hold reason of an fsync or I/O fault.
	holdFsync = "fsync_error"
	// lastUsedEvery is how often a hit refreshes an entry's last use.
	lastUsedEvery = time.Hour
	// detachedTimeout bounds the clean-up an operation does after its own
	// context ended.
	detachedTimeout = time.Minute
	// maxTreeDepth bounds a recursive removal.
	maxTreeDepth = 8
	// idLen is the length of an internal operation id.
	idLen = 16
)

// Not-performed reasons recorded on an internal publish.
const (
	npAbandoned    = "abandoned"
	npLost         = "lost_staged"
	npRecovered    = "recovered"
	npExists       = "entry_exists"
	npRenameFailed = "rename_failed"
	npSuperseded   = "superseded"
	// reasonQuarantine marks an eviction that quarantines its entry.
	reasonQuarantine = "quarantine"
)

// Audit events.
const (
	evPublished    = "cache_published"
	evHit          = "cache_hit"
	evEvicted      = "cache_evicted"
	evCorrupt      = "cache_corrupt"
	evUnexplained  = "cache_unexplained_entry"
	evNotPerformed = "cache_publish_not_performed"
	evHeld         = "cache_publish_held"
	evRecovered    = "cache_recovered"
)

// errAbandoned is the cancellation cause of a download nobody waits for.
var errAbandoned = errors.New("image download abandoned")

// errCrashed is returned at a test crash point.
var errCrashed = errors.New("cache: simulated crash")

// errMismatch reports a cache file that does not verify.
var errMismatch = errors.New("cache entry does not verify")

// hooks are test hooks; zero in production.
type hooks struct {
	// trace receives "sync:<guard>" and "commit:<what>" in order.
	trace func(string)
	// failSync makes the durability point named by the guard fail as an
	// fsync error would.
	failSync map[guard.Name]error
	// crash stops an operation at the named point as a crash would.
	crash func(point string) bool
	// waiting is called once a requester has joined a download and
	// released what it holds.
	waiting func()
	// abandonChecked is called after each abandonment check with whether
	// it abandoned the download.
	abandonChecked func(abandoned bool)
	// beforeIntent is called just before a download commits its intent,
	// with a function that cancels the download as superseded.
	beforeIntent func(supersede func())
	// beforeHash is called before a converted image is hashed, with a
	// function that abandons the download.
	beforeHash func(abandon func())
	// afterStream is called once a download's body is complete, with a
	// function that abandons the download.
	afterStream func(abandon func())
	// afterWait is called after a requester's wait ended without error,
	// before its next hit check.
	afterWait func()
	// flightExit is called at the end of a download's goroutine.
	flightExit func()
	// afterList is called by Evict after it listed the entries.
	afterList func()
	// afterHash is called by the scrub after it hashed an entry.
	afterHash func()
	// failCommit makes the named commit fail before it is attempted.
	failCommit map[string]error
	// cleanupBound replaces the bound of clean-up contexts.
	cleanupBound time.Duration
}

// Cache is the image cache of the agent's pools.
type Cache struct {
	o     Options
	h     hooks
	ctx   context.Context
	stop  context.CancelFunc
	wg    sync.WaitGroup
	locks keyedLocks

	mu       sync.Mutex
	closed   bool
	flights  map[string]*flight
	pins     map[string]int
	reserved map[string]map[*reservation]struct{}
	sems     map[string]*fsx.Semaphore
	busy     map[string]bool
}

// reservation is the space one download reserved: its expected size plus
// headroom, less what it has written so far (the written bytes are already
// gone from the filesystem's free space).
type reservation struct {
	need    uint64
	written atomic.Uint64
}

// outstanding is the part of the reservation not yet written.
func (r *reservation) outstanding() uint64 {
	if guard.Off(guard.CacheReservationWritten) {
		return r.need
	}
	return sat(r.need, r.written.Load())
}

// countingSink counts the bytes a download writes into its reservation.
type countingSink struct {
	f   Sink
	res *reservation
}

func (s countingSink) WriteAt(p []byte, off int64) (int, error) {
	n, err := s.f.WriteAt(p, off)
	if n > 0 {
		s.res.written.Add(uint64(n)) // #nosec G115 -- n > 0
	}
	return n, err
}

func (s countingSink) Truncate(size int64) error { return s.f.Truncate(size) }

// flight is one running internal publish, joined by its waiters.
type flight struct {
	// key is the download's key (the entry and the URL's digest); entry is
	// the entry's key.
	key     string
	entry   string
	req     Request
	match   *Match
	waiters int
	// idleSince is when the last waiter left.
	idleSince time.Time
	done      chan struct{}
	err       error
	cancel    context.CancelCauseFunc
}

// Open returns a Cache. It starts nothing: downloads run when requested,
// maintenance when the agent calls it.
func Open(_ context.Context, o Options) (*Cache, error) { return openWith(o, hooks{}) }

func openWith(o Options, h hooks) (*Cache, error) {
	if o.Journal == nil || o.Pools == nil || o.Fetcher == nil {
		return nil, errors.New("image cache: the journal, the pools and the fetcher are required")
	}
	if o.AgentUID < 0 {
		o.AgentUID = os.Geteuid()
	}
	if o.FetchLimit <= 0 {
		o.FetchLimit = DefaultFetchLimit
	}
	if o.AbandonGrace <= 0 {
		o.AbandonGrace = DefaultAbandonGrace
	}
	if o.HeadroomBytes == 0 {
		o.HeadroomBytes = DefaultHeadroomBytes
	}
	if o.LowWatermarkPercent <= 0 || o.LowWatermarkPercent > 100 {
		o.LowWatermarkPercent = DefaultLowWatermarkPercent
	}
	if o.ScrubBytesPerSecond <= 0 {
		o.ScrubBytesPerSecond = DefaultScrubBytesPerSecond
	}
	if o.MaxVirtualBytes == 0 {
		o.MaxVirtualBytes = DefaultMaxVirtualBytes
	}
	if o.PublishDeadline <= 0 {
		o.PublishDeadline = DefaultPublishDeadline(o.Fetcher.MaxBytes(), o.MaxVirtualBytes, o.Converter != nil)
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	ctx, stop := context.WithCancel(context.Background())
	return &Cache{o: o, h: h, ctx: ctx, stop: stop, flights: map[string]*flight{}, pins: map[string]int{},
		reserved: map[string]map[*reservation]struct{}{}, sems: map[string]*fsx.Semaphore{}, busy: map[string]bool{}}, nil
}

// Close stops every running download and waits for it. A download stopped
// this way leaves its records at their last durable step; recovery at the
// next start finishes or discards it.
func (c *Cache) Close() {
	c.mu.Lock()
	c.closed = true
	c.mu.Unlock()
	c.stop()
	if !guard.Off(guard.CacheCloseWaits) {
		c.wg.Wait()
	}
}

// keyedLocks is a mutex per cache entry.
type keyedLocks struct {
	mu sync.Mutex
	m  map[string]*keyedLock
}

type keyedLock struct {
	mu sync.Mutex
	n  int
}

// lock takes the mutex of key and returns its release.
func (k *keyedLocks) lock(key string) func() {
	k.mu.Lock()
	if k.m == nil {
		k.m = map[string]*keyedLock{}
	}
	l := k.m[key]
	if l == nil {
		l = &keyedLock{}
		k.m[key] = l
	}
	l.n++
	k.mu.Unlock()
	l.mu.Lock()
	return func() {
		l.mu.Unlock()
		k.mu.Lock()
		l.n--
		if l.n == 0 {
			delete(k.m, key)
		}
		k.mu.Unlock()
	}
}

// entryName is the directory name of a cache entry: <digest hex>.<format>.
func entryName(digest []byte, f Format) string { return hex.EncodeToString(digest) + "." + string(f) }

// entryKey is the in-memory key of a cache entry.
func entryKey(pool, name string) string { return pool + "/" + name }

// parseEntryName splits an entry directory name; ok is false for a name
// that is not <64 hex>.<known format>.
func parseEntryName(name string) (digest []byte, f Format, code byte, ok bool) {
	d, fs, found := strings.Cut(name, ".")
	if !found || len(d) != 2*sha256.Size {
		return nil, "", 0, false
	}
	b, err := hex.DecodeString(d)
	if err != nil || hex.EncodeToString(b) != d {
		return nil, "", 0, false
	}
	f = Format(fs)
	code, ok = f.code()
	return b, f, code, ok
}

// opName returns the hex form of an operation id, as entries name it.
func opName(id []byte) string { return hex.EncodeToString(id) }

// parseOpName returns the operation id an entry name carries (32 hex, or 32
// hex and the quarantine suffix).
func parseOpName(name string) ([]byte, bool) {
	name = strings.TrimSuffix(name, quarantineSuffix)
	if len(name) != 2*idLen {
		return nil, false
	}
	b, err := hex.DecodeString(name)
	if err != nil || hex.EncodeToString(b) != name {
		return nil, false
	}
	return b, true
}

func newID() ([]byte, error) {
	b := make([]byte, idLen)
	if _, err := rand.Read(b); err != nil {
		return nil, fmt.Errorf("generate an operation id: %w", err)
	}
	return b, nil
}

func (c *Cache) trace(ev string) {
	if c.h.trace != nil {
		c.h.trace(ev)
	}
}

func (c *Cache) crashAt(point string) bool { return c.h.crash != nil && c.h.crash(point) }

func (c *Cache) audit(ev AuditEvent) {
	kv := []any{"event", ev.Event, "pool", ev.Pool}
	for _, p := range [][2]string{{"op", ev.Op}, {"digest", ev.Digest}, {"format", ev.Format}, {"source", ev.Source}, {"reason", ev.Reason}, {"detail", ev.Detail}} {
		if p[1] != "" {
			kv = append(kv, p[0], p[1])
		}
	}
	c.o.Log.Info("image cache audit", kv...)
	if c.o.Audit != nil {
		c.o.Audit(ev)
	}
}

// syncPoint is the only place the package fsyncs: each call names its
// durability point by its guard, so that the mutation build can remove each
// one alone and a test must notice.
func (c *Cache) syncPoint(f *fsx.File, g guard.Name) error {
	if guard.Off(g) {
		return nil
	}
	c.trace("sync:" + string(g))
	if err, ok := c.h.failSync[g]; ok && err != nil {
		fault := f.Latch().Record("fsync", string(g), err)
		return fmt.Errorf("%w: %w", fsx.ErrFaulted, fault)
	}
	if err := f.Sync(); err != nil {
		return fmt.Errorf("fsync at %s: %w", g, err)
	}
	return nil
}

// commit commits fn and traces it as "commit:<what>".
func (c *Cache) commit(ctx context.Context, what string, fn func(tx *journal.Tx) error) error {
	if err, ok := c.h.failCommit[what]; ok && err != nil {
		return fmt.Errorf("commit %s: %w", what, err)
	}
	if _, err := c.o.Journal.Update(ctx, fn); err != nil {
		return fmt.Errorf("commit %s: %w", what, err)
	}
	c.trace("commit:" + what)
	return nil
}

// commitIndex commits a change of the pool's cache index under the pool
// mutex.
func (c *Cache) commitIndex(ctx context.Context, pool, what string, fn func(tx *journal.Tx) error) error {
	return c.o.Pools.Locked(pool, func() error { return c.commit(ctx, what, fn) })
}

// recordFault records an fsync or I/O fault with the pool layer, so that
// the pool stops taking new work until an operator acknowledges it. It
// reports whether err was such a fault.
func (c *Cache) recordFault(ctx context.Context, pool string, err error) bool {
	if !errors.Is(err, fsx.ErrFaulted) {
		return false
	}
	if !guard.Off(guard.CacheFsyncFaultRecorded) {
		if rerr := c.o.Pools.RecordFault(context.WithoutCancel(ctx), pool, opstore.OpRef{}, err); rerr != nil {
			c.o.Log.Error(rerr, "record a storage fault", "pool", pool)
		}
	}
	return true
}

func noSpace(err error) bool { return errors.Is(err, unix.ENOSPC) || errors.Is(err, unix.EDQUOT) }

func notExist(err error) bool { return errors.Is(err, unix.ENOENT) }

// detached returns a context for clean-up after ctx ended, bounded.
func (c *Cache) detached(ctx context.Context) (context.Context, context.CancelFunc) {
	d := detachedTimeout
	if c.h.cleanupBound > 0 {
		d = c.h.cleanupBound
	}
	return context.WithTimeout(context.WithoutCancel(ctx), d)
}

// markBusy marks an internal operation as running in this process: its
// entries are never collected as garbage while it runs.
func (c *Cache) markBusy(op string) func() {
	c.mu.Lock()
	c.busy[op] = true
	c.mu.Unlock()
	return func() {
		c.mu.Lock()
		delete(c.busy, op)
		c.mu.Unlock()
	}
}

func (c *Cache) isBusy(op string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.busy[op]
}

// rmtree removes the entry name below dir and everything in it, fd-relative
// and never following a link: an entry that is not a directory is unlinked,
// a directory is emptied and removed. A missing entry is not an error. It
// never opens anything but directories (with O_DIRECTORY), so a planted FIFO
// or device is unlinked, never opened.
func (c *Cache) rmtree(dir *fsx.File, name string, depth int) error {
	err := dir.Unlink(name, false)
	switch {
	case err == nil, notExist(err):
		return nil
	case !errors.Is(err, unix.EISDIR) && !errors.Is(err, unix.EPERM):
		return err
	}
	if depth >= maxTreeDepth {
		return fmt.Errorf("remove %q: deeper than %d levels", name, maxTreeDepth)
	}
	sub, err := dir.OpenDir(name)
	if err != nil {
		return err
	}
	defer func() { _ = sub.Close() }()
	names, err := sub.ReadDirNames()
	if err != nil {
		return err
	}
	for _, n := range names {
		if err := c.rmtree(sub, n, depth+1); err != nil {
			return err
		}
	}
	if err := dir.Unlink(name, true); err != nil && !notExist(err) {
		return err
	}
	return nil
}

// exists reports whether the directory rel exists below root.
func exists(root *fsx.Root, rel string) (bool, error) {
	d, err := root.OpenDir(rel)
	if err == nil {
		_ = d.Close()
		return true, nil
	}
	if notExist(err) {
		return false, nil
	}
	return false, err
}

// semFor returns the download semaphore of a pool.
func (c *Cache) semFor(pool string) *fsx.Semaphore {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.sems[pool]
	if s == nil {
		s = fsx.NewSemaphore(c.o.FetchLimit)
		c.sems[pool] = s
	}
	return s
}

// Available returns the free space of a pool less every running download's
// reservation: what a free-space check must use.
func (c *Cache) Available(pool string) (uint64, error) {
	free, _, err := c.o.Pools.Space(pool)
	if err != nil {
		return 0, fmt.Errorf("read the free space of pool %q: %w", pool, err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return sat(free, c.outstandingLocked(pool)), nil
}

// Reserved returns the unwritten part of the running downloads'
// reservations on pool. It takes only the cache's own mutex (never the pool's
// and no file system access), so a storage report can read it without
// blocking on storage work.
func (c *Cache) Reserved(pool string) uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.outstandingLocked(pool)
}

// outstandingLocked sums the unwritten part of the pool's reservations.
func (c *Cache) outstandingLocked(pool string) uint64 {
	var n uint64
	for r := range c.reserved[pool] {
		n += r.outstanding()
	}
	return n
}

func sat(a, b uint64) uint64 {
	if a < b {
		return 0
	}
	return a - b
}

// reserve checks that need bytes are free beyond every other running
// download's reservation and reserves them. The returned release gives them
// back.
func (c *Cache) reserve(pool string, need uint64) (*reservation, func(), error) {
	free, _, err := c.o.Pools.Space(pool)
	if err != nil {
		return nil, nil, fail(ReasonStorageNotReady, "")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	avail := free
	if !guard.Off(guard.CacheSpaceReservation) {
		avail = sat(free, c.outstandingLocked(pool))
	}
	if avail < need && !guard.Off(guard.CacheSpacePrecheck) {
		return nil, nil, fail(ReasonInsufficientSpace, "")
	}
	r := &reservation{need: need}
	if c.reserved[pool] == nil {
		c.reserved[pool] = map[*reservation]struct{}{}
	}
	c.reserved[pool][r] = struct{}{}
	return r, func() {
		c.mu.Lock()
		delete(c.reserved[pool], r)
		c.mu.Unlock()
	}, nil
}

// protoUnmarshal decodes a storage record read by a scan.
func protoUnmarshal(v []byte, m proto.Message) error {
	if err := proto.Unmarshal(v, m); err != nil {
		return fmt.Errorf("%w: %w", storage.ErrCorruptRecord, err)
	}
	return nil
}
