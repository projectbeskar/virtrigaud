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

// Package anchor is the VM scope's anchor process and the scope helper's
// side of it (development builds only).
//
// A transient scope exists only while it holds a process. The anchor is that
// process: `vrtg-helper anchor`, started by the scope helper under a
// dedicated unprivileged uid with no capability, an empty environment and
// /dev/null for its standard streams, plus one more descriptor, fd 3, the
// read end of a pipe: its lifeline.
//
// The anchor blocks reading the lifeline. When the helper writes the one
// byte Anchored, the scope is complete: the anchor closes the lifeline and
// sleeps forever. When it reads end of file instead (the helper gave up on
// the scope, or died before finishing), it exits. So a failed or abandoned
// scope creation never leaves an anchor behind, and nobody needs the right
// to kill it.
package anchor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// Command is the helper subcommand that runs the anchor.
const Command = "anchor"

// Anchored is the byte that tells the anchor its scope is complete.
const Anchored byte = 'A'

// LifelineFD is the anchor's lifeline descriptor.
const LifelineFD = 3

// Exit statuses of the anchor.
const (
	// ExitReleased: the lifeline ended without the Anchored byte.
	ExitReleased = 0
	// ExitRefused: the anchor refuses to run (as root, or without a
	// lifeline, or without no-new-privileges).
	ExitRefused = 1
)

// RunOptions are the anchor's seams.
type RunOptions struct {
	// Getuid returns the real uid (default os.Getuid).
	Getuid func() int
	// SetNoNewPrivs sets no-new-privileges on every thread (default
	// SetNoNewPrivs).
	SetNoNewPrivs func() error
	// Pause sleeps; it never returns in a real anchor (default Forever).
	Pause func()
}

// Run is the anchor process. It reads lifeline and returns the exit status
// once the lifeline ends without the Anchored byte; after the byte it closes
// the lifeline and pauses (forever, in a real anchor).
func Run(lifeline io.ReadCloser, o RunOptions) int {
	if o.Getuid == nil {
		o.Getuid = os.Getuid
	}
	if o.SetNoNewPrivs == nil {
		o.SetNoNewPrivs = SetNoNewPrivs
	}
	if o.Pause == nil {
		o.Pause = Forever
	}
	if lifeline == nil {
		return ExitRefused
	}
	defer func() { _ = lifeline.Close() }()
	if o.Getuid() == 0 {
		return ExitRefused
	}
	if err := o.SetNoNewPrivs(); err != nil {
		return ExitRefused
	}
	var b [1]byte
	n, err := lifeline.Read(b[:])
	if err != nil || n != 1 || b[0] != Anchored {
		return ExitReleased
	}
	_ = lifeline.Close()
	o.Pause()
	return ExitReleased
}

// SetNoNewPrivs sets PR_SET_NO_NEW_PRIVS on every thread of the process.
// It needs a build without cgo.
func SetNoNewPrivs() error {
	if _, _, errno := syscall.AllThreadsSyscall(unix.SYS_PRCTL, unix.PR_SET_NO_NEW_PRIVS, 1, 0); errno != 0 {
		return fmt.Errorf("prctl(PR_SET_NO_NEW_PRIVS): %w", errno)
	}
	return nil
}

// Forever sleeps until a signal ends the process.
func Forever() {
	for {
		_ = unix.Pause()
	}
}

