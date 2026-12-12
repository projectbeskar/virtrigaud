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

package answer_test

import (
	"bytes"
	"slices"
	"testing"

	"github.com/projectbeskar/virtrigaud/internal/agent/answer"
	"github.com/projectbeskar/virtrigaud/internal/agent/clockfloor"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	"github.com/projectbeskar/virtrigaud/internal/agent/trust/trusttest"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// TestFencingClock_AgentSignsOnlyClosedAlarms: the agent's alarm words are
// the manager's closed set; a fencing state carries the host's alarms, and
// the agent refuses to sign one outside the set, out of order, or with
// probation.
func TestFencingClock_AgentSignsOnlyClosedAlarms(t *testing.T) {
	if !slices.Equal(clockfloor.AlarmWords(), hostidentity.ClockAlarmWords) {
		t.Fatalf("agent alarms %v, manager %v", clockfloor.AlarmWords(), hostidentity.ClockAlarmWords)
	}
	p := trusttest.NewWithRecord(t, func(r *hostidentity.Record) { r.Mode, r.FenceFloor = hostidentity.ModeFencing, 9 })
	h := testHost(p)
	h.FencingRequested = 1
	h.View.Fencing = &opstore.FencingState{HW: opstore.Epoch{Counter: 9, Holder: make([]byte, 16)}}
	h.ClockAlarms = []string{"clock_disagreement", "clock_floor_lag"}
	a, err := answer.HostAnswer(h)
	if err != nil {
		t.Fatal(err)
	}
	if got := a.GetFencing().GetClockAlarms(); !slices.Equal(got, h.ClockAlarms) {
		t.Fatalf("alarms %v", got)
	}
	if _, err := answer.SignAs(p.HostKey, leafDER(t, p), p.Record, a); err != nil {
		t.Fatalf("sign: %v", err)
	}
	for name, alarms := range map[string][]string{
		"unknown":      {"clock_probation"},
		"out of order": {"clock_floor_lag", "clock_disagreement"},
		"duplicated":   {"clock_floor_lag", "clock_floor_lag"},
	} {
		a.Fencing.ClockAlarms = alarms
		if _, err := answer.SignAs(p.HostKey, leafDER(t, p), p.Record, a); err == nil {
			t.Fatalf("%s alarms signed", name)
		}
	}
	a.Fencing.ClockAlarms = nil
	a.Fencing.ClockProbation, a.Fencing.AppliedCeremonyDigest = true, bytes.Repeat([]byte{1}, 32)
	if _, err := answer.SignAs(p.HostKey, leafDER(t, p), p.Record, a); err != nil {
		t.Fatalf("probation and an applied ceremony: %v", err)
	}
	a.Fencing.AppliedCeremonyDigest = bytes.Repeat([]byte{1}, 31)
	if _, err := answer.SignAs(p.HostKey, leafDER(t, p), p.Record, a); err == nil {
		t.Fatal("a short ceremony digest signed")
	}
	a.Fencing.ClockProbation, a.Fencing.AppliedCeremonyDigest = false, nil

	// A time challenge answer and a time synchronisation answer are built
	// only for a host in fencing mode.
	h.Attested, h.Attestation = true, opstore.Attestation{Session: bytes.Repeat([]byte{3}, 16)}
	if _, err := answer.ChallengeAnswer(answer.Challenge{Host: h, Purpose: providerv1.ChallengePurpose_CHALLENGE_PURPOSE_TIME,
		Nonce: bytes.Repeat([]byte{4}, 16)}); err != nil {
		t.Fatalf("time challenge: %v", err)
	}
	if _, err := answer.AuthorityAnswer(answer.Authority{Host: h, GrantKind: providerv1.GrantKind_GRANT_KIND_TIME_SYNC,
		GrantDigest: bytes.Repeat([]byte{2}, 32), Outcome: providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_REFUSED,
		Reason: opstore.ReasonClockUncorroborated}); err != nil {
		t.Fatalf("time synchronisation answer: %v", err)
	}
	id := trusttest.New(t)
	hi := testHost(id)
	if _, err := answer.AuthorityAnswer(answer.Authority{Host: hi, GrantKind: providerv1.GrantKind_GRANT_KIND_TIME_SYNC,
		GrantDigest: bytes.Repeat([]byte{2}, 32), Outcome: providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_APPLIED}); err == nil {
		t.Fatal("an identity-mode host answered a time synchronisation")
	}
}
