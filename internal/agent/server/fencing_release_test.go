//go:build !virtrigaud_dev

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

package server_test

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/projectbeskar/virtrigaud/internal/agent/answer"
	"github.com/projectbeskar/virtrigaud/internal/agent/trust"
	"github.com/projectbeskar/virtrigaud/internal/agent/trust/trusttest"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
	"github.com/projectbeskar/virtrigaud/internal/operation/grantverify"
)

// TestFencingRelease_RefusesFencingMode: a release build implements no part
// of host-scoped fencing: it loads no host identity whose certificate
// carries a fencing-mode record, and no record puts it in fencing mode (it
// verifies grant version 2 only).
func TestFencingRelease_RefusesFencingMode(t *testing.T) {
	p := trusttest.NewWithRecord(t, func(r *hostidentity.Record) { r.Mode, r.FenceFloor = hostidentity.ModeFencing, 50 })
	dir := t.TempDir()
	p.WriteTrust(t, filepath.Join(dir, "trust"))
	p.WritePKI(t, filepath.Join(dir, "pki"))
	cfg, err := trust.LoadConfig(filepath.Join(dir, "trust"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := trust.LoadIdentity(filepath.Join(dir, "pki"), cfg, time.Now(), nil, p.HostKey); !errors.Is(err, trust.ErrIdentity) {
		t.Fatalf("a fencing-mode certificate: %v, want a refused identity", err)
	}
	rec := hostidentity.Record{Mode: hostidentity.ModeFencing, FenceFloor: 50}
	if answer.FencingMode(rec) || answer.GrantVersionFor(rec) != grantverify.LedgerGrantVersion {
		t.Fatal("a release build is in fencing mode")
	}
}
