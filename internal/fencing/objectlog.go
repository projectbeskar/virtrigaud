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
	"bytes"
	"context"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/projectbeskar/virtrigaud/internal/operation"
)

// Retention of the external authority log.
const (
	// MinLogRetention is the shortest retention a record may be written
	// with (at least the longest enrolment lifetime plus a year).
	MinLogRetention = 366 * 24 * time.Hour
	// DefaultLogRetention is the retention records are written with by
	// default.
	DefaultLogRetention = 2 * 366 * 24 * time.Hour
	// logRetentionSkewMargin is added to a write's retention so that a
	// store clock somewhat ahead of the manager's still reads the record
	// as written with at least the configured retention.
	logRetentionSkewMargin = 24 * time.Hour
	// logConfigRecheck is how often the store's configuration (object
	// lock, versioning, lifecycle) is read again.
	logConfigRecheck = 10 * time.Minute
	// logRequalifyAfter is how long a failed qualification is kept before
	// the next call tries again; it doubles with every failure, up to
	// logRequalifyMax (each attempt writes a locked probe object).
	logRequalifyAfter = time.Minute
	// logRequalifyMax bounds the back-off between qualifications.
	logRequalifyMax = time.Hour
)

// ObjectLogConfig configures an ObjectLog.
type ObjectLogConfig struct {
	// Store is the qualified object store.
	Store LogStore
	// Prefix is the key prefix of the install's logs (no trailing slash).
	Prefix string
	// InstallID is the install's 16-byte id.
	InstallID []byte
	// TrustDomain is the trust domain of the install's authority: a
	// record's signer must name it.
	TrustDomain string
	// Signer signs records with the generation issuer's record role.
	Signer operation.AuthorityRecordSigner
	// Anchors are the authority anchors a record's issuer must be signed
	// by.
	Anchors []*x509.Certificate
	// Retention is the retention records are written with and must have
	// been written with (default DefaultLogRetention, at least
	// MinLogRetention).
	Retention time.Duration
	// Now is the manager's clock (nil: time.Now).
	Now func() time.Time
	// StaticCredentials reports that the store is reached with static
	// credentials (development builds only), shown in Provider status.
	StaticCredentials bool
	// ReadOnly builds a log that only reads (ReadRecords): no signer is
	// needed, and Append, Records and Qualify refuse.
	ReadOnly bool
}

// providerCache is what the last read of one Provider's log verified.
type providerCache struct {
	// startAfter is the listing start that reaches the newest checkpoint.
	startAfter string
	// recs are the verified records from the newest checkpoint on, with
	// their digests.
	recs []openedRecord
}

// ObjectLog is the external authority log on an object store with object
// lock (development builds only). Each Provider's log is a hash chain of
// signed records, one object per record, written by conditional create with
// COMPLIANCE retention. Every read lists every object version from the
// newest checkpoint on and verifies every record; anything a legitimate
// writer never leaves (a delete marker, a second version of a key, a gap, a
// record written with too short a retention, a bad signature or chain) is
// ErrLogJammed. Nothing is served before the store qualifies
// (QualifyLogStore), and the store's configuration is read again every ten
// minutes.
type ObjectLog struct {
	cfg        ObjectLogConfig
	installHex string
	now        func() time.Time

	mu          sync.Mutex
	qualified   bool
	qualifyErr  error
	qualifiedAt time.Time
	lastAttempt time.Time
	configAt    time.Time
	mode        string
	cache       map[string]*providerCache
	// checkedCheckpoints are, by digest (hex), the checkpoints whose
	// content was checked: true when verified against the records before
	// them, false when those records had expired.
	checkedCheckpoints map[string]bool
	// restoreHeads are, by Provider uid and incarnation, the old heads the
	// restore records that opened incarnations chained to, and the tails
	// they acknowledge.
	restoreHeads map[string]map[uint64]restoreBoundary
	// requalify is the current back-off after a failed qualification.
	requalify time.Duration
}

var _ AuthorityLog = (*ObjectLog)(nil)

