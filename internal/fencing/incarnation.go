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
)

// A Provider's log is a sequence of incarnations. The first begins with the
// genesis; each later one, g, begins with a restore record at sequence 1,
// signed by generation g's issuer and chained to the previous incarnation's
// last record, followed by a checkpoint at sequence 2 that carries the
// revoked enrolments, the retirement, the consumed requests, the newest
// recovery policy, the certified issuers and the highest counter and
// generation of every older incarnation forward. Inside an incarnation the
// generation rises only at a generation_advance record. Reads verify across
// incarnations from the newest checkpoint on (a new incarnation's checkpoint
// is verified against the previous incarnation's newest checkpoint and the
// records after it), and the head is the last record of the newest
// incarnation.

// ErrLogGenerationConflict reports that a generation advance, an issuer
// certification or a new incarnation conflicts with what the Provider's log
// already records (an older or equal generation, another certificate for a
// generation, a moved head, a counter floor not above the log's).
var ErrLogGenerationConflict = errors.New("authority log generation conflict")

// checkGenerations refuses records (from the newest checkpoint, or the
// genesis, on) whose generations break the incarnation rules:
//
//   - a genesis only first (nothing is listed before a log's start);
//   - no record's generation below its incarnation; a record at sequence 1
//     (a genesis or a restore) at exactly its incarnation's generation;
//   - generations never fall, and a checkpoint never summarises a higher
//     generation than it is signed at;
//   - a new incarnation above every generation before it;
//   - inside an incarnation, the generation moves only at a
//     generation_advance, which must raise it.
func checkGenerations(recs []LogRecord) error {
	var cur uint64
	for i, r := range recs {
		pos := r.Position
		if r.Kind == LogRecordGenesis && i > 0 && !mutationOff(guardLogGenesisFirst) {
			return &LogJamError{Position: pos, Reason: "a genesis after older records"}
		}
		if (r.Generation < pos.Incarnation || (pos.Seq == 1 && r.Generation != pos.Incarnation)) &&
			!mutationOff(guardLogGenerationIsIncarnation) {
			return &LogJamError{Position: pos, Reason: "a record whose generation is not its incarnation's"}
		}
		if r.Kind == LogRecordCeremony && r.Restore != nil && i > 0 && recs[i-1].Position != r.Restore.OldHead &&
			!mutationOff(guardRestoreOldHeadIsPrevious) {
			return &LogJamError{Position: pos, Reason: "a restore record whose old head is not the record before it"}
		}
		if r.Kind == LogRecordCheckpoint && r.Checkpoint != nil && r.Checkpoint.HighestGeneration > r.Generation &&
			!mutationOff(guardLogGenerationMonotone) {
			return &LogJamError{Position: pos, Reason: "a checkpoint that summarises a newer generation than its own"}
		}
		if i == 0 {
			cur = r.Generation
			continue
		}
		switch {
		case r.Generation < cur && !mutationOff(guardLogGenerationMonotone):
			return &LogJamError{Position: pos, Reason: "a record of an older generation than the records before it"}
		case pos.Seq == 1:
			if pos.Incarnation <= cur && !mutationOff(guardLogIncarnationAbove) {
				return &LogJamError{Position: pos, Reason: "a new incarnation not above every generation before it"}
			}
		case r.Kind == LogRecordGenerationAdvance:
			if r.Generation <= cur && !mutationOff(guardLogGenerationOnlyAdvances) {
				return &LogJamError{Position: pos, Reason: "a generation advance that does not raise the generation"}
			}
		default:
			if r.Generation != cur && !mutationOff(guardLogGenerationOnlyAdvances) {
				return &LogJamError{Position: pos, Reason: "a generation change without a generation advance or a new incarnation"}
			}
		}
		cur = max(cur, r.Generation)
	}
	return nil
}

