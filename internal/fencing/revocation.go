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
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// Host revocations are authority history: their record in the external
// authority log is the durable fact, keyed by the enrolment id (the Host's
// spec.revoked is only the request, and reverting it does not un-revoke).
//
// The write order is: the log record, then the effect (idempotent), then the
// floor record's applied position. A crash anywhere leaves the log at most
// one record ahead of the floor record, and the next evaluation absorbs it
// by applying the effect again. During a log outage a revocation is not
// refused (revoking only removes trust): the effect is applied at once, the
// record is queued in the floor record, and the queue is appended before any
// other record of the Provider once the log is back.

// Revocation names the host enrolment a revocation retires.
type Revocation struct {
	// HostID is the Host's id.
	HostID string
	// EnrolmentID is the revoked enrolment id (hex, 16 bytes).
	EnrolmentID string
}

// RevocationOutcome says how Revoke recorded a revocation.
type RevocationOutcome string

// Revocation outcomes.
const (
	// RevocationLogged: the record is in the authority log and the effect
	// is applied.
	RevocationLogged RevocationOutcome = "logged"
	// RevocationAlreadyLogged: the enrolment was already revoked in the
	// log; the effect was applied again.
	RevocationAlreadyLogged RevocationOutcome = "already_logged"
	// RevocationQueued: the log could not be written; the effect is
	// applied and the record is queued in the floor record (the Provider
	// reports it in status until the queue is appended).
	RevocationQueued RevocationOutcome = "queued"
	// RevocationEffectOnly: the Provider is retired; the effect is applied
	// and nothing more is recorded.
	RevocationEffectOnly RevocationOutcome = "effect_only"
)

// ErrRevocationNotRecorded reports that the revocation's effect is applied, but neither
// its log record nor a queued entry could be written (the floor record is
// missing or unreadable, or this manager holds no term). The caller retries.
var ErrRevocationNotRecorded = errors.New("revocation applied but not recorded")

// maxRevokeAttempts bounds the re-reads of one Revoke.
const maxRevokeAttempts = 8

// validRevocation checks r's shape.
func validRevocation(r Revocation) error {
	id, err := hex.DecodeString(r.EnrolmentID)
	if err != nil || len(id) != recordIDLen || r.EnrolmentID != strings.ToLower(r.EnrolmentID) {
		return errors.New("the enrolment id is not 16 bytes of lower-case hex")
	}
	if r.HostID == "" {
		return errors.New("no Host id")
	}
	return nil
}

// Revoke records the revocation of r for providerUID in the order above and
// applies its effect through Config.RevocationEffect. The effect is applied
// whatever happens to the record (fail-safe); the outcome says how the
// revocation is recorded, and ErrRevocationNotRecorded that it is not.
func (a *Authority) Revoke(ctx context.Context, providerUID string, r Revocation) (RevocationOutcome, error) {
	if err := validRevocation(r); err != nil {
		return "", fmt.Errorf("revoke: %w", err)
	}
	if a.revocationEffect() == nil {
		return "", errors.New("revoke: no revocation effect is configured")
	}
	effect := func() error {
		if err := a.revocationEffect()(ctx, providerUID, r); err != nil {
			return fmt.Errorf("revoke: apply the effect: %w", err)
		}
		return nil
	}
	nonce, ok := a.cfg.Lock.Term()
	if !ok {
		if err := effect(); err != nil {
			return "", err
		}
		return "", fmt.Errorf("revoke: %w: this manager holds no current term", ErrRevocationNotRecorded)
	}
	for attempt := 0; attempt < maxRevokeAttempts; attempt++ {
		out, retry, err := a.revokeOnce(ctx, providerUID, nonce, r, effect)
		if !retry {
			return out, err
		}
	}
	if err := effect(); err != nil {
		return "", err
	}
	return "", fmt.Errorf("revoke: %w: the authority objects kept changing", ErrRevocationNotRecorded)
}

