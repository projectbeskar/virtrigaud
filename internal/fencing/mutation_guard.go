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

package fencing

// mutationGuard names a safety check of the fencing authority that a
// mutation test build can switch off, so that a test proves it notices the
// check's removal (as the manager's and the per-host agent's guards do). In
// every ordinary build mutationOff is a constant false and the compiler
// removes the branch; only a test binary built with the virtrigaud_mutation
// build tag reads the VIRTRIGAUD_MUTATION environment variable.
type mutationGuard string

// The fencing authority's mutation guards.
const (
	// guardLeaseRenewTests: the lock's Update tests the holder, the term
	// nonce, the lease transitions and the renew time it read.
	guardLeaseRenewTests mutationGuard = "fencing-lease-renew-tests"
	// guardFloorFirst: the floor record is raised before the Lease epoch is
	// committed.
	guardFloorFirst mutationGuard = "fencing-floor-first"
	// guardInitMarkerExclusive: the initialised marker is created
	// exclusively (an existing marker is never taken over).
	guardInitMarkerExclusive mutationGuard = "fencing-init-marker-exclusive"
	// guardUninitialisedHold: a Provider without an initialised marker
	// whose authority log holds anything but this install's genesis is
	// held, never re-initialised.
	guardUninitialisedHold mutationGuard = "fencing-uninitialised-hold"
	// guardLogHeadCompare: the authority log head must equal the floor
	// record's applied position (or be one absorbable record ahead).
	guardLogHeadCompare mutationGuard = "fencing-log-head-compare"
	// guardAbsorbOnlyOne: only a reservation at the current generation
	// exactly one position ahead is absorbed.
	guardAbsorbOnlyOne mutationGuard = "fencing-absorb-only-one"
	// guardRegionGuard: a counter at or above the next generation's region
	// is refused.
	guardRegionGuard mutationGuard = "fencing-region-guard"
	// guardTermLocal: nothing is written once the term may have ended
	// (last renew plus the lease duration, less a margin, on the boot
	// clock).
	guardTermLocal mutationGuard = "fencing-term-local"
	// guardEpochTests: the Lease epoch commit tests the holder, the term
	// nonce, the generation and the epoch it read.
	guardEpochTests mutationGuard = "fencing-epoch-tests"
	// guardFloorTests: a floor record write tests every field it read.
	guardFloorTests mutationGuard = "fencing-floor-tests"
	// guardEpochPlaceholder: a Provider's epoch annotation is written as a
	// placeholder before its first reservation.
	guardEpochPlaceholder mutationGuard = "fencing-epoch-placeholder"
	// guardLeaseLostHold: a Lease without the Provider's epoch annotation
	// while the log holds a reservation holds the Provider.
	guardLeaseLostHold mutationGuard = "fencing-lease-lost-hold"
	// guardFloorCoversLog: the floor record's issued counter must cover
	// every counter reserved up to its applied position.
	guardFloorCoversLog mutationGuard = "fencing-floor-covers-log"
	// guardAbsorbForeign: only a record of this install at the current
	// generation is absorbed.
	guardAbsorbForeign mutationGuard = "fencing-absorb-foreign"
	// guardRotateUnknownTerm: the lock rotates the nonce whenever it does
	// not know the term it holds the Lease under.
	guardRotateUnknownTerm mutationGuard = "fencing-rotate-unknown-term"
	// guardPlaceholderRV: the placeholder epoch write tests the Lease's
	// resourceVersion as read, so it never replaces an epoch written since.
	guardPlaceholderRV mutationGuard = "fencing-placeholder-rv"
	// guardLogGraceBound: the authority log outage grace uses the last
	// verified head only while it is younger than the grace.
	guardLogGraceBound mutationGuard = "fencing-log-grace-bound"
	// guardLogGraceApplied: the outage grace uses the last verified head
	// only while the floor record's applied position still equals it.
	guardLogGraceApplied mutationGuard = "fencing-log-grace-applied"
	// guardFloorDrawCommitted: a fencing floor is drawn only from an epoch
	// committed on the Lease in the manager's current term.
	guardFloorDrawCommitted mutationGuard = "fencing-floor-draw-committed"
	// guardNoAcquireInGrace: while the outage grace stands in for an
	// unreadable log, no epoch is acquired (holds before any write).
	guardNoAcquireInGrace mutationGuard = "fencing-no-acquire-in-grace"
)

// mutationGuards lists every fencing mutation guard.
func mutationGuards() []mutationGuard {
	return []mutationGuard{guardLeaseRenewTests, guardFloorFirst, guardInitMarkerExclusive, guardUninitialisedHold,
		guardLogHeadCompare, guardAbsorbOnlyOne, guardRegionGuard, guardTermLocal, guardEpochTests, guardFloorTests, guardEpochPlaceholder, guardLeaseLostHold, guardFloorCoversLog,
		guardAbsorbForeign, guardRotateUnknownTerm, guardPlaceholderRV, guardLogGraceBound, guardLogGraceApplied, guardFloorDrawCommitted,
		guardNoAcquireInGrace}
}