// LogIncarnation summarises one incarnation of a Provider's log, as far as
// a read (from the newest checkpoint on) shows it.
type LogIncarnation struct {
	// Incarnation is the incarnation (its opening generation).
	Incarnation uint64
	// First is the first record of it the read holds.
	First LogPosition
	// Head is its last record.
	Head LogPosition
	// Checkpoint is its newest checkpoint the read holds (zero: none).
	Checkpoint LogPosition
}

// LogIncarnations groups recs (in position order) by incarnation, oldest
// first; the last one holds the log head.
func LogIncarnations(recs []LogRecord) []LogIncarnation {
	var out []LogIncarnation
	for _, r := range recs {
		n := len(out)
		if n == 0 || out[n-1].Incarnation != r.Position.Incarnation {
			out = append(out, LogIncarnation{Incarnation: r.Position.Incarnation, First: r.Position})
			n++
		}
		out[n-1].Head = r.Position
		if r.Kind == LogRecordCheckpoint {
			out[n-1].Checkpoint = r.Position
		}
	}
	return out
}

// generationReflected reports whether generation g is already the Lease's
// and the floor record's generation (the effect of a generation advance to
// g was applied).
func generationReflected(g uint64, v view) bool {
	if mutationOff(guardAbsorbAdvanceReflected) {
		return true
	}
	return v.lease.hasGeneration && v.lease.generation == g && v.floor.exists && v.floor.generation == g
}

// absorbFirst reports whether head, one record past the floor record's
// applied position, may be absorbed by raising the applied position alone:
// a record of this install and generation whose effect needs nothing (a
// consumed request, a recovery policy, an issuer certification), or a
// generation advance to this generation that the Lease and the floor
// record already reflect.
func (a *Authority) absorbFirst(head LogRecord, v view) bool {
	if head.InstallID != a.installHex || head.Generation != a.generation {
		return false
	}
	switch head.Kind {
	case LogRecordRequestConsumed, LogRecordRecoveryPolicy, LogRecordIssuerCertified:
		return true
	case LogRecordGenerationAdvance:
		return head.Advance != nil && head.Advance.Generation == a.generation && generationReflected(a.generation, v)
	}
	return false
}

// AppendGenerationAdvance appends adv to providerUID's authority log at its
// head + 1, the log first: the Lease, the floor record's generation and its
// applied position are left to the caller, which applies the advance's
// effect and then raises the applied position (a crash between them leaves
// the log one record ahead, which is absorbed once the Lease and the floor
// record reflect the new generation). The record is signed by the new
// generation's issuer, so the authority must run at adv.Generation (its log
// signs at that generation). An advance to adv.Generation already at the
// head is returned as it is; a log already at or past adv.Generation
// otherwise is ErrLogGenerationConflict. It fails closed as ConsumeRequest
// does and needs a current term.
func (a *Authority) AppendGenerationAdvance(ctx context.Context, providerUID string, adv GenerationAdvance) (LogRecord, error) {
	if err := checkAdvance(adv); err != nil {
		return LogRecord{}, fmt.Errorf("append generation advance: %w", err)
	}
	if adv.Generation != a.generation {
		return LogRecord{}, fmt.Errorf("append generation advance: the authority runs at generation %d, not %d: %w",
			a.generation, adv.Generation, ErrLogGenerationConflict)
	}
	return a.appendLogRecord(ctx, providerUID, false, func(v view, h RecoveryHistory) (*LogRecord, *LogRecord, error) {
		head := v.recs[len(v.recs)-1]
		// A resumed call: the same advance anywhere in the current
		// incarnation is the one this call would write.
		for i := len(v.recs) - 1; i >= 0; i-- {
			r := v.recs[i]
			if r.Position.Incarnation != head.Position.Incarnation {
				break
			}
			if r.Kind == LogRecordGenerationAdvance && r.Advance != nil && *r.Advance == adv {
				return nil, &r, nil
			}
		}
		if d, ok := h.Certified[adv.Generation]; (!ok || d != adv.IssuerCertDigest) && !mutationOff(guardAdvanceIssuerCertified) {
			return nil, nil, fmt.Errorf("append generation advance to %d: the log records no certification of that issuer "+
				"certificate: %w", adv.Generation, ErrLogGenerationConflict)
		}
		if hg := checkpointOf(v.recs).HighestGeneration; hg >= adv.Generation && !mutationOff(guardAdvanceAboveLog) {
			return nil, nil, fmt.Errorf("append generation advance to %d: the log is already at generation %d: %w",
				adv.Generation, hg, ErrLogGenerationConflict)
		}
		cp := adv
		return &LogRecord{Kind: LogRecordGenerationAdvance, Advance: &cp}, nil, nil
	})
}

