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
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/projectbeskar/virtrigaud/internal/agent/executor"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/journal/journalpb"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal/journaltest"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/fsx"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

const testPool = "pool-a"

// nopExec plans nothing; the cache tests need only the store.
type nopExec struct{}

func (nopExec) Plan(providerv1.OperationKind) ([]executor.Step, error) {
	return nil, executor.ErrUnsupportedKind
}
func (nopExec) Run(context.Context, executor.Operation, executor.Step) error { return nil }
func (nopExec) Inspect(context.Context, executor.Operation, executor.Step) (executor.Evidence, error) {
	return executor.EvidenceAbsent, nil
}
func (nopExec) Goal(context.Context, executor.Operation, executor.Step) (bool, error) {
	return false, nil
}

func rid() []byte {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return b
}

// fakePools is one pool directory with the cache layout, standing in for
// the pool layer.
type fakePools struct {
	t     *testing.T
	dir   string
	trace func(string)

	mu         sync.Mutex // the pool mutex
	smu        sync.Mutex // guards the fields below
	root       *fsx.Root
	ready      bool
	recovering bool
	free       uint64
	total      uint64
	faults     []error
	locked     atomic.Int32
}

func newFakePools(t *testing.T, trace func(string)) *fakePools {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "pool")
	require.NoError(t, os.Mkdir(dir, 0o711))
	for _, d := range []string{"cache", dirTmp, dirSha256, dirTrash} {
		require.NoError(t, os.Mkdir(filepath.Join(dir, d), 0o700))
	}
	skipWithoutFeatures(t, dir)
	p := &fakePools{t: t, dir: dir, trace: trace, ready: true, free: 1 << 40, total: 4 << 40}
	p.reopen()
	return p
}

// reopen opens a fresh root with a fresh latch: a restart, or an operator's
// acknowledgement of a fault.
func (p *fakePools) reopen() {
	p.smu.Lock()
	defer p.smu.Unlock()
	if p.root != nil {
		_ = p.root.Close()
	}
	r, err := fsx.OpenRoot(p.dir, fsx.Options{Trace: func(e fsx.Event) {
		if p.trace != nil && e.Rel != "" {
			p.trace("fs:" + e.Op + ":" + e.Rel)
		}
	}})
	require.NoError(p.t, err)
	p.root = r
	p.t.Cleanup(func() { _ = r.Close() })
}

func (p *fakePools) Root(name string, recovery bool) (*fsx.Root, error) {
	p.smu.Lock()
	defer p.smu.Unlock()
	if name != testPool {
		return nil, errors.New("no such pool")
	}
	if !p.ready && (!recovery || !p.recovering) {
		return nil, errors.New("pool not ready")
	}
	if err := p.root.Latch().Check(); err != nil {
		return nil, err
	}
	return p.root, nil
}

func (p *fakePools) Locked(_ string, fn func() error) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.locked.Add(1)
	return fn()
}

func (p *fakePools) Space(string) (uint64, uint64, error) {
	p.smu.Lock()
	defer p.smu.Unlock()
	return p.free, p.total, nil
}

func (p *fakePools) setSpace(free, total uint64) {
	p.smu.Lock()
	defer p.smu.Unlock()
	p.free, p.total = free, total
}

func (p *fakePools) RecordFault(_ context.Context, _ string, _ opstore.OpRef, cause error) error {
	p.smu.Lock()
	defer p.smu.Unlock()
	p.faults = append(p.faults, cause)
	_ = p.root.Latch().Record("io", "operation", cause)
	return nil
}

func (p *fakePools) faultCount() int {
	p.smu.Lock()
	defer p.smu.Unlock()
	return len(p.faults)
}

func (p *fakePools) setState(ready, recovering bool) {
	p.smu.Lock()
	defer p.smu.Unlock()
	p.ready, p.recovering = ready, recovering
}

// skipWithoutFeatures skips when the runner's filesystem lacks birth times
// or user extended attributes.
func skipWithoutFeatures(t *testing.T, dir string) {
	t.Helper()
	f := filepath.Join(dir, ".feature-probe")
	require.NoError(t, os.WriteFile(f, []byte("x"), 0o600))
	defer func() { _ = os.Remove(f) }()
	var stx unix.Statx_t
	if err := unix.Statx(unix.AT_FDCWD, f, 0, unix.STATX_BTIME, &stx); err != nil || stx.Mask&unix.STATX_BTIME == 0 {
		t.Skip("the runner's filesystem reports no birth time; covered by the testbed run")
	}
	if err := unix.Setxattr(f, "user.vrtg.t", []byte("1"), 0); err != nil {
		t.Skipf("the runner's filesystem has no user xattrs (%v); covered by the testbed run", err)
	}
}

