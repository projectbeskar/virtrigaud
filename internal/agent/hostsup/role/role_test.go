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

package role

import (
	"slices"
	"testing"

	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/config"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/hostsup/hostsuppb"
)

// TestRoleTableComplete: every member of Request.verb is a known verb in
// exactly one role (IDENTIFY in all three); the scope role alone holds the
// scope verbs; the control lane, state-changing and rate-limited sets are
// as designed; every status has a closed reason set of short reasons.
func TestRoleTableComplete(t *testing.T) {
	od := (&pb.Request{}).ProtoReflect().Descriptor().Oneofs().ByName("verb")
	fields := od.Fields()
	if fields.Len() != len(Verbs()) {
		t.Fatalf("Request.verb has %d members, the table %d verbs", fields.Len(), len(Verbs()))
	}
	for i := 0; i < fields.Len(); i++ {
		v := Verb(fields.Get(i).Number()) // #nosec G115 -- field numbers below 50
		if v.String() == "NONE" {
			t.Errorf("field %s (%d) is not a known verb", fields.Get(i).Name(), v)
			continue
		}
		n := 0
		for _, r := range All() {
			if Serves(r, v) {
				n++
			}
		}
		want := 1
		if v == VerbIdentify {
			want = 3
		}
		if n != want {
			t.Errorf("%s served by %d roles, want %d", v, n, want)
		}
	}
	want := map[Role][]Verb{
		Scope: {VerbIdentify, VerbEnsureScope, VerbScopeStatus},
		VMM:   {VerbIdentify, VerbCreateLeaf, VerbKillLeaf, VerbKillHelpers, VerbRemoveLeaf, VerbSpawn, VerbScanVMM, VerbReserveSlot, VerbWait},
		FS:    {VerbIdentify, VerbSetProjectQuota, VerbClearQuota, VerbRelabel},
	}
	for r, verbs := range want {
		got := VerbsOf(r)
		slices.Sort(got)
		slices.Sort(verbs)
		if !slices.Equal(got, verbs) {
			t.Errorf("%s serves %v, want %v", r, got, verbs)
		}
	}
	if Serves(Unknown, VerbIdentify) {
		t.Error("no role serves IDENTIFY")
	}
	var control, changing, limited []Verb
	for _, v := range Verbs() {
		if ControlLane(v) {
			control = append(control, v)
		}
		if StateChanging(v) {
			changing = append(changing, v)
		}
		if _, ok := RateLimit(v); ok {
			limited = append(limited, v)
		}
	}
	if !slices.Equal(control, []Verb{VerbIdentify, VerbEnsureScope, VerbScopeStatus, VerbKillLeaf, VerbKillHelpers, VerbRemoveLeaf}) {
		t.Errorf("control lane = %v", control)
	}
	if !slices.Equal(changing, []Verb{VerbEnsureScope, VerbCreateLeaf, VerbKillLeaf, VerbKillHelpers, VerbRemoveLeaf, VerbSpawn, VerbReserveSlot, VerbSetProjectQuota, VerbClearQuota, VerbRelabel}) {
		t.Errorf("state-changing = %v", changing)
	}
	if !slices.Equal(limited, Verbs()) {
		t.Errorf("rate-limited = %v", limited)
	}
	for _, v := range Verbs() {
		if r, _ := RateLimit(v); StateChanging(v) && v != VerbEnsureScope && r != StateChangingRate {
			t.Errorf("%s: state-changing with rate %+v, want %+v", v, r, StateChangingRate)
		}
	}
	if r, _ := RateLimit(VerbEnsureScope); r != EnsureScopeRate || r.PerSec >= StateChangingRate.PerSec {
		t.Errorf("ENSURE_SCOPE rate %+v", r)
	}
	// Every status has a reason set; every reason fits the wire bound.
	sd := pb.Status(0).Descriptor().Values()
	for i := 0; i < sd.Len(); i++ {
		s := pb.Status(sd.Get(i).Number())
		if _, ok := reasons[s]; !ok {
			t.Errorf("status %s has no reason set", s)
		}
		for _, r := range Reasons(s) {
			if len(r) > 64 {
				t.Errorf("reason %q longer than 64 bytes", r)
			}
		}
	}
	if len(reasons) != sd.Len() {
		t.Errorf("%d reason sets for %d statuses", len(reasons), sd.Len())
	}
	if ValidReason(pb.Status_PEER_REFUSED, "free text") || !ValidReason(pb.Status_BUSY, ReasonRateLimited) {
		t.Error("ValidReason does not follow the table")
	}
}

