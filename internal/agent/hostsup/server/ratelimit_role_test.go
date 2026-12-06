//go:build virtrigaud_dev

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

package server

import (
	"testing"
	"time"

	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/role"
)

// TestLimiterStateChangingRoleCap: the state-changing verbs of a role
// share a cap on top of their own buckets, so the always-written audit
// records of the whole role stay bounded: once the verbs together used the
// role's burst, a verb whose own bucket is full is refused too, and a
// refusal by the role's cap gives the verb's own token back; reads are not
// affected; the cap refills at its own rate.
func TestLimiterStateChangingRoleCap(t *testing.T) {
	c := &clock{t: time.Unix(1_800_000_000, 0)}
	l := NewLimiter(c.now)
	per, cap := role.StateChangingRate, role.StateChangingRoleRate
	if cap.PerSec > per.PerSec*3 || cap.Burst <= per.Burst {
		t.Fatalf("the role cap %+v is not tighter than three verbs' rates %+v together, or not above one verb's burst", cap, per)
	}
	used := 0
	for _, v := range []role.Verb{role.VerbSetProjectQuota, role.VerbClearQuota} {
		for i := 0; i < per.Burst && used < cap.Burst; i++ {
			if !l.Allow(v) {
				t.Fatalf("%s refused after %d requests of the role", v, used)
			}
			used++
		}
	}
	if used != cap.Burst {
		t.Fatalf("the test used %d of the role's burst %d", used, cap.Burst)
	}
	if l.Allow(role.VerbRelabel) {
		t.Fatal("a state-changing verb with a full bucket of its own was served past the role's cap")
	}
	if !l.Allow(role.VerbIdentify) {
		t.Error("a read was refused by the state-changing cap")
	}
	c.add(time.Second)
	for i := 0; i < cap.PerSec; i++ {
		if !l.Allow(role.VerbRelabel) {
			t.Fatalf("RELABEL refused after the role's cap refilled (request %d)", i)
		}
	}
	if l.Allow(role.VerbRelabel) {
		t.Error("the role's cap did not refill at its own rate")
	}
	// The refusals gave RELABEL's tokens back: its own bucket holds its
	// burst minus exactly what was served.
	l.mu.Lock()
	got := l.buckets[role.VerbRelabel].tokens
	l.mu.Unlock()
	if want := float64(per.Burst - cap.PerSec); got != want {
		t.Errorf("RELABEL's own bucket holds %.0f tokens, want %.0f", got, want)
	}
}
