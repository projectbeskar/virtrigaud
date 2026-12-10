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
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"math"
	"time"

	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
)

// Constants of the corroborated rules (Config.Corroborated).
const (
	// CorroborationEpsilon is the agreement bound of a corroboration: a
	// challenge corroborates only within it of raw time after it was issued,
	// and the grant's issued_at must agree with the wall clock within it.
	CorroborationEpsilon = 5 * time.Minute
	// DerateDenominator is the floor's derate: it advances by raw time less
	// one part in DerateDenominator (500 ppm), rounded towards less credit.
	DerateDenominator = 2000
	// MaxCatchUpBudget caps the catch-up budget: no catch-up raises an
	// already set floor by more than this.
	MaxCatchUpBudget = 7 * 24 * time.Hour
	// CorroborationOverdueAfter is how long of raw time without a fresh,
	// agreeing corroboration in this boot (or since the boot started)
	// raises AlarmCorroborationOverdue.
	CorroborationOverdueAfter = 3 * time.Hour
	// RateDivergenceSlack and RateDivergenceDenominator bound the wall
	// clock's drift from the raw clock since the anchor before
	// AlarmRateDivergence is raised: more than one part in
	// RateDivergenceDenominator (1000 ppm) of the raw time elapsed plus
	// RateDivergenceSlack.
	RateDivergenceSlack       = 2 * time.Second
	RateDivergenceDenominator = 1000
)

// Errors of the corroborated rules. They are matched with errors.Is.
var (
	// ErrNotCorroborated is returned by a catch-up call on a Floor that does
	// not follow the corroborated rules.
	ErrNotCorroborated = errors.New("the clock floor does not follow the corroborated rules")
	// ErrCatchUpBusy is returned by BeginCatchUp while another catch-up is
	// in progress.
	ErrCatchUpBusy = errors.New("another clock floor catch-up is in progress")
	// ErrFloorFailed is returned by BeginCatchUp on a failed Floor.
	ErrFloorFailed = errors.New("the clock floor has failed")
	// ErrStaleSnapshot is what a Store's Save returns (CheckReplace) for a
	// record of the corroborated rules taken before a catch-up that has
	// since been committed: the stored record is newer and is kept. It is
	// not a failure of the Floor.
	ErrStaleSnapshot = errors.New("the clock floor record was taken before a committed catch-up")
)

// CheckReplace is the rule a Store applies, in the transaction that writes
// next over stored: a record of the corroborated rules whose catch-up
// sequence is below the stored one's was taken before a catch-up committed,
// and is refused ErrStaleSnapshot (the stored record stays); otherwise nil.
// The Store still refuses a floor below the stored one.
func CheckReplace(stored, next State) error {
	if stored.Corroborated && next.Corroborated && next.Seq < stored.Seq {
		return ErrStaleSnapshot
	}
	return nil
}

// Alarms is a set of clock alarms. Each alarm is informational: none changes
// what the host accepts. A host reports the set in its fencing state.
type Alarms uint16

// The clock alarms.
const (
	// AlarmChallengeStale: a corroboration arrived more than
	// CorroborationEpsilon of raw time after its challenge was issued; it did
	// not move the floor.
	AlarmChallengeStale Alarms = 1 << iota
	// AlarmCorroborationOverdue: no fresh, agreeing corroboration for
	// CorroborationOverdueAfter of raw time in this boot.
	AlarmCorroborationOverdue
	// AlarmDisagreement: a corroboration's issued_at disagreed with the wall
	// clock or the challenge's window; it did not move the floor.
	AlarmDisagreement
	// AlarmFloorLag: after a catch-up the floor still lags the wall clock by
	// more than CorroborationEpsilon (the budget was short).
	AlarmFloorLag
	// AlarmRateDivergence: the wall clock moved away from the raw clock since
	// the anchor (it was stepped or slewed).
	AlarmRateDivergence
	// AlarmSourceUnavailable: the raw clock could not be read; no credit and
	// no catch-up.
	AlarmSourceUnavailable

	// allAlarms is every defined alarm.
	allAlarms = AlarmChallengeStale | AlarmCorroborationOverdue | AlarmDisagreement | AlarmFloorLag | AlarmRateDivergence |
		AlarmSourceUnavailable
	// clearedByCatchUp are the alarms a fresh, agreeing catch-up clears.
	clearedByCatchUp = AlarmChallengeStale | AlarmCorroborationOverdue | AlarmDisagreement | AlarmFloorLag | AlarmRateDivergence
)

