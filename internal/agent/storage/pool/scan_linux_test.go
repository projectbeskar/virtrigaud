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
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/projectbeskar/virtrigaud/internal/agent/storage/fsx"
)

// clone makes a directory beside the pool, mounted (in the synthetic mount
// table) as another filesystem, holding a copy of the pool's marker.
func (h *hx) clone(name string) string {
	h.t.Helper()
	dir := filepath.Join(filepath.Dir(h.dir), name)
	require.NoError(h.t, os.Mkdir(dir, 0o700))
	b, err := os.ReadFile(filepath.Join(h.dir, MarkerName))
	require.NoError(h.t, err)
	require.NoError(h.t, os.WriteFile(filepath.Join(dir, MarkerName), b, 0o600))
	h.extra = append(h.extra, fmt.Sprintf("%d 30 250:%d / %s rw - %s /dev/sd%s rw", 50+len(h.extra), 10+len(h.extra), dir, h.fstype, name))
	h.writeMounts()
	return dir
}

// A FIFO in a marker's place never stalls the agent: not on another mount
// (it is not counted) and not on the pool itself (MARKER_INVALID) (guard
// pool-marker-non-blocking).
func TestMarkerFIFODoesNotBlock(t *testing.T) {
	h := newHx(t)
	h.register()
	dir := filepath.Join(filepath.Dir(h.dir), "fifo")
	require.NoError(t, os.Mkdir(dir, 0o700))
	require.NoError(t, unix.Mkfifo(filepath.Join(dir, MarkerName), 0o600))
	r, err := fsx.OpenRoot(dir, fsx.Options{})
	require.NoError(t, err)
	defer func() { _ = r.Close() }()
	d, err := r.Dir()
	require.NoError(t, err)
	defer func() { _ = d.Close() }()
	done := make(chan error, 1)
	go func() {
		_, err := readMarker(d, func(uint32) bool { return true })
		done <- err
	}()
	select {
	case err := <-done:
		require.ErrorIs(t, err, ErrMarker, "a FIFO is not a marker")
	case <-time.After(5 * time.Second):
		t.Fatal("reading a FIFO marker blocked")
	}

	h.extra = []string{fmt.Sprintf("50 30 250:9 / %s rw - %s /dev/sdz rw", dir, h.fstype)}
	h.writeMounts()
	h.open()
	h.m.RecoveryDone()
	assert.Equal(t, ReasonReady, h.status().Reason, h.status().Detail)

	require.NoError(t, os.Remove(filepath.Join(h.dir, MarkerName)))
	require.NoError(t, unix.Mkfifo(filepath.Join(h.dir, MarkerName), 0o600))
	h.open()
	assert.Equal(t, ReasonMarkerInvalid, h.status().Reason)
}

// Only a marker owned by the agent's user (or root) counts in the scan, and
// the pool's own marker must be the agent's (guards pool-marker-owner,
// pool-scan-trusted-owner).
func TestMarkerOwnership(t *testing.T) {
	h := newHx(t)
	h.register()
	h.clone("copy")
	n, err := h.m.scanMounts(h.rec().GetPoolUuid())
	require.NoError(t, err)
	assert.Equal(t, 2, n, "the pool and its copy, both the agent's")
	h.m.agentUID = os.Geteuid() + 1 // the markers now belong to another user
	n, err = h.m.scanMounts(h.rec().GetPoolUuid())
	require.NoError(t, err)
	assert.Zero(t, n, "markers of another user are not counted")

	h.uid = os.Geteuid() + 1
	h.open()
	assert.Equal(t, ReasonMarkerInvalid, h.status().Reason, "the pool's own marker belongs to another user")
}

// A marker in a group- or world-writable mount root is not counted: anyone
// could have planted it (guard pool-scan-root-not-writable).
func TestScanIgnoresWritableRoot(t *testing.T) {
	h := newHx(t)
	h.register()
	dir := h.clone("open")
	require.NoError(t, os.Chmod(dir, 0o777))
	h.open()
	h.m.RecoveryDone()
	assert.Equal(t, ReasonReady, h.status().Reason, h.status().Detail)
	require.NoError(t, os.Chmod(dir, 0o755))
	h.open()
	h.m.RecoveryDone()
	assert.Equal(t, ReasonDuplicatePool, h.status().Reason)
}

