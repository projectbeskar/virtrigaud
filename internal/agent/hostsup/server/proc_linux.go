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
	// Release frees the child's handles (after Reap).
	Release()
}

// startSpec is how a launcher is started.
type startSpec struct {
	// path is executed in the child (the launcher's descriptor there).
	path string
	// argv is the launcher's argument vector.
	argv []string
	// files are the child's descriptors 0, 1, 2, ...
	files []*os.File
	// cgroupFD is the leaf the child is born in.
	cgroupFD int
}

// starter starts a launcher.
type starter func(*startSpec) (child, error)

// processStarter starts launchers as real processes. noCgroup, in tests
// only, starts them without a leaf (an unprivileged test cannot write one).
type processStarter struct {
	noCgroup bool
}

// start starts s's launcher: no environment, "/" as its directory, born in
// the leaf (CLONE_INTO_CGROUP, so it never runs outside it), with a pidfd.
func (ps processStarter) start(s *startSpec) (child, error) {
	pidfd := -1
	sys := &syscall.SysProcAttr{UseCgroupFD: !ps.noCgroup, CgroupFD: s.cgroupFD, PidFD: &pidfd}
	p, err := os.StartProcess(s.path, s.argv, &os.ProcAttr{Dir: "/", Env: []string{}, Files: s.files, Sys: sys})
	if err != nil {
		return nil, fmt.Errorf("start the launcher: %w", err)
	}
	if pidfd < 0 {
		_ = p.Kill()
		_, _ = p.Wait()
		return nil, errors.New("start the launcher: no pidfd")
	}
	// A non-blocking pidfd is registered with the runtime's poller, which
	// reports it readable once the process exits.
	if err := unix.SetNonblock(pidfd, true); err != nil {
		_ = unix.PidfdSendSignal(pidfd, unix.SIGKILL, nil, 0)
		_ = unix.Close(pidfd)
		_, _ = p.Wait()
		return nil, fmt.Errorf("start the launcher: pidfd: %w", err)
	}
	return &procChild{p: p, pidfd: os.NewFile(uintptr(pidfd), "pidfd")}, nil
}

// procChild is a real child process.
type procChild struct {
	p     *os.Process
	pidfd *os.File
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
