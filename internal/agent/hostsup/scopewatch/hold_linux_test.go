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

package scopewatch

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"

	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/client"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/hostsup/hostsuppb"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/layout"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/role"
)

// slowReadback is what the agent saw when systemd answered the helper's
// read-back too late: the helper's unreadable status, its cause a deadline.
var slowReadback = &client.StatusError{Status: pb.Status_SCOPE_UNKNOWN, Reason: role.ReasonUnreadable}

// confirm runs a pass the helper answers, and returns the scope's inode.
func (wh *watchHarness) confirm(t *testing.T) uint64 {
	t.Helper()
	wh.h.mu.Lock()
	wh.h.statusErr = nil
	wh.h.mu.Unlock()
	s := wh.w.Check(context.Background())
	if (s.Verdict != Verified && s.Verdict != Replaced) || s.Held {
		t.Fatalf("confirming pass %+v", s)
	}
	return s.Identity.CgroupID
}

func (wh *watchHarness) readbackFails(err error) {
	wh.h.mu.Lock()
	wh.h.statusErr = err
	wh.h.mu.Unlock()
}

// TestWatcherHoldsOnSlowReadback: a read-back that cannot be read now (an
// unreadable status, a helper timeout or busy, no answer at all) keeps the
// scope the helper last confirmed while the directory is the same, and the
// fence still sees it verified; the hold ends at the grace, and an answer
// confirms the scope again.
func TestWatcherHoldsOnSlowReadback(t *testing.T) {
	for name, err := range map[string]error{
		"unreadable":   slowReadback,
		"timeout":      &client.StatusError{Status: pb.Status_TIMEOUT, Reason: role.ReasonDeadline},
		"busy":         &client.StatusError{Status: pb.Status_BUSY, Reason: role.ReasonRateLimited},
		"no answer":    fmt.Errorf("scope status: %w", context.DeadlineExceeded),
		"broken (EOF)": errors.New("read: connection reset by peer"),
	} {
		t.Run(name, func(t *testing.T) {
			wh := newWatch(t)
			wh.mkScope(t)
			ino := wh.confirm(t)
			wh.readbackFails(err)
			for i := 1; i <= 6; i++ {
				wh.now = wh.now.Add(DefaultEvery)
				s := wh.w.Check(context.Background())
				if s.Verdict != Verified || !s.Held || s.Identity.CgroupID != ino || !errors.Is(s.Err, err) {
					t.Fatalf("pass %d within the grace: %+v", i, s)
				}
				if gen, ok := wh.w.VerifiedScope(); !ok || gen != ino {
					t.Fatalf("pass %d: VerifiedScope %d, %v", i, gen, ok)
				}
			}
			// 35 s after the confirmation: beyond the grace.
			wh.now = wh.now.Add(DefaultEvery)
			if s := wh.w.Check(context.Background()); s.Verdict != Unreadable || s.Held {
				t.Fatalf("beyond the grace: %+v", s)
			}
			if _, ok := wh.w.VerifiedScope(); ok {
				t.Fatal("verified beyond the grace")
			}
			if wh.h.ensureCount() != 0 {
				t.Error("a slow read-back asked for a scope")
			}
			// An answer confirms the scope again, and a new grace starts.
			wh.now = wh.now.Add(DefaultEvery)
			wh.confirm(t)
			wh.readbackFails(err)
			wh.now = wh.now.Add(DefaultEvery)
			if s := wh.w.Check(context.Background()); !s.Held {
				t.Errorf("after a new confirmation: %+v", s)
			}
		})
	}
}

