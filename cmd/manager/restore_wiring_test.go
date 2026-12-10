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
