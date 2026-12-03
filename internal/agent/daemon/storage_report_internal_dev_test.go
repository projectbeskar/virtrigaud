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
	"errors"
	"math"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"google.golang.org/protobuf/proto"

	"github.com/projectbeskar/virtrigaud/internal/agent/config"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/journal/journalpb"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal/journaltest"
	"github.com/projectbeskar/virtrigaud/internal/agent/server"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/binding"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/pool"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

type fakeReportPools struct {
	st    map[string]pool.Status
	space map[string][2]uint64
	// busy pools have their mutex held: SpaceNoWait reports ok false.
	busy map[string]bool
	// block, when set, makes SpaceNoWait wait on it (a wedged file system).
	block chan struct{}
}

func (f fakeReportPools) PoolStatus(name string) (pool.Status, bool) {
	s, ok := f.st[name]
	return s, ok
}
func (f fakeReportPools) SpaceNoWait(name string) (uint64, uint64, bool, error) {
	if f.block != nil {
		<-f.block
	}
	if f.busy[name] {
		return 0, 0, false, nil
	}
	s, ok := f.space[name]
	if !ok {
		return 0, 0, true, errors.New("pool not open")
	}
	return s[0], s[1], true, nil
}

type fakeReserved map[string]uint64

func (f fakeReserved) Reserved(name string) uint64 { return f[name] }

// reportConfig has the default pool second in configuration order.
func reportConfig() *config.StorageConfig {
	return &config.StorageConfig{Pools: []config.StoragePool{{Name: "bulk", Path: "/srv/pools/bulk"}, {Name: "fast", Path: "/srv/pools/fast"},
		{Name: "spare", Path: "/srv/pools/spare"}}, DefaultPool: "fast"}
}

const gib = uint64(1) << 30

// testClock is a settable clock, safe for concurrent reads.
type testClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *testClock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }

func (c *testClock) set(t time.Time) { c.mu.Lock(); defer c.mu.Unlock(); c.t = t }

// reportPools are three pools: fast (default, ready, xfs), bulk (ready,
// below the headroom) and spare (recovery failed, a path in its detail).
func reportPools() fakeReportPools {
	return fakeReportPools{
		st: map[string]pool.Status{
			"fast":  {Name: "fast", Path: "/srv/pools/fast", Ready: true, Reason: pool.ReasonReady, FSType: "xfs", Reflink: true},
			"bulk":  {Name: "bulk", Path: "/srv/pools/bulk", Ready: true, Reason: pool.ReasonReady, FSType: "fuse.weird"},
			"spare": {Name: "spare", Path: "/srv/pools/spare", Reason: pool.ReasonRecoveryFailed, Detail: "/srv/pools/spare/bindings"},
		},
		space: map[string][2]uint64{"fast": {40 * gib, 100 * gib}, "bulk": {gib / 2, 10 * gib}},
		busy:  map[string]bool{},
	}
}

// newTestReporter is a reporter over pools with fixed counts (no store).
func newTestReporter(pools fakeReportPools, clock *testClock) *storageReporter {
	r := newStorageReporter(reportConfig(), pools, fakeReserved{"fast": 10 * gib}, nil, clock.now, logr.Discard())
	r.counts = map[string]poolCounts{"fast": {bindings: 5, held: 2, cacheBytes: 3 * gib}, "spare": {bindings: 1, held: 4}}
	r.countsAt = clock.t
	return r
}