// A scan that does not finish in time leaves the pool not ready, and the
// pool's checks do not wait for it longer than the bound; a scan still stuck
// holds the only slot, so stuck scans never pile up (guard
// pool-scan-bounded).
func TestScanIsBounded(t *testing.T) {
	h := newHx(t)
	h.register()
	release := make(chan struct{})
	defer close(release)
	var walks atomic.Int32
	h.h.scanTimeout = 100 * time.Millisecond
	h.h.scan = func(string) (int, error) {
		walks.Add(1)
		<-release
		return 1, nil
	}
	start := time.Now()
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.open()
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the pool's checks waited for a stuck scan")
	}
	assert.Less(t, time.Since(start), 3*time.Second)
	st := h.status()
	assert.Equal(t, ReasonDuplicatePool, st.Reason)
	assert.Equal(t, "the duplicate-pool scan did not finish", st.Detail)
	h.open()
	st = h.status()
	assert.Equal(t, ReasonDuplicatePool, st.Reason, "a second scan waits for the stuck one's slot, then gives up")
	assert.Equal(t, "another duplicate-pool scan is still in flight", st.Detail)
	assert.Equal(t, int32(1), walks.Load(), "only one walk runs at a time")
}

// The time bound of a scan starts once it holds the slot: a wait for
// another scan does not count against it (guard
// pool-scan-timer-after-slot).
func TestScanTimerStartsAfterTheSlot(t *testing.T) {
	h := newHx(t)
	h.register()
	h.h.scanTimeout = time.Second
	h.h.scan = func(string) (int, error) {
		time.Sleep(600 * time.Millisecond) // a slow walk
		return 1, nil
	}
	scanSlot <- struct{}{} // another scan holds the slot for a while
	go func() {
		time.Sleep(600 * time.Millisecond) // the other scan's duration
		<-scanSlot
	}()
	h.open()
	h.m.RecoveryDone()
	assert.Equal(t, ReasonReady, h.status().Reason, h.status().Detail)
}

// The scan reads a mount only when the opened directory is that mount's root
// on that mount's device: a path something else was mounted over since the
// table was read is skipped (guard pool-scan-dev-match).
func TestScanSkipsOvermountedPaths(t *testing.T) {
	h := newHx(t)
	h.register()
	dir := h.clone("over")
	h.open()
	h.m.RecoveryDone()
	require.Equal(t, ReasonDuplicatePool, h.status().Reason)
	h.scanOverride = map[string]Mount{dir: {Major: 251, Minor: 1, Root: "/"}}
	h.open()
	h.m.RecoveryDone()
	assert.Equal(t, ReasonReady, h.status().Reason, "another device at the path: skipped")
	h.scanOverride = map[string]Mount{dir: {Major: 250, Minor: 10, Root: "/sub"}}
	h.open()
	h.m.RecoveryDone()
	assert.Equal(t, ReasonReady, h.status().Reason, "not a mount root: skipped")
}

// A device whose first mount entry is hidden by an overmount is inspected
// through a later visible entry (a bind mount of it): the clone is counted
// (guard pool-scan-seen-after-inspect).
func TestScanTriesAHiddenDeviceThroughALaterEntry(t *testing.T) {
	h := newHx(t)
	h.register()
	hidden := filepath.Join(filepath.Dir(h.dir), "hidden")
	require.NoError(t, os.Mkdir(hidden, 0o700))
	bind := h.clone("bind") // a visible mount of the clone, listed second below
	h.extra = []string{
		fmt.Sprintf("60 30 250:10 / %s rw - %s /dev/sdc rw", hidden, h.fstype),
		fmt.Sprintf("61 30 250:10 / %s rw - %s /dev/sdc rw", bind, h.fstype),
	}
	h.writeMounts()
	h.scanOverride = map[string]Mount{hidden: {Major: 251, Minor: 1, Root: "/"}} // something else is mounted over it
	h.open()
	h.m.RecoveryDone()
	assert.Equal(t, ReasonDuplicatePool, h.status().Reason, "the clone is found through its visible entry")
}
