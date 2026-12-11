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
	"sort"
)

// A restore ceremony reads every fencing Provider's log with a survey: every
// object version under the Provider's prefix, noncurrent versions included,
// is opened, so that the highest generation and counter any valid version
// names and every revocation any valid version records are known even when
// a delete marker hides a record. A log that a plain read jams is then
// split into a prefix that verifies (from the newest checkpoint up to the
// last valid record) and the tails after it, which a restore record can
// acknowledge: the keys after the last valid record, and records a deposed
// writer left in an older incarnation after the head a newer one chained
// to.

// maxSurveyBack bounds how many keys before the first unclean key a survey
// tries as the end of the verified prefix.
const maxSurveyBack = 64

// ErrLogNotSurveyable reports a log whose anomaly a survey cannot split off:
// no prefix from the newest checkpoint verifies.
var ErrLogNotSurveyable = errors.New("authority log cannot be surveyed")

// LogSurvey is a version-aware reading of one Provider's log.
type LogSurvey struct {
	// Records are the verified records from the newest checkpoint (or the
	// genesis) up to the last valid record, as Records returns them for a
	// log that reads.
	Records []LogRecord
	// Jam is the anomaly a plain read reports (nil: the log reads).
	Jam *LogJamError
	// Consistent reports, for a jammed log, that no key after the last
	// valid record holds a valid version, current or noncurrent: the log
	// is jammed but consistent.
	Consistent bool
	// Tails are the ranges a restore record must acknowledge to read past
	// the anomaly: the keys after the last valid record and the records
	// after an older incarnation's head. At most one per incarnation,
	// ascending.
	Tails []AcknowledgedTail
	// TailIncarnation is the highest incarnation a tail key lies in (0:
	// none).
	TailIncarnation uint64
	// MaxGeneration and MaxCounter are the highest authority generation
	// and epoch counter any valid version of any object of the log names
	// (noncurrent versions included).
	MaxGeneration, MaxCounter uint64
	// Revoked are the enrolment ids (hex) any valid version of any object
	// revokes, ascending.
	Revoked []string
	// Retired reports that a valid version retires the Provider.
	Retired bool
	// Consumed holds the uid of every request any valid version consumes
	// (a request_consumed record, a checkpoint's list, a restore record).
	Consumed map[string]bool
	// Certified maps every generation any valid version records an issuer
	// certification of to that certification; CertifiedConflict names the
	// generations two versions certify differently.
	Certified         map[uint64]IssuerCertification
	CertifiedConflict map[uint64]bool
	// Restored holds the uid of every request a restore record of any
	// valid version carries (a ceremony that opened an incarnation).
	Restored map[string]bool
}

// Head is the last record of s.Records (zero when there is none).
func (s LogSurvey) Head() LogRecord {
	if len(s.Records) == 0 {
		return LogRecord{}
	}
	return s.Records[len(s.Records)-1]
}

// LogSurveyor is an authority log that can be surveyed and can open a record
// supplied from outside it (ObjectLog).
type LogSurveyor interface {
	// Survey reads providerUID's log over every object version.
	Survey(ctx context.Context, providerUID string) (LogSurvey, error)
	// OpenSuppliedRecord verifies blob as a stored record of this install
	// (signed by a generation issuer under the anchors) and decodes it.
	OpenSuppliedRecord(blob []byte) (LogRecord, error)
}

var _ LogSurveyor = (*ObjectLog)(nil)

// OpenSuppliedRecord implements LogSurveyor.
func (l *ObjectLog) OpenSuppliedRecord(blob []byte) (LogRecord, error) {
	o, err := openRecord(blob, l.cfg.Anchors, l.cfg.TrustDomain, l.cfg.InstallID)
	if err != nil {
		return LogRecord{}, fmt.Errorf("supplied record: %w", err)
	}
	return o.rec, nil
}

// surveyTally accumulates what valid versions name.
type surveyTally struct {
	maxGen, maxCounter uint64
	revoked            map[string]bool
	retired            bool
	consumed           map[string]bool
	certified          map[uint64]IssuerCertification
	conflict           map[uint64]bool
	restored           map[string]bool
}

// newSurveyTally returns an empty tally.
func newSurveyTally() surveyTally {
	return surveyTally{revoked: map[string]bool{}, consumed: map[string]bool{}, certified: map[uint64]IssuerCertification{},
		conflict: map[uint64]bool{}, restored: map[string]bool{}}
}

