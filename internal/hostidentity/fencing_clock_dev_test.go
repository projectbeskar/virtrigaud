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

package hostidentity_test

import (
	"bytes"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/projectbeskar/virtrigaud/internal/agent/answer"
	"github.com/projectbeskar/virtrigaud/internal/agent/clockfloor"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	"github.com/projectbeskar/virtrigaud/internal/agent/trust/trusttest"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// The clock floor fields of a fencing-mode host's answers, as the manager
// verifies them: time challenges and time synchronisation answers, the
// alarm set's closed set and order, and no probation.

// clockHostAnswer is a signed host answer of the fencing host of f whose
// fencing state is edited by edit after the agent built it.
func clockHostAnswer(t *testing.T, f *answerFixture, alarms []string, edit func(*providerv1.HostFencingState)) *providerv1.SignedBlob {
	t.Helper()
	v := opstore.HostView{
		Enrolment: &opstore.ActiveEnrolment{ProviderUID: trusttest.ProviderUID, HostID: trusttest.HostName, StartEpoch: 1,
			ID: f.pki.Record.EnrolmentID, InstallID: f.pki.Record.InstallID},
		Position: journal.Position{Seq: 7},
		Fencing:  &opstore.FencingState{HW: opstore.Epoch{Counter: 9, Holder: make([]byte, 16)}, MinGeneration: 1},
	}
	v.Position.StoreID[0], v.Position.Head[0] = 1, 2
	ha, err := answer.HostAnswer(answer.Host{Nonce: f.nonce, View: v, HostID: trusttest.HostName, Record: f.pki.Record,
		State: providerv1.AgentState_AGENT_STATE_READY, AgentVersion: "test", JournalSchemaVersion: 4,
		ClockFloor: time.Unix(1700000000, 0), Now: time.Now(), FencingRequested: 1, ClockAlarms: alarms})
	require.NoError(t, err)
	if edit == nil {
		return f.signFencing(t, ha)
	}
	edit(ha.GetFencing())
	raw, err := proto.MarshalOptions{Deterministic: true}.Marshal(ha)
	require.NoError(t, err)
	return signRaw(t, f.pki.HostKey, f.cert, hostidentity.BodyTypeHostAnswer, raw)
}

func TestFencingClock_AlarmWordsMatchAgent(t *testing.T) {
	assert.Equal(t, clockfloor.AlarmWords(), hostidentity.ClockAlarmWords)
	assert.Contains(t, hostidentity.ClockAlarmWords, hostidentity.ClockAlarmCorroborationOverdue)
}

func TestFencingClock_StateAlarmsVerified(t *testing.T) {
	f := fencingFixture(t)
	e := f.exp(hostidentity.BodyTypeHostAnswer)
	e.FencingMode, e.FencingVersion = true, 1

	got, err := hostidentity.VerifyAnswer(clockHostAnswer(t, f, []string{"clock_corroboration_overdue", "clock_floor_lag"}, nil), e)
	require.NoError(t, err)
	assert.Equal(t, []string{"clock_corroboration_overdue", "clock_floor_lag"}, got.Host.GetFencing().GetClockAlarms())

	for name, edit := range map[string]func(*providerv1.HostFencingState){
		"unknown alarm": func(s *providerv1.HostFencingState) { s.ClockAlarms = []string{"clock_probation"} },
		"out of order": func(s *providerv1.HostFencingState) {
			s.ClockAlarms = []string{"clock_floor_lag", "clock_disagreement"}
		},
		"duplicated":     func(s *providerv1.HostFencingState) { s.ClockAlarms = []string{"clock_floor_lag", "clock_floor_lag"} },
		"short ceremony": func(s *providerv1.HostFencingState) { s.AppliedCeremonyDigest = bytes.Repeat([]byte{1}, 31) },
		"upper-case one": func(s *providerv1.HostFencingState) { s.ClockAlarms = []string{"ClockFloorLag"} },
	} {
		_, err := hostidentity.VerifyAnswer(clockHostAnswer(t, f, nil, edit), e)
		require.ErrorIs(t, err, hostidentity.ErrAnswer, name)
	}
	// Clock probation and the digest of the ceremony applied last are the
	// host's to report.
	_, err = hostidentity.VerifyAnswer(clockHostAnswer(t, f, nil, func(s *providerv1.HostFencingState) {
		s.ClockProbation, s.AppliedCeremonyDigest = true, bytes.Repeat([]byte{1}, 32)
	}), e)
	require.NoError(t, err)
}

func TestFencingClock_TimeSyncAnswers(t *testing.T) {
	f := fencingFixture(t)
	digest := bytes.Repeat([]byte{7}, 32)
	ts := func(outcome providerv1.AuthorityOutcome, reason string) *providerv1.AuthorityAnswer {
		return &providerv1.AuthorityAnswer{Context: f.ctx(), GrantKind: int32(providerv1.GrantKind_GRANT_KIND_TIME_SYNC),
			GrantDigest: digest, Outcome: outcome, OutcomeReason: reason}
	}
	e := f.exp(hostidentity.BodyTypeAuthorityAnswer)
	e.FencingMode, e.GrantKind, e.GrantDigest = true, providerv1.GrantKind_GRANT_KIND_TIME_SYNC, digest
	for _, a := range []*providerv1.AuthorityAnswer{
		ts(providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_APPLIED, ""),
		ts(providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_REFUSED, hostidentity.AuthorityReasonClockUncorroborated),
		ts(providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_REFUSED, "EPOCH_NOT_ACTIVATED"),
	} {
		_, err := hostidentity.VerifyAnswer(f.signFencing(t, a), e)
		require.NoError(t, err, a.GetOutcomeReason())
	}
	// Activation fields in a time synchronisation answer are refused.
	bad := ts(providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_APPLIED, "")
	bad.Hw = &providerv1.FencingEpoch{Counter: 9, Holder: bytes.Repeat([]byte{1}, 16)}
	raw, err := proto.MarshalOptions{Deterministic: true}.Marshal(bad)
	require.NoError(t, err)
	_, err = hostidentity.VerifyAnswer(signRaw(t, f.pki.HostKey, f.cert, hostidentity.BodyTypeAuthorityAnswer, raw), e)
	require.ErrorIs(t, err, hostidentity.ErrAnswer)

	// A host in identity mode never answers a time synchronisation, and
	// never signs the clock reason.
	g := newAnswerFixture(t)
	ei := g.exp(hostidentity.BodyTypeAuthorityAnswer)
	ei.GrantKind, ei.GrantDigest = providerv1.GrantKind_GRANT_KIND_TIME_SYNC, digest
	a := &providerv1.AuthorityAnswer{Context: g.ctx(), GrantKind: int32(providerv1.GrantKind_GRANT_KIND_TIME_SYNC), GrantDigest: digest,
		Outcome: providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_APPLIED}
	raw, err = proto.MarshalOptions{Deterministic: true}.Marshal(a)
	require.NoError(t, err)
	_, err = hostidentity.VerifyAnswer(signRaw(t, g.pki.HostKey, g.cert, hostidentity.BodyTypeAuthorityAnswer, raw), ei)
	require.ErrorIs(t, err, hostidentity.ErrAnswer)
}

func TestFencingClock_TimeChallengeAnswer(t *testing.T) {
	f := fencingFixture(t)
	v := opstore.HostView{
		Enrolment: &opstore.ActiveEnrolment{ProviderUID: trusttest.ProviderUID, HostID: trusttest.HostName, StartEpoch: 1,
			ID: f.pki.Record.EnrolmentID, InstallID: f.pki.Record.InstallID},
		Position: journal.Position{Seq: 7},
		Fencing:  &opstore.FencingState{HW: opstore.Epoch{Counter: 9, Holder: make([]byte, 16)}, MinGeneration: 1},
	}
	v.Position.StoreID[0], v.Position.Head[0] = 1, 2
	host := answer.Host{Nonce: f.nonce, View: v, HostID: trusttest.HostName, Record: f.pki.Record,
		State: providerv1.AgentState_AGENT_STATE_READY, AgentVersion: "test", JournalSchemaVersion: 4,
		ClockFloor: time.Unix(1700000000, 0), Now: time.Now(), FencingRequested: 1,
		Attested: true, Attestation: opstore.Attestation{Session: bytes.Repeat([]byte{3}, 16), Mark: v.Position}}
	ca, err := answer.ChallengeAnswer(answer.Challenge{Host: host, Purpose: providerv1.ChallengePurpose_CHALLENGE_PURPOSE_TIME,
		Nonce: bytes.Repeat([]byte{5}, 16)})
	require.NoError(t, err)
	e := f.exp(hostidentity.BodyTypeChallengeAnswer)
	e.FencingMode, e.FencingVersion, e.ChallengePurpose = true, 1, providerv1.ChallengePurpose_CHALLENGE_PURPOSE_TIME
	_, err = hostidentity.VerifyAnswer(f.signFencing(t, ca), e)
	require.NoError(t, err)

	// A RESET challenge answer verifies like a time challenge's.
	ca.Purpose = providerv1.ChallengePurpose_CHALLENGE_PURPOSE_RESET
	raw, err := proto.MarshalOptions{Deterministic: true}.Marshal(ca)
	require.NoError(t, err)
	e.ChallengePurpose = providerv1.ChallengePurpose_CHALLENGE_PURPOSE_RESET
	_, err = hostidentity.VerifyAnswer(signRaw(t, f.pki.HostKey, f.cert, hostidentity.BodyTypeChallengeAnswer, raw), e)
	require.NoError(t, err)

	// The agent of an identity-mode host builds no time challenge answer.
	g := newAnswerFixture(t)
	host.Record = g.pki.Record
	host.FencingRequested = 0
	host.View.Fencing = nil
	_, err = answer.ChallengeAnswer(answer.Challenge{Host: host, Purpose: providerv1.ChallengePurpose_CHALLENGE_PURPOSE_TIME,
		Nonce: bytes.Repeat([]byte{5}, 16)})
	require.Error(t, err)
}