// revokeOnce makes one attempt. retry asks for a fresh read.
func (a *Authority) revokeOnce(ctx context.Context, providerUID, nonce string, r Revocation,
	effect func() error) (RevocationOutcome, bool, error) {
	v, hold := a.read(ctx, providerUID)
	if hold != nil && hold.Reason == HeldRetired {
		return RevocationEffectOnly, false, effect()
	}
	if !v.floor.exists {
		if err := effect(); err != nil {
			return "", false, err
		}
		return "", false, fmt.Errorf("revoke: %w: the Provider has no floor record", ErrRevocationNotRecorded)
	}
	if slices.ContainsFunc(v.floor.pending, func(p pendingRevocation) bool { return p.EnrolmentID == r.EnrolmentID }) {
		return RevocationQueued, false, effect()
	}
	var head LogRecord
	if len(v.recs) > 0 {
		head = v.recs[len(v.recs)-1]
	}
	if hold == nil && revokedIn(v.recs, r.EnrolmentID) {
		return RevocationAlreadyLogged, false, effect()
	}
	if hold != nil || head.Position != v.floor.applied {
		// The log cannot take a record now (unreadable, unconfigured,
		// jammed, or not at the floor record's position): fail-safe.
		return a.queueRevocation(ctx, providerUID, v.floor, r, effect)
	}
	if len(v.floor.pending) > 0 && !mutationOff(guardRevokeQueueFirst) {
		if st, _, _ := a.drainOne(ctx, providerUID, nonce, v, head); st.Held {
			return a.queueRevocation(ctx, providerUID, v.floor, r, effect)
		}
		return "", true, nil
	}
	rec, err := a.cfg.Log.Append(ctx, LogRecord{
		Kind: LogRecordRevokeHost, InstallID: a.installHex, ProviderUID: providerUID, Position: head.Position.Next(),
		Generation: a.generation, TermNonce: nonce, HostID: r.HostID, EnrolmentID: r.EnrolmentID,
	})
	if errors.Is(err, ErrLogPositionTaken) {
		return "", true, nil
	}
	if err != nil {
		return a.queueRevocation(ctx, providerUID, v.floor, r, effect)
	}
	if mutationOff(guardRevokeEffectBeforeApplied) {
		// The mutant raises the floor record before the effect.
		if st, _, failed := a.patchFloor(ctx, providerUID, v.floor, v.floor.issued, rec.Position); failed && st.Held {
			return "", false, fmt.Errorf("revoke: %s", st.Message)
		}
		if a.hook != nil && a.hook(hookAfterRevokeRecord) != nil {
			return "", false, errHookAbort
		}
		return RevocationLogged, false, effect()
	}
	if a.hook != nil && a.hook(hookAfterRevokeRecord) != nil {
		return "", false, errHookAbort
	}
	if err := effect(); err != nil {
		// The log is one record ahead; the next evaluation re-applies the
		// effect and raises the floor record.
		return "", false, err
	}
	if a.hook != nil && a.hook(hookAfterRevokeEffect) != nil {
		return "", false, errHookAbort
	}
	if st, retry, failed := a.patchFloor(ctx, providerUID, v.floor, v.floor.issued, rec.Position); failed {
		if retry {
			// Someone else moved the floor record; the record stays one
			// ahead and is absorbed.
			return RevocationLogged, false, nil
		}
		return RevocationLogged, false, fmt.Errorf("revoke: the record is written and the effect applied, raising the floor record failed: %s", st.Message)
	}
	return RevocationLogged, false, nil
}

// queueRevocation applies the effect, then queues r in the floor record and
// tells OnRevocationQueued.
func (a *Authority) queueRevocation(ctx context.Context, providerUID string, floor floorRecord, r Revocation,
	effect func() error) (RevocationOutcome, bool, error) {
	if !mutationOff(guardRevokeFailSafe) {
		if err := effect(); err != nil {
			return "", false, err
		}
	}
	if a.hook != nil && a.hook(hookAfterFailSafeEffect) != nil {
		return "", false, errHookAbort
	}
	pending := append(slices.Clone(floor.pending), pendingRevocation(r))
	st, retry, failed := a.patchFloorWith(ctx, providerUID, floor, floor.issued, floor.applied, &pending)
	if failed {
		if retry {
			return "", true, nil
		}
		return "", false, fmt.Errorf("revoke: %w: queue the record: %s", ErrRevocationNotRecorded, st.Message)
	}
	a.noteUnlogged(providerUID, len(pending))
	if a.revocationQueued() != nil && !mutationOff(guardRevocationQueuedEvent) {
		a.revocationQueued()(providerUID, r)
	}
	return RevocationQueued, false, nil
}