// TestStorageReport: the default pool comes first, the others in
// configuration order; a pool's reason is the contract's, never its detail
// or path; free space is the pool's less the downloads' reservations, at
// most the capacity; the allocatable bytes are the ready pools' free bytes
// less the headroom a new disk leaves; every report passes the contract's
// rules.
func TestStorageReport(t *testing.T) {
	clock := &testClock{t: time.Unix(1_800_000_000, 0)}
	r := newTestReporter(reportPools(), clock)
	r.refresh(context.Background())
	got := r.state(context.Background())

	names := []string{}
	for _, p := range got.Pools {
		names = append(names, p.GetName())
		raw, err := proto.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), "/") {
			t.Errorf("pool %s carries a path: %v", p.GetName(), p)
		}
	}
	if strings.Join(names, ",") != "fast,bulk,spare" {
		t.Fatalf("pool order %v, want the default pool first", names)
	}
	want := []*providerv1.StoragePoolState{
		{Name: "fast", State: providerv1.StoragePoolReadiness_STORAGE_POOL_READINESS_READY, FsType: "xfs", Reflink: true,
			CapacityBytes: 100 * gib, FreeBytes: 30 * gib, CacheBytes: 3 * gib, Bindings: 5, HeldBindings: 2},
		{Name: "bulk", State: providerv1.StoragePoolReadiness_STORAGE_POOL_READINESS_READY, CapacityBytes: 10 * gib, FreeBytes: gib / 2},
		{Name: "spare", State: providerv1.StoragePoolReadiness_STORAGE_POOL_READINESS_NOT_READY, Reason: hostidentity.StoragePoolRecovering,
			Bindings: 1, HeldBindings: 1},
	}
	for i := range want {
		if !proto.Equal(got.Pools[i], want[i]) {
			t.Errorf("pool %d = %v, want %v", i, got.Pools[i], want[i])
		}
	}
	// bulk's free space is below the headroom: it adds nothing.
	if wantAlloc := int64(30*gib - binding.DefaultHeadroomBytes); got.AllocatableBytes != wantAlloc {
		t.Errorf("allocatable %d, want %d", got.AllocatableBytes, wantAlloc)
	}
	if err := hostidentity.VerifyStorage(&providerv1.HostStorage{RequestedVersion: 1, Version: 1, Pools: got.Pools}, 1,
		hostidentity.StorageAgentAPIVersion); err != nil {
		t.Fatalf("the report breaks the contract: %v", err)
	}
}

// TestStorageReportBusyPool: a pool whose mutex is held at a refresh keeps
// its last measured space for a while, then is reported not ready
// (RECOVERING) and no longer counts as allocatable.
func TestStorageReportBusyPool(t *testing.T) {
	clock := &testClock{t: time.Unix(1_800_000_000, 0)}
	pools := reportPools()
	r := newTestReporter(pools, clock)
	r.refresh(context.Background())
	pools.busy["fast"] = true
	clock.t = clock.t.Add(storageBusyMaxAge)
	r.countsAt = clock.t
	r.refresh(context.Background())
	got := r.state(context.Background())
	if got.Pools[0].GetState() != providerv1.StoragePoolReadiness_STORAGE_POOL_READINESS_READY || got.Pools[0].GetFreeBytes() != 30*gib {
		t.Fatalf("a briefly busy pool: %v", got.Pools[0])
	}
	clock.t = clock.t.Add(time.Second)
	r.countsAt = clock.t
	r.refresh(context.Background())
	got = r.state(context.Background())
	if got.Pools[0].GetState() != providerv1.StoragePoolReadiness_STORAGE_POOL_READINESS_NOT_READY ||
		got.Pools[0].GetReason() != hostidentity.StoragePoolRecovering || got.AllocatableBytes != 0 {
		t.Fatalf("a pool busy too long: %v, allocatable %d", got.Pools[0], got.AllocatableBytes)
	}
}

