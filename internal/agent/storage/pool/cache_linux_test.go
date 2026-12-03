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

package pool

import (
	"context"
	"crypto/sha256"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/cache"
)

// The pool manager is the image cache's pool layer.
var _ cache.Pools = (*Manager)(nil)

// loopResolver resolves every name to the loopback address.
type loopResolver struct{}

func (loopResolver) LookupNetIP(context.Context, string, string) ([]netip.Addr, error) {
	return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
}

// The cache works on a registered pool through the manager's seams: it
// refuses a pool that is not ready, publishes under the pool's cache/
// without changing the pool's state or epoch, and a fault it records makes
// the pool refuse further work.
func TestCacheOnARegisteredPool(t *testing.T) {
	h := newHx(t)
	img := append(make([]byte, 1<<17), []byte("image")...)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(img) }))
	defer srv.Close()
	_, portS, err := net.SplitHostPort(srv.Listener.Addr().String())
	require.NoError(t, err)
	port, err := strconv.Atoi(portS)
	require.NoError(t, err)
	al, err := cache.NewAllowList([]cache.Source{{ID: "test", Scheme: cache.SchemeHTTP, Host: "images.test", Port: port, PathPrefix: "/img/", AllowedCIDRs: []string{"127.0.0.1/32"}}})
	require.NoError(t, err)
	c, err := cache.Open(context.Background(), cache.Options{Journal: h.j, Pools: h.m, AgentUID: -1, HeadroomBytes: 1024,
		Fetcher: cache.NewFetcher(cache.FetchOptions{Allow: al, Resolver: loopResolver{}})})
	require.NoError(t, err)
	defer c.Close()
	req := cache.Request{Pool: testPool, URL: "http://images.test:" + portS + "/img/a.raw", Digest: sha256.Sum256(img), Format: cache.FormatRaw}

	_, err = c.Acquire(context.Background(), req, nil)
	r, _ := cache.ReasonOf(err)
	assert.Equal(t, cache.ReasonStorageNotReady, r, "the pool is not registered")
	_, err = h.m.Root(testPool, true)
	assert.Error(t, err)

	h.register()
	epoch := h.status().EpochHW
	free, total, err := h.m.Space(testPool)
	require.NoError(t, err)
	assert.Positive(t, total)
	assert.LessOrEqual(t, free, total)

	got, err := c.Acquire(context.Background(), req, nil)
	require.NoError(t, err)
	require.NoError(t, got.Close())
	fi, err := os.Stat(filepath.Join(h.dir, "cache", "sha256", fmtHex(req.Digest)+".raw", "image.raw"))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o400), fi.Mode().Perm())
	assert.Equal(t, ReasonReady, h.status().Reason)
	assert.Equal(t, epoch, h.status().EpochHW, "a cache publish never bumps the pool marker")
	require.NoError(t, c.Recover(context.Background(), testPool), "recovery has nothing to do")

	require.NoError(t, h.m.RecordFault(context.Background(), testPool, opstore.OpRef{}, syscall.EIO))
	_, err = h.m.Root(testPool, false)
	assert.Error(t, err, "a faulted pool refuses the cache")
	_, err = c.Acquire(context.Background(), req, nil)
	r, _ = cache.ReasonOf(err)
	assert.Equal(t, cache.ReasonStorageNotReady, r)
	assert.NoError(t, h.m.Locked(testPool, func() error { return nil }))
}

func fmtHex(d [sha256.Size]byte) string {
	const hexdigits = "0123456789abcdef"
	b := make([]byte, 0, 2*len(d))
	for _, x := range d {
		b = append(b, hexdigits[x>>4], hexdigits[x&15])
	}
	return string(b)
}

// TestSpaceNoWait: while the pool's mutex is held (a commit or an
// administration command in progress), SpaceNoWait returns at once with
// nothing read; once it is released it reads the space like Space.
func TestSpaceNoWait(t *testing.T) {
	h := newHx(t)
	_, _, ok, err := h.m.SpaceNoWait(testPool)
	assert.True(t, ok)
	assert.Error(t, err, "an unregistered pool has no space to read")
	h.register()
	held, release := make(chan struct{}), make(chan struct{})
	go func() {
		_ = h.m.Locked(testPool, func() error {
			close(held)
			<-release
			return nil
		})
	}()
	<-held
	done := make(chan bool, 1)
	go func() {
		_, _, ok, _ := h.m.SpaceNoWait(testPool)
		done <- ok
	}()
	select {
	case ok := <-done:
		assert.False(t, ok, "nothing is read while the mutex is held")
	case <-time.After(5 * time.Second):
		t.Fatal("SpaceNoWait waited for the pool's mutex")
	}
	close(release)
	require.Eventually(t, func() bool {
		free, total, ok, err := h.m.SpaceNoWait(testPool)
		return ok && err == nil && total > 0 && free <= total
	}, 5*time.Second, 10*time.Millisecond)
	_, _, _, err = h.m.SpaceNoWait("other")
	assert.Error(t, err, "a pool that is not configured")
}

// TestStatusChangesSignalled: a fault latched on a ready pool signals
// StatusChanges at once (without waiting on anyone), so the storage report
// shows the pool not ready without waiting for its next periodic refresh.
func TestStatusChangesSignalled(t *testing.T) {
	h := newHx(t)
	h.register()
	h.m.RecoveryDone()
	require.True(t, h.status().Ready)
	select {
	case <-h.m.StatusChanges():
	default:
	}
	require.NoError(t, h.m.RecordFault(context.Background(), testPool, opstore.OpRef{}, syscall.EIO))
	select {
	case <-h.m.StatusChanges():
	case <-time.After(time.Second):
		t.Fatal("a latched fault did not signal a status change")
	}
	assert.False(t, h.status().Ready)
	assert.Equal(t, ReasonFsyncFault, h.status().Reason)
}
