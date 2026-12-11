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
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

// Recovery requests leave two kinds of authority history in a Provider's
// authority log:
//
//   - recovery_policy: the admission and schema objects that seal and shape
//     recovery requests and approvals, by uid and generation, and the time
//     from which they are in force. A request or approval created at or
//     before that time is never acted on, so a request created while the
//     seal was missing, or under an edited and reverted policy, stays inert
//     after the policy is put back.
//   - request_consumed: an approved request was consumed, with its spec
//     digest and its approver list (the requester first). A request whose
//     uid any covered Provider's log records as consumed is never acted on
//     again, whatever etcd says about it now.
//
// Both are written like every other record: the log first, then the floor
// record's applied position (when the floor record was at the old head), so
// a crash between the two leaves the log one record ahead, which the next
// evaluation absorbs (neither kind has an effect to apply again). Checkpoints
// carry every consumed request uid and the newest policy forward, so neither
// is lost when the records before a checkpoint expire.

// ErrRequestConsumed reports that a recovery request is already consumed in
// a Provider's authority log.
var ErrRequestConsumed = errors.New("recovery request already consumed")

// ErrRecoveryHistoryUnavailable reports that a Provider's recovery history
// cannot be read or written now (the log is unconfigured, unreadable or
// jammed, its head is behind the floor record, the Provider was never
// initialised, or revocations are queued ahead of it).
var ErrRecoveryHistoryUnavailable = errors.New("recovery history unavailable")

// maxHistoryAttempts bounds the re-reads of one history append.
const maxHistoryAttempts = 8

// RecoveryHistory is what a Provider's authority log says about recovery
// requests.
type RecoveryHistory struct {
	// Policy is the newest recorded recovery policy, nil when none was
	// ever recorded.
	Policy *RecoveryPolicy
	// Consumed holds the uid of every consumed recovery request.
	Consumed map[string]bool
	// Head is the log head the history was read at.
	Head LogPosition
	// Certified maps every generation whose issuer certification the log
	// records to the certificate's digest (hex).
	Certified map[uint64]string
	// Generation is the highest authority generation the log names.
	Generation uint64
	// ConsumedSpec maps the uid of every consumed request whose record
	// lies after the newest checkpoint to the spec digest it recorded
	// (checkpoints keep uids only).
	ConsumedSpec map[string]string
}

// SummariseHistory summarises a Provider's log records (from the newest
// checkpoint on) as RecoveryHistory does, for a reader that reads the log
// itself (the ceremony principal's tool).
func SummariseHistory(recs []LogRecord) RecoveryHistory { return historyOf(recs) }

// historyOf summarises recs (from the newest checkpoint on).
func historyOf(recs []LogRecord) RecoveryHistory {
	h := RecoveryHistory{Consumed: map[string]bool{}, Certified: map[uint64]string{}, ConsumedSpec: map[string]string{}}
	for _, r := range recs {
		h.Generation = max(h.Generation, r.Generation)
		switch r.Kind {
		case LogRecordCheckpoint:
			if c := r.Checkpoint; c != nil {
				if !mutationOff(guardConsumedFromCheckpoint) {
					for _, u := range c.ConsumedRequests {
						h.Consumed[u] = true
					}
				}
				if c.Policy != nil {
					h.Policy = clonePolicy(c.Policy)
				}
				for _, ic := range c.CertifiedIssuers {
					h.Certified[ic.Generation] = ic.CertificateDigest
				}
				h.Generation = max(h.Generation, c.HighestGeneration)
			}
		case LogRecordIssuerCertified:
			if r.Certified != nil {
				h.Certified[r.Certified.Generation] = r.Certified.CertificateDigest
			}
		case LogRecordCeremony:
			if rs := r.Restore; rs != nil {
				h.Consumed[rs.Request.RequestUID] = true
				h.ConsumedSpec[rs.Request.RequestUID] = rs.Request.SpecDigest
				if _, ok := h.Certified[r.Position.Incarnation]; !ok {
					h.Certified[r.Position.Incarnation] = rs.IssuerCertDigest
				}
			}
		case LogRecordRequestConsumed:
			if r.Consumed != nil {
				h.Consumed[r.Consumed.RequestUID] = true
				h.ConsumedSpec[r.Consumed.RequestUID] = r.Consumed.SpecDigest
			}
		case LogRecordClockFloorReset:
			if rs := r.Reset; rs != nil {
				h.Consumed[rs.Request.RequestUID] = true
				h.ConsumedSpec[rs.Request.RequestUID] = rs.Request.SpecDigest
			}
		case LogRecordRecoveryPolicy:
			if r.Policy != nil {
				h.Policy = clonePolicy(r.Policy)
			}
		}
		h.Head = r.Position
	}
	return h
}

