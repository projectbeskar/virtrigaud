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

	"github.com/projectbeskar/virtrigaud/internal/operation"
)

// ErrRequestNotConsumed reports a host action record for a request the
// Provider's log does not record as consumed: nothing is done on a host for
// a request before its consumption is in the log.
var ErrRequestNotConsumed = errors.New("the recovery request is not consumed in the authority log")

// ErrHostActionFinished reports a host action record for a request the log
// records as finished: nothing more is done for it.
var ErrHostActionFinished = errors.New("the log records the host action request as finished")

// AppendHostAction appends the host action record rec (its HostID,
// EnrolmentID and HostAction set) to providerUID's authority log after the
// head, the log first, then raises the floor record's applied position as a
// consumed request record does. The request must be consumed in the log
// already (ErrRequestNotConsumed otherwise). A host action record of the
// same request and host already in the log (among the records read from the
// newest checkpoint, or carried by it) is returned as it is, whatever it
// names: the record written first is the one the action follows. A request
// the log records as finished takes no record (ErrHostActionFinished). It
// fails closed as ConsumeRequest does and needs a current term.
func (a *Authority) AppendHostAction(ctx context.Context, providerUID string, rec LogRecord) (LogRecord, error) {
	rec.Kind = LogRecordHostAction
	if err := checkHostAction(rec); err != nil {
		return LogRecord{}, fmt.Errorf("append host action: %w", err)
	}
	h := *rec.HostAction
	return a.appendLogRecord(ctx, providerUID, true, func(v view, hist RecoveryHistory) (*LogRecord, *LogRecord, error) {
		if !hist.Consumed[h.RequestUID] && !mutationOff(guardHostActionAfterConsumed) {
			return nil, nil, fmt.Errorf("append host action for request %s: %w", h.RequestUID, ErrRequestNotConsumed)
		}
		if existing := hostActionIn(v.recs, h.RequestUID, rec.HostID); existing != nil && !mutationOff(guardHostActionOnce) {
			return nil, existing, nil
		}
		if _, done := finishedIn(v.recs, h.RequestUID); done && !mutationOff(guardHostActionFinishedRecorded) {
			return nil, nil, fmt.Errorf("append host action for request %s: %w", h.RequestUID, ErrHostActionFinished)
		}
		out := LogRecord{Kind: LogRecordHostAction, HostID: rec.HostID, EnrolmentID: rec.EnrolmentID, HostAction: &h}
		return &out, nil, nil
	})
}

// hostActionIn returns the first host action record of request requestUID
// for host among recs (nil when none).
func hostActionIn(recs []LogRecord, requestUID, host string) *LogRecord {
	for i := range recs {
		r := recs[i]
		if r.Kind == LogRecordCheckpoint && r.Checkpoint != nil {
			for _, s := range r.Checkpoint.HostActions {
				if s.HostAction.RequestUID == requestUID && s.HostID == host {
					out := s.record()
					return &out
				}
			}
		}
		if r.Kind == LogRecordHostAction && r.HostAction != nil && r.HostAction.RequestUID == requestUID && r.HostID == host &&
			host != "" {
			return &r
		}
	}
	return nil
}

// finishedIn reports whether recs (from the newest checkpoint on) record
// request requestUID's host actions as finished, and then whether they
// completed.
func finishedIn(recs []LogRecord, requestUID string) (completed, finished bool) {
	for _, r := range recs {
		switch {
		case r.Kind == LogRecordCheckpoint && r.Checkpoint != nil:
			for _, f := range r.Checkpoint.FinishedHostActions {
				if f.RequestUID == requestUID {
					return f.Completed, true
				}
			}
		case r.Kind == LogRecordHostAction && r.HostAction != nil && r.HostID == "" && r.HostAction.Finished &&
			r.HostAction.RequestUID == requestUID:
			return r.HostAction.Completed, true
		}
	}
	return false, false
}

// HostActionFinished reports whether providerUID's log records request
// requestUID's host actions as finished, and then whether they completed. It
// fails closed as RecoveryHistory does.
func (a *Authority) HostActionFinished(ctx context.Context, providerUID, requestUID string) (completed, finished bool, err error) {
	mu := a.lockProvider(providerUID)
	defer mu.Unlock()
	v, err := a.readHistory(ctx, providerUID)
	if err != nil {
		return false, false, err
	}
	completed, finished = finishedIn(v.recs, requestUID)
	return completed, finished, nil
}

