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
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/fsident"
	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
)

// The scope waits for its mounts by ordering (After=), which does nothing
// for a scope created at runtime, and never by RequiresMountsFor=, whose
// Requires= would carry an explicit stop or restart of a pool's mount unit
// to the scope and stop every VM of the host. What After= alone would lose
// (a scope created while a pool is not mounted) the scope role restores as a
// precondition: it creates the scope only while the state mount and every
// configured pool are mounted, each with its configured filesystem UUID,
// read from the mounted file system itself (package fsident), never from a
// userspace cache.

// MountSpec is one mount the scope needs.
type MountSpec struct {
	// Path is the mount point.
	Path string
	// FSUUID is the filesystem UUID it must carry ("" for none).
	FSUUID string
}

// MountChecker checks the scope's mount precondition.
type MountChecker interface {
	// Check returns an error unless every spec is mounted, at its mount
	// point, with its filesystem UUID.
	Check(specs []MountSpec) error
}

// errNotMounted is wrapped by every failed precondition.
var errNotMounted = errors.New("not mounted with the configured identity")

// Default host paths of the mount check.
const (
	defaultMountInfo = "/proc/self/mountinfo"
	// maxMountInfo bounds the mount table read.
	maxMountInfo = 4 << 20
	// fsTypeAutofs is an automount point: nothing is mounted yet.
	fsTypeAutofs = "autofs"
)

// MountInfoChecker checks mounts against the mount table.
//
// The scope role holds no effective capability, and a registered pool's
// mount root is the agent's, mode 0711: the role may search it but not read
// it. So the mount point is opened as a path descriptor (O_PATH, which needs
// search permission only), and pinned through that descriptor: its device
// is the mount's, and statx reports it as the root of a mount whose id is
// the mount table's. The UUID is then proved through a readable descriptor
// of the same inode when the role may open one (package fsident's whole
// chain); when it may not (EACCES), through the path descriptor alone,
// whose only route is fstatfs (ext4's UUID-derived f_fsid). A file system
// whose UUID no such route can read is refused, never assumed.
type MountInfoChecker struct {
	// MountInfo is the mount table (default /proc/self/mountinfo).
	MountInfo string
	// Open opens a mount point as a path descriptor of a directory,
	// following no symbolic link (default unix.Open with
	// O_PATH|O_DIRECTORY|O_NOFOLLOW).
	Open func(path string) (int, error)
	// Fstat stats an open descriptor (default unix.Fstat).
	Fstat func(fd int, st *unix.Stat_t) error
	// Statx reports whether the descriptor fd is the root of a mount, and
	// that mount's id (default unix.Statx with AT_EMPTY_PATH and
	// STATX_MNT_ID).
	Statx func(fd int) (mountRoot bool, mountID uint64, err error)
	// Reopen opens the directory of the path descriptor fd for reading
	// (default openat(fd, ".", O_RDONLY|O_DIRECTORY)); EACCES means the
	// role may not read it.
	Reopen func(fd int) (int, error)
	// Identity proves that the file system of the readable descriptor fd,
	// of the mount table type fsType, carries the UUID want (default:
	// package fsident's chain on that descriptor).
	Identity func(fd int, fsType, want string) error
	// PathIdentity proves the same through the path descriptor fd alone
	// (default: package fsident's fstatfs route).
	PathIdentity func(fd int, fsType, want string) error
	// Close closes a descriptor Open or Reopen returned (default
	// unix.Close).
	Close func(fd int) error
}

// mountEntry is one line of the mount table.
type mountEntry struct {
	// id is the mount id (the table's first field).
	id           uint64
	major, minor uint32
	// root is the directory of the file system mounted here ("/" for a
	// mount of the whole file system; a bind mount of a subdirectory names
	// it).
	root   string
	point  string
	fsType string
	// superOpts are the filesystem's super options (the last field).
	superOpts string
}

