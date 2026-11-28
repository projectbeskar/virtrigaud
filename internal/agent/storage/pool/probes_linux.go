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
	"errors"
	"fmt"

	"golang.org/x/sys/unix"

	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/fsx"
)

// Probe names, the keys of the pool record's probes map.
const (
	probeBtime        = "btime"
	probeXattr        = "xattr"
	probeACL          = "acl"
	probeNoDefaultACL = "no_default_acl"
	probeReflink      = "reflink"
	probeOpenat2      = "openat2"
	probeODirect      = "o_direct"
	probeNoReplace    = "rename_noreplace"
	probeSameMount    = "same_mount"
	probePrjquota     = "prjquota"
	probeSELinux      = "selinux"
	probeOFD          = "ofd_lock"
)

// probeUID is the uid named in the probe's ACL entry; the ACL is removed
// with the probe file.
const probeUID = 65534

// sameMountDirs are the pool subdirectories between which renames must work.
var sameMountDirs = []string{"cache", "staging", "vms", "trash", "snaps"}

// probeFailure is a probe that refuses the pool.
type probeFailure struct{ probe string }

func (e *probeFailure) Error() string { return "probe " + e.probe + " failed" }

// runProbes runs the capability probes in the pool's probe directory and
// returns their results. A failed mandatory probe is a *probeFailure. The
// probe directory is emptied before and after.
func runProbes(root *fsx.Root, fstype string, mt Mount) (map[string]bool, error) {
	res := map[string]bool{probeOpenat2: true}
	fail := func(name string, err error) (map[string]bool, error) {
		return nil, fmt.Errorf("%w: %w", &probeFailure{probe: name}, err)
	}
	dir, err := root.OpenDir(probeDir)
	if err != nil {
		return nil, fmt.Errorf("open the probe directory: %w", err)
	}
	defer func() { _ = dir.Close() }()
	if err := emptyDir(dir); err != nil {
		return nil, err
	}
	defer func() { _ = emptyDir(dir) }()

	// Default ACLs are forbidden on every pool directory.
	rootDir, err := root.Dir()
	if err != nil {
		return nil, fmt.Errorf("open the pool root: %w", err)
	}
	defer func() { _ = rootDir.Close() }()
	if !guard.Off(guard.PoolProbeNoDefaultACL) {
		if err := rootDir.RefuseDefaultACL(); err != nil {
			return fail(probeNoDefaultACL, err)
		}
		for _, l := range layout {
			d, err := root.OpenDir(l.name)
			if err != nil {
				return nil, fmt.Errorf("open %s: %w", l.name, err)
			}
			err = d.RefuseDefaultACL()
			_ = d.Close()
			if err != nil {
				return fail(probeNoDefaultACL, fmt.Errorf("%s: %w", l.name, err))
			}
		}
	}
	res[probeNoDefaultACL] = true

	f, err := dir.CreateFile("a", 0o600)
	if err != nil {
		return nil, fmt.Errorf("create the probe file: %w", err)
	}
	defer func() { _ = f.Close() }()
	if _, err := f.WriteAt([]byte("vrtg-probe"), 0); err != nil {
		return nil, fmt.Errorf("write the probe file: %w", err)
	}
	if _, err := f.Statx(); err != nil {
		return fail(probeBtime, err)
	}
	res[probeBtime] = true
	if err := f.SetXattr("user.vrtg.probe", []byte("1")); err != nil {
		return fail(probeXattr, err)
	}
	if v, err := f.GetXattr("user.vrtg.probe"); err != nil || string(v) != "1" {
		return fail(probeXattr, fmt.Errorf("read back: %w", err))
	}
	res[probeXattr] = true
	acl := fsx.ModelAFileACL(probeUID, fsx.PermR|fsx.PermW)
	if err := f.ApplyACL(acl); err != nil {
		return fail(probeACL, err)
	}
	if err := f.VerifyACL(acl); err != nil {
		return fail(probeACL, err)
	}
	res[probeACL] = true

	c, err := dir.CreateFile("b", 0o600)
	if err != nil {
		return nil, fmt.Errorf("create the clone probe file: %w", err)
	}
	cerr := fsx.Clone(c, f)
	_ = c.Close()
	switch {
	case cerr == nil:
		res[probeReflink] = true
	case errors.Is(cerr, fsx.ErrCloneUnsupported) && fstype == fsExt4:
		res[probeReflink] = false // ext4: the degraded, copying mode
	default:
		return fail(probeReflink, cerr)
	}

	od, err := dir.OpenFile("a", unix.O_RDONLY|unix.O_DIRECT)
	if err != nil {
		return fail(probeODirect, err)
	}
	_ = od.Close()
	res[probeODirect] = true

	if err := fsx.Rename(dir, "b", dir, "c", fsx.RenameNoReplace); err != nil {
		return fail(probeNoReplace, err)
	}
	if err := fsx.Rename(dir, "c", dir, "a", fsx.RenameNoReplace); !errors.Is(err, unix.EEXIST) {
		return fail(probeNoReplace, fmt.Errorf("an existing target was not refused: %v", err))
	}
	res[probeNoReplace] = true

	if err := probeSameMountRenames(root, f); err != nil {
		return fail(probeSameMount, err)
	}
	res[probeSameMount] = true

	if err := f.Pin(); err != nil {
		return fail(probeOFD, err)
	}
	other, err := dir.OpenFile("a", unix.O_RDONLY)
	if err != nil {
		return fail(probeOFD, err)
	}
	held, perr := other.Probe()
	_ = other.Close()
	_ = f.Unpin()
	if perr != nil || !held {
		return fail(probeOFD, fmt.Errorf("a write pin is not visible to another open file description: %v", perr))
	}
	res[probeOFD] = true

	_, qerr := rootDir.ProjectID()
	res[probePrjquota] = qerr == nil && mt.HasSuperOption("prjquota", "pquota", "pqnoenforce", "prjjquota")

	_, lerr := rootDir.GetXattr(fsx.XattrSELinux)
	res[probeSELinux] = lerr == nil
	return res, nil
}

