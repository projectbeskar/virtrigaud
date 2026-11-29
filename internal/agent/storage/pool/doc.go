//go:build virtrigaud_dev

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

// Package pool registers and guards the per-host agent's storage pools: a
// pool is the root of a mounted XFS or ext4 filesystem that holds the image
// cache and the per-VM disk bindings.
//
// The package owns everything about a pool that is not a binding or a cache
// entry:
//
//   - registration, an explicit local operator action through the agent's
//     root-only admin socket, audited with the peer's login uid and session;
//   - the identity probe: the filesystem UUID (never f_fsid), the identity of
//     the top-level block device the filesystem is mounted from (a dm UUID, an
//     md UUID, a disk WWN, an NVMe EUI or a virtio serial, plus the partition)
//     read from sysfs and udev's database without opening a device node;
//   - the duplicate-pool scan over every mounted filesystem;
//   - the capability probes (birth time, user xattrs, ACLs, no default ACL,
//     reflink, O_DIRECT, RENAME_NOREPLACE, one filesystem for every
//     subdirectory, project quotas, SELinux labels, OFD locks);
//   - the regulated profile's encryption check (a dm-crypt device in the
//     device chain);
//   - the sealed on-pool marker .vrtg-pool and its epoch: the marker is read
//     again before every bump, the first storage commit after a bump always
//     absorbs the new epoch, and the start-up decision table is total;
//   - latched faults (fsync errors and a marker changed under the agent),
//     sticky across restarts until an operator acknowledges them;
//   - re-registration after an identity change, with the foreign-host
//     take-over rule, and adoption of a pool whose records were lost (purge
//     with per-binding no-VMM evidence and write pins).
//
// Bindings, the image cache and their codecs live in later packages; this one
// leaves them seams: the marker bump (Manager.Bump), the repair commit
// (Manager.CommitRepair), fault recording (Manager.RecordFault) and the
// recovery hand-over (Manager.RecoveryDone).
//
// The whole package is part of the development build (virtrigaud_dev): no
// release binary links it. It is Linux-only; on other platforms Open returns
// an error wrapping ErrUnsupported.
package pool
