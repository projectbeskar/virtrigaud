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

package clockfloor

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
)

// The corroborated rules of a Floor (Config.Corroborated): see the package
// documentation, "Corroborated rules".

// openCorroborated is Open under the corroborated rules, after the checks
// both rule sets share (time namespace, boot_id, wall clock in range).
func openCorroborated(ctx context.Context, cfg Config, bootID string, wall time.Time) (*Floor, error) {
	raw, err := cfg.Raw.RawTime()
	if err != nil {
		return nil, fmt.Errorf("open clock floor: %w", err)
	}
	cur := State{Corroborated: true, BootID: bootID, AnchorRaw: raw, AnchorWall: wall, RefillRaw: raw}
	var saved time.Time
	persisted, err := cfg.Store.Load(ctx)
	switch {
	case errors.Is(err, ErrNotFound):
		if !cfg.FirstUse {
			return nil, fmt.Errorf("open clock floor: %w", ErrFloorMissing)
		}
	case err != nil:
		return nil, fmt.Errorf("open clock floor: load: %w", err)
	default:
		if verr := persisted.validate(); verr != nil {
			return nil, fmt.Errorf("open clock floor: %w: %w", ErrCorrupt, verr)
		}
		saved = persisted.Floor
		switch {
		case !persisted.Corroborated:
			// A floor kept under the own-clock rules: it is the set floor,
			// anchored in this boot with no budget and no credit for the
			// time before (its boot-time reading is on another clock). It
			// still protects verification, but no corroboration has caught
			// it up: the host's attestation rule treats it as unset until a
			// committed catch-up clears the mark.
			f := ceilMs(persisted.Floor)
			cur.Set, cur.Floor, cur.AnchorFloor = true, f, f
			cur.Uncorroborated = !guard.Off(guard.ClockMigratedUncorroborated)
		case persisted.BootID == bootID:
			// The agent restarted in the same boot: the anchor, the budget
			// and the last corroboration carry on as they were.
			if raw < persisted.AnchorRaw || raw < persisted.RefillRaw || raw < persisted.CorrRaw {
				return nil, fmt.Errorf("open clock floor: raw clock: %w", ErrBootTimeRegressed)
			}
			cur = persisted
			cur.Drained = false
		default:
			// Another boot: the anchor is the saved floor at the raw clock
			// now; the downtime earns neither floor nor budget, and no
			// corroboration of the earlier boot counts in this one.
			cur.Set, cur.Floor, cur.AnchorFloor = persisted.Set, persisted.Floor, persisted.Floor
			cur.Budget, cur.Alarms = persisted.Budget, persisted.Alarms
			cur.Uncorroborated, cur.Seq = persisted.Uncorroborated, persisted.Seq
			if guard.Off(guard.ClockNoDowntimeCredit) {
				// The mutant anchors at the start of the boot, crediting the
				// raw time before the agent opened the floor.
				cur.AnchorRaw, cur.RefillRaw = 0, 0
			}
		}
	}
	if cur.effective(raw).After(maxFloor) {
		return nil, fmt.Errorf("open clock floor: %w", ErrClockOutOfRange)
	}
	return &Floor{cfg: cfg, bootID: bootID, cur: cur, saved: saved, lastSaveRaw: raw, savedAlarms: cur.Alarms}, nil
}

// ceilMs rounds t up to whole Unix milliseconds.
func ceilMs(t time.Time) time.Time {
	if c := truncMs(t); c.Before(t) {
		return c.Add(time.Millisecond)
	}
	return t
}

