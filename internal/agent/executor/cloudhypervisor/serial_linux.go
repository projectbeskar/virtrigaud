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
	"time"

	"github.com/go-logr/logr"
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

// DefaultSerialRateBytes is the default rate (bytes per second) at which a
// VM's serial output, and apart from it its VMM log, is read and written to
// disk; a burst of four seconds' worth is allowed. Past the rate the drain
// stops reading: the rest waits in the pipe, and once that is full the
// VMM's non-blocking writes fail and it drops them.
const DefaultSerialRateBytes = 64 << 10

// drainBuf is the drain's read size, drainStep the bytes written between
// two deallocation passes of the drain, drainMinRead the tokens a paused
// drain waits for before it reads again, and eagainWait its wait after a
// read that answered EAGAIN.
const (
	drainBuf     = 32 << 10
	drainStep    = 64 << 10
	drainMinRead = 4 << 10
	eagainWait   = 50 * time.Millisecond
)

// outputLimits bound one drained output: the space its file holds (max) and
// the rate it is read at (rate bytes per second, burst bytes at once).
type outputLimits struct {
	max, rate, burst int64
	// now is the clock and wait waits for a duration (time.Now and a timer
	// outside tests).
	now  func() time.Time
	wait func(time.Duration)
	// log and name report the drain's waits and its end.
	log  logr.Logger
	name string
}

// limitsFor returns the drain limits of a VM output for a bound of max
// bytes and rate bytes per second.
func limitsFor(max, rate int64) outputLimits {
	return outputLimits{max: max, rate: rate, burst: 4 * rate, now: time.Now, wait: waitFor}
}

// waitFor waits for d.
func waitFor(d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	<-t.C
}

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
// no agent drains the pipe the VMM's writes wait in it or fail instead of
// filling a file system. The drain ends when the last write end closes
// (the VMM exited, or the spawn failed and the helper closed its copy), or
// when the file cannot be written.
func startSerial(dir string, lim outputLimits, keep func(*os.File)) (*os.File, error) {
	return startOutput(dir, SerialFileName, lim, keep)
}

// startLog gives the VMM's own log (its standard error) a pipe drained into
// the log file of dir, as startSerial does for the serial output.
func startLog(dir string, lim outputLimits, keep func(*os.File)) (*os.File, error) {
	return startOutput(dir, LogFileName, lim, keep)
}

// startOutput gives an output of the VMM a pipe drained into the output
// file name of dir (see startSerial) and returns the pipe's write end. keep,
// when set, is given the read end before the drain starts (to keep a copy
// outside the agent). The pipe's capacity is raised to pipeCapacity where the
// host allows it, so that a VMM's output waits in it while no agent drains.
func startOutput(dir, name string, lim outputLimits, keep func(*os.File)) (*os.File, error) {
	out, err := openOutput(dir, name)
	if err != nil {
		return nil, err
	}
	r, w, err := os.Pipe()
	if err != nil {
		_ = out.Close()
		return nil, fmt.Errorf("cloudhypervisor: the %s pipe: %w", name, err)
	}
	// The VMM's write end is non-blocking: when the pipe is full (no agent
	// drains it), its writes fail with EAGAIN instead of stalling the vCPU
	// that writes; the VMM drops the byte. Its descriptor is set through
	// its raw number: (*os.File).Fd would make it blocking.
	if err := pipeWriteEnd(w); err != nil {
		_ = r.Close()
		_ = w.Close()
		_ = out.Close()
		return nil, fmt.Errorf("cloudhypervisor: the %s pipe: %w", name, err)
	}
	if keep != nil {
		keep(r)
	}
	lim.name = name
	go drainOutput(r, out, lim)
	return w, nil
}

// pipeWriteEnd raises the capacity of the pipe of w to pipeCapacity where
// the host allows it and makes w non-blocking, without (*os.File).Fd.
func pipeWriteEnd(w *os.File) error {
	rc, err := w.SyscallConn()
	if err != nil {
		return err
	}
	var serr error
	if err := rc.Control(func(fd uintptr) {
		_, _ = unix.FcntlInt(fd, unix.F_SETPIPE_SZ, pipeCapacity)
		if !guard.Off(guard.CHOutputNonblocking) {
			serr = unix.SetNonblock(int(fd), true) // #nosec G115 -- a descriptor number
		} else {
			serr = unix.SetNonblock(int(fd), false) // #nosec G115 -- a descriptor number
		}
	}); err != nil {
		return err
	}
	return serr
}

