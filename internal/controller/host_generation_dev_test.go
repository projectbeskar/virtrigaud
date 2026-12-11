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
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/agent/trust/trusttest"
	"github.com/projectbeskar/virtrigaud/internal/fencing"
	"github.com/projectbeskar/virtrigaud/internal/operation"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// The attestation driver's part of the attestation at a new authority
// generation after a restore ceremony (guards generation-*).

// fakeAttestor is a GenerationAttestor recording what it is told.
type fakeAttestor struct {
	pending     map[string]bool
	attempt     fencing.GenerationAttempt
	takes       int
	observed    []uint64
	active      []bool
	failures    []string
	unsupported int
}

func (f *fakeAttestor) Pending(_, host string) bool { return f.pending[host] }

func (f *fakeAttestor) Take(context.Context, string, string) (fencing.GenerationAttempt, bool) {
	f.takes++
	return f.attempt, f.attempt.Generation != 0
}

func (f *fakeAttestor) Observe(_, _ string, minGeneration uint64, activated bool) {
	f.observed = append(f.observed, minGeneration)
	f.active = append(f.active, activated)
}

func (f *fakeAttestor) Fail(_, _, reason string) { f.failures = append(f.failures, reason) }

func (f *fakeAttestor) Unsupported(string, string) { f.unsupported++ }

// TestFencingManager_GenerationRecordAttached: the version 3 attestation of
// a host at a new generation carries the ceremony record it was given; an
// ordinary one carries none, and a host in identity mode never gets one.
func TestFencingManager_GenerationRecordAttached(t *testing.T) {
	ctx := context.Background()
	provider := &infravirtrigaudiov1beta1.Provider{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "ns", UID: "p-uid"}}
	term := operation.Epoch{Counter: 11, Holder: fid(0xE5)}
	enrol := fid(1)
	h := fencingHostAnswers(provider, term, enrol)
	tr := HostTrust{FencingMode: true, FenceFloor: 4, Enrolment: operation.Enrolment{EnrolmentID: enrol, Epoch: term}}
	rec := &HostLedgerRecord{StoreID: [16]byte{1}, Position: HostLedgerPosition{Seq: 9}}
	record := []byte("stored ceremony record")

	_, fo, err := h.attestEpoch(ctx, provider, tr, rec, record)
	require.NoError(t, err)
	require.NotNil(t, fo)
	assert.Equal(t, record, fo.CeremonyRecord)
	_, fo, err = h.attestEpoch(ctx, provider, tr, rec, nil)
	require.NoError(t, err)
	assert.Nil(t, fo.CeremonyRecord)
	_, fo, err = h.attestEpoch(ctx, provider, HostTrust{Enrolment: tr.Enrolment}, rec, record)
	require.NoError(t, err)
	assert.Nil(t, fo, "grant version 2 carries no record")
}

// TestFencingManager_GenerationObserved: every verified activation answer
// reports the host's minimum generation to the generation driver.
func TestFencingManager_GenerationObserved(t *testing.T) {
	f := newActivationFixture(t)
	g := &fakeAttestor{}
	f.h.Generations = g
	require.NoError(t, f.activate(f.activator(t)))
	require.Equal(t, []uint64{1}, g.observed)
	assert.Equal(t, []bool{true}, g.active, "the answer activated the term's epoch")
}

// TestFencingManager_GenerationAttestFirst: a host attested in the ledger's
// session that awaits attestation at a new generation is attested at it
// first, not activated across the ceremony; once it is no longer pending
// the ordinary activation follows.
func TestFencingManager_GenerationAttestFirst(t *testing.T) {
	f := newActivationFixture(t)
	g := &fakeAttestor{pending: map[string]bool{trusttest.HostName: true}}
	f.h.Generations = g
	assert.Equal(t, fencingStepGeneration, f.h.fencingInSessionStep(f.provider, trusttest.HostName, f.tr))
	g.pending = nil
	assert.Equal(t, fencingStepActivate, f.h.fencingInSessionStep(f.provider, trusttest.HostName, f.tr))
	idt := f.tr
	idt.FencingMode = false
	g.pending = map[string]bool{trusttest.HostName: true}
	assert.Equal(t, fencingStepNone, f.h.fencingInSessionStep(f.provider, trusttest.HostName, idt), "identity mode")
	assert.False(t, f.h.generationPending(f.provider, trusttest.HostName, idt))
}

// unreachableHost answers no challenge.
type unreachableHost struct {
	contracts.HostAuthorityCaller
	challenges int
}

func (u *unreachableHost) Challenge(context.Context, contracts.ChallengeQuery) (contracts.AuthorityRead, error) {
	u.challenges++
	return contracts.AuthorityRead{}, errors.New("the host is down")
}

// TestFencingManager_GenerationAgentUnsupported: an agent that refuses the
// ceremony record as an invalid request is reported as needing an upgrade,
// not as a silent failure.
func TestFencingManager_GenerationAgentUnsupported(t *testing.T) {
	f := newActivationFixture(t)
	g := &fakeAttestor{}
	f.h.Generations = g
	ok := f.h.generationRefusedRecord(f.provider, trusttest.HostName, []byte("record"),
		contracts.NewInvalidSpecError("attest: refused", errors.New("InvalidArgument")))
	require.True(t, ok)
	assert.Equal(t, 1, g.unsupported)
	assert.False(t, f.h.generationRefusedRecord(f.provider, trusttest.HostName, nil,
		contracts.NewInvalidSpecError("attest: refused", errors.New("InvalidArgument"))), "an ordinary attestation")
	assert.False(t, f.h.generationRefusedRecord(f.provider, trusttest.HostName, []byte("record"), errors.New("the host is down")))
	assert.Equal(t, 1, g.unsupported)
}

// TestFencingManager_GenerationAttemptFails: an attempt at a host that is
// down is reported as failed (the driver retries it after its back-off); an
// ordinary attestation that fails reports nothing.
func TestFencingManager_GenerationAttemptFails(t *testing.T) {
	f := newActivationFixture(t)
	g := &fakeAttestor{}
	f.h.Generations = g
	host := &unreachableHost{}
	f.h.attest(context.Background(), f.provider, host, trusttest.HostName, f.tr, f.rec,
		providerv1.ChallengePurpose_CHALLENGE_PURPOSE_REATTEST, fencing.GenerationAttempt{Generation: 9, Record: []byte("record")})
	require.Equal(t, 1, host.challenges)
	require.Len(t, g.failures, 1)
	assert.Contains(t, g.failures[0], "no signed attestation challenge")
	f.h.attest(context.Background(), f.provider, host, trusttest.HostName, f.tr, f.rec,
		providerv1.ChallengePurpose_CHALLENGE_PURPOSE_REATTEST, fencing.GenerationAttempt{})
	assert.Len(t, g.failures, 1, "an ordinary attestation reports nothing")
}