// readCorroboratedLocked reads the raw and wall clocks. It fails the Floor
// (sticky) when the raw clock cannot be read or regressed below a reading the
// state holds, or a reading or the effective floor is out of range. f.mu is
// held.
func (f *Floor) readCorroboratedLocked() (raw time.Duration, wall time.Time, ok bool) {
	wall = f.cfg.Wall.Now().UTC()
	raw, err := f.cfg.Raw.RawTime()
	switch {
	case err != nil:
		f.cur.Alarms |= AlarmSourceUnavailable
		f.failed = fmt.Errorf("read raw clock: %w", err)
		return 0, wall, false
	case raw < f.cur.AnchorRaw || raw < f.cur.RefillRaw || raw < f.cur.CorrRaw:
		f.failed = fmt.Errorf("read raw clock: %w", ErrBootTimeRegressed)
		return 0, wall, false
	case wall.After(maxFloor):
		f.failed = fmt.Errorf("read wall clock: %w", ErrClockOutOfRange)
		return 0, wall, false
	case f.cur.effective(raw).After(maxFloor):
		f.failed = fmt.Errorf("raw clock credit: %w", ErrClockOutOfRange)
		return 0, wall, false
	}
	return raw, wall, true
}

// tickLocked is the periodic step of the corroborated rules: it refills the
// budget, keeps the effective floor as the floor the next boot starts from,
// and raises or clears the overdue alarm and raises the rate divergence
// alarm. It never moves the anchor (the floor never loses credit to
// rounding) and never raises the floor from the wall clock. f.mu is held.
func (f *Floor) tickLocked(raw time.Duration, wall time.Time) {
	c := &f.cur
	if c.Set {
		c.Budget, c.RefillRaw = c.budget(raw), raw
		c.Floor = c.effective(raw)
		if guard.Off(guard.ClockFloorTickNoRebase) {
			// The mutant re-anchors at whole seconds every tick, losing the
			// remainder each time.
			fl := c.Floor.Truncate(time.Second)
			c.AnchorFloor, c.AnchorRaw, c.Floor = fl, raw, fl
		}
		if guard.Off(guard.ClockFloorNoWallRaise) && wall.After(c.Floor) {
			// The mutant raises the floor from the wall clock.
			w := truncMs(wall)
			c.AnchorFloor, c.AnchorRaw, c.Floor = w, raw, w
		}
	}
	if !guard.Off(guard.ClockCorroborationOverdue) {
		// Measured from the last corroboration in this boot, or from the
		// boot's start (raw time counts from it).
		if raw-c.CorrRaw > CorroborationOverdueAfter {
			c.Alarms |= AlarmCorroborationOverdue
		} else {
			c.Alarms &^= AlarmCorroborationOverdue
		}
	}
	dRaw := raw - c.AnchorRaw
	drift := wall.Sub(c.AnchorWall) - dRaw
	if drift < 0 {
		drift = -drift
	}
	if drift > dRaw/RateDivergenceDenominator+RateDivergenceSlack {
		c.Alarms |= AlarmRateDivergence
	}
}

// nowCorroborated is Now under the corroborated rules: max(wall, F_eff), or
// the zero time when the Floor has failed or is ahead.
func (f *Floor) nowCorroborated() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failed != nil {
		return time.Time{}
	}
	raw, wall, ok := f.readCorroboratedLocked()
	if !ok {
		return time.Time{}
	}
	if guard.Off(guard.ClockFloorVerifyAtFeff) {
		return wall
	}
	fl := f.cur.effective(raw)
	if ahead, _ := f.aheadLocked(fl, wall); ahead {
		return time.Time{}
	}
	if wall.After(fl) {
		return wall
	}
	return fl
}

// statusCorroborated is Status under the corroborated rules.
func (f *Floor) statusCorroborated() Status {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failed != nil {
		return Status{State: StateFailed, Err: f.failed, Corroborated: true, Alarms: f.cur.Alarms}
	}
	raw, wall, ok := f.readCorroboratedLocked()
	if !ok {
		return Status{State: StateFailed, Err: f.failed, Corroborated: true, Alarms: f.cur.Alarms}
	}
	fl := f.cur.effective(raw)
	st := Status{State: StateOK, Floor: fl, Wall: wall, Corroborated: true, Set: f.cur.Set, Alarms: f.cur.Alarms,
		StaleSaves: f.staleSaves}
	if ahead, lead := f.aheadLocked(fl, wall); ahead {
		st.State, st.Ahead = StateClockFloorAhead, lead
	}
	return st
}

