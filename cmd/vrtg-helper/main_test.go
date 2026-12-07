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

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/role"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/server"
)

// TestDevCommands: the development build's commands, and that a helper
// that cannot be configured or is not privileged exits 2 (never served,
// never restarted by its unit).
func TestDevCommands(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := realMain([]string{"version"}, &stdout, &stderr); code != 0 || stdout.Len() == 0 {
		t.Errorf("version: exit %d", code)
	}
	// A configuration this (non-root) test user owns is refused as not
	// root-owned; run as root, the privilege self-check refuses instead.
	cfg := filepath.Join(t.TempDir(), "helper.json")
	sample, err := os.ReadFile("../../packaging/helper/helper.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg, sample, 0o600); err != nil {
		t.Fatal(err)
	}
	// A build with cgo refuses to serve before reading anything.
	if server.CgoEnabled {
		stderr.Reset()
		if code := realMain([]string{"serve", "--role=vmm"}, &stdout, &stderr); code != 2 || !strings.Contains(stderr.String(), "CGO_ENABLED=0") {
			t.Errorf("cgo build: exit %d\n%s", code, stderr.String())
		}
	}
	for _, args := range [][]string{
		nil, {"nonsense"}, {"serve"}, {"serve", "--role=root"}, {"serve", "--role=vmm", "extra"},
		{"serve", "--role=vmm", "--config=/nonexistent/helper.json"}, {"serve", "--role=fs", "--config=" + cfg},
		{"serve", "--bogus"},
	} {
		stdout.Reset()
		stderr.Reset()
		if code := realMain(args, &stdout, &stderr); code != 2 {
			t.Errorf("%v: exit %d, want 2\n%s", args, code, stderr.String())
		}
	}
}

// TestAnchorCommand: the anchor refuses arguments, and refuses to run
// without a pipe as descriptor 3 (in this test process, descriptor 3 is not
// one).
func TestAnchorCommand(t *testing.T) {
	var stderr bytes.Buffer
	if code := anchorCommand([]string{"extra"}, &stderr); code != 1 {
		t.Errorf("with an argument: exit %d", code)
	}
	var st unix.Stat_t
	if err := unix.Fstat(3, &st); err == nil && st.Mode&unix.S_IFMT == unix.S_IFIFO {
		t.Skip("descriptor 3 of this test process is a pipe")
	}
	if code := realMain([]string{"anchor"}, &bytes.Buffer{}, &stderr); code != 1 {
		t.Errorf("without a lifeline: exit %d", code)
	}
}

// TestRuntimeLimit: the helper bounds GOMAXPROCS at start, whatever the
// environment says, and the anchor runs on one.
func TestRuntimeLimit(t *testing.T) {
	t.Setenv("GOMAXPROCS", "64")
	old := runtime.GOMAXPROCS(0)
	t.Cleanup(func() { runtime.GOMAXPROCS(old) })
	limitRuntime(server.MaxProcs)
	if got := runtime.GOMAXPROCS(0); got != server.MaxProcs || got < 2 || got > 4 {
		t.Errorf("GOMAXPROCS = %d, want %d (2 to 4)", got, server.MaxProcs)
	}
	var stderr bytes.Buffer
	_ = realMain([]string{"serve", "--role=bogus"}, &bytes.Buffer{}, &stderr)
	if got := runtime.GOMAXPROCS(0); got != server.MaxProcs {
		t.Errorf("serve left GOMAXPROCS = %d", got)
	}
	if anchorMaxProcs != 1 {
		t.Errorf("anchor GOMAXPROCS %d", anchorMaxProcs)
	}
}

// TestServeExit: a vmm role that drained after a change of its binary or
// launcher exits with status 3 (restarted with the new binary; status 2
// alone stops restarts), a stop exits 0 and a failure 1.
func TestServeExit(t *testing.T) {
	log := newLogger(&bytes.Buffer{})
	for _, c := range []struct {
		err  error
		want int
	}{
		{nil, exitOK}, {context.Canceled, exitOK}, {fmt.Errorf("serve: %w", server.ErrRestart), exitRestart},
		{errors.New("accept: broken"), exitFailure},
	} {
		if got := serveExit(c.err, role.VMM, log); got != c.want {
			t.Errorf("%v: exit %d, want %d", c.err, got, c.want)
		}
	}
	if exitRestart == exitConfig || exitRestart == exitOK {
		t.Error("the restart status must differ from 0 and from the unit's RestartPreventExitStatus=2")
	}
}

// TestLauncherPin: only a 32-byte hex digest pins a launcher.
func TestLauncherPin(t *testing.T) {
	good := strings.Repeat("ab", 32)
	if p := launcherPin(good); len(p) != 32 || p[0] != 0xab {
		t.Errorf("pin %x", p)
	}
	for _, s := range []string{"", "ab", strings.Repeat("ab", 31), strings.Repeat("zz", 32), good + "00"} {
		if launcherPin(s) != nil {
			t.Errorf("%q pinned a launcher", s)
		}
	}
}
