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
	"os"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"

	pb "github.com/projectbeskar/virtrigaud/internal/agent/hostsup/hostsuppb"
)

// A started launcher process. The helper is its parent and keeps it
// unreaped until the readiness decision, so its pid cannot name another
// process meanwhile; every look at its state before that goes through its
// pidfd without reaping. Its reaper waits on the pidfd through the
// runtime's poller, so a running workload holds no thread of the helper.

// child is a started launcher process.
type child interface {
	// PID is the child's process id.
	PID() int
	// DupPidFD returns a close-on-exec duplicate of the child's pidfd,
	// owned by the caller.
	DupPidFD() (int, error)
	// Peek reports, without reaping, the child's exit status, or nil while
	// it runs.
	Peek() (*pb.WaitResult, error)
	// Reap waits until the child exits, reaps it and returns its status.
	Reap() (*pb.WaitResult, error)
	// Kill sends SIGKILL through the pidfd.
	Kill() error
	// Admit writes the gate's byte, which lets the launcher run, and closes
	// the gate. It is called only once the child is verified to be in its
	// leaf; a child never admitted reads end of file and exits, having
	// done nothing.
	Admit() error
	// Release frees the child's handles (after Reap), the gate included.
	Release()
}

// startSpec is how a launcher is started.
type startSpec struct {
	// path is executed in the child (the launcher's descriptor there).
	path string
	// argv is the launcher's argument vector.
	argv []string
	// files are the child's descriptors 0 .. gateFD-1 and, after the gate
	// the starter adds at gateFD, the profile's.
	files []*os.File
}

// gateFD is the launcher's gate descriptor: the read end of a pipe whose
// one byte the helper writes once the launcher is in its leaf.
const gateFD = 5

// starter starts a launcher.
type starter func(*startSpec) (child, error)

// processStarter starts launchers as real processes.
type processStarter struct{}

// start starts s's launcher: no environment, "/" as its directory, with a
// pidfd and the gate at gateFD. It is started with a plain clone in the
// helper's own cgroup: a start into the leaf (clone3 with
// CLONE_INTO_CGROUP) is refused by the unit's namespace restriction, which
// answers ENOSYS to every clone3. The launcher blocks on the gate as its
// first action, so nothing of it runs until the caller moved it into its
// leaf, verified it there and admitted it.
func (ps processStarter) start(s *startSpec) (child, error) {
	if len(s.files) < gateFD {
		return nil, fmt.Errorf("start the launcher: %d descriptors before the gate, want %d", len(s.files), gateFD)
	}
	gr, gw, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("start the launcher: the gate: %w", err)
	}
	files := append(append(append(make([]*os.File, 0, len(s.files)+1), s.files[:gateFD]...), gr), s.files[gateFD:]...)
	pidfd := -1
	sys := &syscall.SysProcAttr{PidFD: &pidfd}
	p, err := os.StartProcess(s.path, s.argv, &os.ProcAttr{Dir: "/", Env: []string{}, Files: files, Sys: sys})
	_ = gr.Close()
	if err != nil {
		_ = gw.Close()
		return nil, fmt.Errorf("start the launcher: %w", err)
	}
	if pidfd < 0 {
		_ = gw.Close()
		_ = p.Kill()
		_, _ = p.Wait()
		return nil, errors.New("start the launcher: no pidfd")
	}
	// A non-blocking pidfd is registered with the runtime's poller, which
	// reports it readable once the process exits.
	if err := unix.SetNonblock(pidfd, true); err != nil {
		_ = gw.Close()
		_ = unix.PidfdSendSignal(pidfd, unix.SIGKILL, nil, 0)
		_ = unix.Close(pidfd)
		_, _ = p.Wait()
		return nil, fmt.Errorf("start the launcher: pidfd: %w", err)
	}
	return &procChild{p: p, pidfd: os.NewFile(uintptr(pidfd), "pidfd"), gate: gw}, nil
}

// procChild is a real child process.
type procChild struct {
	p     *os.Process
	pidfd *os.File
	// gate is the write end of the launcher's gate, nil once admitted or
	// released.
	gate *os.File
}

