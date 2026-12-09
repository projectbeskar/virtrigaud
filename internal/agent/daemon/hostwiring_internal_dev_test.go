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
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"

	"github.com/projectbeskar/virtrigaud/internal/agent/config"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/client"
	hsconfig "github.com/projectbeskar/virtrigaud/internal/agent/hostsup/config"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/scopewatch"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal/journaltest"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/fshelper"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/label"
)

// countScope is a scope helper that counts its calls.
type countScope struct{ calls atomic.Int32 }

func (c *countScope) ScopeStatus(context.Context) (client.ScopeInfo, error) {
	c.calls.Add(1)
	return client.ScopeInfo{}, errors.New("unreachable in this test")
}

func (c *countScope) EnsureScope(context.Context) (client.ScopeInfo, error) {
	c.calls.Add(1)
	return client.ScopeInfo{}, errors.New("unreachable in this test")
}

func openTestJournal(t *testing.T, dir string, mem *journaltest.MemFS, mode string) (*journal.Store, error) {
	t.Helper()
	s, err := journal.Open(context.Background(), scopeJournalOptions(mode, journal.Options{Dir: dir, FS: mem, OpenTimeout: 200 * time.Millisecond}))
	if err != nil {
		return nil, err
	}
	if err := s.EstablishContinuity(context.Background()); err != nil {
		_ = s.Close()
		return nil, err
	}
	return s, nil
}

// TestWatcherFirstPassAfterIdentify: the scope watcher's first pass runs
// only once every host helper identified; before that the watcher is
// refused and nothing reads the scope (guard
// helper-identify-before-watcher).
func TestWatcherFirstPassAfterIdentify(t *testing.T) {
	j, err := openTestJournal(t, journaltest.FastTempDir(t), journaltest.NewMemFS(), config.HostHelperStorage)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = j.Close() })
	var passes atomic.Int32
	h := &hostHelpers{scope: &countScope{}, log: logr.Discard(), cfg: &hsconfig.Config{}}
	h.tune = func(o *scopewatch.Options) {
		o.BootID = func() ([16]byte, error) {
			passes.Add(1)
			return [16]byte{}, errors.New("no boot id in this test")
		}
		o.Every = time.Hour
	}
	if err := h.startWatcher(context.Background(), j); !errors.Is(err, errNotIdentified) {
		t.Fatalf("a watcher before IDENTIFY: %v", err)
	}
	if n := passes.Load(); n != 0 {
		t.Fatalf("%d scope passes ran before the helpers identified", n)
	}
	if err := h.identify(context.Background(), fakeIdentifier{}); err != nil {
		t.Fatal(err)
	}
	if err := h.startWatcher(context.Background(), j); err != nil {
		t.Fatal(err)
	}
	if n := passes.Load(); n < 1 {
		t.Error("the first pass did not run at start")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	h.stop(ctx)
}

// TestScopeJournalOptionsKept: a store that holds a scope record (its
// minimum reader raised) still opens when the agent restarts without
// --dev-host-helper=storage (guard scope-journal-options-kept).
func TestScopeJournalOptionsKept(t *testing.T) {
	dir, mem := journaltest.FastTempDir(t), journaltest.NewMemFS()
	s, err := openTestJournal(t, dir, mem, config.HostHelperStorage)
	if err != nil {
		t.Fatal(err)
	}
	if err := (scopewatch.JournalStore{J: s}).Put(context.Background(), scopewatch.Record{CgroupID: 7, CreatedUnix: 1}); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	for _, mode := range []string{"", config.HostHelperOff, config.HostHelperIdentify} {
		s, err := openTestJournal(t, dir, mem, mode)
		if err != nil {
			t.Fatalf("mode %q: the store with a scope record does not open: %v", mode, err)
		}
		_ = s.Close()
	}
}

// helperConfig is a helper configuration with a project id range, a VM uid
// range and a label map.
func helperConfig() *hsconfig.Config {
	return &hsconfig.Config{
		VMUIDs:     hsconfig.Range{Base: 200000, Count: 100},
		ProjectIDs: hsconfig.ProjectIDs{Base: 5000, Count: 64, MaxBytesPerBinding: 1 << 40},
		SELinux: hsconfig.SELinux{User: "system_u", Role: "object_r", Sensitivity: "s0",
			Types:      hsconfig.SELinuxTypes{VMImage: "svirt_image_t", VMDir: "svirt_home_t"},
			Categories: hsconfig.CategoryRange{Min: 100, Max: 120}},
	}
}