// probeSameMountRenames moves a scratch file through every ordered pair of
// pool subdirectories and back (no EXDEV) and checks that all of them are on
// the pool root's device.
func probeSameMountRenames(root *fsx.Root, probe *fsx.File) error {
	ps, err := probe.Stat()
	if err != nil {
		return err
	}
	dirs := make([]*fsx.File, len(sameMountDirs))
	defer func() {
		for _, d := range dirs {
			if d != nil {
				_ = d.Close()
			}
		}
	}()
	for i, n := range sameMountDirs {
		if dirs[i], err = root.OpenDir(n); err != nil {
			return err
		}
		st, err := dirs[i].Stat()
		if err != nil {
			return err
		}
		if st.DevMajor != ps.DevMajor || st.DevMinor != ps.DevMinor {
			return fmt.Errorf("%s is on another device", n)
		}
	}
	const scratch = ".vrtg-probe-move"
	f, err := dirs[0].CreateFile(scratch, 0o600)
	if err != nil {
		return err
	}
	_ = f.Close()
	cur := 0
	defer func() { _ = dirs[cur].Unlink(scratch, false) }()
	move := func(to int) error {
		if cur == to {
			return nil
		}
		if err := fsx.Rename(dirs[cur], scratch, dirs[to], scratch, fsx.RenameNoReplace); err != nil {
			return fmt.Errorf("%s to %s: %w", sameMountDirs[cur], sameMountDirs[to], err)
		}
		cur = to
		return nil
	}
	for i := range dirs {
		for j := range dirs {
			if i == j {
				continue
			}
			if err := move(i); err != nil {
				return err
			}
			if err := move(j); err != nil {
				return err
			}
		}
	}
	return move(0)
}

// emptyDir removes the regular files of a scratch directory.
func emptyDir(dir *fsx.File) error {
	names, err := dir.ReadDirNames()
	if err != nil {
		return err
	}
	for _, n := range names {
		if err := dir.Unlink(n, false); err != nil && !errors.Is(err, unix.ENOENT) {
			return fmt.Errorf("empty the probe directory: %w", err)
		}
	}
	return nil
}