// RecoveryHistory reads providerUID's recovery history from its authority
// log, uncached. It fails closed (ErrRecoveryHistoryUnavailable): an
// unconfigured, unreadable or jammed log, a checkpoint this authority cannot
// trust, or a log head behind the floor record's applied position (a listing
// that lags a write could miss a consumed request) is an error. It does not
// need the Provider to be un-held: recovery requests are for held Providers.
func (a *Authority) RecoveryHistory(ctx context.Context, providerUID string) (RecoveryHistory, error) {
	mu := a.lockProvider(providerUID)
	defer mu.Unlock()
	return a.recoveryHistoryLocked(ctx, providerUID)
}

// recoveryHistoryLocked is RecoveryHistory for a caller that holds
// providerUID's evaluation lock.
func (a *Authority) recoveryHistoryLocked(ctx context.Context, providerUID string) (RecoveryHistory, error) {
	view, err := a.readHistory(ctx, providerUID)
	if err != nil {
		return RecoveryHistory{}, err
	}
	return historyOf(view.recs), nil
}

// lockProvider takes providerUID's evaluation lock.
func (a *Authority) lockProvider(providerUID string) *sync.Mutex {
	v, _ := a.serial.LoadOrStore(providerUID, &sync.Mutex{})
	mu, _ := v.(*sync.Mutex)
	mu.Lock()
	return mu
}

// readHistory reads the authority objects and the log for a history read or
// append, failing closed.
func (a *Authority) readHistory(ctx context.Context, providerUID string) (view, error) {
	if a.cfg.Log == nil {
		return view{}, fmt.Errorf("%w: %w", ErrRecoveryHistoryUnavailable, ErrLogUnconfigured)
	}
	v, hold := a.read(ctx, providerUID)
	if hold != nil {
		return view{}, fmt.Errorf("%w: %s: %s", ErrRecoveryHistoryUnavailable, hold.Reason, hold.Message)
	}
	if v.grace {
		return view{}, fmt.Errorf("%w: the authority log cannot be read", ErrRecoveryHistoryUnavailable)
	}
	var head LogPosition
	if len(v.recs) > 0 {
		head = v.recs[len(v.recs)-1].Position
	}
	if v.floor.exists && head.Less(v.floor.applied) && !mutationOff(guardHistoryCaughtUp) {
		return view{}, fmt.Errorf("%w: the authority log head %d/%d is behind the floor record's %d/%d",
			ErrRecoveryHistoryUnavailable, head.Incarnation, head.Seq, v.floor.applied.Incarnation, v.floor.applied.Seq)
	}
	return v, nil
}

// ConsumeRequest appends a request_consumed record for c to providerUID's
// authority log, after the current head, and then raises the floor record's
// applied position to it when the floor record was at that head. It refuses
// (ErrRequestConsumed) a request the log already records as consumed, and
// fails closed (ErrRecoveryHistoryUnavailable) as RecoveryHistory does, and
// while revocations are queued (they are appended before any other record).
// It needs a current term. A Provider whose log is ahead of its floor record
// (held) still gets the record after the head: the floor record is then left
// to the restore ceremony.
func (a *Authority) ConsumeRequest(ctx context.Context, providerUID string, c ConsumedRequest) (LogRecord, error) {
	mu := a.lockProvider(providerUID)
	defer mu.Unlock()
	return a.consumeRequestLocked(ctx, providerUID, c)
}

// consumeRequestLocked is ConsumeRequest for a caller that holds
// providerUID's evaluation lock.
func (a *Authority) consumeRequestLocked(ctx context.Context, providerUID string, c ConsumedRequest) (LogRecord, error) {
	if err := checkConsumed(c); err != nil {
		return LogRecord{}, fmt.Errorf("consume recovery request: %w", err)
	}
	return a.appendHistoryLocked(ctx, providerUID, func(h RecoveryHistory) (*LogRecord, error) {
		if h.Consumed[c.RequestUID] && !mutationOff(guardConsumedOnce) {
			return nil, fmt.Errorf("consume recovery request %s: %w", c.RequestUID, ErrRequestConsumed)
		}
		cc := c
		cc.Approvals = append([]LogApproval(nil), c.Approvals...)
		return &LogRecord{Kind: LogRecordRequestConsumed, Consumed: &cc}, nil
	})
}