// NewObjectLog returns an ObjectLog for cfg. It does not touch the store;
// Qualify (or the first call) does.
func NewObjectLog(cfg ObjectLogConfig) (*ObjectLog, error) {
	switch {
	case cfg.Store == nil:
		return nil, errors.New("authority log: no store")
	case cfg.Signer == nil && !cfg.ReadOnly:
		return nil, errors.New("authority log: no record signer")
	case len(cfg.InstallID) != recordIDLen:
		return nil, fmt.Errorf("authority log: the install id is %d bytes, not %d", len(cfg.InstallID), recordIDLen)
	case cfg.Signer != nil && !bytes.Equal(cfg.Signer.InstallID(), cfg.InstallID):
		return nil, errors.New("authority log: the record signer names another install")
	case len(cfg.Anchors) == 0:
		return nil, errors.New("authority log: no authority anchor")
	case cfg.TrustDomain == "":
		return nil, errors.New("authority log: no trust domain")
	case cfg.Prefix == "" || strings.HasSuffix(cfg.Prefix, "/") || strings.HasPrefix(cfg.Prefix, "/"):
		return nil, errors.New("authority log: the key prefix must be non-empty, without a leading or trailing slash")
	}
	if cfg.Retention == 0 {
		cfg.Retention = DefaultLogRetention
	}
	if cfg.Retention < MinLogRetention {
		return nil, fmt.Errorf("authority log: retention %s is below the minimum %s", cfg.Retention, MinLogRetention)
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	return &ObjectLog{cfg: cfg, installHex: hex.EncodeToString(cfg.InstallID), now: now, cache: map[string]*providerCache{},
		checkedCheckpoints: map[string]bool{}, restoreHeads: map[string]map[uint64]restoreBoundary{}}, nil
}

// probePrefix is where qualification probes are written.
func (l *ObjectLog) probePrefix() string {
	return l.cfg.Prefix + "/" + l.installHex + "/" + qualifyProbeDir
}

// errLogReadOnly refuses a write or a qualification on a read-only log.
var errLogReadOnly = errors.New("authority log: read only")

// Qualify runs the qualification (QualifyLogStore) and remembers its
// outcome: until it passes, every read and append fails with its error.
func (l *ObjectLog) Qualify(ctx context.Context) (LogQualification, error) {
	if l.cfg.ReadOnly {
		return LogQualification{}, errLogReadOnly
	}
	q, err := QualifyLogStore(ctx, l.cfg.Store, l.cfg.Prefix, l.probePrefix(), l.now())
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	l.lastAttempt = now
	if err != nil {
		l.qualified, l.qualifyErr, l.mode = false, err, ""
		l.requalify = min(max(2*l.requalify, logRequalifyAfter), logRequalifyMax)
		return q, err
	}
	l.qualified, l.qualifyErr, l.qualifiedAt, l.configAt, l.mode = true, nil, now, now, q.ObjectLockMode
	l.requalify = 0
	return q, nil
}

// StaticCredentials reports that the store is reached with static
// credentials.
func (l *ObjectLog) StaticCredentials() bool { return l.cfg.StaticCredentials }

// ObjectLockMode is the retention mode the store applied at the last
// passing qualification ("" while the store has not qualified).
func (l *ObjectLog) ObjectLockMode() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.qualified {
		return ""
	}
	return l.mode
}

// ready returns nil once the store qualified and its configuration was
// read again within logConfigRecheck; it qualifies again (at most every
// logRequalifyAfter) while it has not.
func (l *ObjectLog) ready(ctx context.Context) error {
	l.mu.Lock()
	qualified, err, last, configAt, wait := l.qualified, l.qualifyErr, l.lastAttempt, l.configAt, l.requalify
	l.mu.Unlock()
	now := l.now()
	if mutationOff(guardQualifyBackoff) {
		wait = logRequalifyAfter
	}
	if !qualified && !mutationOff(guardLogQualifiedOnly) {
		if err != nil && now.Sub(last) < max(wait, logRequalifyAfter) {
			return err
		}
		if _, err := l.Qualify(ctx); err != nil {
			return err
		}
		return nil
	}
	if now.Sub(configAt) < logConfigRecheck || mutationOff(guardLogConfigRecheck) {
		return nil
	}
	if err := CheckLogStoreConfig(ctx, l.cfg.Store, l.cfg.Prefix); err != nil {
		if errors.Is(err, ErrLogUnconfigured) {
			l.mu.Lock()
			l.qualified, l.qualifyErr, l.lastAttempt, l.mode = false, err, now, ""
			l.mu.Unlock()
		}
		return err
	}
	l.mu.Lock()
	l.configAt = now
	l.mu.Unlock()
	return nil
}

