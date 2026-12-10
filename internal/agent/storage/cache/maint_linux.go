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
	"fmt"
	"io"
	"path"
	"sort"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/journal/journalpb"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/fsx"
)

// scrubChunk is the deep scrub's read size.
const scrubChunk = 1 << 20

// ev is one eviction (or quarantine) of a cache directory.
type ev struct {
	pool   string
	name   string
	digest []byte
	fc     byte
	parsed bool
	id     []byte
	op     string
	rec    *pb.StorageOp
	// trashName is where E2 moves the entry.
	trashName string
	event     string
}

func newEv(pool, name string, id []byte, rec *pb.StorageOp) *ev {
	e := &ev{pool: pool, name: name, id: id, op: opName(id), rec: rec}
	if d, f, fc, ok := parseEntryName(name); ok {
		e.digest, e.fc, e.parsed = d, fc, true
		if rec.Target == nil {
			rec.Target = &pb.StorageTarget{Digest: d, Format: string(f)}
		}
	}
	return e
}

// evictLocked moves the cache directory name of pool to the trash and
// removes it, as an agent-internal eviction operation. quarantine marks an
// entry that did not verify or has no record (its trash name carries the
// quarantine suffix and the audit says why). The caller holds the entry
// mutex, which stays held from the pin check through the move (E1 and E2),
// so no publish can meet the directory half-evicted and no hit can be
// served from it.
func (c *Cache) evictLocked(ctx context.Context, root *fsx.Root, pool, name string, quarantine, recorded bool) error {
	id, err := newID()
	if err != nil {
		return err
	}
	rec := &pb.StorageOp{Kind: pb.StorageOpKind_STORAGE_OP_KIND_CACHE_EVICT, Pool: pool,
		SubStep: pb.StorageSubStep_STORAGE_SUB_STEP_INTENT, StagingName: name, OpId: id}
	e := newEv(pool, name, id, rec)
	e.trashName, e.event = e.op, evEvicted
	if quarantine {
		// The reason is recorded so that a resumed eviction moves the entry
		// to the quarantine name too.
		rec.HoldReason = reasonQuarantine
		e.trashName = e.op + quarantineSuffix
		e.event = evCorrupt
		if !recorded {
			e.event = evUnexplained
		}
	}
	defer c.markBusy(e.op)()
	if !guard.Off(guard.CacheEvictIntentFirst) {
		// E1: the eviction's intent and the entry's evicting state, one
		// transaction.
		err := c.commitIndex(ctx, pool, "evict-intent", func(tx *journal.Tx) error {
			if err := storage.PutInternalOp(tx, id, rec); err != nil {
				return err
			}
			if !e.parsed {
				return nil
			}
			cur, ok, err := storage.GetCache(tx, pool, e.digest, e.fc)
			if err != nil || !ok {
				return err
			}
			cur.State = pb.StorageCacheState_STORAGE_CACHE_STATE_EVICTING
			return storage.PutCache(tx, pool, e.digest, e.fc, cur)
		})
		if err != nil {
			return err
		}
	}
	if c.crashAt("evict-intent") {
		return errCrashed
	}
	return c.rollEvict(ctx, root, e)
}

// rollEvict runs an eviction forward from whatever is durable: the move
// (E2) while the directory is still in cache/sha256 and still the
// eviction's (its entry is evicting, or has no record), the removal (E3)
// while a trash entry of the operation exists, then the terminal commit
// (E4), which removes the entry's record only while it is evicting.
func (c *Cache) rollEvict(ctx context.Context, root *fsx.Root, e *ev) error {
	err := c.rollEvictSteps(ctx, root, e)
	if err == nil || errors.Is(err, errCrashed) {
		return err
	}
	if c.recordFault(ctx, e.pool, err) {
		// A quarantine keeps its marker beside the hold reason, so that
		// the resumed eviction still uses the quarantine name.
		reason := holdFsync
		if isQuarantine(e.rec) && !guard.Off(guard.CacheHoldKeepsQuarantine) {
			reason = holdFsync + holdSep + reasonQuarantine
		}
		e.rec.SubStep, e.rec.HoldReason = pb.StorageSubStep_STORAGE_SUB_STEP_HOLD, reason
		dctx, cancel := c.detached(ctx)
		defer cancel()
		if cerr := c.commit(dctx, "evict-hold", func(tx *journal.Tx) error { return storage.PutInternalOp(tx, e.id, e.rec) }); cerr != nil {
			c.o.Log.Error(cerr, "record a held cache eviction", "pool", e.pool, "op", e.op)
		}
	}
	return err
}

