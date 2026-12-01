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
	"context"
	"math"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/fencing"
	"github.com/projectbeskar/virtrigaud/internal/operation"
)

// ProviderFencing evaluates a fencing Provider's authority for the manager's
// current leadership term (fencing.Authority; development builds started
// with --dev-fencing-authority only).
type ProviderFencing interface {
	// Evaluate computes whether the Provider is held and, when it is not,
	// its epoch for this term, acquiring one first if needed.
	Evaluate(ctx context.Context, providerUID string) fencing.State
}

// FencingFloors draws and re-checks the fencing floor of fencing-mode
// enrolment records (fencing.Authority; development builds started with
// --dev-fencing-authority only).
type FencingFloors interface {
	// DrawFloor returns the Provider's epoch committed in the manager's
	// current term (acquiring one first), or an error while none can be
	// drawn (fail closed).
	DrawFloor(ctx context.Context, providerUID string) (uint64, error)
	// CurrentFloor returns the highest counter committed or reserved for
	// the Provider, read uncached.
	CurrentFloor(ctx context.Context, providerUID string) (uint64, error)
}

// FencingTerms returns the manager term's epoch for a fencing Provider
// without reading anything (fencing.Authority).
type FencingTerms interface {
	// TermEpoch returns the term's epoch and the authority log head the
	// last evaluation verified; ok only while the term lasts and the
	// Provider's last evaluation did not hold it.
	TermEpoch(providerUID string) (operation.Epoch, fencing.LogPosition, bool)
}

// FencingAuthority is everything the manager's controllers use of the
// fencing authority (fencing.Authority).
type FencingAuthority interface {
	ProviderFencing
	FencingFloors
	FencingTerms
}

// Compile-time assertion that the fencing authority serves the controllers.
var _ FencingAuthority = (*fencing.Authority)(nil)

// Provider fencing condition and requeue intervals.
const (
	// ProviderConditionFencingAuthorityHeld is True while a fencing
	// Provider is held: nothing may be signed for it.
	ProviderConditionFencingAuthorityHeld = "FencingAuthorityHeld"
	// providerFencingReasonNotHeld is the condition's reason while the
	// Provider is not held.
	providerFencingReasonNotHeld = "EpochCommitted"
	// ProviderConditionRevocationNotLogged is True while host revocations
	// applied during an external authority log outage are not yet written
	// to the log (an alarm: the Provider is not held for it).
	ProviderConditionRevocationNotLogged = "RevocationNotLogged"
	// providerRevocationsQueued and providerRevocationsLogged are its
	// reasons.
	providerRevocationsQueued = "RevocationsQueued"
	providerRevocationsLogged = "RevocationsLogged"
	// ProviderConditionAuthorityLogStaticCredentials is True while the
	// external authority log's store is reached with static credentials.
	ProviderConditionAuthorityLogStaticCredentials = "AuthorityLogStaticCredentials"
	// providerLogStaticCredentials and providerLogWorkloadIdentity are its
	// reasons.
	providerLogStaticCredentials = "StaticCredentials" // #nosec G101 -- a condition reason, not a credential
	providerLogWorkloadIdentity  = "WorkloadIdentity"
	// fencingHeldRecheck is how soon a held Provider is evaluated again.
	fencingHeldRecheck = time.Minute
	// fencingRecheck is how often a Provider that is not held is
	// evaluated again (the authority log is re-read on every evaluation).
	fencingRecheck = 10 * time.Minute
)

// fencingConditionReason turns a held reason (snake case) into a condition
// reason (CamelCase), e.g. eal_ahead_uninitialised to
// EALAheadUninitialised.
func fencingConditionReason(r fencing.HeldReason) string {
	var b strings.Builder
	for _, part := range strings.Split(string(r), "_") {
		switch {
		case part == "eal":
			b.WriteString("EAL")
		case part != "":
			b.WriteString(strings.ToUpper(part[:1]) + part[1:])
		}
	}
	if b.Len() == 0 {
		return "Unknown"
	}
	return b.String()
}

// clampInt64 converts a counter for the status (counters stay far below
// 2^63; anything above is shown as the maximum).
func clampInt64(v uint64) int64 {
	if v > math.MaxInt64 {
		return math.MaxInt64
	}
	return int64(v)
}

// clampInt32 converts a count for the status.
func clampInt32(v int) int32 {
	if v > math.MaxInt32 {
		return math.MaxInt32
	}
	return int32(v) // #nosec G115 -- bounded above; counts are never negative
}

// reconcileFencingStatus evaluates a fencing Provider's authority and
// records it in status.fencing and the FencingAuthorityHeld condition. It
// returns when the Provider should be evaluated again. It writes nothing
// itself; the caller writes the status.
func (r *ProviderReconciler) reconcileFencingStatus(ctx context.Context, provider *infravirtrigaudiov1beta1.Provider) time.Duration {
	st := r.Fencing.Evaluate(ctx, string(provider.UID))
	configured := st.LogConfigured
	status := &infravirtrigaudiov1beta1.ProviderFencingStatus{
		EALConfigured:       &configured,
		EALObjectLock:       st.LogObjectLock,
		AuthorityGeneration: clampInt64(st.Generation),
		RevocationsUnlogged: clampInt32(st.RevocationsUnlogged),
	}
	cond := metav1.Condition{
		Type:               ProviderConditionFencingAuthorityHeld,
		ObservedGeneration: provider.Generation,
	}
	next := fencingRecheck
	if st.Held {
		status.HeldReason = string(st.Reason)
		cond.Status = metav1.ConditionTrue
		cond.Reason = fencingConditionReason(st.Reason)
		cond.Message = st.Message
		next = fencingHeldRecheck
	} else {
		status.Epoch = clampInt64(st.Epoch.Counter)
		cond.Status = metav1.ConditionFalse
		cond.Reason = providerFencingReasonNotHeld
		cond.Message = "an epoch is committed for this Provider in the manager's current leadership term"
	}
	provider.Status.Fencing = status
	meta.SetStatusCondition(&provider.Status.Conditions, cond)
	rev := metav1.Condition{Type: ProviderConditionRevocationNotLogged, ObservedGeneration: provider.Generation,
		Status: metav1.ConditionFalse, Reason: providerRevocationsLogged,
		Message: "no host revocation is waiting to be written to the external authority log"}
	if st.RevocationsUnlogged > 0 {
		rev.Status, rev.Reason = metav1.ConditionTrue, providerRevocationsQueued
		rev.Message = "host revocations were applied during an external authority log outage and are queued until " +
			"the log is back; after an etcd restore taken in the meantime, re-check them from the API audit log"
	}
	meta.SetStatusCondition(&provider.Status.Conditions, rev)
	if st.LogConfigured {
		sc := metav1.Condition{Type: ProviderConditionAuthorityLogStaticCredentials, ObservedGeneration: provider.Generation,
			Status: metav1.ConditionFalse, Reason: providerLogWorkloadIdentity,
			Message: "the external authority log's store is reached with the workload's identity"}
		if st.LogStaticCredentials {
			sc.Status, sc.Reason = metav1.ConditionTrue, providerLogStaticCredentials
			sc.Message = "the external authority log's store is reached with static credentials from a Secret " +
				"(a development convenience; use a workload identity)"
		}
		meta.SetStatusCondition(&provider.Status.Conditions, sc)
	}
	return next
}