// Lifeline opens the inherited lifeline descriptor, which must be a pipe.
func Lifeline() (*os.File, error) {
	var st unix.Stat_t
	if err := unix.Fstat(LifelineFD, &st); err != nil {
		return nil, fmt.Errorf("lifeline: %w", err)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFIFO {
		return nil, errors.New("lifeline: descriptor 3 is not a pipe")
	}
	unix.CloseOnExec(LifelineFD)
	return os.NewFile(LifelineFD, "lifeline"), nil
}

// Handle is a started anchor, seen from the scope helper.
type Handle interface {
	// PID is the anchor's pid.
	PID() int
	// PidFD is a pidfd of the anchor, or -1.
	PidFD() int
	// Alive reports whether the anchor process still runs (through its
	// pidfd when there is one).
	Alive() bool
	// Anchor writes the Anchored byte and closes the lifeline.
	Anchor() error
	// Release closes the lifeline without the byte, so that the anchor
	// exits, and waits up to timeout for it to exit; it reports whether it
	// did.
	Release(timeout time.Duration) bool
	// Close releases the pidfd (not the anchor).
	Close() error
}

// Spawner starts anchors.
type Spawner interface {
	// Spawn starts an anchor; cgroupFD >= 0 places it directly into that
	// cgroup.
	Spawn(cgroupFD int) (Handle, error)
}

// ExecSpawner starts the helper's own binary as the anchor.
type ExecSpawner struct {
	// Path is the binary (default /proc/self/exe).
	Path string
	// UID and GID are the anchor's ids; never 0.
	UID, GID uint32
	// Privileged runs fn with the capabilities needed to change uid raised
	// (the scope role keeps them permitted, not effective). Default: run fn.
	Privileged func(fn func() error) error

	// sameCredential, in tests, starts the anchor without changing ids
	// (an unprivileged test cannot).
	sameCredential bool
}

// SelfExe is the running binary, which the anchor is started from.
const SelfExe = "/proc/self/exe"

// Spawn implements Spawner.
func (s ExecSpawner) Spawn(cgroupFD int) (Handle, error) {
	if (s.UID == 0 || s.GID == 0) && !s.sameCredential {
		return nil, errors.New("anchor: refusing to run the anchor as root")
	}
	path := s.Path
	if path == "" {
		path = SelfExe
	}
	r, w, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("anchor: lifeline: %w", err)
	}
	devnull, err := os.Open(os.DevNull)
	if err != nil {
		_ = r.Close()
		_ = w.Close()
		return nil, fmt.Errorf("anchor: %w", err)
	}
	defer func() { _ = devnull.Close() }()
	pidfd := -1
	cmd := &exec.Cmd{
		Path: path, Args: []string{"vrtg-helper", Command}, Env: []string{}, Dir: "/",
		Stdin: devnull, Stdout: devnull, Stderr: devnull, ExtraFiles: []*os.File{r},
		SysProcAttr: &syscall.SysProcAttr{
			Credential: &syscall.Credential{Uid: s.UID, Gid: s.GID, Groups: []uint32{}},
			Setsid:     true,
			PidFD:      &pidfd,
		},
	}
	if s.sameCredential {
		cmd.SysProcAttr.Credential = nil
	}
	if cgroupFD >= 0 {
		cmd.SysProcAttr.UseCgroupFD = true
		cmd.SysProcAttr.CgroupFD = cgroupFD
	}
	start := cmd.Start
	if s.Privileged != nil {
		err = s.Privileged(start)
	} else {
		err = start()
	}
	_ = r.Close()
	if err != nil {
		_ = w.Close()
		return nil, fmt.Errorf("anchor: start: %w", err)
	}
	h := &execHandle{cmd: cmd, w: w, pidfd: pidfd, done: make(chan struct{})}
	// The reaper's lifetime is the anchor's: it returns when the anchor
	// exits (released, or killed with the scope), or with the helper.
	go func() {
		_ = cmd.Wait()
		close(h.done)
	}()
	return h, nil
}

// execHandle is a Handle of an anchor started by ExecSpawner.
type execHandle struct {
	cmd   *exec.Cmd
	w     *os.File
	pidfd int
	done  chan struct{}
}

func (h *execHandle) PID() int   { return h.cmd.Process.Pid }
func (h *execHandle) PidFD() int { return h.pidfd }

func (h *execHandle) Alive() bool {
	select {
	case <-h.done:
		return false
	default:
	}
	if h.pidfd >= 0 {
		return probeAlive(h.pidfd)
	}
	return true
}

// pidfdSendSignal is unix.PidfdSendSignal (tests replace it).
var pidfdSendSignal = unix.PidfdSendSignal

// probeAlive reports whether the process of pidfd still runs: signal 0 is
// delivered, or refused with EPERM. The scope helper runs as root with no
// effective capability, so it may not signal the anchor, which runs under
// the anchor's uid: the kernel answers EPERM for a process that exists (a
// process that is gone answers ESRCH).
func probeAlive(pidfd int) bool {
	err := pidfdSendSignal(pidfd, 0, nil, 0)
	return err == nil || errors.Is(err, unix.EPERM)
}

func (h *execHandle) Anchor() error {
	if h.w == nil {
		return errors.New("anchor: the lifeline is already closed")
	}
	_, err := h.w.Write([]byte{Anchored})
	cerr := h.w.Close()
	h.w = nil
	if err != nil {
		return fmt.Errorf("anchor: write the lifeline: %w", err)
	}
	if cerr != nil {
		return fmt.Errorf("anchor: close the lifeline: %w", cerr)
	}
	return nil
}

func (h *execHandle) Release(timeout time.Duration) bool {
	if h.w != nil {
		_ = h.w.Close()
		h.w = nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	select {
	case <-h.done:
		return true
	case <-ctx.Done():
		return false
	}
}

func (h *execHandle) Close() error {
	if h.pidfd < 0 {
		return nil
	}
	err := unix.Close(h.pidfd)
	h.pidfd = -1
	return err
}
