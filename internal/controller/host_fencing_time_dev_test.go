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

package controller

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/projectbeskar/virtrigaud/internal/agent/answer"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	"github.com/projectbeskar/virtrigaud/internal/agent/trust/trusttest"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// fakeTimeSyncer is a Provider client whose time challenges and time
// synchronisations are answered by a fencing-mode host signing with the
// agent's answer code.
type fakeTimeSyncer struct {
	contracts.HostAuthorityCaller
	t  *testing.T
	f  *activationFixture
	hw opstore.Epoch
	// alarms are the clock alarms the host reports; outcome and reason its
	// answer to a time synchronisation; noChallenge refuses challenges.
	alarms      []string
	outcome     providerv1.AuthorityOutcome
	reason      string
	noChallenge bool
	// applied is the applied ceremony digest the host reports.
	applied []byte
	queries []contracts.ChallengeQuery
	orders      []contracts.TimeSyncOrder
}

func (s *fakeTimeSyncer) host(nonce []byte) answer.Host {
	p := s.f.p
	v := opstore.HostView{Enrolment: &opstore.ActiveEnrolment{ProviderUID: trusttest.ProviderUID, HostID: trusttest.HostName,
		StartEpoch: 1, ID: p.Record.EnrolmentID, InstallID: p.Record.InstallID}, Position: journal.Position{Seq: 7},
		Fencing: &opstore.FencingState{HW: s.hw, MinGeneration: 1, AppliedCeremonyDigest: bytes.Clone(s.applied)}}
	v.Position.StoreID[0], v.Position.Head[0] = 1, 2
	return answer.Host{Nonce: nonce, View: v, HostID: trusttest.HostName, Record: p.Record, State: providerv1.AgentState_AGENT_STATE_READY,
		AgentVersion: "test", JournalSchemaVersion: 4, ClockFloor: time.Unix(1700000000, 0), Now: time.Now(), ClockAlarms: s.alarms,
		Attested: true, Attestation: opstore.Attestation{Session: s.f.rec.AttestationID[:], Mark: v.Position}}
}

func (s *fakeTimeSyncer) Challenge(_ context.Context, q contracts.ChallengeQuery) (contracts.AuthorityRead, error) {
	s.queries = append(s.queries, q)
	if s.noChallenge {
		return contracts.AuthorityRead{}, errors.New("the host is unavailable")
	}
	nonce := make([]byte, 16)
	_, _ = rand.Read(nonce)
	h := s.host(nonce)
	h.FencingRequested = q.FencingVersion
	a, err := answer.ChallengeAnswer(answer.Challenge{Host: h, Purpose: q.Purpose, Nonce: bytes.Repeat([]byte{0x7c}, 16)})
	require.NoError(s.t, err)
	blob, err := answer.SignAs(s.f.p.HostKey, s.f.cert, s.f.p.Record, a)
	require.NoError(s.t, err)
	return contracts.AuthorityRead{SignedRead: contracts.SignedRead{Nonce: nonce, Answer: &contracts.SignedAnswer{BodyType: blob.GetBodyType(),
		Body: blob.GetBody(), Signature: blob.GetSignature(), SignerCertificate: blob.GetSignerCertificate()}}}, nil
}

func (s *fakeTimeSyncer) TimeSync(_ context.Context, o contracts.TimeSyncOrder) (contracts.AuthorityRead, error) {
	s.orders = append(s.orders, o)
	nonce := make([]byte, 16)
	_, _ = rand.Read(nonce)
	digest := bytes.Repeat([]byte{9}, 32)
	a, err := answer.AuthorityAnswer(answer.Authority{Host: s.host(nonce), GrantKind: providerv1.GrantKind_GRANT_KIND_TIME_SYNC,
		GrantDigest: digest, Outcome: s.outcome, Reason: s.reason})
	require.NoError(s.t, err)
	blob, err := answer.SignAs(s.f.p.HostKey, s.f.cert, s.f.p.Record, a)
	require.NoError(s.t, err)
	return contracts.AuthorityRead{SignedRead: contracts.SignedRead{Nonce: nonce, Answer: &contracts.SignedAnswer{BodyType: blob.GetBodyType(),
		Body: blob.GetBody(), Signature: blob.GetSignature(), SignerCertificate: blob.GetSignerCertificate()}}, GrantDigest: digest}, nil
}

