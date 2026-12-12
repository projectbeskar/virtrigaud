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

package clockfloor_test

import (
	"context"
	"errors"
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/projectbeskar/virtrigaud/internal/agent/clockfloor"
)

// The corroborated rules (Config.Corroborated), driven with exact clocks:
// raw is CLOCK_MONOTONIC_RAW, true is the true time, and the host's wall
// clock is true time plus off.

// rawClocks is the wall clock, CLOCK_MONOTONIC_RAW and boot_id of a test
// host under the corroborated rules.
type rawClocks struct {
	truth  time.Time
	off    time.Duration
	raw    time.Duration
	rawErr error
	bootID string
}

func (c *rawClocks) Now() time.Time                  { return c.truth.Add(c.off) }
func (c *rawClocks) RawTime() (time.Duration, error) { return c.raw, c.rawErr }
func (c *rawClocks) BootID() (string, error)         { return c.bootID, nil }
func (c *rawClocks) BootTime() (time.Duration, error) {
	return 0, errors.New("not read under the corroborated rules")
}

// advance moves true time and the raw clock by d (uptime).
func (c *rawClocks) advance(d time.Duration) { c.truth, c.raw = c.truth.Add(d), c.raw+d }

// down is downtime d and a new boot: true time moves, the raw clock restarts.
func (c *rawClocks) down(d time.Duration, id string) {
	c.truth, c.raw, c.bootID = c.truth.Add(d), 2*time.Second, id
}

func newRawClocks() *rawClocks { return &rawClocks{truth: t0, raw: time.Hour, bootID: "boot-a"} }

func corrCfg(c *rawClocks, s clockfloor.Store) clockfloor.Config {
	return clockfloor.Config{Store: s, Wall: c, Boot: c, BootID: c, Raw: c, FirstUse: true, Corroborated: true,
		TimeNS: noTimeNS{}}
}

type noTimeNS struct{}

func (noTimeNS) CheckTimeNamespace() error { return nil }

func openCorr(t testing.TB, c *rawClocks, s clockfloor.Store) *clockfloor.Floor {
	t.Helper()
	f, err := clockfloor.Open(context.Background(), corrCfg(c, s))
	require.NoError(t, err)
	require.NoError(t, f.StartPersisting(context.Background()))
	return f
}

// corroborate runs a catch-up for a challenge stamped now and a grant
// issued now by a manager whose clock is off by mgr, and commits it as the
// grant's transaction would (Merge over the stored record, then Commit).
func corroborate(t testing.TB, f *clockfloor.Floor, s *clockfloor.MemStore, c *rawClocks, mgr time.Duration) clockfloor.CatchUpResult {
	t.Helper()
	at := f.Stamp()
	return commitPlan(t, f, s, at, c.truth.Add(mgr))
}

func commitPlan(t testing.TB, f *clockfloor.Floor, s *clockfloor.MemStore, at clockfloor.Stamp, issued time.Time) clockfloor.CatchUpResult {
	t.Helper()
	p, err := f.BeginCatchUp(at, issued)
	require.NoError(t, err)
	rec, err := p.Merge(s.Raw())
	require.NoError(t, err)
	s.SetRaw(rec)
	p.Commit()
	return p.Result()
}

// lag is true time minus the effective floor.
func lag(f *clockfloor.Floor, c *rawClocks) time.Duration { return c.truth.Sub(f.Status().Floor) }

// TestCorroborated_UnsetUntilCorroborated: a new enrolment's floor is unset
// (grants verify at the wall clock); the first fresh, agreeing catch-up sets
// it, whatever the budget.
func TestCorroborated_UnsetUntilCorroborated(t *testing.T) {
	c, s := newRawClocks(), &clockfloor.MemStore{}
	f := openCorr(t, c, s)
	st := f.Status()
	assert.True(t, st.Corroborated)
	assert.False(t, st.Set)
	assert.True(t, st.Floor.IsZero())
	assert.Equal(t, c.Now(), f.Now(), "unset: verification at the wall clock")

	c.advance(10 * time.Minute)
	require.NoError(t, f.Observe(context.Background()))
	assert.False(t, f.Status().Set, "the tick sets nothing")

	res := corroborate(t, f, s, c, 0)
	assert.Equal(t, clockfloor.Corroborated, res.Outcome)
	assert.False(t, res.WasSet)
	assert.True(t, res.Set)
	assert.Equal(t, c.truth, res.Floor, "target min(wall, issued_at + ε) is the wall clock")
	assert.True(t, f.Status().Set)
}

