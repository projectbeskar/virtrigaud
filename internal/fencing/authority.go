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
	"crypto/rand"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"

	"github.com/projectbeskar/virtrigaud/internal/operation"
)

const (
	// regionShift sizes one generation's counter region: generation g
	// issues counters below (g + 1) << regionShift, so a counter issued at g
	// never reaches the region a later restore ceremony opens.
	regionShift = 40
	// maxGeneration is the highest authority generation (2^23): beyond it
	// a region's end would not fit in 64 bits.
	maxGeneration = uint64(1) << 23
	// maxAcquireAttempts bounds one evaluation's re-reads (a lost
	// conditional create or a failed test restarts acquisition).
	maxAcquireAttempts = 8
	// maxCommitAttempts bounds the retries of the Lease epoch commit while
	// the Lease still names this term.
	maxCommitAttempts = 3
)

// hookPoint names a point in acquisition at which a test may stop it.
type hookPoint int

const (
	hookAfterGenesis hookPoint = iota + 1
	hookBeforeMarker
	hookAfterMarker
	hookAfterReserve
	hookAfterFloor
	hookAfterCommit
	hookDrawFloorRead
	hookAfterRevokeRecord
	hookAfterRevokeEffect
	hookAfterFailSafeEffect
	hookHistoryFloorPatch
)

// errHookAbort is returned by a test hook to stop acquisition at a point, as
// a crash would.
var errHookAbort = errors.New("acquisition stopped by a test hook")

// Config configures an Authority.
type Config struct {
	// Client reads and patches the authority objects and the Lease. It
	// must not be a cached client.
	Client kubernetes.Interface
	// Lock is the manager's election lock: it names the Lease, the
	// namespace, the generation and this process's term.
	Lock *LeaseLock
	// Log is the external authority log; nil holds every Provider
	// (eal_unconfigured).
	Log AuthorityLog
	// InstallID is the install's 16-byte id.
	InstallID []byte
	// OperatorHold holds every fencing Provider.
	OperatorHold bool
	// PolicyCheck verifies that the admission policy protecting the
	// authority objects and its binding are installed as expected; a
	// non-nil error holds every fencing Provider.
	PolicyCheck func(context.Context) error
	// RevocationEffect applies a host revocation's effect: retire the
	// enrolment by id, drop its pins, close its connections. It must be
	// idempotent: it runs again when a revocation record is absorbed or a
	// queued one is appended. Nil: Revoke refuses, and a revocation record
	// one position ahead of the floor record is not absorbed (held).
	RevocationEffect func(ctx context.Context, providerUID string, r Revocation) error
	// OnRevocationQueued, when set, is told of every revocation queued
	// during an authority log outage (the manager records a Warning Event,
	// which leaves a copy outside etcd). It must not block.
	OnRevocationQueued func(providerUID string, r Revocation)
	// GrantAnchors are the operation-grant anchors a host's kept log
	// position grant must verify to (ReportHostPosition); without them no
	// host position is ever taken as evidence against the log.
	GrantAnchors []*x509.Certificate
	// CheckpointEvery is how many records after the newest checkpoint make
	// a checkpoint due (default DefaultCheckpointEvery).
	CheckpointEvery int
	// CheckpointAge makes a checkpoint due once a record is stored that
	// long after the newest checkpoint (or genesis), on the store's clock
	// (default DefaultCheckpointAge).
	CheckpointAge time.Duration
	// LogOutageGrace is how long, on the boot clock, an evaluation may use
	// the authority log head this term last verified while the log cannot
	// be read, as long as the floor record's applied position still
	// equals it (nothing was appended since). 0, the default, is strict:
	// an unreadable log holds the Provider. At most MaxLogOutageGrace. An
	// acquisition always needs the log (its reservation is an append).
	LogOutageGrace time.Duration
}

// MaxLogOutageGrace bounds Config.LogOutageGrace.
const MaxLogOutageGrace = 15 * time.Minute

// lastRead is what the last evaluation of a Provider in a term verified.
type lastRead struct {
	// nonce is the term's nonce.
	nonce string
	// held reports that the evaluation held the Provider.
	held bool
	// recs are the authority log records it verified, and at the boot
	// clock reading when it read them (atOK false: unreadable clock).
	recs []LogRecord
	at   time.Duration
	atOK bool
	// head is the log head it verified.
	head LogPosition
}

// termEpoch is a Provider's epoch committed in a term.
type termEpoch struct {
	nonce string
	epoch operation.Epoch
}

// Authority evaluates fencing Providers and acquires their epochs for the
// manager's current term.
type Authority struct {
	cfg        Config
	obj        objects
	installHex string
	// curGen is the authority generation the authority runs at: the
	// install's, until a restore ceremony moves it (setGeneration).
	curGen atomic.Uint64

	mu    sync.Mutex
	terms map[string]termEpoch
	// last is the last evaluation of each Provider (under mu).
	last map[string]lastRead
	// serial serialises evaluations of one Provider (a *sync.Mutex per
	// Provider uid): concurrent callers in one process wait instead of
	// racing one another's reservations.
	serial sync.Map
	// now reads the boot clock (tests replace it).
	now func() (time.Duration, bool)
	// unlogged is the number of queued revocations each Provider's floor
	// record held at its last read (under mu).
	unlogged map[string]int
	// hostAhead is, per Provider, the highest log position a host proved
	// with a grant this manager's authority signed (under mu).
	hostAhead map[string]LogPosition
	// revokedSeen is, per Provider, the enrolments its last verified log
	// read revokes (under mu).
	revokedSeen map[string]map[string]bool
	// ceremony holds, per Provider, the uid of the restore request whose
	// ceremony holds it (under mu): from its consumption until the grant
	// key moves to the new generation. Kept in this process only; a
	// manager that restarts resumes the ceremony from the authority log
	// and holds the Provider again.
	ceremony map[string]map[string]bool
	// batches is, per Provider, the generation batch its log was last read
	// (or written) with open (under mu); CheckGrantGeneration refuses a
	// grant key at or above any of them.
	batches map[string]GenerationBatchOpen

	// hook, when set (tests), is called at each hookPoint; an error stops
	// acquisition there.
	hook func(hookPoint) error
}

