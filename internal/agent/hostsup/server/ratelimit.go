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

package server

import (
	"sync"
	"time"

	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/role"
	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
)

// bucket is a token bucket.
type bucket struct {
	rate   role.Rate
	tokens float64
	last   time.Time
}

// newBucket returns a full bucket.
func newBucket(r role.Rate, now time.Time) *bucket {
	return &bucket{rate: r, tokens: float64(r.Burst), last: now}
}

// take takes one token if there is one.
func (b *bucket) take(now time.Time) bool {
	if now.After(b.last) {
		b.tokens += now.Sub(b.last).Seconds() * float64(b.rate.PerSec)
		if b.tokens > float64(b.rate.Burst) {
			b.tokens = float64(b.rate.Burst)
		}
		b.last = now
	}
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

// Limiter applies the per-verb rate limits of role.RateLimit and, on top
// of them, role.StateChangingRoleRate to the state-changing verbs together
// (a helper serves one role, so one limiter is one role's).
type Limiter struct {
	mu      sync.Mutex
	now     func() time.Time
	buckets map[role.Verb]*bucket
	// changing is the bucket shared by every state-changing verb.
	changing *bucket
}

// NewLimiter returns a limiter with full buckets.
func NewLimiter(now func() time.Time) *Limiter {
	t := now()
	l := &Limiter{now: now, buckets: map[role.Verb]*bucket{}, changing: newBucket(role.StateChangingRoleRate, t)}
	for _, v := range role.Verbs() {
		if r, ok := role.RateLimit(v); ok {
			l.buckets[v] = newBucket(r, t)
		}
	}
	return l
}

// Allow reports whether a request for v may be served now. A verb without
// a rate limit always may. A refused request changes nothing.
func (l *Limiter) Allow(v role.Verb) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	b, ok := l.buckets[v]
	if !ok {
		return true
	}
	now := l.now()
	if !b.take(now) {
		if role.StateChanging(v) {
			return guard.Off(guard.HelperRateLimitStateChanging)
		}
		return guard.Off(guard.HelperRateLimit)
	}
	if role.StateChanging(v) && !l.changing.take(now) && !guard.Off(guard.HelperRateLimitStateChangingRole) {
		// Refused by the role's cap: the verb's own token is given back.
		b.tokens++
		return false
	}
	return true
}