// TestCorroborated_DerateAndNoWallRaise: the floor advances with raw time
// less 500 ppm, and a wall clock that jumps forward does not raise it.
func TestCorroborated_DerateAndNoWallRaise(t *testing.T) {
	c, s := newRawClocks(), &clockfloor.MemStore{}
	f := openCorr(t, c, s)
	corroborate(t, f, s, c, 0)
	start := f.Status().Floor
	c.advance(24 * time.Hour)
	require.NoError(t, f.Observe(context.Background()))
	assert.Equal(t, start.Add(24*time.Hour-43200*time.Millisecond), f.Status().Floor, "a day credits 86,356.8 s")

	c.off = time.Hour // the wall clock jumps forward
	for range 10 {
		c.advance(time.Minute)
		require.NoError(t, f.Observe(context.Background()))
	}
	assert.Less(t, f.Status().Floor.Sub(c.truth), time.Duration(0), "the wall clock never raises the floor")
	assert.Equal(t, c.Now(), f.Now(), "the wall clock is ahead: verification at it")
}

// TestCorroborated_VerifyAtEffectiveFloor: a wall clock rolled back within a
// boot does not lower the verification time below the effective floor.
func TestCorroborated_VerifyAtEffectiveFloor(t *testing.T) {
	c, s := newRawClocks(), &clockfloor.MemStore{}
	f := openCorr(t, c, s)
	corroborate(t, f, s, c, 0)
	c.advance(2 * time.Hour)
	fl := f.Status().Floor
	c.off = -2 * time.Minute
	assert.Equal(t, fl, f.Now(), "verification at the effective floor, above the rolled-back wall clock")
	c.off = -3 * time.Hour
	assert.True(t, f.Now().IsZero(), "a floor ahead beyond MaxAhead refuses every grant")
	assert.Equal(t, clockfloor.StateClockFloorAhead, f.Status().State)
}

// TestCorroborated_NoCreditLostToTicks: the tick never re-bases the anchor,
// so sub-second and minute ticks lose nothing beyond the derate.
func TestCorroborated_NoCreditLostToTicks(t *testing.T) {
	c, s := newRawClocks(), &clockfloor.MemStore{}
	f := openCorr(t, c, s)
	corroborate(t, f, s, c, 0)
	l0 := lag(f, c)
	for range 600 {
		c.advance(150 * time.Millisecond)
		require.NoError(t, f.Observe(context.Background()))
	}
	assert.LessOrEqual(t, lag(f, c)-l0, 100*time.Millisecond, "600 ticks of 150 ms")
	l1 := lag(f, c)
	for range 1440 {
		c.advance(time.Minute)
		require.NoError(t, f.Observe(context.Background()))
	}
	assert.LessOrEqual(t, lag(f, c)-l1, 44*time.Second, "a day of minute ticks loses only the derate")
}

// TestCorroborated_TimeSyncBoundsDerateLag: an hourly corroboration keeps the
// lag of an attested host within a few seconds over a week.
func TestCorroborated_TimeSyncBoundsDerateLag(t *testing.T) {
	c, s := newRawClocks(), &clockfloor.MemStore{}
	f := openCorr(t, c, s)
	corroborate(t, f, s, c, 0)
	worst := time.Duration(0)
	for range 7 * 24 {
		for range 60 {
			c.advance(time.Minute)
			require.NoError(t, f.Observe(context.Background()))
		}
		worst = max(worst, lag(f, c))
		corroborate(t, f, s, c, 0)
	}
	assert.LessOrEqual(t, worst, 3*time.Second)
	assert.Empty(t, f.Status().Alarms.Words())
}

// TestCorroborated_HeldChallengeNeverCorroborates: a corroboration more than
// ε of raw time after its challenge moves nothing and raises the stale alarm.
func TestCorroborated_HeldChallengeNeverCorroborates(t *testing.T) {
	c, s := newRawClocks(), &clockfloor.MemStore{}
	f := openCorr(t, c, s)
	corroborate(t, f, s, c, 0)
	c.down(2*time.Hour, "boot-b")
	f = openCorr(t, c, s)
	at := f.Stamp()
	c.advance(clockfloor.CorroborationEpsilon + time.Second)
	before := f.Status().Floor
	res := commitPlan(t, f, s, at, c.truth)
	assert.Equal(t, clockfloor.CorroborationStale, res.Outcome)
	assert.Equal(t, before, f.Status().Floor, "a stale corroboration moves nothing")
	assert.Contains(t, f.Status().Alarms.Words(), "clock_challenge_stale")
}

