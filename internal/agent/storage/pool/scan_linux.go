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
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/fsx"
)

// duplicates counts the distinct mounted filesystems whose marker names
// poolUUID. Every mounted XFS or ext4 filesystem root visible in the
// agent's mount namespace is read once (bind and repeated mounts of one
// filesystem count once); a marker that does not verify is not counted.
// More than one means a block clone (a snapshot, a copied LUN) is mounted
// beside the pool, and every copy is DUPLICATE_POOL.
func (m *Manager) duplicates(poolUUID string) (int, error) {
	mounts, err := m.o.Paths.readMounts()
	if err != nil {
		return 0, err
	}
	seen := map[string]bool{}
	found := map[string]bool{}
	for _, mt := range mounts {
		if (mt.FSType != fsXFS && mt.FSType != fsExt4) || mt.Root != "/" || seen[mt.DevKey()] {
			continue
		}
		seen[mt.DevKey()] = true
		r, err := fsx.OpenRoot(mt.MountPoint, fsx.Options{})
		if err != nil {
			continue
		}
		dir, err := r.Dir()
		if err == nil {
			if mk, err := readMarker(dir); err == nil && mk.PoolUUID == poolUUID {
				found[mt.DevKey()] = true
			}
			_ = dir.Close()
		}
		_ = r.Close()
	}
	return len(found), nil
}
