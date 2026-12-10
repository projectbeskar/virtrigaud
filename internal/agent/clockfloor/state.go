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
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"math"
	"time"
)

// Errors a Store, Open or a clock source reports. They are matched with
// errors.Is.
var (
	// ErrNotFound is what Store.Load returns when no floor was ever saved.
	ErrNotFound = errors.New("clock floor not found")
	// ErrCorrupt means the stored floor does not decode or fails its
	// checksum.
	ErrCorrupt = errors.New("clock floor corrupt")
	// ErrFloorMissing is Open's refusal when no floor is stored and
	// Config.FirstUse is false: a deleted floor must not read as a new
	// enrolment.
	ErrFloorMissing = errors.New("clock floor missing for an enrolment that has used it")
	// ErrStoreLost is what a Store's Save returns when the store can no
	// longer commit at all (it is quarantined). The Floor then stops
	// persisting and goes on in memory; it does not fail.
	ErrStoreLost = errors.New("the store that holds the clock floor cannot commit")
	// ErrBootTimeRegressed means CLOCK_BOOTTIME read lower than the value
	// persisted in the same boot, which a healthy kernel never does.
	ErrBootTimeRegressed = errors.New("boot time regressed within one boot")
	// ErrUnsupported is returned by the boot clock and boot_id sources on a
	// platform without them.
	ErrUnsupported = errors.New("boot clock is not supported on this platform")
	// ErrClockOutOfRange means a clock reading, or a floor derived from one,
	// is outside the range the floor represents (after MaxFloor). It is a
	// source failure: the floor is never raised to such a value.
	ErrClockOutOfRange = errors.New("clock reading is outside the range the floor represents")
	// ErrTimeNamespace means the process runs in a time namespace with a
	// non-zero clock offset, which would let the namespace's creator inflate
	// the floor.
	ErrTimeNamespace = errors.New("process runs in a time namespace with a clock offset")
)

// MaxFloorYear is the year after which no floor is represented. The floor is
// bounded (after the epoch and not after the start of this year) so that no
// encoding can wrap: a reading beyond the bound is a source failure
// (ErrClockOutOfRange), not a value to raise the floor to.
const MaxFloorYear = 2200

// minFloor and maxFloor are the bounds of State.Floor.
var (
	minFloor = time.Unix(1, 0).UTC()
	maxFloor = time.Date(MaxFloorYear, time.January, 1, 0, 0, 0, 0, time.UTC)
)

// inRange reports whether t is a floor the package represents.
func inRange(t time.Time) bool { return !t.Before(minFloor) && !t.After(maxFloor) }

// State is the persisted floor: the highest time known and the boot-time
// reading it was anchored at.
//
// A record of the corroborated rules (Corroborated set; see Config.
// Corroborated) carries the fields after Drained instead of BootTime, which
// it leaves zero.
type State struct {
	// Floor is the persisted lower bound of time, in UTC. Under the
	// corroborated rules it is the effective floor when the record was saved
	// (the starting floor of the next boot), and zero while the floor is not
	// set.
	Floor time.Time
	// BootID is the boot_id of the boot Floor was anchored in.
	BootID string
	// BootTime is the CLOCK_BOOTTIME reading taken when Floor was anchored
	// (the record of the own-clock rules only).
	BootTime time.Duration
	// Drained is set by the save at a clean drain (Floor.Drain): the floor
	// saved is the last one the process held, so a later open in another boot
	// has no unsaved advance to make up for.
	Drained bool

	// Corroborated marks a record of the corroborated rules (record version
	// 3).
	Corroborated bool
	// Set reports that a corroborated catch-up has set the floor.
	Set bool
	// AnchorFloor is the floor at the boot's anchor, with millisecond
	// precision; zero while the floor is not set.
	AnchorFloor time.Time
	// AnchorRaw is the CLOCK_MONOTONIC_RAW reading of the anchor, in
	// BootID's boot.
	AnchorRaw time.Duration
	// AnchorWall is the wall clock at the anchor (the reference of the rate
	// divergence alarm).
	AnchorWall time.Time
	// Budget is the catch-up budget at RefillRaw.
	Budget time.Duration
	// RefillRaw is the CLOCK_MONOTONIC_RAW reading the budget was last
	// refilled at, in BootID's boot.
	RefillRaw time.Duration
	// CorrRaw is the CLOCK_MONOTONIC_RAW reading of the last fresh, agreeing
	// corroboration in BootID's boot; zero when there was none in it.
	CorrRaw time.Duration
	// Alarms are the raised clock alarms.
	Alarms Alarms
	// Uncorroborated marks a set floor that no corroboration has caught up
	// yet: a floor carried over from the own-clock rules. The host treats it
	// as unset for its attestation rule, and only a committed catch-up
	// clears it.
	Uncorroborated bool
	// Seq counts the catch-ups committed to the record; a periodic save
	// carries the Seq of the state it was taken from, so a save taken
	// before a catch-up committed is recognised as stale (CheckReplace).
	Seq uint64
}

