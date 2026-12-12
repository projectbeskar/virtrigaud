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
	"slices"
)

// The authority's side of generation batches (logrecord_batch.go): the
// appends of the batch records, and the grant key gate. The appends are the
// interface a ceremony that carries out a batch calls (the clock-floor reset
// executor, and the agent-facing reset that builds on it).

// ErrGenerationBatchOpen reports a grant key, or a second batch, refused
// because a generation batch is open.
var ErrGenerationBatchOpen = errors.New("a generation batch is open")

// batchRecordKind reports whether k is a generation batch record kind (an
// open, a close or a clock-floor reset): records with no effect of their
// own to apply, absorbed like a consumed request.
func batchRecordKind(k LogRecordKind) bool {
	return k == LogRecordGenerationBatchOpen || k == LogRecordGenerationBatchClose || k == LogRecordClockFloorReset
}

// noteBatch keeps the generation batch recs (providerUID's log as read or
// written) leave open, for CheckGrantGeneration.
func (a *Authority) noteBatch(providerUID string, recs []LogRecord) {
	ob := openBatchOf(recs)
	a.mu.Lock()
	defer a.mu.Unlock()
	if ob == nil {
		delete(a.batches, providerUID)
		return
	}
	a.batches[providerUID] = *ob
}

// openBatch is the generation batch some surveyed log of w leaves open (the
// lowest generation when several do; ok false when none does).
func (w *restoreWorld) openBatch() (GenerationBatchOpen, bool) {
	var out GenerationBatchOpen
	found := false
	for _, p := range w.all() {
		if b := openBatchOf(w.surveys[p.UID].Records); b != nil && (!found || b.Generation < out.Generation) {
			out, found = *b, true
		}
	}
	return out, found
}

// OpenBatch returns the generation batch this authority last saw open in
// any fencing Provider's log (the lowest generation when several are; ok
// false when none is).
func (a *Authority) OpenBatch() (GenerationBatchOpen, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out GenerationBatchOpen
	found := false
	for _, b := range a.batches {
		if !found || b.Generation < out.Generation {
			out, found = *b.clone(), true
		}
	}
	return out, found
}

// CheckGrantGeneration refuses (ErrGenerationBatchOpen) a grant key of
// generation g while a generation batch of generation g or below is open in
// a log this authority read or wrote: no ordinary grant is signed at or above
// an open batch's generation until the batch is closed. The custody signer
// asks it before it moves or uses a grant key.
func (a *Authority) CheckGrantGeneration(g uint64) error {
	if mutationOff(guardBatchGrantGate) {
		return nil
	}
	if b, ok := a.OpenBatch(); ok && g >= b.Generation {
		return fmt.Errorf("a grant key at authority generation %d: %w (generation %d, cause %s)", g, ErrGenerationBatchOpen,
			b.Generation, b.Cause)
	}
	return nil
}

// OpenGenerationBatch appends the open record of batch b to providerUID's
// log, at its head + 1 and at the authority's generation (below
// b.Generation), then raises the floor record's applied position (log first,
// like a consumed request). The same batch already open is returned as it
// is; another open batch is ErrGenerationBatchOpen. It fails closed as
// ConsumeRequest does and needs a current term.
func (a *Authority) OpenGenerationBatch(ctx context.Context, providerUID string, b GenerationBatchOpen) (LogRecord, error) {
	if err := checkBatchOpen(b, a.gen()); err != nil {
		return LogRecord{}, fmt.Errorf("open generation batch: %w", err)
	}
	return a.appendLogRecord(ctx, providerUID, true, func(v view, _ RecoveryHistory) (*LogRecord, *LogRecord, error) {
		if ob := openBatchOf(v.recs); ob != nil {
			if !ob.Equal(b) {
				return nil, nil, fmt.Errorf("open generation batch %d: %w (generation %d)", b.Generation, ErrGenerationBatchOpen,
					ob.Generation)
			}
			if r, ok := batchOpenRecord(v.recs, b); ok {
				return nil, &r, nil
			}
			// Carried by a checkpoint: open, without a record to return.
			return nil, &LogRecord{Kind: LogRecordGenerationBatchOpen, ProviderUID: providerUID, BatchOpen: b.clone()}, nil
		}
		if hg := highestBatchGeneration(v.recs); hg >= b.Generation {
			return nil, nil, fmt.Errorf("open generation batch %d: the log already records a batch of generation %d: %w",
				b.Generation, hg, ErrLogGenerationConflict)
		}
		return &LogRecord{Kind: LogRecordGenerationBatchOpen, BatchOpen: b.clone()}, nil, nil
	})
}

