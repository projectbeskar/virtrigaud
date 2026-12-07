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

package server

import (
	"errors"
	"fmt"
	"io"
	"os"

	"golang.org/x/sys/unix"
)

// The slot sweep removes every file a released slot uid owns from the
// directories a workload could write to: the vmm unit's private /tmp and
// /dev/shm. A workload's filter and Landlock rules deny file creation, so
// the sweep is the backstop for a host without Landlock. It walks from
// directory descriptors (openat, never a path) without following a symbolic
// link or crossing into another file system, so a tree another workload
// changes during the walk cannot turn a removal elsewhere. It is bounded in
// depth and entries; a sweep past a bound fails, and the slot stays out of
// use.

// The directories swept by default.
const (
	sweepTmp = "/tmp"
	sweepShm = "/dev/shm"
)

// DefaultSweepDirs are the directories a released slot is swept from.
var DefaultSweepDirs = []string{sweepTmp, sweepShm}

// Sweep bounds.
const (
	maxSweepDepth   = 16
	maxSweepEntries = 1 << 16
)

// errSweepBound: the tree is deeper or larger than the sweep's bounds.
var errSweepBound = errors.New("slot sweep: past its bounds")

// sweepOwned removes every entry owned by uid below each of dirs (a missing
// directory has nothing to sweep). A directory owned by uid is emptied of
// what uid owns and then removed; one that still holds another uid's entry
// makes the sweep fail.
func sweepOwned(dirs []string, uid uint32) error {
	budget := maxSweepEntries
	for _, d := range dirs {
		fd, err := unix.Open(d, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if errors.Is(err, unix.ENOENT) {
			continue
		}
		if err != nil {
			return fmt.Errorf("slot sweep: open %s: %w", d, err)
		}
		var st unix.Stat_t
		err = unix.Fstat(fd, &st)
		if err == nil {
			err = sweepDir(fd, d, st.Dev, uid, 0, &budget)
		}
		_ = unix.Close(fd)
		if err != nil {
			return err
		}
	}
	return nil
}

// sweepDir sweeps the directory open at dfd (named path, for errors).
func sweepDir(dfd int, path string, dev uint64, uid uint32, depth int, budget *int) error {
	if depth > maxSweepDepth {
		return fmt.Errorf("%w: %s", errSweepBound, path)
	}
	names, err := dirNames(dfd)
	if err != nil {
		return fmt.Errorf("slot sweep: list %s: %w", path, err)
	}
	for _, name := range names {
		*budget--
		if *budget < 0 {
			return fmt.Errorf("%w: %s", errSweepBound, path)
		}
		var st unix.Stat_t
		if err := unix.Fstatat(dfd, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			if errors.Is(err, unix.ENOENT) {
				continue
			}
			return fmt.Errorf("slot sweep: stat %s/%s: %w", path, name, err)
		}
		if st.Mode&unix.S_IFMT != unix.S_IFDIR {
			if st.Uid == uid {
				if err := unix.Unlinkat(dfd, name, 0); err != nil && !errors.Is(err, unix.ENOENT) {
					return fmt.Errorf("slot sweep: remove %s/%s: %w", path, name, err)
				}
			}
			continue
		}
		if st.Dev != dev {
			// Another file system mounted here: not this sweep's. A
			// directory of the slot's that is a mount point is not
			// expected; refuse rather than leave it.
			if st.Uid == uid {
				return fmt.Errorf("slot sweep: %s/%s is a mount point owned by slot uid %d", path, name, uid)
			}
			continue
		}
		cfd, err := unix.Openat(dfd, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if errors.Is(err, unix.ENOENT) {
			continue
		}
		if err != nil {
			return fmt.Errorf("slot sweep: open %s/%s: %w", path, name, err)
		}
		err = sweepDir(cfd, path+"/"+name, dev, uid, depth+1, budget)
		_ = unix.Close(cfd)
		if err != nil {
			return err
		}
		if st.Uid == uid {
			if err := unix.Unlinkat(dfd, name, unix.AT_REMOVEDIR); err != nil && !errors.Is(err, unix.ENOENT) {
				return fmt.Errorf("slot sweep: remove %s/%s: %w", path, name, err)
			}
		}
	}
	return nil
}

// dirNames lists the directory open at dfd (through a duplicate, so dfd
// stays open and positioned).
func dirNames(dfd int) ([]string, error) {
	fd, err := unix.Openat(dfd, ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), "sweep")
	defer func() { _ = f.Close() }()
	names, err := f.Readdirnames(maxSweepEntries + 1)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	if len(names) > maxSweepEntries {
		return nil, errSweepBound
	}
	return names, nil
}
