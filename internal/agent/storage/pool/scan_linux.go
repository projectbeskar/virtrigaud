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
	"errors"
	"fmt"
	"time"

	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/fsx"
)

// scanTimeout bounds a duplicate scan, including the wait for a scan still
// in flight.
const scanTimeout = 10 * time.Second

// scanSlot admits one duplicate-scan walk at a time in the process (see
// duplicates).
var scanSlot = make(chan struct{}, 1)

// errScanUnfinished reports a duplicate scan that did not finish in time.
// The pool is then not ready (DUPLICATE_POOL): a scan that cannot vouch for
// the absence of a clone never passes.
var errScanUnfinished = errors.New("pool: the duplicate-pool scan did not finish")

// errScanInFlight reports that another scan (perhaps one stuck on an
// unresponsive mount) held the scan slot for the whole wait. The pool is not
// ready either, with its own detail.
var errScanInFlight = errors.New("pool: another duplicate-pool scan is still in flight")

// duplicates counts the distinct mounted filesystems whose marker names
// poolUUID. The walk runs in one worker at a time in the process: a walk
// stuck in a system call (an unresponsive mount) holds the only slot until
// the call returns, so stuck walks never pile up. The caller (who may hold a
// pool mutex) waits at most scanTimeout for the slot, then at most
// scanTimeout for its own walk, whose bound starts only once it holds the
// slot.
func (m *Manager) duplicates(poolUUID string) (int, error) {
	walk := m.scanMounts
	if m.hooks.scan != nil {
		walk = m.hooks.scan
	}
	limit := scanTimeout
	if m.hooks.scanTimeout > 0 {
		limit = m.hooks.scanTimeout
	}
	type result struct {
		n   int
		err error
	}
	bounded := !guard.Off(guard.PoolScanBounded)
	afterSlot := !guard.Off(guard.PoolScanTimerAfterSlot)
	var walkTimer *time.Timer
	if !afterSlot {
		walkTimer = time.NewTimer(limit)
		defer walkTimer.Stop()
	}
	if bounded {
		wait := time.NewTimer(limit)
		select {
		case scanSlot <- struct{}{}:
			wait.Stop()
		case <-wait.C:
			if afterSlot {
				return 0, errScanInFlight
			}
			return 0, errScanUnfinished
		}
	} else {
		scanSlot <- struct{}{}
	}
	if afterSlot {
		walkTimer = time.NewTimer(limit)
		defer walkTimer.Stop()
	}
	ch := make(chan result, 1)
	go func() {
		defer func() { <-scanSlot }()
		n, err := walk(poolUUID)
		ch <- result{n, err}
	}()
	if !bounded {
		r := <-ch
		return r.n, r.err
	}
	select {
	case r := <-ch:
		return r.n, r.err
	case <-walkTimer.C:
		return 0, errScanUnfinished
	}
}

// checkDuplicates refuses (DUPLICATE_POOL) a pool whose UUID is on more
// than one mounted filesystem, or whose scan did not finish.
func (m *Manager) checkDuplicates(name, poolUUID string) error {
	n, err := m.duplicates(poolUUID)
	if errors.Is(err, errScanUnfinished) {
		return refused(name, ReasonDuplicatePool, "the duplicate-pool scan did not finish")
	}
	if errors.Is(err, errScanInFlight) {
		return refused(name, ReasonDuplicatePool, "another duplicate-pool scan is still in flight")
	}
	if err != nil {
		return err
	}
	if n > 1 && !guard.Off(guard.PoolDuplicateScan) {
		return refused(name, ReasonDuplicatePool, fmt.Sprintf("%d mounted filesystems carry this pool", n))
	}
	return nil
}

// scanMounts reads the marker of every mounted XFS or ext4 filesystem root
// visible in the agent's mount namespace (bind and repeated mounts of one
// filesystem count once) and counts those that name poolUUID. Only a marker
// that verifies, is owned by the agent's user or root, and sits in a mount
// root that is not group- or world-writable counts: anyone else could plant
// one to make a pool DUPLICATE_POOL. More than one means a block clone (a
// snapshot, a copied LUN) is mounted beside the pool, and every copy is
// DUPLICATE_POOL.
func (m *Manager) scanMounts(poolUUID string) (int, error) {
	mounts, err := m.o.Paths.readMounts()
	if err != nil {
		return 0, err
	}
	trusted := func(uid uint32) bool {
		return int(uid) == m.agentUID || uid == 0 || guard.Off(guard.PoolScanTrustedOwner)
	}
	seen := map[string]bool{}
	found := map[string]bool{}
	for _, mt := range mounts {
		if (mt.FSType != fsXFS && mt.FSType != fsExt4) || mt.Root != "/" || seen[mt.DevKey()] {
			continue
		}
		if guard.Off(guard.PoolScanSeenAfterInspect) {
			seen[mt.DevKey()] = true
		}
		names, inspected := m.markerNames(mt, poolUUID, trusted)
		if inspected {
			// A device whose entry could not be inspected (hidden by an
			// overmount, unopenable) is tried again through a later entry.
			seen[mt.DevKey()] = true
		}
		if names {
			found[mt.DevKey()] = true
		}
	}
	return len(found), nil
}

// markerNames reports whether the trusted marker at the root of the mount mt
// names poolUUID, and whether that mount's root was inspected at all. The
// opened directory must be that mount's root on that mount's device: a path
// something else was mounted over since the table was read (or that a later
// mount hides) is not inspectable, and the caller tries the device again
// through another entry.
func (m *Manager) markerNames(mt Mount, poolUUID string, trusted func(uint32) bool) (names, inspected bool) {
	r, err := fsx.OpenRoot(mt.MountPoint, fsx.Options{StrictPath: true})
	if err != nil {
		return false, false
	}
	defer func() { _ = r.Close() }()
	dir, err := r.Dir()
	if err != nil {
		return false, false
	}
	defer func() { _ = dir.Close() }()
	st, err := dir.Stat()
	if err != nil {
		return false, false
	}
	if !guard.Off(guard.PoolScanDevMatch) {
		maj, min, isRoot, err := m.scanIdentity(mt.MountPoint, dir, st)
		if err != nil || !isRoot || maj != mt.Major || min != mt.Minor {
			return false, false
		}
	}
	if st.Perm()&0o022 != 0 && !guard.Off(guard.PoolScanRootNotWritable) {
		return false, true
	}
	mk, err := readMarker(dir, trusted)
	return err == nil && mk.PoolUUID == poolUUID, true
}

// scanIdentity returns the device and mount-root attribute of a directory
// the scan opened.
func (m *Manager) scanIdentity(path string, dir *fsx.File, st fsx.Stat) (uint32, uint32, bool, error) {
	if m.hooks.scanIdentity != nil {
		return m.hooks.scanIdentity(path)
	}
	isRoot, err := dir.MountRoot()
	return st.DevMajor, st.DevMinor, isRoot, err
}
