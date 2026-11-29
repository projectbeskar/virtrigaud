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
	"bufio"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
)

// CgroupScope is the VMMEvidence of a cgroup v2 VM scope: VM leaves are the
// directories <Path>/vms/<vm-uid>, and a leaf is quiet when its
// cgroup.events reports "populated 0".
//
// Wiring requirements: Path must be a cgroup dedicated to VMs, with no
// process of its own and none other than VMs below it (not the agent's own
// service cgroup, for one): the scope is quiet only when its own
// cgroup.events counts no process at all, so any other process in it makes
// adoption always report the scope busy. Ino must be the inode recorded when
// the scope was created.
type CgroupScope struct {
	// Path is the scope directory in the cgroup v2 hierarchy: a cgroup
	// dedicated to VMs, holding no other process.
	Path string
	// Ino is the scope directory's inode, recorded when the scope was
	// created; another inode is unverifiable. Zero skips the check, which
	// only tests do: the agent must set it from the inode it journalled
	// when it created the scope, so that a scope removed and created again
	// (or another directory at the path) is never taken for the recorded
	// one.
	Ino uint64
	// statfsType returns the filesystem magic of a path (tests replace it).
	statfsType func(path string) (int64, error)
}

func realStatfsType(path string) (int64, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return 0, err
	}
	return st.Type, nil
}

// errScope reports a scope that cannot be verified.
var errScope = errors.New("pool: VM scope cannot be verified")

func (c CgroupScope) verify() error {
	statfs := c.statfsType
	if statfs == nil {
		statfs = realStatfsType
	}
	t, err := statfs(c.Path)
	if err != nil {
		return fmt.Errorf("%w: %w", errScope, err)
	}
	if t != unix.CGROUP2_SUPER_MAGIC {
		return fmt.Errorf("%w: not on cgroup v2", errScope)
	}
	var st unix.Stat_t
	if err := unix.Stat(c.Path, &st); err != nil {
		return fmt.Errorf("%w: %w", errScope, err)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR || (c.Ino != 0 && st.Ino != c.Ino) {
		return fmt.Errorf("%w: not the recorded scope directory", errScope)
	}
	return nil
}

// populated reads a cgroup's cgroup.events.
func populated(dir string) (bool, error) {
	f, err := os.Open(filepath.Join(dir, "cgroup.events"))
	if err != nil {
		return false, err
	}
	defer func() { _ = f.Close() }()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if v, ok := strings.CutPrefix(sc.Text(), "populated "); ok {
			switch strings.TrimSpace(v) {
			case "0":
				return false, nil
			case "1":
				return true, nil
			}
		}
	}
	return false, fmt.Errorf("%w: %s/cgroup.events has no populated line", errScope, dir)
}

// ScopeQuiet implements VMMEvidence. The scope is quiet when its own
// cgroup.events reports "populated 0": that counts every process in every
// descendant cgroup, VM leaves and anything else under the scope alike.
func (c CgroupScope) ScopeQuiet(_ context.Context) (bool, error) {
	if err := c.verify(); err != nil {
		return false, err
	}
	if !guard.Off(guard.PoolScopeRootPopulated) {
		pop, err := populated(c.Path)
		if err != nil {
			return false, err
		}
		return !pop, nil
	}
	ents, err := os.ReadDir(filepath.Join(c.Path, "vms"))
	if errors.Is(err, fs.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("%w: %w", errScope, err)
	}
	for _, e := range ents {
		if pop, err := populated(filepath.Join(c.Path, "vms", e.Name())); err != nil || pop {
			return false, err
		}
	}
	return true, nil
}

// LeafEmpty implements VMMEvidence.
func (c CgroupScope) LeafEmpty(_ context.Context, vmUID string) (bool, error) {
	if !vmUIDRE.MatchString(vmUID) {
		return false, fmt.Errorf("%w: invalid VM uid", errScope)
	}
	if err := c.verify(); err != nil {
		return false, err
	}
	leaf := filepath.Join(c.Path, "vms", vmUID)
	if _, err := os.Lstat(leaf); errors.Is(err, fs.ErrNotExist) {
		return true, nil
	} else if err != nil {
		return false, fmt.Errorf("%w: %w", errScope, err)
	}
	pop, err := populated(leaf)
	if err != nil {
		return false, err
	}
	return !pop, nil
}
