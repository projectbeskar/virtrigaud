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
	"fmt"
	"sync"
	"time"

	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/client"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/role"
	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/label"
)

// PoolIdentityBackoff is how long the agent leaves a pool alone after the
// filesystem helper refused it for its identity: twice the helper's idle
// exit. The helper binds the pools into its mount namespace when it starts,
// so a pool mounted outside its mount unit after that start is refused
// until the helper restarts; a request about the pool more often than the
// idle exit would keep the helper from ever going idle and seeing it. (The
// helper's maximum lifetime covers the case where other pools keep it
// busy.) Exiting on a refusal is no option: a pool that stays unmounted
// would then spend the unit's start limit.
const PoolIdentityBackoff = 2 * role.FSIdleExit

// ErrPoolBackoff is returned, without asking the helper, for a pool the
// helper refused for its identity less than PoolIdentityBackoff ago.
var ErrPoolBackoff = errors.New("fshelper: the pool was refused for its identity; waiting for the filesystem helper to restart")

// FS is the filesystem role as the agent uses it (client.Client).
type FS interface {
	Relabeler
	Quotas
}

// Backoff is an FS that, after the helper refused a pool for its identity,
// answers every request about that pool with ErrPoolBackoff for
// PoolIdentityBackoff, without contacting the helper. Requests about other
// pools go on.
type Backoff struct {
	// Helper is the filesystem role.
	Helper FS
	// Now is the clock (default time.Now).
	Now func() time.Time
	// Wait is the pause after a refusal (default PoolIdentityBackoff).
	Wait time.Duration

	mu    sync.Mutex
	until map[string]time.Time
}

var _ FS = (*Backoff)(nil)

func (b *Backoff) now() time.Time {
	if b.Now != nil {
		return b.Now()
	}
	return time.Now()
}

// check refuses a pool still in its pause.
func (b *Backoff) check(pool string) error {
	if guard.Off(guard.FSHelperPoolIdentityBackoff) {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if u, ok := b.until[pool]; ok {
		if b.now().Before(u) {
			return fmt.Errorf("%w: pool %s until %s", ErrPoolBackoff, pool, u.UTC().Format(time.RFC3339))
		}
		delete(b.until, pool)
	}
	return nil
}

// note starts the pool's pause when err is a pool identity refusal.
func (b *Backoff) note(pool string, err error) error {
	var se *client.StatusError
	if !errors.As(err, &se) || se.Reason != role.ReasonPoolIdentity {
		return err
	}
	wait := b.Wait
	if wait <= 0 {
		wait = PoolIdentityBackoff
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.until == nil {
		b.until = map[string]time.Time{}
	}
	b.until[pool] = b.now().Add(wait)
	return err
}

// Relabel implements Relabeler.
func (b *Backoff) Relabel(ctx context.Context, t client.Target, k label.Key) error {
	if err := b.check(t.Pool); err != nil {
		return err
	}
	return b.note(t.Pool, b.Helper.Relabel(ctx, t, k))
}

// SetProjectQuota implements Quotas.
func (b *Backoff) SetProjectQuota(ctx context.Context, t client.Target, projectID uint32, hardBytes uint64) error {
	if err := b.check(t.Pool); err != nil {
		return err
	}
	return b.note(t.Pool, b.Helper.SetProjectQuota(ctx, t, projectID, hardBytes))
}

// ClearProjectQuota implements Quotas.
func (b *Backoff) ClearProjectQuota(ctx context.Context, t client.Target, projectID uint32) error {
	if err := b.check(t.Pool); err != nil {
		return err
	}
	return b.note(t.Pool, b.Helper.ClearProjectQuota(ctx, t, projectID))
}
