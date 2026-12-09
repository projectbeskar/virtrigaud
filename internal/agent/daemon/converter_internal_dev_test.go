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
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"golang.org/x/sys/unix"

	"github.com/projectbeskar/virtrigaud/internal/agent/config"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/cgroupfs"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/client"
	hsconfig "github.com/projectbeskar/virtrigaud/internal/agent/hostsup/config"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/layout"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/scopewatch"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal/journaltest"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/helper"
)

// verifiedScope is a scope helper whose scope is the fake scope directory,
// ordered after every mount but the ones in missing.
type verifiedScope struct {
	ino     uint64
	boot    [16]byte
	missing []string
}

func (v verifiedScope) info() client.ScopeInfo {
	order := "covered"
	if len(v.missing) > 0 {
		order = "uncovered"
		for _, m := range v.missing {
			order += " " + layout.MountUnit(m)
		}
	}
	return client.ScopeInfo{BootID: v.boot, CgroupID: v.ino, Anchored: true, LayoutComplete: true, MountOrder: order}
}

func (v verifiedScope) ScopeStatus(context.Context) (client.ScopeInfo, error) { return v.info(), nil }

func (v verifiedScope) EnsureScope(context.Context) (client.ScopeInfo, error) { return v.info(), nil }

// recordingVMM is the vmm role: it records every call and refuses the slot,
// so that a request the gate let through stops at RESERVE_SLOT.
type recordingVMM struct {
	mu    sync.Mutex
	calls []string
}

var errStopHere = errors.New("the test stops at RESERVE_SLOT")

func (r *recordingVMM) add(s string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, s)
}

func (r *recordingVMM) list() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.calls...)
}

func (r *recordingVMM) ReserveSlot(context.Context, []byte) (client.Slot, error) {
	r.add("reserve")
	return client.Slot{}, errStopHere
}

func (r *recordingVMM) Spawn(context.Context, client.SpawnRequest) (client.Started, error) {
	r.add("spawn")
	return client.Started{}, errStopHere
}

func (r *recordingVMM) Wait(context.Context, []byte, time.Duration) (client.WaitResult, error) {
	r.add("wait")
	return client.WaitResult{}, errStopHere
}

func (r *recordingVMM) RemoveLeaf(context.Context, uint64, layout.Kind, string) error {
	r.add("remove")
	return nil
}

func (r *recordingVMM) KillLeaf(context.Context, uint64, layout.Kind, string) error {
	r.add("kill-leaf")
	return nil
}

func (r *recordingVMM) KillHelpers(context.Context, uint64, []byte) error {
	r.add("kill-helpers")
	return nil
}

// TestConverterSpawnsThroughTheGate: the daemon's image converter is built
// with the real spawn gate over the real scope watcher: a conversion
// workload on a pool the verified VM scope is not ordered after is refused
// (ErrPoolNotCovered) before the vmm helper is asked anything, while one on
// a covered pool passes the gate and reaches RESERVE_SLOT. Without the
// watcher the converter is not built at all, and without the host helpers
// there is none (qcow2 stays refused).
func TestConverterSpawnsThroughTheGate(t *testing.T) {
	covered, uncovered := t.TempDir(), t.TempDir()
	slice := t.TempDir()
	if err := os.Mkdir(filepath.Join(slice, layout.ScopeUnit), 0o755); err != nil {
		t.Fatal(err)
	}
	var st unix.Stat_t
	if err := unix.Stat(filepath.Join(slice, layout.ScopeUnit), &st); err != nil {
		t.Fatal(err)
	}
	boot := [16]byte{1, 2, 3}
	j, err := openTestJournal(t, journaltest.FastTempDir(t), journaltest.NewMemFS(), config.HostHelperStorage)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = j.Close() })
	vmm := &recordingVMM{}
	h := &hostHelpers{scope: verifiedScope{ino: st.Ino, boot: boot, missing: []string{uncovered}}, vmm: vmm,
		log: logr.Discard(), cfg: &hsconfig.Config{}}
	h.tune = func(o *scopewatch.Options) {
		o.BootID = func() ([16]byte, error) { return boot, nil }
		o.OpenSlice = func() (cgroupfs.Dir, error) {
			return cgroupfs.Open(slice, cgroupfs.Options{Statfs: func(_ int, s *unix.Statfs_t) error {
				s.Type = unix.CGROUP2_SUPER_MAGIC
				return nil
			}})
		}
		o.Every = time.Hour
	}
	s := &agentStorage{sc: &config.StorageConfig{Pools: []config.StoragePool{{Name: "pool-a", Path: covered}, {Name: "pool-b", Path: uncovered}}}, helpers: h}

	if _, err := s.converter(); err == nil {
		t.Fatal("a converter was built without the scope watcher's spawn gate")
	}
	if err := h.identify(context.Background(), fakeIdentifier{}); err != nil {
		t.Fatal(err)
	}
	if err := h.startWatcher(context.Background(), j); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		h.stop(ctx)
	})
	if _, ok := h.watcher.VerifiedScope(); !ok {
		t.Fatalf("the watcher did not verify the fake scope: %+v", h.watcher.State())
	}
	conv, err := s.converter()
	if err != nil || conv == nil {
		t.Fatalf("the converter: %v", err)
	}
	source := func(dir string) *os.File {
		f, err := os.Open(filepath.Join(dir, "source.part")) // #nosec G304 -- a test file
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = f.Close() })
		return f
	}
	// A header the runner accepts: version 3, no backing file, no feature.
	header := make([]byte, 104)
	copy(header, "QFI\xfb\x00\x00\x00\x03")
	header[103] = 104 // header_length
	for _, d := range []string{covered, uncovered} {
		if err := os.WriteFile(filepath.Join(d, "source.part"), header, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	_, err = conv.Info(context.Background(), [16]byte{1}, "pool-b", source(uncovered), 0)
	if !errors.Is(err, helper.ErrPoolNotCovered) || !errors.Is(err, scopewatch.ErrMountOrder) {
		t.Fatalf("a workload on an uncovered pool: %v", err)
	}
	if calls := vmm.list(); len(calls) != 0 {
		t.Fatalf("a workload on an uncovered pool reached the vmm helper: %v", calls)
	}
	_, err = conv.Info(context.Background(), [16]byte{2}, "pool-x", source(uncovered), 0)
	if !errors.Is(err, helper.ErrPoolNotCovered) || len(vmm.list()) != 0 {
		t.Fatalf("a workload on an unconfigured pool: %v %v", err, vmm.list())
	}

	_, err = conv.Info(context.Background(), [16]byte{3}, "pool-a", source(covered), 0)
	if !errors.Is(err, errStopHere) {
		t.Fatalf("a workload on a covered pool: %v", err)
	}
	if calls := vmm.list(); len(calls) == 0 || calls[0] != "reserve" {
		t.Fatalf("a workload on a covered pool did not reach RESERVE_SLOT: %v", calls)
	}

	var none *agentStorage
	if c, err := none.converter(); c != nil || err != nil {
		t.Errorf("no storage: %v %v", c, err)
	}
	if c, err := (&agentStorage{}).converter(); c != nil || err != nil {
		t.Errorf("no host helpers: %v %v", c, err)
	}
}
