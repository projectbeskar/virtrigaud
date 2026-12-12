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
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/projectbeskar/virtrigaud/internal/fencing"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// A host's verified answer to a RESET grant: applied (now or already)
// counts; a challenge that is gone, or an epoch activated since, is
// recorded again; a refusal the host repeats is final; anything else is
// tried again.
func TestJudgeResetAnswer(t *testing.T) {
	a := func(o providerv1.AuthorityOutcome, reason string) *providerv1.AuthorityAnswer {
		return &providerv1.AuthorityAnswer{Outcome: o, OutcomeReason: reason}
	}
	refused := providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_REFUSED
	for name, tc := range map[string]struct {
		in   *providerv1.AuthorityAnswer
		want fencing.ResetOutcome
	}{
		"applied":           {a(providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_APPLIED, ""), fencing.ResetOutcome{Applied: true}},
		"already applied":   {a(providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_ALREADY_APPLIED, ""), fencing.ResetOutcome{Applied: true}},
		"quarantined":       {a(providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_QUARANTINED, ""), fencing.ResetOutcome{Final: true}},
		"challenge unknown": {a(refused, "challenge_unknown"), fencing.ResetOutcome{ChallengeGone: true}},
		"challenge expired": {a(refused, "challenge_expired"), fencing.ResetOutcome{ChallengeGone: true}},
		"another epoch":     {a(refused, "STALE_EPOCH"), fencing.ResetOutcome{ChallengeGone: true}},
		"grant invalid":     {a(refused, "grant_invalid"), fencing.ResetOutcome{Final: true}},
		"precondition":      {a(refused, "PRECONDITION_FAILED"), fencing.ResetOutcome{Final: true}},
		"consumed":          {a(refused, "REQUEST_CONSUMED"), fencing.ResetOutcome{Final: true}},
		"busy":              {a(refused, "store_busy"), fencing.ResetOutcome{}},
	} {
		got := judgeResetAnswer(tc.in)
		assert.Equal(t, tc.want.Applied, got.Applied, name)
		assert.Equal(t, tc.want.ChallengeGone, got.ChallengeGone, name)
		assert.Equal(t, tc.want.Final, got.Final, name)
	}
}

// failingProver fails every proof.
type failingProver struct{}

// Name implements TimeProver.
func (failingProver) Name() string { return "down" }

// Prove implements TimeProver.
func (failingProver) Prove(context.Context, []byte) (*providerv1.TimeProof, error) {
	return nil, errors.New("down")
}

// countingProver proves with a fixed source name.
type countingProver struct{ n int }

// Name implements TimeProver.
func (*countingProver) Name() string { return "up" }

// Prove implements TimeProver.
func (p *countingProver) Prove(_ context.Context, nonce []byte) (*providerv1.TimeProof, error) {
	p.n++
	return &providerv1.TimeProof{Source: "up", Nonce: nonce}, nil
}

// A time synchronisation carries a proof from each prover that answers, at
// most four; the host side is not reached without a configured custody.
func TestTimeProofsAndUnconfiguredResets(t *testing.T) {
	up := &countingProver{}
	h := &HostAnswers{TimeProvers: []TimeProver{failingProver{}, up, up, up, up, up}}
	proofs := h.timeProofs(context.Background(), make([]byte, 16))
	assert.Len(t, proofs, maxTimeProofs)
	assert.Equal(t, maxTimeProofs, up.n)

	r := &HostResets{}
	_, err := r.ResetTarget(context.Background(), fencing.ProviderRef{}, "h")
	require.Error(t, err)
	_, err = r.Reset(context.Background(), fencing.ProviderRef{}, "h", fencing.ResetOrder{})
	require.Error(t, err)
}