func (c *Cache) rollEvictSteps(ctx context.Context, root *fsx.Root, e *ev) error {
	sha, err := root.OpenDir(dirSha256)
	if err != nil {
		return err
	}
	defer func() { _ = sha.Close() }()
	trash, err := root.OpenDir(dirTrash)
	if err != nil {
		return err
	}
	defer func() { _ = trash.Close() }()
	present, err := exists(root, path.Join(dirSha256, e.name))
	if err != nil {
		return err
	}
	if present {
		ours := true
		if e.parsed {
			rec, ok, err := c.cacheRecord(ctx, e.pool, e.digest, e.fc)
			if err != nil {
				return err
			}
			ours = !ok || rec.GetState() == pb.StorageCacheState_STORAGE_CACHE_STATE_EVICTING
		}
		if ours {
			c.trace("evict-trash:" + e.trashName)
			if err := fsx.Rename(sha, e.name, trash, e.trashName, fsx.RenameNoReplace); err != nil {
				return err
			}
			if err := c.syncPoint(sha, guard.CacheSyncEvictSha256); err != nil {
				return err
			}
			if err := c.syncPoint(trash, guard.CacheSyncEvictTrash); err != nil {
				return err
			}
		}
	}
	if c.crashAt("evict-renamed") {
		return errCrashed
	}
	removed := false
	for _, tn := range []string{e.op, e.op + quarantineSuffix} {
		ok, err := exists(root, path.Join(dirTrash, tn))
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		if err := c.rmtree(trash, tn, 0); err != nil {
			return err
		}
		removed = true
	}
	if removed {
		if err := c.syncPoint(trash, guard.CacheSyncEvictRmtree); err != nil {
			return err
		}
	}
	e.rec.SubStep = pb.StorageSubStep_STORAGE_SUB_STEP_DONE
	err = c.commitIndex(ctx, e.pool, "evict-done", func(tx *journal.Tx) error {
		if e.parsed {
			cur, ok, err := storage.GetCache(tx, e.pool, e.digest, e.fc)
			if err != nil {
				return err
			}
			if ok && cur.GetState() == pb.StorageCacheState_STORAGE_CACHE_STATE_EVICTING {
				if err := storage.DeleteCache(tx, e.pool, e.digest, e.fc); err != nil {
					return err
				}
			}
		}
		return storage.PutInternalOp(tx, e.id, e.rec)
	})
	if err != nil {
		return err
	}
	ae := AuditEvent{Event: e.event, Pool: e.pool, Op: e.op}
	if e.parsed {
		ae.Digest, ae.Format = fmt.Sprintf("%x", e.digest), e.rec.GetTarget().GetFormat()
	}
	c.audit(ae)
	return nil
}

func (c *Cache) cacheRecord(ctx context.Context, pool string, digest []byte, fc byte) (*pb.StorageCacheEntry, bool, error) {
	var rec *pb.StorageCacheEntry
	var ok bool
	err := c.o.Journal.View(ctx, func(tx *journal.Tx) error {
		var err error
		rec, ok, err = storage.GetCache(tx, pool, digest, fc)
		return err
	})
	if err != nil {
		return nil, false, fmt.Errorf("read the cache index: %w", err)
	}
	return rec, ok, nil
}

// internalOp is one agent-internal operation record.
type internalOp struct {
	id []byte
	op *pb.StorageOp
}

// openOps returns the pool's agent-internal operations that are not
// terminal (held ones included).
func (c *Cache) openOps(ctx context.Context, pool string) ([]internalOp, error) {
	var out []internalOp
	err := c.o.Journal.View(ctx, func(tx *journal.Tx) error {
		return tx.ForEach(storage.BucketInternal, nil, func(k, v []byte) error {
			op := &pb.StorageOp{}
			if err := protoUnmarshal(v, op); err != nil {
				return err
			}
			if op.GetPool() == pool && !storage.Terminal(op.GetSubStep()) {
				out = append(out, internalOp{id: append([]byte(nil), k...), op: op})
			}
			return nil
		})
	})
	if err != nil {
		return nil, fmt.Errorf("read the cache operations: %w", err)
	}
	return out, nil
}

