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

package vmmfence

import (
	"context"
	"errors"
	"fmt"
	"io/fs"

	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/cgroupfs"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/layout"
	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
)

// Scope is the real fence: the VM scope and its leaves, read by the agent
// itself (the cgroup tree is readable to it), with the kills done by the
// vmm helper.
//
//   - Absent(vm): the scope is verified (by the scope watcher, recently) and
//     its directory is that generation, and the VM's leaf is absent under a
//     readable vms/, or unpopulated.
//   - KillAndWait(vm): the helper kills the VM's leaf and waits until it is
//     empty; the agent then reads the leaf again itself.
//   - KillHelpers(op): the same for one operation's helper leaf, or for all
//     of helpers/.
//
// Any error, an unverified scope or another generation is unknown, never
// absent.
type Scope struct {
	o ScopeOptions
	// built is set by NewScope only: a zero Scope answers unknown and is
	// refused by the helper runner.
	built bool
}

// VMM is the vmm helper's kill verbs, as the fence uses them.
type VMM interface {
	// KillLeaf kills a leaf and waits until it is empty.
	KillLeaf(ctx context.Context, gen uint64, k layout.Kind, name string) error
	// KillHelpers kills one operation's helper leaf (nil: all) and waits.
	KillHelpers(ctx context.Context, gen uint64, op []byte) error
}

// ScopeSource reports the verified scope generation.
type ScopeSource interface {
	// VerifiedScope returns the scope's cgroup id while it is verified.
	VerifiedScope() (uint64, bool)
}

// ScopeOptions configures the real fence.
type ScopeOptions struct {
	// VMM is the vmm helper. Required.
	VMM VMM
	// Source is the scope watcher. Required.
	Source ScopeSource
	// OpenScope opens the scope directory read-only (default
	// layout.ScopeDir).
	OpenScope func() (cgroupfs.Dir, error)
}

// NewScope returns the real fence.
func NewScope(o ScopeOptions) (*Scope, error) {
	if o.VMM == nil || o.Source == nil {
		return nil, errors.New("vmmfence: the real fence needs the vmm helper and the scope watcher")
	}
	if o.OpenScope == nil {
		o.OpenScope = func() (cgroupfs.Dir, error) { return cgroupfs.Open(layout.ScopeDir, cgroupfs.Options{}) }
	}
	return &Scope{o: o, built: true}, nil
}

// Valid reports whether s was built by NewScope.
func (s *Scope) Valid() bool { return s != nil && s.built }

// Generation returns the verified scope's generation, which the vmm
// helper's leaf and spawn verbs take; an unverified scope is unknown.
func (s *Scope) Generation() (uint64, error) {
	if !s.Valid() {
		return 0, unknown("the fence was not built by NewScope")
	}
	gen, ok := s.o.Source.VerifiedScope()
	if !ok {
		return 0, unknown("the VM scope is not verified")
	}
	return gen, nil
}

var _ Fence = (*Scope)(nil)

// unknown wraps ErrUnknown.
func unknown(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrUnknown, fmt.Sprintf(format, args...))
}

// scope opens the verified scope's directory: the watcher's generation,
// and the directory's inode the same.
func (s *Scope) scope() (cgroupfs.Dir, uint64, error) {
	if !s.Valid() {
		return nil, 0, unknown("the fence was not built by NewScope")
	}
	gen, ok := s.o.Source.VerifiedScope()
	if !ok && !guard.Off(guard.FenceScopeVerified) {
		return nil, 0, unknown("the VM scope is not verified")
	}
	sd, err := s.o.OpenScope()
	if err != nil {
		return nil, 0, unknown("open the VM scope: %v", err)
	}
	ino, err := sd.Ino()
	if err != nil || (ino != gen && !guard.Off(guard.FenceScopeVerified)) {
		_ = sd.Close()
		return nil, 0, unknown("the VM scope is not the verified generation (%d, %d, %v)", ino, gen, err)
	}
	return sd, gen, nil
}

