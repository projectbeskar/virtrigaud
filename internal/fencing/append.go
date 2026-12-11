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
	"fmt"
	"slices"
)

// errLogGenerationMoved reports an append whose generation is not the log's
// current one. It wraps ErrLogUnavailable: a writer treats it as a log that
// cannot take the record now (a revocation is queued, an evaluation holds),
// and the record lands once the authority runs at the log's generation.
var errLogGenerationMoved = fmt.Errorf("%w: the authority log is at another generation than the record", ErrLogUnavailable)

// logAppend is the one place the authority appends to its log. recs are the
// log's records as the writer read them (from the newest checkpoint on). A
// record must carry the generation of the log's last record: only a
// generation advance or a restore record (which opens a new incarnation)
// raises it. So no record of an older generation is ever appended to a log
// that a restore ceremony already moved to a newer one (which would jam it),
// whatever the writer.
//
// An open generation batch (logrecord_batch.go) is enforced here too: while
// one is open nothing but the batch's own records is appended at or above
// its generation, and no second batch is opened.
func (a *Authority) logAppend(ctx context.Context, recs []LogRecord, rec LogRecord) (LogRecord, error) {
	if err := checkAppendGeneration(recs, rec); err != nil && !mutationOff(guardAppendAtLogGeneration) {
		return LogRecord{}, err
	}
	if err := checkAppendBatch(recs, rec); err != nil {
		return LogRecord{}, err
	}
	out, err := a.cfg.Log.Append(ctx, rec)
	if err == nil {
		a.noteBatch(rec.ProviderUID, append(slices.Clip(recs), out))
	}
	return out, err
}

// checkAppendGeneration refuses rec unless its generation is that of the
// last of recs (or recs are empty), or it is a generation advance or a
// restore record above it.
func checkAppendGeneration(recs []LogRecord, rec LogRecord) error {
	if len(recs) == 0 {
		return nil
	}
	cur := recs[len(recs)-1].Generation
	switch {
	case rec.Generation == cur:
		return nil
	case rec.Generation > cur && (rec.Kind == LogRecordGenerationAdvance || rec.Kind == LogRecordCeremony):
		return nil
	}
	return fmt.Errorf("%w: a %s record at generation %d, the log is at %d", errLogGenerationMoved, rec.Kind, rec.Generation, cur)
}
