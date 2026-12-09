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

package daemon

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"testing"

	"github.com/go-logr/logr"

	"github.com/projectbeskar/virtrigaud/internal/agent/config"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostcheck"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostcheck/hostchecktest"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/client"
	hsconfig "github.com/projectbeskar/virtrigaud/internal/agent/hostsup/config"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/role"
)

// fakeIdentifier answers IDENTIFY per role.
type fakeIdentifier map[role.Role]error

func (f fakeIdentifier) Identify(_ context.Context, r role.Role) (*client.Identity, error) {
	if err := f[r]; err != nil {
		return nil, err
	}
	return &client.Identity{Role: r.String(), ProtocolVersion: 1}, nil
}

// TestIdentifyHelpers: every role must identify; the first failure names
// its refusal reason.
func TestIdentifyHelpers(t *testing.T) {
	if err := identifyHelpers(context.Background(), fakeIdentifier{}, logr.Discard()); err != nil {
		t.Fatalf("all helpers honest: %v", err)
	}
	for _, tc := range []struct {
		r      role.Role
		err    error
		reason string
	}{
		{role.Scope, fmt.Errorf("x: %w", client.ErrUnauthenticated), client.ReasonHelperUnauthenticated},
		{role.VMM, fmt.Errorf("x: %w", client.ErrVersion), client.ReasonHelperVersion},
		{role.FS, fmt.Errorf("x: %w", client.ErrConfig), client.ReasonHelperConfig},
		{role.VMM, errors.New("connection refused"), client.ReasonHelperUnavailable},
	} {
		err := identifyHelpers(context.Background(), fakeIdentifier{tc.r: tc.err}, logr.Discard())
		if err == nil || !strings.HasPrefix(err.Error(), tc.reason+": ") {
			t.Errorf("%s %v: %v, want reason %s", tc.r, tc.err, err, tc.reason)
		}
	}
}

// TestHostHelperCheckOffByDefault: without --dev-host-helper=identify the
// agent does not look for helpers at all.
func TestHostHelperCheckOffByDefault(t *testing.T) {
	for _, v := range []string{"", config.HostHelperOff} {
		d := &daemon{o: Options{Config: &config.Config{DevHostHelper: v}}}
		if _, err := d.checkHostHelpers(context.Background()); err != nil {
			t.Errorf("%q: %v", v, err)
		}
	}
}

// TestLoadHelperConfig: the agent reads the helper configuration only from
// a root-owned file; a missing or insecure one refuses the start with
// reason helper_config.
func TestLoadHelperConfig(t *testing.T) {
	sample, err := os.ReadFile("../../../packaging/helper/helper.json")
	if err != nil {
		t.Fatal(err)
	}
	probe := func() *hostchecktest.Fake {
		return &hostchecktest.Fake{Files: map[string]hostcheck.FileInfo{
			"/":                     {Mode: fs.ModeDir | 0o755},
			"/usr":                  {Mode: fs.ModeDir | 0o755},
			"/usr/share":            {Mode: fs.ModeDir | 0o755},
			"/usr/share/virtrigaud": {Mode: fs.ModeDir | 0o755},
			hsconfig.ImagePath:      {Mode: 0o644},
		}, Content: map[string][]byte{hsconfig.ImagePath: sample}}
	}
	if c, err := loadHelperConfig(probe()); err != nil || c.Agent.UID != 564 {
		t.Fatalf("healthy: %v", err)
	}
	insecure := probe()
	insecure.Files[hsconfig.ImagePath] = hostcheck.FileInfo{Mode: 0o666}
	missing := probe()
	delete(missing.Files, hsconfig.ImagePath)
	for name, p := range map[string]*hostchecktest.Fake{"insecure": insecure, "missing": missing} {
		if _, err := loadHelperConfig(p); err == nil || !strings.HasPrefix(err.Error(), client.ReasonHelperConfig+": ") {
			t.Errorf("%s: %v", name, err)
		}
	}
	// Asked to identify with no configuration, the agent refuses.
	d := &daemon{o: Options{Config: &config.Config{DevHostHelper: config.HostHelperIdentify}, Probe: missing}}
	if _, err := d.checkHostHelpers(context.Background()); err == nil {
		t.Error("identify without a configuration accepted")
	}
}