// LogJamError says why a log is jammed. It wraps ErrLogJammed.
type LogJamError struct {
	// Position is where the anomaly is.
	Position LogPosition
	// Reason describes it (no store location).
	Reason string
	// MaskedValidRecord reports that a valid record version exists at or
	// after the anomaly but is not the current version of its key (for
	// example a delete marker placed over it): the jam is then not
	// "jammed but consistent", and a recovery must treat the log as
	// possibly restored.
	MaskedValidRecord bool
	// RevokedEnrolments are the enrolment ids of valid revocations found
	// where the anomaly is (for example after an old incarnation's head):
	// they are effective although the log is jammed.
	RevokedEnrolments []string
}

// Error implements error.
func (e *LogJamError) Error() string {
	s := fmt.Sprintf("authority log jammed at %d/%d: %s", e.Position.Incarnation, e.Position.Seq, e.Reason)
	if e.MaskedValidRecord {
		s += " (a valid record version is masked: not a consistent jam)"
	}
	return s
}

// Unwrap returns ErrLogJammed.
func (e *LogJamError) Unwrap() error { return ErrLogJammed }

// keyVersions are the listed versions of one record key, newest first.
type keyVersions struct {
	key      string
	pos      LogPosition
	versions []LogObject
}

// groupVersions groups a listing under providerPrefix by key, in key order.
// Any key that is not a record key is a jam.
func groupVersions(providerPrefix string, listing []LogObject) ([]keyVersions, error) {
	var out []keyVersions
	for _, o := range listing {
		pos, ok := parseRecordKey(providerPrefix, o.Key)
		if !ok {
			return nil, &LogJamError{Reason: "an object that is not a record lies in the Provider's log"}
		}
		if n := len(out); n > 0 && out[n-1].key == o.Key {
			out[n-1].versions = append(out[n-1].versions, o)
			continue
		}
		out = append(out, keyVersions{key: o.Key, pos: pos, versions: []LogObject{o}})
	}
	return out, nil
}

// ReadRecords reads and verifies providerUID's log from its newest
// checkpoint on, exactly as Records does (every version listed, every
// record verified to the anchors, chain, gaps, incarnations and
// retention at write checked), but without qualifying the store, extending
// retention or keeping anything: a reader for someone who may not write
// (the ceremony principal's tool). The newest checkpoint is returned with
// Unverified set when the records before it expired.
func (l *ObjectLog) ReadRecords(ctx context.Context, providerUID string) ([]LogRecord, error) {
	pp := providerLogPrefix(l.cfg.Prefix, l.installHex, providerUID)
	opened, err := l.readFrom(ctx, providerUID, pp, "")
	if err != nil {
		return nil, err
	}
	out := make([]LogRecord, 0, len(opened))
	for _, o := range opened {
		out = append(out, o.rec)
	}
	return out, nil
}

// Records implements AuthorityLog.
func (l *ObjectLog) Records(ctx context.Context, providerUID string) ([]LogRecord, error) {
	if l.cfg.ReadOnly {
		return nil, errLogReadOnly
	}
	if err := l.ready(ctx); err != nil {
		return nil, err
	}
	opened, cache, err := l.read(ctx, providerUID)
	if err != nil {
		return nil, err
	}
	if err := l.extendRetention(ctx, providerUID, opened); err != nil {
		return nil, err
	}
	l.mu.Lock()
	l.cache[providerUID] = cache
	l.mu.Unlock()
	out := make([]LogRecord, 0, len(opened))
	for _, o := range opened {
		out = append(out, o.rec)
	}
	return out, nil
}

// openedAt is a verified record and the store's metadata of its version.
type openedAt struct {
	openedRecord
	obj LogObject
}

// read lists and verifies providerUID's log from its newest checkpoint on.
func (l *ObjectLog) read(ctx context.Context, providerUID string) ([]openedAt, *providerCache, error) {
	pp := providerLogPrefix(l.cfg.Prefix, l.installHex, providerUID)
	l.mu.Lock()
	startAfter := ""
	if c := l.cache[providerUID]; c != nil {
		startAfter = c.startAfter
	}
	l.mu.Unlock()
	opened, err := l.readFrom(ctx, providerUID, pp, startAfter)
	if errors.Is(err, errCheckpointNotListed) && startAfter != "" {
		// The listing from the remembered checkpoint did not reach it:
		// read everything once (a jam if the checkpoint is gone).
		opened, err = l.readFrom(ctx, providerUID, pp, "")
	}
	if err != nil {
		return nil, nil, err
	}
	cache := &providerCache{}
	recs := make([]openedRecord, 0, len(opened))
	for _, o := range opened {
		recs = append(recs, o.openedRecord)
	}
	cache.recs = recs
	if len(opened) > 0 {
		first := opened[0].rec.Position
		if first.Seq > 1 {
			cache.startAfter = recordKey(l.cfg.Prefix, l.installHex, providerUID, LogPosition{Incarnation: first.Incarnation, Seq: first.Seq - 1})
		}
	}
	return opened, cache, nil
}

