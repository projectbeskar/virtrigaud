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
	"encoding/hex"
	"errors"
	"fmt"
	"path"
	"time"

	"golang.org/x/sys/unix"

	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/journal/journalpb"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/fsx"
)

// Image is a verified, published cache image, opened read-only for the
// requester to clone or copy. The entry cannot be evicted while it is open.
// Close it.
type Image struct {
	// File is the image, opened read-only and verified against its record.
	File *fsx.File
	// Size is the image's size in bytes.
	Size uint64
	// Digest is the source digest.
	Digest [sha256.Size]byte
	// Format is the SOURCE format, part of the entry's key; it never says
	// how to open File. File is always a raw image: a qcow2 source was
	// converted, and its bytes are raw and guest-controlled (they may even
	// look like a qcow2 or another format's header). Every consumer opens
	// File, and every disk made from it, explicitly as raw: never as qcow2,
	// never with format probing or auto-detection.
	Format Format

	release func()
}

// Close closes the file and drops the image's eviction pin.
func (i *Image) Close() error {
	if i.release != nil {
		i.release()
		i.release = nil
	}
	if err := i.File.Close(); err != nil {
		return fmt.Errorf("close cache image: %w", err)
	}
	return nil
}

// Acquire returns the image req names from the pool's cache, downloading
// and publishing it first when it is not there. A hit is verified against
// the entry's recorded identity; an entry that does not verify is moved to
// the trash and fetched again.
//
// A download is an agent-internal operation, not the requester's: concurrent
// requesters of one image join the same download, a requester's deadline or
// cancellation never stops it (the download is abandoned only when nobody
// has waited for it for the grace period), and its records belong to the
// cache. While it waits, the requester releases what it holds through w and
// takes it back afterwards (w may be nil for a requester holding nothing).
//
// Every error is a *Error with a closed reason, definite for the requester;
// when w's Reacquire fails its error is joined.
func (c *Cache) Acquire(ctx context.Context, req Request, w Waiter) (*Image, error) {
	fc, ok := req.Format.code()
	if !ok || !req.Format.supported(c.o.Converter != nil) {
		return nil, fail(ReasonFormatUnsupported, "")
	}
	m, err := c.o.Fetcher.Match(req.URL)
	if err != nil {
		return nil, err
	}
	// Downloads are keyed by the canonical URL: two spellings of one
	// source share a download.
	urlSum := sha256.Sum256([]byte(m.Canonical))
	for joins := 0; ; joins++ {
		img, fl, err := c.hitOrJoin(ctx, req, fc, m, urlSum, joins < maxJoins)
		if err != nil || img != nil {
			return img, err
		}
		if fl == nil {
			// Joined maxJoins downloads that all ended well, and still no
			// verified hit (each time evicted or replaced in between).
			return nil, fail(ReasonInternal, "")
		}
		released := false
		if w != nil && !guard.Off(guard.CacheWaiterReleases) {
			w.Release()
			released = true
		}
		if c.h.waiting != nil {
			c.h.waiting()
		}
		var werr error
		select {
		case <-fl.done:
			werr = fl.err
		case <-ctx.Done():
			werr = fail(ReasonDeadline, "")
		}
		c.leave(fl)
		if released {
			if rerr := w.Reacquire(ctx); rerr != nil {
				return nil, errors.Join(werr, fmt.Errorf("take back the requester's slot and lock: %w", rerr))
			}
		}
		if werr != nil {
			return nil, werr
		}
		if c.h.afterWait != nil {
			c.h.afterWait()
		}
	}
}

// maxJoins bounds the downloads one request waits for: an entry evicted (or
// quarantined) between a download's end and the requester's hit check is
// fetched again, a few times at most.
const maxJoins = 3