// TestStorageHooks: the identified helpers give the storage a quota hook
// with the configured project id range and, with a label map, a labeler
// whose label is a distinct category pair per VM uid; outside the range a
// key that fails its check (the label is refused, never left off). An agent
// uid inside a VM uid range, a VM uid range larger than the category pairs,
// and helpers not yet identified are refused.
func TestStorageHooks(t *testing.T) {
	sc := &config.StorageConfig{VMUIDBase: 200000, VMUIDCount: 100}
	h := &hostHelpers{cfg: helperConfig(), fs: &fshelper.Backoff{}, log: logr.Discard()}
	if _, err := h.storageHooks(sc, 1000); !errors.Is(err, errNotIdentified) {
		t.Fatalf("before IDENTIFY: %v", err)
	}
	h.identified = true
	hooks, err := h.storageHooks(sc, 1000)
	if err != nil {
		t.Fatal(err)
	}
	if hooks.quota == nil || hooks.projects != (storage.ProjectRange{Base: 5000, Count: 64}) || hooks.maxBytes != 1<<40 {
		t.Errorf("quota hook %v, range %+v", hooks.quota, hooks.projects)
	}
	if hooks.labeler == nil || hooks.labelFor == nil {
		t.Fatal("no labeler with a label map")
	}
	m := hooks.labeler.Map
	seen := map[label.Key]bool{}
	for uid := uint32(200000); uid < 200100; uid++ {
		k, ok := hooks.labelFor("vm", uid)
		k.Type = label.TypeVMImage // the binding layer sets the type
		if !ok || k.Check(m) != nil || seen[k] {
			t.Fatalf("uid %d: %+v %v (%v)", uid, k, ok, k.Check(m))
		}
		seen[k] = true
	}
	for _, uid := range []uint32{199999, 200100} {
		k, ok := hooks.labelFor("vm", uid)
		k.Type = label.TypeVMImage
		if !ok || k.Check(m) == nil {
			t.Errorf("uid %d outside the range got a valid label %+v (%v)", uid, k, ok)
		}
	}

	if _, err := h.storageHooks(sc, 200050); err == nil {
		t.Error("an agent uid inside the VM uid range was accepted")
	}
	if _, err := h.storageHooks(&config.StorageConfig{VMUIDBase: 300000, VMUIDCount: 10}, 200001); err == nil {
		t.Error("an agent uid inside the helper's VM uid range was accepted")
	}
	if _, err := h.storageHooks(&config.StorageConfig{VMUIDBase: 200000, VMUIDCount: 1000}, 1000); err == nil {
		t.Error("more VM uids than category pairs were accepted")
	}
	h.cfg.SELinux = hsconfig.SELinux{}
	if hooks, err = h.storageHooks(sc, 1000); err != nil || hooks.labeler != nil || hooks.labelFor != nil {
		t.Errorf("without a label map: %+v %v", hooks, err)
	}
	h.cfg.ProjectIDs = hsconfig.ProjectIDs{}
	if _, err := h.storageHooks(sc, 1000); err == nil {
		t.Error("an empty project id range was accepted")
	}
	if !requireQuota(&config.StorageConfig{Profile: "regulated"}) || requireQuota(&config.StorageConfig{}) {
		t.Error("only the regulated profile requires quotas")
	}
}

// fakeOrder answers MountOrderCovers from a set of covered mount points.
type fakeOrder map[string]bool

func (f fakeOrder) MountOrderCovers(path string) error {
	if f[path] {
		return nil
	}
	return scopewatch.ErrMountOrder
}

// TestSpawnGate: a helper workload spawn is allowed only onto a configured
// pool whose mount the VM scope is ordered after.
func TestSpawnGate(t *testing.T) {
	g := spawnGate{w: fakeOrder{"/srv/a": true}, mounts: map[string]string{"pool-a": "/srv/a", "pool-b": "/srv/b"}}
	if err := g.SpawnAllowed("pool-a"); err != nil {
		t.Errorf("a covered pool: %v", err)
	}
	if err := g.SpawnAllowed("pool-b"); !errors.Is(err, scopewatch.ErrMountOrder) {
		t.Errorf("an uncovered pool: %v", err)
	}
	if err := g.SpawnAllowed("pool-x"); err == nil {
		t.Error("an unknown pool was allowed")
	}
	if err := (spawnGate{mounts: map[string]string{"pool-a": "/srv/a"}}).SpawnAllowed("pool-a"); err == nil {
		t.Error("a gate without a watcher allowed a spawn")
	}
	dir := t.TempDir()
	dg := spawnGate{mounts: map[string]string{"pool-a": dir}}
	if dev, err := dg.PoolDevice("pool-a"); err != nil || dev == 0 {
		t.Errorf("the pool's device: %d %v", dev, err)
	}
	if _, err := dg.PoolDevice("pool-x"); err == nil {
		t.Error("an unknown pool has a device")
	}
	var nilStorage *agentStorage
	if nilStorage.SpawnGate() != nil {
		t.Error("no storage, but a gate")
	}
}