// errCheckpointNotListed: a listing that started after a remembered
// checkpoint did not begin with a checkpoint or genesis.
var errCheckpointNotListed = errors.New("the listing does not reach a checkpoint")

// readFrom lists from startAfter and verifies backwards from the newest key
// to the newest checkpoint (or the genesis).
func (l *ObjectLog) readFrom(ctx context.Context, providerUID, pp, startAfter string) ([]openedAt, error) {
	listing, err := l.cfg.Store.ListVersions(ctx, pp, startAfter)
	if err != nil {
		return nil, err
	}
	keys, err := groupVersions(pp, listing)
	if err != nil {
		return nil, err
	}
	return l.readKeys(ctx, providerUID, pp, keys, startAfter == "", readOpts{})
}

// readOpts are a survey's provisional choices for readKeys; the zero value
// is an ordinary read.
type readOpts struct {
	// acks are tails acknowledged provisionally.
	acks tailAcks
	// all is the full listing a checkpoint is verified against (nil: list
	// again).
	all []keyVersions
	// survey keeps nothing learnt (no checkpoint verdict is remembered).
	survey bool
}

// readKeys verifies keys (a listing from the start of the log when full)
// backwards from the newest key to the newest checkpoint (or the genesis),
// skipping keys an acknowledged tail covers.
func (l *ObjectLog) readKeys(ctx context.Context, providerUID, pp string, keys []keyVersions, full bool, ro readOpts) ([]openedAt, error) {
	if len(keys) == 0 {
		if !full {
			return nil, errCheckpointNotListed
		}
		return nil, nil
	}
	acks := ro.acks
	if full {
		var err error
		if acks, err = l.checkTails(ctx, providerUID, keys, ro.acks); err != nil {
			return nil, err
		}
	}
	var back []openedAt
	start := -1
	for i := len(keys) - 1; i >= 0; i-- {
		kv := keys[i]
		if acks.covers(kv.pos) {
			continue
		}
		if err := l.checkVersions(ctx, kv, keys[i:]); err != nil {
			return nil, err
		}
		o, err := l.openVersion(ctx, providerUID, kv)
		if err != nil {
			return nil, err
		}
		back = append(back, o)
		acks = append(acks, acksOf(o.rec)...)
		if o.rec.Kind == LogRecordCheckpoint || o.rec.Kind == LogRecordGenesis {
			start = i
			break
		}
	}
	if start < 0 {
		if !full {
			return nil, errCheckpointNotListed
		}
		return nil, &LogJamError{Position: keys[0].pos, Reason: "the log's oldest record is neither a genesis nor a checkpoint"}
	}
	if start > 0 && back[len(back)-1].rec.Kind == LogRecordGenesis && !mutationOff(guardLogGenesisFirst) {
		// A genesis starts a log: a genesis listed after other records
		// (a second log begun over the first, in a later incarnation) is
		// an incarnation anomaly, never a fresh start.
		return nil, &LogJamError{Position: back[len(back)-1].rec.Position, Reason: "a genesis after older records"}
	}
	out := make([]openedAt, 0, len(back))
	for i := len(back) - 1; i >= 0; i-- {
		out = append(out, back[i])
	}
	if err := checkChain(out); err != nil {
		return nil, err
	}
	ro.acks = acks
	verified, err := l.checkCheckpoint(ctx, providerUID, pp, out[0], ro)
	if err != nil {
		return nil, err
	}
	out[0].rec.Unverified = out[0].rec.Kind == LogRecordCheckpoint && !verified
	if err := l.checkNewestBoundary(ctx, providerUID, pp, out, ro.acks); err != nil {
		return nil, err
	}
	return out, nil
}