// Admit implements child.
func (c *procChild) Admit() error {
	if c.gate == nil {
		return errors.New("the gate is closed")
	}
	_, err := c.gate.Write([]byte{1})
	cerr := c.gate.Close()
	c.gate = nil
	if err != nil {
		return fmt.Errorf("open the gate: %w", err)
	}
	return cerr
}

func (c *procChild) PID() int { return c.p.Pid }

// control runs fn on the pidfd.
func (c *procChild) control(fn func(fd int) error) error {
	rc, err := c.pidfd.SyscallConn()
	if err != nil {
		return err
	}
	var ferr error
	if err := rc.Control(func(fd uintptr) { ferr = fn(int(fd)) }); err != nil { // #nosec G115 -- a descriptor number
		return err
	}
	return ferr
}

func (c *procChild) DupPidFD() (int, error) {
	out := -1
	err := c.control(func(fd int) error {
		d, err := unix.FcntlInt(uintptr(fd), unix.F_DUPFD_CLOEXEC, 0) // #nosec G115 -- a descriptor number
		out = d
		return err
	})
	if err != nil {
		return -1, fmt.Errorf("duplicate the pidfd: %w", err)
	}
	return out, nil
}

func (c *procChild) Peek() (*pb.WaitResult, error) {
	var res *pb.WaitResult
	err := c.control(func(fd int) error {
		r, err := waitPidfd(fd, unix.WEXITED|unix.WNOHANG|unix.WNOWAIT)
		res = r
		return err
	})
	return res, err
}

func (c *procChild) Reap() (*pb.WaitResult, error) {
	rc, err := c.pidfd.SyscallConn()
	if err != nil {
		return nil, err
	}
	var (
		res  *pb.WaitResult
		werr error
	)
	// Read waits for readability (the exit) whenever fn returns false.
	err = rc.Read(func(fd uintptr) bool {
		res, werr = waitPidfd(int(fd), unix.WEXITED|unix.WNOHANG) // #nosec G115 -- a descriptor number
		return werr != nil || res != nil
	})
	if err != nil {
		return nil, err
	}
	return res, werr
}

func (c *procChild) Kill() error {
	return c.control(func(fd int) error {
		err := unix.PidfdSendSignal(fd, unix.SIGKILL, nil, 0)
		if errors.Is(err, unix.ESRCH) {
			return nil
		}
		return err
	})
}

func (c *procChild) Release() {
	if c.gate != nil {
		_ = c.gate.Close()
		c.gate = nil
	}
	_ = c.pidfd.Close()
	_ = c.p.Release()
}

// siginfoChld is the start of a siginfo_t as waitid(2) fills it for a
// child: si_signo, si_errno, si_code, padding, si_pid, si_uid, si_status.
type siginfoChld struct {
	Signo, Errno, Code int32
	_                  int32
	Pid                int32
	UID                uint32
	Status             int32
	_                  [100]byte
}

// The si_code values of a child's exit.
const (
	cldExited = 1
	cldKilled = 2
	cldDumped = 3
)

// waitPidfd runs waitid(P_PIDFD) with opts; it returns nil while the child
// runs (WNOHANG).
func waitPidfd(fd, opts int) (*pb.WaitResult, error) {
	var si siginfoChld
	for {
		// #nosec G103 -- waitid(2) writes a siginfo_t, which siginfoChld lays out (128 bytes) and which outlives the call.
		err := unix.Waitid(unix.P_PIDFD, fd, (*unix.Siginfo)(unsafe.Pointer(&si)), opts, nil)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("waitid: %w", err)
		}
		break
	}
	if si.Pid == 0 {
		return nil, nil
	}
	switch si.Code {
	case cldExited:
		return &pb.WaitResult{Exited: true, ExitCode: si.Status}, nil
	case cldKilled, cldDumped:
		return &pb.WaitResult{Exited: true, Signal: si.Status}, nil
	}
	return nil, fmt.Errorf("waitid: unexpected si_code %d", si.Code)
}