// pipeCapacity is the capacity asked for an output pipe (the unprivileged
// maximum by default, /proc/sys/fs/pipe-max-size).
const pipeCapacity = 1 << 20

// drainOutput copies an output pipe r into its file out until the pipe's
// end, then closes both. The drain itself keeps the file bounded: after every
// drainStep bytes it writes, every byte older than the newest lim.max
// (rounded down to a page) is deallocated (a hole is punched; a file system
// without holes gets the file truncated to zero). So the space the file
// holds never exceeds lim.max plus drainStep, one read and a page, whatever
// the VMM writes and however often the periodic trim runs.
//
// It reads at most lim.rate bytes per second (bursts of lim.burst). Out of
// tokens, it stops reading until enough have come back (drainMinRead): a
// flooding VMM's output waits in its own pipe, and once that is full the
// VMM's writes fail (EAGAIN, its write end is non-blocking) and it drops
// them, at no CPU cost to the agent. When the drain resumes after such a
// pause, a marker line says the output was limited (at most one a second).
// A read that answers EAGAIN (a descriptor the poller does not wait on) is
// retried after a short wait, never taken for the pipe's end; it is logged
// once per drain.
func drainOutput(r io.ReadCloser, out *os.File, lim outputLimits) {
	defer func() { _ = r.Close(); _ = out.Close() }()
	buf := make([]byte, drainBuf)
	tokens, last := lim.burst, lim.now()
	var since int64
	var lastMark time.Time
	limited, eagainLogged := false, false
	floor := min(drainMinRead, lim.burst)
	for {
		want := int64(len(buf))
		if !guard.Off(guard.CHOutputRateLimited) {
			if now := lim.now(); now.After(last) {
				tokens = min(lim.burst, tokens+int64(now.Sub(last).Seconds()*float64(lim.rate)))
				last = now
			}
			if tokens < floor {
				limited = true
				lim.wait(time.Duration(float64(floor-tokens) / float64(lim.rate) * float64(time.Second)))
				continue
			}
			want = min(want, tokens)
		}
		n, err := r.Read(buf[:want])
		if n > 0 {
			if limited {
				if now := lim.now(); lastMark.IsZero() || now.Sub(lastMark) >= time.Second {
					m := fmt.Sprintf("\n[virtrigaud: output paused, limited to %d bytes/s; the VMM may have dropped output meanwhile]\n", lim.rate)
					if _, werr := out.WriteString(m); werr != nil {
						return
					}
					since += int64(len(m))
					lastMark = now
				}
				limited = false
			}
			if _, werr := out.Write(buf[:n]); werr != nil {
				return
			}
			tokens -= int64(n)
			since += int64(n)
			if since >= drainStep && !guard.Off(guard.CHOutputBoundInDrain) {
				if bound(out, lim.max) != nil {
					return
				}
				since = 0
			}
		}
		if err == nil {
			continue
		}
		if errors.Is(err, unix.EAGAIN) && !guard.Off(guard.CHDrainEAGAINRetried) {
			if !eagainLogged {
				lim.log.Info("an output pipe answered EAGAIN; the drain waits and reads again", "output", lim.name)
				eagainLogged = true
			}
			lim.wait(eagainWait)
			continue
		}
		if !errors.Is(err, io.EOF) {
			lim.log.Info("the drain of an output pipe ended", "output", lim.name, "error", err.Error())
		}
		return
	}
}

// bound deallocates every byte of f older than its newest max bytes
// (rounded down to a page), or truncates f to zero where holes cannot be
// punched.
func bound(f *os.File, max int64) error {
	st, err := f.Stat()
	if err != nil {
		return err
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
	return err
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
	if err := bound(f, max); err != nil {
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
