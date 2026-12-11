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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/fencing"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
	"github.com/projectbeskar/virtrigaud/internal/operation"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// fakeHostActions records what the attestation driver hands the host action
// executor.
type fakeHostActions struct {
	pending  bool
	observed []fencing.HostActionView
	take     *fencing.HostActionAttempt
	reported []string
}

func (f *fakeHostActions) Pending(string, string) bool { return f.pending }

func (f *fakeHostActions) Observe(_ context.Context, _, _ string, v fencing.HostActionView) {
	f.observed = append(f.observed, v)
}

func (f *fakeHostActions) Take(context.Context, string, string, fencing.HostActionView) (fencing.HostActionAttempt, bool) {
	if f.take == nil {
		return fencing.HostActionAttempt{}, false
	}
	return *f.take, true
}

func (f *fakeHostActions) Delivered(_, _ string, applied, final bool, reason string) {
	f.reported = append(f.reported, reason)
	_ = applied
	_ = final
}

// hostActionProvider is the Provider of the host action tests.
func hostActionProvider() *infravirtrigaudiov1beta1.Provider {
	return &infravirtrigaudiov1beta1.Provider{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "ch", UID: types.UID("p-uid")}}
}

// A verified answer of a host in fencing mode is handed to the executor
// with its enrolment and store; a host in identity mode never is (guard
// host-action-fencing-only). The activated epoch is the one the host
// activated under the answer's enrolment, never one of an earlier
// enrolment (guard host-action-activated-scoped). A grant the executor asks
// for that the Provider client cannot deliver is reported, not dropped.
func TestFencingManager_HostActionsHandAnswers(t *testing.T) {
	ctx := context.Background()
	p := hostActionProvider()
	enrolment := []byte("enrolment-0001ab")
	v := hostidentity.VerifiedAnswer{Context: &providerv1.AnswerContext{EnrolmentId: enrolment},
		Position: hostidentity.ChainPosition{StoreID: [16]byte{1, 2, 3}}}
	fake := &fakeHostActions{pending: true}
	h := &HostAnswers{HostActions: fake}

	h.driveHostAction(ctx, p, nil, "h1", HostTrust{FencingMode: false}, v)
	assert.Empty(t, fake.observed, "identity mode")

	old := operation.Epoch{Counter: 7, Holder: []byte("holder-0000000aa")}
	h.updateFencing(p, "h1", func(st *hostFencingState) { st.enrolment, st.activated = []byte("enrolment-0000zz"), old })
	h.driveHostAction(ctx, p, nil, "h1", HostTrust{FencingMode: true}, v)
	require.Len(t, fake.observed, 1)
	assert.Equal(t, enrolment, fake.observed[0].EnrolmentID)
	assert.Equal(t, []byte{1, 2, 3, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}, fake.observed[0].StoreID)
	assert.Zero(t, fake.observed[0].Activated.Counter, "an epoch of an earlier enrolment")

	h.updateFencing(p, "h1", func(st *hostFencingState) { st.enrolment = enrolment })
	fake.take = &fencing.HostActionAttempt{Action: fencing.HostActionQuarantine}
	h.driveHostAction(ctx, p, nil, "h1", HostTrust{FencingMode: true}, v)
	require.Len(t, fake.observed, 2)
	assert.Equal(t, old.Counter, fake.observed[1].Activated.Counter)
	require.Len(t, fake.reported, 1)
	assert.Contains(t, fake.reported[0], "cannot deliver administrative grants")

	fake.pending = false
	h.driveHostAction(ctx, p, nil, "h1", HostTrust{FencingMode: true}, v)
	assert.Len(t, fake.observed, 2, "nothing waits on the host")
}

// An administrative answer counts as the effect only for its own action
// (guard host-action-judge-action); a jump approval the host refuses as
// used counts once the host activated at or above its target (guard
// host-action-jump-used); a refusal the host repeats is final, any other is
// retried.
func TestFencingManager_HostActionsJudgeAdminAnswer(t *testing.T) {
	used := operation.Epoch{Counter: 50}
	ans := func(out providerv1.AuthorityOutcome, reason string) *providerv1.AuthorityAnswer {
		return &providerv1.AuthorityAnswer{Outcome: out, OutcomeReason: reason}
	}
	q, j := fencing.HostActionQuarantine, fencing.HostActionJumpApproval
	for name, tc := range map[string]struct {
		action         string
		a              *providerv1.AuthorityAnswer
		activated      operation.Epoch
		applied, final bool
	}{
		"quarantined":              {action: q, a: ans(providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_QUARANTINED, ""), applied: true},
		"quarantine applied":       {action: q, a: ans(providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_APPLIED, "")},
		"jump applied":             {action: j, a: ans(providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_APPLIED, ""), applied: true},
		"jump already":             {action: j, a: ans(providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_ALREADY_APPLIED, ""), applied: true},
		"jump on a quarantined":    {action: j, a: ans(providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_QUARANTINED, ""), final: true},
		"another store":            {action: q, a: ans(providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_REFUSED, "PRECONDITION_FAILED"), final: true},
		"request used":             {action: j, a: ans(providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_REFUSED, "REQUEST_CONSUMED"), final: true},
		"jump used":                {action: j, a: ans(providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_REFUSED, "REQUEST_CONSUMED"), activated: used, applied: true},
		"jump consumed, below":     {action: j, a: ans(providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_REFUSED, "REQUEST_CONSUMED"), activated: operation.Epoch{Counter: 49}, final: true},
		"quarantine executed":      {action: q, a: ans(providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_REFUSED, "REQUEST_CONSUMED"), applied: true},
		"journal full":             {action: j, a: ans(providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_REFUSED, "REQUEST_JOURNAL_FULL"), final: true},
		"stale epoch, retried":     {action: j, a: ans(providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_REFUSED, "STALE_EPOCH")},
		"not applicable, retried":  {action: q, a: ans(providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_NOT_APPLICABLE, "")},
		"unspecified, not applied": {action: j, a: ans(providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_UNSPECIFIED, "")},
	} {
		applied, final, reason := judgeAdminAnswer(tc.action, tc.a, tc.activated, used.Counter)
		assert.Equal(t, tc.applied, applied, name)
		assert.Equal(t, tc.final, final, name)
		assert.NotEmpty(t, reason, name)
	}
}

// unsupportedAdmin is a Provider client whose host's agent answers an
// administrative grant Unimplemented (an agent built before them).
type unsupportedAdmin struct {
	contracts.HostAnswerReader
}

func (unsupportedAdmin) Admin(context.Context, contracts.AdminOrder) (contracts.AuthorityRead, error) {
	return contracts.AuthorityRead{}, contracts.NewNotSupportedError("unknown method Admin")
}

// An agent that does not serve administrative grants is reported with the
// upgrade reason, and retried, not failed (guard
// host-action-agent-unsupported).
func TestFencingManager_HostActionsAgentUnsupported(t *testing.T) {
	applied, final, reason := (&HostAnswers{}).deliverAdmin(context.Background(), hostActionProvider(), unsupportedAdmin{}, "h1",
		HostTrust{FencingMode: true}, fencing.HostActionAttempt{Action: fencing.HostActionQuarantine})
	assert.False(t, applied)
	assert.False(t, final, "an upgraded agent completes the action")
	assert.Equal(t, HostActionAgentUnsupported, reason)
}
