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

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"time"
)

// Checkpoints bound what every read of a Provider's log covers: a signed
// summary (head, highest counter and generation, every revoked enrolment,
// retirement, every consumed recovery request and the newest recovery
// policy) written every DefaultCheckpointEvery records or
// DefaultCheckpointAge, whichever comes first, after which older records may
// expire. A checkpoint is written like any record: the log first, then the
// floor record's applied position, so a crash between them is absorbed.
const (
	// DefaultCheckpointEvery is how many records after the newest
	// checkpoint make a checkpoint due.
	DefaultCheckpointEvery = 1024
	// DefaultCheckpointAge is how old the newest checkpoint may get while
	// records follow it.
	DefaultCheckpointAge = 24 * time.Hour
)

// logUpkeep runs, while the log is at the floor record's position (head),
// the writes that must come before any other: queued revocations first,
// then a due checkpoint. done ends the attempt (with a hold, or a retry).
func (a *Authority) logUpkeep(ctx context.Context, providerUID, nonce string, v view, head LogRecord) (State, bool, bool) {
	if len(v.floor.pending) > 0 && !mutationOff(guardRevokeQueueFirst) {
		return a.drainOne(ctx, providerUID, nonce, v, head)
	}
	if !a.checkpointDue(v.recs) {
		return State{}, false, false
	}
	if _, ok := a.cfg.Lock.Term(); !ok {
		return held(HeldNotLeader, "the term may have ended"), false, true
	}
	cp := checkpointOf(v.recs)
	rec, err := a.logAppend(ctx, v.recs, LogRecord{
		Kind: LogRecordCheckpoint, InstallID: a.installHex, ProviderUID: providerUID, Position: head.Position.Next(),
		Generation: a.gen(), TermNonce: nonce, Checkpoint: &cp,
	})
	if errors.Is(err, ErrLogPositionTaken) {
		return State{}, true, true
	}
	if err != nil {
		return logHold(err), false, true
	}
	if st, retry, failed := a.patchFloorFull(ctx, providerUID, v.floor, v.floor.issued, rec.Position, nil, rec.Digest); failed && !retry {
		return st, false, true
	}
	return State{}, true, true
}

// checkpointDue reports whether recs (from the newest checkpoint on) need a
// new checkpoint: records follow the newest checkpoint (or the genesis), and
// either there are CheckpointEvery of them or the newest was stored at least
// CheckpointAge after the checkpoint.
func (a *Authority) checkpointDue(recs []LogRecord) bool {
	if len(recs) < 2 || mutationOff(guardCheckpointDue) {
		return false
	}
	// The newest checkpoint (a log may return records from before it), or
	// the genesis.
	from := 0
	for i := len(recs) - 1; i > 0; i-- {
		if recs[i].Kind == LogRecordCheckpoint {
			from = i
			break
		}
	}
	base := recs[from]
	if base.Kind != LogRecordCheckpoint && base.Kind != LogRecordGenesis {
		return false
	}
	after := len(recs) - 1 - from
	if after >= a.cfg.CheckpointEvery {
		return true
	}
	// Both times are the store's clock, so a manager clock skewed from the
	// store's moves nothing.
	last := recs[len(recs)-1]
	return !base.StoredAt.IsZero() && last.StoredAt.Sub(base.StoredAt) >= a.cfg.CheckpointAge
}

