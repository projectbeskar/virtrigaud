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
	"strings"
	"testing"
	"time"

	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/client"
)

// TestMountOrderCovers: a spawn onto a pool is allowed only while the scope
// is verified and ordered after the pool's mount unit; a pool the scope
// lacks, an unverified or stale scope, and an order that cannot be decided
// are refused.
func TestMountOrderCovers(t *testing.T) {
	wh := newWatch(t)
	if err := wh.w.MountOrderCovers("/srv/vrtg/a"); !errors.Is(err, ErrMountOrder) {
		t.Fatalf("before any pass: %v", err)
	}
	wh.mkScope(t)
	wh.h.mountOrder = "covered"
	wh.w.Check(context.Background())
	if err := wh.w.MountOrderCovers("/srv/vrtg/a"); err != nil {
		t.Fatalf("covered: %v", err)
	}

	wh.h.mountOrder = "uncovered srv-vrtg-b.mount"
	wh.w.Check(context.Background())
	if err := wh.w.MountOrderCovers("/srv/vrtg/b"); !errors.Is(err, ErrMountOrder) {
		t.Errorf("the pool the scope lacks: %v", err)
	}
	if err := wh.w.MountOrderCovers("/srv/vrtg/a"); err != nil {
		t.Errorf("another pool, still covered: %v", err)
	}

	wh.now = wh.now.Add(time.Minute)
	if err := wh.w.MountOrderCovers("/srv/vrtg/a"); !errors.Is(err, ErrMountOrder) {
		t.Errorf("a stale verification: %v", err)
	}
}

// TestScopeInfoMountOrderCovers: the decision on the readback value itself.
func TestScopeInfoMountOrderCovers(t *testing.T) {
	long := "uncovered " + strings.Repeat("x", 250) + ".mount"
	for _, c := range []struct {
		order, path string
		want        bool
	}{
		{"covered", "/srv/a", true},
		{"uncovered srv-b.mount", "/srv/a", true},
		{"uncovered srv-b.mount", "/srv/b", false},
		{"uncovered srv-a.mount srv-b.mount", "/srv/a", false},
		{"", "/srv/a", false},
		{"uncovered", "/srv/a", false},
		{"something else", "/srv/a", false},
		{long, "/srv/a", false},
		{"uncovered srv-b.mount", "", false},
	} {
		if got := (client.ScopeInfo{MountOrder: c.order}).MountOrderCovers(c.path); got != c.want {
			t.Errorf("%q covers %q = %v, want %v", c.order, c.path, got, c.want)
		}
	}
}

// TestMountOrderNotedOnCreate: a pass that creates the scope notes its
// mount order too, so a spawn is allowed right after the scope is created.
func TestMountOrderNotedOnCreate(t *testing.T) {
	wh := newWatch(t)
	wh.h.statusErr = missingErr
	wh.h.createOnEnsure = true
	wh.h.mountOrder = "covered"
	if s := wh.w.Check(context.Background()); s.Verdict != Replaced {
		t.Fatalf("pass %+v", s)
	}
	if err := wh.w.MountOrderCovers("/srv/vrtg/a"); err != nil {
		t.Errorf("after the create pass: %v", err)
	}
}