// FinishHostAction appends the finished record of request requestUID (a
// Provider-level host action record naming the outcome) to providerUID's
// log, the log first as AppendHostAction does: from then on nothing more is
// done for the request, and checkpoints carry only that it finished. A
// finished record already in the log is returned as it is.
func (a *Authority) FinishHostAction(ctx context.Context, providerUID, requestUID, specDigest, action string, completed bool) (LogRecord,
	error) {
	h := HostActionRecord{Action: action, RequestUID: requestUID, SpecDigest: specDigest, Finished: true, Completed: completed}
	if err := checkHostAction(LogRecord{HostAction: &h}); err != nil {
		return LogRecord{}, fmt.Errorf("finish host action: %w", err)
	}
	return a.appendLogRecord(ctx, providerUID, true, func(v view, hist RecoveryHistory) (*LogRecord, *LogRecord, error) {
		if !hist.Consumed[requestUID] {
			return nil, nil, fmt.Errorf("finish host action for request %s: %w", requestUID, ErrRequestNotConsumed)
		}
		if c, done := finishedIn(v.recs, requestUID); done {
			hh := h
			hh.Completed = c
			return nil, &LogRecord{Kind: LogRecordHostAction, HostAction: &hh}, nil
		}
		return &LogRecord{Kind: LogRecordHostAction, HostAction: &h}, nil, nil
	})
}

// HostActionRecords returns the per-host host action records of request
// requestUID in providerUID's authority log (from the newest checkpoint on),
// by host: the first one of each host, whether it lies after the newest
// checkpoint or the checkpoint carries it. It fails closed as RecoveryHistory does.
func (a *Authority) HostActionRecords(ctx context.Context, providerUID, requestUID string) (map[string]LogRecord, error) {
	mu := a.lockProvider(providerUID)
	defer mu.Unlock()
	v, err := a.readHistory(ctx, providerUID)
	if err != nil {
		return nil, err
	}
	out := map[string]LogRecord{}
	for _, r := range v.recs {
		if r.Kind == LogRecordCheckpoint && r.Checkpoint != nil {
			for _, s := range r.Checkpoint.HostActions {
				if _, ok := out[s.HostID]; !ok && s.HostAction.RequestUID == requestUID {
					out[s.HostID] = s.record()
				}
			}
		}
		if r.Kind != LogRecordHostAction || r.HostAction == nil || r.HostAction.RequestUID != requestUID || r.HostID == "" {
			continue
		}
		if _, ok := out[r.HostID]; !ok {
			out[r.HostID] = r
		}
	}
	return out, nil
}

// errNoNewEpoch reports a forced acquisition that did not end with a new
// epoch above the one before.
var errNoNewEpoch = errors.New("the forced acquisition did not commit a new epoch")

// ForceAcquire makes this term acquire a new epoch for providerUID now,
// without a ceremony: under the Provider's evaluation lock (so no
// evaluation runs in between), the term forgets the epoch it holds for the
// Provider and evaluates it again, which reserves the next counter in the
// authority log, raises the floor record first and commits the counter on
// the Lease with a fresh holder (acquisition steps 4 to 8). Every host then
// has to activate the new epoch before it runs anything, so a grant at the
// old epoch is refused at every host that did. It returns the new epoch; a
// held Provider, or an evaluation that kept the old epoch, is an error.
func (a *Authority) ForceAcquire(ctx context.Context, providerUID string) (operation.Epoch, error) {
	mu := a.lockProvider(providerUID)
	defer mu.Unlock()
	return a.forceAcquireLocked(ctx, providerUID, 0)
}

// forceAcquireLocked is ForceAcquire for a caller that holds providerUID's
// evaluation lock; the new epoch must also reach floor.
func (a *Authority) forceAcquireLocked(ctx context.Context, providerUID string, floor uint64) (operation.Epoch, error) {
	old, had := a.termEpochLocked(providerUID)
	if !mutationOff(guardForceAcquireForgets) {
		a.mu.Lock()
		delete(a.terms, providerUID)
		a.mu.Unlock()
	}
	st := a.evaluateLocked(ctx, providerUID)
	switch {
	case st.Held:
		return operation.Epoch{}, fmt.Errorf("the Provider is held (%s): %s", st.Reason, st.Message)
	case st.Epoch.Counter == 0, had && st.Epoch.Counter <= old.Counter, st.Epoch.Counter < floor:
		return operation.Epoch{}, errNoNewEpoch
	}
	return copyEpoch(st.Epoch), nil
}

