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
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/config"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/layout"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/sysdbus"
	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
)

// Scope property names, as systemd names them.
const (
	propSlice                = "Slice"
	propDelegate             = "Delegate"
	propDelegateControllers  = "DelegateControllers"
	propOOMPolicy            = "OOMPolicy"
	propRefuseManualStop     = "RefuseManualStop"
	propManagedOOMPreference = "ManagedOOMPreference"
	propCollectMode          = "CollectMode"
	propAfter                = "After"
	propBefore               = "Before"
	propWantsMountsFor       = "WantsMountsFor"
	propTimeoutStopUSec      = "TimeoutStopUSec"
	propPIDs                 = "PIDs"
	propPIDFDs               = "PIDFDs"
	propControlGroup         = "ControlGroup"
	propActiveState          = "ActiveState"
	propDevicePolicy         = "DevicePolicy"
	propDeviceAllow          = "DeviceAllow"
)

// Values of the scope properties.
const (
	valueOOMContinue      = "continue"
	valueOOMOmit          = "omit"
	valueCollectInactive  = "inactive-or-failed"
	valueActive           = "active"
	valueDeviceClosed     = "closed"
	unitRemoteFS          = "remote-fs.target"
	unitSysext            = "systemd-sysext.service"
	unitVMShutdown        = "vrtg-vm-shutdown.service"
	scopeStartMode        = "fail"
	readbackValueMaxBytes = 256
)

// scopeStopTimeout is the scope's stop timeout: a deliberate, bounded wait
// between SIGTERM and SIGKILL for what is left in the scope. The scope is
// ordered Before=vrtg-vm-shutdown.service, so at shutdown its stop starts
// only once the shutdown unit's stop (the graceful stop of every VM, up to
// that unit's TimeoutStopSec) has ended: the two waits add up. What is left
// by then is a VM monitor that did not stop gracefully, and the anchor,
// which exits on SIGTERM, so a long second wait buys little and only delays
// the host's shutdown. A test ties this value to the shutdown unit's.
const scopeStopTimeout = 90 * time.Second

// delegatedControllers are the controllers the scope delegates.
var delegatedControllers = []string{"cpu", "memory", "pids"}

// rule is how a property read back is compared with what was asked.
type rule uint8

const (
	// ruleEqual: the value read back equals the one asked.
	ruleEqual rule = iota
	// ruleSuperset: the set read back holds every member asked (systemd
	// adds implicit members).
	ruleSuperset
	// ruleDevices: the device list read back grants exactly the devices
	// asked, each with exactly its rights (no other device, no other right).
	ruleDevices
)

// scopeProp is one property of the scope.
type scopeProp struct {
	name string
	// iface is the D-Bus interface it is read back from.
	iface string
	rule  rule
	value sysdbus.Value
}

// mandatoryProps are the properties the scope must have; a refusal or a
// readback mismatch of any is an unsupported host. The anchor's PIDs or
// PIDFDs are not read back (systemd does not expose them): the scope's
// cgroup.procs is checked instead.
func mandatoryProps(mountUnits []string) []scopeProp {
	after := append([]string{unitRemoteFS, unitSysext}, mountUnits...)
	props := []scopeProp{
		{propSlice, sysdbus.InterfaceScope, ruleEqual, sysdbus.StringValue(layout.SliceUnit)},
		{propDelegate, sysdbus.InterfaceScope, ruleEqual, sysdbus.BoolValue(true)},
		{propDelegateControllers, sysdbus.InterfaceScope, ruleSuperset, sysdbus.StringsValue(delegatedControllers)},
		{propOOMPolicy, sysdbus.InterfaceScope, ruleEqual, sysdbus.StringValue(valueOOMContinue)},
		{propRefuseManualStop, sysdbus.InterfaceUnit, ruleEqual, sysdbus.BoolValue(true)},
		{propManagedOOMPreference, sysdbus.InterfaceScope, ruleEqual, sysdbus.StringValue(valueOOMOmit)},
		{propCollectMode, sysdbus.InterfaceUnit, ruleEqual, sysdbus.StringValue(valueCollectInactive)},
		{propAfter, sysdbus.InterfaceUnit, ruleSuperset, sysdbus.StringsValue(after)},
		{propBefore, sysdbus.InterfaceUnit, ruleSuperset, sysdbus.StringsValue([]string{unitVMShutdown})},
		{propDevicePolicy, sysdbus.InterfaceScope, ruleEqual, sysdbus.StringValue(valueDeviceClosed)},
		{propDeviceAllow, sysdbus.InterfaceScope, ruleDevices, sysdbus.DeviceAllowValue(scopeDevices)},
	}
	if guard.Off(guard.ScopeDevicePolicy) {
		props = slices.DeleteFunc(props, func(p scopeProp) bool { return p.name == propDevicePolicy || p.name == propDeviceAllow })
	}
	if guard.Off(guard.ScopeCollectMode) {
		props = slices.DeleteFunc(props, func(p scopeProp) bool { return p.name == propCollectMode })
	}
	return props
}