// TestCorroborated_DisagreementNeverCorroborates: an issued_at that disagrees
// with the wall clock, or lies outside the challenge's window, moves nothing.
func TestCorroborated_DisagreementNeverCorroborates(t *testing.T) {
	for name, issued := range map[string]func(c *rawClocks, at clockfloor.Stamp) time.Time{
		"ahead of the wall clock":    func(c *rawClocks, _ clockfloor.Stamp) time.Time { return c.Now().Add(6 * time.Minute) },
		"before the challenge":       func(_ *rawClocks, at clockfloor.Stamp) time.Time { return at.Wall.Add(-6 * time.Minute) },
		"after the challenge window": func(_ *rawClocks, at clockfloor.Stamp) time.Time { return at.Wall.Add(5*time.Minute + time.Second) },
		"zero":                       func(*rawClocks, clockfloor.Stamp) time.Time { return time.Time{} },
	} {
		t.Run(name, func(t *testing.T) {
			c, s := newRawClocks(), &clockfloor.MemStore{}
			f := openCorr(t, c, s)
			at := f.Stamp()
			c.off = 4 * time.Minute // the window of "after" needs the wall clock to agree
			p, err := f.BeginCatchUp(at, issued(c, at))
			require.NoError(t, err)
			assert.Equal(t, clockfloor.CorroborationDisagreed, p.Result().Outcome)
			assert.False(t, p.Result().Set)
			assert.False(t, p.Corroborated())
			p.NoteAlarms()
			assert.False(t, f.Status().Set)
			assert.Equal(t, []string{"clock_disagreement"}, f.Status().Alarms.Words())
		})
	}
}

// TestCorroborated_BudgetBoundsCatchUp: after a reboot the floor lags by the
// downtime; a catch-up raises it by at most the uptime-earned budget, and
// the rest is alarmed as lag. Downtime earns no budget.
func TestCorroborated_BudgetBoundsCatchUp(t *testing.T) {
	c, s := newRawClocks(), &clockfloor.MemStore{}
	f := openCorr(t, c, s)
	corroborate(t, f, s, c, 0)
	c.advance(30 * time.Minute)
	require.NoError(t, f.Observe(context.Background()))
	require.NoError(t, f.Drain(context.Background()))

	c.down(2*time.Hour, "boot-b")
	f = openCorr(t, c, s)
	require.InDelta(t, (2*time.Hour + 900*time.Millisecond).Seconds(), lag(f, c).Seconds(), 1, "the downtime is the lag")
	res := corroborate(t, f, s, c, 0)
	assert.Equal(t, clockfloor.Corroborated, res.Outcome)
	assert.InDelta(t, (30*time.Minute - 900*time.Millisecond).Seconds(), res.Raised.Seconds(), 1, "the budget earned in the first boot")
	assert.Contains(t, f.Status().Alarms.Words(), "clock_floor_lag")
	assert.Greater(t, lag(f, c), time.Hour)

	// An hour of uptime earns an hour of catch-up.
	c.advance(time.Hour)
	res = corroborate(t, f, s, c, 0)
	assert.InDelta(t, (time.Hour - 1800*time.Millisecond).Seconds(), res.Raised.Seconds(), 1)
	assert.Contains(t, f.Status().Alarms.Words(), "clock_floor_lag")
	// Another hour closes the lag.
	c.advance(time.Hour)
	corroborate(t, f, s, c, 0)
	assert.Equal(t, c.truth, f.Status().Floor)
	assert.NotContains(t, f.Status().Alarms.Words(), "clock_floor_lag", "the lag is closed")
}

// TestCorroborated_CorrelatedFaultBoundedByBudget: a host and a manager
// whose clocks are both ten days ahead raise a set floor by at most the
// budget (the correlated-fault residual), never by the fault.
func TestCorroborated_CorrelatedFaultBoundedByBudget(t *testing.T) {
	c, s := newRawClocks(), &clockfloor.MemStore{}
	f := openCorr(t, c, s)
	corroborate(t, f, s, c, 0)
	for range 3 {
		c.advance(time.Hour)
		require.NoError(t, f.Observe(context.Background()))
		require.NoError(t, f.Drain(context.Background()))
		c.down(time.Minute, "boot-"+c.bootID)
		c.off += 10 * 24 * time.Hour
		f = openCorr(t, c, s)
		corroborate(t, f, s, c, 10*24*time.Hour+c.off-10*24*time.Hour)
	}
	assert.Less(t, f.Status().Floor.Sub(c.truth), 3*time.Hour+time.Second, "at most the uptime earned, never the fault")
}

// TestCorroborated_BudgetCapped: the budget never exceeds its cap.
func TestCorroborated_BudgetCapped(t *testing.T) {
	c, s := newRawClocks(), &clockfloor.MemStore{}
	f := openCorr(t, c, s)
	corroborate(t, f, s, c, 0)
	for range 8 * 24 {
		c.advance(time.Hour)
		require.NoError(t, f.Observe(context.Background()))
	}
	require.NoError(t, f.Drain(context.Background()))
	c.down(10*24*time.Hour, "boot-b")
	f = openCorr(t, c, s)
	res := corroborate(t, f, s, c, 0)
	assert.Equal(t, clockfloor.MaxCatchUpBudget, res.Raised)
}

