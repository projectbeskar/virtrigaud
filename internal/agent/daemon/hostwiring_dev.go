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

	"github.com/go-logr/logr"
	"golang.org/x/sys/unix"

	"github.com/projectbeskar/virtrigaud/internal/agent/config"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/client"
	hsconfig "github.com/projectbeskar/virtrigaud/internal/agent/hostsup/config"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/fsverb"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/role"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/scopewatch"
	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/binding"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/cache"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/fshelper"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/helper"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/label"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/pool"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/vmmfence"
)

// scopeHelper is the scope role the watcher asks.
type scopeHelper = scopewatch.Helper

// fsHelper is the filesystem role the storage asks.
type fsHelper = fshelper.FS

// vmmHelper is the vmm role the image converter's runner (slots, spawn,
// wait, leaf removal) and the real fence (leaf kills) ask.
type vmmHelper interface {
	helper.Helper
	vmmfence.VMM
}

var _ vmmHelper = (*client.Client)(nil)

// hostHelpers is the agent's wiring of the privileged host helpers with
// --dev-host-helper=storage: the helper configuration, the clients of the
// scope and filesystem roles, the VM scope watcher and the gate every helper
// workload spawn goes through. Every helper is identified before anything
// else asks it.
type hostHelpers struct {
	cfg   *hsconfig.Config
	scope scopeHelper
	fs    fsHelper
	vmm   vmmHelper
	log   logr.Logger
	// identified is set once every role answered IDENTIFY; the watcher's
	// first pass, and every storage request, come after it.
	identified bool
	// scopeVersion is the scope role's helper version, recorded with a new
	// scope generation.
	scopeVersion string

	watcher   *scopewatch.Watcher
	stopWatch context.CancelFunc
	watchDone chan struct{}
	// tune, in tests, adjusts the watcher's options.
	tune func(o *scopewatch.Options)
}

// errNotIdentified refuses to use a helper before every role identified.
var errNotIdentified = errors.New("the host helpers are not identified yet")

// identify identifies every role (identifyHelpers) and only then marks the
// helpers usable.
func (h *hostHelpers) identify(ctx context.Context, id helperIdentifier) error {
	ids, err := identifyAll(ctx, id, h.log)
	if err != nil {
		return err
	}
	h.scopeVersion = ids[role.Scope].HelperVersion
	h.identified = true
	return nil
}

// startWatcher runs the scope watcher's first pass, then its periodic
// passes until stop. The first pass runs only after every helper was
// identified: a helper that would fail IDENTIFY is never asked for the scope.
func (h *hostHelpers) startWatcher(ctx context.Context, j *journal.Store) error {
	if h == nil {
		return nil
	}
	if !h.identified && !guard.Off(guard.HelperIdentifyBeforeWatcher) {
		return errNotIdentified
	}
	o := scopewatch.Options{Helper: h.scope, Store: scopewatch.JournalStore{J: j}, HelperVersion: h.scopeVersion,
		Log: h.log.WithName("scope")}
	if h.tune != nil {
		h.tune(&o)
	}
	w, err := scopewatch.New(o)
	if err != nil {
		return err
	}
	h.watcher = w
	w.Check(ctx)
	wctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	h.stopWatch, h.watchDone = cancel, make(chan struct{})
	go func() {
		defer close(h.watchDone)
		w.Run(wctx)
	}()
	return nil
}

// stop ends the watcher, bounded by ctx.
func (h *hostHelpers) stop(ctx context.Context) {
	if h == nil || h.stopWatch == nil {
		return
	}
	h.stopWatch()
	select {
	case <-h.watchDone:
	case <-ctx.Done():
	}
}

// storageHooks are what the local storage gets from the host helpers.
type storageHooks struct {
	// quota is the per-binding project quota hook (nil: none).
	quota binding.QuotaHook
	// projects is the project id range of the helper configuration.
	projects storage.ProjectRange
	// maxBytes is the helper configuration's per-binding maximum limit.
	maxBytes uint64
	// labeler and labelFor label VM files (nil: no label).
	labeler  *fshelper.Labeler
	labelFor func(vmUID string, vmUnixUID uint32) (label.Key, bool)
}

