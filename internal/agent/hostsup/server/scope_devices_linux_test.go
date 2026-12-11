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
	"slices"
	"testing"

	"github.com/godbus/dbus/v5"

	pb "github.com/projectbeskar/virtrigaud/internal/agent/hostsup/hostsuppb"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/role"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/sysdbus"
)

// TestScopeDevicePolicy: the VM scope is created with a closed device policy
// that allows only /dev/kvm and the basic pseudo devices; a scope that reads
// back another policy, an extra device or another right is an unsupported
// host.
func TestScopeDevicePolicy(t *testing.T) {
	h := newScopeHarness(t)
	expectOutcome(t, "create", h.ensure(t), pb.Status_OK, "")
	u := h.m.units["vrtg-vms.scope"]
	var policy, allow bool
	for _, p := range u.props {
		switch p.Name {
		case propDevicePolicy:
			v, _ := p.Value.String()
			policy = v == valueDeviceClosed
		case propDeviceAllow:
			d, _ := p.Value.DeviceAllow()
			allow = slices.Contains(d, sysdbus.DeviceAllowEntry{Path: "/dev/kvm", Rights: "rw"}) && len(d) == len(scopeDevices)
		}
	}
	if !policy || !allow {
		t.Fatalf("the scope's device properties: policy %v allow %v", policy, allow)
	}
	for name, v := range map[string]sysdbus.Value{
		"an extra device": sysdbus.DeviceAllowValue(append(slices.Clone(scopeDevices), sysdbus.DeviceAllowEntry{Path: "/dev/sda", Rights: "rw"})),
		"another right":   sysdbus.DeviceAllowValue(append([]sysdbus.DeviceAllowEntry{{Path: "/dev/kvm", Rights: "rwm"}}, scopeDevices[1:]...)),
		"a device less":   sysdbus.DeviceAllowValue(scopeDevices[1:]),
	} {
		h := newScopeHarness(t)
		h.m.override[propDeviceAllow] = v
		expectOutcome(t, name, h.ensure(t), pb.Status_UNSUPPORTED_HOST, role.ReasonScopeProperty)
	}
	h2 := newScopeHarness(t)
	h2.m.override[propDevicePolicy] = sysdbus.StringValue("auto")
	expectOutcome(t, "an open policy", h2.ensure(t), pb.Status_UNSUPPORTED_HOST, role.ReasonScopeProperty)
}

// TestDeviceAllowWireForm: a device list as systemd sends it back (an array
// of two-string structures) reads as the list asked.
func TestDeviceAllowWireForm(t *testing.T) {
	wire := sysdbus.NewValue([][]any{{"/dev/kvm", "rw"}, {"/dev/null", "rw"}})
	got, ok := wire.DeviceAllow()
	if !ok || len(got) != 2 || got[0] != (sysdbus.DeviceAllowEntry{Path: "/dev/kvm", Rights: "rw"}) {
		t.Fatalf("decoded %v %v", got, ok)
	}
	if _, ok := sysdbus.NewValue([][]any{{"/dev/kvm"}}).DeviceAllow(); ok {
		t.Fatal("a malformed entry decoded")
	}
	if sig := sysdbus.DeviceAllowValue(scopeDevices).Signature(); sig != dbus.SignatureOf([]struct{ A, B string }{}).String() {
		t.Fatalf("signature %s, want a(ss)", sig)
	}
}