// checkpointOf summarises recs (from the newest checkpoint, or the genesis,
// on): the head is filled in by the log as the record before the
// checkpoint.
func checkpointOf(recs []LogRecord) LogCheckpoint {
	var cp LogCheckpoint
	revoked := map[string]bool{}
	consumed := map[string]bool{}
	certified := map[uint64]IssuerCertification{}
	fences := map[string]uint64{}
	hostActions := map[[2]string]HostActionSummary{}
	finished := map[string]bool{}
	noteHostAction := func(s HostActionSummary) {
		k := [2]string{s.HostAction.RequestUID, s.HostID}
		if _, ok := hostActions[k]; !ok {
			hostActions[k] = s
		}
	}
	for _, r := range recs {
		cp.HighestGeneration = max(cp.HighestGeneration, r.Generation)
		switch r.Kind {
		case LogRecordCheckpoint:
			if c := r.Checkpoint; c != nil {
				cp.HighestCounter = max(cp.HighestCounter, c.HighestCounter)
				cp.HighestGeneration = max(cp.HighestGeneration, c.HighestGeneration)
				cp.ProviderRetired = cp.ProviderRetired || c.ProviderRetired
				for _, id := range c.RevokedEnrolments {
					revoked[id] = true
				}
				for _, u := range c.ConsumedRequests {
					consumed[u] = true
				}
				if c.Policy != nil {
					cp.Policy = clonePolicy(c.Policy)
				}
				for _, ic := range c.CertifiedIssuers {
					certified[ic.Generation] = ic
				}
				if !mutationOff(guardFenceFloorCarried) {
					for _, f := range c.FenceFloors {
						if _, ok := fences[f.RequestUID]; !ok {
							fences[f.RequestUID] = f.Counter
						}
					}
				}
				if !mutationOff(guardHostActionsCarried) {
					for _, s := range c.HostActions {
						noteHostAction(s)
					}
				}
				for _, f := range c.FinishedHostActions {
					if _, ok := finished[f.RequestUID]; !ok {
						finished[f.RequestUID] = f.Completed
					}
				}
			}
		case LogRecordHostAction:
			h := r.HostAction
			switch {
			case h == nil:
			case r.HostID == "" && h.Finished:
				if _, ok := finished[h.RequestUID]; !ok {
					finished[h.RequestUID] = h.Completed
				}
			case r.HostID == "" && h.Action == HostActionFence:
				if _, ok := fences[h.RequestUID]; !ok {
					fences[h.RequestUID] = h.Counter
				}
			case r.HostID != "":
				noteHostAction(HostActionSummary{Position: r.Position, HostID: r.HostID, EnrolmentID: r.EnrolmentID, HostAction: *h})
			}
		case LogRecordReserve:
			cp.HighestCounter = max(cp.HighestCounter, r.Counter)
		case LogRecordCeremony:
			if rs := r.Restore; rs != nil {
				cp.HighestCounter = max(cp.HighestCounter, rs.CounterFloor)
				// A restore record consumes its request and names its
				// generation's issuer certificate itself (the record a
				// jammed log could not take as separate records), and its
				// acknowledged tails' revocations stay effective.
				consumed[rs.Request.RequestUID] = true
				g := r.Position.Incarnation
				if _, ok := certified[g]; !ok {
					certified[g] = IssuerCertification{Generation: g, CertificateDigest: rs.IssuerCertDigest,
						CauseRequestUID: rs.Request.RequestUID, CauseSpecDigest: rs.Request.SpecDigest}
				}
				if !mutationOff(guardTailRevocationsCarried) {
					for _, t := range rs.AcknowledgedTails {
						for _, id := range t.RevokedEnrolments {
							revoked[id] = true
						}
					}
				}
			}
		case LogRecordIssuerCertified:
			if r.Certified != nil {
				certified[r.Certified.Generation] = *r.Certified
			}
		case LogRecordRevokeHost:
			revoked[r.EnrolmentID] = true
		case LogRecordRetireProvider:
			cp.ProviderRetired = true
		case LogRecordRequestConsumed:
			if r.Consumed != nil {
				consumed[r.Consumed.RequestUID] = true
			}
		case LogRecordClockFloorReset:
			if r.Reset != nil {
				consumed[r.Reset.Request.RequestUID] = true
			}
		case LogRecordRecoveryPolicy:
			if r.Policy != nil {
				cp.Policy = clonePolicy(r.Policy)
			}
		}
	}
	for id := range revoked {
		cp.RevokedEnrolments = append(cp.RevokedEnrolments, id)
	}
	slices.Sort(cp.RevokedEnrolments)
	for u := range consumed {
		cp.ConsumedRequests = append(cp.ConsumedRequests, u)
	}
	slices.Sort(cp.ConsumedRequests)
	for _, ic := range certified {
		cp.CertifiedIssuers = append(cp.CertifiedIssuers, ic)
	}
	slices.SortFunc(cp.CertifiedIssuers, func(a, b IssuerCertification) int { return cmp.Compare(a.Generation, b.Generation) })
	// A finished request needs neither its fence floor nor its per-host
	// records any more: only that it finished, and how, is carried.
	prune := !mutationOff(guardHostActionsPruned)
	for u, c := range fences {
		if _, done := finished[u]; done && prune {
			continue
		}
		cp.FenceFloors = append(cp.FenceFloors, FenceFloor{RequestUID: u, Counter: c})
	}
	slices.SortFunc(cp.FenceFloors, func(a, b FenceFloor) int { return cmp.Compare(a.RequestUID, b.RequestUID) })
	for _, s := range hostActions {
		if _, done := finished[s.HostAction.RequestUID]; done && prune {
			continue
		}
		cp.HostActions = append(cp.HostActions, s)
	}
	slices.SortFunc(cp.HostActions, func(a, b HostActionSummary) int {
		if c := cmp.Compare(a.HostAction.RequestUID, b.HostAction.RequestUID); c != 0 {
			return c
		}
		return cmp.Compare(a.HostID, b.HostID)
	})
	for u, c := range finished {
		cp.FinishedHostActions = append(cp.FinishedHostActions, FinishedHostAction{RequestUID: u, Completed: c})
	}
	slices.SortFunc(cp.FinishedHostActions, func(a, b FinishedHostAction) int { return cmp.Compare(a.RequestUID, b.RequestUID) })
	cp.OpenBatch = openBatchOf(recs)
	cp.FinishedBatches = finishedBatchesIn(recs)
	return cp
}

// clonePolicy returns a copy of p.
func clonePolicy(p *RecoveryPolicy) *RecoveryPolicy {
	return &RecoveryPolicy{Objects: slices.Clone(p.Objects), EffectiveSince: p.EffectiveSince}
}