// RecordRecoveryPolicy returns the recovery policy in force for
// providerUID: the newest one its authority log records when observed names
// the same objects at the same generations, or else observed, appended to
// the log first (log, then floor record, as ConsumeRequest).
//
// observed.EffectiveSince is the newest creation or change of its objects as
// the cluster recorded them. The first policy a Provider's log records takes
// force then. A policy that differs from a recorded one changed at some time
// the cluster's object times may not show (an object's change history can be
// rewritten by whoever can change the object), so it takes force no earlier
// than now, the manager's observation; and never earlier than the previous
// record, so a clock behind the last writer's cannot reopen a window. It
// fails closed as ConsumeRequest does and needs a current term.
func (a *Authority) RecordRecoveryPolicy(ctx context.Context, providerUID string, observed RecoveryPolicy,
	now time.Time) (RecoveryPolicy, error) {
	mu := a.lockProvider(providerUID)
	defer mu.Unlock()
	return a.recordRecoveryPolicyLocked(ctx, providerUID, observed, now)
}

// recordRecoveryPolicyLocked is RecordRecoveryPolicy for a caller that holds
// providerUID's evaluation lock.
func (a *Authority) recordRecoveryPolicyLocked(ctx context.Context, providerUID string, observed RecoveryPolicy,
	now time.Time) (RecoveryPolicy, error) {
	if err := checkPolicy(observed); err != nil {
		return RecoveryPolicy{}, fmt.Errorf("record recovery policy: %w", err)
	}
	var kept RecoveryPolicy
	rec, err := a.appendHistoryLocked(ctx, providerUID, func(h RecoveryHistory) (*LogRecord, error) {
		if h.Policy != nil && h.Policy.SameObjects(observed) && !mutationOff(guardPolicyContinuity) {
			kept = *clonePolicy(h.Policy)
			return nil, nil
		}
		p := clonePolicy(&observed)
		if h.Policy != nil && !mutationOff(guardPolicyMonotone) {
			p.EffectiveSince = latest(p.EffectiveSince, now, h.Policy.EffectiveSince)
		}
		return &LogRecord{Kind: LogRecordRecoveryPolicy, Policy: p}, nil
	})
	if err != nil {
		return RecoveryPolicy{}, err
	}
	if rec.Policy != nil {
		return *clonePolicy(rec.Policy), nil
	}
	return kept, nil
}

// latest is the latest of ts, truncated to whole seconds upwards (the
// precision of a Kubernetes creation time), so that a request created in the
// same second is not taken as created after it.
func latest(ts ...time.Time) time.Time {
	var out time.Time
	for _, t := range ts {
		if t.After(out) {
			out = t
		}
	}
	if r := out.Truncate(time.Second); r.Before(out) {
		out = r.Add(time.Second)
	}
	return out.UTC()
}

// appendHistoryLocked reads providerUID's recovery history (failing closed)
// and appends the record build returns after the head, then raises the floor
// record's applied position when the floor record was at that head; the
// caller holds providerUID's evaluation lock. A nil record appends nothing.
// A lost conditional create re-reads.
func (a *Authority) appendHistoryLocked(ctx context.Context, providerUID string,
	build func(RecoveryHistory) (*LogRecord, error)) (LogRecord, error) {
	return a.appendLogRecordLocked(ctx, providerUID, true, func(_ view, h RecoveryHistory) (*LogRecord, *LogRecord, error) {
		rec, err := build(h)
		return rec, nil, err
	})
}

// logBuild builds the record an append writes from the view read and its
// history: rec to append (nil: nothing), or existing, a record already in
// the log that makes the append unnecessary (returned as it is).
type logBuild func(v view, h RecoveryHistory) (rec *LogRecord, existing *LogRecord, err error)