// Store persists the floor. Implementations must be safe for use by one
// Floor at a time.
//
// Rollback resistance: the floor is only as hard to roll back as the Store
// is. The record's CRC-32 detects accidental corruption and nothing else;
// anyone who can write the record can forge a floor, and replacing the whole
// store with an older consistent copy is not detected here. That is defended
// by the Store the agent uses (a hash-chained, anchored operation store)
// together with the manager checking that a host's reported position never
// goes backwards, not by this package.
type Store interface {
	// Load returns the persisted State. It returns an error that matches
	// ErrNotFound when none was ever saved and any other error (ErrCorrupt
	// for undecodable content) when the floor cannot be read. A Load error
	// other than ErrNotFound is never treated as "no floor".
	Load(ctx context.Context) (State, error)
	// Save atomically and durably replaces the persisted State: a reader
	// after any crash sees the whole old value or the whole new one, never a
	// torn mix (write a temporary file, fsync it, rename it over the old one,
	// fsync the directory; or one committed transaction). It returns nil only
	// after the new value would survive power loss. After an error the caller
	// does not assume either value is stored.
	Save(ctx context.Context, s State) error
}

const (
	stateMagic   = "CFL1"
	stateVersion = 2
	maxBootIDLen = 64
	// stateFixed is the encoded size without the boot_id bytes: magic,
	// version, floor, boot time, flags, boot_id length and checksum.
	stateFixed = len(stateMagic) + 1 + 8 + 8 + 1 + 1 + 4

	// stateVersionCorroborated is the record version of the corroborated
	// rules.
	stateVersionCorroborated = 3
	// stateFixedCorroborated is its encoded size without the boot_id bytes:
	// magic, version, seven 8-byte values (floor, anchor floor, anchor raw,
	// anchor wall, budget, refill raw, corroboration raw), the alarm set,
	// flags, the boot_id length and the checksum.
	stateFixedCorroborated = len(stateMagic) + 1 + corroboratedValues*8 + 2 + 1 + 1 + 4
	// corroboratedValues is the number of 8-byte values of a record version
	// 3: floor, anchor floor, anchor raw, anchor wall, budget, refill raw,
	// corroboration raw and catch-up sequence.
	corroboratedValues = 8

	// flagDrained is the flags bit of State.Drained.
	flagDrained = 1
	// flagSet is the flags bit of State.Set (record version 3 only).
	flagSet = 2
	// flagUncorroborated is the flags bit of State.Uncorroborated (record
	// version 3 only).
	flagUncorroborated = 4
)