// drainOne appends the oldest queued revocation at the position after head,
// applies its effect again, then raises the floor record and drops it from
// the queue in one write. done is always true: the caller re-reads (retry)
// or holds.
func (a *Authority) drainOne(ctx context.Context, providerUID, nonce string, v view, head LogRecord) (State, bool, bool) {
	p := v.floor.pending[0]
	r := Revocation(p)
	if _, ok := a.cfg.Lock.Term(); !ok {
		return held(HeldNotLeader, "the term may have ended"), false, true
	}
	if a.revocationEffect() == nil {
		return held(HeldLogAhead, "revocations are queued but no revocation effect is configured"), false, true
	}
	if revokedIn(v.recs, p.EnrolmentID) {
		// Already in the log (a crash after the append): only dequeue.
		rest := v.floor.pending[1:]
		if st, _, failed := a.patchFloorWith(ctx, providerUID, v.floor, v.floor.issued, v.floor.applied, &rest); failed && st.Held {
			return st, false, true
		}
		return State{}, true, true
	}
	rec, err := a.cfg.Log.Append(ctx, LogRecord{
		Kind: LogRecordRevokeHost, InstallID: a.installHex, ProviderUID: providerUID, Position: head.Position.Next(),
		Generation: a.generation, TermNonce: nonce, HostID: r.HostID, EnrolmentID: r.EnrolmentID,
	})
	if errors.Is(err, ErrLogPositionTaken) {
		return State{}, true, true
	}
	if err != nil {
		return logHold(err), false, true
	}
	if err := a.revocationEffect()(ctx, providerUID, r); err != nil {
		return held(HeldAuthorityUnreadable, fmt.Sprintf("re-apply the queued revocation of %s: %v", r.HostID, err)), false, true
	}
	rest := v.floor.pending[1:]
	st, retry, failed := a.patchFloorWith(ctx, providerUID, v.floor, v.floor.issued, rec.Position, &rest)
	if failed && !retry {
		return st, false, true
	}
	a.noteUnlogged(providerUID, len(rest))
	return State{}, true, true
}

// Revoked reports whether enrolmentID (hex) of providerUID is revoked: by a
// revocation record or checkpoint in the authority log, or by a revocation
// queued in the floor record. The manager never pins, re-pins or signs for
// a revoked enrolment, whatever the Host's spec.revoked says now. It fails
// closed: an unreadable log or floor record is an error, and the caller
// refuses the pin.
func (a *Authority) Revoked(ctx context.Context, providerUID, enrolmentID string) (bool, error) {
	if a.cfg.Log == nil {
		return false, fmt.Errorf("revocation check: %w", ErrLogUnconfigured)
	}
	floor, err := a.obj.readFloor(ctx, providerUID)
	if err != nil {
		return false, fmt.Errorf("revocation check: %w", err)
	}
	if slices.ContainsFunc(floor.pending, func(p pendingRevocation) bool { return p.EnrolmentID == enrolmentID }) &&
		!mutationOff(guardNoRepinRevoked) {
		return true, nil
	}
	recs, err := a.cfg.Log.Records(ctx, providerUID)
	if err != nil && slices.Contains(jamRevocations(err), enrolmentID) && !mutationOff(guardLogOldIncarnationTail) {
		return true, nil
	}
	if err != nil && !mutationOff(guardRevokedFailClosed) {
		return false, fmt.Errorf("revocation check: %w", err)
	}
	if err := checkUnverifiedCheckpoint(recs, floor); err != nil {
		return false, fmt.Errorf("revocation check: %w: %w", ErrLogJammed, err)
	}
	if revokedIn(recs, enrolmentID) && !mutationOff(guardNoRepinRevoked) {
		return true, nil
	}
	// "Not revoked" only from a log that has caught up with the floor
	// record (a listing that lags a write would miss a revocation).
	var head LogPosition
	if len(recs) > 0 {
		head = recs[len(recs)-1].Position
	}
	if head.Less(floor.applied) && !mutationOff(guardRevokedHeadCaughtUp) {
		return false, fmt.Errorf("revocation check: the authority log head %d/%d is behind the floor record's %d/%d: %w",
			head.Incarnation, head.Seq, floor.applied.Incarnation, floor.applied.Seq, ErrLogUnavailable)
	}
	return false, nil
}

