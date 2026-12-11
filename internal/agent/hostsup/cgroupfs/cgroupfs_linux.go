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

// Package cgroupfs reads and writes cgroup v2 directories through open
// directory descriptors (development builds only).
//
// A directory is opened once (O_PATH, no symbolic link followed, cgroup v2
// file system checked) and everything below it is reached with openat from
// that descriptor, one path component at a time: a directory replaced by
// another between two calls is never mistaken for the one first opened, and
// its inode number (the cgroup id) is read from the descriptor itself.
//
// Only the control files of layout.Readable are read and only those of
// layout.Writable are written. The helpers write; the agent only reads (its
// unit mounts the cgroup tree read-only).
package cgroupfs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/layout"
	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
)

// Bounds.
const (
	// maxFile bounds a control file read.
	maxFile = 64 << 10
	// maxChildren bounds a directory listing.
	maxChildren = 4096
	// DefaultPollEvery is the longest a wait goes without re-reading
	// cgroup.events, even when no change notification arrives.
	DefaultPollEvery = 100 * time.Millisecond
	// dirMode is the mode of a created cgroup directory, whatever the
	// creator's umask: the agent, which is not root, reads the
	// cgroup.events of the VM scope's leaves itself (the real fence).
	dirMode = 0o755
)

// Errors.
var (
	// ErrNotCgroup2: the directory is not on a cgroup v2 file system.
	ErrNotCgroup2 = errors.New("not a cgroup v2 directory")
	// ErrNotAllowed: a control file outside the allow-lists, or a name that
	// is not one path component.
	ErrNotAllowed = errors.New("cgroup file not allowed")
	// ErrTimeout: the cgroup did not become unpopulated in time.
	ErrTimeout = errors.New("cgroup still populated at the deadline")
)

// Dir is an open cgroup directory.
type Dir interface {
	// Fd is the directory's O_PATH descriptor (for CLONE_INTO_CGROUP and
	// change notification).
	Fd() int
	// Ino is the directory's inode number: its cgroup id.
	Ino() (uint64, error)
	// Open opens the child directory name (one path component).
	Open(name string) (Dir, error)
	// Mkdir creates the child cgroup name; an existing one is an error
	// that wraps fs.ErrExist.
	Mkdir(name string) error
	// Rmdir removes the child cgroup name.
	Rmdir(name string) error
	// RepairMode reports whether the child cgroup name has the mode a
	// created cgroup gets (0755), and sets it when repair is set; it
	// reports whether the mode is, or now is, right.
	RepairMode(name string, repair bool) (bool, error)
	// Read reads a control file of layout.Readable.
	Read(file string) ([]byte, error)
	// Write writes a control file of layout.Writable.
	Write(file, data string) error
	// Children lists the child directories.
	Children() ([]string, error)
	// Close closes the descriptor.
	Close() error
}

// Options configures Open.
type Options struct {
	// Statfs reads a file system's type (default unix.Fstatfs).
	Statfs func(fd int, st *unix.Statfs_t) error
	// Writable narrows the writable control files, for a role's own list
	// (layout.ScopeWritable, layout.VMMWritable); it is checked with
	// layout.Writable, never instead of it. Default: layout.Writable.
	Writable func(name string) bool
}

// fdDir is a Dir over an O_PATH descriptor.
type fdDir struct {
	fd       int
	path     string
	statfs   func(fd int, st *unix.Statfs_t) error
	writable func(name string) bool
}

// Open opens path, which must be an absolute cgroup v2 directory and not a
// symbolic link.
func Open(path string, o Options) (Dir, error) {
	if o.Statfs == nil {
		o.Statfs = unix.Fstatfs
	}
	if o.Writable == nil {
		o.Writable = layout.Writable
	}
	fd, err := unix.Open(path, unix.O_PATH|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("open cgroup %s: %w", path, err)
	}
	d := &fdDir{fd: fd, path: path, statfs: o.Statfs, writable: o.Writable}
	if err := d.checkMagic(); err != nil {
		_ = unix.Close(fd)
		return nil, err
	}
	return d, nil
}

// checkMagic checks the file system type.
func (d *fdDir) checkMagic() error {
	var st unix.Statfs_t
	if err := d.statfs(d.fd, &st); err != nil {
		return fmt.Errorf("statfs cgroup %s: %w", d.path, err)
	}
	if st.Type != unix.CGROUP2_SUPER_MAGIC {
		return fmt.Errorf("%s: %w", d.path, ErrNotCgroup2)
	}
	return nil
}

