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

// The ceremony record a host is sent beside its attestation at a new
// generation: the exact stored object, so that the host verifies the
// authority's own signature over the bytes the log holds.

var _ CeremonyRecords = (*ObjectLog)(nil)

// errNoCeremonyRecord: the Provider's log holds no ceremony record at the
// generation.
var errNoCeremonyRecord = errors.New("no ceremony record at the generation")

// CeremonyRecord implements CeremonyRecords: the stored object at at (when
// not zero), or else the restore record at sequence 1 of incarnation g, or
// else the generation advance to g found in the records read from the newest
// checkpoint or, failing that, searched backwards from the head (at most
// maxScanForAdvance records). The object is verified as a record of this
// install and of providerUID, at its position, and must be a ceremony record
// at g.
func (l *ObjectLog) CeremonyRecord(ctx context.Context, providerUID string, g uint64, at LogPosition) ([]byte, error) {
	if !at.IsZero() {
		return l.ceremonyRecordAt(ctx, providerUID, g, at)
	}
	if blob, err := l.ceremonyRecordAt(ctx, providerUID, g, LogPosition{Incarnation: g, Seq: 1}); err == nil {
		return blob, nil
	} else if !errors.Is(err, errNoCeremonyRecord) && !errors.Is(err, ErrLogObjectAbsent) {
		return nil, err
	}
	recs, err := l.Records(ctx, providerUID)
	if err != nil {
		return nil, err
	}
	for i := len(recs) - 1; i >= 0; i-- {
		if isCeremonyAt(recs[i], g) {
			return l.ceremonyRecordAt(ctx, providerUID, g, recs[i].Position)
		}
	}
	if len(recs) == 0 {
		return nil, fmt.Errorf("Provider %s: %w %d", providerUID, errNoCeremonyRecord, g)
	}
	head := recs[len(recs)-1].Position
	for seq, n := head.Seq, 0; seq >= 1 && n < maxScanForAdvance; seq, n = seq-1, n+1 {
		blob, err := l.ceremonyRecordAt(ctx, providerUID, g, LogPosition{Incarnation: head.Incarnation, Seq: seq})
		switch {
		case err == nil:
			return blob, nil
		case errors.Is(err, errNoCeremonyRecord), errors.Is(err, ErrLogObjectAbsent):
		default:
			return nil, err
		}
	}
	return nil, fmt.Errorf("Provider %s: %w %d", providerUID, errNoCeremonyRecord, g)
}

// isCeremonyAt reports whether r is a ceremony record at generation g: the
// restore record opening incarnation g, or a generation advance to g.
func isCeremonyAt(r LogRecord, g uint64) bool {
	if mutationOff(guardCeremonyRecordAtGeneration) {
		return r.Kind == LogRecordCeremony || r.Kind == LogRecordGenerationAdvance
	}
	switch {
	case r.Kind == LogRecordCeremony && r.Restore != nil:
		return r.Position == LogPosition{Incarnation: g, Seq: 1}
	case r.Kind == LogRecordGenerationAdvance && r.Advance != nil:
		return r.Advance.Generation == g
	}
	return false
}

// ceremonyRecordAt reads the current object at pos of providerUID's log,
// verifies it (a record of this install and Provider at pos) and returns its
// exact bytes when it is a ceremony record at g (errNoCeremonyRecord
// otherwise).
func (l *ObjectLog) ceremonyRecordAt(ctx context.Context, providerUID string, g uint64, pos LogPosition) ([]byte, error) {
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
	if !isCeremonyAt(o.rec, g) {
		return nil, errNoCeremonyRecord
	}
	return blob, nil
}

// ResetRecords reads the exact stored reset records a RESET grant is minted
// from (ObjectLog.ResetRecord).
type ResetRecords interface {
	// ResetRecord returns the stored clock-floor reset record at pos of
	// providerUID's log, of the batch of generation g.
	ResetRecord(ctx context.Context, providerUID string, g uint64, pos LogPosition) ([]byte, error)
}

var _ ResetRecords = (*ObjectLog)(nil)

// errNoResetRecord: the record at the position is not a clock-floor reset
// record of the batch's generation.
var errNoResetRecord = errors.New("not a clock-floor reset record of the batch")

// ResetRecord implements ResetRecords: the current object at pos of
// providerUID's log, verified as a record of this install and of
// providerUID at pos (signature, chain, position), which must be a
// clock-floor reset record signed at generation g. A RESET grant is minted
// from these exact bytes only, so it is never issued for a reset that the
// log does not hold.
func (l *ObjectLog) ResetRecord(ctx context.Context, providerUID string, g uint64, pos LogPosition) ([]byte, error) {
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
	if (o.rec.Kind != LogRecordClockFloorReset || o.rec.Reset == nil || o.rec.Generation != g) && !mutationOff(guardResetRecordRead) {
		return nil, fmt.Errorf("the record at %d/%d of Provider %s: %w %d", pos.Incarnation, pos.Seq, providerUID, errNoResetRecord, g)
	}
	return blob, nil
}