// termEpochLocked is this term's epoch for providerUID, without reading
// anything (ok only while the manager holds the term it was committed in).
func (a *Authority) termEpochLocked(providerUID string) (operation.Epoch, bool) {
	nonce, ok := a.cfg.Lock.Term()
	if !ok {
		return operation.Epoch{}, false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	te, have := a.terms[providerUID]
	if !have || te.nonce != nonce {
		return operation.Epoch{}, false
	}
	return copyEpoch(te.epoch), true
}

// fenceFloorIn returns the counter floor of request requestUID's fence among
// recs (from the newest checkpoint on): its Provider-level host action
// record, or the floor a checkpoint carries.
func fenceFloorIn(recs []LogRecord, requestUID string) (uint64, bool) {
	for _, r := range recs {
		switch {
		case r.Kind == LogRecordCheckpoint && r.Checkpoint != nil:
			for _, f := range r.Checkpoint.FenceFloors {
				if f.RequestUID == requestUID {
					return f.Counter, true
				}
			}
		case r.Kind == LogRecordHostAction && r.HostAction != nil && r.HostID == "" && r.HostAction.Action == HostActionFence &&
			r.HostAction.RequestUID == requestUID:
			return r.HostAction.Counter, true
		}
	}
	return 0, false
}

// AcquireFence carries out the forced acquisition of request requestUID's
// fence on providerUID, at most once whatever restarts and checkpoints come
// between, and returns the fence's counter floor: every epoch at or above
// it was acquired after the fence was recorded, so a host that activated
// such an epoch refuses every grant of an epoch from before the fence.
//
// Under the Provider's evaluation lock: the request must be consumed in the
// log (ErrRequestNotConsumed). Without a fence record for the request, the
// Provider-level host action record is appended first, naming the counter
// floor (one above the highest counter the floor record and the Lease
// name, so the next reservation reaches it). Then, only when this term's
// epoch for the Provider is below the floor, the term forgets its epoch and
// acquires a new one (ForceAcquire). A manager that restarts after the
// record holds a new term whose epoch was reserved after it, at or above
// the floor, so it acquires nothing more; checkpoints carry the floor
// forward. It fails closed as ConsumeRequest does and needs a current term.
func (a *Authority) AcquireFence(ctx context.Context, providerUID, requestUID, specDigest string) (uint64, error) {
	mu := a.lockProvider(providerUID)
	defer mu.Unlock()
	v, err := a.readHistory(ctx, providerUID)
	if err != nil {
		return 0, err
	}
	if !historyOf(v.recs).Consumed[requestUID] && !mutationOff(guardHostActionAfterConsumed) {
		return 0, fmt.Errorf("fence for request %s: %w", requestUID, ErrRequestNotConsumed)
	}
	if _, done := finishedIn(v.recs, requestUID); done && !mutationOff(guardHostActionFinishedRecorded) {
		return 0, fmt.Errorf("fence for request %s: %w", requestUID, ErrHostActionFinished)
	}
	floor, ok := fenceFloorIn(v.recs, requestUID)
	if !ok {
		floor = max(v.floor.issued, v.lease.epoch) + 1
		if !mutationOff(guardFenceFloorBeforeAcquire) {
			rec, err := a.appendLogRecordLocked(ctx, providerUID, true, func(v view, _ RecoveryHistory) (*LogRecord, *LogRecord, error) {
				if c, ok := fenceFloorIn(v.recs, requestUID); ok {
					return nil, &LogRecord{Kind: LogRecordHostAction, HostAction: &HostActionRecord{Action: HostActionFence,
						RequestUID: requestUID, SpecDigest: specDigest, Counter: c}}, nil
				}
				return &LogRecord{Kind: LogRecordHostAction, HostAction: &HostActionRecord{Action: HostActionFence,
					RequestUID: requestUID, SpecDigest: specDigest, Counter: floor}}, nil, nil
			})
			if err != nil {
				return 0, fmt.Errorf("record the fence's counter floor: %w", err)
			}
			floor = rec.HostAction.Counter
		}
	}
	if te, have := a.termEpochLocked(providerUID); have && te.Counter >= floor && !mutationOff(guardFenceOnce) {
		return floor, nil
	}
	if _, err := a.forceAcquireLocked(ctx, providerUID, floor); err != nil {
		return 0, fmt.Errorf("force a new acquisition: %w", err)
	}
	return floor, nil
}

// RecordBlob returns the exact stored SignedBlob at pos of providerUID's log,
// verified as a record of this install and of providerUID at pos (what a
// host is sent beside a grant that names the record).
func (l *ObjectLog) RecordBlob(ctx context.Context, providerUID string, pos LogPosition) ([]byte, error) {
	if err := l.ready(ctx); err != nil {
		return nil, err
	}
	blob, _, err := l.cfg.Store.Get(ctx, recordKey(l.cfg.Prefix, l.installHex, providerUID, pos), "")
	if err != nil {
		return nil, err
	}
	o, err := openRecord(blob, l.cfg.Anchors, l.cfg.TrustDomain, l.cfg.InstallID)
	if err != nil {
		return nil, fmt.Errorf("the record at %d/%d of Provider %s: %w", pos.Incarnation, pos.Seq, providerUID, err)
	}
	if o.rec.Position != pos || o.rec.ProviderUID != providerUID {
		return nil, fmt.Errorf("the record at %d/%d of Provider %s is stored at another position or for another Provider: %w",
			pos.Incarnation, pos.Seq, providerUID, errRecordInvalid)
	}
	return blob, nil
}