// storageHooks returns the hooks of the local storage. It refuses an agent
// uid inside a VM uid range (a VM uid must never own a binding file) and a
// VM uid range larger than the label categories can tell apart.
func (h *hostHelpers) storageHooks(sc *config.StorageConfig, agentUID int) (storageHooks, error) {
	if h == nil {
		return storageHooks{}, nil
	}
	if !h.identified {
		return storageHooks{}, errNotIdentified
	}
	in := func(base, count uint32) bool {
		return agentUID >= 0 && uint64(agentUID) >= uint64(base) && uint64(agentUID) < uint64(base)+uint64(count)
	}
	if in(h.cfg.VMUIDs.Base, h.cfg.VMUIDs.Count) || in(sc.VMUIDBase, sc.VMUIDCount) {
		return storageHooks{}, fmt.Errorf("the agent's uid %d is inside a VM uid range: a VM uid must never own a binding file", agentUID)
	}
	// The binding layer checks the VM uid range of the storage
	// configuration; the helper refuses VM uids outside its own.
	backoff := &fshelper.Backoff{Helper: h.fs}
	out := storageHooks{
		quota:    fshelper.Quota{Helper: backoff},
		projects: storage.ProjectRange{Base: h.cfg.ProjectIDs.Base, Count: h.cfg.ProjectIDs.Count},
		maxBytes: h.cfg.ProjectIDs.MaxBytesPerBinding,
	}
	if !out.projects.Valid() {
		return storageHooks{}, fmt.Errorf("the helper configuration's project id range [%d, +%d) is not usable", out.projects.Base, out.projects.Count)
	}
	m := fsverb.LabelMap(h.cfg.SELinux)
	if m.Configured() {
		if uint64(sc.VMUIDCount) > m.Pairs() {
			return storageHooks{}, fmt.Errorf("%d VM uids but only %d label category pairs", sc.VMUIDCount, m.Pairs())
		}
		out.labeler = &fshelper.Labeler{Helper: backoff, Map: m}
		base := sc.VMUIDBase
		out.labelFor = func(_ string, uid uint32) (label.Key, bool) {
			// Outside the range, or past the last pair: a key that fails
			// its check, so the label (and the create) is refused, never
			// left off.
			if uid < base || uid-base >= sc.VMUIDCount {
				return label.Key{}, true
			}
			k, ok := m.PairFor(uint64(uid - base))
			if !ok {
				return label.Key{}, true
			}
			return k, true
		}
	}
	return out, nil
}

// spawnGate is the gate of every helper workload spawn: a pool is allowed
// only while the verified VM scope is ordered after its mount.
type spawnGate struct {
	w      interface{ MountOrderCovers(path string) error }
	mounts map[string]string
}

var _ helper.PoolGate = spawnGate{}

// PoolDevice implements helper.PoolGate: the device of the pool's mount
// point.
func (g spawnGate) PoolDevice(name string) (uint64, error) {
	path, ok := g.mounts[name]
	if !ok {
		return 0, fmt.Errorf("pool %q is not a configured pool", name)
	}
	var st unix.Stat_t
	if err := unix.Stat(path, &st); err != nil {
		return 0, fmt.Errorf("stat pool %q: %w", name, err)
	}
	return st.Dev, nil
}

// SpawnAllowed implements helper.PoolGate.
func (g spawnGate) SpawnAllowed(name string) error {
	path, ok := g.mounts[name]
	if !ok || g.w == nil {
		return fmt.Errorf("pool %q is not a configured pool of the VM scope", name)
	}
	return g.w.MountOrderCovers(path)
}

// SpawnGate returns the gate every helper workload spawn of the local
// storage goes through (the image converter's runner takes it); nil without
// the host helpers.
func (s *agentStorage) SpawnGate() helper.PoolGate {
	if s == nil || s.helpers == nil || s.helpers.watcher == nil {
		return nil
	}
	mounts := map[string]string{}
	for _, p := range s.sc.Pools {
		mounts[p.Name] = p.Path
	}
	return spawnGate{w: s.helpers.watcher, mounts: mounts}
}

// converter returns the image cache's qcow2 converter with the host
// helpers (--dev-host-helper=storage): qemu-img run through the vmm helper,
// next to the real fence (the scope watcher's verified scope), spawning only
// through SpawnGate, so a workload can never be spawned onto a pool the VM
// scope is not ordered after. Without the host helpers it returns nil and
// the cache keeps refusing qcow2 images. With them, a missing gate or vmm
// helper is an error: the converter is never built without its gate.
func (s *agentStorage) converter() (cache.Converter, error) {
	if s == nil || s.helpers == nil {
		return nil, nil
	}
	gate := s.SpawnGate()
	if gate == nil {
		return nil, errors.New("the image converter needs the VM scope watcher's spawn gate")
	}
	if s.helpers.vmm == nil {
		return nil, helper.ErrNoHelper
	}
	fence, err := vmmfence.NewScope(vmmfence.ScopeOptions{VMM: s.helpers.vmm, Source: s.helpers.watcher})
	if err != nil {
		return nil, err
	}
	c, err := helper.NewConverter(s.helpers.vmm, gate, fence)
	if err != nil {
		return nil, err
	}
	return c, nil
}

// requireQuota is the regulated profile's rule for the bindings.
func requireQuota(sc *config.StorageConfig) bool {
	return pool.Profile(sc.Profile) == pool.ProfileRegulated
}

// scopeJournalOptions adds the VM scope records' bucket and schema to the
// store's options. A development agent always opens its store with them,
// whatever its host helper mode: once a scope record is written the store's
// minimum reader version needs them, and an agent restarted without
// --dev-host-helper=storage must still open it.
func scopeJournalOptions(mode string, o journal.Options) journal.Options {
	if mode != config.HostHelperStorage && guard.Off(guard.ScopeJournalOptionsKept) {
		return o
	}
	return scopewatch.JournalOptions(o)
}

// newHostHelpers builds the wiring of --dev-host-helper=storage from the
// helper configuration and its client.
func newHostHelpers(hc *hsconfig.Config, c *client.Client, log logr.Logger) *hostHelpers {
	return &hostHelpers{cfg: hc, scope: c, fs: c, vmm: c, log: log.WithName("host-helpers")}
}