func (f *activationFixture) timeSyncer(t *testing.T) *fakeTimeSyncer {
	return &fakeTimeSyncer{t: t, f: f, hw: opstore.Epoch{Counter: f.term.Counter, Holder: f.term.Holder},
		outcome: providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_APPLIED}
}

func (f *activationFixture) timeSync(s *fakeTimeSyncer) error {
	err := f.h.timeSync(context.Background(), f.provider, s, trusttest.HostName, f.tr, f.rec.StoreID)
	f.h.afterTimeSync(f.provider, trusttest.HostName, f.p.Record.EnrolmentID, err)
	return err
}

func (f *activationFixture) due() bool {
	return f.h.timeSyncDue(f.provider, trusttest.HostName, f.p.Record.EnrolmentID)
}

func (f *activationFixture) overdue() int { return f.h.clockOverdueHosts(context.Background()) }

// TestFencingManager_TimeSyncCorroborates: the manager asks the host for a
// time challenge with its fencing state, sends a time synchronisation at the
// term's epoch (never the enrolment's) naming the challenge, verifies the
// answer, and defers the next one by an hour; a refused one is retried after
// a minute.
func TestFencingManager_TimeSyncCorroborates(t *testing.T) {
	f := newActivationFixture(t)
	f.tr.Enrolment.Epoch.Counter = 3 // the enrolment's epoch is not the term's
	s := f.timeSyncer(t)
	require.True(t, f.due())
	require.False(t, f.due(), "an attempt in progress defers the next")
	require.NoError(t, f.timeSync(s))
	require.Len(t, s.queries, 1)
	assert.Equal(t, providerv1.ChallengePurpose_CHALLENGE_PURPOSE_TIME, s.queries[0].Purpose)
	assert.Equal(t, hostFencingStateVersion, s.queries[0].FencingVersion)
	require.Len(t, s.orders, 1)
	o := s.orders[0]
	assert.Equal(t, f.term.Counter, o.Epoch.Counter, "the term's epoch")
	assert.Equal(t, f.term.Holder, o.Epoch.Holder)
	assert.Equal(t, bytes.Repeat([]byte{0x7c}, 16), o.ChallengeNonce, "the challenge's nonce")
	assert.Equal(t, f.p.Record.EnrolmentID, o.EnrolmentID)

	f.now = f.now.Add(59 * time.Minute)
	assert.False(t, f.due(), "an applied one defers the next by an hour")
	f.now = f.now.Add(time.Minute)
	assert.True(t, f.due())

	// Refused uncorroborated: an error, retried after a minute.
	s.outcome, s.reason = providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_REFUSED, opstore.ReasonClockUncorroborated
	require.Error(t, f.timeSync(s))
	f.now = f.now.Add(timeSyncRetry)
	assert.True(t, f.due())

	// Held: nothing is sent.
	f.h.Fencing = &fakeFencingAuthority{}
	n := len(s.queries)
	require.Error(t, f.timeSync(s))
	assert.Len(t, s.queries, n)
}