// certify counts a certification of c.Generation.
func (t *surveyTally) certify(c IssuerCertification) {
	if cur, ok := t.certified[c.Generation]; ok && cur.CertificateDigest != c.CertificateDigest {
		t.conflict[c.Generation] = true
		return
	}
	if _, ok := t.certified[c.Generation]; !ok {
		t.certified[c.Generation] = c
	}
}

// note counts r.
func (t *surveyTally) note(r LogRecord) {
	t.maxGen = max(t.maxGen, r.Generation)
	switch r.Kind {
	case LogRecordRequestConsumed:
		if r.Consumed != nil {
			t.consumed[r.Consumed.RequestUID] = true
		}
	case LogRecordIssuerCertified:
		if r.Certified != nil {
			t.certify(*r.Certified)
		}
	case LogRecordReserve:
		t.maxCounter = max(t.maxCounter, r.Counter)
	case LogRecordRevokeHost:
		t.revoked[r.EnrolmentID] = true
	case LogRecordRetireProvider:
		t.retired = true
	case LogRecordGenerationAdvance:
		if r.Advance != nil {
			t.maxGen = max(t.maxGen, r.Advance.Generation)
		}
	case LogRecordClockFloorReset:
		if r.Reset != nil {
			t.consumed[r.Reset.Request.RequestUID] = true
		}
	case LogRecordCheckpoint:
		if c := r.Checkpoint; c != nil {
			t.maxGen = max(t.maxGen, c.HighestGeneration)
			t.maxCounter = max(t.maxCounter, c.HighestCounter)
			t.retired = t.retired || c.ProviderRetired
			for _, id := range c.RevokedEnrolments {
				t.revoked[id] = true
			}
			for _, u := range c.ConsumedRequests {
				t.consumed[u] = true
			}
			for _, ic := range c.CertifiedIssuers {
				t.certify(ic)
			}
		}
	case LogRecordCeremony:
		if rs := r.Restore; rs != nil {
			t.maxCounter = max(t.maxCounter, rs.CounterFloor)
			t.consumed[rs.Request.RequestUID] = true
			t.restored[rs.Request.RequestUID] = true
			t.certify(IssuerCertification{Generation: r.Position.Incarnation, CertificateDigest: rs.IssuerCertDigest,
				CauseRequestUID: rs.Request.RequestUID, CauseSpecDigest: rs.Request.SpecDigest})
			for _, tl := range rs.AcknowledgedTails {
				for _, id := range tl.RevokedEnrolments {
					t.revoked[id] = true
				}
			}
		}
	}
}

// Survey implements LogSurveyor. It qualifies the store first (unless the log
// is read-only), keeps nothing it learns about checkpoints, and fails with
// ErrLogNotSurveyable when no prefix verifies.
func (l *ObjectLog) Survey(ctx context.Context, providerUID string) (LogSurvey, error) {
	if !l.cfg.ReadOnly {
		if err := l.ready(ctx); err != nil {
			return LogSurvey{}, err
		}
	}
	pp := providerLogPrefix(l.cfg.Prefix, l.installHex, providerUID)
	listing, err := l.cfg.Store.ListVersions(ctx, pp, "")
	if err != nil {
		return LogSurvey{}, err
	}
	keys, err := groupVersions(pp, listing)
	if err != nil {
		return LogSurvey{}, fmt.Errorf("%w: %w", ErrLogNotSurveyable, err)
	}
	tally := newSurveyTally()
	valid := map[string]bool{} // a key with any valid version
	clean := map[string]bool{} // a key with exactly one version, valid
	byKey := map[string]tailInfo{}
	for _, kv := range keys {
		n := 0
		var info tailInfo
		for _, v := range kv.versions {
			if v.DeleteMarker {
				continue
			}
			blob, _, err := l.cfg.Store.Get(ctx, kv.key, v.VersionID)
			if errors.Is(err, ErrLogObjectAbsent) {
				continue
			}
			if err != nil {
				return LogSurvey{}, err
			}
			o, err := openRecord(blob, l.cfg.Anchors, l.cfg.TrustDomain, l.cfg.InstallID)
			if err != nil || o.rec.Position != kv.pos || o.rec.ProviderUID != providerUID {
				continue
			}
			n++
			if v.IsLatest || !mutationOff(guardSurveyNoncurrentMax) {
				tally.note(o.rec)
			}
			if o.rec.Kind == LogRecordRevokeHost {
				info.revoked = append(info.revoked, o.rec.EnrolmentID)
			}
			info.maxGen = max(info.maxGen, o.rec.Generation)
		}
		valid[kv.key] = n > 0
		clean[kv.key] = n == 1 && len(kv.versions) == 1
		byKey[kv.key] = info
	}
	s := LogSurvey{MaxGeneration: tally.maxGen, MaxCounter: tally.maxCounter, Retired: tally.retired, Consumed: tally.consumed,
		Certified: tally.certified, CertifiedConflict: tally.conflict, Restored: tally.restored}
	for id := range tally.revoked {
		s.Revoked = append(s.Revoked, id)
	}
	slices.Sort(s.Revoked)

	opened, err := l.readKeys(ctx, providerUID, pp, keys, true, readOpts{all: keys, survey: true})
	if err == nil {
		s.Records = openedRecords(opened)
		return s, nil
	}
	var jam *LogJamError
	if !errors.As(err, &jam) {
		return LogSurvey{}, err
	}
	s.Jam = jam
	old, rest, err := l.oldIncarnationTails(ctx, providerUID, keys, byKey)
	if err != nil {
		return LogSurvey{}, err
	}
	prefix, suffix, err := l.surveyPrefix(ctx, providerUID, pp, keys, rest, old, clean)
	if err != nil {
		return LogSurvey{}, err
	}
	s.Records = prefix
	s.Consistent = !slices.ContainsFunc(suffix, func(kv keyVersions) bool { return valid[kv.key] }) || mutationOff(guardSurveyMaskedUnverified)
	s.Tails = mergeTails(old, suffixTails(s.Head(), suffix, byKey))
	for _, kv := range append(suffix, tailKeys(keys, old)...) {
		s.TailIncarnation = max(s.TailIncarnation, kv.pos.Incarnation)
	}
	return s, nil
}

