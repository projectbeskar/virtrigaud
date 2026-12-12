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
	"errors"
	"fmt"
	"slices"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/log"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
	obsmetrics "github.com/projectbeskar/virtrigaud/internal/obs/metrics"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// The manager's side of the clock floor corroboration of host-scoped fencing
// (development builds; hosts enrolled in fencing mode).
//
// A host in fencing mode keeps a clock floor that rises only from its raw
// clock, derated, and from corroborated catch-ups. Between attestations the
// manager corroborates it with a time synchronisation: about once an hour
// for each host that has activated the term's epoch and read every
// inherited page, it asks the host for a time challenge, then sends a
// GRANT_KIND_TIME_SYNC grant at the term's epoch naming the challenge,
// issued at its own clock, and verifies the signed answer. A host whose
// clock floor has had no applied corroboration for three hours, or that
// reports the overdue alarm itself, is in the ClockCorroborationOverdue
// condition: logged once per episode and counted by
// virtrigaud_fencing_clock_corroboration_overdue_hosts. Nothing is sent
// while the Provider is held.

// Pacing of the clock floor corroboration.
const (
	// timeSyncInterval is the time between two applied time
	// synchronisations of a host.
	timeSyncInterval = time.Hour
	// timeSyncRetry is the first wait before another attempt after one that
	// did not apply; each further one doubles it up to timeSyncMaxBackoff.
	timeSyncRetry = time.Minute
	// timeSyncMaxBackoff caps the wait between attempts, well below
	// clockCorroborationOverdueAfter, so a host whose clock is fixed is
	// corroborated again long before it would be overdue.
	timeSyncMaxBackoff = 15 * time.Minute
	// clockMetricsEvery bounds how often the driver recomputes the overdue
	// gauge.
	clockMetricsEvery = 30 * time.Second
	// clockCorroborationOverdueAfter is how long a host may go without an
	// applied corroboration before it is in the ClockCorroborationOverdue
	// condition (the host raises its own alarm after the same time).
	clockCorroborationOverdueAfter = 3 * time.Hour
)

// ConditionClockCorroborationOverdue names the condition of a host in
// fencing mode whose clock floor has not been corroborated for
// clockCorroborationOverdueAfter.
const ConditionClockCorroborationOverdue = "ClockCorroborationOverdue"

// timeSyncDue reports whether the host's next time synchronisation is due
// under enrolment, and if so defers the one after by timeSyncRetry until
// afterTimeSync sets it from the outcome. The first call for the enrolment
// starts the overdue clock.
func (h *HostAnswers) timeSyncDue(provider *infravirtrigaudiov1beta1.Provider, hostID string, enrolment []byte) bool {
	now := h.now()
	due := false
	h.updateFencing(provider, hostID, func(st *hostFencingState) {
		st.scopeTo(enrolment)
		if st.corroboratedAt.IsZero() {
			st.corroboratedAt = now
		}
		if !now.Before(st.nextTimeSync) {
			st.nextTimeSync, due = now.Add(timeSyncRetry), true
		}
	})
	return due
}

// timeSync corroborates the clock floor of the host of trust t, whose store
// is store, with one time synchronisation at the term's epoch (see the file
// comment).
func (h *HostAnswers) timeSync(ctx context.Context, provider *infravirtrigaudiov1beta1.Provider, auth contracts.HostAuthorityCaller,
	hostID string, t HostTrust, store [16]byte) error {
	defer h.recordClockMetrics(ctx)
	ts, ok := auth.(contracts.HostTimeSyncer)
	if !ok {
		return errors.New("the Provider client cannot deliver time synchronisation grants")
	}
	e, ok := h.termEpoch(provider)
	if !ok {
		return errors.New("the manager holds no epoch for the Provider; nothing is sent")
	}
	if mutationOff(guardTimeSyncTermEpoch) {
		e = t.Enrolment.Epoch
	}
	class := trafficTimeSync
	if mutationOff(guardTimeSyncOwnBucket) {
		class = trafficActivation
	}
	if !h.buckets.allow(class, h.now()) {
		return errLedgerBucket
	}
	enrol := t.Enrolment.EnrolmentID
	q := contracts.ChallengeQuery{HostID: hostID, Purpose: providerv1.ChallengePurpose_CHALLENGE_PURPOSE_TIME,
		FencingVersion: hostFencingStateVersion}
	read, err := auth.Challenge(ctx, q)
	if read.Answer == nil {
		return fmt.Errorf("no signed time challenge from the host: %s", errString(err))
	}
	exp := t.expectation(provider, hostID, hostidentity.BodyTypeChallengeAnswer, read.Nonce, h.now())
	exp.ChallengePurpose, exp.FencingVersion = q.Purpose, q.FencingVersion
	vc, err := hostidentity.VerifyAnswer(blobOf(read.Answer), exp)
	if err != nil {
		return fmt.Errorf("the host's time challenge did not verify: %w", err)
	}
	ch := vc.Challenge
	h.noteClockAlarms(provider, hostID, enrol, ch.GetFencing().GetClockAlarms())
	switch ch.GetNotIssuedReason() {
	case "":
	case hostidentity.ChallengeNotIssuedQuarantined:
		h.holdQuarantined(ctx, provider, hostID, store)
		return errors.New("the host's agent reports its store quarantined")
	default:
		return fmt.Errorf("the host issued no time challenge (%s)", ch.GetNotIssuedReason())
	}
	order := contracts.TimeSyncOrder{HostID: hostID, ProviderUID: string(provider.UID), EnrolmentID: bytes.Clone(enrol),
		Epoch: contracts.OperationEpoch{Counter: e.Counter, Holder: bytes.Clone(e.Holder)}, ChallengeNonce: bytes.Clone(ch.GetChallengeNonce())}
	if ch.GetFencing().GetClockProbation() {
		// A host in clock probation after a reset leaves it only on a time
		// proof from a pinned source independent of the reset's.
		order.TimeProofs = h.timeProofs(ctx, ch.GetChallengeNonce())
	}
	ar, err := ts.TimeSync(ctx, order)
	if ar.Answer == nil {
		return fmt.Errorf("no signed answer to the time synchronisation: %s", errString(err))
	}
	expA := t.expectation(provider, hostID, hostidentity.BodyTypeAuthorityAnswer, ar.Nonce, h.now())
	expA.GrantKind, expA.GrantDigest = providerv1.GrantKind_GRANT_KIND_TIME_SYNC, ar.GrantDigest
	va, err := hostidentity.VerifyAnswer(blobOf(ar.Answer), expA)
	if err != nil {
		return fmt.Errorf("the host's answer to the time synchronisation did not verify: %w", err)
	}
	a := va.Authority
	switch {
	case a.GetOutcome() == providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_APPLIED || mutationOff(guardTimeSyncAppliedOnly):
		now := h.now()
		h.updateFencing(provider, hostID, func(st *hostFencingState) {
			st.scopeTo(enrol)
			st.corroboratedAt, st.hostOverdue = now, false
		})
		return nil
	case a.GetOutcome() == providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_QUARANTINED:
		h.holdQuarantined(ctx, provider, hostID, store)
		return errors.New("the host's agent quarantined its store on the time synchronisation")
	case a.GetOutcomeReason() == hostidentity.AuthorityReasonClockUncorroborated:
		return errors.New("the host's clock disagrees with the manager's, or the challenge was held too long; " +
			"its clock floor was not corroborated")
	}
	return fmt.Errorf("the host refused the time synchronisation (%s, %s)", a.GetOutcome(), a.GetOutcomeReason())
}