// openOp reports whether the agent-internal operation id exists and is not
// terminal.
func (c *Cache) openOp(ctx context.Context, id []byte) (bool, error) {
	var open bool
	err := c.o.Journal.View(ctx, func(tx *journal.Tx) error {
		op, ok, err := storage.GetInternalOp(tx, id)
		open = ok && !storage.Terminal(op.GetSubStep())
		return err
	})
	if err != nil {
		return false, fmt.Errorf("read a cache operation: %w", err)
	}
	return open, nil
}

// finishEvictionOf finishes the open eviction of the entry name (its record
// is evicting). The caller holds the entry mutex.
func (c *Cache) finishEvictionOf(ctx context.Context, root *fsx.Root, pool, name string) error {
	ops, err := c.openOps(ctx, pool)
	if err != nil {
		return err
	}
	for _, o := range ops {
		if o.op.GetKind() == pb.StorageOpKind_STORAGE_OP_KIND_CACHE_EVICT && o.op.GetStagingName() == name {
			return c.resumeEvict(ctx, root, o)
		}
	}
	return fmt.Errorf("cache entry is evicting but no eviction operation is open")
}

func (c *Cache) resumeEvict(ctx context.Context, root *fsx.Root, o internalOp) error {
	e := newEv(o.op.GetPool(), o.op.GetStagingName(), o.id, o.op)
	e.trashName, e.event = e.op+quarantineSuffix, evRecovered
	if e.parsed {
		rec, ok, err := c.cacheRecord(ctx, e.pool, e.digest, e.fc)
		if err != nil {
			return err
		}
		if ok && rec.GetState() == pb.StorageCacheState_STORAGE_CACHE_STATE_EVICTING && !isQuarantine(o.op) {
			e.trashName = e.op
		}
	}
	c.trace("evict-resume:" + e.trashName)
	defer c.markBusy(e.op)()
	return c.rollEvict(ctx, root, e)
}

// cacheEntry is one entry of a pool's cache index.
type cacheEntry struct {
	name   string
	digest []byte
	fc     byte
	rec    *pb.StorageCacheEntry
}

// entries lists the pool's cache index.
func (c *Cache) entries(ctx context.Context, pool string) ([]cacheEntry, error) {
	k, err := storage.CacheKey(pool, make([]byte, sha256.Size), 0)
	if err != nil {
		return nil, fmt.Errorf("cache key of pool %q: %w", pool, err)
	}
	prefix := k[:len(k)-sha256.Size-1]
	var out []cacheEntry
	err = c.o.Journal.View(ctx, func(tx *journal.Tx) error {
		return tx.ForEach(storage.BucketCache, prefix, func(k, v []byte) error {
			if len(k) != len(prefix)+sha256.Size+1 {
				return nil
			}
			rec := &pb.StorageCacheEntry{}
			if err := protoUnmarshal(v, rec); err != nil {
				return err
			}
			d := append([]byte(nil), k[len(prefix):len(prefix)+sha256.Size]...)
			fc := k[len(k)-1]
			f, ok := formatOf(fc)
			if !ok {
				return nil
			}
			out = append(out, cacheEntry{name: entryName(d, f), digest: d, fc: fc, rec: rec})
			return nil
		})
	})
	if err != nil {
		return nil, fmt.Errorf("list the cache index: %w", err)
	}
	return out, nil
}

// pinned reports whether an entry must not be evicted: an image of it is
// open, or a storage operation that is not terminal names it in its intent
// (a disk preparation waiting for it or cloning from it).
func (c *Cache) pinned(ctx context.Context, pool, name string, digest []byte) (bool, error) {
	f := Format("")
	if _, ff, _, ok := parseEntryName(name); ok {
		f = ff
	}
	if !guard.Off(guard.CachePinHandle) {
		c.mu.Lock()
		n := c.pins[entryKey(pool, name)]
		c.mu.Unlock()
		if n > 0 {
			return true, nil
		}
	}
	if guard.Off(guard.CachePinIntent) {
		return false, nil
	}
	var pin bool
	err := c.o.Journal.View(ctx, func(tx *journal.Tx) error {
		return tx.ForEach(storage.BucketOps, nil, func(_, v []byte) error {
			op := &pb.StorageOp{}
			if err := protoUnmarshal(v, op); err != nil {
				return err
			}
			if !storage.Terminal(op.GetSubStep()) && op.GetPool() == pool && sameDigest(op, digest, f) {
				pin = true
			}
			return nil
		})
	})
	if err != nil {
		return true, fmt.Errorf("read the storage operations: %w", err)
	}
	return pin, nil
}

