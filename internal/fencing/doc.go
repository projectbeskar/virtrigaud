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

// Package fencing is the manager's side of host-scoped fencing authority
// (development builds only): the leader-election lock whose Lease also
// carries one epoch counter per fencing Provider, the per-Provider floor
// record, initialised marker and retirement tombstone kept as ConfigMaps in
// the manager namespace, and the acquisition that commits a new epoch for a
// Provider at the start of a leadership term.
//
// The rules it keeps:
//
//   - Every write of an authority object is a JSON Patch whose server-side
//     "test" operations name the values the writer read; nothing is ever
//     written from a cached copy under a resourceVersion precondition alone,
//     so a stale cache (for example after an etcd restore that repeats
//     resourceVersions) cannot lower or rewrite a counter.
//   - The election lock (LeaseLock) never writes an epoch or the generation
//     annotation: only the acquisition does. A Provider's epoch annotation is
//     first written as a placeholder of 0, once its floor record exists and
//     before any reservation ("add" under holder and term-nonce tests: JSON
//     Patch cannot test for absence), so that a Lease that lost the
//     annotation is told apart from one that never committed an epoch.
//   - The floor record is raised before the Lease, and only raised.
//   - The initialised marker and the tombstone are created exclusively and
//     never updated; none of the objects is ever deleted by the manager.
//   - Authority objects are always read uncached, straight from the API
//     server.
//   - Whether a Provider is held is computed on every evaluation from the
//     objects, the external authority log and the manager's configuration;
//     it is never stored (a stored flag would be restored with etcd).
//
// The external authority log is an interface (AuthorityLog); ObjectLog is
// its backend on an object store with versioning and object lock, which
// must qualify (QualifyLogStore) before any Provider leaves held mode. A
// manager without a qualified log holds every fencing Provider.
package fencing