// AppendIssuerCertified records in providerUID's authority log that the
// anchor certificate of c.Generation's issuer, with digest
// c.CertificateDigest, was verified (log first, then the floor record's
// applied position, like a consumed request). A certification the log
// already holds is not written again; another digest for a generation the
// log already certified is ErrLogGenerationConflict. It fails closed as
// ConsumeRequest does and needs a current term.
func (a *Authority) AppendIssuerCertified(ctx context.Context, providerUID string, c IssuerCertification) (LogRecord, error) {
	if err := checkCertification(c); err != nil {
		return LogRecord{}, fmt.Errorf("record issuer certification: %w", err)
	}
	return a.appendHistory(ctx, providerUID, func(h RecoveryHistory) (*LogRecord, error) {
		if d, ok := h.Certified[c.Generation]; ok {
			if d != c.CertificateDigest && !mutationOff(guardIssuerCertifiedOnce) {
				return nil, fmt.Errorf("record issuer certification of generation %d: the log certifies another certificate: %w",
					c.Generation, ErrLogGenerationConflict)
			}
			if d == c.CertificateDigest {
				return nil, nil
			}
		}
		cc := c
		return &LogRecord{Kind: LogRecordIssuerCertified, Certified: &cc}, nil
	})
}

// IncarnationOpened is what OpenIncarnation wrote or found.
type IncarnationOpened struct {
	// Restore is the restore record at sequence 1 (zero when a checkpoint
	// already hides it).
	Restore LogRecord
	// Checkpoint is the checkpoint at sequence 2.
	Checkpoint LogRecord
}