// optionalProps are the properties used when systemd accepts them (decided
// by a probe): mount wants on systemd 256 and later, and the stop timeout.
func optionalProps(mounts []string) []scopeProp {
	return []scopeProp{
		{propWantsMountsFor, sysdbus.InterfaceUnit, ruleSuperset, sysdbus.StringsValue(mounts)},
		{propTimeoutStopUSec, sysdbus.InterfaceScope, ruleEqual, sysdbus.Uint64Value(uint64(scopeStopTimeout / time.Microsecond))},
	}
}

// scopeMounts returns the mount points the scope waits for: the state
// mount and every pool, and their mount units (the root file system has
// none).
func scopeMounts(cfg *config.Config) (paths, units []string) {
	add := func(p string) {
		if p == "" || slices.Contains(paths, p) {
			return
		}
		paths = append(paths, p)
		if u := layout.MountUnit(p); u != "" {
			units = append(units, u)
		}
	}
	add(cfg.VMScope.StateMount)
	for _, p := range cfg.Pools {
		add(p.Mount)
	}
	return paths, units
}

// readback compares the properties read back (unit and scope interfaces)
// with props, and the scope's control group. It returns the readback list
// and the first mismatch.
func readback(props []scopeProp, unit, scope map[string]sysdbus.Value) ([]propReadback, error) {
	var out []propReadback
	var first error
	fail := func(err error) {
		if first == nil {
			first = err
		}
	}
	cg, ok := scope[propControlGroup].String()
	if !ok || cg != layout.ScopeCgroupPath {
		fail(fmt.Errorf("%s is %q, not %q", propControlGroup, cg, layout.ScopeCgroupPath))
	}
	out = append(out, propReadback{propControlGroup, cg})
	for _, p := range props {
		src := scope
		if p.iface == sysdbus.InterfaceUnit {
			src = unit
		}
		got, present := src[p.name]
		ok, rendered := present && compare(p, got), render(p, got, present)
		if !ok && !guard.Off(guard.ScopeReadback) {
			fail(fmt.Errorf("scope property %s read back as %q", p.name, rendered))
		}
		out = append(out, propReadback{p.name, rendered})
	}
	return out, first
}

// propReadback is one rendered property.
type propReadback struct {
	name, value string
}

// compare applies p's rule to the value read back.
func compare(p scopeProp, got sysdbus.Value) bool {
	switch p.rule {
	case ruleDevices:
		want, ok1 := p.value.DeviceAllow()
		have, ok2 := got.DeviceAllow()
		if !ok1 || !ok2 || len(have) != len(want) {
			return false
		}
		for _, w := range want {
			if !slices.Contains(have, w) {
				return false
			}
		}
		return true
	case ruleSuperset:
		want, ok1 := p.value.Strings()
		have, ok2 := got.Strings()
		if !ok1 || !ok2 {
			return false
		}
		for _, w := range want {
			if !slices.Contains(have, w) {
				return false
			}
		}
		return true
	default:
		if want, ok := p.value.String(); ok {
			have, ok := got.String()
			return ok && have == want
		}
		if want, ok := p.value.Bool(); ok {
			have, ok := got.Bool()
			return ok && have == want
		}
		if want, ok := p.value.Uint64(); ok {
			have, ok := got.Uint64()
			return ok && have == want
		}
	}
	return false
}

// render prints a value read back, bounded; for a set rule only the members
// asked for that are present are printed.
func render(p scopeProp, got sysdbus.Value, present bool) string {
	if !present {
		return "<absent>"
	}
	var s string
	if devs, ok := got.DeviceAllow(); ok {
		parts := make([]string, 0, len(devs))
		for _, d := range devs {
			parts = append(parts, d.Path+":"+d.Rights)
		}
		s = strings.Join(parts, " ")
	} else if have, ok := got.Strings(); ok {
		var parts []string
		if want, ok := p.value.Strings(); ok && p.rule == ruleSuperset {
			for _, w := range want {
				if slices.Contains(have, w) {
					parts = append(parts, w)
				}
			}
		} else {
			parts = have
		}
		s = strings.Join(parts, " ")
	} else if v, ok := got.String(); ok {
		s = v
	} else if v, ok := got.Bool(); ok {
		s = strconv.FormatBool(v)
	} else if v, ok := got.Uint64(); ok {
		s = strconv.FormatUint(v, 10)
	} else {
		s = "<" + got.Signature() + ">"
	}
	return truncate(s, readbackValueMaxBytes)
}

// truncate bounds s to n bytes at a rune boundary.
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := n
	for cut > 0 && (s[cut]&0xc0) == 0x80 {
		cut--
	}
	return s[:cut]
}

// refusalNames is the D-Bus error name set that decides an optional property
// as not accepted: systemd does not know the property, or does not accept
// it on a scope.
var refusalNames = []string{sysdbus.ErrInvalidArgs, sysdbus.ErrPropertyReadOnly, sysdbus.ErrUnknownProperty}

// refusedByName reports whether err is a D-Bus refusal of a property by
// name (never by message text).
func refusedByName(err error) bool {
	if guard.Off(guard.ScopeProbeErrorName) {
		return true
	}
	return slices.Contains(refusalNames, sysdbus.ErrorName(err))
}