// revokedIn reports whether recs revoke enrolmentID: a revocation record, or
// a checkpoint's revoked set.
func revokedIn(recs []LogRecord, enrolmentID string) bool {
	for _, r := range recs {
		if r.Kind == LogRecordRevokeHost && r.EnrolmentID == enrolmentID {
			return true
		}
		if r.Kind == LogRecordCheckpoint && r.Checkpoint != nil && slices.Contains(r.Checkpoint.RevokedEnrolments, enrolmentID) {
			return true
		}
	}
	return false
}

// withoutPending is pending without the entry for enrolmentID.
func withoutPending(pending []pendingRevocation, enrolmentID string) []pendingRevocation {
	out := make([]pendingRevocation, 0, len(pending))
	for _, p := range pending {
		if p.EnrolmentID != enrolmentID {
			out = append(out, p)
		}
	}
	return out
}

// encodePending encodes the queue for the floor record.
func encodePending(pending []pendingRevocation) (string, error) {
	if pending == nil {
		pending = []pendingRevocation{}
	}
	b, err := json.Marshal(pending)
	if err != nil {
		return "", fmt.Errorf("encode the pending revocations: %w", err)
	}
	return string(b), nil
}

// noteUnlogged remembers how many revocations providerUID's floor record
// queues.
func (a *Authority) noteUnlogged(providerUID string, n int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.unlogged[providerUID] = n
}

// logModeReporter is implemented by a log that reports its store's
// retention mode (ObjectLog).
type logModeReporter interface {
	// ObjectLockMode is the retention mode the store applied at its last
	// passing qualification.
	ObjectLockMode() string
}

// annotateLog adds the log's retention mode and the queued revocations to
// st.
func (a *Authority) annotateLog(st *State, providerUID string) {
	if m, ok := a.cfg.Log.(logModeReporter); ok {
		st.LogObjectLock = m.ObjectLockMode()
	}
	if s, ok := a.cfg.Log.(interface{ StaticCredentials() bool }); ok {
		st.LogStaticCredentials = s.StaticCredentials()
	}
	a.mu.Lock()
	st.RevocationsUnlogged = a.unlogged[providerUID]
	a.mu.Unlock()
}

// noteRevoked remembers the enrolments recs (a verified read) revoke.
func (a *Authority) noteRevoked(providerUID string, recs []LogRecord) {
	set := map[string]bool{}
	for _, r := range recs {
		switch {
		case r.Kind == LogRecordRevokeHost:
			set[r.EnrolmentID] = true
		case r.Kind == LogRecordCheckpoint && r.Checkpoint != nil:
			for _, id := range r.Checkpoint.RevokedEnrolments {
				set[id] = true
			}
		}
	}
	a.mu.Lock()
	a.revokedSeen[providerUID] = set
	a.mu.Unlock()
}

// noteRevokedIDs adds ids, revocations found where the log is jammed, to
// the enrolments known revoked (they stay effective; nothing removes them
// but a later verified read).
func (a *Authority) noteRevokedIDs(providerUID string, ids []string) {
	if mutationOff(guardLogOldIncarnationTail) {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	set := a.revokedSeen[providerUID]
	if set == nil {
		set = map[string]bool{}
		a.revokedSeen[providerUID] = set
	}
	for _, id := range ids {
		set[id] = true
	}
}

// RevokedKnown reports whether the last verified read of providerUID's log
// in this process revokes enrolmentID, without reading anything. Every
// evaluation reads the log, so it is as fresh as the Provider's last
// evaluation. It never says "not revoked" with authority: Revoked does.
func (a *Authority) RevokedKnown(providerUID, enrolmentID string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.revokedSeen[providerUID][enrolmentID]
}

// SetRevocationHooks sets Config.RevocationEffect and
// Config.OnRevocationQueued after construction (the manager builds the
// authority before the Host controller that supplies them). It is safe to
// call at any time (the hooks are read under the authority's lock); the
// manager calls it before it starts.
func (a *Authority) SetRevocationHooks(effect func(ctx context.Context, providerUID string, r Revocation) error,
	onQueued func(providerUID string, r Revocation)) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.cfg.RevocationEffect, a.cfg.OnRevocationQueued = effect, onQueued
}

// revocationEffect is Config.RevocationEffect, read under the lock
// (SetRevocationHooks may set it after construction).
func (a *Authority) revocationEffect() func(ctx context.Context, providerUID string, r Revocation) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.cfg.RevocationEffect
}

// revocationQueued is Config.OnRevocationQueued, read under the lock.
func (a *Authority) revocationQueued() func(providerUID string, r Revocation) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.cfg.OnRevocationQueued
}