// NewAuthority returns an Authority for cfg.
func NewAuthority(cfg Config) (*Authority, error) {
	if cfg.Client == nil || cfg.Lock == nil {
		return nil, errors.New("fencing authority: a client and a lock are required")
	}
	if len(cfg.InstallID) != 16 {
		return nil, fmt.Errorf("fencing authority: the install id must be 16 bytes, not %d", len(cfg.InstallID))
	}
	if cfg.PolicyCheck == nil {
		return nil, errors.New("fencing authority: an admission policy check is required")
	}
	if cfg.LogOutageGrace < 0 || cfg.LogOutageGrace > MaxLogOutageGrace {
		return nil, fmt.Errorf("fencing authority: the authority log outage grace %s is outside 0..%s", cfg.LogOutageGrace,
			MaxLogOutageGrace)
	}
	if cfg.CheckpointEvery <= 0 {
		cfg.CheckpointEvery = DefaultCheckpointEvery
	}
	if cfg.CheckpointAge <= 0 {
		cfg.CheckpointAge = DefaultCheckpointAge
	}

	gen := cfg.Lock.Generation()
	if gen == 0 || gen >= maxGeneration {
		return nil, fmt.Errorf("fencing authority: generation %d is outside 1..%d", gen, maxGeneration-1)
	}
	a := &Authority{
		cfg:         cfg,
		obj:         objects{client: cfg.Client, namespace: cfg.Lock.Namespace(), leaseName: cfg.Lock.Name()},
		installHex:  hex.EncodeToString(cfg.InstallID),
		terms:       map[string]termEpoch{},
		last:        map[string]lastRead{},
		now:         bootNow,
		unlogged:    map[string]int{},
		hostAhead:   map[string]LogPosition{},
		revokedSeen: map[string]map[string]bool{},
		ceremony:    map[string]map[string]bool{},
		batches:     map[string]GenerationBatchOpen{},
	}
	a.curGen.Store(gen)
	return a, nil
}

// gen is the authority generation the authority runs at.
func (a *Authority) gen() uint64 { return a.curGen.Load() }

// Generation is the authority generation the authority runs at.
func (a *Authority) Generation() uint64 { return a.gen() }

// setGeneration moves the authority (and its lock, for a Lease it creates)
// to generation g; only the restore executor calls it, once g's issuer is
// certified and recorded. It never lowers the generation.
func (a *Authority) setGeneration(g uint64) {
	for {
		cur := a.curGen.Load()
		if g <= cur || a.curGen.CompareAndSwap(cur, g) {
			break
		}
	}
	a.cfg.Lock.setGeneration(g)
}

// Evaluate computes whether the fencing Provider providerUID is held and,
// when it is not, returns this term's epoch for it, acquiring one first if
// this term has none yet. Every call reads the authority objects and the
// authority log afresh; nothing about held is stored.
//
// Calls for one Provider must be serialised (the Provider controller's
// workqueue does that); calls for different Providers may run concurrently.
// Every write still tests what it read, so a concurrent call costs a retry,
// never a lowered counter.
func (a *Authority) Evaluate(ctx context.Context, providerUID string) State {
	v, _ := a.serial.LoadOrStore(providerUID, &sync.Mutex{})
	mu, _ := v.(*sync.Mutex)
	mu.Lock()
	defer mu.Unlock()
	return a.evaluateLocked(ctx, providerUID)
}

// evaluateLocked is Evaluate for a caller that holds providerUID's
// evaluation lock.
func (a *Authority) evaluateLocked(ctx context.Context, providerUID string) State {
	st := a.evaluate(ctx, providerUID)
	st.Generation = a.gen()
	st.LogConfigured = a.cfg.Log != nil
	a.mu.Lock()
	lr := a.last[providerUID]
	if st.Held || lr.nonce != st.TermNonce {
		// A held evaluation, or one of another term, keeps no records: the
		// grace below uses only what this term verified last.
		lr = lastRead{nonce: st.TermNonce}
	}
	lr.held = st.Held
	if !st.Held {
		lr.head = st.LogHead
	}
	a.last[providerUID] = lr
	a.mu.Unlock()
	a.annotateLog(&st, providerUID)
	return st
}

// Forget drops what this process keeps about providerUID (its term epoch,
// last evaluation and evaluation lock): the Provider is being deleted and is
// not evaluated again. It writes nothing.
func (a *Authority) Forget(providerUID string) {
	a.mu.Lock()
	delete(a.terms, providerUID)
	delete(a.last, providerUID)
	a.mu.Unlock()
	a.serial.Delete(providerUID)
}

