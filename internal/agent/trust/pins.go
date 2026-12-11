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

package trust

import (
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"
	"time"

	"github.com/projectbeskar/virtrigaud/internal/operation/grantverify"
)

// The clock-floor reset pins (host-scoped fencing, development builds): two
// optional files of the trust configuration, in the host's signed image.
// A fencing-mode enrolment takes them when it starts (opstore keeps them
// with the enrolment), so a later image cannot widen what an enrolment
// trusts.
const (
	// FileResetPins lists the reset issuer pins, one per line:
	// "<SHA-256 of the issuer's DER SubjectPublicKeyInfo, 64 hex digits>
	// <end of its cryptoperiod, RFC 3339>".
	FileResetPins = "reset-pins"
	// FileTimePins lists the authenticated time source pins, one per line:
	// "<source name> <Ed25519 public key, 64 hex digits> <end of its
	// cryptoperiod, RFC 3339>". The name is the one reset records and time
	// proofs use.
	FileTimePins = "time-pins"
)

// ClockPins are the clock-floor reset pins of a trust configuration.
type ClockPins struct {
	// Reset are the reset issuer pins.
	Reset []grantverify.ClockPin
	// Time are the time source pins.
	Time []grantverify.ClockPin
}

// LoadClockPins reads the optional pin files of the trust configuration in
// dir with read. A missing file is no pin of that role; a file that does not
// parse is refused.
func LoadClockPins(dir string, read func(string) ([]byte, error)) (ClockPins, error) {
	if read == nil {
		read = ReadFile
	}
	var out ClockPins
	for _, f := range []struct {
		name string
		time bool
		dst  *[]grantverify.ClockPin
	}{{FileResetPins, false, &out.Reset}, {FileTimePins, true, &out.Time}} {
		b, err := read(filepath.Join(dir, f.name))
		switch {
		case errors.Is(err, fs.ErrNotExist):
			continue
		case err != nil:
			return ClockPins{}, fmt.Errorf("%w: read %s: %v", ErrConfig, f.name, err)
		}
		pins, err := ParseClockPins(b, f.time)
		if err != nil {
			return ClockPins{}, fmt.Errorf("%w: %s: %v", ErrConfig, f.name, err)
		}
		*f.dst = pins
	}
	return out, nil
}

// ParseClockPins parses a pin file (FileResetPins, or FileTimePins when
// isTime is set). Blank lines and lines starting with '#' are ignored. It
// refuses a malformed line, a repeated key or name, and more than
// grantverify.MaxClockPins pins.
func ParseClockPins(b []byte, isTime bool) ([]grantverify.ClockPin, error) {
	var out []grantverify.ClockPin
	for i, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		p, err := parseClockPin(strings.Fields(line), isTime)
		if err != nil {
			return nil, fmt.Errorf("line %d: %w", i+1, err)
		}
		for _, q := range out {
			if string(q.Key) == string(p.Key) || (isTime && q.Name == p.Name) {
				return nil, fmt.Errorf("line %d: a repeated pin", i+1)
			}
		}
		out = append(out, p)
	}
	if len(out) > grantverify.MaxClockPins {
		return nil, fmt.Errorf("%d pins, at most %d", len(out), grantverify.MaxClockPins)
	}
	return out, nil
}

// parseClockPin parses one pin line's fields.
func parseClockPin(fields []string, isTime bool) (grantverify.ClockPin, error) {
	var p grantverify.ClockPin
	want := 2
	if isTime {
		want = 3
	}
	if len(fields) != want {
		return p, fmt.Errorf("%d fields, not %d", len(fields), want)
	}
	if isTime {
		if !grantverify.ValidTimeSourceName(fields[0]) {
			return p, errors.New("the time source name is not 1 to 64 lower-case letters, digits, '-' and '.'")
		}
		p.Name, fields = fields[0], fields[1:]
	}
	key, err := hex.DecodeString(fields[0])
	if err != nil || len(key) != grantverify.ClockPinKeyLen {
		return p, fmt.Errorf("the key is not %d bytes of hex", grantverify.ClockPinKeyLen)
	}
	until, err := time.Parse(time.RFC3339, fields[1])
	if err != nil {
		return p, errors.New("the end of the cryptoperiod is not an RFC 3339 time")
	}
	p.Key, p.NotAfter = key, until.UTC()
	return p, nil
}

// AtEnrolment returns the pins an enrolment made at now takes: each pin's
// cryptoperiod ends at most grantverify.MaxClockPinPeriod after now, and a
// pin whose cryptoperiod has ended is dropped.
func (c ClockPins) AtEnrolment(now time.Time) ClockPins {
	limit := func(in []grantverify.ClockPin) []grantverify.ClockPin {
		var out []grantverify.ClockPin
		for _, p := range in {
			if !p.Current(now) {
				continue
			}
			if end := now.Add(grantverify.MaxClockPinPeriod); p.NotAfter.After(end) {
				p.NotAfter = end
			}
			p.Key = append([]byte(nil), p.Key...)
			out = append(out, p)
		}
		return out
	}
	return ClockPins{Reset: limit(c.Reset), Time: limit(c.Time)}
}