// TestRoleCapabilities: each role's bounding set is exactly the designed one;
// only the filesystem role keeps its capabilities effective; only the vmm
// role takes descriptors.
func TestRoleCapabilities(t *testing.T) {
	if CapMask(Scope) != 1<<6|1<<7 || CapMask(VMM) != 1<<6|1<<7|1<<8 || CapMask(FS) != 1<<2|1<<3|1<<21 || CapMask(Unknown) != 0 {
		t.Errorf("masks: scope %#x vmm %#x fs %#x", CapMask(Scope), CapMask(VMM), CapMask(FS))
	}
	if KeepsEffective(Scope) || KeepsEffective(VMM) || !KeepsEffective(FS) {
		t.Error("only the filesystem role keeps an effective set")
	}
	if MaxFDs(Scope) != 0 || MaxFDs(FS) != 0 || MaxFDs(VMM) == 0 {
		t.Error("only the vmm role (SPAWN) takes descriptors")
	}
	for _, r := range All() {
		if Parse(r.String()) != r {
			t.Errorf("Parse(%q) != %v", r.String(), r)
		}
	}
	if Parse("root") != Unknown {
		t.Error("an unknown role name parsed")
	}
}

// TestExpectedUnits: every verb accepts the agent's units; only the kill
// and scope status verbs also accept the shutdown units.
func TestExpectedUnits(t *testing.T) {
	u := config.AgentUnits{Default: []string{"vrtg-agent.service"}, ShutdownKill: []string{"vrtg-vm-shutdown.service"}}
	for _, v := range Verbs() {
		got := ExpectedUnits(v, u)
		withShutdown := v == VerbKillLeaf || v == VerbKillHelpers || v == VerbScopeStatus
		want := []string{"vrtg-agent.service"}
		if withShutdown {
			want = append(want, "vrtg-vm-shutdown.service")
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s: %v, want %v", v, got, want)
		}
	}
	// The caller's slice is not modified.
	if len(u.Default) != 1 {
		t.Error("ExpectedUnits changed its input")
	}
}

// TestDeadline: WAIT's connection outlives its longest long-poll, the
// kills' outlive their longest wait, the scope creation and SPAWN have their
// own bounds;
// every other verb has the default; the first message is awaited for less.
func TestDeadline(t *testing.T) {
	for _, v := range Verbs() {
		d := Deadline(v)
		long := v == VerbWait || v == VerbKillLeaf || v == VerbKillHelpers || v == VerbEnsureScope || v == VerbSpawn
		switch {
		case v == VerbWait && d <= MaxWaitTimeout:
			t.Errorf("WAIT deadline %v does not outlive the %v long-poll", d, MaxWaitTimeout)
		case (v == VerbKillLeaf || v == VerbKillHelpers) && d <= MaxKillDeadline:
			t.Errorf("%s deadline %v does not outlive the %v wait", v, d, MaxKillDeadline)
		case v == VerbEnsureScope && d != EnsureScopeDeadline:
			t.Errorf("ENSURE_SCOPE deadline %v", d)
		case v == VerbSpawn && d != SpawnDeadline:
			t.Errorf("SPAWN deadline %v", d)
		case !long && d != DefaultDeadline:
			t.Errorf("%s deadline %v", v, d)
		}
		if FirstMessageTimeout >= d {
			t.Errorf("%s: the first-message wait %v is not shorter than %v", v, FirstMessageTimeout, d)
		}
	}
}

// TestVerbOf reads the verb of a request.
func TestVerbOf(t *testing.T) {
	if VerbOf(&pb.Request{Verb: &pb.Request_Wait{Wait: &pb.Wait{}}}) != VerbWait || VerbOf(&pb.Request{}) != VerbNone || VerbOf(nil) != VerbNone {
		t.Error("VerbOf")
	}
	var _ protoreflect.FieldNumber = protoreflect.FieldNumber(VerbIdentify)
}
