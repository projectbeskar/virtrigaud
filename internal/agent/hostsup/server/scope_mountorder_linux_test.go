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

package server

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/go-logr/logr/funcr"

	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/config"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/hostsup/hostsuppb"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/role"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/sysdbus"
)

// TestEnsureScopePoolAddedLater: a pool added to the configuration after
// the scope was created is not in the scope's After=. The scope is neither a
// conflict nor an incomplete layout (nothing is re-created, no repair loop):
// ENSURE_SCOPE and SCOPE_STATUS answer OK and report the uncovered mount
// unit, and it is logged once per change.
func TestEnsureScopePoolAddedLater(t *testing.T) {
	h := newScopeHarness(t)
	l := &logs{}
	h.b.log = funcr.NewJSON(l.add, funcr.Options{})
	o := h.ensure(t)
	expectOutcome(t, "create", o, pb.Status_OK, "")
	if got := readbackOf(t, o.info, layoutMountOrder); got != mountOrderCovered {
		t.Fatalf("mount order of the new scope %q", got)
	}

	h.cfg.Pools = append(h.cfg.Pools, config.Pool{Name: "second", Mount: "/srv/vrtg/second"})
	for _, what := range []string{"ensure", "status"} {
		var out outcome
		if what == "ensure" {
			out = h.ensure(t)
		} else {
			out = h.b.status(context.Background())
		}
		expectOutcome(t, what+" after a pool was added", out, pb.Status_OK, role.ReasonNone)
		if got := readbackOf(t, out.info, layoutMountOrder); got != "uncovered srv-vrtg-second.mount" {
			t.Errorf("%s: mount order %q", what, got)
		}
		if readbackOf(t, out.info, layoutComplete) != "true" {
			t.Errorf("%s: an uncovered mount marked the layout incomplete", what)
		}
	}
	if h.m.startCount() != 1 {
		t.Errorf("the scope was started %d times", h.m.startCount())
	}
	recs := l.records("the VM scope is not ordered after every configured mount: at shutdown it may stop after them; re-creating the scope (which stops every VM) adds the ordering")
	if len(recs) != 1 || !strings.Contains(fmt.Sprint(recs[0]["uncovered"]), "srv-vrtg-second.mount") {
		t.Errorf("the uncovered mount was logged %d times, want once: %v", len(recs), recs)
	}

	// The base ordering is still mandatory on an existing scope.
	h2 := newScopeHarness(t)
	expectOutcome(t, "create", h2.ensure(t), pb.Status_OK, "")
	h2.m.unitOverride[propAfter] = sysdbus.StringsValue([]string{"srv-vrtg-default.mount"})
	expectOutcome(t, "existing scope without the base ordering", h2.ensure(t), pb.Status_SCOPE_CONFLICT, role.ReasonScopeProperty)
}
