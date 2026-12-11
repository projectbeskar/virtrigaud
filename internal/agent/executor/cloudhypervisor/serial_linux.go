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
// refuses anything but a regular file. The agent writes it from the serial
// pipe (startSerial); the VMM never holds it.
func openSerial(dir string) (*os.File, error) {
	return openOutput(dir, SerialFileName)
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

// startSerial gives the VMM's serial output a pipe and drains it into the
// serial output file of dir (opened as openSerial does). It returns the
// pipe's write end, the VMM's standard output; the caller passes it and
// closes its own copy. The VMM never holds a file: whatever it writes goes
// through the agent, which keeps the file bounded (trimSerial), and while
// no agent drains the pipe the VMM's writes block or fail instead of
// filling a file system. The drain ends when the last write end closes
// (the VMM exited, or the spawn failed and the helper closed its copy), or
// when the file cannot be written.
func startSerial(dir string) (*os.File, error) {
	return startOutput(dir, SerialFileName)
}

// startLog gives the VMM's own log (its standard error) a pipe drained into
// the log file of dir, as startSerial does for the serial output.
func startLog(dir string) (*os.File, error) {
	return startOutput(dir, LogFileName)
}

// startOutput gives an output of the VMM a pipe drained into the output
// file name of dir (see startSerial) and returns the pipe's write end.
func startOutput(dir, name string) (*os.File, error) {
	out, err := openOutput(dir, name)
	if err != nil {
		return nil, err
	}
	r, w, err := os.Pipe()
	if err != nil {
		_ = out.Close()
		return nil, fmt.Errorf("cloudhypervisor: the %s pipe: %w", name, err)
	}
	go drainSerial(r, out)
	return w, nil
}

// drainSerial copies an output pipe r into its file out until the pipe's
// end, then closes both.
func drainSerial(r, out *os.File) {
	defer func() { _ = r.Close(); _ = out.Close() }()
	_, _ = io.Copy(out, r)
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