// cx is a cache test harness: a store with the storage buckets, a fake pool,
// a loopback image server and a cache.
type cx struct {
	t     *testing.T
	f     *fx
	pools *fakePools
	s     *opstore.Store
	j     *journal.Store
	enrol []byte
	c     *Cache
	o     Options
	h     hooks

	mu     sync.Mutex
	events []string
	audits []AuditEvent
	logs   bytes.Buffer
	hits   map[string]int
	now    time.Time
}

func newCx(t *testing.T) *cx {
	t.Helper()
	x := &cx{t: t, hits: map[string]int{}, now: time.Unix(1_800_000_000, 0)}
	x.f = newFx(t)
	x.pools = newFakePools(t, x.record)
	x.openStore()
	x.h = hooks{trace: x.record}
	x.o = Options{Journal: x.j, Pools: x.pools, AgentUID: -1, HeadroomBytes: 1024,
		Audit: func(ev AuditEvent) { x.mu.Lock(); x.audits = append(x.audits, ev); x.mu.Unlock() },
		Log: funcr.New(func(prefix, args string) {
			x.mu.Lock()
			x.logs.WriteString(prefix + " " + args + "\n")
			x.mu.Unlock()
		}, funcr.Options{Verbosity: 9}),
		Now: func() time.Time { x.mu.Lock(); defer x.mu.Unlock(); return x.now }}
	x.open()
	return x
}

func (x *cx) openStore() {
	t := x.t
	x.enrol = rid()
	o := opstore.Options{Journal: storage.JournalOptions(journal.Options{Dir: journaltest.FastTempDir(t), FS: journaltest.NewMemFS(), OpenTimeout: 200 * time.Millisecond}),
		Executor: nopExec{}}
	s, err := opstore.Open(context.Background(), o)
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	require.NoError(t, s.EstablishContinuity(context.Background()))
	_, err = s.Recover(context.Background())
	require.NoError(t, err)
	require.NoError(t, s.Enrol(context.Background(), opstore.Enrolment{HostID: "host-1", ID: x.enrol, ProviderUID: "p", InstallID: rid(), StartEpoch: 2}))
	x.s, x.j = s, s.Journal()
}

// open (re)opens the cache with the current options and hooks.
func (x *cx) open() {
	x.t.Helper()
	if x.c != nil {
		x.c.Close()
	}
	o := x.o
	o.Fetcher = x.f.fetcher()
	c, err := openWith(o, x.h)
	require.NoError(x.t, err)
	x.c = c
	x.t.Cleanup(c.Close)
}

// restart simulates an agent restart: the cache is closed, the pool is
// reopened (fresh latch) in recovery, the cache recovers, the pool becomes
// ready.
func (x *cx) restart() {
	x.t.Helper()
	x.c.Close()
	x.h.crash = nil
	x.h.failSync = nil
	x.pools.reopen()
	x.pools.setState(false, true)
	x.c = nil
	x.open()
	require.NoError(x.t, x.c.Recover(context.Background(), testPool))
	x.pools.setState(true, false)
}

func (x *cx) record(ev string) {
	x.mu.Lock()
	x.events = append(x.events, ev)
	x.mu.Unlock()
}

func (x *cx) resetEvents() {
	x.mu.Lock()
	x.events = nil
	x.audits = nil
	x.mu.Unlock()
}

func (x *cx) trace() []string {
	x.mu.Lock()
	defer x.mu.Unlock()
	return append([]string(nil), x.events...)
}

func (x *cx) auditEvents() []AuditEvent {
	x.mu.Lock()
	defer x.mu.Unlock()
	return append([]AuditEvent(nil), x.audits...)
}

func (x *cx) hasAudit(event string) bool {
	for _, a := range x.auditEvents() {
		if a.Event == event {
			return true
		}
	}
	return false
}

func (x *cx) hitCount(path string) int {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.hits[path]
}