// Evict evicts least recently used entries of the pool while the cache is
// over its quota (the pool record's cache quota, a fifth of the filesystem
// when unset) or the pool's free space is below the low watermark. A pinned
// entry is never evicted. It returns the number of entries evicted.
func (c *Cache) Evict(ctx context.Context, pool string) (int, error) {
	root, err := c.o.Pools.Root(pool, false)
	if err != nil {
		return 0, fail(ReasonStorageNotReady, "")
	}
	free, total, err := c.o.Pools.Space(pool)
	if err != nil {
		return 0, fail(ReasonStorageNotReady, "")
	}
	var quota uint64
	if err := c.o.Journal.View(ctx, func(tx *journal.Tx) error {
		rec, ok, err := storage.GetPool(tx, pool)
		if ok {
			quota = rec.GetCacheQuotaBytes()
		}
		return err
	}); err != nil {
		return 0, fmt.Errorf("read pool %q: %w", pool, err)
	}
	if quota == 0 {
		quota = total / 5
	}
	low := total / 100 * uint64(c.o.LowWatermarkPercent) // #nosec G115 -- 1..100
	es, err := c.entries(ctx, pool)
	if err != nil {
		return 0, err
	}
	if c.h.afterList != nil {
		c.h.afterList()
	}
	var size uint64
	var live []cacheEntry
	for _, e := range es {
		if e.rec.GetState() == pb.StorageCacheState_STORAGE_CACHE_STATE_PUBLISHED {
			size += e.rec.GetRawSize()
			live = append(live, e)
		}
	}
	sort.SliceStable(live, func(i, j int) bool { return live[i].rec.GetLastUsedUnix() < live[j].rec.GetLastUsedUnix() })
	n := 0
	for _, e := range live {
		if size <= quota && free >= low {
			break
		}
		ok, err := c.evictOne(ctx, root, pool, e)
		if err != nil {
			return n, err
		}
		if ok {
			n++
			size = sat(size, e.rec.GetRawSize())
			free += e.rec.GetRawSize()
		}
	}
	return n, nil
}

// evictOne evicts one published entry unless it is pinned or changed.
func (c *Cache) evictOne(ctx context.Context, root *fsx.Root, pool string, e cacheEntry) (bool, error) {
	unlock := c.locks.lock(entryKey(pool, e.name))
	defer unlock()
	cur, ok, err := c.cacheRecord(ctx, pool, e.digest, e.fc)
	if err != nil || !ok || cur.GetState() != pb.StorageCacheState_STORAGE_CACHE_STATE_PUBLISHED {
		return false, err
	}
	if !bytes.Equal(cur.GetPublishOp(), e.rec.GetPublishOp()) && !guard.Off(guard.CacheEvictSameEntry) {
		// Replaced since the listing: another entry, maybe just used.
		return false, nil
	}
	pin, err := c.pinned(ctx, pool, e.name, e.digest)
	if err != nil || pin {
		return false, err
	}
	if err := c.evictLocked(ctx, root, pool, e.name, false, true); err != nil {
		return false, err
	}
	return true, nil
}

// CollectTrash removes cache/trash entries (evicted and quarantined
// directories) whose operation is terminal or unknown; an entry of an
// operation still open or running is kept. It returns the number removed.
func (c *Cache) CollectTrash(ctx context.Context, pool string) (int, error) {
	root, err := c.o.Pools.Root(pool, true)
	if err != nil {
		return 0, fail(ReasonStorageNotReady, "")
	}
	return c.collectTrash(ctx, root, pool)
}

