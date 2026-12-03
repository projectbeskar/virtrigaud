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

package daemon

import (
	"context"
	"crypto/sha256"
	"math"
	"math/bits"
	"regexp"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr"
	"google.golang.org/protobuf/proto"

	"github.com/projectbeskar/virtrigaud/internal/agent/config"
	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/journal/journalpb"
	"github.com/projectbeskar/virtrigaud/internal/agent/server"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/binding"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/pool"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// The storage report is a snapshot, refreshed off the request path: a
// GetHostInfo only loads it (no lock, no file system access, no store read),
// so a pool whose mutex is held across a slow commit, or whose file system
// is wedged, never stalls the host's signed answers.
const (
	// storageReportEvery is how often the snapshot is refreshed (and it is
	// refreshed at once after a pool's recovery or verification pass).
	storageReportEvery = 5 * time.Second
	// storageCountsEvery is how often the binding and cache counts (one read
	// of the whole store) are taken again.
	storageCountsEvery = time.Minute
	// storageReportMaxAge is the age above which a snapshot is not served:
	// its refresh is stuck (a wedged file system), so every pool is reported
	// not ready (RECOVERING) until a refresh completes.
	storageReportMaxAge = 6 * storageReportEvery
	// storageBusyMaxAge is how long a pool whose mutex is busy at each
	// refresh keeps its last measured space; after that it is reported not
	// ready (RECOVERING).
	storageBusyMaxAge = 6 * storageReportEvery
)

// poolReader is what the storage report reads of the pool layer;
// *pool.Manager implements it. Neither method waits for a pool's mutex.
type poolReader interface {
	PoolStatus(name string) (pool.Status, bool)
	SpaceNoWait(name string) (free, total uint64, ok bool, err error)
}

// reservedReader is the space the running image downloads have reserved on
// a pool; *cache.Cache implements it without the pool's mutex.
type reservedReader interface {
	Reserved(pool string) uint64
}

// poolCounts are the binding and cache counts of one pool.
type poolCounts struct {
	bindings, held uint64
	cacheBytes     uint64
}

// poolSpace is the last space measured on a pool.
type poolSpace struct {
	free, total uint64
	at          time.Time
}

// storageSnapshot is one refresh of the report.
type storageSnapshot struct {
	at    time.Time
	state server.StorageState
}

// storageReporter keeps the storage report's snapshot. refresh is called by
// one goroutine at a time (run, or a test); state may be called by any.
type storageReporter struct {
	sc      *config.StorageConfig
	pools   poolReader
	cache   reservedReader
	journal *journal.Store
	now     func() time.Time
	log     logr.Logger

	snap atomic.Pointer[storageSnapshot]
	kick chan struct{}
	// changes is the pool layer's status-change signal (nil: none).
	changes <-chan struct{}

	// Owned by the refreshing goroutine.
	counts   map[string]poolCounts
	countsAt time.Time
	space    map[string]poolSpace
}

// newStorageReporter returns a reporter with no snapshot yet.
func newStorageReporter(sc *config.StorageConfig, pools poolReader, cache reservedReader, j *journal.Store, now func() time.Time,
	log logr.Logger) *storageReporter {
	return &storageReporter{sc: sc, pools: pools, cache: cache, journal: j, now: now, log: log,
		kick: make(chan struct{}, 1), space: map[string]poolSpace{}}
}

// reportFSTypeRE is a filesystem type the contract carries; another is
// reported as none.
var reportFSTypeRE = regexp.MustCompile(`^[a-z0-9]{0,16}$`)

// source is the agent's storage as the server's StorageSource; nil when the
// agent runs no local storage (the server then answers with no pools).
func (s *agentStorage) source() server.StorageSource {
	if s == nil {
		return nil
	}
	return s
}

// StorageState implements server.StorageSource from the snapshot, without
// waiting for anything. Before the storage is started (or when it failed to
// start: the cause is in the agent log), after it is closed, and while the
// snapshot is too old, every configured pool is reported not ready
// (RECOVERING) with no space.
func (s *agentStorage) StorageState(ctx context.Context) server.StorageState {
	r := s.reporter.Load()
	if r == nil {
		return notReadyReport(s.sc)
	}
	return r.state(ctx)
}

// kickReport asks for a refresh of the storage report now.
func (s *agentStorage) kickReport() {
	if r := s.reporter.Load(); r != nil {
		select {
		case r.kick <- struct{}{}:
		default:
		}
	}
}

// state returns the snapshot, or the not-ready report when there is none
// or it is older than storageReportMaxAge.
func (r *storageReporter) state(ctx context.Context) server.StorageState {
	if guard.Off(guard.StorageReportNonBlocking) {
		r.refresh(ctx)
	}
	sn := r.snap.Load()
	if sn == nil || (r.now().Sub(sn.at) > storageReportMaxAge && !guard.Off(guard.StorageReportStaleNotReady)) {
		return notReadyReport(r.sc)
	}
	return sn.state
}

// run refreshes the snapshot at once, then every storageReportEvery, on
// each kick and on each pool status change, until ctx ends.
func (r *storageReporter) run(ctx context.Context) {
	t := time.NewTicker(storageReportEvery)
	defer t.Stop()
	for {
		r.refresh(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-r.kick:
		case <-r.changes:
		}
	}
}

// refresh takes a new snapshot: the pools' status, their space without
// waiting for a pool's mutex, and the counts when they are older than
// storageCountsEvery.
func (r *storageReporter) refresh(ctx context.Context) {
	now := r.now()
	if r.counts == nil || now.Sub(r.countsAt) >= storageCountsEvery {
		counts, err := storageCounts(ctx, r.journal)
		if err != nil {
			r.log.V(1).Info("the storage counts could not be read; the last ones are kept", "error", err.Error())
		} else {
			r.counts, r.countsAt = counts, now
		}
	}
	r.snap.Store(&storageSnapshot{at: now, state: r.report(now)})
}

// notReadyReport is every configured pool, the default first, not ready
// (RECOVERING) with no space.
func notReadyReport(sc *config.StorageConfig) server.StorageState {
	var out server.StorageState
	for _, name := range reportOrder(sc) {
		out.Pools = append(out.Pools, &providerv1.StoragePoolState{Name: name,
			State: providerv1.StoragePoolReadiness_STORAGE_POOL_READINESS_NOT_READY, Reason: hostidentity.StoragePoolRecovering})
	}
	return out
}

// reportOrder is the configured pools, the default pool first and the
// others in configuration order, at most hostidentity.MaxStoragePools.
func reportOrder(sc *config.StorageConfig) []string {
	names := make([]string, 0, len(sc.Pools))
	if !guard.Off(guard.StorageDefaultFirst) {
		names = append(names, sc.DefaultPool)
	}
	for _, p := range sc.Pools {
		if p.Name != sc.DefaultPool || guard.Off(guard.StorageDefaultFirst) {
			names = append(names, p.Name)
		}
	}
	if len(names) > hostidentity.MaxStoragePools {
		names = names[:hostidentity.MaxStoragePools]
	}
	return names
}

// report is the storage state of the configured pools at now. A pool's
// reason is the contract's (pool.ContractReason), never its detail or path.
// A pool whose mutex is busy keeps its last measured space for
// storageBusyMaxAge, then is reported not ready (RECOVERING). The free space
// is the pool's less the running downloads' reservations. The allocatable
// bytes are the free bytes of the ready pools, each less
// binding.DefaultHeadroomBytes, summed without overflow.
func (r *storageReporter) report(now time.Time) server.StorageState {
	var out server.StorageState
	var alloc uint64
	for _, name := range reportOrder(r.sc) {
		ps := &providerv1.StoragePoolState{Name: name, State: providerv1.StoragePoolReadiness_STORAGE_POOL_READINESS_NOT_READY,
			Reason: hostidentity.StoragePoolRecovering}
		out.Pools = append(out.Pools, ps)
		st, ok := r.pools.PoolStatus(name)
		if !ok {
			continue
		}
		ps.Reason = pool.ContractReason(st)
		ready := st.Ready
		if reportFSTypeRE.MatchString(st.FSType) {
			ps.FsType = st.FSType
		}
		ps.Reflink = st.Reflink
		c := r.counts[name]
		ps.CacheBytes = c.cacheBytes
		ps.Bindings, ps.HeldBindings = clampUint32(c.bindings), clampUint32(min(c.held, c.bindings))
		free, total, got, err := r.pools.SpaceNoWait(name)
		switch {
		case got && err == nil:
			r.space[name] = poolSpace{free: free, total: total, at: now}
		case got:
			delete(r.space, name)
		}
		sp, known := r.space[name]
		if !known || now.Sub(sp.at) > storageBusyMaxAge {
			if ready {
				// Ready, but its space cannot be read: its mutex has been
				// busy too long, or the read fails. Not ready for placement.
				ps.Reason = hostidentity.StoragePoolRecovering
			}
			continue
		}
		if ready {
			ps.State, ps.Reason = providerv1.StoragePoolReadiness_STORAGE_POOL_READINESS_READY, ""
		}
		ps.CapacityBytes = sp.total
		ps.FreeBytes = min(satSub(sp.free, r.cache.Reserved(name)), sp.total)
		if ready && ps.FreeBytes > binding.DefaultHeadroomBytes {
			alloc = satAdd(alloc, ps.FreeBytes-binding.DefaultHeadroomBytes)
		}
	}
	out.AllocatableBytes = int64(min(alloc, math.MaxInt64)) // #nosec G115 -- clamped to MaxInt64
	return out
}

// satAdd is a+b, at most math.MaxUint64.
func satAdd(a, b uint64) uint64 {
	s, carry := bits.Add64(a, b, 0)
	if carry != 0 {
		return math.MaxUint64
	}
	return s
}

// satSub is a-b, at least 0.
func satSub(a, b uint64) uint64 {
	if a < b {
		return 0
	}
	return a - b
}

// clampUint32 is n, at most math.MaxUint32.
func clampUint32(n uint64) uint32 {
	return uint32(min(n, math.MaxUint32)) // #nosec G115 -- clamped
}

// storageCounts reads, in one read of the store, the bindings of each pool
// (held: a binding whose state is HELD) and the bytes of the images published
// in each pool's cache (summed without overflow). A record that does not
// decode is skipped: the counts are informational.
func storageCounts(ctx context.Context, j *journal.Store) (map[string]poolCounts, error) {
	out := map[string]poolCounts{}
	err := j.View(ctx, func(tx *journal.Tx) error {
		if err := tx.ForEach(storage.BucketBindings, nil, func(_, v []byte) error {
			b := &pb.StorageBinding{}
			if proto.Unmarshal(v, b) != nil {
				return nil
			}
			c := out[b.GetPool()]
			c.bindings++
			if b.GetState() == pb.StorageBindingState_STORAGE_BINDING_STATE_HELD {
				c.held++
			}
			out[b.GetPool()] = c
			return nil
		}); err != nil {
			return err
		}
		return tx.ForEach(storage.BucketCache, nil, func(k, v []byte) error {
			name, ok := cachePoolName(k)
			if !ok {
				return nil
			}
			e := &pb.StorageCacheEntry{}
			if proto.Unmarshal(v, e) != nil || e.GetState() != pb.StorageCacheState_STORAGE_CACHE_STATE_PUBLISHED {
				return nil
			}
			c := out[name]
			c.cacheBytes = satAdd(c.cacheBytes, e.GetRawSize())
			out[name] = c
			return nil
		})
	})
	return out, err
}

// cachePoolName is the pool name of a cache entry key (storage.CacheKey:
// lp(pool) || digest || format).
func cachePoolName(k []byte) (string, bool) {
	if len(k) < 2 {
		return "", false
	}
	n := int(k[0])<<8 | int(k[1])
	if n == 0 || len(k) != 2+n+sha256.Size+1 {
		return "", false
	}
	return string(k[2 : 2+n]), true
}