// highestBatchGeneration is the highest generation a batch record of recs
// (or an open or finished batch a checkpoint carries) names (0: none). A new batch's
// generation lies above it, so a batch's records are found by its
// generation.
func highestBatchGeneration(recs []LogRecord) uint64 {
	var hg uint64
	for _, r := range recs {
		switch {
		case r.BatchOpen != nil:
			hg = max(hg, r.BatchOpen.Generation)
		case r.BatchClose != nil:
			hg = max(hg, r.BatchClose.Generation)
		case r.Checkpoint != nil:
			if r.Checkpoint.OpenBatch != nil {
				hg = max(hg, r.Checkpoint.OpenBatch.Generation)
			}
			for _, f := range r.Checkpoint.FinishedBatches {
				hg = max(hg, f.Open.Generation)
			}
		}
	}
	return hg
}

// batchOpenRecord finds the open record of b in recs.
func batchOpenRecord(recs []LogRecord, b GenerationBatchOpen) (LogRecord, bool) {
	for _, r := range recs {
		if r.Kind == LogRecordGenerationBatchOpen && r.BatchOpen != nil && r.BatchOpen.Equal(b) {
			return r, true
		}
	}
	return LogRecord{}, false
}

// batchCloseRecord finds the close record of generation g in recs.
func batchCloseRecord(recs []LogRecord, g uint64) (LogRecord, bool) {
	for _, r := range recs {
		if r.Kind == LogRecordGenerationBatchClose && r.BatchClose != nil && r.BatchClose.Generation == g {
			return r, true
		}
	}
	return LogRecord{}, false
}

// AbandonGenerationBatch closes batch b in providerUID's log as abandoned,
// at the authority's generation (below b.Generation; log first, then the
// floor record's applied position). It is refused once the log reached
// b.Generation (the batch's generation advance is its commit point; it is
// then closed, never abandoned). A log without b open (never opened, or
// already closed) is left as it is.
func (a *Authority) AbandonGenerationBatch(ctx context.Context, providerUID string, b GenerationBatchOpen) (LogRecord, error) {
	c := GenerationBatchClose{Generation: b.Generation, Cause: b.Cause, Abandoned: true}
	return a.appendLogRecord(ctx, providerUID, true, func(v view, _ RecoveryHistory) (*LogRecord, *LogRecord, error) {
		if r, ok := batchCloseRecord(v.recs, b.Generation); ok {
			return nil, &r, nil
		}
		ob := openBatchOf(v.recs)
		if ob == nil || !ob.Equal(b) {
			return nil, &LogRecord{}, nil
		}
		cc := c
		return &LogRecord{Kind: LogRecordGenerationBatchClose, BatchClose: &cc}, nil, nil
	})
}

// AppendClockFloorReset appends the clock-floor reset record rec (Kind,
// HostID, EnrolmentID and Reset set) of the open batch of generation g to
// providerUID's log, signed at g after the batch's generation advance: the
// log is then ahead of the floor record (the advance's effect is applied
// once the batch is closed), and the floor record is left as it is. A reset
// record of the same request, host and challenge nonce already in the log
// is returned as it is (a request whose host's challenge expired before its
// grant was delivered is recorded again, with a new challenge). The custody
// must sign at g (prepared). It fails closed as ConsumeRequest does and
// needs a current term.
func (a *Authority) AppendClockFloorReset(ctx context.Context, providerUID string, g uint64, rec LogRecord) (LogRecord, error) {
	if rec.Kind != LogRecordClockFloorReset || rec.Reset == nil {
		return LogRecord{}, fmt.Errorf("append clock-floor reset: %w: not a clock-floor reset record", errRecordInvalid)
	}
	in := rec
	in.Generation = g
	if err := checkReset(in); err != nil {
		return LogRecord{}, fmt.Errorf("append clock-floor reset: %w", err)
	}
	if len(in.Reset.CustodySourceKeyDigests) == 0 && !mutationOff(guardResetRecordKeys) {
		return LogRecord{}, fmt.Errorf("append clock-floor reset: %w: the record carries no custody source key digests", errRecordInvalid)
	}
	return a.appendInBatch(ctx, providerUID, g, func(v view, ob *GenerationBatchOpen) (*LogRecord, *LogRecord, error) {
		if r, ok := resetRecordOf(v.recs, rec.Reset.Request.RequestUID, rec.HostID, rec.Reset.ChallengeNonce); ok {
			return nil, &r, nil
		}
		if ob == nil || ob.Generation != g {
			return nil, nil, fmt.Errorf("append clock-floor reset: generation batch %d is not open: %w", g, ErrLogGenerationConflict)
		}
		out := in
		out.Reset = cloneReset(rec.Reset)
		return &out, nil, nil
	})
}

// resetRecordOf finds the reset record of request uid, host and challenge
// nonce in recs.
func resetRecordOf(recs []LogRecord, uid, host, nonce string) (LogRecord, bool) {
	for _, r := range recs {
		if r.Kind == LogRecordClockFloorReset && r.Reset != nil && r.Reset.Request.RequestUID == uid && r.HostID == host &&
			r.Reset.ChallengeNonce == nonce {
			return r, true
		}
	}
	return LogRecord{}, false
}

