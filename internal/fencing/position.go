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

import "github.com/projectbeskar/virtrigaud/internal/operation/grantverify"

// Hosts keep the highest authority log position they accepted and the exact
// grant, signed by this manager's authority, that set it. A position beyond
// the log's head proves that the log (with etcd) was taken back only when
// that grant verifies: then the Provider is held. A bare claim, or one whose
// grant does not verify or names another position, proves nothing about the
// log and quarantines only the host that made it, so one compromised host
// cannot hold a whole Provider.

// MaxProvenPositionAhead bounds how far beyond the log head a proved host
// position may be and still hold the Provider. A legitimate position is at
// most a few records ahead of a head taken back (a restore loses what was
// written after its snapshot); a claim further ahead, even under a grant
// that verifies (an old grant key that leaked can sign any eal_seq), only
// quarantines the host that made it.
const MaxProvenPositionAhead = 4096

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
	// A grant's position is (authority generation, eal_seq): it names the
	// head's incarnation only while generations never advance. Another
	// incarnation, or a claim beyond the bound, cannot be taken as evidence.
	if (claimed.Incarnation != head.Incarnation || claimed.Seq-head.Seq > MaxProvenPositionAhead) &&
		!mutationOff(guardPositionAheadBound) {
		return HostPositionQuarantineHost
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

// ReportHostPosition judges a host's reported authority log position
// claimed, with the grant that set it, against the log head head the
// manager verified for providerUID (JudgeHostPosition). The grant must
// authenticate (grantverify.AuthenticatePositionGrant) under
// Config.GrantAnchors as one of this install for providerUID and hostID,
// naming exactly claimed. A position so proved beyond the head is kept: every
// evaluation of the Provider holds it (HeldLogBehindHostPosition) while its
// log head is below it. Proof is kept in this process only; a host reports
// its position again at its next activation.
func (a *Authority) ReportHostPosition(providerUID, hostID string, head, claimed LogPosition, grant []byte) HostPositionVerdict {
	verify := func(raw []byte) (LogPosition, error) {
		g, seq, err := grantverify.AuthenticatePositionGrant(raw, a.cfg.GrantAnchors, a.cfg.InstallID, providerUID, hostID)
		return LogPosition{Incarnation: g, Seq: seq}, err
	}
	v := JudgeHostPosition(head, claimed, grant, verify)
	if v == HostPositionHoldProvider {
		a.mu.Lock()
		if cur := a.hostAhead[providerUID]; cur.Less(claimed) {
			a.hostAhead[providerUID] = claimed
		}
		a.mu.Unlock()
	}
	return v
}

// provenHostPosition is the highest log position a host proved for
// providerUID.
func (a *Authority) provenHostPosition(providerUID string) (LogPosition, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	p, ok := a.hostAhead[providerUID]
	return p, ok
}
