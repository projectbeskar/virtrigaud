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

// Keys sort by incarnation, so a record written into an older incarnation
// after a newer one opened (at (g_old, n+1) after the restore at (g, 1)
// chained to (g_old, n)) lands before the newer incarnation's records, and
// before its newest checkpoint, where an ordinary read does not look. Every
// read therefore checks the boundary of the newest incarnation (the old
// incarnation must hold nothing after the old head its restore record names),
// and every full listing checks every boundary it shows. Such a record is an
// incarnation anomaly: the log jams. A revocation found there is still
// effective: the jam carries its enrolment ids, which the authority treats as
// revoked.
//
// A later restore record may acknowledge such a range (and the objects a
// jammed log holds after its last valid record): it names the range, and the
// revocations found in it, as an acknowledged tail. A read then skips the
// keys of an acknowledged range instead of jamming on them; anything outside
// the range still jams, so a writer that keeps writing into the old
// incarnation after the ceremony is caught again.

// errOldIncarnationTail is the reason of a jam on a record after an old head.
const errOldIncarnationTail = "a record in an older incarnation after the head a newer incarnation chained to"

// tailAcks are acknowledged tails, from restore records or from a survey.
type tailAcks []AcknowledgedTail

// covers reports whether any of a covers pos.
func (a tailAcks) covers(pos LogPosition) bool {
	for _, t := range a {
		if t.Covers(pos) {
			return true
		}
	}
	return false
}

// acksOf is the acknowledged tails of r when it is a restore record.
func acksOf(r LogRecord) tailAcks {
	if r.Kind == LogRecordCeremony && r.Restore != nil {
		return r.Restore.AcknowledgedTails
	}
	return nil
}

// restoreBoundary is what a restore record at an incarnation's start names.
type restoreBoundary struct {
	// head is the old head it chained to (zero: the incarnation began
	// with a genesis, or its first record expired).
	head LogPosition
	// acks are the tails it acknowledges.
	acks tailAcks
}

// checkTails checks every incarnation boundary of a full listing: the
// record before each restore record (sequence 1 of a later incarnation)
// must be the old head it names, unless the keys between are acknowledged by
// a restore record in the listing or by extra. It returns every
// acknowledgement it found, with extra.
func (l *ObjectLog) checkTails(ctx context.Context, providerUID string, keys []keyVersions, extra tailAcks) (tailAcks, error) {
	acks := slices.Clone(extra)
	if mutationOff(guardLogOldIncarnationTail) {
		return acks, nil
	}
	type boundary struct {
		at  int
		old LogPosition
	}
	var bounds []boundary
	for i := 1; i < len(keys); i++ {
		kv := keys[i]
		if kv.pos.Seq != 1 || keys[i-1].pos.Incarnation >= kv.pos.Incarnation {
			continue
		}
		o, err := l.openVersion(ctx, providerUID, kv)
		if err != nil {
			return nil, err
		}
		if o.rec.Kind != LogRecordCeremony || o.rec.Restore == nil {
			continue // a genesis after older records is refused elsewhere
		}
		l.rememberRestore(providerUID, kv.pos.Incarnation, restoreBoundary{head: o.rec.Restore.OldHead,
			acks: cloneTails(o.rec.Restore.AcknowledgedTails)})
		acks = append(acks, o.rec.Restore.AcknowledgedTails...)
		bounds = append(bounds, boundary{at: i, old: o.rec.Restore.OldHead})
	}
	for _, b := range bounds {
		var tail []keyVersions
		for j := 0; j < b.at; j++ {
			if p := keys[j].pos; p.Incarnation == b.old.Incarnation && p.Seq > b.old.Seq && !acks.covers(p) {
				tail = append(tail, keys[j])
			}
		}
		if len(tail) > 0 {
			return nil, l.tailJam(ctx, providerUID, tail)
		}
	}
	return acks, nil
}