// TestCorroborated_FirstCatchUpUnbounded: the first catch-up has no
// reference and sets the floor where the host and the manager agree (the
// initial-floor residual of this slice).
func TestCorroborated_FirstCatchUpUnbounded(t *testing.T) {
	c, s := newRawClocks(), &clockfloor.MemStore{}
	c.off = 20 * 24 * time.Hour
	f := openCorr(t, c, s)
	res := corroborate(t, f, s, c, c.off)
	assert.Equal(t, c.Now(), res.Floor)
}

// TestCorroborated_OverdueAlarm: three hours of raw time without a
// corroboration raise the overdue alarm from the tick; a catch-up clears it.
func TestCorroborated_OverdueAlarm(t *testing.T) {
	c, s := newRawClocks(), &clockfloor.MemStore{}
	f := openCorr(t, c, s)
	corroborate(t, f, s, c, 0)
	c.advance(clockfloor.CorroborationOverdueAfter)
	require.NoError(t, f.Observe(context.Background()))
	assert.Empty(t, f.Status().Alarms.Words())
	c.advance(time.Second)
	require.NoError(t, f.Observe(context.Background()))
	assert.Equal(t, []string{"clock_corroboration_overdue"}, f.Status().Alarms.Words())
	corroborate(t, f, s, c, 0)
	assert.Empty(t, f.Status().Alarms.Words())

	// Measured from the boot's start when the boot has no corroboration.
	require.NoError(t, f.Drain(context.Background()))
	c.down(time.Minute, "boot-b")
	c.raw = clockfloor.CorroborationOverdueAfter + time.Second
	f = openCorr(t, c, s)
	require.NoError(t, f.Observe(context.Background()))
	assert.Contains(t, f.Status().Alarms.Words(), "clock_corroboration_overdue")
}

// TestCorroborated_RateDivergenceAlarm: a wall clock stepped away from the raw
// clock raises the rate alarm, which a stale corroboration does not clear.
func TestCorroborated_RateDivergenceAlarm(t *testing.T) {
	c, s := newRawClocks(), &clockfloor.MemStore{}
	f := openCorr(t, c, s)
	corroborate(t, f, s, c, 0)
	c.advance(time.Hour)
	require.NoError(t, f.Observe(context.Background()))
	assert.Empty(t, f.Status().Alarms.Words())
	c.off = 2*time.Minute + 4*time.Second
	require.NoError(t, f.Observe(context.Background()))
	assert.Equal(t, []string{"clock_rate_divergence"}, f.Status().Alarms.Words())
}

// TestCorroborated_AlarmsAreASet: a wall clock step after four hours without
// a corroboration shows both the overdue and the rate alarm (one does not
// mask the other); they survive a restart; a fresh, agreeing catch-up clears
// both, and a raw clock failure is never cleared by one.
func TestCorroborated_AlarmsAreASet(t *testing.T) {
	c, s := newRawClocks(), &clockfloor.MemStore{}
	f := openCorr(t, c, s)
	corroborate(t, f, s, c, 0)
	c.advance(4 * time.Hour)
	c.off = 2 * time.Hour
	require.NoError(t, f.Observe(context.Background()))
	want := []string{"clock_corroboration_overdue", "clock_rate_divergence"}
	assert.Equal(t, want, f.Status().Alarms.Words())
	g := openCorr(t, c, s) // a restart in the same boot: saved with the alarm change
	assert.Equal(t, want, g.Status().Alarms.Words())
	c.off = 0
	corroborate(t, g, s, c, 0)
	assert.Empty(t, g.Status().Alarms.Words())
}

// TestCorroborated_RestartAndReboot: a restart in the same boot keeps the
// anchor (no credit lost); a reboot anchors at the saved floor and earns
// nothing for the downtime; a raw clock below the saved anchor in the same
// boot refuses the open.
func TestCorroborated_RestartAndReboot(t *testing.T) {
	c, s := newRawClocks(), &clockfloor.MemStore{}
	f := openCorr(t, c, s)
	corroborate(t, f, s, c, 0)
	c.advance(10 * time.Minute)
	want := f.Status().Floor
	g := openCorr(t, c, s) // a restart: the record was saved at the catch-up
	assert.Equal(t, want, g.Status().Floor)

	require.NoError(t, g.Drain(context.Background()))
	saved := g.Status().Floor
	c.down(time.Hour, "boot-b")
	h := openCorr(t, c, s)
	assert.Equal(t, saved, h.Status().Floor, "anchored at the saved floor")

	c.raw = time.Second
	_, err := clockfloor.Open(context.Background(), corrCfg(c, s))
	require.ErrorIs(t, err, clockfloor.ErrBootTimeRegressed)
}