// TestStorageReportNeverBlocks: while a refresh is stuck (a pool's file
// system wedged under its mutex), reading the report returns at once from
// the snapshot; once the snapshot is too old every pool is reported not
// ready (guards storage-report-non-blocking, storage-report-stale-not-ready).
func TestStorageReportNeverBlocks(t *testing.T) {
	clock := &testClock{t: time.Unix(1_800_000_000, 0)}
	pools := reportPools()
	r := newTestReporter(pools, clock)
	r.refresh(context.Background())

	pools.block = make(chan struct{})
	defer close(pools.block)
	r.pools = pools
	stuck := make(chan struct{})
	go func() {
		defer close(stuck)
		r.refresh(context.Background()) // waits on the wedged pool
	}()
	read := func() server.StorageState {
		done := make(chan server.StorageState, 1)
		go func() { done <- r.state(context.Background()) }()
		select {
		case st := <-done:
			return st
		case <-time.After(5 * time.Second):
			t.Fatal("reading the storage report waited on the wedged pool")
			return server.StorageState{}
		}
	}
	if got := read(); got.Pools[0].GetState() != providerv1.StoragePoolReadiness_STORAGE_POOL_READINESS_READY {
		t.Fatalf("a recent snapshot: %v", got.Pools[0])
	}
	clock.set(clock.now().Add(storageReportMaxAge + time.Second))
	got := read()
	for _, p := range got.Pools {
		if p.GetState() != providerv1.StoragePoolReadiness_STORAGE_POOL_READINESS_NOT_READY || p.GetReason() != hostidentity.StoragePoolRecovering {
			t.Errorf("pool %v from a stale snapshot", p)
		}
	}
	if got.AllocatableBytes != 0 {
		t.Errorf("allocatable %d from a stale snapshot", got.AllocatableBytes)
	}
}

// TestStorageReportBeforeStart: before the storage is started every
// configured pool is reported not ready (RECOVERING), default first, with no
// space and nothing allocatable.
func TestStorageReportBeforeStart(t *testing.T) {
	got := (&agentStorage{sc: reportConfig()}).StorageState(context.Background())
	if len(got.Pools) != 3 || got.Pools[0].GetName() != "fast" || got.AllocatableBytes != 0 {
		t.Fatalf("report %+v", got)
	}
	for _, p := range got.Pools {
		if p.GetState() != providerv1.StoragePoolReadiness_STORAGE_POOL_READINESS_NOT_READY || p.GetReason() != hostidentity.StoragePoolRecovering ||
			p.GetCapacityBytes() != 0 {
			t.Errorf("pool %v before start", p)
		}
	}
}

// TestStorageReportBounded: at most hostidentity.MaxStoragePools pools, the
// default pool kept.
func TestStorageReportBounded(t *testing.T) {
	sc := &config.StorageConfig{DefaultPool: "last"}
	for i := 0; i < hostidentity.MaxStoragePools+3; i++ {
		sc.Pools = append(sc.Pools, config.StoragePool{Name: "p" + strings.Repeat("x", i)})
	}
	sc.Pools = append(sc.Pools, config.StoragePool{Name: "last"})
	got := notReadyReport(sc)
	if len(got.Pools) != hostidentity.MaxStoragePools || got.Pools[0].GetName() != "last" {
		t.Fatalf("%d pools, first %q", len(got.Pools), got.Pools[0].GetName())
	}
}

func TestSaturatingSums(t *testing.T) {
	if satAdd(math.MaxUint64-1, 5) != math.MaxUint64 || satAdd(2, 3) != 5 || satSub(2, 3) != 0 {
		t.Fatal("saturating arithmetic")
	}
}