// hitOrJoin serves a verified hit, or joins (starting it when needed) the
// download of the entry from the requester's own URL; with join false it
// only checks for a hit and returns neither image nor download when there is
// none. It runs under the entry mutex.
//
// Downloads are keyed by the entry and the digest of the URL: requesters of
// one image through the same URL share a download, and a requester never
// inherits another's source (a wrong or slow URL another tenant chose).
// Different URLs of one image download in parallel, within the per-pool
// limit, and the first to publish wins the name; the others find the entry
// recorded and discard their copy.
func (c *Cache) hitOrJoin(ctx context.Context, req Request, fc byte, m *Match, urlSum [sha256.Size]byte, join bool) (*Image, *flight, error) {
	name := entryName(req.Digest[:], req.Format)
	key := entryKey(req.Pool, name)
	unlock := c.locks.lock(key)
	defer unlock()
	root, err := c.o.Pools.Root(req.Pool, false)
	if err != nil {
		return nil, nil, fail(ReasonStorageNotReady, "")
	}
	var rec *pb.StorageCacheEntry
	var ok bool
	if err := c.o.Journal.View(ctx, func(tx *journal.Tx) error {
		var err error
		rec, ok, err = storage.GetCache(tx, req.Pool, req.Digest[:], fc)
		return err
	}); err != nil {
		return nil, nil, fail(ReasonInternal, "")
	}
	if ok && rec.GetState() == pb.StorageCacheState_STORAGE_CACHE_STATE_EVICTING {
		// An eviction stopped after its intent: finish it before anything
		// else may use the name.
		if err := c.finishEvictionOf(ctx, root, req.Pool, name); err != nil {
			return nil, nil, fail(ReasonInternal, "")
		}
		ok = false
	}
	if ok && rec.GetState() == pb.StorageCacheState_STORAGE_CACHE_STATE_PUBLISHED {
		f, verr := c.openVerified(root, name, rec)
		if verr == nil {
			c.touch(ctx, req.Pool, req.Digest[:], fc, rec)
			c.audit(AuditEvent{Event: evHit, Pool: req.Pool, Digest: fmt.Sprintf("%x", req.Digest), Format: string(req.Format)})
			return c.pin(key, f, rec, req), nil, nil
		}
		if !errors.Is(verr, errMismatch) && !notExist(verr) {
			c.recordFault(ctx, req.Pool, verr)
			return nil, nil, fail(ReasonInternal, "")
		}
		if err := c.evictLocked(ctx, root, req.Pool, name, true, true); err != nil {
			return nil, nil, fail(ReasonInternal, "")
		}
	}
	if !join {
		return nil, nil, nil
	}
	fkey := key
	if !guard.Off(guard.CacheFlightPerURL) {
		fkey = key + "#" + hex.EncodeToString(urlSum[:])
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed && !guard.Off(guard.CacheClosedRefuses) {
		// Closing: no new download (Close may already be waiting).
		return nil, nil, fail(ReasonStorageNotReady, "")
	}
	fl := c.flights[fkey]
	if fl == nil {
		fctx, cancel := context.WithCancelCause(c.ctx)
		fl = &flight{key: fkey, entry: key, req: req, match: m, done: make(chan struct{}), cancel: cancel}
		c.flights[fkey] = fl
		c.wg.Add(1)
		go func() {
			defer c.wg.Done()
			err := c.runFlight(fctx, fl)
			c.mu.Lock()
			fl.err = err
			fl.req.URL, fl.match = "", nil
			delete(c.flights, fkey)
			c.mu.Unlock()
			close(fl.done)
			cancel(nil)
			if c.h.flightExit != nil {
				c.h.flightExit()
			}
		}()
	}
	fl.waiters++
	return nil, fl, nil
}

// pin hands out a verified image and pins its entry until it is closed.
func (c *Cache) pin(key string, f *fsx.File, rec *pb.StorageCacheEntry, req Request) *Image {
	c.mu.Lock()
	c.pins[key]++
	c.mu.Unlock()
	return &Image{File: f, Size: rec.GetRawSize(), Digest: req.Digest, Format: req.Format, release: func() {
		c.mu.Lock()
		c.pins[key]--
		if c.pins[key] <= 0 {
			delete(c.pins, key)
		}
		c.mu.Unlock()
	}}
}

// leave drops a waiter. When the last one leaves a download that still
// runs, the abandonment check is scheduled after the grace period.
func (c *Cache) leave(fl *flight) {
	c.mu.Lock()
	defer c.mu.Unlock()
	fl.waiters--
	if fl.waiters > 0 {
		return
	}
	select {
	case <-fl.done:
		return
	default:
	}
	fl.idleSince = time.Now()
	// The timer's callback only takes the cache lock and cancels the
	// download's context; it needs no cancellation of its own.
	time.AfterFunc(c.o.AbandonGrace, func() { c.checkAbandon(fl) })
}

// checkAbandon stops a download that has had no waiter for the whole grace
// period (a waiter that joined and left again restarted it).
func (c *Cache) checkAbandon(fl *flight) {
	c.mu.Lock()
	fullGrace := time.Since(fl.idleSince) >= c.o.AbandonGrace || guard.Off(guard.CacheAbandonFullGrace)
	idle := (fl.waiters == 0 && fullGrace) || guard.Off(guard.CacheAbandonOnlyUnwaited)
	abandon := idle && !guard.Off(guard.CacheAbandon)
	if abandon {
		fl.cancel(errAbandoned)
	}
	c.mu.Unlock()
	if c.h.abandonChecked != nil {
		c.h.abandonChecked(abandon)
	}
}

// touch refreshes an entry's last use, at most hourly; a failure only
// skews eviction order.
func (c *Cache) touch(ctx context.Context, pool string, digest []byte, fc byte, rec *pb.StorageCacheEntry) {
	now := c.o.Now()
	if now.Sub(time.Unix(rec.GetLastUsedUnix(), 0)) < lastUsedEvery {
		return
	}
	err := c.commitIndex(ctx, pool, "cache-touch", func(tx *journal.Tx) error {
		cur, ok, err := storage.GetCache(tx, pool, digest, fc)
		if err != nil || !ok || cur.GetState() != pb.StorageCacheState_STORAGE_CACHE_STATE_PUBLISHED {
			return err
		}
		cur.LastUsedUnix = now.Unix()
		return storage.PutCache(tx, pool, digest, fc, cur)
	})
	if err != nil {
		c.o.Log.Error(err, "refresh a cache entry's last use", "pool", pool)
	}
}

// openVerified opens an entry's image and verifies it against its record:
// a regular file, owned by the agent, mode 0400, one link, the recorded
// inode and birth time, the recorded stamp and size. It returns errMismatch
// for a file that does not verify.
func (c *Cache) openVerified(root *fsx.Root, name string, rec *pb.StorageCacheEntry) (*fsx.File, error) {
	// Non-blocking: a FIFO planted in the image's place must not block the
	// open under the entry mutex; the type is checked before any read.
	f, err := root.OpenFile(path.Join(dirSha256, name, imageName), unix.O_RDONLY|unix.O_NONBLOCK)
	if err != nil {
		if notExist(err) || errors.Is(err, unix.ELOOP) || errors.Is(err, fsx.ErrEscape) {
			return nil, fmt.Errorf("%w: %w", errMismatch, err)
		}
		return nil, err
	}
	if err := c.verifyFile(f, rec.GetFile(), rec.GetRawSize()); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

// verifyFile checks f against the recorded identity id and size.
func (c *Cache) verifyFile(f *fsx.File, id *pb.StorageFileIdentity, size uint64) error {
	st, err := f.Statx()
	if errors.Is(err, fsx.ErrNoBtime) {
		return fmt.Errorf("%w: no birth time", errMismatch)
	}
	if err != nil {
		return err
	}
	switch {
	case !st.IsRegular():
		return fmt.Errorf("%w: not a regular file", errMismatch)
	case (st.Ino != id.GetIno() || uint64(st.Btime.UnixNano()) != id.GetBtimeNs()) && !guard.Off(guard.CacheHitIdentity): // #nosec G115 -- a birth time is after 1970
		return fmt.Errorf("%w: another inode", errMismatch)
	case uint64(st.Size) != size && !guard.Off(guard.CacheHitSize): // #nosec G115 -- a size is not negative
		return fmt.Errorf("%w: size", errMismatch)
	case st.Perm() != imageMode && !guard.Off(guard.CacheHitMode):
		return fmt.Errorf("%w: mode", errMismatch)
	case int(st.UID) != c.o.AgentUID && !guard.Off(guard.CacheHitOwner):
		return fmt.Errorf("%w: owner", errMismatch)
	case st.Nlink != 1 && !guard.Off(guard.CacheHitNlink):
		return fmt.Errorf("%w: link count", errMismatch)
	}
	stamp, err := f.GetXattr(StampXattr)
	if errors.Is(err, fsx.ErrNoAttr) {
		stamp = nil
	} else if err != nil {
		return err
	}
	if string(stamp) != id.GetStamp() && !guard.Off(guard.CacheHitStamp) {
		return fmt.Errorf("%w: stamp", errMismatch)
	}
	return nil
}

// runFlight runs one internal publish within the pool's download limit and
// the publish deadline.
func (c *Cache) runFlight(ctx context.Context, fl *flight) error {
	if c.published(ctx, fl.req) {
		// Another download won while this one was being set up.
		return nil
	}
	if !guard.Off(guard.CacheFetchLimit) {
		sem := c.semFor(fl.req.Pool)
		if err := sem.Acquire(ctx); err != nil {
			if superseded(ctx) {
				return nil
			}
			return ctxFailure(ctx)
		}
		defer sem.Release()
	}
	pctx, stop := context.WithTimeout(ctx, c.o.PublishDeadline)
	defer stop()
	err := c.publish(pctx, fl)
	var ce *Error
	if err != nil && !errors.As(err, &ce) {
		c.o.Log.Error(err, "image cache publish stopped", "pool", fl.req.Pool)
		return fail(ReasonInternal, "")
	}
	return err
}

// errSuperseded is the cancellation cause of a download whose image another
// download of the same entry (from another URL) has published.
var errSuperseded = errors.New("image download superseded")

// superseded reports whether ctx was cancelled because another download
// published the image: the download ends without error and its waiters
// find the published entry.
func superseded(ctx context.Context) bool {
	return errors.Is(context.Cause(ctx), errSuperseded)
}

// published reports whether the request's entry is recorded: a download
// that has not taken a slot or reserved space yet then stops.
func (c *Cache) published(ctx context.Context, req Request) bool {
	fc, _ := req.Format.code()
	ok, err := c.entryRecorded(ctx, req.Pool, req.Digest[:], fc)
	return err == nil && ok
}

// supersede cancels the other running downloads of an entry once one of
// them has published it.
func (c *Cache) supersede(entry, own string) {
	if guard.Off(guard.CacheCancelSuperseded) {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for k, f := range c.flights {
		if f.entry == entry && k != own {
			f.cancel(errSuperseded)
		}
	}
}

// ctxFailure maps the end of a publish's context to a closed reason.
func ctxFailure(ctx context.Context) *Error {
	cause := context.Cause(ctx)
	switch {
	case errors.Is(cause, errAbandoned):
		return fail(ReasonFetchFailed, SubAbandoned)
	case errors.Is(cause, errSuperseded):
		return fail(ReasonFetchFailed, SubSuperseded)
	case errors.Is(cause, context.DeadlineExceeded):
		return fail(ReasonFetchFailed, SubTimeout)
	}
	return fail(ReasonInternal, "")
}

// shutdown reports whether ctx ended because the cache is closing: the
// operation then stops where it is, for recovery to finish.
func (c *Cache) shutdown(ctx context.Context) bool {
	return ctx.Err() != nil && c.ctx.Err() != nil
}

// pub is the state of one internal publish.
type pub struct {
	pool  string
	name  string
	key   string
	fc    byte
	id    []byte
	op    string
	rec   *pb.StorageOp
	match *Match
	req   Request
	// flight is the key of the download that runs the publish.
	flight string
	// helper is set once a conversion helper may have been spawned for the
	// operation: its leaf is killed before the staging is removed.
	helper bool
	// rawDigest is the digest of the raw image published (the source
	// digest of a raw image, the hash of a converted one).
	rawDigest []byte
}

// publish downloads, verifies and publishes one image (the internal cache
// publish operation).
func (c *Cache) publish(ctx context.Context, fl *flight) error {
	req := fl.req
	fc, _ := req.Format.code()
	root, err := c.o.Pools.Root(req.Pool, false)
	if err != nil {
		return fail(ReasonStorageNotReady, "")
	}
	resp, err := c.o.Fetcher.Open(ctx, fl.match)
	if err != nil {
		if superseded(ctx) {
			return nil
		}
		if ctx.Err() != nil {
			return ctxFailure(ctx)
		}
		return err
	}
	defer resp.Close()
	if c.published(ctx, req) {
		return nil
	}
	expected := c.o.Fetcher.MaxBytes()
	if resp.Length >= 0 && uint64(resp.Length) <= expected {
		expected = uint64(resp.Length)
	}
	need := expected + c.o.HeadroomBytes
	res, release, err := c.reserve(req.Pool, need)
	if err != nil {
		return err
	}
	defer release()
	id, err := newID()
	if err != nil {
		return fail(ReasonInternal, "")
	}
	p := &pub{pool: req.Pool, name: entryName(req.Digest[:], req.Format), fc: fc, id: id, op: opName(id), match: fl.match, req: req, flight: fl.key}
	p.key = entryKey(p.pool, p.name)
	defer c.markBusy(p.op)()
	c.mu.Lock()
	waiters := fl.waiters
	c.mu.Unlock()
	urlSum := sha256.Sum256([]byte(fl.match.Canonical))
	p.rec = &pb.StorageOp{Kind: pb.StorageOpKind_STORAGE_OP_KIND_CACHE_PUBLISH, Pool: p.pool,
		SubStep: pb.StorageSubStep_STORAGE_SUB_STEP_INTENT, StagingName: p.op,
		Target:    &pb.StorageTarget{Digest: req.Digest[:], Format: string(req.Format), SizeBytes: expected},
		UrlSha256: urlSum[:], ReservedBytes: need, Waiters: uint32(waiters), OpId: id} // #nosec G115 -- a waiter count fits
	if c.h.beforeIntent != nil {
		c.h.beforeIntent(func() { fl.cancel(errSuperseded) })
	}
	if !guard.Off(guard.CacheIntentFirst) {
		if err := c.commit(ctx, "publish-intent", func(tx *journal.Tx) error { return storage.PutInternalOp(tx, id, p.rec) }); err != nil {
			// A download cancelled just before its intent (another URL
			// published the image, or it was abandoned) ends the way its
			// context ended, not as an internal error.
			if superseded(ctx) {
				return nil
			}
			if ctx.Err() != nil {
				return ctxFailure(ctx)
			}
			return fail(ReasonInternal, "")
		}
	}
	if c.crashAt("publish-intent") {
		return errCrashed
	}
	tmp, err := root.OpenDir(dirTmp)
	if err != nil {
		return c.failBeforePublishing(ctx, p, nil, err)
	}
	defer func() { _ = tmp.Close() }()
	dir, err := tmp.Mkdir(p.op, 0o700)
	if err != nil {
		return c.failBeforePublishing(ctx, p, tmp, err)
	}
	defer func() { _ = dir.Close() }()
	if err := c.syncPoint(tmp, guard.CacheSyncTmpMkdir); err != nil {
		return c.failBeforePublishing(ctx, p, tmp, err)
	}
	part, err := dir.CreateFile(partName, 0o600)
	if err != nil {
		return c.failBeforePublishing(ctx, p, tmp, err)
	}
	defer func() { _ = part.Close() }()
	n, err := resp.Stream(countingSink{f: part, res: res}, req.Digest)
	if err != nil {
		return c.failBeforePublishing(ctx, p, tmp, err)
	}
	// A qcow2 image is converted to raw now, still on the publish's own
	// context: an abandonment, the publish deadline or a shutdown stops the
	// conversion (the runner kills its helper leaf), and the staging is
	// discarded (or, at a shutdown, left to recovery, which kills the leaf
	// again before it removes anything).
	img := part
	p.rawDigest = req.Digest[:]
	if req.Format == FormatQCOW2 {
		out, err := c.convertImage(ctx, p, dir)
		if err != nil {
			return c.failBeforePublishing(ctx, p, tmp, err)
		}
		defer func() { _ = out.Close() }()
		// Agent-only before anything else touches or records it (no ACL,
		// nothing for the group or others, the agent's, one link): the
		// helper workload's slot uid could reach it while it ran.
		if err := c.agentOnly(out); err != nil {
			return c.failBeforePublishing(ctx, p, tmp, err)
		}
		// The converted image's own digest, which the publishing record
		// and the entry hold and the scrub checks. It is read while the
		// publish can still be cancelled: hashing a large sparse image
		// takes minutes, and a cancellation here is an ordinary discard
		// before the publishing record.
		if c.h.beforeHash != nil {
			c.h.beforeHash(func() { fl.cancel(errAbandoned) })
		}
		hctx := ctx
		if guard.Off(guard.CacheHashBeforeDetach) {
			hctx = context.WithoutCancel(ctx)
		}
		if p.rawDigest, err = hashImage(hctx, out); err != nil {
			return c.failBeforePublishing(ctx, p, tmp, err)
		}
		img = out
	}
	// The body is complete and verified: from here on the publish is not
	// abandoned and finishes on a bounded context of its own. A
	// cancellation now would strand a complete image in cache/tmp with its
	// intent open until the next start, and from the publishing record on
	// the only direction is forward.
	// No deadline either: the steps left are local (an fsync of the whole
	// image, which cannot be interrupted and may take long on a slow pool,
	// renames and short commits), and a deadline would only turn a slow but
	// successful fsync into a discarded image, again at every retry.
	if !guard.Off(guard.CachePublishDetached) {
		if guard.Off(guard.CachePostStreamUnbounded) {
			var cancel context.CancelFunc
			ctx, cancel = c.detached(ctx)
			defer cancel()
		} else {
			ctx = context.WithoutCancel(ctx)
		}
	}
	if c.h.afterStream != nil {
		c.h.afterStream(func() { fl.cancel(errAbandoned) })
	}
	if c.crashAt("publish-streamed") {
		return errCrashed
	}
	if img == part {
		if err := fsx.Rename(dir, partName, dir, imageName, fsx.RenameNoReplace); err != nil {
			return c.failBeforePublishing(ctx, p, tmp, err)
		}
	}
	stamp := stampPrefix + p.op
	// The stamp first: setting a user attribute needs write permission on
	// the inode, which the read-only mode takes away.
	if err := img.SetXattr(StampXattr, []byte(stamp)); err != nil {
		return c.failBeforePublishing(ctx, p, tmp, err)
	}
	if err := img.Chmod(imageMode); err != nil {
		return c.failBeforePublishing(ctx, p, tmp, err)
	}
	if err := c.syncPoint(img, guard.CacheSyncImage); err != nil {
		return c.failBeforePublishing(ctx, p, tmp, err)
	}
	if err := c.syncPoint(dir, guard.CacheSyncTmpOp); err != nil {
		return c.failBeforePublishing(ctx, p, tmp, err)
	}
	st, err := img.Statx()
	if err != nil {
		return c.failBeforePublishing(ctx, p, tmp, err)
	}
	size := n
	if img != part {
		size = uint64(st.Size) // #nosec G115 -- a size is not negative
	}
	p.rec.SubStep = pb.StorageSubStep_STORAGE_SUB_STEP_PUBLISHING
	p.rec.Target.SizeBytes = n
	p.rec.RawSha256 = p.rawDigest
	p.rec.StagedIdentity = []*pb.StorageFileIdentity{{Name: imageName, Ino: st.Ino, BtimeNs: uint64(st.Btime.UnixNano()), Stamp: stamp, Size: size}} // #nosec G115 -- after 1970
	if err := c.commit(ctx, "publish-publishing", func(tx *journal.Tx) error { return storage.PutInternalOp(tx, id, p.rec) }); err != nil {
		if guard.Off(guard.CachePublishingCommitCleanup) {
			return fail(ReasonInternal, "")
		}
		// Nothing was published: discard the staged image now rather than
		// leave it (and the intent) to the next start.
		p.rec.SubStep, p.rec.StagedIdentity = pb.StorageSubStep_STORAGE_SUB_STEP_INTENT, nil
		return c.failBeforePublishing(ctx, p, tmp, err)
	}
	if c.crashAt("publish-publishing") {
		return errCrashed
	}
	unlock := c.locks.lock(p.key)
	defer unlock()
	return c.finishPublish(ctx, root, tmp, p)
}

// finishPublish runs the publish rename and the terminal commit (under the
// entry mutex). From the publishing record on, the only direction is
// forward: a failure leaves the record for recovery.
func (c *Cache) finishPublish(ctx context.Context, root *fsx.Root, tmp *fsx.File, p *pub) error {
	exists, err := c.entryRecorded(ctx, p.pool, p.req.Digest[:], p.fc)
	if err != nil {
		return fail(ReasonInternal, "")
	}
	if exists {
		// Another operation's entry holds the name: this copy is not needed.
		return c.discardStaged(ctx, root, tmp, p, npExists)
	}
	if err := c.publishRename(ctx, root, tmp, p); err != nil {
		if c.recordFault(ctx, p.pool, err) {
			return c.hold(ctx, p)
		}
		if guard.Off(guard.CacheRenameFailureDiscards) {
			return fail(ReasonInternal, "")
		}
		// A failure that is not a fault comes before the rename took effect
		// (every fsync error is a fault): the staged image is still in
		// cache/tmp and is discarded now.
		c.o.Log.Error(err, "image cache publish rename failed", "pool", p.pool, "op", p.op)
		if derr := c.discardStaged(ctx, root, tmp, p, npRenameFailed); derr != nil {
			return derr
		}
		return fail(ReasonInternal, "")
	}
	if c.crashAt("publish-renamed") {
		return errCrashed
	}
	if err := c.commitDone(ctx, p); err != nil {
		return fail(ReasonInternal, "")
	}
	c.supersede(p.key, p.flight)
	c.audit(AuditEvent{Event: evPublished, Pool: p.pool, Op: p.op, Digest: fmt.Sprintf("%x", p.req.Digest), Format: string(p.req.Format), Source: p.match.SourceID})
	return nil
}

// entryRecorded reports whether the cache index has an entry for the key.
func (c *Cache) entryRecorded(ctx context.Context, pool string, digest []byte, fc byte) (bool, error) {
	var ok bool
	err := c.o.Journal.View(ctx, func(tx *journal.Tx) error {
		var err error
		_, ok, err = storage.GetCache(tx, pool, digest, fc)
		return err
	})
	if err != nil {
		return false, fmt.Errorf("read the cache index: %w", err)
	}
	return ok, nil
}

// publishRename moves cache/tmp/<op> to cache/sha256/<digest>.<format>. A
// name that is already taken has no record (the caller checked, under the
// entry mutex): it is quarantined to the trash and the rename retried once.
func (c *Cache) publishRename(ctx context.Context, root *fsx.Root, tmp *fsx.File, p *pub) error {
	sha, err := root.OpenDir(dirSha256)
	if err != nil {
		return err
	}
	defer func() { _ = sha.Close() }()
	err = fsx.Rename(tmp, p.op, sha, p.name, fsx.RenameNoReplace)
	if (errors.Is(err, unix.EEXIST) || errors.Is(err, unix.ENOTEMPTY)) && !guard.Off(guard.CachePublishQuarantineStale) {
		trash, terr := root.OpenDir(dirTrash)
		if terr != nil {
			return terr
		}
		defer func() { _ = trash.Close() }()
		if err := fsx.Rename(sha, p.name, trash, p.op+quarantineSuffix, fsx.RenameNoReplace); err != nil {
			return err
		}
		if err := c.syncPoint(sha, guard.CacheSyncQuarantineSha256); err != nil {
			return err
		}
		if err := c.syncPoint(trash, guard.CacheSyncQuarantineTrash); err != nil {
			return err
		}
		c.audit(AuditEvent{Event: evUnexplained, Pool: p.pool, Op: p.op, Digest: fmt.Sprintf("%x", p.req.Digest), Format: string(p.req.Format), Detail: "quarantined before publish"})
		err = fsx.Rename(tmp, p.op, sha, p.name, fsx.RenameNoReplace)
	}
	if err != nil {
		return err
	}
	if err := c.syncPoint(sha, guard.CacheSyncSha256Publish); err != nil {
		return err
	}
	return c.syncPoint(tmp, guard.CacheSyncTmpPublish)
}

// commitDone ends a publish: the operation done and the entry published,
// one transaction under the pool mutex (no marker bump: cache content is
// verified on use).
func (c *Cache) commitDone(ctx context.Context, p *pub) error {
	id := p.rec.GetStagedIdentity()[0]
	raw := p.rawDigest
	if raw == nil {
		raw = p.rec.GetTarget().GetDigest()
	}
	source := p.rec.GetTarget().GetSizeBytes()
	if source == 0 {
		source = id.GetSize()
	}
	entry := &pb.StorageCacheEntry{State: pb.StorageCacheState_STORAGE_CACHE_STATE_PUBLISHED,
		RawSha256: raw, RawSize: id.GetSize(), SourceSize: source,
		File:      &pb.StorageFileIdentity{Name: imageName, Ino: id.GetIno(), BtimeNs: id.GetBtimeNs(), Stamp: id.GetStamp(), Size: id.GetSize()},
		PublishOp: p.id, LastUsedUnix: c.o.Now().Unix()}
	p.rec.SubStep = pb.StorageSubStep_STORAGE_SUB_STEP_DONE
	return c.commitIndex(ctx, p.pool, "publish-done", func(tx *journal.Tx) error {
		if err := storage.PutInternalOp(tx, p.id, p.rec); err != nil {
			return err
		}
		return storage.PutCache(tx, p.pool, p.rec.GetTarget().GetDigest(), p.fc, entry)
	})
}

// failBeforePublishing ends a publish that failed before its publishing
// record: an fsync or I/O fault holds it (and the pool), a shutdown leaves
// it for recovery, anything else discards the staging and ends it not
// performed with a closed reason.
func (c *Cache) failBeforePublishing(ctx context.Context, p *pub, tmp *fsx.File, cause error) error {
	if c.recordFault(ctx, p.pool, cause) {
		return c.hold(ctx, p)
	}
	if errors.Is(cause, errCrashed) || c.shutdown(ctx) {
		return fail(ReasonInternal, "")
	}
	reason := fail(ReasonInternal, "")
	var ce *Error
	var se *SinkError
	switch {
	case errors.As(cause, &ce):
		reason = ce
	case errors.As(cause, &se) && noSpace(se.Err), noSpace(cause):
		reason = fail(ReasonInsufficientSpace, "")
	default:
		// A local error: its text names pool entries, never the source.
		c.o.Log.Error(cause, "image cache publish failed", "pool", p.pool, "op", p.op)
	}
	if ctx.Err() != nil {
		reason = ctxFailure(ctx)
	}
	np := string(reason.Reason)
	if reason.Sub != "" {
		np += "{" + reason.Sub + "}"
	}
	if reason.Sub == SubAbandoned {
		np = npAbandoned
	}
	if reason.Sub == SubSuperseded {
		np = npSuperseded
	}
	dctx, cancel := c.detached(ctx)
	defer cancel()
	if p.helper && !guard.Off(guard.StorageHelperKillFirst) {
		// A conversion helper may still hold the staging's files: kill its
		// leaf, and wait until it is empty, before anything is removed. A
		// kill that fails leaves the staging and the open intent to
		// recovery, which kills first again.
		if err := c.killHelper(dctx, p.id); err != nil {
			c.o.Log.Error(err, "image cache conversion helper not killed; the staging is left to recovery", "pool", p.pool, "op", p.op)
			if reason.Sub == SubSuperseded {
				return nil
			}
			return reason
		}
	}
	if tmp == nil {
		root, err := c.o.Pools.Root(p.pool, false)
		if err != nil {
			return reason
		}
		if tmp, err = root.OpenDir(dirTmp); err != nil {
			return reason
		}
		defer func() { _ = tmp.Close() }()
	}
	if err := c.removeStaging(dctx, p.pool, tmp, p.op); err != nil {
		if c.recordFault(dctx, p.pool, err) {
			return c.hold(dctx, p)
		}
		return reason
	}
	if err := c.endNotPerformed(dctx, p, np); err != nil {
		return reason
	}
	if reason.Sub == SubSuperseded {
		// Another download published the image: not a failure for the
		// waiters, who find the entry.
		return nil
	}
	return reason
}

// removeStaging removes cache/tmp/<op> and makes the removal durable.
func (c *Cache) removeStaging(_ context.Context, _ string, tmp *fsx.File, op string) error {
	if err := c.rmtree(tmp, op, 0); err != nil {
		return err
	}
	return c.syncPoint(tmp, guard.CacheSyncDiscardTmp)
}

// discardStaged ends a publish whose staged image is not needed.
func (c *Cache) discardStaged(ctx context.Context, _ *fsx.Root, tmp *fsx.File, p *pub, why string) error {
	if err := c.removeStaging(ctx, p.pool, tmp, p.op); err != nil {
		if c.recordFault(ctx, p.pool, err) {
			return c.hold(ctx, p)
		}
		return fail(ReasonInternal, "")
	}
	if err := c.endNotPerformed(ctx, p, why); err != nil {
		return fail(ReasonInternal, "")
	}
	return nil
}

// endNotPerformed commits the publish's terminal not-performed record.
func (c *Cache) endNotPerformed(ctx context.Context, p *pub, why string) error {
	p.rec.SubStep = pb.StorageSubStep_STORAGE_SUB_STEP_NOT_PERFORMED
	p.rec.HoldReason = why
	if err := c.commit(ctx, "publish-not-performed", func(tx *journal.Tx) error { return storage.PutInternalOp(tx, p.id, p.rec) }); err != nil {
		return err
	}
	c.audit(AuditEvent{Event: evNotPerformed, Pool: p.pool, Op: p.op, Digest: fmt.Sprintf("%x", p.rec.GetTarget().GetDigest()), Format: p.rec.GetTarget().GetFormat(), Reason: why})
	return nil
}

// hold records a publish in doubt after an fsync or I/O fault. The pool is
// latched; recovery decides the operation once an operator acknowledged the
// fault.
func (c *Cache) hold(ctx context.Context, p *pub) error {
	p.rec.SubStep = pb.StorageSubStep_STORAGE_SUB_STEP_HOLD
	p.rec.HoldReason = holdFsync
	dctx, cancel := c.detached(ctx)
	defer cancel()
	if err := c.commit(dctx, "publish-hold", func(tx *journal.Tx) error { return storage.PutInternalOp(tx, p.id, p.rec) }); err != nil {
		c.o.Log.Error(err, "record a held cache publish", "pool", p.pool, "op", p.op)
	}
	c.audit(AuditEvent{Event: evHeld, Pool: p.pool, Op: p.op, Reason: holdFsync})
	return fail(ReasonStorageNotReady, "")
}

// sameDigest reports whether an operation targets the digest and format.
func sameDigest(op *pb.StorageOp, digest []byte, f Format) bool {
	return bytes.Equal(op.GetTarget().GetDigest(), digest) && op.GetTarget().GetFormat() == string(f)
}