// OpenIncarnation opens incarnation g (the authority's generation) of
// providerUID's log: a restore record r at sequence 1, chained to the
// current head (r.OldHead, when set, must name it), then a checkpoint at
// sequence 2 that carries the whole log's summary forward (checkpointOf).
// The authority must run at g, which must exceed every generation the log
// names, and r.CounterFloor must exceed every counter the log, the floor
// record and the Lease recorded (and lie in g's counter region). It writes
// nothing else: the Lease, the floor record and the initialised marker are
// the caller's (the restore record is the commit point; a crash after it is
// resumed by calling again, which writes the checkpoint). An incarnation g
// already open is returned as found. A retired Provider is never reopened.
// The log must already record g's issuer certification with
// r.IssuerCertDigest and the request r.Request as consumed with its spec
// digest after its newest checkpoint. After the restore record it reads the
// log again: a record written into the old incarnation after the old head
// meanwhile fails it before the checkpoint.
//
// The counter floor is the caller's: besides the counters this function
// checks, the executor must raise it above every verified host-reported
// high-water counter and every counter found in noncurrent versions of the
// log's objects (which a read from the newest checkpoint does not show).
// It must also lie below the end of g's counter region.
//
// It fails closed as ConsumeRequest does and needs a current term.
func (a *Authority) OpenIncarnation(ctx context.Context, providerUID string, r IncarnationRestore) (IncarnationOpened, error) {
	nonce, ok := a.cfg.Lock.Term()
	if !ok {
		return IncarnationOpened{}, fmt.Errorf("%w: this manager holds no current term", ErrRecoveryHistoryUnavailable)
	}
	g := a.generation
	mu := a.lockProvider(providerUID)
	defer mu.Unlock()
	for attempt := 0; attempt < maxHistoryAttempts; attempt++ {
		v, err := a.readHistory(ctx, providerUID)
		if err != nil {
			return IncarnationOpened{}, err
		}
		if len(v.recs) == 0 {
			return IncarnationOpened{}, fmt.Errorf("%w: the Provider's authority log was never initialised", ErrRecoveryHistoryUnavailable)
		}
		if len(v.floor.pending) > 0 {
			return IncarnationOpened{}, fmt.Errorf("%w: queued revocations must be written to the authority log first",
				ErrRecoveryHistoryUnavailable)
		}
		head := v.recs[len(v.recs)-1]
		var out IncarnationOpened
		switch {
		case head.Position.Incarnation > g:
			return IncarnationOpened{}, fmt.Errorf("open incarnation %d: the log is in incarnation %d: %w", g,
				head.Position.Incarnation, ErrLogGenerationConflict)
		case head.Position.Incarnation == g:
			// Opened already (a crash after the restore record, or a
			// repeated call): finish with the checkpoint.
			for _, rec := range v.recs {
				switch rec.Position {
				case LogPosition{Incarnation: g, Seq: 1}:
					out.Restore = rec
				case LogPosition{Incarnation: g, Seq: 2}:
					out.Checkpoint = rec
				}
			}
			if out.Restore.Kind == LogRecordCeremony && out.Restore.Restore != nil &&
				out.Restore.Restore.Request.RequestUID != r.Request.RequestUID {
				return IncarnationOpened{}, fmt.Errorf("open incarnation %d: another request opened it: %w", g, ErrLogGenerationConflict)
			}
			if out.Checkpoint.Kind == LogRecordCheckpoint {
				return out, nil
			}
			if head.Position != (LogPosition{Incarnation: g, Seq: 1}) {
				return IncarnationOpened{}, fmt.Errorf("open incarnation %d: its second record is not a checkpoint: %w", g,
					ErrLogGenerationConflict)
			}
		default:
			restore, err := a.checkOpen(v, head, r)
			if err != nil {
				return IncarnationOpened{}, err
			}
			if _, ok := a.cfg.Lock.Term(); !ok {
				return IncarnationOpened{}, fmt.Errorf("%w: the term may have ended", ErrRecoveryHistoryUnavailable)
			}
			rec, err := a.cfg.Log.Append(ctx, LogRecord{Kind: LogRecordCeremony, InstallID: a.installHex, ProviderUID: providerUID,
				Position: LogPosition{Incarnation: g, Seq: 1}, Generation: g, TermNonce: nonce, Restore: &restore})
			if errors.Is(err, ErrLogPositionTaken) {
				continue
			}
			if err != nil {
				return IncarnationOpened{}, fmt.Errorf("%w: append the restore record: %w", ErrRecoveryHistoryUnavailable, err)
			}
			out.Restore = rec
			if err := a.recheckOldHead(ctx, providerUID, restore.OldHead, rec); err != nil {
				return out, err
			}
			v.recs = append(v.recs, rec)
		}
		cp := checkpointOf(v.recs)
		if _, ok := a.cfg.Lock.Term(); !ok {
			return IncarnationOpened{}, fmt.Errorf("%w: the term may have ended", ErrRecoveryHistoryUnavailable)
		}
		rec, err := a.cfg.Log.Append(ctx, LogRecord{Kind: LogRecordCheckpoint, InstallID: a.installHex, ProviderUID: providerUID,
			Position: LogPosition{Incarnation: g, Seq: 2}, Generation: g, TermNonce: nonce, Checkpoint: &cp})
		if errors.Is(err, ErrLogPositionTaken) {
			continue
		}
		if err != nil {
			return IncarnationOpened{}, fmt.Errorf("%w: append the incarnation's checkpoint: %w", ErrRecoveryHistoryUnavailable, err)
		}
		out.Checkpoint = rec
		return out, nil
	}
	return IncarnationOpened{}, fmt.Errorf("%w: the authority log kept moving", ErrRecoveryHistoryUnavailable)
}