// resetRecordsIn are the reset records of request uid at generation g in
// recs, in log order.
func resetRecordsIn(recs []LogRecord, uid string, g uint64) []LogRecord {
	var out []LogRecord
	for _, r := range recs {
		if r.Kind == LogRecordClockFloorReset && r.Reset != nil && r.Reset.Request.RequestUID == uid && r.Generation == g {
			out = append(out, r)
		}
	}
	return out
}

// cloneReset returns a deep copy of r.
func cloneReset(r *ClockFloorReset) *ClockFloorReset {
	c := *r
	c.Request.Approvals = slices.Clone(r.Request.Approvals)
	c.CustodySourceKeyDigests = slices.Clone(r.CustodySourceKeyDigests)
	return &c
}

// CloseGenerationBatch closes the open batch b in providerUID's log with
// the requests carried out (ascending), signed at b.Generation after the
// batch's generation advance; the floor record is left to the ceremony
// (which moves it with the authority). A close of b's generation already in
// the log is returned as it is when it names the same requests, and is
// ErrLogGenerationConflict otherwise. The custody must sign at
// b.Generation. It fails closed as ConsumeRequest does and needs a current
// term.
func (a *Authority) CloseGenerationBatch(ctx context.Context, providerUID string, b GenerationBatchOpen, done []string) (LogRecord, error) {
	c := GenerationBatchClose{Generation: b.Generation, Cause: b.Cause, RequestUIDs: slices.Clone(done)}
	if err := checkBatchClose(c, b.Generation); err != nil {
		return LogRecord{}, fmt.Errorf("close generation batch: %w", err)
	}
	return a.appendInBatch(ctx, providerUID, b.Generation, func(v view, ob *GenerationBatchOpen) (*LogRecord, *LogRecord, error) {
		if r, ok := batchCloseRecord(v.recs, b.Generation); ok {
			if r.BatchClose.Abandoned || !slices.Equal(r.BatchClose.RequestUIDs, c.RequestUIDs) {
				return nil, nil, fmt.Errorf("close generation batch %d: the log closes it otherwise: %w", b.Generation,
					ErrLogGenerationConflict)
			}
			return nil, &r, nil
		}
		if ob == nil || !ob.Equal(b) {
			return nil, nil, fmt.Errorf("close generation batch %d: it is not open: %w", b.Generation, ErrLogGenerationConflict)
		}
		cc := c
		return &LogRecord{Kind: LogRecordGenerationBatchClose, Generation: b.Generation, BatchClose: &cc}, nil, nil
	})
}

// batchBuild builds a batch append from the view read and the batch it
// leaves open (nil: none): rec to append, or existing, a record already in
// the log that makes the append unnecessary.
type batchBuild func(v view, open *GenerationBatchOpen) (rec *LogRecord, existing *LogRecord, err error)

// appendInBatch appends the record build returns at providerUID's head + 1,
// at generation g, without raising the floor record's applied position: the
// log may be ahead of the floor record by the batch's own records (its
// generation advance and what follows it). It takes the Provider's
// evaluation lock and reads the log failing closed; a lost conditional
// create re-reads.
func (a *Authority) appendInBatch(ctx context.Context, providerUID string, g uint64, build batchBuild) (LogRecord, error) {
	mu := a.lockProvider(providerUID)
	defer mu.Unlock()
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
		rec, existing, err := build(v, openBatchOf(v.recs))
		switch {
		case err != nil:
			return LogRecord{}, err
		case existing != nil:
			return *existing, nil
		case rec == nil:
			return LogRecord{}, nil
		}
		head := v.recs[len(v.recs)-1]
		rec.InstallID, rec.ProviderUID, rec.Position, rec.Generation, rec.TermNonce = a.installHex, providerUID,
			head.Position.Next(), g, nonce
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
		return out, nil
	}
	return LogRecord{}, fmt.Errorf("%w: the authority log kept moving", ErrRecoveryHistoryUnavailable)
}

// OpenBatchOf is the generation batch recs (a log read from its newest
// checkpoint on) leave open; nil when none.
func OpenBatchOf(recs []LogRecord) *GenerationBatchOpen { return openBatchOf(recs) }

// BatchGenerations are the generations the batch records of recs (and the
// open and finished batches a checkpoint carries) name, ascending and
// distinct. A new generation lies above every one of them: a batch's
// generation is never used again, even one abandoned before anything was
// written at it.
func BatchGenerations(recs []LogRecord) []uint64 {
	seen := map[uint64]bool{}
	for _, r := range recs {
		switch {
		case r.BatchOpen != nil:
			seen[r.BatchOpen.Generation] = true
		case r.BatchClose != nil:
			seen[r.BatchClose.Generation] = true
		case r.Checkpoint != nil:
			if r.Checkpoint.OpenBatch != nil {
				seen[r.Checkpoint.OpenBatch.Generation] = true
			}
			for _, f := range r.Checkpoint.FinishedBatches {
				seen[f.Open.Generation] = true
			}
		}
	}
	out := make([]uint64, 0, len(seen))
	for g := range seen {
		out = append(out, g)
	}
	slices.Sort(out)
	return out
}