// checkCheckpoint verifies the content of cp, the newest checkpoint, against
// the records before it: the segment from the checkpoint (or genesis) before
// it up to the record before cp must summarise to cp's highest counter,
// highest generation, revoked enrolments and retirement (checkpointOf), and
// chain. A record in that segment with a delete marker or a second version
// is a jam too. When the segment is no longer complete (its oldest records
// expired), the content cannot be verified: verified is false, and the
// authority trusts the checkpoint only as one it already applied. The
// outcome is remembered by the checkpoint's digest (not for a survey, whose
// acknowledgements are provisional). Keys an acknowledged tail covers are
// skipped.
func (l *ObjectLog) checkCheckpoint(ctx context.Context, providerUID, pp string, cp openedAt, ro readOpts) (bool, error) {
	if cp.rec.Kind != LogRecordCheckpoint || cp.rec.Checkpoint == nil || mutationOff(guardLogCheckpointContent) {
		return true, nil
	}
	if !ro.survey {
		l.mu.Lock()
		verdict, done := l.checkedCheckpoints[cp.rec.Digest]
		l.mu.Unlock()
		if done {
			return verdict, nil
		}
	}
	keys := ro.all
	if keys == nil {
		listing, err := l.cfg.Store.ListVersions(ctx, pp, "")
		if err != nil {
			return false, err
		}
		if keys, err = groupVersions(pp, listing); err != nil {
			return false, err
		}
	}
	acks, err := l.checkTails(ctx, providerUID, keys, ro.acks)
	if err != nil {
		return false, err
	}
	idx := -1
	for i, kv := range keys {
		if kv.pos == cp.rec.Position {
			idx = i
		}
	}
	var back []openedAt
	complete := false
	want := cp.rec.Position
	for i := idx - 1; i >= 0; i-- {
		kv := keys[i]
		if acks.covers(kv.pos) {
			continue
		}
		// The record before want is the one at the previous sequence
		// number, or, for the first record of an incarnation, the newest
		// record of an older incarnation (the chain check below proves it
		// is the one want names). The segment of a new incarnation's
		// checkpoint thus runs back to the previous incarnation's newest
		// checkpoint.
		crossing := want.Seq == 1 && kv.pos.Incarnation < want.Incarnation
		if kv.pos.Next() != want && !crossing {
			break // an expired record: the segment is incomplete
		}
		if err := l.checkVersions(ctx, kv, keys[i:]); err != nil {
			return false, err
		}
		o, err := l.openVersion(ctx, providerUID, kv)
		if err != nil {
			return false, err
		}
		back = append(back, o)
		want = kv.pos
		if o.rec.Kind == LogRecordCheckpoint || o.rec.Kind == LogRecordGenesis {
			complete = true
			break
		}
	}
	if complete {
		seg := make([]openedAt, 0, len(back)+1)
		recs := make([]LogRecord, 0, len(back))
		for i := len(back) - 1; i >= 0; i-- {
			seg = append(seg, back[i])
			recs = append(recs, back[i].rec)
		}
		if err := checkChain(append(seg, cp)); err != nil {
			return false, err
		}
		if !sameSummary(checkpointOf(recs), *cp.rec.Checkpoint) {
			return false, &LogJamError{Position: cp.rec.Position, Reason: "a checkpoint that does not summarise the records before it"}
		}
	}
	if !ro.survey {
		l.mu.Lock()
		l.checkedCheckpoints[cp.rec.Digest] = complete
		l.mu.Unlock()
	}
	return complete, nil
}

// sameSummary reports whether checkpoint b carries summary a: the highest
// counter and generation, the retirement, the revoked enrolments, the
// consumed recovery requests and the newest recovery policy.
func sameSummary(a, b LogCheckpoint) bool {
	return a.HighestCounter == b.HighestCounter && a.HighestGeneration == b.HighestGeneration &&
		a.ProviderRetired == b.ProviderRetired && slices.Equal(a.RevokedEnrolments, b.RevokedEnrolments) &&
		slices.Equal(a.ConsumedRequests, b.ConsumedRequests) && samePolicy(a.Policy, b.Policy) &&
		slices.Equal(a.CertifiedIssuers, b.CertifiedIssuers) && slices.Equal(a.FenceFloors, b.FenceFloors) &&
		slices.Equal(a.HostActions, b.HostActions) && slices.Equal(a.FinishedHostActions, b.FinishedHostActions) &&
		sameOpenBatch(a.OpenBatch, b.OpenBatch) &&
		(slices.EqualFunc(a.FinishedBatches, b.FinishedBatches, FinishedBatch.Equal) || mutationOff(guardBatchCheckpointVerified))
}