// recheckOldHead reads providerUID's log again after the restore record
// rec was appended: the old incarnation must still end at oldHead (no
// record was written into it after it, concurrently), and rec must follow
// it. A record after the old head is an incarnation anomaly: the read jams,
// and the error says so (the caller must not write the checkpoint).
func (a *Authority) recheckOldHead(ctx context.Context, providerUID string, oldHead LogPosition, rec LogRecord) error {
	if mutationOff(guardOpenIncarnationRecheck) {
		return nil
	}
	recs, err := a.cfg.Log.Records(ctx, providerUID)
	if err == nil {
		err = checkRecords(recs, providerUID)
	}
	if err != nil {
		return fmt.Errorf("open incarnation %d: the old incarnation changed after the restore record: %w: %w",
			rec.Position.Incarnation, ErrLogGenerationConflict, err)
	}
	n := len(recs)
	if n < 2 || recs[n-1].Position != rec.Position || recs[n-2].Position != oldHead {
		return fmt.Errorf("open incarnation %d: the old incarnation does not end at %d/%d: %w", rec.Position.Incarnation,
			oldHead.Incarnation, oldHead.Seq, ErrLogGenerationConflict)
	}
	return nil
}

// checkOpen checks a new incarnation at the authority's generation against
// the log read in v (head its last record) and returns the restore record
// to write, naming head as the old head.
func (a *Authority) checkOpen(v view, head LogRecord, r IncarnationRestore) (IncarnationRestore, error) {
	g := a.generation
	sum := checkpointOf(v.recs)
	if sum.ProviderRetired {
		return IncarnationRestore{}, fmt.Errorf("open incarnation %d: the Provider is retired: %w", g, ErrLogGenerationConflict)
	}
	if sum.HighestGeneration >= g && !mutationOff(guardOpenIncarnationAbove) {
		return IncarnationRestore{}, fmt.Errorf("open incarnation %d: the log already names generation %d: %w", g,
			sum.HighestGeneration, ErrLogGenerationConflict)
	}
	h := historyOf(v.recs)
	if d, ok := h.Certified[g]; (!ok || d != r.IssuerCertDigest) && !mutationOff(guardRestoreIssuerCertified) {
		return IncarnationRestore{}, fmt.Errorf("open incarnation %d: the log records no certification of that issuer certificate: %w",
			g, ErrLogGenerationConflict)
	}
	if spec, ok := h.ConsumedSpec[r.Request.RequestUID]; (!ok || spec != r.Request.SpecDigest) && !mutationOff(guardRestoreRequestConsumed) {
		return IncarnationRestore{}, fmt.Errorf("open incarnation %d: the log shows no consumed record of request %s with that "+
			"spec digest after its newest checkpoint: %w", g, r.Request.RequestUID, ErrLogGenerationConflict)
	}
	if !r.OldHead.IsZero() && r.OldHead != head.Position {
		return IncarnationRestore{}, fmt.Errorf("open incarnation %d: the log head moved to %d/%d: %w", g,
			head.Position.Incarnation, head.Position.Seq, ErrLogGenerationConflict)
	}
	floor := max(sum.HighestCounter, v.floor.issued)
	if v.lease.hasEpoch {
		floor = max(floor, v.lease.epoch)
	}
	if r.CounterFloor <= floor && !mutationOff(guardRestoreCounterAbove) {
		return IncarnationRestore{}, fmt.Errorf("open incarnation %d: the counter floor %d is not above %d: %w", g,
			r.CounterFloor, floor, ErrLogGenerationConflict)
	}
	out := r
	out.OldHead = head.Position
	out.ExcludedHosts = append([]string(nil), r.ExcludedHosts...)
	out.Request.Approvals = append([]LogApproval(nil), r.Request.Approvals...)
	if err := checkRestore(out, LogPosition{Incarnation: g, Seq: 1}); err != nil {
		return IncarnationRestore{}, fmt.Errorf("open incarnation %d: %w", g, err)
	}
	return out, nil
}