// alarmWords are the wire words of the alarms, in ascending order.
var alarmWords = []struct {
	a    Alarms
	word string
}{
	{AlarmChallengeStale, "clock_challenge_stale"},
	{AlarmCorroborationOverdue, "clock_corroboration_overdue"},
	{AlarmDisagreement, "clock_disagreement"},
	{AlarmFloorLag, "clock_floor_lag"},
	{AlarmRateDivergence, "clock_rate_divergence"},
	{AlarmSourceUnavailable, "clock_source_unavailable"},
}

// AlarmWords returns every alarm's wire word, in ascending order: the closed
// set a host's fencing state draws its clock alarms from.
func AlarmWords() []string {
	out := make([]string, 0, len(alarmWords))
	for _, w := range alarmWords {
		out = append(out, w.word)
	}
	return out
}

// Words returns the wire words of the alarms in a, in ascending order; nil
// for none.
func (a Alarms) Words() []string {
	var out []string
	for _, w := range alarmWords {
		if a&w.a != 0 {
			out = append(out, w.word)
		}
	}
	return out
}

// Has reports whether every alarm of b is in a.
func (a Alarms) Has(b Alarms) bool { return a&b == b }

// derate is the floor's credit for d of raw time: whole milliseconds, less
// one part in DerateDenominator rounded up (so the credit errs low).
func derate(d time.Duration) time.Duration {
	if d <= 0 {
		return 0
	}
	ms := d.Milliseconds()
	if guard.Off(guard.ClockFloorDerate) {
		return time.Duration(ms) * time.Millisecond
	}
	return time.Duration(ms-(ms+DerateDenominator-1)/DerateDenominator) * time.Millisecond
}

// effective is the floor of s at raw time raw (in s's boot, raw at or after
// the anchor): the anchor plus the derated raw time since it, never below the
// saved floor; zero while the floor is not set.
func (s State) effective(raw time.Duration) time.Time {
	if !s.Set {
		return time.Time{}
	}
	f := s.AnchorFloor.Add(derate(raw - s.AnchorRaw))
	if s.Floor.After(f) {
		f = s.Floor
	}
	return f
}

// budget is the catch-up budget of s at raw time raw: the stored budget plus
// the derated uptime since the last refill, capped at MaxCatchUpBudget; zero
// while the floor is not set (the budget refills only while it is).
func (s State) budget(raw time.Duration) time.Duration {
	if !s.Set {
		return 0
	}
	b := s.Budget + derate(raw-s.RefillRaw)
	if b > MaxCatchUpBudget && !guard.Off(guard.ClockBudgetCap) {
		b = MaxCatchUpBudget
	}
	return b
}

// marshalCorroborated encodes a validated record of the corroborated rules:
// magic, version 3, the floor, anchor floor, anchor raw, anchor wall, budget,
// refill raw and corroboration raw as big-endian nanosecond integers (0 for a
// zero time) and the catch-up sequence, the alarm set, a flags byte, the
// boot_id and a CRC-32 over everything before it.
func (s State) marshalCorroborated() []byte {
	buf := make([]byte, 0, stateFixedCorroborated+len(s.BootID))
	buf = append(buf, stateMagic...)
	buf = append(buf, stateVersionCorroborated)
	for _, v := range []int64{nanos(s.Floor), nanos(s.AnchorFloor), int64(s.AnchorRaw), nanos(s.AnchorWall), int64(s.Budget),
		int64(s.RefillRaw), int64(s.CorrRaw)} {
		buf = binary.BigEndian.AppendUint64(buf, uint64(v)) // #nosec G115 -- validateCorroborated: every value is not negative
	}
	buf = binary.BigEndian.AppendUint64(buf, s.Seq)
	buf = binary.BigEndian.AppendUint16(buf, uint16(s.Alarms))
	var flags byte
	if s.Drained {
		flags |= flagDrained
	}
	if s.Set {
		flags |= flagSet
	}
	if s.Uncorroborated {
		flags |= flagUncorroborated
	}
	buf = append(buf, flags)
	buf = append(buf, byte(len(s.BootID))) // #nosec G115 -- validate: boot_id is at most maxBootIDLen (64) bytes
	buf = append(buf, s.BootID...)
	return binary.BigEndian.AppendUint32(buf, crc32.ChecksumIEEE(buf))
}

