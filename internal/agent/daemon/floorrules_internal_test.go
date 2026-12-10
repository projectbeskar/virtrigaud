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

package daemon

import (
	"errors"
	"testing"
	"time"

	"github.com/projectbeskar/virtrigaud/internal/agent/answer"
	"github.com/projectbeskar/virtrigaud/internal/agent/clockfloor"
	"github.com/projectbeskar/virtrigaud/internal/agent/config"
	"github.com/projectbeskar/virtrigaud/internal/agent/trust"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
)

// TestFloorRulesFollowTheEnrolmentMode: the clock floor follows the
// corroborated rules exactly for a host enrolled in fencing mode in a
// development build; a release build never does. A reload that would change
// the rules is refused as a refused re-enrolment.
func TestFloorRulesFollowTheEnrolmentMode(t *testing.T) {
	d := &daemon{}
	fencing := &trust.Identity{Record: hostidentity.Record{Mode: hostidentity.ModeFencing}}
	identity := &trust.Identity{Record: hostidentity.Record{Mode: hostidentity.ModeIdentity}}
	if got, want := d.corroboratedFloor(fencing), config.DevBuild && answer.FencingMode(fencing.Record); got != want {
		t.Fatalf("fencing mode: corroborated %v, want %v", got, want)
	}
	if d.corroboratedFloor(identity) || d.corroboratedFloor(nil) {
		t.Fatal("an identity-mode host, or none, follows the corroborated rules")
	}
	if !config.DevBuild && d.corroboratedFloor(fencing) {
		t.Fatal("a release build follows the corroborated rules")
	}
	if !errors.Is(errFloorRulesChanged, errReenrolmentRefused) || reloadRefusalReason(errFloorRulesChanged) != ReasonReenrolmentRefused {
		t.Fatalf("a reload that changes the floor's rules: %v", reloadRefusalReason(errFloorRulesChanged))
	}
}

// TestCorroboratorWithoutFloor: an agent without a clock floor stamps
// nothing that corroborates, plans no catch-up and raises no alarm.
func TestCorroboratorWithoutFloor(t *testing.T) {
	a := &agentState{}
	if a.Stamp().OK {
		t.Fatal("a stamp without a floor corroborates")
	}
	if _, err := a.BeginCatchUp(clockfloor.Stamp{}, time.Now()); !errors.Is(err, errNoCorroboratedFloor) {
		t.Fatalf("catch-up without a floor: %v", err)
	}
	if a.Alarms() != 0 {
		t.Fatal("alarms without a floor")
	}
}
