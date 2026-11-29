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
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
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

	wg sync.WaitGroup
}

// ListenAdmin creates the admin socket at path. A stale socket at path is
// replaced; any other file there is refused.
func (m *Manager) ListenAdmin(path string) (*AdminServer, error) {
	if !filepath.IsAbs(path) {
		return nil, fmt.Errorf("admin socket %q: not an absolute path", path)
	}
	if fi, err := os.Lstat(path); err == nil {
		if fi.Mode()&fs.ModeSocket == 0 {
			return nil, fmt.Errorf("admin socket %q: a file that is not a socket is in the way", path)
		}
		if err := os.Remove(path); err != nil {
			return nil, fmt.Errorf("admin socket %q: remove the stale socket: %w", path, err)
		}
	}
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, fmt.Errorf("admin socket %q: %w", path, err)
	}
	ln.SetUnlinkOnClose(true)
	if err := os.Chmod(path, 0o600); err != nil {
		_ = ln.Close()
		return nil, fmt.Errorf("admin socket %q: set mode: %w", path, err)
	}
	return &AdminServer{m: m, ln: ln, path: path}, nil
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

// Close stops the server and removes the socket.
func (s *AdminServer) Close() error {
	err := s.ln.Close()
	s.wg.Wait()
	if err != nil && !errors.Is(err, net.ErrClosed) {
		return fmt.Errorf("close admin socket: %w", err)
	}
	return nil
}

// peerOf reads the peer's credentials and its login uid and session.
func (s *AdminServer) peerOf(c *net.UnixConn) (*Peer, error) {
	raw, err := c.SyscallConn()
	if err != nil {
		return nil, err
	}
	var cred *unix.Ucred
	var cerr error
	if err := raw.Control(func(fd uintptr) {
		cred, cerr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
	}); err != nil {
		return nil, err
	}
	if cerr != nil {
		return nil, cerr
	}
	p := &Peer{UID: int32(cred.Uid), PID: cred.Pid, LoginUID: "unknown", SessionID: "unknown"} // #nosec G115 -- uids fit
	proc := s.m.o.Paths.Proc
	if b, err := os.ReadFile(filepath.Join(proc, strconv.Itoa(int(cred.Pid)), "loginuid")); err == nil {
		p.LoginUID = strings.TrimSpace(string(b))
	}
	if b, err := os.ReadFile(filepath.Join(proc, strconv.Itoa(int(cred.Pid)), "sessionid")); err == nil {
		p.SessionID = strings.TrimSpace(string(b))
	}
	return p, nil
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