// Check implements MountChecker.
func (c MountInfoChecker) Check(specs []MountSpec) error {
	if len(specs) == 0 {
		return nil
	}
	if c.MountInfo == "" {
		c.MountInfo = defaultMountInfo
	}
	if c.Open == nil {
		c.Open = func(path string) (int, error) {
			return unix.Open(path, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
		}
	}
	if c.Fstat == nil {
		c.Fstat = unix.Fstat
	}
	if c.Statx == nil {
		c.Statx = statxMount
	}
	if c.Reopen == nil {
		c.Reopen = func(fd int) (int, error) {
			return unix.Openat(fd, ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
		}
	}
	if c.Identity == nil {
		c.Identity = hostIdentity
	}
	if c.PathIdentity == nil {
		c.PathIdentity = hostPathIdentity
	}
	if c.Close == nil {
		c.Close = unix.Close
	}
	entries, err := readMountInfo(c.MountInfo)
	if err != nil {
		return fmt.Errorf("%w: %w", errNotMounted, err)
	}
	for _, s := range specs {
		if err := c.check(entries, s); err != nil {
			return fmt.Errorf("%s: %w: %w", s.Path, errNotMounted, err)
		}
	}
	return nil
}

// check checks one spec: the topmost mount at the path is a mount of a whole
// file system (its root "/"), not an automount point; the path is opened
// once, as a path descriptor, which is on the mount's device and is the root
// of the mount the table names (statx), and the UUID is proved on that same
// inode, so a remount in between cannot answer for the checked mount.
func (c MountInfoChecker) check(entries []mountEntry, s MountSpec) error {
	var top *mountEntry
	for i := range entries {
		if entries[i].point == s.Path {
			top = &entries[i]
		}
	}
	if top == nil {
		return errors.New("no mount at this path")
	}
	if top.fsType == fsTypeAutofs {
		return errors.New("an automount point with nothing mounted")
	}
	if top.root != "/" && !guard.Off(guard.MountIdentityPinned) {
		return fmt.Errorf("a bind mount of %s, not the root of a file system", top.root)
	}
	fd, err := c.Open(s.Path)
	if err != nil {
		return fmt.Errorf("open: %w", err)
	}
	defer func() { _ = c.Close(fd) }()
	var st unix.Stat_t
	if err := c.Fstat(fd, &st); err != nil {
		return fmt.Errorf("stat: %w", err)
	}
	if unix.Major(st.Dev) != top.major || unix.Minor(st.Dev) != top.minor {
		return fmt.Errorf("the path is on device %d:%d, not the mount's %d:%d", unix.Major(st.Dev), unix.Minor(st.Dev), top.major, top.minor)
	}
	root, id, err := c.Statx(fd)
	if err != nil {
		return fmt.Errorf("statx: %w", err)
	}
	if (!root || id != top.id) && !guard.Off(guard.ScopeMountRootPinned) {
		return fmt.Errorf("the path is not the root of mount %d (mount root %v, mount %d)", top.id, root, id)
	}
	if s.FSUUID == "" {
		return nil
	}
	rfd, err := c.Reopen(fd)
	if errors.Is(err, unix.EACCES) {
		// The role may search the mount root but not read it (a
		// registered pool's root is the agent's, mode 0711).
		return c.PathIdentity(fd, top.fsType, s.FSUUID)
	}
	if err != nil {
		return fmt.Errorf("open for reading: %w", err)
	}
	defer func() { _ = c.Close(rfd) }()
	var rst unix.Stat_t
	if err := c.Fstat(rfd, &rst); err != nil {
		return fmt.Errorf("stat: %w", err)
	}
	if (rst.Dev != st.Dev || rst.Ino != st.Ino) && !guard.Off(guard.ScopeMountRootPinned) {
		return errors.New("the readable descriptor is not the checked mount root")
	}
	return c.Identity(rfd, top.fsType, s.FSUUID)
}

// statxMount reports whether the path descriptor fd is the root of a mount,
// and the id of its mount.
func statxMount(fd int) (bool, uint64, error) {
	var stx unix.Statx_t
	if err := unix.Statx(fd, "", unix.AT_EMPTY_PATH|unix.AT_SYMLINK_NOFOLLOW, unix.STATX_MNT_ID, &stx); err != nil {
		return false, 0, err
	}
	if stx.Mask&unix.STATX_MNT_ID == 0 || stx.Attributes_mask&unix.STATX_ATTR_MOUNT_ROOT == 0 {
		return false, 0, errors.New("the kernel reports no mount id or mount root attribute")
	}
	return stx.Attributes&unix.STATX_ATTR_MOUNT_ROOT != 0, stx.Mnt_id, nil
}

// hostIdentity proves a mount's UUID on the open descriptor's file system.
func hostIdentity(fd int, fsType, want string) error {
	if _, err := fsident.Verify(fd, fsType, want, fsident.HostOps()); err != nil {
		return err
	}
	return nil
}

// hostPathIdentity proves a mount's UUID through a path descriptor: an
// ioctl needs a readable descriptor, so fstatfs is the only route (ext4's
// UUID-derived f_fsid); any other file system is unsupported.
func hostPathIdentity(fd int, fsType, want string) error {
	if _, err := fsident.Verify(fd, fsType, want, fsident.PathOps()); err != nil {
		return err
	}
	return nil
}

// readMountInfo parses a mount table.
func readMountInfo(path string) ([]mountEntry, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("read the mount table: %w", err)
	}
	defer func() { _ = f.Close() }()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), 64<<10)
	var out []mountEntry
	total := 0
	for sc.Scan() {
		total += len(sc.Bytes())
		if total > maxMountInfo {
			return nil, errors.New("the mount table is too large")
		}
		e, err := parseMountLine(sc.Text())
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("read the mount table: %w", err)
	}
	return out, nil
}

// parseMountLine parses one mount table line: id parent maj:min root point
// options [optional fields] - type source super-options.
func parseMountLine(line string) (mountEntry, error) {
	f := strings.Fields(line)
	sep := -1
	for i := 6; i < len(f); i++ {
		if f[i] == "-" {
			sep = i
			break
		}
	}
	if len(f) < 7 || sep < 0 || sep+1 >= len(f) {
		return mountEntry{}, fmt.Errorf("malformed mount table line %q", line)
	}
	mid, err := strconv.ParseUint(f[0], 10, 64)
	if err != nil {
		return mountEntry{}, fmt.Errorf("malformed mount id %q", f[0])
	}
	maj, min, ok := strings.Cut(f[2], ":")
	if !ok {
		return mountEntry{}, fmt.Errorf("malformed device %q", f[2])
	}
	ma, err1 := strconv.ParseUint(maj, 10, 32)
	mi, err2 := strconv.ParseUint(min, 10, 32)
	if err1 != nil || err2 != nil {
		return mountEntry{}, fmt.Errorf("malformed device %q", f[2])
	}
	e := mountEntry{id: mid, major: uint32(ma), minor: uint32(mi), root: unescapeMount(f[3]), point: unescapeMount(f[4]), fsType: f[sep+1]}
	if sep+3 < len(f) {
		e.superOpts = f[sep+3]
	}
	return e, nil
}

// unescapeMount undoes the mount table's octal escapes (\040 for a space).
func unescapeMount(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b bytes.Buffer
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+4 <= len(s) {
			if v, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(v))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}