// component refuses anything but one path component.
func component(name string) error {
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\x00") {
		return fmt.Errorf("%w: %q is not one path component", ErrNotAllowed, name)
	}
	return nil
}

func (d *fdDir) Fd() int { return d.fd }

func (d *fdDir) Ino() (uint64, error) {
	var st unix.Stat_t
	if err := unix.Fstat(d.fd, &st); err != nil {
		return 0, fmt.Errorf("stat cgroup %s: %w", d.path, err)
	}
	return st.Ino, nil
}

func (d *fdDir) Open(name string) (Dir, error) {
	if err := component(name); err != nil {
		return nil, err
	}
	fd, err := unix.Openat(d.fd, name, unix.O_PATH|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("open cgroup %s/%s: %w", d.path, name, err)
	}
	c := &fdDir{fd: fd, path: d.path + "/" + name, statfs: d.statfs, writable: d.writable}
	if err := c.checkMagic(); err != nil {
		_ = unix.Close(fd)
		return nil, err
	}
	return c, nil
}

func (d *fdDir) Mkdir(name string) error {
	if err := component(name); err != nil {
		return err
	}
	if err := unix.Mkdirat(d.fd, name, dirMode); err != nil {
		return fmt.Errorf("create cgroup %s/%s: %w", d.path, name, err)
	}
	// The helpers run with UMask=0077, which would leave the directory
	// 0700 and its cgroup.events unreadable to the agent.
	if err := unix.Fchmodat(d.fd, name, dirMode, 0); err != nil {
		return fmt.Errorf("set the mode of cgroup %s/%s: %w", d.path, name, err)
	}
	return nil
}

func (d *fdDir) RepairMode(name string, repair bool) (bool, error) {
	if err := component(name); err != nil {
		return false, err
	}
	var st unix.Stat_t
	if err := unix.Fstatat(d.fd, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return false, fmt.Errorf("stat cgroup %s/%s: %w", d.path, name, err)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		return false, fmt.Errorf("cgroup %s/%s is not a directory", d.path, name)
	}
	if st.Mode&0o7777 == dirMode {
		return true, nil
	}
	if !repair {
		return false, nil
	}
	if err := unix.Fchmodat(d.fd, name, dirMode, 0); err != nil {
		return false, fmt.Errorf("set the mode of cgroup %s/%s: %w", d.path, name, err)
	}
	return true, nil
}

func (d *fdDir) Rmdir(name string) error {
	if err := component(name); err != nil {
		return err
	}
	if err := unix.Unlinkat(d.fd, name, unix.AT_REMOVEDIR); err != nil {
		return fmt.Errorf("remove cgroup %s/%s: %w", d.path, name, err)
	}
	return nil
}

func (d *fdDir) Read(file string) ([]byte, error) {
	if !layout.Readable(file) {
		return nil, fmt.Errorf("%w: read %s", ErrNotAllowed, file)
	}
	fd, err := unix.Openat(d.fd, file, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("read %s/%s: %w", d.path, file, err)
	}
	f := os.NewFile(uintptr(fd), file)
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, maxFile+1))
	if err != nil {
		return nil, fmt.Errorf("read %s/%s: %w", d.path, file, err)
	}
	if len(b) > maxFile {
		return nil, fmt.Errorf("read %s/%s: larger than %d bytes", d.path, file, maxFile)
	}
	return b, nil
}

func (d *fdDir) Write(file, data string) error {
	if (!layout.Writable(file) || !d.writable(file)) && !guard.Off(guard.VMMCgroupFileAllowList) {
		return fmt.Errorf("%w: write %s", ErrNotAllowed, file)
	}
	if err := component(file); err != nil {
		return err
	}
	fd, err := unix.Openat(d.fd, file, unix.O_WRONLY|unix.O_TRUNC|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("write %s/%s: %w", d.path, file, err)
	}
	defer func() { _ = unix.Close(fd) }()
	if _, err := unix.Write(fd, []byte(data)); err != nil {
		return fmt.Errorf("write %s/%s: %w", d.path, file, err)
	}
	return nil
}

