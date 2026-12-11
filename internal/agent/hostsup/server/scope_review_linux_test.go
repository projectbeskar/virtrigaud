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
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"

	pb "github.com/projectbeskar/virtrigaud/internal/agent/hostsup/hostsuppb"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/layout"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/role"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/sysdbus"
)

// TestRepairMovePinned: a process that exits while it is moved into
// anchor/ (its pid could now name another process) fails the repair.
func TestRepairMovePinned(t *testing.T) {
	h := newScopeHarness(t)
	expectOutcome(t, "create", h.ensure(t), pb.Status_OK, "")
	stray := 6201
	h.uids[stray] = h.cfg.AnchorUID
	h.exitOnMove[stray] = true
	h.k.place(h.k.scopePath(), stray)
	expectOutcome(t, "exits during the move", h.ensure(t), pb.Status_INTERNAL, role.ReasonInternal)
}

// TestAbortNoDescendants: a stuck anchor alone in the scope root is not
// killed when the root has a child cgroup (cgroup.kill kills the subtree).
func TestAbortNoDescendants(t *testing.T) {
	h := newScopeHarness(t)
	h.sp.stuck = true
	h.m.override[propOOMPolicy] = sysdbus.StringValue("stop")
	h.b.o.Dial = func(context.Context) (sysdbus.Manager, error) { return &childManager{fakeManager: h.m, k: h.k}, nil }
	expectOutcome(t, "mismatch with a child", h.ensure(t), pb.Status_UNSUPPORTED_HOST, role.ReasonScopeProperty)
	if h.k.kills[h.k.scopePath()] != 0 {
		t.Errorf("the scope root with a child was killed: %v", h.k.kills)
	}
}

// childManager creates a child cgroup in the new scope after the start.
type childManager struct {
	*fakeManager
	k *fakeCgroupTree
}

func (c *childManager) StartTransientUnit(ctx context.Context, name, mode string, props []sysdbus.Property) (string, error) {
	job, err := c.fakeManager.StartTransientUnit(ctx, name, mode, props)
	if err == nil && name == layout.ScopeUnit {
		d := filepath.Join(c.k.scopePath(), "stray")
		if err := os.Mkdir(d, 0o755); err != nil {
			return "", err
		}
		c.k.initDir(d)
	}
	return job, err
}

// TestProbeUnitExistsUndecided: a probe answered "unit exists" is
// undecided, never accepted; probe names are unique to the process.
func TestProbeUnitExistsUndecided(t *testing.T) {
	h := newScopeHarness(t)
	h.m.reject[propTimeoutStopUSec] = sysdbus.ErrUnitExists
	expectOutcome(t, "probe exists", h.ensure(t), pb.Status_UNSUPPORTED_HOST, role.ReasonUnsupportedProbe)
	want := fmt.Sprintf("-%d-", os.Getpid())
	for _, p := range h.m.probes {
		if !strings.Contains(p, want) {
			t.Errorf("probe name %q is not unique to the process", p)
		}
	}
}

// TestStatusDuringEnsure: SCOPE_STATUS runs concurrently with ENSURE_SCOPE
// (which probes and records results) without a data race (run with -race).
func TestStatusDuringEnsure(t *testing.T) {
	h := newScopeHarness(t)
	var wg sync.WaitGroup
	stop := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				_ = h.b.status(context.Background())
			}
		}
	}()
	for i := 0; i < 3; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		_ = h.b.ensure(ctx)
		cancel()
	}
	close(stop)
	wg.Wait()
	expectOutcome(t, "status", h.b.status(context.Background()), pb.Status_OK, "")
}

// TestEnsureScopeRequiresIdentity: no scope is created while a mount has
// no filesystem UUID, or still the shipped placeholder.
func TestEnsureScopeRequiresIdentity(t *testing.T) {
	for name, set := range map[string]func(h *scopeHarness){
		"state placeholder": func(h *scopeHarness) { h.cfg.VMScope.StateFSUUID = PlaceholderUUID },
		"state empty":       func(h *scopeHarness) { h.cfg.VMScope.StateFSUUID = "" },
		"pool placeholder":  func(h *scopeHarness) { h.cfg.Pools[0].FSUUID = PlaceholderUUID },
		"pool empty":        func(h *scopeHarness) { h.cfg.Pools[0].FSUUID = "" },
	} {
		h := newScopeHarness(t)
		set(h)
		expectOutcome(t, name, h.ensure(t), pb.Status_UNSUPPORTED_HOST, role.ReasonMount)
		if h.m.startCount() != 0 || len(h.sp.handles) != 0 {
			t.Errorf("%s: something was started", name)
		}
	}
}

// TestVMLeavesNeedRoom: VM leaves may be created only when the configuration
// enables them, and the scope then gives vms/ (and its own bound) room for
// exactly the configured number; without them vms/ has none.
func TestVMLeavesNeedRoom(t *testing.T) {
	vh := newVMMHarness(t)
	o := vh.b.createLeaf(vh.gen, &pb.CreateLeaf{Kind: pb.LeafKind_LEAF_KIND_VM, Name: "vm-1"})
	expectLeaf(t, "VM leaf without VM leaves configured", o, pb.Status_NOT_YET, role.ReasonLeafKindVM)
	for _, enabled := range []bool{false, true} {
		h := newScopeHarness(t)
		if enabled {
			enableVMs(h.cfg)
			h.b = newScopeBackend(h.options(), h.cfg, logr.Discard())
		}
		expectOutcome(t, "create", h.ensure(t), pb.Status_OK, "")
		want := 0
		if enabled {
			want = int(h.cfg.VMLeaves.MaxVMLeaves)
		}
		if got := h.k.read(t, layout.ScopeUnit+"/"+layout.VMsDir+"/"+layout.FileMaxDescendants); got != fmt.Sprint(want) {
			t.Errorf("enabled %v: vms/ bound %s, want %d", enabled, got, want)
		}
		if h.cfg.VMLeafCapacity() != want {
			t.Errorf("enabled %v: capacity %d", enabled, h.cfg.VMLeafCapacity())
		}
	}
}

// TestScopeStopTimeoutAfterShutdownUnit: the scope stops after the VM
// shutdown unit (Before=), so its stop timeout is a second, sequential wait
// after the graceful stop: it is short (90 s), well below the shutdown
// unit's, which the test reads from the unit file.
func TestScopeStopTimeoutAfterShutdownUnit(t *testing.T) {
	b, err := os.ReadFile("../../../../packaging/systemd/vrtg-vm-shutdown.service")
	if err != nil {
		t.Fatal(err)
	}
	var secs int
	for _, line := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "TimeoutStopSec="); ok {
			if _, err := fmt.Sscanf(v, "%d", &secs); err != nil {
				t.Fatalf("TimeoutStopSec=%q", v)
			}
		}
	}
	if secs == 0 {
		t.Fatal("the shutdown unit sets no TimeoutStopSec")
	}
	if scopeStopTimeout != 90*time.Second || scopeStopTimeout >= time.Duration(secs)*time.Second {
		t.Errorf("scope stop timeout %v: want 90 s, below the shutdown unit's %d s", scopeStopTimeout, secs)
	}
	ordered := false
	for _, p := range mandatoryProps(nil) {
		if p.name == propBefore {
			before, _ := p.value.Strings()
			for _, u := range before {
				ordered = ordered || u == unitVMShutdown
			}
		}
	}
	if !ordered {
		t.Error("the scope is not ordered before the shutdown unit: its stop timeout would not be a second wait")
	}
}
