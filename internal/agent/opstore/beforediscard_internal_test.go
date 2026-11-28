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

package opstore

import (
	"bytes"
	"context"
	"testing"

	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/journal/journalpb"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal/journaltest"
)

// hookFixture is a store with one frozen enrolment (prev) and one active one,
// so that every precondition of a discard holds until a test breaks one. The
// hook counts its calls.
type hookFixture struct {
	t     *testing.T
	s     *Store
	prev  []byte
	calls int
}

func newHookFixture(t *testing.T) *hookFixture {
	t.Helper()
	ctx := context.Background()
	j, err := journal.Open(ctx, journal.Options{Dir: journaltest.FastTempDir(t), FS: journaltest.NewMemFS(), Buckets: buckets()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = j.Close() })
	if err := j.EstablishContinuity(ctx); err != nil {
		t.Fatal(err)
	}
	f := &hookFixture{t: t, prev: bytes.Repeat([]byte{1}, idLen)}
	act := bytes.Repeat([]byte{2}, idLen)
	f.s = &Store{j: j, running: map[string]bool{}, dirs: map[string]bool{}}
	f.s.opts.BeforeDiscard = func(context.Context, []byte) error { f.calls++; return nil }
	if _, err := j.Update(ctx, func(tx *journal.Tx) error {
		if err := put(tx, bucketEnrolments, f.prev, &pb.Enrolment{EnrolmentId: f.prev, State: pb.EnrolmentState_ENROLMENT_STATE_FROZEN}); err != nil {
			return err
		}
		if err := put(tx, bucketEnrolments, act, &pb.Enrolment{EnrolmentId: act, State: pb.EnrolmentState_ENROLMENT_STATE_ACTIVE}); err != nil {
			return err
		}
		return put(tx, bucketMeta, keyAgentMeta, &pb.AgentMeta{CurrentEnrolmentId: act})
	}); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *hookFixture) run() {
	f.t.Helper()
	if err := f.s.runBeforeDiscard(context.Background(), f.prev); err != nil {
		f.t.Fatal(err)
	}
}

func (f *hookFixture) pend(ids ...[]byte) {
	f.t.Helper()
	if _, err := f.s.j.Update(context.Background(), func(tx *journal.Tx) error { return writeDiscard(tx, ids) }); err != nil {
		f.t.Fatal(err)
	}
}

// The hook runs when every precondition of the discard holds.
func TestRunBeforeDiscard_RunsWhenTheDiscardWouldStart(t *testing.T) {
	f := newHookFixture(t)
	f.run()
	if f.calls != 1 {
		t.Fatalf("hook calls = %d, want 1", f.calls)
	}
}

// The hook does not run when the discard would be refused, so a refused
// confirmation changes nothing: a freeze in progress, a discard of this
// enrolment already under way, discards at their capacity.
func TestRunBeforeDiscard_NotRunWhenTheDiscardWouldBeRefused(t *testing.T) {
	t.Run("a freeze is in progress", func(t *testing.T) {
		f := newHookFixture(t)
		f.s.freezing.Store(true)
		f.run()
		if f.calls != 0 {
			t.Fatalf("hook ran during a freeze: %d calls", f.calls)
		}
	})
	t.Run("the enrolment is already being discarded", func(t *testing.T) {
		f := newHookFixture(t)
		f.pend(f.prev)
		f.run()
		if f.calls != 0 {
			t.Fatalf("hook ran for an enrolment already being discarded: %d calls", f.calls)
		}
	})
	t.Run("pending discards are at capacity", func(t *testing.T) {
		f := newHookFixture(t)
		ids := make([][]byte, 0, MaxPendingDiscards)
		for i := 0; i < MaxPendingDiscards; i++ {
			ids = append(ids, bytes.Repeat([]byte{byte(0x10 + i)}, idLen))
		}
		f.pend(ids...)
		f.run()
		if f.calls != 0 {
			t.Fatalf("hook ran with %d discards pending: %d calls", MaxPendingDiscards, f.calls)
		}
	})
	t.Run("no other enrolment is active", func(t *testing.T) {
		f := newHookFixture(t)
		if _, err := f.s.j.Update(context.Background(), func(tx *journal.Tx) error {
			return put(tx, bucketMeta, keyAgentMeta, &pb.AgentMeta{})
		}); err != nil {
			t.Fatal(err)
		}
		f.run()
		if f.calls != 0 {
			t.Fatalf("hook ran with no active enrolment: %d calls", f.calls)
		}
	})
	t.Run("one below capacity still runs", func(t *testing.T) {
		f := newHookFixture(t)
		ids := make([][]byte, 0, MaxPendingDiscards-1)
		for i := 0; i < MaxPendingDiscards-1; i++ {
			ids = append(ids, bytes.Repeat([]byte{byte(0x10 + i)}, idLen))
		}
		f.pend(ids...)
		f.run()
		if f.calls != 1 {
			t.Fatalf("hook calls = %d, want 1", f.calls)
		}
	})
}