// serve serves img at path, counting requests.
func (x *cx) serve(path string, img []byte) {
	x.f.mux.HandleFunc(path, func(w http.ResponseWriter, _ *http.Request) {
		x.mu.Lock()
		x.hits[path]++
		x.mu.Unlock()
		w.Header().Set("Content-Length", strconv.Itoa(len(img)))
		_, _ = w.Write(img)
	})
}

// gate is a handler that sends the headers, then waits for open to be
// closed (or the request to end) before sending the body.
type gate struct {
	open    chan struct{}
	started chan struct{}
	ended   chan struct{}
	n       atomic.Int32
}

func (x *cx) serveGated(path string, img []byte) *gate {
	g := &gate{open: make(chan struct{}), started: make(chan struct{}, 16), ended: make(chan struct{}, 16)}
	x.f.mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
		g.n.Add(1)
		x.mu.Lock()
		x.hits[path]++
		x.mu.Unlock()
		w.Header().Set("Content-Length", strconv.Itoa(len(img)))
		w.WriteHeader(http.StatusOK)
		_ = http.NewResponseController(w).Flush()
		g.started <- struct{}{}
		select {
		case <-g.open:
			_, _ = w.Write(img)
		case <-r.Context().Done():
			g.ended <- struct{}{}
		}
	})
	return g
}

func (x *cx) req(path string, img []byte) Request {
	return Request{Pool: testPool, URL: x.f.url(path), Digest: sha256.Sum256(img), Format: FormatRaw}
}

func (x *cx) acquire(r Request) (*Image, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	return x.c.Acquire(ctx, r, nil)
}

func (x *cx) mustAcquire(r Request) *Image {
	x.t.Helper()
	img, err := x.acquire(r)
	if err != nil {
		x.mu.Lock()
		x.t.Logf("cache log:\n%s", x.logs.String())
		x.mu.Unlock()
	}
	require.NoError(x.t, err)
	return img
}

// cacheEntry returns the cache record of r's image.
func (x *cx) cacheEntry(r Request) (*pb.StorageCacheEntry, bool) {
	x.t.Helper()
	fc, _ := r.Format.code()
	var rec *pb.StorageCacheEntry
	var ok bool
	require.NoError(x.t, x.j.View(context.Background(), func(tx *journal.Tx) error {
		var err error
		rec, ok, err = storage.GetCache(tx, testPool, r.Digest[:], fc)
		return err
	}))
	return rec, ok
}

// internalOps returns every internal operation record.
func (x *cx) internalOps() []*pb.StorageOp {
	x.t.Helper()
	var out []*pb.StorageOp
	require.NoError(x.t, x.j.View(context.Background(), func(tx *journal.Tx) error {
		return tx.ForEach(storage.BucketInternal, nil, func(_, v []byte) error {
			op := &pb.StorageOp{}
			if err := protoUnmarshal(v, op); err != nil {
				return err
			}
			out = append(out, op)
			return nil
		})
	}))
	return out
}

// onlyOp returns the single internal operation of a kind.
func (x *cx) opsOf(kind pb.StorageOpKind) []*pb.StorageOp {
	var out []*pb.StorageOp
	for _, op := range x.internalOps() {
		if op.GetKind() == kind {
			out = append(out, op)
		}
	}
	return out
}

func (x *cx) path(rel ...string) string {
	return filepath.Join(append([]string{x.pools.dir}, rel...)...)
}

func (x *cx) names(rel string) []string {
	x.t.Helper()
	es, err := os.ReadDir(x.path(rel))
	require.NoError(x.t, err)
	var out []string
	for _, e := range es {
		out = append(out, e.Name())
	}
	return out
}

// requireOrder asserts that want appear in the trace in this order.
func requireOrder(t *testing.T, trace, want []string) {
	t.Helper()
	i := 0
	for _, ev := range trace {
		if i < len(want) && ev == want[i] {
			i++
		}
	}
	require.Equal(t, len(want), i, "missing or out of order: %v\ntrace:\n%s", want[min(i, len(want)-1)], strings.Join(trace, "\n"))
}

func (x *cx) setNow(t time.Time) {
	x.mu.Lock()
	x.now = t
	x.mu.Unlock()
}

func imageN(n int) []byte {
	return append(testImage(), []byte(fmt.Sprintf("image-%d", n))...)
}