func (c *Cache) collectTrash(ctx context.Context, root *fsx.Root, pool string) (int, error) {
	trash, err := root.OpenDir(dirTrash)
	if err != nil {
		return 0, fmt.Errorf("open the cache trash: %w", err)
	}
	defer func() { _ = trash.Close() }()
	names, err := trash.ReadDirNames()
	if err != nil {
		return 0, fmt.Errorf("list the cache trash: %w", err)
	}
	n := 0
	for _, name := range names {
		if id, ok := parseOpName(name); ok {
			if c.isBusy(opName(id)) {
				continue
			}
			open, err := c.openOp(ctx, id)
			if err != nil {
				return n, err
			}
			if open && !guard.Off(guard.CacheGCOpenOpKept) {
				continue
			}
		}
		if err := c.rmtree(trash, name, 0); err != nil {
			c.recordFault(ctx, pool, err)
			return n, fmt.Errorf("remove a cache trash entry: %w", err)
		}
		if err := c.syncPoint(trash, guard.CacheSyncGCTrash); err != nil {
			c.recordFault(ctx, pool, err)
			return n, err
		}
		n++
	}
	return n, nil
}

// Referenced reports whether a cache entry on the pool (cache/tmp or
// cache/trash) still carries the operation id: compaction keeps a finished
// internal operation's record until then. It is meant for the compaction
// options' Referenced hook.
func (c *Cache) Referenced(_ context.Context, pool string, opID []byte) (bool, error) {
	root, err := c.o.Pools.Root(pool, true)
	if err != nil {
		// A pool that cannot be read keeps every record.
		return true, nil //nolint:nilerr // keeping the record is the safe answer
	}
	op := opName(opID)
	for _, rel := range []string{path.Join(dirTmp, op), path.Join(dirTrash, op), path.Join(dirTrash, op+quarantineSuffix)} {
		ok, err := exists(root, rel)
		if err != nil || ok {
			return true, nil //nolint:nilerr // an unreadable entry keeps the record
		}
	}
	return false, nil
}

// ScrubResult reports a deep scrub pass.
type ScrubResult struct {
	// Checked counts the entries re-hashed.
	Checked int
	// Corrupt counts the entries quarantined.
	Corrupt int
}

// Scrub re-hashes every published entry of the pool against its recorded
// digest, one entry at a time and at most at the configured rate, and
// quarantines an entry that differs (or no longer verifies). Hits only
// check identity and size; this is what catches bit rot. It never runs on a
// pool that is not ready.
func (c *Cache) Scrub(ctx context.Context, pool string) (ScrubResult, error) {
	return c.scrub(ctx, pool, false)
}

// PassScrub is the deep scrub of a pool's verification pass (an
// acknowledged fsync fault, a re-registration): the same scrub as Scrub, on
// a pool whose recovery runs (it is not ready until the pass ends). Every
// published entry is re-hashed; one that differs is quarantined, and an
// error (a read error records the pool's fault) fails the pass.
func (c *Cache) PassScrub(ctx context.Context, pool string) (ScrubResult, error) {
	return c.scrub(ctx, pool, true)
}

func (c *Cache) scrub(ctx context.Context, pool string, recovery bool) (ScrubResult, error) {
	var res ScrubResult
	root, err := c.o.Pools.Root(pool, recovery)
	if err != nil {
		return res, fail(ReasonStorageNotReady, "")
	}
	es, err := c.entries(ctx, pool)
	if err != nil {
		return res, err
	}
	for _, e := range es {
		if e.rec.GetState() != pb.StorageCacheState_STORAGE_CACHE_STATE_PUBLISHED {
			continue
		}
		bad, err := c.scrubOne(ctx, root, pool, e)
		if err != nil {
			return res, err
		}
		res.Checked++
		if bad {
			res.Corrupt++
		}
	}
	return res, nil
}