// MarshalBinary encodes s as a self-checking record for a Store to write:
// magic, version, floor and boot time as big-endian nanosecond integers, a
// flags byte, the boot_id, and a CRC-32 over everything before it.
func (s State) MarshalBinary() ([]byte, error) {
	if err := s.validate(); err != nil {
		return nil, fmt.Errorf("encode clock floor: %w", err)
	}
	if s.Corroborated {
		return s.marshalCorroborated(), nil
	}
	buf := make([]byte, 0, stateFixed+len(s.BootID))
	buf = append(buf, stateMagic...)
	buf = append(buf, stateVersion)
	buf = binary.BigEndian.AppendUint64(buf, uint64(s.Floor.UnixNano())) // #nosec G115 -- validate: floor is after the epoch, so UnixNano is positive
	buf = binary.BigEndian.AppendUint64(buf, uint64(s.BootTime))         // #nosec G115 -- validate: boot time is not negative
	var flags byte
	if s.Drained {
		flags |= flagDrained
	}
	buf = append(buf, flags)
	buf = append(buf, byte(len(s.BootID))) // #nosec G115 -- validate: boot_id is at most maxBootIDLen (64) bytes
	buf = append(buf, s.BootID...)
	buf = binary.BigEndian.AppendUint32(buf, crc32.ChecksumIEEE(buf))
	return buf, nil
}

// UnmarshalBinary decodes a record MarshalBinary wrote. Anything else, a
// short or long record, a wrong magic, version or checksum, or an invalid
// value, is an error that matches ErrCorrupt. It never panics.
func (s *State) UnmarshalBinary(b []byte) error {
	if len(b) < stateFixed || string(b[:len(stateMagic)]) != stateMagic {
		return fmt.Errorf("%w: bad header", ErrCorrupt)
	}
	if b[len(stateMagic)] == stateVersionCorroborated {
		return s.unmarshalCorroborated(b)
	}
	if b[len(stateMagic)] != stateVersion {
		return fmt.Errorf("%w: unknown version %d", ErrCorrupt, b[len(stateMagic)])
	}
	idLen := int(b[len(stateMagic)+1+16+1])
	if len(b) != stateFixed+idLen {
		return fmt.Errorf("%w: bad length", ErrCorrupt)
	}
	body, sum := b[:len(b)-4], binary.BigEndian.Uint32(b[len(b)-4:])
	if crc32.ChecksumIEEE(body) != sum {
		return fmt.Errorf("%w: checksum mismatch", ErrCorrupt)
	}
	off := len(stateMagic) + 1
	floorNanos, bootNanos := binary.BigEndian.Uint64(b[off:]), binary.BigEndian.Uint64(b[off+8:])
	if floorNanos > math.MaxInt64 || bootNanos > math.MaxInt64 {
		return fmt.Errorf("%w: value out of range", ErrCorrupt)
	}
	out := State{
		Floor:    time.Unix(0, int64(floorNanos)).UTC(), // #nosec G115 -- checked against math.MaxInt64 above
		BootTime: time.Duration(int64(bootNanos)),       // #nosec G115 -- checked against math.MaxInt64 above
		Drained:  b[off+16]&flagDrained != 0,
		BootID:   string(b[off+18 : off+18+idLen]),
	}
	if b[off+16]&^byte(flagDrained) != 0 {
		return fmt.Errorf("%w: unknown flags", ErrCorrupt)
	}
	if err := out.validate(); err != nil {
		return fmt.Errorf("%w: %w", ErrCorrupt, err)
	}
	*s = out
	return nil
}

// validate checks the values a State may hold.
func (s State) validate() error {
	if s.Corroborated {
		return s.validateCorroborated()
	}
	if s.Set || !s.AnchorFloor.IsZero() || s.AnchorRaw != 0 || !s.AnchorWall.IsZero() || s.Budget != 0 || s.RefillRaw != 0 ||
		s.CorrRaw != 0 || s.Alarms != 0 || s.Uncorroborated || s.Seq != 0 {
		return errors.New("a field of the corroborated rules in a record of the own-clock rules")
	}
	if !inRange(s.Floor) {
		return fmt.Errorf("floor is outside (epoch, year %d]", MaxFloorYear)
	}
	if s.BootTime < 0 {
		return errors.New("boot time is negative")
	}
	if s.BootID == "" || len(s.BootID) > maxBootIDLen {
		return errors.New("boot_id is empty or too long")
	}
	return nil
}