// afterTimeSync sets when the host's next time synchronisation under
// enrolment is due from the outcome err of the last: an hour after one that
// applied (the back-off reset); after a refusal or an error, a wait that
// doubles from timeSyncRetry up to timeSyncMaxBackoff; after an empty token
// bucket, timeSyncRetry without growing the wait.
func (h *HostAnswers) afterTimeSync(provider *infravirtrigaudiov1beta1.Provider, hostID string, enrolment []byte, err error) {
	now := h.now()
	h.updateFencing(provider, hostID, func(st *hostFencingState) {
		st.scopeTo(enrolment)
		switch {
		case err == nil:
			st.timeSyncWait, st.nextTimeSync = 0, now.Add(timeSyncInterval)
		case errors.Is(err, errLedgerBucket):
			st.nextTimeSync = now.Add(timeSyncRetry)
		default:
			wait := min(max(2*st.timeSyncWait, timeSyncRetry), timeSyncMaxBackoff)
			if mutationOff(guardTimeSyncBackoff) {
				wait = timeSyncRetry
			}
			st.timeSyncWait, st.nextTimeSync = wait, now.Add(wait)
		}
	})
}

// maybeRecordClockMetrics recomputes the overdue gauge at most every
// clockMetricsEvery, from the driver's step of any host, so that it keeps
// moving while no host is corroborated (a held Provider).
func (h *HostAnswers) maybeRecordClockMetrics(ctx context.Context) {
	now := h.now()
	h.fmu.Lock()
	due := now.Sub(h.clockMetricsAt) >= clockMetricsEvery
	if due {
		h.clockMetricsAt = now
	}
	h.fmu.Unlock()
	if due {
		h.recordClockMetrics(ctx)
	}
}

// noteClockAlarms records whether the host's verified fencing state under
// enrolment reports the overdue clock alarm.
func (h *HostAnswers) noteClockAlarms(provider *infravirtrigaudiov1beta1.Provider, hostID string, enrolment []byte, alarms []string) {
	overdue := slices.Contains(alarms, hostidentity.ClockAlarmCorroborationOverdue)
	h.updateFencing(provider, hostID, func(st *hostFencingState) {
		st.scopeTo(enrolment)
		st.hostOverdue = overdue
	})
}

// clockOverdue reports whether st is in the ClockCorroborationOverdue
// condition at now.
func clockOverdue(st *hostFencingState, now time.Time) bool {
	if st.hostOverdue && !mutationOff(guardClockOverdueHostAlarm) {
		return true
	}
	return !st.corroboratedAt.IsZero() && now.Sub(st.corroboratedAt) > clockCorroborationOverdueAfter
}

// recordClockMetrics counts the hosts in the ClockCorroborationOverdue
// condition and logs each one that entered it.
func (h *HostAnswers) recordClockMetrics(ctx context.Context) {
	obsmetrics.SetFencingClockCorroborationOverdue(h.clockOverdueHosts(ctx))
}

// clockOverdueHosts returns how many hosts are in the
// ClockCorroborationOverdue condition, logging each one that entered it
// since the last count.
func (h *HostAnswers) clockOverdueHosts(ctx context.Context) int {
	now := h.now()
	var entered []string
	n := 0
	h.fmu.Lock()
	for key, st := range h.fencingHosts {
		if !clockOverdue(st, now) {
			st.overdueLogged = false
			continue
		}
		n++
		if !st.overdueLogged {
			st.overdueLogged = true
			entered = append(entered, key)
		}
	}
	h.fmu.Unlock()
	for _, key := range entered {
		log.FromContext(ctx).Info("A host's clock floor has not been corroborated for three hours; "+
			"grants it verifies are protected against clock rollback only up to its lagging floor",
			"host", key, "condition", ConditionClockCorroborationOverdue)
	}
	return n
}
