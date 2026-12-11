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

// Package report decodes the launcher's report records (development builds
// only, through its users; the layout is cmd/vrtg-launcher/report.h).
//
// The launcher writes fixed 128-byte little-endian records to its report
// pipe: a ready record once every step up to the seccomp load succeeded,
// and an error record {step, errno} for a failing step, after which it
// exits 127. ExecAttempted interprets the stream a helper read until the
// pipe's end.
//
// A ready record followed by the pipe's end means only that the launcher
// attempted the exec and reported no error: the report pipe is
// close-on-exec, so a successful exec closes it, but so would the
// launcher's death after the ready record. The record's filter digest is
// the filter the launcher was compiled to load, not one read back from the
// kernel. A helper must corroborate the outcome with the process's own
// state (a pidfd of the unreaped child, its exit status, a readiness sample
// of its credentials) before treating the workload as running.
package report

import (
	"encoding/binary"
	"errors"
	"fmt"
)

// Size is the size of a record.
const Size = 128

// Magic is the record magic ("VRTL" little-endian).
const Magic = 0x4c545256

// Format is the record format version.
const Format = 1

// Kind is a record kind.
type Kind uint16

// The record kinds.
const (
	// KindReady: every step up to the seccomp load succeeded (the
	// filter named is the one the launcher was compiled to load).
	KindReady Kind = 1
	// KindError: a step failed.
	KindError Kind = 2
)

// FlagTestBuild marks a record of the unprivileged test build.
const FlagTestBuild = 1

// StepReport is the step that writes the ready record; StepExec the exec.
const (
	// StepReport is the ready report's step.
	StepReport = 14
	// StepExec is the exec's step.
	StepExec = 17
)

// Record is one decoded record.
type Record struct {
	// Kind, Step and Errno: what happened.
	Kind  Kind
	Step  uint32
	Errno int32
	// LauncherVersion is the launcher's version.
	LauncherVersion uint32
	// ProfileID and ProfileVersion name the profile (ready records).
	ProfileID, ProfileVersion uint16
	// FilterSHA256 is the loaded filter's digest.
	FilterSHA256 [32]byte
	// LandlockABI is the Landlock ABI enforced (0: none).
	LandlockABI uint32
	// UID, GID and NGroups are the target credentials.
	UID, GID, NGroups uint32
	// RlimitsApplied has a bit per RLIMIT_* resource set.
	RlimitsApplied uint32
	// CapLastCap is the host's last capability number.
	CapLastCap uint32
	// NFDs is the number of profile fds.
	NFDs uint32
	// Flags are record flags.
	Flags uint32
	// SGID is the supplementary group (NGroups 1), else 0.
	SGID uint32
	// NAssets is the number of assets handed after the profile fds.
	NAssets uint32
}

// Decode splits a report stream into records.
func Decode(b []byte) ([]Record, error) {
	if len(b)%Size != 0 {
		return nil, fmt.Errorf("report stream of %d bytes is not a whole number of records", len(b))
	}
	var out []Record
	le := binary.LittleEndian
	for off := 0; off < len(b); off += Size {
		r := b[off : off+Size]
		if le.Uint32(r[0:]) != Magic || le.Uint16(r[4:]) != Format {
			return nil, errors.New("report record with a bad magic or format")
		}
		rec := Record{
			Kind: Kind(le.Uint16(r[6:])), Step: le.Uint32(r[8:]), Errno: int32(le.Uint32(r[12:])), // #nosec G115 -- errno is a signed 32-bit field on the wire
			LauncherVersion: le.Uint32(r[16:]), ProfileID: le.Uint16(r[20:]), ProfileVersion: le.Uint16(r[22:]),
			LandlockABI: le.Uint32(r[56:]), UID: le.Uint32(r[60:]), GID: le.Uint32(r[64:]),
			NGroups: le.Uint32(r[68:]), RlimitsApplied: le.Uint32(r[72:]), CapLastCap: le.Uint32(r[76:]),
			NFDs: le.Uint32(r[80:]), Flags: le.Uint32(r[84:]), SGID: le.Uint32(r[88:]), NAssets: le.Uint32(r[92:]),
		}
		copy(rec.FilterSHA256[:], r[24:56])
		if rec.Kind != KindReady && rec.Kind != KindError {
			return nil, fmt.Errorf("report record of unknown kind %d", rec.Kind)
		}
		out = append(out, rec)
	}
	return out, nil
}

// ExecAttempted interprets a complete report stream (read until the pipe's
// end). Exactly one ready record and nothing else means the exec was
// attempted and no error was reported: it returns that record, whose
// FilterSHA256 is the intended filter. That is not proof the workload runs
// (see the package comment): the caller corroborates it with the process's
// state. Anything else (an error record, a missing ready record, extra
// records) is a failure, with the failing step's error when one was
// reported.
func ExecAttempted(recs []Record) (*Record, error) {
	if len(recs) == 1 && recs[0].Kind == KindReady && recs[0].Step == StepReport {
		return &recs[0], nil
	}
	for _, r := range recs {
		if r.Kind == KindError {
			return nil, &StepError{Step: r.Step, Errno: r.Errno}
		}
	}
	return nil, fmt.Errorf("launcher report: %d record(s) and no outcome", len(recs))
}

// StepError is a launcher step's failure.
type StepError struct {
	// Step is the failing step.
	Step uint32
	// Errno is its errno.
	Errno int32
}

// Error renders the failure.
func (e *StepError) Error() string {
	return fmt.Sprintf("launcher step %d failed: errno %d", e.Step, e.Errno)
}