func (c *Cache) scrubOne(ctx context.Context, root *fsx.Root, pool string, e cacheEntry) (bool, error) {
	key := entryKey(pool, e.name)
	unlock := c.locks.lock(key)
	f, verr := c.openVerified(root, e.name, e.rec)
	if verr != nil {
		defer unlock()
		if !errors.Is(verr, errMismatch) {
			c.recordFault(ctx, pool, verr)
			return false, verr
		}
		return true, c.quarantineIfSame(ctx, root, pool, e)
	}
	c.mu.Lock()
	c.pins[key]++
	c.mu.Unlock()
	unlock()
	sum, herr := c.hash(ctx, f)
	_ = f.Close()
	c.mu.Lock()
	c.pins[key]--
	if c.pins[key] <= 0 {
		delete(c.pins, key)
	}
	c.mu.Unlock()
	if herr != nil {
		c.recordFault(ctx, pool, herr)
		return false, herr
	}
	if c.h.afterHash != nil {
		c.h.afterHash()
	}
	if bytes.Equal(sum, e.rec.GetRawSha256()) || guard.Off(guard.CacheScrubEvicts) {
		return false, nil
	}
	unlock = c.locks.lock(key)
	defer unlock()
	return true, c.quarantineIfSame(ctx, root, pool, e)
}

// quarantineIfSame quarantines the entry if its record is still the one
// that was checked. The caller holds the entry mutex.
func (c *Cache) quarantineIfSame(ctx context.Context, root *fsx.Root, pool string, e cacheEntry) error {
	cur, ok, err := c.cacheRecord(ctx, pool, e.digest, e.fc)
	if err != nil || !ok || cur.GetState() != pb.StorageCacheState_STORAGE_CACHE_STATE_PUBLISHED {
		return err
	}
	if !bytes.Equal(cur.GetPublishOp(), e.rec.GetPublishOp()) && !guard.Off(guard.CacheScrubSameEntry) {
		// Replaced since it was checked: the new entry was not.
		return nil
	}
	return c.evictLocked(ctx, root, pool, e.name, true, true)
}

// hash reads f at the scrub rate and returns its SHA-256.
func (c *Cache) hash(ctx context.Context, f *fsx.File) ([]byte, error) {
	h := sha256.New()
	buf := make([]byte, scrubChunk)
	start := time.Now()
	var off int64
	for {
		k, err := f.ReadAt(buf, off)
		if k > 0 {
			_, _ = h.Write(buf[:k])
			off += int64(k)
			if perr := c.pace(ctx, start, off); perr != nil {
				return nil, perr
			}
		}
		if errors.Is(err, io.EOF) || (err == nil && k == 0) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("read a cache image: %w", err)
		}
	}
	return h.Sum(nil), nil
}

// pace waits until reading done bytes since start keeps to the scrub rate.
func (c *Cache) pace(ctx context.Context, start time.Time, done int64) error {
	want := time.Duration(float64(done) / float64(c.o.ScrubBytesPerSecond) * float64(time.Second))
	wait := want - time.Since(start)
	if wait <= 0 {
		return nil
	}
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("scrub stopped: %w", ctx.Err())
	}
}

// Recover finishes or discards every cache operation of the pool that a
// crash or a fault left open, removes download scratch no open operation
// owns, quarantines entries with no record and collects the trash. It runs
// at start, after the pool's own checks and before the pool is ready (and
// again after an operator acknowledged a fault).
func (c *Cache) Recover(ctx context.Context, pool string) error {
	root, err := c.o.Pools.Root(pool, true)
	if err != nil {
		return fail(ReasonStorageNotReady, "")
	}
	ops, err := c.openOps(ctx, pool)
	if err != nil {
		return err
	}
	for _, o := range ops {
		switch o.op.GetKind() {
		case pb.StorageOpKind_STORAGE_OP_KIND_CACHE_PUBLISH:
			err = c.recoverPublish(ctx, root, o)
		case pb.StorageOpKind_STORAGE_OP_KIND_CACHE_EVICT:
			unlock := c.locks.lock(entryKey(pool, o.op.GetStagingName()))
			err = c.resumeEvict(ctx, root, o)
			unlock()
		default:
			continue
		}
		if err != nil {
			return fmt.Errorf("recover cache operation %s: %w", opName(o.id), err)
		}
	}
	if err := c.removeTmpGarbage(ctx, root, pool); err != nil {
		return err
	}
	if err := c.quarantineUnexplained(ctx, root, pool); err != nil {
		return err
	}
	_, err = c.collectTrash(ctx, root, pool)
	return err
}

