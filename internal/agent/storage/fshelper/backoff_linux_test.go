//go:build virtrigaud_dev && linux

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

package fshelper

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/client"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/hostsup/hostsuppb"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/role"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/label"
)

// countFS counts the requests that reach the helper and answers each with
// err[pool].
type countFS struct {
	calls map[string]int
	err   map[string]error
}

func (c *countFS) answer(pool string) error {
	c.calls[pool]++
	return c.err[pool]
}

func (c *countFS) Relabel(_ context.Context, t client.Target, _ label.Key) error {
	return c.answer(t.Pool)
}

func (c *countFS) SetProjectQuota(_ context.Context, t client.Target, _ uint32, _ uint64) error {
	return c.answer(t.Pool)
}

func (c *countFS) ClearProjectQuota(_ context.Context, t client.Target, _ uint32) error {
	return c.answer(t.Pool)
}

// After a pool identity refusal the agent leaves that pool alone for longer
// than the helper's idle exit, so the helper can go idle and restart with
// the pool in view; other pools and other refusals are not paused (guard
// fshelper-pool-identity-backoff).
func TestBackoffAfterPoolIdentityRefusal(t *testing.T) {
	require.Greater(t, PoolIdentityBackoff, role.FSIdleExit, "the pause outlasts the helper's idle exit")
	now := time.Unix(1_000_000, 0)
	h := &countFS{calls: map[string]int{}, err: map[string]error{
		"p1": &client.StatusError{Status: pb.Status_TARGET_MISMATCH, Reason: role.ReasonPoolIdentity},
		"p2": &client.StatusError{Status: pb.Status_TARGET_MISMATCH, Reason: role.ReasonProject},
	}}
	b := &Backoff{Helper: h, Now: func() time.Time { return now }}
	ctx := context.Background()
	t1 := client.Target{Pool: "p1"}

	err := b.SetProjectQuota(ctx, t1, 7, 1<<20)
	var se *client.StatusError
	require.ErrorAs(t, err, &se)
	assert.Equal(t, 1, h.calls["p1"])

	// Every verb about p1 is answered locally during the pause.
	assert.ErrorIs(t, b.SetProjectQuota(ctx, t1, 7, 1<<20), ErrPoolBackoff)
	assert.ErrorIs(t, b.ClearProjectQuota(ctx, t1, 7), ErrPoolBackoff)
	assert.ErrorIs(t, b.Relabel(ctx, t1, label.Key{}), ErrPoolBackoff)
	now = now.Add(role.FSIdleExit + time.Second)
	assert.ErrorIs(t, b.SetProjectQuota(ctx, t1, 7, 1<<20), ErrPoolBackoff, "still paused just past the idle exit")
	assert.Equal(t, 1, h.calls["p1"], "the helper is not asked during the pause")

	// Other pools, and refusals for other reasons, go on.
	assert.NoError(t, b.SetProjectQuota(ctx, client.Target{Pool: "p3"}, 8, 1<<20))
	for i := 0; i < 3; i++ {
		assert.Error(t, b.SetProjectQuota(ctx, client.Target{Pool: "p2"}, 9, 1<<20))
	}
	assert.Equal(t, 3, h.calls["p2"])

	// After the pause the helper is asked again.
	now = now.Add(PoolIdentityBackoff)
	h.err["p1"] = nil
	assert.NoError(t, b.SetProjectQuota(ctx, t1, 7, 1<<20))
	assert.Equal(t, 2, h.calls["p1"])
	assert.NoError(t, b.Relabel(ctx, t1, label.Key{}))
}

// A transport failure is not a pool refusal: no pause.
func TestBackoffIgnoresOtherErrors(t *testing.T) {
	h := &countFS{calls: map[string]int{}, err: map[string]error{"p1": errors.New("dial: connection refused")}}
	b := &Backoff{Helper: h}
	for i := 0; i < 2; i++ {
		assert.Error(t, b.ClearProjectQuota(context.Background(), client.Target{Pool: "p1"}, 1))
	}
	assert.Equal(t, 2, h.calls["p1"])
}