// observeCorroborated is observe under the corroborated rules: the tick, and
// a save when forced, when PersistInterval of raw time passed since the last
// one, or when the alarm set changed. While a catch-up is in progress the
// tick does not run and only a forced save is made (of the state before the
// catch-up). f.saveMu is held.
func (f *Floor) observeCorroborated(ctx context.Context, force, drained bool) error {
	f.mu.Lock()
	if f.failed != nil {
		err := f.failed
		f.mu.Unlock()
		return err
	}
	raw, wall, ok := f.readCorroboratedLocked()
	if !ok {
		err := f.failed
		f.mu.Unlock()
		return err
	}
	if f.catching && !force {
		f.mu.Unlock()
		return nil
	}
	if !f.catching {
		f.tickLocked(raw, wall)
	}
	if !f.persisting && !guard.Off(guard.ClockFloorReadOnlyOpen) {
		f.mu.Unlock()
		return nil
	}
	if !force && raw-f.lastSaveRaw < f.cfg.PersistInterval && f.cur.Alarms == f.savedAlarms {
		f.mu.Unlock()
		return nil
	}
	next := f.cur
	next.Drained = drained
	f.mu.Unlock()

	err := f.cfg.Store.Save(ctx, next) // without f.mu: Now keeps answering
	f.mu.Lock()
	defer f.mu.Unlock()
	if errors.Is(err, ErrStoreLost) {
		f.persisting = false
		return fmt.Errorf("save clock floor: %w", err)
	}
	if errors.Is(err, ErrStaleSnapshot) && !guard.Off(guard.ClockFloorStaleSaveBenign) {
		// A catch-up committed after this save took its snapshot: the
		// stored record is the catch-up's, newer than the snapshot, and is
		// kept. Nothing failed; the next save writes the current state. The
		// refusals in a row are counted (Status.StaleSaves) so that saves
		// skipped over and over after an ambiguous commit show.
		if f.staleSaves < math.MaxInt {
			f.staleSaves++
		}
		return nil
	}
	if err != nil {
		f.failed = fmt.Errorf("save clock floor: %w", err)
		return f.failed
	}
	f.saved, f.lastSaveRaw, f.savedAlarms = next.Floor, raw, next.Alarms
	f.staleSaves = 0
	return nil
}

// Stamp is the raw and wall clocks at a challenge's issue, which a
// corroboration bound to that challenge is checked against.
type Stamp struct {
	// Raw is CLOCK_MONOTONIC_RAW at the issue.
	Raw time.Duration
	// Wall is the wall clock at the issue.
	Wall time.Time
	// OK is false when the raw clock could not be read (or the Floor does
	// not follow the corroborated rules): such a challenge never
	// corroborates.
	OK bool
}

// Stamp reads the clocks for a challenge being issued.
func (f *Floor) Stamp() Stamp {
	if !f.cfg.Corroborated {
		return Stamp{}
	}
	wall := f.cfg.Wall.Now().UTC()
	raw, err := f.cfg.Raw.RawTime()
	return Stamp{Raw: raw, Wall: wall, OK: err == nil}
}

// Alarms returns the raised clock alarms (none under the own-clock rules).
func (f *Floor) Alarms() Alarms { return f.Status().Alarms }

// Corroboration is what a catch-up found.
type Corroboration string

// The corroboration outcomes.
const (
	// Corroborated: the challenge was fresh and issued_at agreed; the floor
	// caught up as far as the budget allowed.
	Corroborated Corroboration = "corroborated"
	// CorroborationStale: the challenge was older than
	// CorroborationEpsilon of raw time (AlarmChallengeStale).
	CorroborationStale Corroboration = "stale"
	// CorroborationDisagreed: issued_at disagreed (AlarmDisagreement).
	CorroborationDisagreed Corroboration = "disagreed"
	// CorroborationSourceUnavailable: the challenge's raw clock reading
	// failed (AlarmSourceUnavailable).
	CorroborationSourceUnavailable Corroboration = "source_unavailable"
	// CorroborationReset: a clock-floor reset (BeginReset) set the floor
	// to the reset floor.
	CorroborationReset Corroboration = "reset"
)

