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

// Hosts keep the highest authority log position they accepted and the exact
// grant, signed by this manager's authority, that set it. A position beyond
// the log's head proves that the log (with etcd) was taken back only when
// that grant verifies: then the Provider is held. A bare claim, or one whose
// grant does not verify or names another position, proves nothing about the
// log and quarantines only the host that made it, so one compromised host
// cannot hold a whole Provider.

// HostPositionVerdict is what a host's reported log position means.
type HostPositionVerdict int

// Host position verdicts.
const (
	// HostPositionConsistent: the position is at or before the head.
	HostPositionConsistent HostPositionVerdict = iota + 1
	// HostPositionQuarantineHost: a position beyond the head without a
	// verified grant naming it: hold only this host.
	HostPositionQuarantineHost
	// HostPositionHoldProvider: a position beyond the head set by a grant
	// this manager's authority signed: hold the Provider
	// (HeldLogBehindHostPosition).
	HostPositionHoldProvider
)

// JudgeHostPosition judges a host's reported authority log position claimed
// and the grant that set it against the log head the manager verified.
// verifyGrant verifies grant as one this manager's authority signed for the
// Provider and returns the position it names; it is not called for a
// position at or before the head.
func JudgeHostPosition(head, claimed LogPosition, grant []byte, verifyGrant func([]byte) (LogPosition, error)) HostPositionVerdict {
	if claimed.IsZero() || !head.Less(claimed) {
		return HostPositionConsistent
	}
	if mutationOff(guardSignedPositionOnly) {
		return HostPositionHoldProvider
	}
	if len(grant) == 0 || verifyGrant == nil {
		return HostPositionQuarantineHost
	}
	at, err := verifyGrant(grant)
	if err != nil || at != claimed {
		return HostPositionQuarantineHost
	}
	return HostPositionHoldProvider
}
