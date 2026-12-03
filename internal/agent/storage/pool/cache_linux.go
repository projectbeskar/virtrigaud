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

package pool

import (
	"fmt"

	"github.com/projectbeskar/virtrigaud/internal/agent/storage/fsx"
)

// The seams the image cache uses. The cache publishes and evicts entries
// under cache/ of a pool through the pool's own root (so every path is
// resolved beneath it and shares its fsync-fault latch), commits its index
// changes under the pool mutex, records every fsync error with RecordFault,
// and never bumps the pool marker.

// Root returns the open root of the pool name when storage work may run on
// it: the pool is ready, or, when recovery is true, its start-up checks
// passed and storage recovery is running (ReasonRecovering). Otherwise it
// returns a *RefusedError with the pool's reason. The root stays owned by the
// manager: an operator command that re-checks the pool (ack-fault,
// reregister) closes it, after which every call on it fails with
// fsx.ErrClosed and the caller's operation stops at its last durable step.
func (m *Manager) Root(name string, recovery bool) (*fsx.Root, error) {
	p, err := m.pool(name)
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	m.mu.Lock()
	st := p.st
	m.mu.Unlock()
	usable := st.Ready || (recovery && recoveryReason(st.Reason))
	if !usable || p.root == nil {
		return nil, refused(name, st.Reason, st.Detail)
	}
	if err := p.root.Latch().Check(); err != nil {
		return nil, refused(name, ReasonFsyncFault, "")
	}
	return p.root, nil
}

// Locked runs fn under the pool mutex of the pool name: the cache's index
// changes (an entry published or evicted) are serialised with the marker
// bumps and the pool record changes. fn must not call back into the
// manager.
func (m *Manager) Locked(name string, fn func() error) error {
	p, err := m.pool(name)
	if err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return fn()
}

// Space reports the free space available to the agent and the total size of
// the filesystem of the pool name.
func (m *Manager) Space(name string) (free, total uint64, err error) {
	p, err := m.pool(name)
	if err != nil {
		return 0, 0, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.root == nil {
		m.mu.Lock()
		st := p.st
		m.mu.Unlock()
		return 0, 0, refused(name, st.Reason, st.Detail)
	}
	dir, err := p.root.Dir()
	if err != nil {
		return 0, 0, fmt.Errorf("open pool root: %w", err)
	}
	defer func() { _ = dir.Close() }()
	return dir.Space()
}

// SpaceNoWait is Space without waiting for the pool's mutex: ok is false,
// with nothing read, while another holder has it (a commit, a marker bump or
// an administration command in progress). The storage report uses it so that
// a busy or wedged pool never stalls the agent's answers.
func (m *Manager) SpaceNoWait(name string) (free, total uint64, ok bool, err error) {
	p, err := m.pool(name)
	if err != nil {
		return 0, 0, false, err
	}
	if !p.mu.TryLock() {
		return 0, 0, false, nil
	}
	defer p.mu.Unlock()
	if p.root == nil {
		m.mu.Lock()
		st := p.st
		m.mu.Unlock()
		return 0, 0, true, refused(name, st.Reason, st.Detail)
	}
	dir, err := p.root.Dir()
	if err != nil {
		return 0, 0, true, fmt.Errorf("open pool root: %w", err)
	}
	defer func() { _ = dir.Close() }()
	free, total, err = dir.Space()
	return free, total, true, err
}