// CatchUpResult describes a catch-up plan.
type CatchUpResult struct {
	// Outcome is what the corroboration found.
	Outcome Corroboration
	// WasSet and Set report whether the floor was set before the catch-up
	// and is after it.
	WasSet, Set bool
	// Floor is the floor after the catch-up (zero when not set).
	Floor time.Time
	// Raised is how far the catch-up raised the floor (from the zero time
	// for the first one, which is not budget-bounded).
	Raised time.Duration
	// Lag is how far the floor lags the wall clock after the catch-up.
	Lag time.Duration
	// Alarms is the alarm set after the catch-up.
	Alarms Alarms
	// Uncorroborated reports that the floor after the catch-up has never
	// been caught up by a corroboration (a floor carried over from the
	// own-clock rules that this catch-up did not corroborate).
	Uncorroborated bool
	// Before is the effective floor before the plan (a reset's floor
	// before; zero when not set).
	Before time.Time
}

// CatchUpPlan is a catch-up computed and not applied. Exactly one of Commit,
// NoteAlarms and Abort ends it (later calls do nothing); until then no other
// catch-up starts and the periodic tick does not run.
type CatchUpPlan struct {
	f    *Floor
	next State
	// reset marks a clock-floor reset (BeginReset): the only plan that may
	// lower the floor.
	reset bool
	// baseSeq is the catch-up sequence of the state the plan started from.
	baseSeq uint64
	raw     time.Duration
	res     CatchUpResult
	done    bool
}

// BeginCatchUp computes the catch-up of a corroboration whose challenge was
// stamped at and whose grant was issued at issuedAt, without applying it:
//
//   - a challenge whose raw clock reading failed corroborates nothing
//     (AlarmSourceUnavailable);
//   - a challenge older than CorroborationEpsilon of raw time corroborates
//     nothing (AlarmChallengeStale);
//   - issuedAt must lie in [at.Wall − ε, at.Wall + raw since the challenge +
//     ε] and agree with the wall clock within ε, else nothing
//     (AlarmDisagreement);
//   - otherwise the target is min(wall, issuedAt + ε): an unset floor is set
//     to it, whatever the budget; a set floor rises towards it by at most the
//     budget, which pays for the rise; the alarms a fresh, agreeing catch-up
//     clears are cleared, and AlarmFloorLag is raised when the floor still
//     lags the wall clock by more than ε.
//
// It fails on a Floor that does not follow the corroborated rules
// (ErrNotCorroborated), has failed (ErrFloorFailed), or has a catch-up in
// progress (ErrCatchUpBusy).
func (f *Floor) BeginCatchUp(at Stamp, issuedAt time.Time) (*CatchUpPlan, error) {
	if !f.cfg.Corroborated {
		return nil, ErrNotCorroborated
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case f.failed != nil:
		return nil, fmt.Errorf("%w: %w", ErrFloorFailed, f.failed)
	case f.catching:
		return nil, ErrCatchUpBusy
	}
	raw, wall, ok := f.readCorroboratedLocked()
	if !ok {
		return nil, fmt.Errorf("%w: %w", ErrFloorFailed, f.failed)
	}
	next := f.cur
	res := CatchUpResult{WasSet: next.Set}
	const eps = CorroborationEpsilon
	switch {
	case !at.OK:
		res.Outcome = CorroborationSourceUnavailable
		next.Alarms |= AlarmSourceUnavailable
	case (raw < at.Raw || raw-at.Raw > eps) && !guard.Off(guard.ClockCatchUpFresh):
		res.Outcome = CorroborationStale
		next.Alarms |= AlarmChallengeStale
	case !agrees(issuedAt, at, raw, wall) && !guard.Off(guard.ClockCatchUpAgree):
		res.Outcome = CorroborationDisagreed
		next.Alarms |= AlarmDisagreement
	default:
		res.Outcome = Corroborated
		res.Raised = catchUp(&next, raw, wall, issuedAt)
		next.Alarms &^= clearedByCatchUp
		if lag := wall.Sub(next.Floor); lag > eps {
			next.Alarms |= AlarmFloorLag
			res.Lag = lag
		} else if lag > 0 {
			res.Lag = lag
		}
	}
	res.Set, res.Floor, res.Alarms, res.Uncorroborated = next.Set, next.Floor, next.Alarms, next.Uncorroborated
	f.catching = true
	return &CatchUpPlan{f: f, next: next, baseSeq: f.cur.Seq, raw: raw, res: res}, nil
}

