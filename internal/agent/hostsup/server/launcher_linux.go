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
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// The launcher is pinned by its SHA-256, which the helper's build embeds.
// Before every SPAWN the helper opens it without following a symbolic
// link, checks that it and every directory above it are owned by root and
// writable by root only, hashes it through the open descriptor and
// compares the digest with the pin; the child then executes that same
// descriptor (/proc/self/fd/4), so what runs is the file that was hashed
// unless root rewrites it in place.
//
// The helper also notices its own binary changing on disk (a new image or
// extension): the file its executable path names is no longer the one it
// runs. Either change makes the vmm role drain and exit for a restart
// (ErrRestart), so that the launcher and the helper that pins it change
// together.

// LauncherPath is where the launcher is installed.
const LauncherPath = "/usr/lib/virtrigaud/vrtg-launcher"

// launcherMaxBytes bounds the launcher file hashed.
const launcherMaxBytes = 16 << 20

// ErrLauncherUnverified is returned when the launcher is not the pinned one, or not
// installed as it must be.
var ErrLauncherUnverified = errors.New("the launcher is not verified")

// VerifyLauncher verifies the launcher at path against pin, as every SPAWN
// does (the helper also checks it once at start, to log the outcome).
func VerifyLauncher(path string, pin []byte) error {
	f, err := launcherCheck{path: path, pin: pin}.open()
	if err != nil {
		return err
	}
	return f.Close()
}

// launcherCheck verifies the launcher.
type launcherCheck struct {
	// path is the launcher's absolute path.
	path string
	// pin is the launcher's SHA-256 (no pin: never verified).
	pin []byte
	// owner is the uid that must own the launcher and its directories (0;
	// tests use their own).
	owner uint32
	// chainRoot is the first directory checked (default "/"; tests start
	// below a world-writable temporary directory).
	chainRoot string
}

// open opens and verifies the launcher; the caller owns the file.
func (c launcherCheck) open() (*os.File, error) {
	if len(c.pin) != sha256.Size {
		return nil, fmt.Errorf("%w: no launcher digest is pinned in this build", ErrLauncherUnverified)
	}
	if !filepath.IsAbs(c.path) || filepath.Clean(c.path) != c.path {
		return nil, fmt.Errorf("%w: %q is not a clean absolute path", ErrLauncherUnverified, c.path)
	}
	root := c.chainRoot
	if root == "" {
		root = "/"
	}
	if err := c.checkChain(root, filepath.Dir(c.path)); err != nil {
		return nil, err
	}
	fd, err := unix.Open(c.path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("%w: open %s: %w", ErrLauncherUnverified, c.path, err)
	}
	f := os.NewFile(uintptr(fd), c.path)
	if err := c.checkFile(f); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

// checkChain checks root and every directory from it down to dir.
func (c launcherCheck) checkChain(root, dir string) error {
	rel, err := filepath.Rel(root, dir)
	if err != nil || rel == ".." || strings.HasPrefix(rel, "../") {
		return fmt.Errorf("%w: %s is not below %s", ErrLauncherUnverified, dir, root)
	}
	p := root
	parts := []string{}
	if rel != "." {
		parts = strings.Split(rel, "/")
	}
	for i := 0; ; i++ {
		var st unix.Stat_t
		if err := unix.Lstat(p, &st); err != nil {
			return fmt.Errorf("%w: %s: %w", ErrLauncherUnverified, p, err)
		}
		if st.Mode&unix.S_IFMT != unix.S_IFDIR {
			return fmt.Errorf("%w: %s is not a directory (or is a symbolic link)", ErrLauncherUnverified, p)
		}
		if st.Uid != c.owner || st.Mode&0o022 != 0 {
			return fmt.Errorf("%w: %s is not owned and writable by uid %d only", ErrLauncherUnverified, p, c.owner)
		}
		if i == len(parts) {
			return nil
		}
		p = filepath.Join(p, parts[i])
	}
}

// checkFile checks the open launcher and its digest.
func (c launcherCheck) checkFile(f *os.File) error {
	var st unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &st); err != nil { // #nosec G115 -- a descriptor number
		return fmt.Errorf("%w: stat: %w", ErrLauncherUnverified, err)
	}
	switch {
	case st.Mode&unix.S_IFMT != unix.S_IFREG:
		return fmt.Errorf("%w: not a regular file", ErrLauncherUnverified)
	case st.Uid != c.owner:
		return fmt.Errorf("%w: owned by uid %d", ErrLauncherUnverified, st.Uid)
	case st.Mode&0o022 != 0 || st.Mode&(unix.S_ISUID|unix.S_ISGID) != 0:
		return fmt.Errorf("%w: mode %#o", ErrLauncherUnverified, st.Mode&0o7777)
	case st.Size > launcherMaxBytes:
		return fmt.Errorf("%w: larger than %d bytes", ErrLauncherUnverified, launcherMaxBytes)
	}
	h := sha256.New()
	if _, err := io.Copy(h, io.NewSectionReader(f, 0, launcherMaxBytes+1)); err != nil {
		return fmt.Errorf("%w: read: %w", ErrLauncherUnverified, err)
	}
	if subtle.ConstantTimeCompare(h.Sum(nil), c.pin) != 1 {
		return fmt.Errorf("%w: its digest is not the pinned one", ErrLauncherUnverified)
	}
	return nil
}

// selfBinary identifies the helper's own executable file at start.
type selfBinary struct {
	// path is the executable's path; dev and ino the file it ran from.
	path     string
	dev, ino uint64
}

// readSelf reads the running executable's path (the link exe) and the
// identity of the file it runs.
func readSelf(exe string) (selfBinary, error) {
	path, err := os.Readlink(exe)
	if err != nil {
		return selfBinary{}, fmt.Errorf("read the helper's executable: %w", err)
	}
	if !filepath.IsAbs(path) || strings.HasSuffix(path, " (deleted)") {
		return selfBinary{}, fmt.Errorf("the helper's executable %q is no longer on disk", path)
	}
	var st unix.Stat_t
	if err := unix.Stat(exe, &st); err != nil {
		return selfBinary{}, fmt.Errorf("stat the helper's executable: %w", err)
	}
	return selfBinary{path: path, dev: st.Dev, ino: st.Ino}, nil
}

// changed reports whether the executable's path now names another file
// (or none).
func (b selfBinary) changed() bool {
	var st unix.Stat_t
	if err := unix.Stat(b.path, &st); err != nil {
		return true
	}
	return st.Dev != b.dev || st.Ino != b.ino
}
