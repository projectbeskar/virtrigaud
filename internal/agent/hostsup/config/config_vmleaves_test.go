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

package config

import (
	"bytes"
	"errors"
	"testing"
)

// TestConfigVMLeaves: VM leaves are off unless configured, with the kvm
// group; when configured every bound is positive and the cap fits the VM uid
// range; the kvm group never falls in a slot or VM range; the section counts
// in the digest, and a configuration without it keeps its digest.
func TestConfigVMLeaves(t *testing.T) {
	c, err := Parse(sample(t))
	if err != nil {
		t.Fatal(err)
	}
	if c.VMEnabled() || c.VMLeafCapacity() != 0 || c.VMLeaves != nil || c.KVMGID != 0 {
		t.Fatalf("the sample enables VM leaves: %+v %d", c.VMLeaves, c.KVMGID)
	}
	leaves := map[string]any{"maxVMLeaves": 8, "memoryMaxBytes": 1 << 34, "pidsMax": 512, "hostMemoryBytes": 1 << 37}
	good := edited(t, func(m map[string]any) { m["vmLeaves"], m["kvmGID"] = leaves, 992 })
	g, err := Parse(good)
	if err != nil {
		t.Fatal(err)
	}
	if !g.VMEnabled() || g.VMLeafCapacity() != 8 || g.KVMGID != 992 {
		t.Fatalf("parsed %+v %d", g.VMLeaves, g.KVMGID)
	}
	if bytes.Equal(g.Digest(), c.Digest()) {
		t.Error("the VM leaf section does not change the digest")
	}
	vmBase := int(c.VMUIDs.Base)
	for name, mod := range map[string]func(m map[string]any){
		"kvm group without VM leaves": func(m map[string]any) { m["kvmGID"] = 992 },
		"VM leaves without kvm group": func(m map[string]any) { m["vmLeaves"] = leaves },
		"zero cap": func(m map[string]any) {
			m["vmLeaves"], m["kvmGID"] = map[string]any{"maxVMLeaves": 0, "memoryMaxBytes": 1, "pidsMax": 1}, 992
		},
		"zero memory": func(m map[string]any) {
			m["vmLeaves"], m["kvmGID"] = map[string]any{"maxVMLeaves": 1, "memoryMaxBytes": 0, "pidsMax": 1}, 992
		},
		"zero pids": func(m map[string]any) {
			m["vmLeaves"], m["kvmGID"] = map[string]any{"maxVMLeaves": 1, "memoryMaxBytes": 1, "pidsMax": 0}, 992
		},
		"no host budget": func(m map[string]any) {
			m["vmLeaves"], m["kvmGID"] = map[string]any{"maxVMLeaves": 8, "memoryMaxBytes": 1 << 34, "pidsMax": 512}, 992
		},
		"leaves above the host budget": func(m map[string]any) {
			m["vmLeaves"], m["kvmGID"] = map[string]any{"maxVMLeaves": 8, "memoryMaxBytes": 1 << 34, "pidsMax": 512, "hostMemoryBytes": 1<<37 - 1}, 992
		},
		"cap above the limit": func(m map[string]any) {
			m["vmLeaves"], m["kvmGID"] = map[string]any{"maxVMLeaves": MaxVMLeavesLimit + 1, "memoryMaxBytes": 1, "pidsMax": 1}, 992
		},
		"cap above the uid range": func(m map[string]any) {
			m["vmLeaves"], m["kvmGID"] = leaves, 992
			m["vmUIDs"] = map[string]any{"base": vmBase, "count": 4}
		},
		"no VM uid range": func(m map[string]any) {
			m["vmLeaves"], m["kvmGID"] = leaves, 992
			m["vmUIDs"] = map[string]any{"base": 0, "count": 0}
		},
		"kvm group in the VM range":   func(m map[string]any) { m["vmLeaves"], m["kvmGID"] = leaves, vmBase+5 },
		"kvm group in the slot range": func(m map[string]any) { m["vmLeaves"], m["kvmGID"] = leaves, int(c.SlotUIDs.Base) },
		"kvm group the agent's":       func(m map[string]any) { m["vmLeaves"], m["kvmGID"] = leaves, int(c.Agent.UID) },
		"kvm group the signer's":      func(m map[string]any) { m["vmLeaves"], m["kvmGID"] = leaves, int(c.SignerUID) },
		"kvm group the anchor's":      func(m map[string]any) { m["vmLeaves"], m["kvmGID"] = leaves, int(c.AnchorUID) },
		"unknown key": func(m map[string]any) {
			m["vmLeaves"], m["kvmGID"] = map[string]any{"maxVMLeaves": 1, "memoryMaxBytes": 1, "pidsMax": 1, "x": 1}, 992
		},
	} {
		if _, err := Parse(edited(t, mod)); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
}
