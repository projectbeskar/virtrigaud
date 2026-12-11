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

package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/projectbeskar/virtrigaud/internal/fencing"
)

// fixedEvidence answers one counter.
type fixedEvidence uint64

// HighestAckedCounter implements fencing.HostEvidence.
func (f fixedEvidence) HighestAckedCounter(context.Context, string) (uint64, error) {
	return uint64(f), nil
}

// Before the host controllers bind, the restore hooks retire nothing and
// report no acknowledged counter; once bound they go through them.
func TestRestoreHooks(t *testing.T) {
	ctx := context.Background()
	h := &restoreHooks{}
	require.NoError(t, h.RetireEnrolments(ctx, fencing.ProviderRef{}, []string{"id"}))
	n, err := h.HighestAckedCounter(ctx, "p")
	require.NoError(t, err)
	assert.Zero(t, n)
	var got []string
	h.bind(func(_ context.Context, _ fencing.ProviderRef, ids []string) error {
		got = append(got, ids...)
		return errors.New("retire failed")
	}, fixedEvidence(42))
	require.Error(t, h.RetireEnrolments(ctx, fencing.ProviderRef{}, []string{"id"}))
	assert.Equal(t, []string{"id"}, got)
	n, err = h.HighestAckedCounter(ctx, "p")
	require.NoError(t, err)
	assert.Equal(t, uint64(42), n)
}

// Without a custody that can move to a new generation, or without an
// authority log, there is no restore executor.
func TestNewRestoreExecutorNeedsCustodyAndLog(t *testing.T) {
	assert.Nil(t, newRestoreExecutor(nil, nil, struct{}{}, make([]byte, 16), &restoreHooks{}))
}

// The generation driver exists only with a restore executor, and is the
// executor's attestation.
func TestNewGenerationDriver(t *testing.T) {
	assert.Nil(t, newGenerationDriver(nil, &fencing.Authority{}, &fencing.ObjectLog{}, nil))
	x := &fencing.RestoreExecutor{}
	d := newGenerationDriver(nil, &fencing.Authority{}, &fencing.ObjectLog{}, x)
	require.NotNil(t, d)
	assert.Same(t, d, x.Attestation)
	assert.True(t, d.NeedLeaderElection(), "only the leader attests hosts")
}

// gatedSigner records the grant gate it is given.
type gatedSigner struct{ gate func(uint64) error }

// SetGrantGate records gate.
func (g *gatedSigner) SetGrantGate(gate func(uint64) error) { g.gate = gate }

// A signer that takes a grant gate gets the authority's; any other signer,
// or no authority, is left as it is.
func TestGateGrants(t *testing.T) {
	assert.False(t, gateGrants(struct{}{}, &fencing.Authority{}))
	s := &gatedSigner{}
	assert.False(t, gateGrants(s, nil))
	assert.Nil(t, s.gate)
	assert.True(t, gateGrants(s, &fencing.Authority{}))
	require.NotNil(t, s.gate)
}

// fakeGenSigner is a signer that can move and lists its custody's
// generations.
type fakeGenSigner struct {
	held    []uint64
	used    []uint64
	moveErr error
}

// UseGeneration records the move.
func (f *fakeGenSigner) UseGeneration(_ context.Context, g uint64) error {
	f.used = append(f.used, g)
	return f.moveErr
}

// HeldGenerations lists the custody's generations.
func (f *fakeGenSigner) HeldGenerations(context.Context) ([]uint64, error) { return f.held, nil }

// The start generation fails closed: a Lease that cannot be read is retried
// and then an error, a Lease generation the signer cannot reach is an
// error, and without a Lease generation a custody holding several
// generations holds every fencing Provider at the lowest, never the highest.
func TestDecideStartGeneration(t *testing.T) {
	ctx := context.Background()
	reads := 0
	failing := func() (uint64, bool, error) { reads++; return 0, false, errors.New("unreachable") }
	_, _, err := decideStartGeneration(ctx, failing, &fakeGenSigner{}, 3, time.Millisecond)
	require.Error(t, err)
	assert.Equal(t, leaseReadAttempts, reads, "retried")

	flaky := 0
	read := func() (uint64, bool, error) {
		flaky++
		if flaky < 3 {
			return 0, false, errors.New("not yet")
		}
		return 2, true, nil
	}
	s := &fakeGenSigner{held: []uint64{1, 2, 3}}
	g, hold, err := decideStartGeneration(ctx, read, s, 3, time.Millisecond)
	require.NoError(t, err)
	assert.Equal(t, uint64(2), g)
	assert.False(t, hold)
	assert.Equal(t, []uint64{2}, s.used)

	_, _, err = decideStartGeneration(ctx, func() (uint64, bool, error) { return 2, true, nil }, struct{}{}, 3, time.Millisecond)
	require.Error(t, err, "a signer that cannot move to the Lease's generation")
	_, _, err = decideStartGeneration(ctx, func() (uint64, bool, error) { return 2, true, nil },
		&fakeGenSigner{moveErr: errors.New("not held")}, 3, time.Millisecond)
	require.Error(t, err)

	none := func() (uint64, bool, error) { return 0, false, nil }
	s = &fakeGenSigner{held: []uint64{1, 4}}
	g, hold, err = decideStartGeneration(ctx, none, s, 4, time.Millisecond)
	require.NoError(t, err)
	assert.True(t, hold, "ambiguous: hold")
	assert.Equal(t, uint64(1), g, "never the highest")
	g, hold, err = decideStartGeneration(ctx, none, &fakeGenSigner{held: []uint64{4}}, 4, time.Millisecond)
	require.NoError(t, err)
	assert.False(t, hold)
	assert.Equal(t, uint64(4), g)
}