// agrees reports whether issuedAt agrees with the challenge stamped at and
// with the wall clock wall at raw time raw.
func agrees(issuedAt time.Time, at Stamp, raw time.Duration, wall time.Time) bool {
	const eps = CorroborationEpsilon
	if issuedAt.IsZero() || issuedAt.Before(at.Wall.Add(-eps)) || issuedAt.After(at.Wall.Add(raw-at.Raw+eps)) {
		return false
	}
	d := wall.Sub(issuedAt)
	return d <= eps && d >= -eps
}

// catchUp applies a fresh, agreeing corroboration at raw time raw and wall
// clock wall to s and returns how far it raised the floor.
func catchUp(s *State, raw time.Duration, wall, issuedAt time.Time) time.Duration {
	s.CorrRaw = raw
	target := issuedAt.Add(CorroborationEpsilon)
	if wall.Before(target) {
		target = wall
	}
	target = truncMs(target)
	if !s.Set {
		// The first catch-up has no reference: it sets the floor and spends
		// nothing; the budget starts to refill from now.
		s.Set, s.Floor, s.AnchorFloor, s.AnchorRaw, s.AnchorWall = true, target, target, raw, wall
		s.Budget, s.RefillRaw = 0, raw
		return target.Sub(time.Time{})
	}
	fl, b := s.effective(raw), s.budget(raw)
	s.Floor, s.Budget, s.RefillRaw = fl, b, raw
	if s.Uncorroborated {
		// A floor carried over from the own-clock rules is caught up like an
		// unset one, never lowered: its first corroboration sets the reference.
		s.Uncorroborated = false
		if !target.After(fl) {
			return 0
		}
		s.Floor, s.AnchorFloor, s.AnchorRaw, s.AnchorWall = target, target, raw, wall
		return target.Sub(fl)
	}
	if !target.After(fl) {
		return 0
	}
	amt := target.Sub(fl)
	if amt > b && !guard.Off(guard.ClockCatchUpBudget) {
		amt = b
	}
	s.Budget = max(b-amt, 0)
	nf := fl.Add(amt)
	s.Floor, s.AnchorFloor, s.AnchorRaw, s.AnchorWall = nf, nf, raw, wall
	return amt
}

// Result describes the plan.
func (p *CatchUpPlan) Result() CatchUpResult { return p.res }

// Corroborated reports whether the corroboration was fresh and agreeing.
func (p *CatchUpPlan) Corroborated() bool { return p.res.Outcome == Corroborated }

// BeginReset computes the clock-floor reset of an applied RESET grant to
// resetFloor, without applying it (the RESET grant's caller has verified it
// and checked resetFloor against the wall clock): the uptime earned since
// the last tick is first credited to the catch-up budget, then the floor is
// anchored at resetFloor (whole milliseconds) at the raw clock now, set and
// corroborated; the alarms stay (a reset clears nothing). The plan's Merge
// may lower the stored floor, which no other plan does. It fails as
// BeginCatchUp does.
func (f *Floor) BeginReset(resetFloor time.Time) (*CatchUpPlan, error) {
	if !f.cfg.Corroborated {
		return nil, ErrNotCorroborated
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case f.failed != nil:
		return nil, fmt.Errorf("%w: %w", ErrFloorFailed, f.failed)
	case f.catching:
		return nil, ErrCatchUpBusy
	}
	raw, wall, ok := f.readCorroboratedLocked()
	if !ok {
		return nil, fmt.Errorf("%w: %w", ErrFloorFailed, f.failed)
	}
	if !inRange(resetFloor) {
		return nil, fmt.Errorf("reset the clock floor: %w", ErrClockOutOfRange)
	}
	next := f.cur
	res := CatchUpResult{Outcome: CorroborationReset, WasSet: next.Set, Before: next.effective(raw)}
	if next.Set {
		if !guard.Off(guard.ClockResetCreditsUptime) {
			next.Budget = next.budget(raw)
		}
		next.RefillRaw = raw
	} else {
		next.Budget, next.RefillRaw = 0, raw
	}
	rf := truncMs(resetFloor)
	next.Set, next.Uncorroborated = true, false
	next.Floor, next.AnchorFloor, next.AnchorRaw, next.AnchorWall = rf, rf, raw, wall
	res.Set, res.Floor, res.Alarms = true, rf, next.Alarms
	if lag := wall.Sub(rf); lag > 0 {
		res.Lag = lag
	}
	f.catching = true
	return &CatchUpPlan{f: f, next: next, reset: true, baseSeq: f.cur.Seq, raw: raw, res: res}, nil
}