// TestStorageCounts: one read of the store counts each pool's bindings (held
// ones apart) and the bytes of its published images; images being published
// or evicted do not count.
func TestStorageCounts(t *testing.T) {
	ctx := context.Background()
	j, err := journal.Open(ctx, storage.JournalOptions(journal.Options{Dir: journaltest.FastTempDir(t), FS: journaltest.NewMemFS(),
		OpenTimeout: 200 * time.Millisecond}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = j.Close() })
	if err := j.EstablishContinuity(ctx); err != nil {
		t.Fatal(err)
	}
	id := func(b byte) []byte { return []byte{b, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15} }
	digest := func(b byte) []byte { d := sha256.Sum256([]byte{b}); return d[:] }
	if _, err := j.Update(ctx, func(tx *journal.Tx) error {
		for i, b := range []*pb.StorageBinding{
			{Pool: "fast", State: pb.StorageBindingState_STORAGE_BINDING_STATE_LIVE},
			{Pool: "fast", State: pb.StorageBindingState_STORAGE_BINDING_STATE_HELD},
			{Pool: "fast", State: pb.StorageBindingState_STORAGE_BINDING_STATE_DELETING},
			{Pool: "bulk", State: pb.StorageBindingState_STORAGE_BINDING_STATE_HELD},
		} {
			if err := storage.PutBinding(tx, "vm-"+string(rune('a'+i)), id(byte(i)), b); err != nil {
				return err
			}
		}
		for i, e := range []struct {
			pool string
			e    *pb.StorageCacheEntry
		}{
			{"fast", &pb.StorageCacheEntry{State: pb.StorageCacheState_STORAGE_CACHE_STATE_PUBLISHED, RawSize: 100}},
			{"fast", &pb.StorageCacheEntry{State: pb.StorageCacheState_STORAGE_CACHE_STATE_PUBLISHED, RawSize: 50}},
			{"fast", &pb.StorageCacheEntry{State: pb.StorageCacheState_STORAGE_CACHE_STATE_PUBLISHING, RawSize: 1000}},
			{"bulk", &pb.StorageCacheEntry{State: pb.StorageCacheState_STORAGE_CACHE_STATE_EVICTING, RawSize: 7}},
			{"bulk", &pb.StorageCacheEntry{State: pb.StorageCacheState_STORAGE_CACHE_STATE_PUBLISHED, RawSize: 9}},
		} {
			if err := storage.PutCache(tx, e.pool, digest(byte(i)), 1, e.e); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	got, err := storageCounts(ctx, j)
	if err != nil {
		t.Fatal(err)
	}
	if got["fast"] != (poolCounts{bindings: 3, held: 1, cacheBytes: 150}) || got["bulk"] != (poolCounts{bindings: 1, held: 1, cacheBytes: 9}) {
		t.Fatalf("counts %+v", got)
	}
	if _, ok := cachePoolName([]byte{0, 9, 'x'}); ok {
		t.Error("a short cache key named a pool")
	}
}

// lockedPools is a poolReader whose status a test changes while the
// reporter runs.
type lockedPools struct {
	mu    sync.Mutex
	ready bool
}

func (l *lockedPools) PoolStatus(name string) (pool.Status, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.ready {
		return pool.Status{Name: name, Ready: true, Reason: pool.ReasonReady}, true
	}
	return pool.Status{Name: name, Reason: pool.ReasonFsyncFault}, true
}

func (l *lockedPools) SpaceNoWait(string) (uint64, uint64, bool, error) {
	return 40 * gib, 100 * gib, true, nil
}

// TestStorageReportRefreshesOnStatusChange: a pool status change (a latched
// fault) is in the report at once, not at the next periodic refresh.
func TestStorageReportRefreshesOnStatusChange(t *testing.T) {
	pools := &lockedPools{ready: true}
	changes := make(chan struct{}, 1)
	r := newStorageReporter(reportConfig(), pools, fakeReserved{}, nil, time.Now, logr.Discard())
	r.counts, r.countsAt = map[string]poolCounts{}, time.Now().Add(time.Hour)
	r.changes = changes
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); r.run(ctx) }()
	defer func() { cancel(); <-done }()
	waitFor := func(cond func() bool, what string) {
		t.Helper()
		deadline := time.Now().Add(time.Second) // well below storageReportEvery
		for !cond() {
			if time.Now().After(deadline) {
				t.Fatal(what)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	readyNow := func() bool {
		sn := r.snap.Load()
		return sn != nil && sn.state.Pools[0].GetState() == providerv1.StoragePoolReadiness_STORAGE_POOL_READINESS_READY
	}
	waitFor(readyNow, "the first refresh did not run")
	pools.mu.Lock()
	pools.ready = false
	pools.mu.Unlock()
	changes <- struct{}{}
	waitFor(func() bool {
		sn := r.snap.Load()
		return sn.state.Pools[0].GetReason() == hostidentity.StoragePoolFsyncFault
	}, "the latched fault was not reported before the periodic refresh")
}