// tailInfo is what a survey found in one key's valid versions.
type tailInfo struct {
	revoked []string
	// maxGen is the highest authority generation of its valid versions.
	maxGen uint64
}

// openedRecords returns the records of opened.
func openedRecords(opened []openedAt) []LogRecord {
	out := make([]LogRecord, 0, len(opened))
	for _, o := range opened {
		out = append(out, o.rec)
	}
	return out
}

// oldIncarnationTails finds, at every incarnation boundary of keys whose
// restore record opens, the keys of the older incarnation after the old head
// it names, and returns them as tails with the keys that are not in one.
func (l *ObjectLog) oldIncarnationTails(ctx context.Context, providerUID string, keys []keyVersions,
	byKey map[string]tailInfo) ([]AcknowledgedTail, []keyVersions, error) {
	var tails []AcknowledgedTail
	for i := 1; i < len(keys); i++ {
		kv := keys[i]
		if kv.pos.Seq != 1 || keys[i-1].pos.Incarnation >= kv.pos.Incarnation || len(kv.versions) != 1 {
			continue
		}
		o, err := l.openVersion(ctx, providerUID, kv)
		if err != nil {
			continue // an unclean restore key is part of the suffix
		}
		if o.rec.Kind != LogRecordCeremony || o.rec.Restore == nil {
			continue
		}
		head := o.rec.Restore.OldHead
		t := AcknowledgedTail{Incarnation: head.Incarnation, AfterSeq: head.Seq, AfterGeneration: o.rec.Restore.OldHeadGeneration}
		for _, k := range keys[:i] {
			if k.pos.Incarnation == head.Incarnation && k.pos.Seq > head.Seq {
				t.LastSeq = max(t.LastSeq, k.pos.Seq)
				t.Seqs = append(t.Seqs, k.pos.Seq)
				t.RevokedEnrolments = append(t.RevokedEnrolments, byKey[k.key].revoked...)
				t.MaxGeneration = max(t.MaxGeneration, byKey[k.key].maxGen)
			}
		}
		if t.LastSeq > 0 {
			tails = append(tails, t)
		}
	}
	tails = mergeTails(tails, nil)
	rest := slices.DeleteFunc(slices.Clone(keys), func(kv keyVersions) bool { return tailAcks(tails).covers(kv.pos) })
	return tails, rest, nil
}

// tailKeys returns the keys tails cover.
func tailKeys(keys []keyVersions, tails []AcknowledgedTail) []keyVersions {
	var out []keyVersions
	for _, kv := range keys {
		if tailAcks(tails).covers(kv.pos) {
			out = append(out, kv)
		}
	}
	return out
}