// ErrSeqExhausted is returned by CatchUpPlan.Merge when the catch-up
// sequence is at its largest value and cannot be raised.
var ErrSeqExhausted = errors.New("clock floor catch-up sequence exhausted")

// Merge returns the encoded floor record the plan commits, given the record
// stored now (nil for none), for use inside the transaction that commits the
// grant the catch-up belongs to: the plan's floor, kept at or above the
// stored one, so the stored floor never goes down.
//
// The record's catch-up sequence is one above both the plan's base and the
// stored record's, so a periodic save taken before this catch-up is
// recognised as stale (CheckReplace). The plan's Result reports the floor as
// merged.
//
// A sequence that cannot be raised (the plan's base or the stored record's
// at the largest value) fails closed: the plan is aborted and an error
// returned, never a wrapped sequence a stale save could then pass.
func (p *CatchUpPlan) Merge(stored []byte) ([]byte, error) {
	if p.baseSeq == math.MaxUint64 && !guard.Off(guard.ClockMergeSeqOverflow) {
		p.Abort()
		return nil, ErrSeqExhausted
	}
	p.next.Seq = p.baseSeq + 1
	if stored != nil {
		var old State
		if err := old.UnmarshalBinary(stored); err != nil {
			return nil, fmt.Errorf("stored clock floor: %w", err)
		}
		if !guard.Off(guard.ClockMergeNeverLower) && !p.reset {
			if old.Floor.After(p.next.Floor) && p.next.Set {
				p.next.Floor = old.Floor
			}
			if old.Floor.After(p.next.Floor) {
				return nil, errors.New("clock floor below the stored floor")
			}
		}
		if old.Corroborated && old.Seq >= p.next.Seq {
			if old.Seq == math.MaxUint64 && !guard.Off(guard.ClockMergeSeqOverflow) {
				p.Abort()
				return nil, ErrSeqExhausted
			}
			p.next.Seq = old.Seq + 1
		}
	}
	p.res.Floor = p.next.Floor
	return p.next.MarshalBinary()
}

// Commit applies the plan after the transaction that wrote Merge's record
// committed: the floor, its anchor, the budget, the corroboration and the
// alarms are the plan's.
func (p *CatchUpPlan) Commit() {
	p.end(func(f *Floor) {
		f.cur = p.next
		f.saved, f.lastSaveRaw, f.savedAlarms = p.next.Floor, p.raw, p.next.Alarms
		f.staleSaves = 0
	})
}

// NoteAlarms keeps only the plan's alarm set (a corroboration that did not
// corroborate, of a grant that was verified and otherwise applied): nothing
// else changes. The alarms are saved with the next save.
func (p *CatchUpPlan) NoteAlarms() {
	p.end(func(f *Floor) { f.cur.Alarms = p.next.Alarms })
}

// Abort ends the plan with nothing changed.
func (p *CatchUpPlan) Abort() { p.end(nil) }

// end ends the plan once, applying apply under the Floor's lock.
func (p *CatchUpPlan) end(apply func(*Floor)) {
	if p == nil || p.done {
		return
	}
	p.done = true
	f := p.f
	f.mu.Lock()
	defer f.mu.Unlock()
	if apply != nil && f.failed == nil {
		apply(f)
	}
	f.catching = false
}