// leafEmpty reads a leaf under parent of the verified scope: true when it
// is absent (under a readable parent) or unpopulated.
func (s *Scope) leafEmpty(parent, name string) (bool, error) {
	sd, _, err := s.scope()
	if err != nil {
		return false, err
	}
	defer func() { _ = sd.Close() }()
	p, err := sd.Open(parent)
	if err != nil {
		return false, unknown("open %s: %v", parent, err)
	}
	defer func() { _ = p.Close() }()
	d := p
	if name != "" {
		leaf, err := p.Open(name)
		if errors.Is(err, fs.ErrNotExist) {
			return true, nil
		}
		if err != nil {
			return false, unknown("open %s/%s: %v", parent, name, err)
		}
		defer func() { _ = leaf.Close() }()
		d = leaf
	}
	ev, err := cgroupfs.ReadEvents(d)
	if errors.Is(err, fs.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, unknown("read %s/%s: %v", parent, name, err)
	}
	return !ev.Populated, nil
}

// Absent implements Fence.
func (s *Scope) Absent(ctx context.Context, vmUID string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, fmt.Errorf("%w: %w", ErrUnknown, err)
	}
	if _, _, err := layout.LeafPath(layout.KindVM, vmUID); err != nil {
		return false, unknown("%v", err)
	}
	return s.leafEmpty(layout.VMsDir, vmUID)
}

// KillAndWait implements Fence.
func (s *Scope) KillAndWait(ctx context.Context, vmUID string) error {
	if _, _, err := layout.LeafPath(layout.KindVM, vmUID); err != nil {
		return unknown("%v", err)
	}
	if !s.Valid() {
		return unknown("the fence was not built by NewScope")
	}
	gen, ok := s.o.Source.VerifiedScope()
	if !ok && !guard.Off(guard.FenceScopeVerified) {
		return unknown("the VM scope is not verified")
	}
	if err := s.o.VMM.KillLeaf(ctx, gen, layout.KindVM, vmUID); err != nil {
		return unknown("kill the VM leaf: %v", err)
	}
	return s.reread(layout.VMsDir, vmUID)
}

// KillHelpers implements Fence.
func (s *Scope) KillHelpers(ctx context.Context, opID []byte) error {
	name := ""
	if opID != nil {
		n, err := layout.HelperLeafName(opID)
		if err != nil {
			return unknown("%v", err)
		}
		name = n
	}
	if !s.Valid() {
		return unknown("the fence was not built by NewScope")
	}
	gen, ok := s.o.Source.VerifiedScope()
	if !ok && !guard.Off(guard.FenceScopeVerified) {
		return unknown("the VM scope is not verified")
	}
	if err := s.o.VMM.KillHelpers(ctx, gen, opID); err != nil {
		return unknown("kill the helper leaves: %v", err)
	}
	return s.reread(layout.HelpersDir, name)
}

// reread is the agent's own read after a helper's kill.
func (s *Scope) reread(parent, name string) error {
	if guard.Off(guard.FenceAgentReread) {
		return nil
	}
	empty, err := s.leafEmpty(parent, name)
	if err != nil {
		return err
	}
	if !empty {
		return unknown("%s/%s is still populated after the kill", parent, name)
	}
	return nil
}

// ScopeQuiet reports positive evidence that nothing runs in any leaf of the
// verified scope: vms/ and helpers/ are both unpopulated (pool adoption
// refuses while any leaf under the scope is populated, a helper writing
// pool files included).
func (s *Scope) ScopeQuiet(ctx context.Context) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, fmt.Errorf("%w: %w", ErrUnknown, err)
	}
	for _, parent := range []string{layout.VMsDir, layout.HelpersDir} {
		empty, err := s.leafEmpty(parent, "")
		if err != nil || !empty {
			return false, err
		}
	}
	return true, nil
}