// recoverPublish decides one open publish: before its publishing record
// (or held before it) the staging is removed and it ends not performed;
// from it on, the publish is rolled forward when the final or the staged
// image verifies against the recorded identity, and otherwise whatever
// exists is quarantined and it ends not performed (the cache is not visible
// to tenants; the image is fetched again on demand).
//
// A publish that may have run a conversion helper (any but a raw image)
// first has its helper leaf killed, and the kill confirmed, before anything
// is removed or moved: a conversion a crash interrupted may still run.
// Without a converter to kill it, the operation stays open and the
// recovery fails.
func (c *Cache) recoverPublish(ctx context.Context, root *fsx.Root, o internalOp) error {
	t := o.op.GetTarget()
	f := Format(t.GetFormat())
	fc, ok := f.code()
	p := &pub{pool: o.op.GetPool(), id: o.id, op: opName(o.id), rec: o.op, fc: fc}
	var digest [sha256.Size]byte
	parsed := ok && len(t.GetDigest()) == sha256.Size
	if parsed {
		copy(digest[:], t.GetDigest())
		p.name = entryName(digest[:], f)
		p.req = Request{Pool: p.pool, Digest: digest, Format: f}
		p.key = entryKey(p.pool, p.name)
		unlock := c.locks.lock(p.key)
		defer unlock()
	}
	defer c.markBusy(p.op)()
	if mayRunHelper(o.op) && !guard.Off(guard.StorageHelperKillFirst) {
		if err := c.killHelper(ctx, o.id); err != nil {
			return err
		}
	}
	tmp, err := root.OpenDir(dirTmp)
	if err != nil {
		return fmt.Errorf("open the cache scratch: %w", err)
	}
	defer func() { _ = tmp.Close() }()
	staged := o.op.GetStagedIdentity()
	if len(staged) == 0 || !parsed {
		if err := c.removeStaging(ctx, p.pool, tmp, p.op); err != nil {
			c.recordFault(ctx, p.pool, err)
			return err
		}
		return c.endNotPerformed(ctx, p, npRecovered)
	}
	rec, recorded, err := c.cacheRecord(ctx, p.pool, digest[:], fc)
	if err != nil {
		return err
	}
	if recorded && bytes.Equal(rec.GetPublishOp(), o.id) {
		p.rec.SubStep = pb.StorageSubStep_STORAGE_SUB_STEP_DONE
		return c.commit(ctx, "publish-done", func(tx *journal.Tx) error { return storage.PutInternalOp(tx, o.id, p.rec) })
	}
	if !recorded {
		ok, err := c.verifyAt(root, path.Join(dirSha256, p.name, imageName), staged[0])
		if err != nil {
			return err
		}
		if ok {
			if p.rawDigest, ok, err = c.rollForwardDigest(ctx, root, path.Join(dirSha256, p.name, imageName), p); err != nil {
				return err
			}
		}
		if ok {
			if err := c.commitDone(ctx, p); err != nil {
				return err
			}
			c.audit(AuditEvent{Event: evRecovered, Pool: p.pool, Op: p.op, Digest: fmt.Sprintf("%x", digest), Format: string(f), Detail: "publish rolled forward"})
			return nil
		}
		ok, err = c.verifyAt(root, path.Join(dirTmp, p.op, imageName), staged[0])
		if err != nil {
			return err
		}
		if ok {
			if p.rawDigest, ok, err = c.rollForwardDigest(ctx, root, path.Join(dirTmp, p.op, imageName), p); err != nil {
				return err
			}
		}
		if ok {
			if err := c.publishRename(ctx, root, tmp, p); err != nil {
				c.recordFault(ctx, p.pool, err)
				return err
			}
			if err := c.commitDone(ctx, p); err != nil {
				return err
			}
			c.audit(AuditEvent{Event: evRecovered, Pool: p.pool, Op: p.op, Digest: fmt.Sprintf("%x", digest), Format: string(f), Detail: "publish rolled forward"})
			return nil
		}
	}
	// Nothing verifies (or another operation's entry holds the name):
	// quarantine the staging, end not performed.
	if err := c.quarantineStaging(ctx, root, tmp, p); err != nil {
		c.recordFault(ctx, p.pool, err)
		return err
	}
	return c.endNotPerformed(ctx, p, npLost)
}

