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

package server_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/projectbeskar/virtrigaud/internal/agent/answer"
	"github.com/projectbeskar/virtrigaud/internal/agent/clockfloor"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	"github.com/projectbeskar/virtrigaud/internal/agent/server"
	"github.com/projectbeskar/virtrigaud/internal/agent/trust/trusttest"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// The clock floor of a host in fencing mode at the agent's server: the
// first attestation must corroborate it, a catch-up takes effect only with
// the commit of the attestation or time synchronisation it belongs to, and
// time synchronisation is bound to a time challenge and to the activated
// epoch.

const pTime = providerv1.ChallengePurpose_CHALLENGE_PURPOSE_TIME

// setWall sets the host's wall clock d ahead of the real one.
func (e *authEnv) setWall(d time.Duration) { e.wallOff.Store(int64(d)) }

// timeChallenge asks for a time challenge with the fencing state.
func (e *authEnv) timeChallenge(t *testing.T) *providerv1.ChallengeAnswer {
	t.Helper()
	resp, err := e.ha.Challenge(ctx(t), &providerv1.ChallengeRequest{TargetHostId: trusttest.HostName, AnswerNonce: nonce(0x51),
		Purpose: pTime, FencingVersion: 1})
	require.NoError(t, err)
	a := &providerv1.ChallengeAnswer{}
	verifyBlob(t, e.opsEnv, resp.GetHostAnswer(), answer.BodyTypeChallengeAnswer, a)
	return a
}

// timeSync delivers a time synchronisation grant for challenge c at epoch,
// edited by edit.
func (e *authEnv) timeSync(t *testing.T, c []byte, epoch *providerv1.Epoch, edit func(*providerv1.GrantBody)) *providerv1.AuthorityAnswer {
	t.Helper()
	b := commonV3(e, providerv1.GrantKind_GRANT_KIND_TIME_SYNC, epoch)
	b.SingleUseNonce = c
	if edit != nil {
		edit(b)
	}
	resp, err := e.ha.TimeSync(ctx(t), &providerv1.TimeSyncRequest{TargetHostId: trusttest.HostName, AnswerNonce: nonce(0x52),
		Grant: signV3(t, e, b)})
	require.NoError(t, err)
	a := &providerv1.AuthorityAnswer{}
	verifyBlob(t, e.opsEnv, resp.GetHostAnswer(), answer.BodyTypeAuthorityAnswer, a)
	return a
}

// lagged attests e with its wall clock four minutes behind (the floor is set
// there), then lets two minutes of raw time pass with the wall clock right:
// the floor lags by about two minutes and the budget holds about two.
func (e *authEnv) lagged(t *testing.T) []byte {
	t.Helper()
	e.setWall(-4 * time.Minute)
	a, c := e.attestV3(t, pAttest, termEpoch(), 1, nil)
	wantOutcome(t, a, providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_APPLIED, "")
	e.setWall(0)
	e.clock.now.Add(int64(2 * time.Minute))
	require.InDelta(t, (2 * time.Minute).Seconds(), time.Since(e.floor.Status().Floor).Seconds(), 5)
	return c
}

func TestFencingClock_FirstAttestationMustCorroborate(t *testing.T) {
	e := newFencingEnv(t)
	require.False(t, e.floor.Status().Set)
	// The wall clock disagrees with the grant's issued_at: the attestation
	// would leave the floor unset, and is refused with nothing changed.
	e.setWall(10 * time.Minute)
	a, _ := e.attestV3(t, pAttest, termEpoch(), 1, nil)
	wantOutcome(t, a, providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_REFUSED, opstore.ReasonClockUncorroborated)
	_, attested := e.store.Attestation()
	assert.False(t, attested)
	assert.False(t, e.floor.Status().Set)
	// Agreeing clocks: applied, and the floor is set in the same commit.
	e.setWall(0)
	a, _ = e.attestV3(t, pAttest, termEpoch(), 1, nil)
	wantOutcome(t, a, providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_APPLIED, "")
	st := e.floor.Status()
	require.True(t, st.Set)
	assert.WithinDuration(t, time.Now(), st.Floor, 5*time.Second)
	rec, found, err := e.store.LoadClockFloor(ctx(t))
	require.NoError(t, err)
	require.True(t, found, "the catch-up is in the store")
	require.NotEmpty(t, rec)
}

func TestFencingClock_CatchUpOnlyWithItsCommit(t *testing.T) {
	e := newFencingEnv(t)
	e.lagged(t)
	before := e.floor.Status().Floor
	// A refused re-attestation moves nothing.
	a, _ := e.attestV3(t, pReattest, termEpoch(), 1, func(b *providerv1.GrantBody) { b.IssuedFloor = serverFloor + 100 })
	wantOutcome(t, a, providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_REFUSED, opstore.ReasonStaleIssued)
	assert.Equal(t, before, e.floor.Status().Floor)
	// An applied one catches up within the budget.
	a, _ = e.attestV3(t, pReattest, termEpoch(), 1, nil)
	wantOutcome(t, a, providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_APPLIED, answer.ReasonSessionReplaced)
	assert.WithinDuration(t, time.Now(), e.floor.Status().Floor, 5*time.Second)
}