// TestWatcherHoldOnlyTheConfirmedScope: a slow read-back never keeps a
// scope the helper did not confirm: another directory inode, another
// boot, no confirmation yet, a missing or conflicting answer (which also
// ends what a later slow read-back could keep), a refusal that is not
// transient, or a grace switched off are all decided at once.
func TestWatcherHoldOnlyTheConfirmedScope(t *testing.T) {
	ctx := context.Background()
	unverified := func(t *testing.T, wh *watchHarness, what string) {
		t.Helper()
		wh.now = wh.now.Add(DefaultEvery)
		if s := wh.w.Check(ctx); s.Held || s.Verdict == Verified || s.Verdict == Replaced {
			t.Errorf("%s: %+v", what, s)
		}
		if _, ok := wh.w.VerifiedScope(); ok {
			t.Errorf("%s: still verified", what)
		}
	}

	t.Run("another inode", func(t *testing.T) {
		wh := newWatch(t)
		wh.mkScope(t)
		wh.confirm(t)
		// The scope is replaced; the old directory still exists, so the
		// new one has another inode.
		p := filepath.Join(wh.slice, layout.ScopeUnit)
		if err := os.Rename(p, p+".old"); err != nil {
			t.Fatal(err)
		}
		wh.mkScope(t)
		wh.readbackFails(slowReadback)
		unverified(t, wh, "another inode")
	})
	t.Run("another boot", func(t *testing.T) {
		wh := newWatch(t)
		wh.mkScope(t)
		wh.confirm(t)
		boot2 := boot1
		boot2[0] ^= 0xff
		wh.w.o.BootID = func() ([16]byte, error) { return boot2, nil }
		wh.readbackFails(slowReadback)
		unverified(t, wh, "another boot")
	})
	t.Run("never confirmed", func(t *testing.T) {
		wh := newWatch(t)
		wh.mkScope(t)
		wh.readbackFails(slowReadback)
		unverified(t, wh, "never confirmed")
	})
	t.Run("missing answer", func(t *testing.T) {
		wh := newWatch(t)
		wh.mkScope(t)
		wh.confirm(t)
		wh.readbackFails(missingErr)
		wh.now = wh.now.Add(DefaultEvery)
		if s := wh.w.Check(ctx); s.Verdict != Conflict || s.Held {
			t.Fatalf("directory without unit: %+v", s)
		}
		wh.readbackFails(slowReadback)
		unverified(t, wh, "slow after a conflict")
	})
	t.Run("conflict answer", func(t *testing.T) {
		wh := newWatch(t)
		wh.mkScope(t)
		wh.confirm(t)
		wh.readbackFails(&client.StatusError{Status: pb.Status_SCOPE_CONFLICT, Reason: role.ReasonScopeProperty})
		unverified(t, wh, "property conflict")
	})
	t.Run("not transient", func(t *testing.T) {
		wh := newWatch(t)
		wh.mkScope(t)
		wh.confirm(t)
		wh.readbackFails(&client.StatusError{Status: pb.Status_PEER_REFUSED})
		unverified(t, wh, "peer refused")
	})
	t.Run("grace off", func(t *testing.T) {
		wh := newWatch(t)
		wh.w.o.ReadbackGrace = -1
		wh.mkScope(t)
		wh.confirm(t)
		wh.readbackFails(slowReadback)
		unverified(t, wh, "grace off")
	})
}

// TestWatcherReadbackGraceBounds: the grace defaults to 30 s and is never
// longer than a minute.
func TestWatcherReadbackGraceBounds(t *testing.T) {
	for in, want := range map[time.Duration]time.Duration{
		0: DefaultReadbackGrace, 10 * time.Second: 10 * time.Second, time.Hour: MaxReadbackGrace, -1: -1,
	} {
		w, err := New(Options{Helper: &fakeHelper{}, Store: &memStore{}, ReadbackGrace: in})
		if err != nil || w.o.ReadbackGrace != want {
			t.Errorf("ReadbackGrace %v: %v, %v", in, w.o.ReadbackGrace, err)
		}
	}
}

// TestWatcherHoldLoggedOncePerEpisode: a held episode is logged when it
// starts and when the scope is read back again, not at every pass.
func TestWatcherHoldLoggedOncePerEpisode(t *testing.T) {
	wh := newWatch(t)
	l := &countLog{}
	wh.w.o.Log = funcr.New(l.add, funcr.Options{})
	wh.mkScope(t)
	wh.confirm(t)
	wh.readbackFails(slowReadback)
	for i := 0; i < 3; i++ {
		wh.now = wh.now.Add(DefaultEvery)
		wh.w.Check(context.Background())
	}
	wh.now = wh.now.Add(DefaultEvery)
	wh.confirm(t)
	if n := l.n("VM scope read-back slow; keeping the verified scope"); n != 1 {
		t.Errorf("held logged %d times", n)
	}
	if n := l.n("VM scope read back again"); n != 1 {
		t.Errorf("read back again logged %d times", n)
	}
	if n := l.n("VM scope not verified"); n != 0 {
		t.Errorf("a held pass was logged as not verified %d times", n)
	}
}