// appendLogRecord is appendHistoryLocked, taking the evaluation lock, with a build that sees the view and may
// name an existing record, and raiseApplied choosing whether the floor
// record's applied position follows the append (false for a record whose
// effect the caller applies first).
func (a *Authority) appendLogRecord(ctx context.Context, providerUID string, raiseApplied bool, build logBuild) (LogRecord, error) {
	mu := a.lockProvider(providerUID)
	defer mu.Unlock()
	return a.appendLogRecordLocked(ctx, providerUID, raiseApplied, build)
}

// appendLogRecordLocked is appendLogRecord for a caller that holds
// providerUID's evaluation lock.
func (a *Authority) appendLogRecordLocked(ctx context.Context, providerUID string, raiseApplied bool, build logBuild) (LogRecord, error) {
	nonce, ok := a.cfg.Lock.Term()
	if !ok {
		return LogRecord{}, fmt.Errorf("%w: this manager holds no current term", ErrRecoveryHistoryUnavailable)
	}
	for attempt := 0; attempt < maxHistoryAttempts; attempt++ {
		v, err := a.readHistory(ctx, providerUID)
		if err != nil {
			return LogRecord{}, err
		}
		if len(v.recs) == 0 {
			return LogRecord{}, fmt.Errorf("%w: the Provider's authority log was never initialised", ErrRecoveryHistoryUnavailable)
		}
		if len(v.floor.pending) > 0 {
			return LogRecord{}, fmt.Errorf("%w: queued revocations must be written to the authority log first",
				ErrRecoveryHistoryUnavailable)
		}
		head := v.recs[len(v.recs)-1]
		ahead := v.floor.exists && head.Position == v.floor.applied.Next() && !mutationOff(guardHistoryAbsorbFirst)
		if ahead && a.absorbFirst(head, v) {
			// One record ahead of the floor record (a writer stopped before
			// raising it): appending past it would leave the log two ahead,
			// which holds the Provider. A record of this install and
			// generation whose effect needs nothing more is absorbed first.
			if st, retry, failed := a.patchFloor(ctx, providerUID, v.floor, v.floor.issued, head.Position); failed && !retry {
				return LogRecord{}, fmt.Errorf("%w: absorb the record one ahead: %s", ErrRecoveryHistoryUnavailable, st.Message)
			}
			continue
		}
		rec, existing, err := build(v, historyOf(v.recs))
		switch {
		case err != nil:
			return LogRecord{}, err
		case existing != nil:
			return *existing, nil
		}
		if ahead {
			// Anything else one ahead is left to the Provider's evaluation
			// (or to the writer that applies its effect).
			return LogRecord{}, fmt.Errorf("%w: the authority log is one %s record ahead of the floor record; "+
				"the Provider's evaluation absorbs it first", ErrRecoveryHistoryUnavailable, head.Kind)
		}
		if rec == nil {
			return LogRecord{}, nil
		}
		rec.InstallID, rec.ProviderUID, rec.Position = a.installHex, providerUID, head.Position.Next()
		switch {
		case rec.Generation == 0:
			rec.Generation = a.gen()
		case rec.Kind != LogRecordGenerationAdvance && rec.Kind != LogRecordCeremony:
			// Only a generation advance or a restore record names its own
			// generation; every other record is the authority's.
			return LogRecord{}, fmt.Errorf("%w: a %s record names generation %d; only a generation advance or a restore "+
				"record names its own", ErrRecoveryHistoryUnavailable, rec.Kind, rec.Generation)
		}
		rec.TermNonce = nonce
		if _, ok := a.cfg.Lock.Term(); !ok {
			return LogRecord{}, fmt.Errorf("%w: the term may have ended", ErrRecoveryHistoryUnavailable)
		}
		out, err := a.logAppend(ctx, v.recs, *rec)
		if errors.Is(err, ErrLogPositionTaken) {
			continue
		}
		if err != nil {
			return LogRecord{}, fmt.Errorf("%w: append the %s record: %w", ErrRecoveryHistoryUnavailable, rec.Kind, err)
		}
		if raiseApplied && v.floor.exists && v.floor.applied == head.Position {
			// A failure here leaves the log one record ahead, which the
			// next evaluation, or the next history append, absorbs.
			if _, stop := a.stopAt(hookHistoryFloorPatch); !stop {
				_, _, _ = a.patchFloor(ctx, providerUID, v.floor, v.floor.issued, out.Position)
			}
		}
		return out, nil
	}
	return LogRecord{}, fmt.Errorf("%w: the authority log kept moving", ErrRecoveryHistoryUnavailable)
}
