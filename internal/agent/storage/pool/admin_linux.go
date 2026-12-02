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

package pool

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
)

// adminReadTimeout bounds the wait for a request.
const adminReadTimeout = 30 * time.Second

// AdminServer serves the pool administration commands on a local UNIX socket
// (mode 0600) to root only: the peer's uid, read with SO_PEERCRED, must be 0.
// Every command, refused or not, is audited with the peer's uid, pid, login
// uid and session. There is no remote path to these commands.
type AdminServer struct {
	m    *Manager
	ln   *net.UnixListener
	path string

	// requiredUID is the only peer uid served (0; tests replace it).
	requiredUID uint32

	// ino and dev identify the socket at path; unlink removes it once.
	ino    uint64
	dev    uint64
	unlink sync.Once

	wg sync.WaitGroup
}

// privateBindPrefix names the private directories the admin socket is bound
// in before it is renamed into place.
const privateBindPrefix = ".admin-sock-"

// removeLeftoverBindDirs removes private bind directories a crash left in
// dir: only entries named with privateBindPrefix that are directories (not
// symbolic links, which are never followed) owned by the agent's user.
func (m *Manager) removeLeftoverBindDirs(dir string) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range ents {
		if !strings.HasPrefix(e.Name(), privateBindPrefix) {
			continue
		}
		p := filepath.Join(dir, e.Name())
		var st unix.Stat_t
		if err := unix.Lstat(p, &st); err != nil {
			continue
		}
		if (st.Mode&unix.S_IFMT != unix.S_IFDIR || int(st.Uid) != m.agentUID) && !guard.Off(guard.PoolAdminSocketCleanup) {
			continue
		}
		if err := os.RemoveAll(p); err != nil {
			m.o.Log.Error(err, "remove a leftover admin socket directory", "path", p)
		}
	}
}

// ListenAdmin creates the admin socket at path, mode 0600. It binds the
// socket inside a private 0700 directory created next to path, sets its mode
// there, and renames it into place (never replacing an existing entry), so
// the socket is never reachable with a wider mode and the process umask is
// never changed (it is process-wide: other goroutines would create their
// files under it). The socket's directory must be a directory owned by the agent's
// user or root and not group- or world-writable: systemd's RuntimeDirectory=
// (/run/virtrigaud-agent, mode 0700 or 0750, with RuntimeDirectoryPreserve=)
// provides one. A stale socket at path is replaced; any other file there is
// refused.
func (m *Manager) ListenAdmin(path string) (*AdminServer, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return nil, fmt.Errorf("admin socket %q: not a clean absolute path", path)
	}
	if !guard.Off(guard.PoolAdminSocketDir) {
		var st unix.Stat_t
		dir := filepath.Dir(path)
		if err := unix.Lstat(dir, &st); err != nil {
			return nil, fmt.Errorf("admin socket directory %q: %w", dir, err)
		}
		if st.Mode&unix.S_IFMT != unix.S_IFDIR || (int(st.Uid) != m.agentUID && st.Uid != 0) || st.Mode&0o022 != 0 {
			return nil, fmt.Errorf("admin socket directory %q: must be a directory owned by the agent's user or root, not group- or world-writable", dir)
		}
	}
	if fi, err := os.Lstat(path); err == nil {
		if fi.Mode()&fs.ModeSocket == 0 {
			return nil, fmt.Errorf("admin socket %q: a file that is not a socket is in the way", path)
		}
		if err := os.Remove(path); err != nil {
			return nil, fmt.Errorf("admin socket %q: remove the stale socket: %w", path, err)
		}
	}
	m.removeLeftoverBindDirs(filepath.Dir(path))
	private, err := os.MkdirTemp(filepath.Dir(path), privateBindPrefix)
	if err != nil {
		return nil, fmt.Errorf("admin socket %q: private directory: %w", path, err)
	}
	defer func() { _ = os.RemoveAll(private) }()
	tmp := filepath.Join(private, "admin.sock")
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: tmp, Net: "unix"})
	if err != nil {
		return nil, fmt.Errorf("admin socket %q: %w", path, err)
	}
	ln.SetUnlinkOnClose(false)
	fail := func(err error) (*AdminServer, error) {
		_ = ln.Close()
		return nil, fmt.Errorf("admin socket %q: %w", path, err)
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		return fail(err)
	}
	if err := unix.Renameat2(unix.AT_FDCWD, tmp, unix.AT_FDCWD, path, unix.RENAME_NOREPLACE); err != nil {
		return fail(err)
	}
	var st unix.Stat_t
	if err := unix.Lstat(path, &st); err != nil {
		return fail(err)
	}
	return &AdminServer{m: m, ln: ln, path: path, ino: st.Ino, dev: st.Dev}, nil
}