// TestCorroborated_PlanEnds: an aborted plan changes nothing, NoteAlarms
// keeps only the alarms, a second plan waits for the first, and Merge never
// writes a floor below the stored one.
func TestCorroborated_PlanEnds(t *testing.T) {
	c, s := newRawClocks(), &clockfloor.MemStore{}
	f := openCorr(t, c, s)
	p, err := f.BeginCatchUp(f.Stamp(), c.truth)
	require.NoError(t, err)
	require.True(t, p.Corroborated())
	_, err = f.BeginCatchUp(f.Stamp(), c.truth)
	require.ErrorIs(t, err, clockfloor.ErrCatchUpBusy)
	p.Abort()
	p.Commit() // after Abort: nothing
	assert.False(t, f.Status().Set, "an aborted catch-up sets nothing")

	corroborate(t, f, s, c, 0)
	stored := s.Raw()
	c.advance(time.Minute)
	p, err = f.BeginCatchUp(f.Stamp(), c.truth)
	require.NoError(t, err)
	var high clockfloor.State
	require.NoError(t, high.UnmarshalBinary(stored))
	high.Floor = high.Floor.Add(time.Hour)
	b, err := high.MarshalBinary()
	require.NoError(t, err)
	rec, err := p.Merge(b)
	require.NoError(t, err)
	var got clockfloor.State
	require.NoError(t, got.UnmarshalBinary(rec))
	assert.Equal(t, high.Floor, got.Floor, "never below the stored floor")
	p.Abort()

	// Observe does not tick while a plan is open.
	p, err = f.BeginCatchUp(f.Stamp(), c.truth)
	require.NoError(t, err)
	c.advance(4 * time.Hour)
	require.NoError(t, f.Observe(context.Background()))
	assert.Empty(t, f.Status().Alarms.Words())
	p.Abort()
	require.NoError(t, f.Observe(context.Background()))
	assert.Equal(t, []string{"clock_corroboration_overdue"}, f.Status().Alarms.Words())
}

// TestCorroborated_SourceFailures: a challenge whose raw reading failed never
// corroborates; a raw clock that fails fails the Floor with the alarm.
func TestCorroborated_SourceFailures(t *testing.T) {
	c, s := newRawClocks(), &clockfloor.MemStore{}
	f := openCorr(t, c, s)
	p, err := f.BeginCatchUp(clockfloor.Stamp{}, c.truth)
	require.NoError(t, err)
	assert.Equal(t, clockfloor.CorroborationSourceUnavailable, p.Result().Outcome)
	p.Abort()

	c.rawErr = errors.New("no raw clock")
	assert.True(t, f.Now().IsZero())
	st := f.Status()
	assert.Equal(t, clockfloor.StateFailed, st.State)
	assert.Contains(t, st.Alarms.Words(), "clock_source_unavailable")
	_, err = f.BeginCatchUp(clockfloor.Stamp{}, c.truth)
	require.ErrorIs(t, err, clockfloor.ErrFloorFailed)

	_, err = clockfloor.Open(context.Background(), corrCfg(c, &clockfloor.MemStore{}))
	require.Error(t, err, "a raw clock that cannot be read refuses the open")
}

// TestCorroborated_RecordAndRuleSwitch: the record of the corroborated rules
// round-trips and rejects damage; a floor kept under the own-clock rules
// opens as a set floor; the own-clock rules read a corroborated record with
// no credit.
func TestCorroborated_RecordAndRuleSwitch(t *testing.T) {
	c, s := newRawClocks(), &clockfloor.MemStore{}
	f := openCorr(t, c, s)
	corroborate(t, f, s, c, 0)
	raw := s.Raw()
	var st clockfloor.State
	require.NoError(t, st.UnmarshalBinary(raw))
	assert.True(t, st.Corroborated)
	assert.True(t, st.Set)
	for i := range raw {
		bad := append([]byte(nil), raw...)
		bad[i] ^= 0x40
		var x clockfloor.State
		require.ErrorIs(t, x.UnmarshalBinary(bad), clockfloor.ErrCorrupt, "byte %d", i)
	}
	_, err := (clockfloor.State{Corroborated: true, BootID: "b", AnchorWall: t0, Floor: t0}).MarshalBinary()
	require.Error(t, err, "an unset floor carries no floor")
	_, err = (clockfloor.State{BootID: "b", Floor: t0, Set: true}).MarshalBinary()
	require.Error(t, err, "no corroborated field in an own-clock record")

	// The own-clock rules over the corroborated record: the saved floor,
	// raised by the wall clock, and no boot-time credit.
	oc := newClocks()
	oc.wall, oc.bootID, oc.boot = c.Now(), c.bootID, 1000*time.Hour
	g, err := clockfloor.Open(context.Background(), cfgFor(oc, s))
	require.NoError(t, err)
	assert.Equal(t, c.Now(), g.Now())

	// The corroborated rules over an own-clock record: a set floor.
	ms := &clockfloor.MemStore{}
	require.NoError(t, ms.Save(context.Background(), clockfloor.State{Floor: t0.Add(time.Nanosecond), BootID: "boot-a", BootTime: time.Hour}))
	h := openCorr(t, c, ms)
	assert.True(t, h.Status().Set)
	assert.Equal(t, t0.Add(time.Millisecond), h.Status().Floor, "rounded up to the millisecond")
}

