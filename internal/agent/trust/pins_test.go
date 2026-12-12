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

package trust_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/projectbeskar/virtrigaud/internal/agent/trust"
	"github.com/projectbeskar/virtrigaud/internal/operation/grantverify"
)

// The clock-floor reset pin files of the trust configuration.

const (
	pinA = "a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1"
	pinB = "b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2"
)

func TestClockPins_Parse(t *testing.T) {
	reset, err := trust.ParseClockPins([]byte("# reset issuers\n"+pinA+" 2027-06-01T00:00:00Z\n\n"), false)
	if err != nil || len(reset) != 1 || reset[0].Name != "" || len(reset[0].Key) != 32 ||
		!reset[0].NotAfter.Equal(time.Date(2027, 6, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("reset pins: %+v %v", reset, err)
	}
	timePins, err := trust.ParseClockPins([]byte("roughtime-a "+pinA+" 2027-06-01T00:00:00Z\nhsm-b "+pinB+" 2027-06-01T00:00:00Z\n"), true)
	if err != nil || len(timePins) != 2 || timePins[1].Name != "hsm-b" {
		t.Fatalf("time pins: %+v %v", timePins, err)
	}
	for name, tc := range map[string]struct {
		in     string
		isTime bool
	}{
		"short key":       {"a1a1 2027-06-01T00:00:00Z", false},
		"no date":         {pinA, false},
		"bad date":        {pinA + " tomorrow", false},
		"named reset pin": {"x " + pinA + " 2027-06-01T00:00:00Z", false},
		"unnamed time":    {pinA + " 2027-06-01T00:00:00Z", true},
		"bad name":        {"Rough " + pinA + " 2027-06-01T00:00:00Z", true},
		"repeated key":    {pinA + " 2027-06-01T00:00:00Z\n" + pinA + " 2027-07-01T00:00:00Z", false},
		"repeated name":   {"a " + pinA + " 2027-06-01T00:00:00Z\na " + pinB + " 2027-06-01T00:00:00Z", true},
		"too many": {func() string {
			var b strings.Builder
			for i := 0; i <= grantverify.MaxClockPins; i++ {
				k := strings.Repeat("0", 62) + string("0123456789abcdef"[i/16]) + string("0123456789abcdef"[i%16])
				b.WriteString(k + " 2027-06-01T00:00:00Z\n")
			}
			return b.String()
		}(), false},
	} {
		if _, err := trust.ParseClockPins([]byte(tc.in), tc.isTime); err == nil {
			t.Errorf("%s: parsed", name)
		}
	}
}

func TestClockPins_LoadAndAtEnrolment(t *testing.T) {
	dir := t.TempDir()
	pins, err := trust.LoadClockPins(dir, nil)
	if err != nil || len(pins.Reset) != 0 || len(pins.Time) != 0 {
		t.Fatalf("no files: %+v %v", pins, err)
	}
	if err := os.WriteFile(filepath.Join(dir, trust.FileResetPins), []byte(pinA+" 2030-01-01T00:00:00Z\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, trust.FileTimePins),
		[]byte("a "+pinA+" 2026-01-01T00:00:00Z\nb "+pinB+" 2027-01-01T00:00:00Z\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	pins, err = trust.LoadClockPins(dir, nil)
	if err != nil || len(pins.Reset) != 1 || len(pins.Time) != 2 {
		t.Fatalf("load: %+v %v", pins, err)
	}
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	at := pins.AtEnrolment(now)
	if len(at.Time) != 1 || at.Time[0].Name != "b" {
		t.Fatalf("an ended pin is not taken: %+v", at.Time)
	}
	if want := now.Add(grantverify.MaxClockPinPeriod); !at.Reset[0].NotAfter.Equal(want) {
		t.Fatalf("the cryptoperiod is capped at enrolment: %v, want %v", at.Reset[0].NotAfter, want)
	}
	if err := os.WriteFile(filepath.Join(dir, trust.FileTimePins), []byte("garbage\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := trust.LoadClockPins(dir, nil); !errors.Is(err, trust.ErrConfig) {
		t.Fatalf("a malformed file: %v", err)
	}
}
