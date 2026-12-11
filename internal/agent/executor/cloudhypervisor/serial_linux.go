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

package cloudhypervisor

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"

	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
)

// SerialFileName is the serial output file in a VM's runtime directory.
const SerialFileName = "serial.log"

// LogFileName is the VMM's own log (its standard error) in a VM's runtime
// directory, bounded like the serial output.
const LogFileName = "vmm.log"

// DefaultSerialMaxBytes is the default bound of a VM's serial output.
const DefaultSerialMaxBytes = 1 << 20

// trimAlign is the alignment of the deallocated range (a page).
const trimAlign = 4096

// openSerial opens (creating it, mode 0600) the serial output file of the
// runtime directory dir for appending, without following a symbolic link
// and without blocking (a FIFO in its place never stalls the agent), and
// refuses anything but a regular file. The VMM writes it as its standard
// output.
func openSerial(dir string) (*os.File, error) {
	return openOutput(dir, SerialFileName)
}

// openLog opens the VMM log file of dir as openSerial opens the serial
// output; the VMM writes it as its standard error.
func openLog(dir string) (*os.File, error) {
	return openOutput(dir, LogFileName)
}

// openOutput opens the output file name of dir (see openSerial).
func openOutput(dir, name string) (*os.File, error) {
	fd, err := unix.Open(filepath.Join(dir, name),
		unix.O_WRONLY|unix.O_CREAT|unix.O_APPEND|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_NONBLOCK, 0o600)
	if err != nil {
		return nil, fmt.Errorf("cloudhypervisor: open %s: %w", name, err)
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil || st.Mode&unix.S_IFMT != unix.S_IFREG {
		_ = unix.Close(fd)
		return nil, errors.Join(fmt.Errorf("cloudhypervisor: %s is not a regular file", name), err)
	}
	// The VMM gets an ordinary blocking descriptor.
	if err := unix.SetNonblock(fd, false); err != nil {
		_ = unix.Close(fd)
		return nil, fmt.Errorf("cloudhypervisor: %s: %w", name, err)
	}
	return os.NewFile(uintptr(fd), name), nil
}

// openSerialRead opens the serial output file of dir for reading and
// writing (the trim deallocates through it), without following a symbolic
// link; a missing file is (nil, nil).
func openSerialRead(dir string, write bool) (*os.File, error) {
	return openOutputRead(dir, SerialFileName, write)
}

// openOutputRead opens the output file name of dir (see openSerialRead).
func openOutputRead(dir, name string, write bool) (*os.File, error) {
	flags := unix.O_RDONLY
	if write {
		flags = unix.O_RDWR
	}
	fd, err := unix.Open(filepath.Join(dir, name), flags|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if errors.Is(err, unix.ENOENT) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("cloudhypervisor: open %s: %w", name, err)
	}
	f := os.NewFile(uintptr(fd), name)
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		_ = f.Close()
		return nil, errors.Join(fmt.Errorf("cloudhypervisor: %s is not a regular file", name), err)
	}
	return f, nil
}

// trimSerial keeps the serial output of dir to max bytes: every byte older
// than the newest max (rounded down to a page) is deallocated by punching a
// hole, so the file's logical size keeps growing (the writer's offsets stay
// valid whether or not it appends) while the space it holds stays bounded.
// A file system that cannot punch holes gets the file truncated to zero,
// which loses the history but keeps the bound.
func trimSerial(dir string, max int64) error {
	return trimOutput(dir, SerialFileName, max)
}

// trimOutput keeps the output file name of dir to max bytes (see
// trimSerial).
func trimOutput(dir, name string, max int64) error {
	if guard.Off(guard.CHSerialBounded) {
		return nil
	}
	f, err := openOutputRead(dir, name, true)
	if err != nil || f == nil {
		return err
	}
	defer func() { _ = f.Close() }()
	st, err := f.Stat()
	if err != nil {
		return fmt.Errorf("cloudhypervisor: stat %s: %w", name, err)
	}
	end := st.Size() - max
	end -= end % trimAlign
	if end <= 0 {
		return nil
	}
	err = unix.Fallocate(int(f.Fd()), unix.FALLOC_FL_PUNCH_HOLE|unix.FALLOC_FL_KEEP_SIZE, 0, end)
	if errors.Is(err, unix.EOPNOTSUPP) || errors.Is(err, unix.ENOSYS) {
		err = f.Truncate(0)
	}
	if err != nil {
		return fmt.Errorf("cloudhypervisor: trim %s: %w", name, err)
	}
	return nil
}

// serialTail returns the last n bytes (at most max) of dir's serial output;
// a missing file is empty.
func serialTail(dir string, n, max int64) ([]byte, error) {
	if n > max {
		n = max
	}
	if n <= 0 {
		return nil, nil
	}
	f, err := openSerialRead(dir, false)
	if err != nil || f == nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	st, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("cloudhypervisor: stat the serial output: %w", err)
	}
	off := st.Size() - n
	if off < 0 {
		off, n = 0, st.Size()
	}
	buf := make([]byte, n)
	got, err := f.ReadAt(buf, off)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("cloudhypervisor: read the serial output: %w", err)
	}
	return buf[:got], nil
}