// sameOpenBatch reports whether a and b are the same open generation batch
// (both absent, or equal).
func sameOpenBatch(a, b *GenerationBatchOpen) bool {
	if a == nil || b == nil {
		return a == b || mutationOff(guardBatchCheckpointVerified)
	}
	return a.Equal(*b)
}

// samePolicy reports whether a and b are the same recovery policy (both
// absent, or the same objects and effective time).
func samePolicy(a, b *RecoveryPolicy) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.SameObjects(*b) && a.EffectiveSince.Equal(b.EffectiveSince)
}

// checkVersions refuses a key with a delete marker or more than one
// version. later are this key and every key after it, for the masked-record
// classification.
func (l *ObjectLog) checkVersions(ctx context.Context, kv keyVersions, later []keyVersions) error {
	marker := false
	for _, v := range kv.versions {
		marker = marker || v.DeleteMarker
	}
	reason := ""
	switch {
	case marker && !mutationOff(guardLogDeleteMarker):
		reason = "a delete marker"
	case len(kv.versions) > 1 && !mutationOff(guardLogSecondVersion):
		reason = "a second version of a record"
	default:
		return nil
	}
	return &LogJamError{Position: kv.pos, Reason: reason, MaskedValidRecord: l.maskedValid(ctx, later)}
}

// maskedValid reports whether any key in keys has a valid record version
// that is not its current version: the version-aware test that tells a
// consistent jam from a masked record. A version that cannot be read or
// verified counts as not valid.
func (l *ObjectLog) maskedValid(ctx context.Context, keys []keyVersions) bool {
	if mutationOff(guardJamExitVersionAware) {
		return false
	}
	for _, kv := range keys {
		for _, v := range kv.versions {
			if v.DeleteMarker || v.IsLatest {
				continue
			}
			blob, _, err := l.cfg.Store.Get(ctx, kv.key, v.VersionID)
			if err != nil {
				continue
			}
			if o, err := openRecord(blob, l.cfg.Anchors, l.cfg.TrustDomain, l.cfg.InstallID); err == nil && o.rec.Position == kv.pos {
				return true
			}
		}
	}
	return false
}

// openVersion reads and verifies the one version of kv.
func (l *ObjectLog) openVersion(ctx context.Context, providerUID string, kv keyVersions) (openedAt, error) {
	v := kv.versions[0]
	blob, obj, err := l.cfg.Store.Get(ctx, kv.key, v.VersionID)
	if errors.Is(err, ErrLogObjectAbsent) {
		return openedAt{}, &LogJamError{Position: kv.pos, Reason: "a listed record version cannot be read"}
	}
	if err != nil {
		return openedAt{}, err
	}
	o, err := openRecord(blob, l.cfg.Anchors, l.cfg.TrustDomain, l.cfg.InstallID)
	if err != nil {
		return openedAt{}, &LogJamError{Position: kv.pos, Reason: err.Error()}
	}
	if o.rec.Position != kv.pos && !mutationOff(guardLogRecordPosition) {
		return openedAt{}, &LogJamError{Position: kv.pos, Reason: "a record stored at another position than its own"}
	}
	if o.rec.ProviderUID != providerUID && !mutationOff(guardLogRecordProvider) {
		return openedAt{}, &LogJamError{Position: kv.pos, Reason: "a record of another Provider"}
	}
	// Read against the guaranteed floor, not the configured period: a
	// record written while the period was shorter (raised since, or written
	// by another manager in a rolling upgrade) is still a sound record.
	if (obj.Mode != LogRetentionCompliance || obj.RetainUntil.Sub(obj.LastModified) < MinLogRetention) &&
		!mutationOff(guardLogRetentionAtWrite) {
		return openedAt{}, &LogJamError{Position: kv.pos, Reason: "a record written without COMPLIANCE retention of at least the minimum period"}
	}
	o.rec.StoredAt = obj.LastModified
	return openedAt{openedRecord: o, obj: obj}, nil
}

