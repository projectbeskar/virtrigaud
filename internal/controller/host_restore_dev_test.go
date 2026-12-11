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
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
)

// fixedCeremony answers one ceremony time for every Provider.
type fixedCeremony struct {
	at  time.Time
	err error
}

// CeremonyCutoff implements FencingCeremonies.
func (f fixedCeremony) CeremonyCutoff(context.Context, string) (time.Time, bool, error) {
	return f.at, !f.at.IsZero(), f.err
}

// A Create lost before it reached the agent, whose marker predates the last
// restore ceremony of its Provider, is never retired as unknown (guard
// retire-after-ceremony): the re-send rules apply to it instead.
func TestAgentIdentity_NoRetireBeforeCeremony(t *testing.T) {
	e := newAgentEnv(t)
	e.lie.set(func(l *lyingProvider) { l.dropCreate = true })
	e.r.HostAnswers.Ceremonies = fixedCeremony{at: time.Now().Add(time.Hour)}
	for i := 0; i < 10; i++ {
		e.step(t, 1)
		if a := findAttempt(e.vm(t), contracts.OperationKindCreate); a != nil &&
			a.Phase == infravirtrigaudiov1beta1.OperationAttemptPhaseTerminal {
			assert.NotEqual(t, infravirtrigaudiov1beta1.OperationAttemptOutcomeRetired, a.Outcome,
				"an attempt older than the ceremony is not retired as unknown")
		}
	}
}

// The ceremony cutoff: none without a source or before any ceremony; a
// marker that changed at or before the ceremony predates it; a source that
// cannot be read fails closed (an error).
func TestPredatesCeremony(t *testing.T) {
	ctx := context.Background()
	p := &infravirtrigaudiov1beta1.Provider{}
	p.UID = "p-uid"
	now := time.Now()
	h := &HostAnswers{}
	old, err := h.predatesCeremony(ctx, p, now)
	require.NoError(t, err)
	assert.False(t, old)
	h.Ceremonies = fixedCeremony{}
	old, err = h.predatesCeremony(ctx, p, now)
	require.NoError(t, err)
	assert.False(t, old)
	h.Ceremonies = fixedCeremony{at: now}
	old, err = h.predatesCeremony(ctx, p, now)
	require.NoError(t, err)
	assert.True(t, old)
	old, err = h.predatesCeremony(ctx, p, now.Add(time.Second))
	require.NoError(t, err)
	assert.False(t, old)
	h.Ceremonies = fixedCeremony{err: errors.New("unreadable")}
	_, err = h.predatesCeremony(ctx, p, now)
	require.Error(t, err)
}