// Serve accepts commands until ctx ends or Close is called.
func (s *AdminServer) Serve(ctx context.Context) error {
	stop := context.AfterFunc(ctx, func() { _ = s.ln.Close() })
	defer stop()
	for {
		c, err := s.ln.AcceptUnix()
		if err != nil {
			s.wg.Wait()
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return nil
			}
			return fmt.Errorf("admin socket: accept: %w", err)
		}
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			s.handle(ctx, c)
		}()
	}
}

// Close stops the server and removes its socket (only while the path still
// names the socket it created).
func (s *AdminServer) Close() error {
	err := s.ln.Close()
	s.wg.Wait()
	s.unlink.Do(func() {
		var st unix.Stat_t
		if unix.Lstat(s.path, &st) == nil && st.Ino == s.ino && st.Dev == s.dev {
			_ = os.Remove(s.path)
		}
	})
	if err != nil && !errors.Is(err, net.ErrClosed) {
		return fmt.Errorf("close admin socket: %w", err)
	}
	return nil
}

// peerOf reads the peer's credentials and its advisory login uid and
// session. Where the kernel has SO_PEERPIDFD, the peer's process is held
// through a pidfd while /proc is read, and the values count as verified only
// when the pidfd still names that pid afterwards.
func (s *AdminServer) peerOf(c *net.UnixConn) (*Peer, error) {
	raw, err := c.SyscallConn()
	if err != nil {
		return nil, err
	}
	var cred *unix.Ucred
	var cerr error
	pidfd := -1
	if err := raw.Control(func(fd uintptr) {
		cred, cerr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
		pidfd = peerPidfd(int(fd))
	}); err != nil {
		return nil, err
	}
	if pidfd >= 0 {
		defer func() { _ = unix.Close(pidfd) }()
	}
	if cerr != nil {
		return nil, cerr
	}
	p := &Peer{UID: int32(cred.Uid), PID: cred.Pid, AdvisoryLoginUID: "unknown", AdvisorySessionID: "unknown"} // #nosec G115 -- uids fit
	proc := s.m.o.Paths.Proc
	if b, err := os.ReadFile(filepath.Join(proc, strconv.Itoa(int(cred.Pid)), "loginuid")); err == nil {
		p.AdvisoryLoginUID = strings.TrimSpace(string(b))
	}
	if b, err := os.ReadFile(filepath.Join(proc, strconv.Itoa(int(cred.Pid)), "sessionid")); err == nil {
		p.AdvisorySessionID = strings.TrimSpace(string(b))
	}
	p.PIDVerified = pidfd >= 0 && pidfdPID(pidfd) == int(cred.Pid)
	return p, nil
}

// soPeerPidfd is SO_PEERPIDFD (Linux 6.5) in the generic socket option
// numbering used by amd64 and arm64; other architectures number it
// differently and fall back to no pidfd.
const soPeerPidfd = 77

// peerPidfd returns a pidfd of the socket's peer process, or -1 when the
// kernel or the architecture does not offer one.
func peerPidfd(fd int) int {
	if runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64" {
		return -1
	}
	pidfd, err := unix.GetsockoptInt(fd, unix.SOL_SOCKET, soPeerPidfd)
	if err != nil || pidfd < 0 {
		return -1
	}
	return pidfd
}

// pidfdPID returns the pid a pidfd names now (its fdinfo "Pid:" line), or -1
// when the process has exited or the line cannot be read.
func pidfdPID(pidfd int) int {
	b, err := os.ReadFile("/proc/self/fdinfo/" + strconv.Itoa(pidfd))
	if err != nil {
		return -1
	}
	for _, line := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(line, "Pid:"); ok {
			n, err := strconv.Atoi(strings.TrimSpace(v))
			if err != nil {
				return -1
			}
			return n
		}
	}
	return -1
}

func (s *AdminServer) handle(ctx context.Context, c *net.UnixConn) {
	defer func() { _ = c.Close() }()
	write := func(r AdminResponse) {
		_ = c.SetWriteDeadline(time.Now().Add(adminReadTimeout))
		_ = json.NewEncoder(c).Encode(r)
	}
	peer, err := s.peerOf(c)
	if err != nil {
		write(AdminResponse{Error: "cannot read the peer's credentials"})
		return
	}
	if uint32(peer.UID) != s.requiredUID && !guard.Off(guard.PoolAdminRootOnly) { // #nosec G115 -- uids fit
		s.m.audit(AuditEvent{Event: "admin", Peer: peer, Result: resultRefused, Reason: ReasonRefused, Detail: "the peer is not root"})
		// The request is drained unread (bounded), so the refusal reaches a
		// client still writing instead of breaking its pipe.
		_ = c.SetReadDeadline(time.Now().Add(time.Second))
		_, _ = io.Copy(io.Discard, io.LimitReader(c, maxAdminMessage))
		write(AdminResponse{Error: "the pool admin socket serves root only", Reason: ReasonRefused})
		return
	}
	_ = c.SetReadDeadline(time.Now().Add(adminReadTimeout))
	var req AdminRequest
	dec := json.NewDecoder(io.LimitReader(c, maxAdminMessage))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		s.m.audit(AuditEvent{Event: "admin", Peer: peer, Result: resultRefused, Reason: ReasonRefused, Detail: "malformed request"})
		write(AdminResponse{Error: "malformed request", Reason: ReasonRefused})
		return
	}
	_ = c.SetReadDeadline(time.Time{})
	write(s.m.Exec(ctx, peer, req))
}