// checkChain refuses records that are not consecutive within an
// incarnation, or whose previous digest is not the record before.
//
// The generation rules (checkGenerations) come first.
func checkChain(recs []openedAt) error {
	plain := make([]LogRecord, 0, len(recs))
	for _, r := range recs {
		plain = append(plain, r.rec)
	}
	if err := checkGenerations(plain); err != nil {
		return err
	}
	for i := 1; i < len(recs); i++ {
		prev, cur := recs[i-1], recs[i]
		consecutive := cur.rec.Position == prev.rec.Position.Next() ||
			(cur.rec.Position.Seq == 1 && prev.rec.Position.Incarnation < cur.rec.Position.Incarnation)
		if !consecutive && !mutationOff(guardLogGap) {
			return &LogJamError{Position: cur.rec.Position, Reason: "a gap after the newest checkpoint"}
		}
		if !bytes.Equal(cur.prev, prev.digest) && !mutationOff(guardLogChain) {
			return &LogJamError{Position: cur.rec.Position, Reason: "the record does not chain to the record before it"}
		}
	}
	return nil
}

// extendRetention extends, extend-only, the retention of every record from
// the newest checkpoint on whose remaining retention is below half the
// configured period, to the configured period from now. Records before the
// newest checkpoint may expire.
func (l *ObjectLog) extendRetention(ctx context.Context, providerUID string, opened []openedAt) error {
	if mutationOff(guardLogRetentionExtend) {
		return nil
	}
	now := l.now()
	for _, o := range opened {
		if o.obj.RetainUntil.Sub(now) >= l.cfg.Retention/2 {
			continue
		}
		until := now.Add(l.cfg.Retention + logRetentionSkewMargin)
		if err := l.cfg.Store.ExtendRetention(ctx, o.obj.Key, o.obj.VersionID, until); err != nil {
			if errors.Is(err, ErrLogRetentionShortening) {
				continue
			}
			return fmt.Errorf("authority log: extend the retention of %s's record %d/%d: %w", providerUID,
				o.rec.Position.Incarnation, o.rec.Position.Seq, err)
		}
	}
	return nil
}

// Append implements AuthorityLog: the record is signed with the generation
// issuer's record role, chained to the record before it, and created at its
// position by conditional create with COMPLIANCE retention.
func (l *ObjectLog) Append(ctx context.Context, rec LogRecord) (LogRecord, error) {
	if l.cfg.ReadOnly {
		return LogRecord{}, errLogReadOnly
	}
	if err := l.ready(ctx); err != nil {
		return LogRecord{}, err
	}
	switch {
	case rec.InstallID != l.installHex:
		return LogRecord{}, errors.New("authority log: the record names another install")
	case !signsAt(l.cfg.Signer, rec.Generation):
		return LogRecord{}, fmt.Errorf("authority log: the record's generation %d is not the signer's %d", rec.Generation,
			recordGeneration(l.cfg.Signer))
	case rec.Position.Incarnation == 0 || rec.Position.Seq == 0 || rec.ProviderUID == "":
		return LogRecord{}, errors.New("authority log: the record has no position or Provider")
	case rec.Generation < rec.Position.Incarnation:
		return LogRecord{}, errors.New("authority log: the record's generation is below its incarnation")
	case rec.Position.Seq == 1 && rec.Kind != LogRecordGenesis && rec.Kind != LogRecordCeremony:
		return LogRecord{}, errors.New("authority log: only a genesis or a restore opens an incarnation")
	case (rec.Kind == LogRecordGenesis || rec.Kind == LogRecordCeremony) && rec.Position.Seq != 1:
		return LogRecord{}, errors.New("authority log: a genesis or a restore opens an incarnation")
	case rec.Kind == LogRecordCeremony && (rec.Restore == nil || rec.Restore.OldHead.IsZero() ||
		rec.Restore.OldHead.Incarnation >= rec.Position.Incarnation):
		return LogRecord{}, errors.New("authority log: a restore names no old head in an older incarnation")
	}
	var prev []byte
	if rec.Kind == LogRecordCeremony {
		// A new incarnation chains to the previous incarnation's head.
		var err error
		if prev, err = l.digestAt(ctx, rec.ProviderUID, rec.Restore.OldHead); err != nil {
			return LogRecord{}, err
		}
	}
	if rec.Position.Seq > 1 {
		var err error
		if prev, err = l.digestAt(ctx, rec.ProviderUID, LogPosition{Incarnation: rec.Position.Incarnation, Seq: rec.Position.Seq - 1}); err != nil {
			return LogRecord{}, err
		}
		if rec.Kind == LogRecordCheckpoint {
			if rec.Checkpoint == nil {
				return LogRecord{}, errors.New("authority log: a checkpoint has no content")
			}
			cp := *rec.Checkpoint
			cp.Head, cp.HeadDigest = LogPosition{Incarnation: rec.Position.Incarnation, Seq: rec.Position.Seq - 1}, hex.EncodeToString(prev)
			rec.Checkpoint = &cp
		}
	}
	now := l.now()
	body, err := encodeRecord(rec, l.cfg.InstallID, prev, now)
	if err != nil {
		return LogRecord{}, fmt.Errorf("authority log: %w", err)
	}
	input, err := operation.AuthorityRecordSignatureInput(body)
	if err != nil {
		return LogRecord{}, fmt.Errorf("authority log: %w", err)
	}
	sig, issuer, err := l.cfg.Signer.SignAuthorityRecord(ctx, input)
	if err != nil {
		return LogRecord{}, fmt.Errorf("authority log: sign the record: %w: %w", ErrLogUnavailable, err)
	}
	blob, err := sealRecord(sig, issuer, body)
	if err != nil {
		return LogRecord{}, fmt.Errorf("authority log: %w", err)
	}
	key := recordKey(l.cfg.Prefix, l.installHex, rec.ProviderUID, rec.Position)
	obj, err := l.cfg.Store.ConditionalCreate(ctx, key, blob, now.Add(l.cfg.Retention+logRetentionSkewMargin))
	if errors.Is(err, ErrLogObjectExists) {
		return LogRecord{}, fmt.Errorf("authority log: %w", ErrLogPositionTaken)
	}
	if err != nil {
		return LogRecord{}, err
	}
	o, err := openRecord(blob, l.cfg.Anchors, l.cfg.TrustDomain, l.cfg.InstallID)
	if err != nil {
		return LogRecord{}, fmt.Errorf("authority log: the signed record does not verify: %w", err)
	}
	o.rec.StoredAt = obj.LastModified
	l.mu.Lock()
	if c := l.cache[rec.ProviderUID]; c != nil {
		c.recs = append(c.recs, o)
	}
	l.mu.Unlock()
	return o.rec, nil
}

