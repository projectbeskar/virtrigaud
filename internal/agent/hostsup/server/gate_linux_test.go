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
	"errors"
	"path/filepath"
	"testing"

	pb "github.com/projectbeskar/virtrigaud/internal/agent/hostsup/hostsuppb"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/layout"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/role"
)

// The gate: a launcher starts in the helper's own cgroup, held at its gate;
// the helper moves it into its leaf, verifies it there (its /proc cgroup is
// the leaf's, and the leaf holds only it) and only then opens the gate. A
// launcher that cannot be moved, shows another cgroup or shares its leaf is
// never admitted, and is killed and reaped.

// TestSpawnGateAdmitsInLeaf: a helper workload and a VMM are admitted only
// once they are in their leaf.
func TestSpawnGateAdmitsInLeaf(t *testing.T) {
	h := newSpawnHarness(t, nil)
	o := h.spawn(testOpID(41))
	expectSpawn(t, "helper workload", o, pb.Status_OK, "")
	leaf, err := layout.HelperLeafName(testOpID(41))
	if err != nil {
		t.Fatal(err)
	}
	c := h.l.child(int(o.started.GetPid()))
	if ok, in := c.wasAdmitted(); !ok || in != filepath.Join(h.k.scopePath(), layout.HelpersDir, leaf) {
		t.Errorf("helper workload admitted %v in %q", ok, in)
	}

	vh, _ := newVMHarness(t, nil, nil)
	vo, _ := vh.spawnVM("vm-a")
	expectSpawn(t, "VMM", vo, pb.Status_OK, "")
	vc := vh.l.child(int(vo.started.GetPid()))
	if ok, in := vc.wasAdmitted(); !ok || in != filepath.Join(vh.k.scopePath(), layout.VMsDir, "vm-a") {
		t.Errorf("VMM admitted %v in %q", ok, in)
	}
}

// TestSpawnGateRefusals: a launcher whose move fails, whose /proc shows
// another cgroup, or whose leaf holds another process is refused, never
// admitted, and killed.
func TestSpawnGateRefusals(t *testing.T) {
	for name, c := range map[string]struct {
		mod    func(h *spawnHarness)
		status pb.Status
		reason string
	}{
		"move refused": {mod: func(h *spawnHarness) { h.k.procsWriteErr = errors.New("EACCES") },
			status: pb.Status_SPAWN_FAILED, reason: role.ReasonExec},
		"another cgroup in /proc": {mod: func(h *spawnHarness) { h.l.state = func(st *procState) { st.cgroup += "x" } },
			status: pb.Status_READINESS_FAILED, reason: role.ReasonReadiness},
		"an intruder in the leaf": {mod: func(h *spawnHarness) { h.l.intruder = 4242 },
			status: pb.Status_LEAF_BUSY, reason: role.ReasonLeafPopulated},
	} {
		for _, vm := range []bool{false, true} {
			t.Run(name, func(t *testing.T) {
				var h *spawnHarness
				var o spawnOutcome
				if vm {
					h, _ = newVMHarness(t, nil, nil)
					h.mustCreateVM("vm-a")
					c.mod(h)
					o, _ = h.spawnVM("vm-a")
				} else {
					h = newSpawnHarness(t, nil)
					c.mod(h)
					o = h.spawn(testOpID(42))
				}
				expectSpawn(t, name, o, c.status, c.reason)
				ch := h.l.child(40001)
				if ch == nil {
					t.Fatal("nothing started")
				}
				if ok, _ := ch.wasAdmitted(); ok {
					t.Error("a refused launcher was admitted")
				}
				if !ch.wasKilled() {
					t.Error("a refused launcher was not killed")
				}
				waitFor(t, "the reap", ch.wasReaped)
			})
		}
	}
}