// TestCorroborated_AlarmWords: the alarm words are sorted and unique.
func TestCorroborated_AlarmWords(t *testing.T) {
	w := clockfloor.AlarmWords()
	require.Len(t, w, 6)
	for i := 1; i < len(w); i++ {
		assert.Less(t, w[i-1], w[i])
	}
	all := clockfloor.AlarmChallengeStale | clockfloor.AlarmCorroborationOverdue | clockfloor.AlarmDisagreement |
		clockfloor.AlarmFloorLag | clockfloor.AlarmRateDivergence | clockfloor.AlarmSourceUnavailable
	assert.Equal(t, w, all.Words())
	assert.True(t, all.Has(clockfloor.AlarmFloorLag))
	assert.Nil(t, clockfloor.Alarms(0).Words())
}

// heldStore is a MemStore whose next Save, once armed, waits until it is
// released: it holds a periodic save between its snapshot and its write.
type heldStore struct {
	*clockfloor.MemStore
	armed   bool
	entered chan struct{}
	release chan struct{}
}

func (h *heldStore) Save(ctx context.Context, s clockfloor.State) error {
	if h.armed {
		h.armed = false
		close(h.entered)
		<-h.release
	}
	return h.MemStore.Save(ctx, s)
}

// TestCorroborated_SaveRacingACatchUp: a periodic save whose snapshot was
// taken before a catch-up committed is refused by the store as stale; the
// floor does not fail, keeps the catch-up, and the next save writes the
// current state.
func TestCorroborated_SaveRacingACatchUp(t *testing.T) {
	c, ms := newRawClocks(), &clockfloor.MemStore{}
	hs := &heldStore{MemStore: ms, entered: make(chan struct{}), release: make(chan struct{})}
	f := openCorr(t, c, hs)
	corroborate(t, f, ms, c, 0)
	c.advance(10 * time.Minute)

	hs.armed = true
	done := make(chan error, 1)
	go func() { done <- f.Flush(context.Background()) }()
	<-hs.entered // the save holds its snapshot
	res := corroborate(t, f, ms, c, 0)
	require.Equal(t, clockfloor.Corroborated, res.Outcome)
	close(hs.release)
	require.NoError(t, <-done, "a stale save is not a failure")
	require.Equal(t, clockfloor.StateOK, f.Status().State)
	var stored clockfloor.State
	require.NoError(t, stored.UnmarshalBinary(ms.Raw()))
	assert.Equal(t, res.Floor, stored.Floor, "the catch-up's record stays")
	assert.Equal(t, uint64(2), stored.Seq)
	require.NoError(t, f.Flush(context.Background()))
	require.NoError(t, stored.UnmarshalBinary(ms.Raw()))
	assert.Equal(t, uint64(2), stored.Seq, "the next save writes the current state")
	assert.False(t, f.Now().IsZero())
}

// TestCorroborated_MigratedFloorUncorroborated: a floor carried over from the
// own-clock rules opens set (it protects verification) but marked never
// corroborated; the mark survives a reopen, and only a committed, fresh,
// agreeing catch-up clears it, raising the floor to the target whatever the
// budget and never lowering it.
func TestCorroborated_MigratedFloorUncorroborated(t *testing.T) {
	c, ms := newRawClocks(), &clockfloor.MemStore{}
	require.NoError(t, ms.Save(context.Background(), clockfloor.State{Floor: t0.Add(-3 * time.Hour), BootID: "boot-a", BootTime: time.Hour}))
	f := openCorr(t, c, ms)
	st := f.Status()
	require.True(t, st.Set)
	assert.Equal(t, t0.Add(-3*time.Hour), st.Floor)
	g := openCorr(t, c, ms)
	p, err := g.BeginCatchUp(g.Stamp(), c.truth.Add(10*time.Minute))
	require.NoError(t, err)
	assert.True(t, p.Result().Uncorroborated, "a disagreeing corroboration leaves it uncorroborated")
	p.Abort()
	res := corroborate(t, g, ms, c, 0)
	assert.False(t, res.Uncorroborated)
	assert.Equal(t, c.truth, res.Floor, "caught up to the target, not by the budget")
	var stored clockfloor.State
	require.NoError(t, stored.UnmarshalBinary(ms.Raw()))
	assert.False(t, stored.Uncorroborated)
	h := openCorr(t, c, ms)
	p, err = h.BeginCatchUp(h.Stamp(), c.truth.Add(10*time.Minute))
	require.NoError(t, err)
	assert.False(t, p.Result().Uncorroborated, "the mark stays cleared")
	p.Abort()
}