// nanos is t in Unix nanoseconds, 0 for the zero time.
func nanos(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixNano()
}

// timeOf is the inverse of nanos.
func timeOf(n int64) time.Time {
	if n == 0 {
		return time.Time{}
	}
	return time.Unix(0, n).UTC()
}

// unmarshalCorroborated decodes a record version 3 (b's header is checked).
func (s *State) unmarshalCorroborated(b []byte) error {
	if len(b) < stateFixedCorroborated {
		return fmt.Errorf("%w: bad length", ErrCorrupt)
	}
	off := len(stateMagic) + 1
	const valuesEnd = corroboratedValues * 8
	idLen := int(b[off+valuesEnd+2+1])
	if len(b) != stateFixedCorroborated+idLen {
		return fmt.Errorf("%w: bad length", ErrCorrupt)
	}
	body, sum := b[:len(b)-4], binary.BigEndian.Uint32(b[len(b)-4:])
	if crc32.ChecksumIEEE(body) != sum {
		return fmt.Errorf("%w: checksum mismatch", ErrCorrupt)
	}
	var v [7]int64
	for i := range v {
		u := binary.BigEndian.Uint64(b[off+8*i:])
		if u > math.MaxInt64 {
			return fmt.Errorf("%w: value out of range", ErrCorrupt)
		}
		v[i] = int64(u) // #nosec G115 -- checked against math.MaxInt64 above
	}
	seq := binary.BigEndian.Uint64(b[off+valuesEnd-8:])
	alarms := Alarms(binary.BigEndian.Uint16(b[off+valuesEnd:]))
	flags := b[off+valuesEnd+2]
	if flags&^byte(flagDrained|flagSet|flagUncorroborated) != 0 {
		return fmt.Errorf("%w: unknown flags", ErrCorrupt)
	}
	out := State{
		Corroborated:   true,
		Floor:          timeOf(v[0]),
		AnchorFloor:    timeOf(v[1]),
		AnchorRaw:      time.Duration(v[2]),
		AnchorWall:     timeOf(v[3]),
		Budget:         time.Duration(v[4]),
		RefillRaw:      time.Duration(v[5]),
		CorrRaw:        time.Duration(v[6]),
		Alarms:         alarms,
		Drained:        flags&flagDrained != 0,
		Set:            flags&flagSet != 0,
		Uncorroborated: flags&flagUncorroborated != 0,
		Seq:            seq,
		BootID:         string(b[off+valuesEnd+2+2 : off+valuesEnd+2+2+idLen]),
	}
	if err := out.validate(); err != nil {
		return fmt.Errorf("%w: %w", ErrCorrupt, err)
	}
	*s = out
	return nil
}

// validateCorroborated checks the values a record of the corroborated rules
// may hold: a set floor and its anchor in range with the anchor not above the
// floor, an unset floor with no floor, anchor or budget; an anchor wall clock
// in range; raw readings and the budget not negative, the budget at most
// MaxCatchUpBudget; only defined alarms; no boot time; a boot_id.
func (s State) validateCorroborated() error {
	switch {
	case s.Set && (!inRange(s.Floor) || !inRange(s.AnchorFloor)):
		return fmt.Errorf("floor or anchor is outside (epoch, year %d]", MaxFloorYear)
	case s.Set && s.AnchorFloor.After(s.Floor):
		return errors.New("anchor floor is above the floor")
	case !s.Set && (!s.Floor.IsZero() || !s.AnchorFloor.IsZero() || s.Budget != 0 || s.Uncorroborated):
		return errors.New("an unset floor carries a floor, an anchor, a budget or the uncorroborated mark")
	case !inRange(s.AnchorWall):
		return fmt.Errorf("anchor wall clock is outside (epoch, year %d]", MaxFloorYear)
	case s.AnchorRaw < 0 || s.RefillRaw < 0 || s.CorrRaw < 0 || s.Budget < 0 || s.BootTime != 0:
		return errors.New("a raw reading or the budget is negative, or a boot time is set")
	case s.Budget > MaxCatchUpBudget:
		return errors.New("budget is above its cap")
	case s.Alarms&^allAlarms != 0:
		return errors.New("unknown alarm")
	case s.BootID == "" || len(s.BootID) > maxBootIDLen:
		return errors.New("boot_id is empty or too long")
	}
	return nil
}

// truncMs truncates t to whole Unix milliseconds.
func truncMs(t time.Time) time.Time { return t.Truncate(time.Millisecond) }
