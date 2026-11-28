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

// Package storage holds the per-host agent's durable storage records: the
// bookkeeping of pools, image cache entries, per-VM disk bindings and the
// storage operations that change them.
//
// The records are ordinary client records of the agent's operation store
// (package journal), in buckets of their own: same file, same record
// trailers, same chain. This package defines the buckets, their key layouts,
// typed access to them, the schema that raises the store's minimum reader,
// the discard hook that keeps a held operation explained when a retired
// enrolment's records are discarded, and the compaction rules. It does no
// file system work: nothing here touches a pool.
//
// # Buckets
//
//   - stor_pools: one record per registered pool. Never dropped; the epoch
//     high-water mark only grows.
//   - stor_ops: the sub-journal of one operation-store step, keyed by
//     enrolment, operation and sub-key. Sub-keys at or above CompensationFlag
//     are reserved for a later compensation of that step.
//   - stor_internal: operations the agent starts itself (cache publish,
//     eviction, trash collection), keyed by an agent-generated random
//     identifier. They are kept apart from stor_ops so that no enrolment id,
//     not even the all-zero one, can alias them.
//   - stor_bindings: one record per VM placement that has files on a pool.
//     Removed only together with the storage tombstone's existence.
//   - stor_tombstones: written at a delete's intent, before any destruction;
//     kept until the operation store's own VM tombstone exists.
//   - stor_cache: one record per image cache entry.
//
// # Layering
//
// The package reads the operation store's records only through the exported
// transaction helpers of package opstore (OpRunnableTx and friends), inside
// its own transactions, and never calls a method of opstore.Store: recovery
// holds the store's lock while it asks the executor, and a storage step runs
// under that call.
//
// # Secrets
//
// A record never holds request bytes, user data, a URL or a credential. A
// cache publish records the digest of its URL, not the URL.
package storage
