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

package ktest

import (
	"os"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// gateExit is the launcher's exit status when its gate closes without its
// byte: nothing ran.
const gateExit = 126

// unixFIONREAD is how many bytes can be read from f now (FIONREAD, which
// is TIOCINQ on Linux).
func unixFIONREAD(f *os.File) (int, error) {
	return unix.IoctlGetInt(int(f.Fd()), unix.TIOCINQ) // #nosec G115 -- a descriptor number
}

// TestGateIsTheFirstAction: the launcher's first action is to wait for its
// gate. Held, it runs on and writes nothing; its gate shut without the byte,
// it exits 126 having written nothing, even with arguments it would refuse
// (so it parsed nothing before the gate); admitted, it runs as usual.
func TestGateIsTheFirstAction(t *testing.T) {
	args := selftestArgs("selftest", "report", testFsize)
	t.Run("held, then admitted", func(t *testing.T) {
		r := launch(t, spec{args: args, fds: profileFDs(t, 2), gateHold: 300 * time.Millisecond})
		if !r.heldQuiet {
			t.Error("the launcher ran, or wrote its report, before its gate opened")
		}
		succeed(t, r)
	})
	t.Run("held, then shut", func(t *testing.T) {
		r := launch(t, spec{args: args, fds: profileFDs(t, 2), gateHold: 300 * time.Millisecond, gateShut: true})
		if !r.heldQuiet {
			t.Error("the launcher ran, or wrote its report, before its gate opened")
		}
		if r.exit != gateExit || r.signaled || r.rawLen != 0 {
			t.Errorf("shut gate: exit %d (signaled %v), %d report bytes; want exit %d and none", r.exit, r.signaled, r.rawLen, gateExit)
		}
	})
	t.Run("shut, with arguments it would refuse", func(t *testing.T) {
		r := launch(t, spec{args: []string{"--bogus"}, fds: profileFDs(t, 2), gateShut: true})
		if r.exit != gateExit || r.rawLen != 0 {
			t.Errorf("shut gate, bad arguments: exit %d, %d report bytes; want exit %d and none (nothing may run before the gate)", r.exit, r.rawLen, gateExit)
		}
	})
	t.Run("shut, with a layout it would refuse", func(t *testing.T) {
		r := launch(t, spec{args: args, fds: profileFDs(t, 1), gateShut: true})
		if r.exit != gateExit || r.rawLen != 0 {
			t.Errorf("shut gate, bad layout: exit %d, %d report bytes; want exit %d and none", r.exit, r.rawLen, gateExit)
		}
	})
}