func (d *fdDir) Children() ([]string, error) {
	fd, err := unix.Openat(d.fd, ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("list cgroup %s: %w", d.path, err)
	}
	f := os.NewFile(uintptr(fd), d.path)
	defer func() { _ = f.Close() }()
	ents, err := f.ReadDir(maxChildren + 1)
	if err != nil && len(ents) == 0 && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("list cgroup %s: %w", d.path, err)
	}
	if len(ents) > maxChildren {
		return nil, fmt.Errorf("list cgroup %s: more than %d entries", d.path, maxChildren)
	}
	var out []string
	for _, e := range ents {
		if e.IsDir() {
			out = append(out, e.Name())
		}
	}
	return out, nil
}

func (d *fdDir) Close() error { return unix.Close(d.fd) }

// Events is the content of cgroup.events.
type Events struct {
	// Populated: a process lives in the cgroup or below.
	Populated bool
}

// ReadEvents reads and parses d's cgroup.events. A missing or malformed
// populated line is an error, never "unpopulated".
func ReadEvents(d Dir) (Events, error) {
	b, err := d.Read(layout.FileEvents)
	if err != nil {
		return Events{}, err
	}
	return ParseEvents(b)
}

// ParseEvents parses cgroup.events.
func ParseEvents(b []byte) (Events, error) {
	found := false
	var ev Events
	for _, line := range bytes.Split(b, []byte("\n")) {
		k, v, ok := bytes.Cut(bytes.TrimSpace(line), []byte(" "))
		if !ok || string(k) != "populated" {
			continue
		}
		if found {
			return Events{}, errors.New("cgroup.events: populated listed twice")
		}
		switch string(v) {
		case "0":
			ev.Populated = false
		case "1":
			ev.Populated = true
		default:
			return Events{}, fmt.Errorf("cgroup.events: populated %q", v)
		}
		found = true
	}
	if !found {
		return Events{}, errors.New("cgroup.events: no populated line")
	}
	return ev, nil
}

// ReadProcs reads d's cgroup.procs.
func ReadProcs(d Dir) ([]int, error) {
	b, err := d.Read(layout.FileProcs)
	if err != nil {
		return nil, err
	}
	return ParseProcs(b)
}

// ParseProcs parses a cgroup.procs listing.
func ParseProcs(b []byte) ([]int, error) {
	var out []int
	for _, f := range strings.Fields(string(b)) {
		pid, err := strconv.Atoi(f)
		if err != nil || pid <= 0 {
			return nil, fmt.Errorf("cgroup.procs: %q is not a pid", f)
		}
		out = append(out, pid)
	}
	return out, nil
}

// WaitOptions configures WaitUnpopulated.
type WaitOptions struct {
	// PollEvery bounds the time between two reads of cgroup.events
	// (default DefaultPollEvery).
	PollEvery time.Duration
}

// WaitUnpopulated waits until d is unpopulated (or removed: a cgroup is
// removed only when empty), bounded by ctx. It watches cgroup.events for
// changes and re-reads it at least every PollEvery. A read error other than
// the cgroup's removal is returned at once; the deadline returns an error
// wrapping ErrTimeout.
func WaitUnpopulated(ctx context.Context, d Dir, o WaitOptions) error {
	if o.PollEvery <= 0 {
		o.PollEvery = DefaultPollEvery
	}
	ifd, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
	if err != nil {
		return fmt.Errorf("wait for cgroup: inotify: %w", err)
	}
	defer func() { _ = unix.Close(ifd) }()
	// The watch is a best effort: without it the periodic re-read still
	// notices the change.
	_, _ = unix.InotifyAddWatch(ifd, fmt.Sprintf("/proc/self/fd/%d/%s", d.Fd(), layout.FileEvents), unix.IN_MODIFY)
	buf := make([]byte, 4096)
	for {
		ev, err := ReadEvents(d)
		switch {
		case errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ENODEV):
			return nil
		case err != nil:
			return err
		case !ev.Populated:
			return nil
		}
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("%w: %w", ErrTimeout, err)
		}
		wait := o.PollEvery
		if dl, ok := ctx.Deadline(); ok {
			wait = min(wait, time.Until(dl))
		}
		ms := max(int(wait/time.Millisecond), 1)
		if _, err := unix.Poll([]unix.PollFd{{Fd: int32(ifd), Events: unix.POLLIN}}, ms); err != nil && !errors.Is(err, unix.EINTR) { // #nosec G115 -- a descriptor number fits in int32
			return fmt.Errorf("wait for cgroup: poll: %w", err)
		}
		for {
			if _, err := unix.Read(ifd, buf); err != nil {
				break
			}
		}
	}
}