// TestFencingManager_ClockOverdue: a host whose clock floor has had no applied
// corroboration for three hours, or that reports the overdue alarm, is in
// the ClockCorroborationOverdue condition; an applied time synchronisation
// ends it; a refused one does not.
func TestFencingManager_ClockOverdue(t *testing.T) {
	f := newActivationFixture(t)
	s := f.timeSyncer(t)
	require.True(t, f.due())
	assert.Equal(t, 0, f.overdue())
	f.now = f.now.Add(clockCorroborationOverdueAfter + time.Second)
	assert.Equal(t, 1, f.overdue(), "three hours without a corroboration")
	s.outcome, s.reason = providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_REFUSED, opstore.ReasonClockUncorroborated
	require.Error(t, f.timeSync(s))
	assert.Equal(t, 1, f.overdue(), "a refused time synchronisation corroborates nothing")
	s.outcome, s.reason = providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_APPLIED, ""
	require.NoError(t, f.timeSync(s))
	assert.Equal(t, 0, f.overdue())

	// The host's own alarm counts, even right after an applied one, until
	// the next applied one.
	s.alarms = []string{"clock_corroboration_overdue"}
	s.outcome, s.reason = providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_REFUSED, opstore.ReasonEpochNotActivated
	require.Error(t, f.timeSync(s))
	assert.Equal(t, 1, f.overdue(), "the host reports the alarm")
	s.alarms, s.outcome, s.reason = nil, providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_APPLIED, ""
	require.NoError(t, f.timeSync(s))
	assert.Equal(t, 0, f.overdue())
}

// TestFencingManager_TimeSyncBackoff: after attempts that do not apply the
// wait doubles from a minute up to fifteen minutes (well below the overdue
// mark), and an applied one resets it; time synchronisations draw on their
// own token bucket, so an exhausted activation bucket does not stop them.
func TestFencingManager_TimeSyncBackoff(t *testing.T) {
	f := newActivationFixture(t)
	s := f.timeSyncer(t)
	s.outcome, s.reason = providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_REFUSED, opstore.ReasonClockUncorroborated
	for _, wait := range []time.Duration{1, 2, 4, 8, 15, 15} {
		require.True(t, f.due())
		require.Error(t, f.timeSync(s))
		f.now = f.now.Add(wait*time.Minute - time.Second)
		assert.False(t, f.due(), "before %s", wait*time.Minute)
		f.now = f.now.Add(time.Second)
	}
	assert.Less(t, timeSyncMaxBackoff, clockCorroborationOverdueAfter/4)
	s.outcome, s.reason = providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_APPLIED, ""
	require.True(t, f.due())
	require.NoError(t, f.timeSync(s))
	s.outcome, s.reason = providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_REFUSED, opstore.ReasonClockUncorroborated
	f.now = f.now.Add(timeSyncInterval)
	require.True(t, f.due())
	require.Error(t, f.timeSync(s))
	f.now = f.now.Add(timeSyncRetry)
	assert.True(t, f.due(), "an applied one reset the wait")

	drained := 0
	for f.h.buckets.allow(trafficActivation, f.now) {
		drained++
	}
	require.Positive(t, drained)
	s.outcome, s.reason = providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_APPLIED, ""
	n := len(s.orders)
	require.NoError(t, f.timeSync(s), "the activation bucket is not the time synchronisation's")
	assert.Len(t, s.orders, n+1)
}

// TestFencingManager_ClockGaugeWhileHeld: the overdue gauge is recomputed from
// the driver's steps, at most every 30 seconds, even while no host is
// corroborated (a held Provider).
func TestFencingManager_ClockGaugeWhileHeld(t *testing.T) {
	f := newActivationFixture(t)
	require.True(t, f.due())
	f.h.Fencing = &fakeFencingAuthority{}
	f.now = f.now.Add(clockCorroborationOverdueAfter + time.Minute)
	f.h.maybeRecordClockMetrics(context.Background())
	assert.True(t, f.h.fencingOf(f.provider, trusttest.HostName).overdueLogged, "recomputed and logged while held")
	f.h.updateFencing(f.provider, trusttest.HostName, func(st *hostFencingState) { st.corroboratedAt = f.now })
	f.h.maybeRecordClockMetrics(context.Background())
	assert.True(t, f.h.fencingOf(f.provider, trusttest.HostName).overdueLogged, "not again within 30 seconds")
	f.now = f.now.Add(clockMetricsEvery)
	f.h.maybeRecordClockMetrics(context.Background())
	assert.False(t, f.h.fencingOf(f.provider, trusttest.HostName).overdueLogged)
}