// TermEpoch returns this term's epoch for providerUID and the authority log
// head the last evaluation verified, without reading anything: ok only when
// the manager still holds the term the epoch was committed in (the
// term-local guard) and the Provider's last evaluation did not hold it.
// Operation grants use it; activations and attestations evaluate afresh.
func (a *Authority) TermEpoch(providerUID string) (operation.Epoch, LogPosition, bool) {
	nonce, ok := a.cfg.Lock.Term()
	if !ok {
		return operation.Epoch{}, LogPosition{}, false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	te, have := a.terms[providerUID]
	lr := a.last[providerUID]
	if !have || te.nonce != nonce || lr.held || lr.nonce != nonce {
		return operation.Epoch{}, LogPosition{}, false
	}
	return copyEpoch(te.epoch), lr.head, true
}

// recordVerified keeps the records an evaluation of providerUID verified in
// term nonce, for the outage grace.
func (a *Authority) recordVerified(providerUID, nonce string, recs []LogRecord) {
	at, ok := a.now()
	a.mu.Lock()
	defer a.mu.Unlock()
	lr := a.last[providerUID]
	if lr.nonce != nonce {
		lr = lastRead{nonce: nonce}
	}
	lr.recs, lr.at, lr.atOK = append([]LogRecord(nil), recs...), at, ok
	a.last[providerUID] = lr
}

// graceRecords returns the records this term last verified for providerUID
// when the outage grace allows using them now: a grace is configured, the
// last evaluation in this term did not hold, it is younger than the grace
// on the boot clock, and its head is the floor record's applied position.
func (a *Authority) graceRecords(providerUID string, floor floorRecord) ([]LogRecord, bool) {
	if a.cfg.LogOutageGrace <= 0 {
		return nil, false
	}
	nonce, ok := a.cfg.Lock.Term()
	if !ok {
		return nil, false
	}
	now, nowOK := a.now()
	a.mu.Lock()
	lr := a.last[providerUID]
	a.mu.Unlock()
	if lr.nonce != nonce || lr.held || len(lr.recs) == 0 || !lr.atOK || !nowOK {
		return nil, false
	}
	if now-lr.at > a.cfg.LogOutageGrace && !mutationOff(guardLogGraceBound) {
		return nil, false
	}
	if lr.recs[len(lr.recs)-1].Position != floor.applied && !mutationOff(guardLogGraceApplied) {
		return nil, false
	}
	return lr.recs, true
}

func (a *Authority) evaluate(ctx context.Context, providerUID string) State {
	if a.cfg.OperatorHold {
		return held(HeldOperator, "the manager was started with the authority hold")
	}
	a.mu.Lock()
	inCeremony := len(a.ceremony[providerUID]) > 0
	a.mu.Unlock()
	if inCeremony && !mutationOff(guardCeremonyHold) {
		return held(HeldAwaitingIssuer, "a restore ceremony holds the Provider until its new generation's grant key")
	}
	nonce, ok := a.cfg.Lock.Term()
	if !ok {
		return held(HeldNotLeader, "this manager holds no current leadership term")
	}
	if err := a.cfg.PolicyCheck(ctx); err != nil {
		return held(HeldPolicyMissing, err.Error())
	}
	for attempt := 0; attempt < maxAcquireAttempts; attempt++ {
		st, retry := a.attempt(ctx, providerUID, nonce)
		if !retry {
			if !st.Held {
				st.TermNonce = nonce
			}
			return st
		}
	}
	return held(HeldAuthorityUnreadable, "acquisition did not settle; retrying later")
}

// view is one consistent-enough read of everything acquisition decides on.
type view struct {
	lease  leaseView
	floor  floorRecord
	marker marker
	recs   []LogRecord
	// grace reports that recs are the records this term last verified,
	// used within the outage grace while the log cannot be read.
	grace bool
}

// read reads the authority objects and the log (step 1). A non-nil State is
// a hold.
func (a *Authority) read(ctx context.Context, providerUID string) (view, *State) {
	var v view
	retired, err := a.obj.retired(ctx, providerUID)
	if err != nil {
		st := held(HeldAuthorityUnreadable, err.Error())
		return v, &st
	}
	if retired {
		st := held(HeldRetired, "the Provider has a retirement tombstone")
		return v, &st
	}
	if v.lease, err = a.obj.readLease(ctx, providerUID); err != nil {
		st := held(HeldAuthorityUnreadable, err.Error())
		return v, &st
	}
	if v.floor, err = a.obj.readFloor(ctx, providerUID); err != nil {
		st := held(HeldStateMismatch, err.Error())
		if isAPIError(err) {
			st = held(HeldAuthorityUnreadable, err.Error())
		}
		return v, &st
	}
	a.noteUnlogged(providerUID, len(v.floor.pending))
	if v.marker, err = a.obj.readMarker(ctx, providerUID); err != nil {
		st := held(HeldAuthorityUnreadable, err.Error())
		return v, &st
	}
	if a.cfg.Log == nil {
		st := held(HeldLogUnconfigured, "no external authority log is configured")
		return v, &st
	}
	if v.recs, err = a.cfg.Log.Records(ctx, providerUID); err != nil {
		if ids := jamRevocations(err); len(ids) > 0 {
			a.noteRevokedIDs(providerUID, ids)
		}
		st := logHold(err)
		if errors.Is(err, ErrLogUnavailable) && v.floor.exists {
			if recs, ok := a.graceRecords(providerUID, v.floor); ok {
				v.recs, v.grace = recs, true
				return v, nil
			}
		}
		return v, &st
	}
	if nonce, ok := a.cfg.Lock.Term(); ok {
		a.recordVerified(providerUID, nonce, v.recs)
	}
	if err := checkRecords(v.recs, providerUID); err != nil {
		st := held(HeldLogJammed, err.Error())
		return v, &st
	}
	a.noteBatch(providerUID, v.recs)
	if err := checkUnverifiedCheckpoint(v.recs, v.floor); err != nil {
		st := held(HeldLogJammed, err.Error())
		return v, &st
	}
	return v, nil
}

// isAPIError reports whether err wraps an API status error.
func isAPIError(err error) bool {
	var s apierrors.APIStatus
	return errors.As(err, &s)
}

// logHold maps an authority log failure to a hold.
func logHold(err error) State {
	switch {
	case errors.Is(err, ErrLogJammed):
		return held(HeldLogJammed, err.Error())
	case errors.Is(err, ErrLogUnconfigured):
		return held(HeldLogUnconfigured, err.Error())
	default:
		return held(HeldLogUnreadable, err.Error())
	}
}

// checkRecords refuses a log whose records name another Provider or are not
// in strictly increasing, gap-free order within each incarnation.
func checkRecords(recs []LogRecord, providerUID string) error {
	for i, r := range recs {
		if r.ProviderUID != providerUID {
			return fmt.Errorf("authority log record at %d/%d names another Provider", r.Position.Incarnation, r.Position.Seq)
		}
		if r.Position.Seq == 0 || r.Position.Incarnation == 0 {
			return errors.New("authority log record at a zero position")
		}
		if i == 0 {
			continue
		}
		prev := recs[i-1].Position
		if !prev.Less(r.Position) || (prev.Incarnation == r.Position.Incarnation && r.Position != prev.Next()) ||
			(prev.Incarnation != r.Position.Incarnation && r.Position.Seq != 1 && !mutationOff(guardLogGap)) {
			return fmt.Errorf("authority log records out of order or with a gap at %d/%d", r.Position.Incarnation, r.Position.Seq)
		}
	}
	if err := checkGenerations(recs); err != nil {
		return fmt.Errorf("authority log: %w", err)
	}
	return nil
}

// attempt runs acquisition once. retry asks for a fresh read.
func (a *Authority) attempt(ctx context.Context, providerUID, nonce string) (State, bool) {
	v, hold := a.read(ctx, providerUID)
	if hold != nil {
		return *hold, false
	}
	// Step 2: the Lease names this term.
	if v.lease.holder != a.cfg.Lock.Identity() || v.lease.nonce != nonce {
		return held(HeldNotLeader, "the Lease no longer names this term"), false
	}
	if !v.marker.exists {
		return a.initialise(ctx, providerUID, nonce, v)
	}
	if v.marker.providerUID != providerUID || v.marker.installID != a.installHex {
		return held(HeldStateMismatch, "the initialised marker names another Provider or install"), false
	}
	if !v.floor.exists {
		if genesisOnly(v.recs, providerUID, a.installHex) && v.recs[0].Digest == v.marker.genesisDigest {
			// A crash between the marker and the floor record: nothing was
			// ever reserved, so the floor starts above the Lease.
			return a.createFloor(ctx, providerUID, v.lease, v.recs[0].Position)
		}
		return held(HeldStateMissing, "the initialised marker exists but the floor record is gone"), false
	}
	if !v.lease.hasGeneration {
		if v.lease.anyEpoch {
			return held(HeldStateMissing, "the Lease carries epochs but no authority generation"), false
		}
		return a.addGeneration(ctx, nonce, v.lease)
	}
	if v.lease.generation != a.gen() || v.floor.generation != a.gen() {
		return held(HeldStateMismatch, fmt.Sprintf("authority generation mismatch: manager %d, Lease %d, floor record %d",
			a.gen(), v.lease.generation, v.floor.generation)), false
	}
	// The Lease carries the Provider's epoch annotation from before its
	// first reservation (a placeholder of 0, written once the floor record
	// exists). Without it: no reservation yet means the placeholder was not
	// written (a crash right after the floor record), so write it; any
	// reservation means the Lease lost the Provider's epoch (deleted and
	// re-created), which holds.
	if !v.lease.hasEpoch {
		if anyReservation(v.recs) && !mutationOff(guardLeaseLostHold) {
			return held(HeldStateMissing, "a counter was reserved for the Provider but the Lease carries no epoch for it"), false
		}
		if !mutationOff(guardEpochPlaceholder) {
			return a.addPlaceholder(ctx, providerUID, nonce, v.lease.rv)
		}
	}
	// The floor record must cover every counter the log says was reserved
	// up to its applied position.
	if hi := highestReserved(v.recs, v.floor.applied); v.floor.issued < hi && !mutationOff(guardFloorCoversLog) {
		return held(HeldStateMismatch, fmt.Sprintf("the floor record's issued counter %d is below the counter %d the authority log reserved",
			v.floor.issued, hi)), false
	}

	// Step 3: the log head against the floor record's applied position.
	var head LogRecord
	if len(v.recs) > 0 {
		head = v.recs[len(v.recs)-1]
	}
	if st, retry, done := a.compareHead(ctx, providerUID, v, head); done {
		return st, retry
	}
	// The log is at the floor record's position (not behind it, not ahead
	// of it): what it revokes is known now.
	if !v.grace {
		a.noteRevoked(providerUID, v.recs)
	}
	// A host proved, with a grant this authority signed, a log position
	// beyond the head: the log (with etcd) was taken back.
	if ahead, ok := a.provenHostPosition(providerUID); ok && head.Position.Less(ahead) && !mutationOff(guardHostPositionHold) {
		return held(HeldLogBehindHostPosition, fmt.Sprintf("a host proved log position %d/%d, beyond the log head %d/%d",
			ahead.Incarnation, ahead.Seq, head.Position.Incarnation, head.Position.Seq)), false
	}
	// The log is at the floor record's position: queued revocations are
	// appended first, then a due checkpoint, before anything else.
	// Not while the outage grace stands in for an unreadable log: both
	// are appends, which would fail and hold the Provider the grace keeps.
	if !v.grace || mutationOff(guardNoUpkeepInGrace) {
		if st, retry, done := a.logUpkeep(ctx, providerUID, nonce, v, head); done {
			return st, retry
		}
	}

	// This term's epoch, while the Lease still carries it.
	a.mu.Lock()
	te, have := a.terms[providerUID]
	a.mu.Unlock()
	if have && te.nonce == nonce && v.lease.hasEpoch && v.lease.epoch == te.epoch.Counter {
		return State{Epoch: copyEpoch(te.epoch), LogHead: head.Position, IssuedFloor: v.floor.issued, LogGrace: v.grace}, false
	}
	if v.grace && !mutationOff(guardNoAcquireInGrace) {
		// No acquisition without the log.
		return held(HeldLogUnreadable, "the authority log cannot be read and this term holds no epoch for the Provider"), false
	}

	// Step 4: the next counter, inside this generation's region.
	cur := max(v.lease.epoch, v.floor.issued)
	limit := (a.gen() + 1) << regionShift
	if cur >= limit-1 && !mutationOff(guardRegionGuard) {
		return held(HeldRegionExhausted, fmt.Sprintf("the next counter would reach the region of generation %d", a.gen()+1)), false
	}
	c := cur + 1

	// Step 5: reserve c in the log, at the position after the head.
	if _, ok := a.cfg.Lock.Term(); !ok {
		return held(HeldNotLeader, "the term may have ended"), false
	}
	reserved, err := a.logAppend(ctx, v.recs, LogRecord{
		Kind: LogRecordReserve, InstallID: a.installHex, ProviderUID: providerUID, Position: head.Position.Next(),
		Generation: a.gen(), Counter: c, TermNonce: nonce,
	})
	if err != nil {
		if errors.Is(err, ErrLogPositionTaken) {
			return State{}, true
		}
		return logHold(err), false
	}
	if st, stop := a.stopAt(hookAfterReserve); stop {
		return st, false
	}

	// Step 6: raise the floor record first.
	if !mutationOff(guardFloorFirst) {
		if st, retry, failed := a.raiseFloor(ctx, providerUID, nonce, v.floor, c, head.Position.Next()); failed {
			return st, retry
		}
	}
	if st, stop := a.stopAt(hookAfterFloor); stop {
		return st, false
	}

	// Step 7: commit c on the Lease.
	if st, retry, failed := a.commitEpoch(ctx, providerUID, nonce, v.lease, c); failed {
		return st, retry
	}
	if mutationOff(guardFloorFirst) {
		if st, retry, failed := a.raiseFloor(ctx, providerUID, nonce, v.floor, c, head.Position.Next()); failed {
			return st, retry
		}
	}
	if st, stop := a.stopAt(hookAfterCommit); stop {
		return st, false
	}

	// Step 8: the term's epoch, with a fresh holder.
	holder := make([]byte, 16)
	if _, err := rand.Read(holder); err != nil {
		return held(HeldAuthorityUnreadable, fmt.Sprintf("read random epoch holder: %v", err)), false
	}
	e := operation.Epoch{Counter: c, Holder: holder}
	a.mu.Lock()
	a.terms[providerUID] = termEpoch{nonce: nonce, epoch: e}
	a.mu.Unlock()
	// The reservation is now the log head and the floor record's applied
	// position; the next evaluation reads both back.
	a.recordVerified(providerUID, nonce, append(append([]LogRecord(nil), v.recs...), reserved))
	return State{Epoch: copyEpoch(e), LogHead: head.Position.Next(), IssuedFloor: c}, false
}

// copyEpoch returns a copy of e.
func copyEpoch(e operation.Epoch) operation.Epoch {
	return operation.Epoch{Counter: e.Counter, Holder: append([]byte(nil), e.Holder...)}
}

// stopAt runs the test hook at point.
func (a *Authority) stopAt(point hookPoint) (State, bool) {
	if a.hook == nil {
		return State{}, false
	}
	if err := a.hook(point); err != nil {
		return held(HeldAuthorityUnreadable, err.Error()), true
	}
	return State{}, false
}

// genesisOnly reports whether recs is exactly one genesis record of
// providerUID written by install installHex.
func genesisOnly(recs []LogRecord, providerUID, installHex string) bool {
	return len(recs) == 1 && recs[0].Kind == LogRecordGenesis && recs[0].ProviderUID == providerUID &&
		recs[0].InstallID == installHex
}

// anyReservation reports whether recs hold a reservation.
func anyReservation(recs []LogRecord) bool {
	for _, r := range recs {
		if r.Kind == LogRecordReserve || (r.Kind == LogRecordCheckpoint && r.Checkpoint != nil && r.Checkpoint.HighestCounter > 0) ||
			(r.Kind == LogRecordCeremony && r.Restore != nil) {
			return true
		}
	}
	return false
}

// highestReserved is the highest counter reserved at or before applied.
func highestReserved(recs []LogRecord, applied LogPosition) uint64 {
	var hi uint64
	for _, r := range recs {
		if applied.Less(r.Position) {
			continue
		}
		switch {
		case r.Kind == LogRecordReserve:
			hi = max(hi, r.Counter)
		case r.Kind == LogRecordCheckpoint && r.Checkpoint != nil:
			hi = max(hi, r.Checkpoint.HighestCounter)
		case r.Kind == LogRecordCeremony && r.Restore != nil:
			hi = max(hi, r.Restore.CounterFloor)
		}
	}
	return hi
}

// compareHead compares the log head with the floor record's applied
// position (step 3) and absorbs one re-appliable record. done reports that
// the attempt ends here (with st, or a retry).
func (a *Authority) compareHead(ctx context.Context, providerUID string, v view, head LogRecord) (State, bool, bool) {
	applied := v.floor.applied
	if head.Position == applied || mutationOff(guardLogHeadCompare) {
		return State{}, false, false
	}
	sameInstall := head.InstallID == a.installHex || mutationOff(guardAbsorbForeign)
	sameGeneration := head.Generation == a.gen() || mutationOff(guardAbsorbForeign)
	absorbable := head.Position == applied.Next() && sameInstall &&
		(head.Kind == LogRecordReserve && sameGeneration || head.Kind == LogRecordRetireProvider ||
			head.Kind == LogRecordCheckpoint && sameGeneration && !head.Unverified ||
			(head.Kind == LogRecordRequestConsumed || head.Kind == LogRecordRecoveryPolicy ||
				head.Kind == LogRecordIssuerCertified || head.Kind == LogRecordHostAction || batchRecordKind(head.Kind)) && sameGeneration ||
			head.Kind == LogRecordGenerationAdvance && sameGeneration && head.Advance != nil &&
				head.Advance.Generation == a.gen() && generationReflected(a.gen(), v) ||
			head.Kind == LogRecordRevokeHost && sameGeneration && (a.revocationEffect() != nil || mutationOff(guardAbsorbRevokeNeedsEffect)))
	if !absorbable && mutationOff(guardAbsorbOnlyOne) && applied.Less(head.Position) {
		absorbable = true
	}
	switch {
	case absorbable:
		return a.absorb(ctx, providerUID, v, head)
	case head.Position.Less(applied):
		return held(HeldLogBehind, fmt.Sprintf("the authority log head %d/%d is behind the floor record's %d/%d",
			head.Position.Incarnation, head.Position.Seq, applied.Incarnation, applied.Seq)), false, true
	default:
		return held(HeldLogAhead, fmt.Sprintf("the authority log head %d/%d is ahead of the floor record's %d/%d",
			head.Position.Incarnation, head.Position.Seq, applied.Incarnation, applied.Seq)), false, true
	}
}

// absorb re-applies head, one record past the floor record: a reservation
// raises the floor record to its counter; a retirement creates the
// tombstone first. Then acquisition re-reads.
func (a *Authority) absorb(ctx context.Context, providerUID string, v view, head LogRecord) (State, bool, bool) {
	if _, ok := a.cfg.Lock.Term(); !ok {
		return held(HeldNotLeader, "the term may have ended"), false, true
	}
	if head.Kind == LogRecordRetireProvider {
		if err := a.createTombstone(ctx, providerUID, head.Position); err != nil {
			return held(HeldAuthorityUnreadable, err.Error()), false, true
		}
	}
	var pending *[]pendingRevocation
	if head.Kind == LogRecordRevokeHost {
		// The record was appended and the writer stopped before its effect
		// or before the floor record: apply the effect (again) first, then
		// raise the floor record, dropping the revocation from the queue
		// if it was a queued one.
		r := Revocation{HostID: head.HostID, EnrolmentID: head.EnrolmentID}
		if !mutationOff(guardRevokeEffectBeforeApplied) && a.revocationEffect() != nil {
			if err := a.revocationEffect()(ctx, providerUID, r); err != nil {
				return held(HeldAuthorityUnreadable, fmt.Sprintf("re-apply the revocation of %s: %v", head.HostID, err)), false, true
			}
		}
		rest := withoutPending(v.floor.pending, head.EnrolmentID)
		pending = &rest
	}
	issued := max(v.floor.issued, head.Counter)
	cpDigest := ""
	if head.Kind == LogRecordCheckpoint {
		cpDigest = head.Digest
	}
	if st, retry, failed := a.patchFloorFull(ctx, providerUID, v.floor, issued, head.Position, pending, cpDigest); failed {
		return st, retry, true
	}
	return State{}, true, true
}

// checkUnverifiedCheckpoint refuses a newest checkpoint whose content the
// log could not verify (the records before it expired) unless this
// authority applied it: its digest is the one the floor record keeps, or,
// for a floor record written before that was kept, it lies at or before the
// floor record's applied position. A forged checkpoint therefore stays a
// jam after the records it misrepresents expire.
func checkUnverifiedCheckpoint(recs []LogRecord, floor floorRecord) error {
	if len(recs) == 0 || recs[0].Kind != LogRecordCheckpoint || !recs[0].Unverified || mutationOff(guardUnverifiedCheckpoint) {
		return nil
	}
	cp := recs[0]
	if floor.exists && (cp.Digest == floor.checkpointDigest ||
		(floor.checkpointDigest == "" && !floor.applied.Less(cp.Position))) {
		return nil
	}
	return fmt.Errorf("the checkpoint at %d/%d cannot be verified (the records before it expired) and this authority never applied it",
		cp.Position.Incarnation, cp.Position.Seq)
}

// initialise handles a Provider without an initialised marker: an empty log
// gets a genesis, the marker and the floor record; a log holding only this
// install's genesis resumes (a crash after the genesis); anything else is
// held, never re-initialised.
func (a *Authority) initialise(ctx context.Context, providerUID, nonce string, v view) (State, bool) {
	if v.floor.exists {
		return held(HeldStateMismatch, "a floor record exists without an initialised marker"), false
	}
	switch {
	case len(v.recs) == 0:
		if _, ok := a.cfg.Lock.Term(); !ok {
			return held(HeldNotLeader, "the term may have ended"), false
		}
		g, err := a.logAppend(ctx, v.recs, LogRecord{
			Kind: LogRecordGenesis, InstallID: a.installHex, ProviderUID: providerUID,
			Position: LogPosition{Incarnation: a.gen(), Seq: 1}, Generation: a.gen(), TermNonce: nonce,
		})
		if errors.Is(err, ErrLogPositionTaken) {
			return State{}, true
		}
		if err != nil {
			return logHold(err), false
		}
		if st, stop := a.stopAt(hookAfterGenesis); stop {
			return st, false
		}
		if st, retry, failed := a.createMarker(ctx, providerUID, g.Digest); failed {
			return st, retry
		}
		if st, stop := a.stopAt(hookAfterMarker); stop {
			return st, false
		}
		return a.createFloor(ctx, providerUID, v.lease, g.Position)
	case genesisOnly(v.recs, providerUID, a.installHex):
		// A crash between the genesis and the marker: resume.
		if st, retry, failed := a.createMarker(ctx, providerUID, v.recs[0].Digest); failed && !retry {
			return st, false
		}
		return State{}, true
	case mutationOff(guardUninitialisedHold):
		// The mutant re-initialises over existing history.
		if st, retry, failed := a.createMarker(ctx, providerUID, v.recs[0].Digest); failed {
			return st, retry
		}
		return a.createFloor(ctx, providerUID, v.lease, v.recs[len(v.recs)-1].Position)
	default:
		return held(HeldLogAheadUninitialised,
			"no initialised marker, but the authority log holds history other than this install's genesis"), false
	}
}

// createMarker creates the initialised marker exclusively. failed ends the
// attempt (with st, or a retry).
func (a *Authority) createMarker(ctx context.Context, providerUID, genesisDigest string) (State, bool, bool) {
	if st, stop := a.stopAt(hookBeforeMarker); stop {
		return st, false, true
	}
	if _, ok := a.cfg.Lock.Term(); !ok {
		return held(HeldNotLeader, "the term may have ended"), false, true
	}
	cm := a.obj.authorityConfigMap(InitName(providerUID), map[string]string{
		markerKeyProviderUID:   providerUID,
		markerKeyInstallID:     a.installHex,
		markerKeyCreatedGen:    strconv.FormatUint(a.gen(), 10),
		markerKeyGenesisDigest: genesisDigest,
	})
	err := a.obj.create(ctx, cm)
	if err != nil && apierrors.IsAlreadyExists(err) && mutationOff(guardInitMarkerExclusive) {
		// The mutant takes an existing marker over.
		_, err = a.cfg.Client.CoreV1().ConfigMaps(a.obj.namespace).Update(ctx, cm, metav1.UpdateOptions{})
	}
	switch {
	case err == nil:
		return State{}, false, false
	case apierrors.IsAlreadyExists(err):
		return State{}, true, true
	default:
		return held(HeldAuthorityUnreadable, err.Error()), false, true
	}
}

// createFloor creates the floor record at one above the Lease's epoch, with
// applied position at.
func (a *Authority) createFloor(ctx context.Context, providerUID string, lease leaseView, at LogPosition) (State, bool) {
	if _, ok := a.cfg.Lock.Term(); !ok {
		return held(HeldNotLeader, "the term may have ended"), false
	}
	floor0 := lease.epoch + 1
	err := a.obj.create(ctx, a.obj.authorityConfigMap(FloorName(providerUID),
		floorData(providerUID, floor0, a.gen(), at, 1)))
	if err != nil && !apierrors.IsAlreadyExists(err) {
		return held(HeldAuthorityUnreadable, err.Error()), false
	}
	return State{}, true
}

// createTombstone creates providerUID's retirement tombstone exclusively;
// an existing one is kept.
func (a *Authority) createTombstone(ctx context.Context, providerUID string, at LogPosition) error {
	err := a.obj.create(ctx, a.obj.authorityConfigMap(RetiredName(providerUID), map[string]string{
		tombstoneKeyProviderUID: providerUID,
		tombstoneKeyInstallID:   a.installHex,
		tombstoneKeyRecordInc:   strconv.FormatUint(at.Incarnation, 10),
		tombstoneKeyRecordSeq:   strconv.FormatUint(at.Seq, 10),
	}))
	if err != nil && !apierrors.IsAlreadyExists(err) {
		return err
	}
	return nil
}

// addPlaceholder adds providerUID's epoch annotation at 0 to the Lease,
// testing the holder and the term nonce: the Lease then records that the
// Provider's epoch lives on it, so that losing the annotation later (the
// Lease deleted and re-created) can be told apart from an epoch never yet
// committed. Written before any reservation, it is the only epoch write
// that does not follow a reservation. JSON Patch "add" replaces an existing
// key and cannot test that it is absent, so the patch also tests the
// resourceVersion read (rv): a Lease changed since, for example by a
// concurrent commit of this Provider's epoch, refuses the write and
// acquisition re-reads, instead of resetting a committed epoch to 0.
func (a *Authority) addPlaceholder(ctx context.Context, providerUID, nonce, rv string) (State, bool) {
	if _, ok := a.cfg.Lock.Term(); !ok {
		return held(HeldNotLeader, "the term may have ended"), false
	}
	p := &jsonPatch{}
	p.testStr("/spec/holderIdentity", a.cfg.Lock.Identity())
	p.testStr(annotationPath(TermNonceAnnotation), nonce)
	if !mutationOff(guardPlaceholderRV) {
		p.testStr("/metadata/resourceVersion", rv)
	}
	p.str(opAdd, annotationPath(EpochAnnotation(providerUID)), "0")
	if err := a.patchLease(ctx, p); err != nil {
		if isTestFailure(err) {
			return State{}, true
		}
		return held(HeldAuthorityUnreadable, err.Error()), false
	}
	return State{}, true
}

// addGeneration adds the install's generation to a Lease that carries none
// and no epoch (a Lease created by a manager without fencing).
func (a *Authority) addGeneration(ctx context.Context, nonce string, lease leaseView) (State, bool) {
	if _, ok := a.cfg.Lock.Term(); !ok {
		return held(HeldNotLeader, "the term may have ended"), false
	}
	p := &jsonPatch{}
	p.testStr("/spec/holderIdentity", a.cfg.Lock.Identity())
	p.testStr(annotationPath(TermNonceAnnotation), nonce)
	p.testStr("/metadata/resourceVersion", lease.rv)
	p.str(opAdd, annotationPath(GenerationAnnotation), strconv.FormatUint(a.gen(), 10))
	if err := a.patchLease(ctx, p); err != nil {
		if isTestFailure(err) {
			return State{}, true
		}
		return held(HeldAuthorityUnreadable, err.Error()), false
	}
	return State{}, true
}

// raiseFloor raises the floor record to c with applied position at (step
// 6). On a failed test it re-reads the Lease: a term that no longer holds it
// abandons c (the next leader absorbs it); otherwise acquisition restarts.
func (a *Authority) raiseFloor(ctx context.Context, providerUID, nonce string, floor floorRecord, c uint64,
	at LogPosition) (State, bool, bool) {
	st, retry, failed := a.patchFloor(ctx, providerUID, floor, c, at)
	if !failed || !retry {
		return st, retry, failed
	}
	lease, err := a.obj.readLease(ctx, providerUID)
	if err != nil {
		return held(HeldAuthorityUnreadable, err.Error()), false, true
	}
	if lease.holder != a.cfg.Lock.Identity() || lease.nonce != nonce {
		return held(HeldNotLeader, "deposed while raising the floor record; the reserved counter is abandoned"), false, true
	}
	return State{}, true, true
}

// patchFloor raises the floor record to issued with applied position at,
// testing every field it read. failed ends the attempt; retry asks for a
// re-read (a failed test).
func (a *Authority) patchFloor(ctx context.Context, providerUID string, floor floorRecord, issued uint64,
	at LogPosition) (State, bool, bool) {
	return a.patchFloorWith(ctx, providerUID, floor, issued, at, nil)
}

// patchFloorWith is patchFloor that also replaces the queue of pending
// revocations when pending is not nil.
func (a *Authority) patchFloorWith(ctx context.Context, providerUID string, floor floorRecord, issued uint64,
	at LogPosition, pending *[]pendingRevocation) (State, bool, bool) {
	return a.patchFloorFull(ctx, providerUID, floor, issued, at, pending, "")
}

// patchFloorFull is patchFloorWith that also records cpDigest, when not
// empty, as the digest of the last verified checkpoint applied.
func (a *Authority) patchFloorFull(ctx context.Context, providerUID string, floor floorRecord, issued uint64,
	at LogPosition, pending *[]pendingRevocation, cpDigest string) (State, bool, bool) {
	if _, ok := a.cfg.Lock.Term(); !ok {
		return held(HeldNotLeader, "the term may have ended"), false, true
	}
	p := &jsonPatch{}
	if !mutationOff(guardFloorTests) {
		for _, k := range []string{floorKeyIssued, floorKeyGeneration, floorKeyAppliedInc, floorKeyAppliedSeq, floorKeyWriteCounter} {
			p.testStr(dataPath(k), floor.data[k])
		}
	}
	p.str(opReplace, dataPath(floorKeyIssued), strconv.FormatUint(issued, 10))
	p.str(opReplace, dataPath(floorKeyAppliedInc), strconv.FormatUint(at.Incarnation, 10))
	p.str(opReplace, dataPath(floorKeyAppliedSeq), strconv.FormatUint(at.Seq, 10))
	p.str(opReplace, dataPath(floorKeyWriteCounter), strconv.FormatUint(floor.writeCounter+1, 10))
	if pending != nil {
		raw, err := encodePending(*pending)
		if err != nil {
			return held(HeldAuthorityUnreadable, err.Error()), false, true
		}
		// "add" replaces the key when present; the writeCounter test above
		// makes the write conditional on the queue as read.
		p.str(opAdd, dataPath(floorKeyPending), raw)
	}
	if cpDigest != "" {
		p.str(opAdd, dataPath(floorKeyCheckpoint), cpDigest)
	}
	body, err := p.bytes()
	if err != nil {
		return held(HeldAuthorityUnreadable, err.Error()), false, true
	}
	_, err = a.cfg.Client.CoreV1().ConfigMaps(a.obj.namespace).Patch(ctx, FloorName(providerUID), types.JSONPatchType, body,
		metav1.PatchOptions{})
	switch {
	case err == nil:
		return State{}, false, false
	case isTestFailure(err):
		return State{}, true, true
	default:
		return held(HeldAuthorityUnreadable, fmt.Sprintf("raise floor record: %v", err)), false, true
	}
}

// commitEpoch commits c as providerUID's epoch on the Lease (step 7),
// testing the holder, the term nonce, the generation and the epoch it read
// ("add" on the first commit). On a failed test it re-reads: while the Lease
// still names this term it retries; otherwise the term is deposed and c is
// abandoned.
func (a *Authority) commitEpoch(ctx context.Context, providerUID, nonce string, lease leaseView, c uint64) (State, bool, bool) {
	key := EpochAnnotation(providerUID)
	for i := 0; i < maxCommitAttempts; i++ {
		if _, ok := a.cfg.Lock.Term(); !ok {
			return held(HeldNotLeader, "the term may have ended; the reserved counter is abandoned"), false, true
		}
		if lease.hasEpoch && lease.epoch >= c {
			return held(HeldStateMismatch, "the Lease epoch moved past the reserved counter"), false, true
		}
		p := &jsonPatch{}
		if !mutationOff(guardEpochTests) {
			p.testStr("/spec/holderIdentity", a.cfg.Lock.Identity())
			p.testStr(annotationPath(TermNonceAnnotation), nonce)
			p.testStr(annotationPath(GenerationAnnotation), lease.generationRaw)
			if lease.hasEpoch {
				p.testStr(annotationPath(key), lease.epochRaw)
			}
		}
		op := opAdd
		if lease.hasEpoch {
			op = opReplace
		}
		p.str(op, annotationPath(key), strconv.FormatUint(c, 10))
		err := a.patchLease(ctx, p)
		if err == nil {
			return State{}, false, false
		}
		if !isTestFailure(err) {
			return held(HeldAuthorityUnreadable, fmt.Sprintf("commit epoch: %v", err)), false, true
		}
		var rerr error
		if lease, rerr = a.obj.readLease(ctx, providerUID); rerr != nil {
			return held(HeldAuthorityUnreadable, rerr.Error()), false, true
		}
		if lease.holder != a.cfg.Lock.Identity() || lease.nonce != nonce {
			return held(HeldNotLeader, "deposed while committing the epoch; the reserved counter is abandoned"), false, true
		}
	}
	return State{}, true, true
}

// patchLease applies p to the Lease.
func (a *Authority) patchLease(ctx context.Context, p *jsonPatch) error {
	body, err := p.bytes()
	if err != nil {
		return err
	}
	_, err = a.cfg.Client.CoordinationV1().Leases(a.obj.namespace).Patch(ctx, a.obj.leaseName, types.JSONPatchType, body,
		metav1.PatchOptions{})
	return err
}

// Retire retires providerUID: the retirement is appended to the authority
// log first (strict: it fails while the log is unavailable), then the
// tombstone is created exclusively, then the floor record's applied position
// is raised to it. A crash anywhere leaves the log at most one record ahead,
// which the next acquisition absorbs by creating the tombstone. A retired
// Provider is held and never acquires again.
func (a *Authority) Retire(ctx context.Context, providerUID string) error {
	nonce, ok := a.cfg.Lock.Term()
	if !ok {
		return errors.New("retire Provider: this manager holds no current term")
	}
	if a.cfg.Log == nil {
		return errors.New("retire Provider: no external authority log is configured")
	}
	v, hold := a.read(ctx, providerUID)
	if hold != nil {
		if hold.Reason == HeldRetired {
			return nil
		}
		return fmt.Errorf("retire Provider: %s: %s", hold.Reason, hold.Message)
	}
	if !v.floor.exists || len(v.recs) == 0 {
		return errors.New("retire Provider: the Provider was never initialised")
	}
	head := v.recs[len(v.recs)-1]
	if head.Position != v.floor.applied {
		return errors.New("retire Provider: the authority log is not at the floor record's position; evaluate the Provider first")
	}
	if len(v.floor.pending) > 0 {
		return errors.New("retire Provider: queued revocations must be written to the authority log first; evaluate the Provider first")
	}
	at := head.Position.Next()
	if _, err := a.logAppend(ctx, v.recs, LogRecord{
		Kind: LogRecordRetireProvider, InstallID: a.installHex, ProviderUID: providerUID, Position: at,
		Generation: a.gen(), TermNonce: nonce,
	}); err != nil {
		return fmt.Errorf("retire Provider: append the retirement: %w", err)
	}
	if err := a.createTombstone(ctx, providerUID, at); err != nil {
		return fmt.Errorf("retire Provider: %w", err)
	}
	if st, _, failed := a.patchFloor(ctx, providerUID, v.floor, v.floor.issued, at); failed && st.Held {
		return fmt.Errorf("retire Provider: raise the floor record: %s", st.Message)
	}
	return nil
}

// ErrFloorUnavailable is returned by DrawFloor and CurrentFloor when no
// fencing floor can be drawn or checked now (the Provider is held, or its
// authority objects do not name a committed epoch).
var ErrFloorUnavailable = errors.New("no fencing floor is available")

// DrawFloor returns the fencing floor of a new fencing-mode enrolment record
// of providerUID: the epoch counter committed on the Lease in the manager's
// current term, read uncached (evaluating, and so acquiring an epoch first
// for a Provider this term has none for yet). It fails closed
// (ErrFloorUnavailable) while the Provider is held or the Lease does not
// carry this term's epoch.
func (a *Authority) DrawFloor(ctx context.Context, providerUID string) (uint64, error) {
	st := a.Evaluate(ctx, providerUID)
	if st.Held {
		return 0, fmt.Errorf("%w: the Provider is held (%s)", ErrFloorUnavailable, st.Reason)
	}
	if a.hook != nil {
		_ = a.hook(hookDrawFloorRead)
	}
	lease, err := a.obj.readLease(ctx, providerUID)
	if err != nil {
		return 0, fmt.Errorf("%w: %w", ErrFloorUnavailable, err)
	}
	if (!lease.hasEpoch || lease.epoch != st.Epoch.Counter || lease.nonce != st.TermNonce) && !mutationOff(guardFloorDrawCommitted) {
		return 0, fmt.Errorf("%w: the Lease no longer carries this term's epoch for the Provider", ErrFloorUnavailable)
	}
	if st.Epoch.Counter == 0 {
		return 0, fmt.Errorf("%w: no committed epoch", ErrFloorUnavailable)
	}
	return st.Epoch.Counter, nil
}

// CurrentFloor returns the highest counter committed or reserved for
// providerUID: the higher of the floor record's issued counter and the
// Lease's epoch, both read uncached. A fencing-mode record whose floor is
// below it was drawn before a newer term reserved or committed an epoch, and
// is drawn again before it is approved. It fails closed when either object
// is missing or names no epoch.
func (a *Authority) CurrentFloor(ctx context.Context, providerUID string) (uint64, error) {
	lease, err := a.obj.readLease(ctx, providerUID)
	if err != nil {
		return 0, fmt.Errorf("%w: %w", ErrFloorUnavailable, err)
	}
	floor, err := a.obj.readFloor(ctx, providerUID)
	if err != nil {
		return 0, fmt.Errorf("%w: %w", ErrFloorUnavailable, err)
	}
	if !floor.exists || !lease.hasEpoch || lease.epoch == 0 {
		return 0, fmt.Errorf("%w: the Provider's floor record or committed epoch is missing", ErrFloorUnavailable)
	}
	return max(floor.issued, lease.epoch), nil
}