// surveyPrefix finds the longest prefix of rest (keys with the old
// incarnations' tails taken out) that verifies, trying ends from the first
// unclean key back by at most maxSurveyBack keys; it returns the verified
// records and the keys after them.
func (l *ObjectLog) surveyPrefix(ctx context.Context, providerUID, pp string, keys, rest []keyVersions, old []AcknowledgedTail,
	clean map[string]bool) ([]LogRecord, []keyVersions, error) {
	hi := len(rest)
	for i, kv := range rest {
		if !clean[kv.key] {
			hi = i
			break
		}
	}
	for t := hi; t > 0 && t >= hi-maxSurveyBack; t-- {
		if !clean[rest[t-1].key] {
			continue
		}
		suffix := rest[t:]
		all := slices.DeleteFunc(slices.Clone(keys), func(kv keyVersions) bool {
			return slices.ContainsFunc(suffix, func(s keyVersions) bool { return s.key == kv.key })
		})
		opened, err := l.readKeys(ctx, providerUID, pp, rest[:t], true, readOpts{acks: old, all: all, survey: true})
		if err == nil && len(opened) > 0 && opened[len(opened)-1].rec.Position == rest[t-1].pos {
			return openedRecords(opened), suffix, nil
		}
		var jam *LogJamError
		if err != nil && !errors.As(err, &jam) && !errors.Is(err, errCheckpointNotListed) {
			return nil, nil, err
		}
	}
	return nil, nil, fmt.Errorf("%w: no prefix of Provider %s's log from its newest checkpoint verifies", ErrLogNotSurveyable,
		providerUID)
}

// suffixTails groups the keys after head (the last valid record) into one
// range per incarnation, with the revocations their valid versions record.
// A range in head's incarnation follows head; a range in a newer
// incarnation follows no record the survey read, so it follows sequence 0
// (the whole incarnation): a host position before its first key names a
// record nobody found and must not be covered by the range.
func suffixTails(headRec LogRecord, suffix []keyVersions, byKey map[string]tailInfo) []AcknowledgedTail {
	head := headRec.Position
	var out []AcknowledgedTail
	for _, kv := range suffix {
		n := len(out)
		if n == 0 || out[n-1].Incarnation != kv.pos.Incarnation {
			after, afterGen := uint64(0), uint64(0)
			if mutationOff(guardSuffixTailAfterZero) {
				after = kv.pos.Seq - 1
			}
			if kv.pos.Incarnation == head.Incarnation {
				after, afterGen = head.Seq, headRec.Generation
			}
			out = append(out, AcknowledgedTail{Incarnation: kv.pos.Incarnation, AfterSeq: after, AfterGeneration: afterGen})
			n++
		}
		out[n-1].MaxGeneration = max(out[n-1].MaxGeneration, byKey[kv.key].maxGen)
		out[n-1].LastSeq = max(out[n-1].LastSeq, kv.pos.Seq)
		out[n-1].Seqs = append(out[n-1].Seqs, kv.pos.Seq)
		out[n-1].RevokedEnrolments = append(out[n-1].RevokedEnrolments, byKey[kv.key].revoked...)
	}
	return out
}

// mergeTails merges a and b into one range per incarnation (the union of
// the ranges and of their revocations), ascending, each range's revocations
// distinct and in order.
func mergeTails(a, b []AcknowledgedTail) []AcknowledgedTail {
	by := map[uint64]*AcknowledgedTail{}
	for _, t := range append(slices.Clone(a), b...) {
		cur, ok := by[t.Incarnation]
		if !ok {
			c := t
			c.RevokedEnrolments = slices.Clone(t.RevokedEnrolments)
			c.Seqs = slices.Clone(t.Seqs)
			by[t.Incarnation] = &c
			continue
		}
		if t.AfterSeq < cur.AfterSeq {
			cur.AfterGeneration = t.AfterGeneration
		}
		cur.AfterSeq = min(cur.AfterSeq, t.AfterSeq)
		cur.LastSeq = max(cur.LastSeq, t.LastSeq)
		cur.MaxGeneration = max(cur.MaxGeneration, t.MaxGeneration)
		cur.RevokedEnrolments = append(cur.RevokedEnrolments, t.RevokedEnrolments...)
		cur.Seqs = append(cur.Seqs, t.Seqs...)
	}
	out := make([]AcknowledgedTail, 0, len(by))
	for _, t := range by {
		slices.Sort(t.RevokedEnrolments)
		t.RevokedEnrolments = slices.Compact(t.RevokedEnrolments)
		slices.Sort(t.Seqs)
		t.Seqs = slices.Compact(t.Seqs)
		if len(t.RevokedEnrolments) == 0 {
			t.RevokedEnrolments = nil
		}
		out = append(out, *t)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Incarnation < out[j].Incarnation })
	return out
}
