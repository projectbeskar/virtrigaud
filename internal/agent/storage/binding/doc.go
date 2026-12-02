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

// Package binding is the per-host agent's disk bindings: the per-VM
// directory vms/<vm-uid>/<binding>/ on a pool, holding the root disk (cloned
// or copied from the image cache), the create-time empty data disks, the
// NoCloud seed image and the sealed READY record that mirrors their
// identities.
//
// It is the storage API an executor calls from its operation steps. The API
// (Manager's exported methods, BindingSpec, StepRef, BootHandle and the
// errors) is frozen: the Cloud Hypervisor executor is written against it.
//
// # Operations
//
//   - PrepareBinding, the Create plan's prepare-storage step: a journalled
//     sub-protocol (intent, cache publish or hit, staging, READY, staged,
//     publishing, publish by rename, terminal with the pool marker bump).
//     The owning operation must still be executing in a current enrolment,
//     checked in the transaction that records the publish, together with
//     both tombstones.
//   - DeleteBinding, the Delete plan's storage-delete step: the storage
//     tombstone in the intent's transaction, the kill and positive no-VMM
//     evidence, a write pin on every file across the rename to the trash,
//     then removal and the terminal.
//   - GrowOffline, the Reconfigure plan's storage-grow step, and
//     RecordOnlineGrow, the record of a grow the VMM made: a journalled
//     sub-protocol (write-ahead intent, no-VMM evidence and a pin for an
//     offline grow, ftruncate only below the target, fsync of the disk, the
//     READY rewrite through READY.part, terminal with the pool marker bump).
//     A READY rewrite that does not fit on the pool is left pending on the
//     binding record and completed by the start-up verification pass.
//   - UndoCreate: the storage half of a compensation, reserved for the
//     operation store's compensation design (no tombstone).
//   - Verify (read-only) and Boot, which keeps the binding lock until the
//     VMM holds its own lock on the verified inodes (BootHandle).
//   - Recover, at agent start: every unfinished storage operation is
//     finished or discarded, from records only (a grow is completed when the
//     disk reached its target and is not performed when it did not).
//   - RetryHeldGrows (the maintenance loop), Boot and ResumeGrow (the
//     operator's resume-grow command) run a grow held for a retryable reason
//     again while the agent runs, on a ready pool, under the binding lock
//     after reading its record again there, never extending the disk. A
//     hard hold is never reopened: only a fenced Delete resolves it.
//
// # Files
//
// Every directory and file is owned by the agent. A disk or seed file is
// created exclusively, given its base mode with fchmod, stamped, and only
// then given the complete access ACL that lets the VM's unix uid open it
// (rw- for disks, r-- for the seed, an explicit mask; no default ACL
// anywhere); fchmod is never called after the ACL. Verification reads the
// ACL itself and requires that exact entry set, never the group bits of
// st_mode.
//
// # Results
//
// A step method returns nil when the effect is done, an error wrapping
// executor.ErrNotPerformed when it definitely did not happen (with a closed
// reason), and any other error, wrapping ErrInDoubt, when its outcome is in
// doubt (a hold). ResolvePrepare, DeleteGoal and GrowGoal map the durable
// sub-step to the executor's evidence: a hold or an unfinished sub-step is
// always unknown (or an error), never absent.
//
// A hold is durable: a re-run of the step with the same StepRef answers from
// it and never retries, even when the hold came from a transient failure (a
// deadline during the kill or the no-VMM evidence, for one). Resolving it
// takes a new operation (a fenced Delete) or an operator; a grow held for a
// retryable reason is also run again by the agent itself (above).
//
// # Secrets
//
// No record, log line, audit event or error holds the request's user data,
// meta data, network configuration or image URL.
//
// The package is part of the development build (virtrigaud_dev) and needs
// Linux (openat2, statx, OFD locks, POSIX ACLs): on other platforms it has
// no API at all.
package binding