// TestCorroborated_NewBootEarnsNothingBeforeOpen: a new boot anchors at the
// saved floor at the raw clock when the floor opens, whatever raw time passed
// in the boot before.
func TestCorroborated_NewBootEarnsNothingBeforeOpen(t *testing.T) {
	c, ms := newRawClocks(), &clockfloor.MemStore{}
	f := openCorr(t, c, ms)
	corroborate(t, f, ms, c, 0)
	require.NoError(t, f.Drain(context.Background()))
	saved := f.Status().Floor
	c.down(time.Hour, "boot-b")
	c.raw = 2 * time.Hour // the host was up two hours before the agent started
	g := openCorr(t, c, ms)
	assert.Equal(t, saved, g.Status().Floor)
	p, err := g.BeginCatchUp(g.Stamp(), c.truth)
	require.NoError(t, err)
	assert.Zero(t, p.Result().Raised, "no budget earned before the open")
	p.Abort()
}

// TestCorroborated_ResultIsTheMergedFloor: a plan whose record was merged
// over a higher stored floor reports the floor it commits.
func TestCorroborated_ResultIsTheMergedFloor(t *testing.T) {
	c, ms := newRawClocks(), &clockfloor.MemStore{}
	f := openCorr(t, c, ms)
	corroborate(t, f, ms, c, 0)
	var high clockfloor.State
	require.NoError(t, high.UnmarshalBinary(ms.Raw()))
	high.Floor = high.Floor.Add(time.Minute)
	b, err := high.MarshalBinary()
	require.NoError(t, err)
	p, err := f.BeginCatchUp(f.Stamp(), c.truth)
	require.NoError(t, err)
	_, err = p.Merge(b)
	require.NoError(t, err)
	assert.Equal(t, high.Floor, p.Result().Floor)
	p.Commit()
	assert.Equal(t, high.Floor, f.Status().Floor)
}

// TestCheckReplace: only a corroborated record with a lower catch-up
// sequence than the stored one is stale.
func TestCheckReplace(t *testing.T) {
	stored := clockfloor.State{Corroborated: true, Seq: 3}
	assert.ErrorIs(t, clockfloor.CheckReplace(stored, clockfloor.State{Corroborated: true, Seq: 2}), clockfloor.ErrStaleSnapshot)
	assert.NoError(t, clockfloor.CheckReplace(stored, clockfloor.State{Corroborated: true, Seq: 3}))
	assert.NoError(t, clockfloor.CheckReplace(stored, clockfloor.State{Seq: 0}))
	assert.NoError(t, clockfloor.CheckReplace(clockfloor.State{}, clockfloor.State{Corroborated: true}))
}

// TestCorroborated_MergeSeqExhausted: a catch-up whose sequence cannot be
// raised (the stored record's at the largest value) is refused with
// ErrSeqExhausted, never wrapped to a low sequence; the plan is aborted, so a
// later one can begin.
func TestCorroborated_MergeSeqExhausted(t *testing.T) {
	c, ms := newRawClocks(), &clockfloor.MemStore{}
	f := openCorr(t, c, ms)
	corroborate(t, f, ms, c, 0)
	var top clockfloor.State
	require.NoError(t, top.UnmarshalBinary(ms.Raw()))
	require.True(t, top.Corroborated)
	top.Seq = math.MaxUint64
	b, err := top.MarshalBinary()
	require.NoError(t, err)

	c.advance(time.Minute)
	p, err := f.BeginCatchUp(f.Stamp(), c.truth)
	require.NoError(t, err)
	rec, err := p.Merge(b)
	require.ErrorIs(t, err, clockfloor.ErrSeqExhausted)
	assert.Nil(t, rec)
	p, err = f.BeginCatchUp(f.Stamp(), c.truth)
	require.NoError(t, err, "the refused plan was aborted")
	p.Abort()

	// One below the largest still merges, to the largest.
	top.Seq = math.MaxUint64 - 1
	b, err = top.MarshalBinary()
	require.NoError(t, err)
	p, err = f.BeginCatchUp(f.Stamp(), c.truth)
	require.NoError(t, err)
	rec, err = p.Merge(b)
	require.NoError(t, err)
	var got clockfloor.State
	require.NoError(t, got.UnmarshalBinary(rec))
	assert.Equal(t, uint64(math.MaxUint64), got.Seq)
	p.Abort()
}