func TestFencingClock_TimeSync(t *testing.T) {
	e := newFencingEnv(t, func(o *server.Options) { o.AnswersPerSecond, o.AnswerBurst = 1000, 1000 })
	// No time challenge before the first attestation.
	assert.Equal(t, answer.NotIssuedNotAttested, e.timeChallenge(t).GetNotIssuedReason())
	e.lagged(t)
	before := e.floor.Status().Floor

	// At another epoch: refused, the challenge consumed, nothing moved.
	tc := e.timeChallenge(t)
	require.Len(t, tc.GetChallengeNonce(), 16)
	require.NotNil(t, tc.GetFencing())
	a := e.timeSync(t, tc.GetChallengeNonce(), &providerv1.Epoch{Counter: serverFloor + 1, Holder: nonce(9)}, nil)
	wantOutcome(t, a, providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_REFUSED, opstore.ReasonEpochNotActivated)
	assert.Equal(t, before, e.floor.Status().Floor)
	a = e.timeSync(t, tc.GetChallengeNonce(), termEpoch(), nil)
	wantOutcome(t, a, providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_REFUSED, answer.ReasonChallengeUnknown)

	// An attestation challenge does not serve a time synchronisation, and a
	// time challenge does not serve an attestation.
	a = e.timeSync(t, e.challenge(t, pReattest).GetChallengeNonce(), termEpoch(), nil)
	wantOutcome(t, a, providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_REFUSED, answer.ReasonChallengeUnknown)
	tn := e.timeChallenge(t).GetChallengeNonce()
	l := e.store.Position()
	ab := commonV3(e, providerv1.GrantKind_GRANT_KIND_ATTEST, termEpoch())
	ab.SingleUseNonce = tn
	ab.Ledger = &providerv1.LedgerPosition{StoreId: l.StoreID[:], Seq: l.Seq, Head: l.Head[:]}
	ab.EalSeq, ab.IssuedFloor, ab.LedgerHwAcked = 1, serverFloor, floorEpoch()
	wantOutcome(t, e.attest(t, signV3(t, e, ab)), providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_REFUSED, answer.ReasonChallengeUnknown)
	assert.Equal(t, before, e.floor.Status().Floor)

	// A disagreeing issued_at: refused, the alarm raised and reported.
	tn = e.timeChallenge(t).GetChallengeNonce()
	a = e.timeSync(t, tn, termEpoch(), func(b *providerv1.GrantBody) { b.IssuedAt = timestamppb.New(time.Now().Add(-6 * time.Minute)) })
	wantOutcome(t, a, providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_REFUSED, opstore.ReasonClockUncorroborated)
	assert.Equal(t, before, e.floor.Status().Floor)
	assert.Equal(t, []string{"clock_disagreement"}, e.floor.Alarms().Words())
	assert.Equal(t, []string{"clock_disagreement"}, e.timeChallenge(t).GetFencing().GetClockAlarms())

	// At the activated epoch, fresh and agreeing: applied, the floor caught
	// up and the alarm cleared.
	a = e.timeSync(t, e.timeChallenge(t).GetChallengeNonce(), termEpoch(), nil)
	wantOutcome(t, a, providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_APPLIED, "")
	assert.WithinDuration(t, time.Now(), e.floor.Status().Floor, 5*time.Second)
	assert.Empty(t, e.floor.Alarms().Words())
}

func TestFencingClock_IdentityModeHasNoTime(t *testing.T) {
	e := newAuthEnv(t)
	_, err := e.ha.Challenge(ctx(t), &providerv1.ChallengeRequest{TargetHostId: trusttest.HostName, AnswerNonce: nonce(0x51),
		Purpose: pTime})
	assert.Equal(t, codes.InvalidArgument, status.Code(err))
	_, err = e.ha.TimeSync(ctx(t), &providerv1.TimeSyncRequest{TargetHostId: trusttest.HostName, AnswerNonce: nonce(0x52)})
	assert.Equal(t, codes.Unimplemented, status.Code(err))
}

func TestFencingClock_NoCorroboratorRefusesAttestation(t *testing.T) {
	// A fencing host whose server has no corroborated floor attests nothing.
	e := newFencingEnv(t, func(o *server.Options) { o.Clock = nil })
	a, _ := e.attestV3(t, pAttest, termEpoch(), 1, nil)
	wantOutcome(t, a, providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_REFUSED, opstore.ReasonClockUncorroborated)
}

// TestFencingClock_MigratedFloorMustCorroborate: a floor carried over from the
// own-clock rules protects verification but has never been corroborated; the
// first attestation must corroborate it, as for an unset floor, and clears
// the mark only with its committed catch-up.
func TestFencingClock_MigratedFloorMustCorroborate(t *testing.T) {
	fs := &clockfloor.MemStore{}
	require.NoError(t, fs.Save(context.Background(), clockfloor.State{Floor: time.Now().Add(-3 * time.Hour), BootID: "boot-test",
		BootTime: time.Hour}))
	e := newFencingEnvFloor(t, fs)
	require.True(t, e.floor.Status().Set)
	e.setWall(10 * time.Minute)
	a, _ := e.attestV3(t, pAttest, termEpoch(), 1, nil)
	wantOutcome(t, a, providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_REFUSED, opstore.ReasonClockUncorroborated)
	_, attested := e.store.Attestation()
	assert.False(t, attested)
	e.setWall(0)
	a, _ = e.attestV3(t, pAttest, termEpoch(), 1, nil)
	wantOutcome(t, a, providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_APPLIED, "")
	assert.WithinDuration(t, time.Now(), e.floor.Status().Floor, 5*time.Second, "caught up, not left three hours behind")
}