// recordGenerationSource is a record signer whose record generation can
// differ from its grant generation (the custody signer, during a restore
// ceremony).
type recordGenerationSource interface {
	// RecordGeneration is the generation whose issuer signs records.
	RecordGeneration() uint64
}

// recordGeneration is the generation s signs records at.
func recordGeneration(s operation.AuthorityRecordSigner) uint64 {
	if r, ok := s.(recordGenerationSource); ok {
		return r.RecordGeneration()
	}
	return s.AuthorityGeneration()
}

// preparedGenerationSource is a record signer that can also sign the
// ceremony records of a prepared next generation (the custody signer during
// a restore ceremony).
type preparedGenerationSource interface {
	// SignsRecordsAt reports whether it signs records at generation g.
	SignsRecordsAt(g uint64) bool
}

// signsAt reports whether s signs records at generation g.
func signsAt(s operation.AuthorityRecordSigner, g uint64) bool {
	if p, ok := s.(preparedGenerationSource); ok {
		return p.SignsRecordsAt(g)
	}
	return g == recordGeneration(s)
}

// digestAt is the digest of the record at before (the record an append
// chains to): from the last read when it holds it, else read from the store
// and verified.
func (l *ObjectLog) digestAt(ctx context.Context, providerUID string, before LogPosition) ([]byte, error) {
	l.mu.Lock()
	if c := l.cache[providerUID]; c != nil {
		for i := len(c.recs) - 1; i >= 0; i-- {
			if c.recs[i].rec.Position == before {
				d := append([]byte(nil), c.recs[i].digest...)
				l.mu.Unlock()
				return d, nil
			}
		}
	}
	l.mu.Unlock()
	blob, _, err := l.cfg.Store.Get(ctx, recordKey(l.cfg.Prefix, l.installHex, providerUID, before), "")
	if errors.Is(err, ErrLogObjectAbsent) {
		return nil, &LogJamError{Position: before, Reason: "the record before an append is missing"}
	}
	if err != nil {
		return nil, err
	}
	o, err := openRecord(blob, l.cfg.Anchors, l.cfg.TrustDomain, l.cfg.InstallID)
	if err != nil || o.rec.Position != before || o.rec.ProviderUID != providerUID {
		return nil, &LogJamError{Position: before, Reason: "the record before an append does not verify"}
	}
	return o.digest, nil
}
