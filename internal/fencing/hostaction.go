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

// AppendHostAction appends the host action record rec (its HostID,
// EnrolmentID and HostAction set) to providerUID's authority log after the
// head, the log first, then raises the floor record's applied position as a
// consumed request record does. The request must be consumed in the log
// already (ErrRequestNotConsumed otherwise). A host action record of the
// same request and host already among the records read from the newest
// checkpoint is returned as it is, whatever it names: the record written
// first is the one the action follows. It fails closed as ConsumeRequest
// does and needs a current term.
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
		out := LogRecord{Kind: LogRecordHostAction, HostID: rec.HostID, EnrolmentID: rec.EnrolmentID, HostAction: &h}
		return &out, nil, nil
	})
}

// hostActionIn returns the first host action record of request requestUID
// for host among recs (nil when none).
func hostActionIn(recs []LogRecord, requestUID, host string) *LogRecord {
	for i := range recs {
		r := recs[i]
		if r.Kind == LogRecordHostAction && r.HostAction != nil && r.HostAction.RequestUID == requestUID && r.HostID == host {
			return &r
		}
	}
	return nil
}

// HostActionRecords returns the host action records of request requestUID
// in providerUID's authority log (from the newest checkpoint on), by host:
// the first one of each host. It fails closed as RecoveryHistory does.
func (a *Authority) HostActionRecords(ctx context.Context, providerUID, requestUID string) (map[string]LogRecord, error) {
	mu := a.lockProvider(providerUID)
	defer mu.Unlock()
	v, err := a.readHistory(ctx, providerUID)
	if err != nil {
		return nil, err
	}
	out := map[string]LogRecord{}
	for _, r := range v.recs {
		if r.Kind != LogRecordHostAction || r.HostAction == nil || r.HostAction.RequestUID != requestUID {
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
// without a ceremony: the term forgets the epoch it holds for the Provider
// and evaluates it again, which reserves the next counter in the authority
// log, raises the floor record first and commits the counter on the Lease
// with a fresh holder (acquisition steps 4 to 8). Every host then has to
// activate the new epoch before it runs anything, so a grant at the old
// epoch is refused at every host that did. It returns the new epoch; a held
// Provider, or an evaluation that kept the old epoch, is an error.
func (a *Authority) ForceAcquire(ctx context.Context, providerUID string) (operation.Epoch, error) {
	old, _, had := a.TermEpoch(providerUID)
	if !mutationOff(guardForceAcquireForgets) {
		a.mu.Lock()
		delete(a.terms, providerUID)
		a.mu.Unlock()
	}
	st := a.Evaluate(ctx, providerUID)
	switch {
	case st.Held:
		return operation.Epoch{}, fmt.Errorf("the Provider is held (%s): %s", st.Reason, st.Message)
	case st.Epoch.Counter == 0, had && st.Epoch.Counter <= old.Counter:
		return operation.Epoch{}, errNoNewEpoch
	}
	return copyEpoch(st.Epoch), nil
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