// Exec runs one administration command for peer and returns the response.
func (m *Manager) Exec(ctx context.Context, peer *Peer, req AdminRequest) AdminResponse {
	var err error
	var rep *AdoptReport
	switch req.Command {
	case CmdRegister:
		err = m.Register(ctx, peer, req.Name, req.Path)
	case CmdReregister:
		err = m.Reregister(ctx, peer, req.Name, ReregisterOptions{ConfirmOpsLost: req.ConfirmOpsLost, NoMarker: req.NoMarker, ReplacedDevice: req.ReplacedDevice,
			TakeOver: TakeOver{FromHost: req.TakeOverFromHost, ConfirmHostDown: req.ConfirmHostDown}})
	case CmdAdopt:
		var r AdoptReport
		r, err = m.Adopt(ctx, peer, req.Name, req.Purge, TakeOver{FromHost: req.TakeOverFromHost, ConfirmHostDown: req.ConfirmHostDown})
		rep = &r
	case CmdAckFault:
		err = m.AckFault(ctx, peer, req.Name)
	case CmdResumeGrow:
		err = m.ResumeGrow(ctx, peer, req.VMUID, req.BindingID)
	case CmdStatus:
		m.audit(AuditEvent{Event: CmdStatus, Peer: peer, Result: resultOK})
	default:
		m.audit(AuditEvent{Event: "admin", Peer: peer, Result: resultRefused, Reason: ReasonRefused, Detail: "unknown command"})
		return AdminResponse{Error: fmt.Sprintf("unknown command %q", req.Command), Reason: ReasonRefused}
	}
	resp := AdminResponse{OK: err == nil, Status: m.Status(), Adopt: rep}
	if err != nil {
		resp.Error, resp.Reason = err.Error(), ReasonOf(err)
	}
	return resp
}

// SetGrowResumer installs the disk bindings' resume-grow; nil removes it.
func (m *Manager) SetGrowResumer(fn GrowResumer) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.resumer = fn
}

// maxVMUIDLen bounds a VM uid named in an administration command.
const maxVMUIDLen = 128

// validVMUID reports whether s has the form of a VM uid: lower-case letters,
// digits and dashes, at most maxVMUIDLen of them. A command naming anything
// else is refused before it is audited with it.
func validVMUID(s string) bool {
	if s == "" || len(s) > maxVMUIDLen {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'z') && c != '-' {
			return false
		}
	}
	return true
}

// ResumeGrow reopens the held grow of one binding: a local, root-only,
// audited command (the socket checks the peer before any command runs). The
// disk bindings decide: a grow held for a retryable reason, on a ready pool,
// is run again under the binding lock; a hard hold is refused, since only a
// fenced Delete of the binding resolves it. There is no force.
func (m *Manager) ResumeGrow(ctx context.Context, peer *Peer, vmUID, bindingID string) error {
	m.mu.Lock()
	fn := m.resumer
	m.mu.Unlock()
	var poolName string
	target := "malformed binding"
	detail, err := func() (string, error) {
		b, err := hex.DecodeString(bindingID)
		if (err != nil || len(b) != 16 || hex.EncodeToString(b) != bindingID || !validVMUID(vmUID)) && !guard.Off(guard.PoolAdminResumeInput) {
			return "", refused("", ReasonRefused, "a VM uid and a binding id (32 lower-case hex digits) are required")
		}
		target = "vm " + vmUID + " binding " + bindingID
		if fn == nil {
			return "", refused("", ReasonRefused, "the disk bindings are not available")
		}
		var d string
		poolName, d, err = fn(ctx, vmUID, b)
		return d, err
	}()
	var re *RefusedError
	switch {
	case errors.As(err, &re):
		re.Detail = joinDetail(target, re.Detail)
		if re.Pool == "" {
			re.Pool = poolName
		}
	case err != nil:
		err = fmt.Errorf("%s: %w", target, err)
	default:
		detail = joinDetail(target, detail)
	}
	return m.auditCommand(CmdResumeGrow, poolName, peer, detail, err)
}

// joinDetail prefixes an audit detail with the command's target.
func joinDetail(target, detail string) string {
	if detail == "" {
		return target
	}
	return target + ": " + detail
}