// staleStore refuses a save as stale while stale is set.
type staleStore struct {
	*clockfloor.MemStore
	stale bool
}

func (s *staleStore) Save(ctx context.Context, st clockfloor.State) error {
	if s.stale {
		return clockfloor.ErrStaleSnapshot
	}
	return s.MemStore.Save(ctx, st)
}

// TestCorroborated_StaleSavesCounted: saves refused as stale in a row are
// counted on the status (not an alarm), and the count clears at the next
// save that goes through and at a committed catch-up.
func TestCorroborated_StaleSavesCounted(t *testing.T) {
	c, ms := newRawClocks(), &clockfloor.MemStore{}
	ss := &staleStore{MemStore: ms}
	f := openCorr(t, c, ss)
	assert.Zero(t, f.Status().StaleSaves)

	ss.stale = true
	for i := 1; i <= 3; i++ {
		c.advance(2 * time.Minute)
		require.NoError(t, f.Flush(context.Background()), "a stale save is not a failure")
		assert.Equal(t, i, f.Status().StaleSaves)
	}
	assert.Empty(t, f.Status().Alarms.Words(), "the alarm set is unchanged")
	assert.Equal(t, clockfloor.StateOK, f.Status().State)

	ss.stale = false
	c.advance(2 * time.Minute)
	require.NoError(t, f.Flush(context.Background()))
	assert.Zero(t, f.Status().StaleSaves, "a save that went through clears it")

	ss.stale = true
	c.advance(2 * time.Minute)
	require.NoError(t, f.Flush(context.Background()))
	require.Equal(t, 1, f.Status().StaleSaves)
	ss.stale = false
	corroborate(t, f, ms, c, 0)
	assert.Zero(t, f.Status().StaleSaves, "a committed catch-up clears it")
}

// resetPlan runs a clock-floor reset to floor and commits it as the RESET
// grant's transaction would.
func resetPlan(t testing.TB, f *clockfloor.Floor, s *clockfloor.MemStore, floor time.Time) clockfloor.CatchUpResult {
	t.Helper()
	p, err := f.BeginReset(floor)
	require.NoError(t, err)
	rec, err := p.Merge(s.Raw())
	require.NoError(t, err)
	s.SetRaw(rec)
	p.Commit()
	return p.Result()
}

// TestCorroborated_Reset: a floor poisoned ahead (a first catch-up under a
// correlated fault) refuses everything; a reset lowers it to the reset
// floor, stored too, keeps the alarms, and first credits the uptime earned
// since the last tick to the budget, which the next catch-up spends (guard
// clock-reset-credits-uptime).
func TestCorroborated_Reset(t *testing.T) {
	c, s := newRawClocks(), &clockfloor.MemStore{}
	f := openCorr(t, c, s)
	c.off = 10 * 24 * time.Hour
	corroborate(t, f, s, c, 10*24*time.Hour)
	c.off = 0
	require.Equal(t, clockfloor.StateClockFloorAhead, f.Status().State)
	assert.True(t, f.Now().IsZero(), "a floor ahead refuses every grant")
	c.advance(30 * time.Minute)
	alarms := f.Status().Alarms

	target := c.truth.Add(-20 * time.Minute)
	res := resetPlan(t, f, s, target)
	assert.Equal(t, clockfloor.CorroborationReset, res.Outcome)
	assert.Greater(t, res.Before.Sub(c.truth), 9*24*time.Hour, "the floor before the reset")
	assert.True(t, res.Floor.Equal(target))
	st := f.Status()
	assert.Equal(t, clockfloor.StateOK, st.State)
	assert.WithinDuration(t, target, st.Floor, time.Millisecond)
	assert.Equal(t, alarms, st.Alarms, "a reset clears nothing")
	var stored clockfloor.State
	require.NoError(t, stored.UnmarshalBinary(s.Raw()))
	assert.WithinDuration(t, target, stored.Floor, time.Millisecond, "the stored floor is lowered with the reset")

	// The 30 minutes earned before the reset pay for the next catch-up.
	got := corroborate(t, f, s, c, 0)
	assert.Equal(t, clockfloor.Corroborated, got.Outcome)
	assert.InDelta(t, (20 * time.Minute).Seconds(), got.Raised.Seconds(), 1, "the uptime before the reset was credited")
	assert.WithinDuration(t, c.truth, f.Status().Floor, time.Second)
}
