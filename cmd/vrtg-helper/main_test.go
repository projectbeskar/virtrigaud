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
	"os"
	"path/filepath"
	"strings"
	"testing"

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