// verifyAt reports whether the file rel verifies against a staged identity.
// The roll-forward never trusts a file it did not verify.
func (c *Cache) verifyAt(root *fsx.Root, rel string, id *pb.StorageFileIdentity) (bool, error) {
	if guard.Off(guard.CacheRecoverVerify) {
		return true, nil
	}
	f, err := root.OpenFile(rel, unix.O_RDONLY|unix.O_NONBLOCK)
	if err != nil {
		if notExist(err) || errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR) {
			return false, nil
		}
		return false, fmt.Errorf("open a staged cache image: %w", err)
	}
	defer func() { _ = f.Close() }()
	if err := c.verifyFile(f, id, id.GetSize()); err != nil {
		if errors.Is(err, errMismatch) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// quarantineStaging moves cache/tmp/<op> to cache/trash/<op>q, if it
// exists.
func (c *Cache) quarantineStaging(_ context.Context, root *fsx.Root, tmp *fsx.File, p *pub) error {
	ok, err := exists(root, path.Join(dirTmp, p.op))
	if err != nil || !ok {
		return err
	}
	trash, err := root.OpenDir(dirTrash)
	if err != nil {
		return err
	}
	defer func() { _ = trash.Close() }()
	if err := fsx.Rename(tmp, p.op, trash, p.op+quarantineSuffix, fsx.RenameNoReplace); err != nil {
		return err
	}
	if err := c.syncPoint(tmp, guard.CacheSyncRecoverQuarantineTmp); err != nil {
		return err
	}
	return c.syncPoint(trash, guard.CacheSyncRecoverQuarantineTrash)
}

// removeTmpGarbage removes cache/tmp entries no open operation owns (the
// scratch directory is never trusted at start).
func (c *Cache) removeTmpGarbage(ctx context.Context, root *fsx.Root, pool string) error {
	tmp, err := root.OpenDir(dirTmp)
	if err != nil {
		return fmt.Errorf("open the cache scratch: %w", err)
	}
	defer func() { _ = tmp.Close() }()
	names, err := tmp.ReadDirNames()
	if err != nil {
		return fmt.Errorf("list the cache scratch: %w", err)
	}
	for _, name := range names {
		if id, ok := parseOpName(name); ok && len(name) == 2*idLen {
			if c.isBusy(name) {
				continue
			}
			open, err := c.openOp(ctx, id)
			if err != nil {
				return err
			}
			if open {
				continue
			}
		}
		if guard.Off(guard.CacheRecoverTmpGarbage) {
			continue
		}
		if err := c.rmtree(tmp, name, 0); err != nil {
			c.recordFault(ctx, pool, err)
			return fmt.Errorf("remove cache scratch: %w", err)
		}
		if err := c.syncPoint(tmp, guard.CacheSyncRecoverTmp); err != nil {
			c.recordFault(ctx, pool, err)
			return err
		}
	}
	return nil
}

// quarantineUnexplained quarantines cache/sha256 entries that have no
// record (a pool restored with an entry the store never published, or a
// stray directory).
func (c *Cache) quarantineUnexplained(ctx context.Context, root *fsx.Root, pool string) error {
	sha, err := root.OpenDir(dirSha256)
	if err != nil {
		return fmt.Errorf("open the cache entries: %w", err)
	}
	names, err := sha.ReadDirNames()
	_ = sha.Close()
	if err != nil {
		return fmt.Errorf("list the cache entries: %w", err)
	}
	for _, name := range names {
		if d, _, fc, ok := parseEntryName(name); ok {
			_, recorded, err := c.cacheRecord(ctx, pool, d, fc)
			if err != nil {
				return err
			}
			if recorded {
				continue
			}
		}
		if guard.Off(guard.CacheRecoverUnexplained) {
			continue
		}
		unlock := c.locks.lock(entryKey(pool, name))
		err := c.evictLocked(ctx, root, pool, name, true, false)
		unlock()
		if err != nil {
			return fmt.Errorf("quarantine an unexplained cache entry: %w", err)
		}
	}
	return nil
}

// holdSep joins a hold reason and the eviction's own reason.
const holdSep = ";"

// isQuarantine reports whether an eviction quarantines its entry, also
// while it is held.
func isQuarantine(op *pb.StorageOp) bool {
	r := op.GetHoldReason()
	return r == reasonQuarantine || strings.HasSuffix(r, holdSep+reasonQuarantine)
}