// checkNewestBoundary checks the boundary of the newest incarnation in out
// (a read from the newest checkpoint on) when its restore record is not in
// out: it reads the restore record (once per Provider and incarnation) and
// lists the old incarnation after the old head it names; any object there
// that neither the restore record nor extra acknowledges jams the log.
func (l *ObjectLog) checkNewestBoundary(ctx context.Context, providerUID, pp string, out []openedAt, extra tailAcks) error {
	if len(out) == 0 || mutationOff(guardLogOldIncarnationTail) {
		return nil
	}
	g := out[len(out)-1].rec.Position.Incarnation
	for _, o := range out {
		if o.rec.Position.Incarnation == g && o.rec.Position.Seq == 1 {
			// The restore (or genesis) is in the read: the listing ran
			// contiguously back across the boundary, and the chain check
			// (the record before a restore is its old head) covered it.
			return nil
		}
	}
	b, ok, err := l.restoreHead(ctx, providerUID, g)
	if err != nil || !ok {
		return err
	}
	old := b.head
	prefix := fmt.Sprintf("%s%s%0*d/", pp, recordIncPrefix, recordNumWidth, old.Incarnation)
	listing, err := l.cfg.Store.ListVersions(ctx, prefix, recordKey(l.cfg.Prefix, l.installHex, providerUID, old))
	if err != nil {
		return err
	}
	if len(listing) == 0 {
		return nil
	}
	keys, err := groupVersions(pp, listing)
	if err != nil {
		return err
	}
	acks := append(slices.Clone(extra), b.acks...)
	keys = slices.DeleteFunc(keys, func(kv keyVersions) bool { return acks.covers(kv.pos) })
	if len(keys) == 0 {
		return nil
	}
	return l.tailJam(ctx, providerUID, keys)
}

// restoreHead returns what the restore record of incarnation g names. ok is
// false when g begins with a genesis, and when its first record has expired
// (a record before the newest checkpoint may: the boundary is then checked
// only by full listings). The answer is kept.
func (l *ObjectLog) restoreHead(ctx context.Context, providerUID string, g uint64) (restoreBoundary, bool, error) {
	l.mu.Lock()
	b, ok := l.restoreHeads[providerUID][g]
	l.mu.Unlock()
	if ok {
		return b, !b.head.IsZero(), nil
	}
	pos := LogPosition{Incarnation: g, Seq: 1}
	blob, _, err := l.cfg.Store.Get(ctx, recordKey(l.cfg.Prefix, l.installHex, providerUID, pos), "")
	if errors.Is(err, ErrLogObjectAbsent) {
		l.rememberRestore(providerUID, g, restoreBoundary{})
		return restoreBoundary{}, false, nil
	}
	if err != nil {
		return restoreBoundary{}, false, err
	}
	o, err := openRecord(blob, l.cfg.Anchors, l.cfg.TrustDomain, l.cfg.InstallID)
	if err != nil || o.rec.Position != pos || o.rec.ProviderUID != providerUID {
		return restoreBoundary{}, false, &LogJamError{Position: pos, Reason: "the first record of the newest incarnation does not verify"}
	}
	if o.rec.Kind != LogRecordCeremony || o.rec.Restore == nil {
		l.rememberRestore(providerUID, g, restoreBoundary{})
		return restoreBoundary{}, false, nil
	}
	b = restoreBoundary{head: o.rec.Restore.OldHead, acks: cloneTails(o.rec.Restore.AcknowledgedTails)}
	l.rememberRestore(providerUID, g, b)
	return b, true, nil
}

// rememberRestore keeps what incarnation g's restore record names.
func (l *ObjectLog) rememberRestore(providerUID string, g uint64, b restoreBoundary) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.restoreHeads[providerUID] == nil {
		l.restoreHeads[providerUID] = map[uint64]restoreBoundary{}
	}
	l.restoreHeads[providerUID][g] = b
}

// tailJam is the jam on records found after an old head: it carries the
// enrolment ids of every valid revocation among them (still effective).
func (l *ObjectLog) tailJam(ctx context.Context, providerUID string, tail []keyVersions) error {
	j := &LogJamError{Position: tail[0].pos, Reason: errOldIncarnationTail}
	for _, kv := range tail {
		for _, v := range kv.versions {
			if v.DeleteMarker {
				continue
			}
			blob, _, err := l.cfg.Store.Get(ctx, kv.key, v.VersionID)
			if err != nil {
				continue
			}
			o, err := openRecord(blob, l.cfg.Anchors, l.cfg.TrustDomain, l.cfg.InstallID)
			if err == nil && o.rec.Kind == LogRecordRevokeHost && o.rec.ProviderUID == providerUID && o.rec.EnrolmentID != "" {
				j.RevokedEnrolments = append(j.RevokedEnrolments, o.rec.EnrolmentID)
			}
		}
	}
	return j
}

// jamRevocations returns the enrolment ids a jam reports as revoked.
func jamRevocations(err error) []string {
	var j *LogJamError
	if errors.As(err, &j) {
		return j.RevokedEnrolments
	}
	return nil
}
