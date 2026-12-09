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

// Package server is a privileged host helper's side of the agent-helper
// protocol (development builds only): it accepts connections on the socket
// systemd hands it, authenticates the peer as the agent, applies the role
// table, the connection lanes and the rate limits, answers, and audits.
//
// Per connection, in order: the peer is read (pidfd first, fail-closed) and
// one bounded message is received; the peer's uid and security label are
// checked before any byte of the message is decoded; then it is strictly
// decoded; then
// the peer's unit is checked against the verb's expected units; then the
// verb is checked against the role (before any validation or action); then
// file descriptors on anything but SPAWN are refused; then the control lane
// and the rate limit; then the verb is answered. Every response produces
// one audit record, except requests refused by their rate limit, which are
// counted in the periodic summary.
//
// This version serves IDENTIFY, the filesystem role's verbs (fs_linux.go),
// the scope role's VM scope verbs and the vmm role's leaf and scan verbs.
// Every other verb of the role answers NOT_IMPLEMENTED; a verb of another
// role answers VERB_NOT_IN_ROLE.
package server

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr"
	"golang.org/x/sys/unix"

	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/config"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/hostsup/hostsuppb"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/role"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/wire"
	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/agent/internal/peercred"
	"github.com/projectbeskar/virtrigaud/internal/agent/systemd"
)

// Server settings.
const (
	// SELinuxEnforcePath exists when SELinux is enabled.
	SELinuxEnforcePath = "/sys/fs/selinux/enforce"
	// listenFDStart is the first descriptor systemd passes.
	listenFDStart = 3
	// busyWriteTimeout bounds the refusal of a connection over the budget.
	busyWriteTimeout = time.Second
)

// systemd socket activation variables.
const (
	envListenPID     = "LISTEN_PID"
	envListenFDs     = "LISTEN_FDS"
	envListenFDNames = "LISTEN_FDNAMES"
)

// Options configures a helper server.
type Options struct {
	// Role is the helper's role. Required.
	Role role.Role
	// Config is the loaded helper configuration. Required.
	Config *config.Config
	// Listener is the SOCK_SEQPACKET listener. Required (ListenerFromEnv
	// returns systemd's).
	Listener *net.UnixListener
	// Peers reads a connection's peer (default peercred.NewReader).
	Peers peercred.Reader
	// CgroupRoot is the cgroup v2 root (default /sys/fs/cgroup).
	CgroupRoot string
	// Inode reads a unit cgroup directory's inode (default
	// peercred.DirInode).
	Inode peercred.InodeFunc
	// SELinuxEnabled reports whether SELinux is enabled (default: whether
	// SELinuxEnforcePath exists).
	SELinuxEnabled func() bool
	// Log receives the audit and the server's own records.
	Log logr.Logger
	// Notifier tells systemd the helper is ready (default: NOTIFY_SOCKET).
	Notifier systemd.Notifier
	// Now is the clock (default time.Now).
	Now func() time.Time
	// Version is the helper's version for IDENTIFY.
	Version string
	// SeccompFilters is the number of seccomp filters the helper runs
	// under, for IDENTIFY.
	SeccompFilters uint32
	// FirstMessageTimeout bounds the wait for a connection's request
	// (default role.FirstMessageTimeout). After the request, the verb's
	// role.Deadline bounds the connection.
	FirstMessageTimeout time.Duration
	// SummaryEvery is the audit summary period (default
	// DefaultSummaryEvery).
	SummaryEvery time.Duration
	// IdleExit, when positive, ends Serve (nil) once no connection has been
	// open for that long; only the fs role may set it (role.IdleExit).
	IdleExit time.Duration
	// MaxLifetime, when positive, ends Serve (nil) at the first moment no
	// connection is open once the server has run that long, however busy
	// it was; only the fs role may set it (role.MaxLifetime). It needs
	// IdleExit.
	MaxLifetime time.Duration
	// Scope configures the scope role's VM scope verbs (nil: they answer
	// NOT_IMPLEMENTED).
	Scope *ScopeOptions
	// VMM configures the vmm role's leaf and scan verbs (nil: they answer
	// NOT_IMPLEMENTED).
	VMM *VMMOptions

	// idleChecked, in tests, runs each time the idle timer fires, with
	// whether the server is exiting.
	idleChecked func(exiting bool)
	// hold, in tests, runs while a data verb holds its connection slot.
	hold func(role.Verb)
	// accepted and released, in tests, run when a connection takes and
	// gives back its slot in the connection budget.
	accepted, released func()
	// isFUSE, in tests, replaces the check of a received descriptor's file
	// system; closedFD runs after the closer closed one.
	isFUSE   func(fd int) bool
	closedFD func(fd int)
	// fs, in tests, replaces the filesystem role's system calls.
	fs *fsOps
	// beforeEncode, in tests, changes a response before it is encoded.
	beforeEncode func(*pb.Response)
	// drainMax, in tests, replaces role.DrainMax.
	drainMax time.Duration
	// vmmBackend, in tests, replaces the vmm backend built from VMM.
	vmmBackend *vmmBackend
}

// Server is a running helper server.
type Server struct {
	o       Options
	auditor *Auditor
	limiter *Limiter
	digest  []byte

	// closeQ feeds the closer of descriptors whose close may block.
	closeQ chan int
	// activity wakes the idle watch on every accept and release.
	activity chan struct{}

	mu     sync.Mutex
	active int
	data   int
	wg     sync.WaitGroup

	// scope and vmm serve the VM scope and leaf verbs of their roles.
	scope *scopeBackend
	vmm   *vmmBackend
	// restart is set when the vmm role drained after a change of its
	// binary or launcher: Serve then returns ErrRestart.
	restart atomic.Bool
}

// New checks the options and returns a server.
func New(o Options) (*Server, error) {
	switch {
	case o.Role == role.Unknown:
		return nil, errors.New("helper server: no role")
	case o.Config == nil:
		return nil, errors.New("helper server: no configuration")
	case o.Listener == nil:
		return nil, errors.New("helper server: no listener")
	}
	if o.CgroupRoot == "" {
		o.CgroupRoot = peercred.DefaultCgroup
	}
	if o.Peers == nil {
		o.Peers = peercred.NewReader(peercred.Options{Cgroup: o.CgroupRoot})
	}
	if o.Inode == nil {
		o.Inode = peercred.DirInode
	}
	if o.SELinuxEnabled == nil {
		o.SELinuxEnabled = func() bool { _, err := os.Stat(SELinuxEnforcePath); return err == nil }
	}
	if o.Notifier == nil {
		o.Notifier = systemd.NewNotifier()
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.FirstMessageTimeout <= 0 {
		o.FirstMessageTimeout = role.FirstMessageTimeout
	}
	if o.SummaryEvery <= 0 {
		o.SummaryEvery = DefaultSummaryEvery
	}
	if o.isFUSE == nil {
		o.isFUSE = onFUSE
	}
	if err := checkIdleExit(o.Role, o.IdleExit+o.MaxLifetime); err != nil {
		return nil, err
	}
	s := &Server{
		o: o, auditor: NewAuditor(o.Log, o.Role, o.Now), limiter: NewLimiter(o.Now), digest: o.Config.Digest(),
		closeQ: make(chan int, closeQueue), activity: make(chan struct{}, 1),
	}
	s.initVM()
	return s, nil
}

// Serve runs the helper until ctx ends; it returns nil after ctx ends and
// an error when the listener fails. It waits for every connection it
// started.
func (s *Server) Serve(ctx context.Context) error {
	ln := s.o.Listener
	stop := context.AfterFunc(ctx, func() { _ = ln.Close() })
	defer stop()
	// The closer runs outside the wait group: a close blocked on a FUSE
	// file cannot be cancelled. It ends when closeQ is closed below, once
	// every connection is done; a close still blocked then ends with the
	// file system's answer or the process.
	go s.closer()
	defer close(s.closeQ)
	sumCtx, sumStop := context.WithCancel(ctx)
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.auditor.Run(sumCtx, s.o.SummaryEvery)
	}()
	defer func() {
		sumStop()
		s.wg.Wait()
	}()
	if s.o.IdleExit > 0 {
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			s.idleWatch(sumCtx, ln)
		}()
	}
	if s.vmm != nil {
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			s.drainWatch(sumCtx, ln)
		}()
	}
	if s.o.Config.Agent.SELinuxLabel == "" && s.o.SELinuxEnabled() {
		s.o.Log.Info("SELinux is enabled but the configuration names no agent label: the peer label is not checked", "role", s.o.Role.String())
	}
	if err := s.o.Notifier.Notify(systemd.NotifyReady); err != nil {
		s.o.Log.Error(err, "cannot notify systemd")
	}
	s.o.Log.Info("host helper serving", "role", s.o.Role.String(), "verbs", len(role.VerbsOf(s.o.Role)))
	backoff := minAcceptBackoff
	for {
		c, err := ln.AcceptUnix()
		if err != nil {
			if s.restart.Load() {
				return ErrRestart
			}
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return nil
			}
			if !temporaryAcceptError(err) {
				return fmt.Errorf("helper server: accept: %w", err)
			}
			// Out of descriptors or memory, or an aborted connection:
			// back off and keep serving rather than exit.
			s.o.Log.Error(err, "accept failed; retrying", "role", s.o.Role.String(), "backoff", backoff.String())
			if !waitBackoff(ctx, backoff) {
				return nil
			}
			backoff = min(2*backoff, maxAcceptBackoff)
			continue
		}
		backoff = minAcceptBackoff
		s.mu.Lock()
		if s.active >= role.MaxConnections && !guard.Off(guard.HelperConnectionBudget) {
			s.mu.Unlock()
			s.refuseOverBudget(c)
			continue
		}
		s.active++
		s.mu.Unlock()
		s.touch()
		if s.o.accepted != nil {
			s.o.accepted()
		}
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			defer func() {
				s.mu.Lock()
				s.active--
				s.mu.Unlock()
				s.touch()
				if s.o.released != nil {
					s.o.released()
				}
			}()
			s.handle(c)
		}()
	}
}

// closeQueue bounds the descriptors waiting for the closer.
const closeQueue = 64

// fuseSuperMagic is the f_type of a FUSE file system.
const fuseSuperMagic = 0x65735546

// onFUSE reports whether fd is on a FUSE file system (or cannot be told),
// whose close sends a FLUSH that only the file system daemon answers.
func onFUSE(fd int) bool {
	var st unix.Statfs_t
	if err := unix.Fstatfs(fd, &st); err != nil {
		return true
	}
	return st.Type == fuseSuperMagic
}

// closeFDs closes received descriptors without letting one wedge the
// connection: a descriptor on FUSE (or of an unknown file system) goes to
// the closer goroutine; the others are closed here. A full queue (the
// closer is itself blocked) leaves no choice but closing here. The closer
// therefore bounds, but does not remove, the wedge: one blocked close plus
// closeQueue queued descriptors are absorbed, and the next one blocks this
// connection's goroutine. Verbs that accept descriptors must also cap them
// per peer.
func (s *Server) closeFDs(fds []int) {
	for _, fd := range fds {
		if !s.o.isFUSE(fd) {
			_ = unix.Close(fd)
			continue
		}
		select {
		case s.closeQ <- fd:
		default:
			_ = unix.Close(fd)
		}
	}
}

// closer closes the descriptors of closeQ until it is closed.
func (s *Server) closer() {
	for fd := range s.closeQ {
		_ = unix.Close(fd)
		if s.o.closedFD != nil {
			s.o.closedFD(fd)
		}
	}
}

// Accept retry backoff.
const (
	minAcceptBackoff = 5 * time.Millisecond
	maxAcceptBackoff = time.Second
)

// temporaryAcceptError reports an accept failure the helper outlives: a
// descriptor, buffer or memory shortage, an aborted connection or an
// interrupted call. Anything else ends Serve (and systemd restarts the
// helper).
func temporaryAcceptError(err error) bool {
	for _, e := range []error{unix.EMFILE, unix.ENFILE, unix.ENOBUFS, unix.ENOMEM, unix.ECONNABORTED, unix.EINTR, unix.EAGAIN} {
		if errors.Is(err, e) {
			return true
		}
	}
	return false
}

// waitBackoff waits d, or until ctx ends (false).
func waitBackoff(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// refuseOverBudget answers BUSY to a connection over the connection budget
// and closes it, without reading it, so the accept loop never blocks on
// it. It is counted, not logged. A client whose request is already queued
// may read a connection reset instead of the BUSY answer (closing a socket
// with unread data resets its peer); the agent's client treats both as the
// helper being unavailable.
func (s *Server) refuseOverBudget(c *net.UnixConn) {
	defer func() { _ = c.Close() }()
	s.auditor.RateLimited(role.VerbNone)
	_ = c.SetWriteDeadline(time.Now().Add(busyWriteTimeout)) // I/O deadlines run on the wall clock
	if b, err := wire.EncodeResponse(&pb.Response{Status: pb.Status_BUSY, Reason: role.ReasonLanesFull}); err == nil {
		_ = wire.Send(c, b, nil)
	}
}

// exchange is one connection's state.
type exchange struct {
	c     *net.UnixConn
	start time.Time
	rec   Record
	req   *pb.Request
	fds   []int
	verb  role.Verb
	// dispatched: the request reached its verb's handler.
	dispatched bool
	// respFDs travel with the answer (SPAWN's pidfd); handle closes them
	// once it is sent.
	respFDs []int
	// accepted is the wall-clock time of the accept.
	accepted time.Time
}

// handle serves one connection.
func (s *Server) handle(c *net.UnixConn) {
	x := &exchange{c: c, start: s.o.Now()}
	defer func() {
		s.closeFDs(x.fds)
		_ = c.Close()
	}()
	// I/O deadlines run on the wall clock. A peer gets a short wait for its
	// request; the verb's own deadline applies once it is known.
	x.accepted = time.Now()
	_ = c.SetDeadline(x.accepted.Add(s.o.FirstMessageTimeout))
	status, reason, resp := s.serve(x)
	// No verb keeps a received descriptor (SPAWN's child holds its own
	// copies): all are closed before the answer, so a peer that has the
	// answer knows the helper holds none of them.
	s.closeFDs(x.fds)
	x.fds = nil
	if status == pb.Status_BUSY && reason == role.ReasonRateLimited {
		s.auditor.RateLimited(x.verb)
		b, _, _ := s.encode(x, status, reason, nil)
		s.send(x, b)
		return
	}
	// The answer is encoded first, so that the record carries what the peer
	// gets; the record is written before the answer leaves.
	b, status, reason := s.encode(x, status, reason, resp)
	x.rec.Verb, x.rec.Status, x.rec.Reason, x.rec.Dispatched = x.verb, status, reason, x.dispatched
	x.rec.Duration = s.o.Now().Sub(x.start)
	s.auditor.Record(x.rec)
	// Descriptors leave only with the answer they belong to.
	fds := x.respFDs
	if status != pb.Status_OK {
		fds = nil
	}
	s.sendFDs(x, b, fds)
	wire.CloseFDs(x.respFDs)
	x.respFDs = nil
}

// encode encodes the response. A response that cannot be encoded (too
// large, or holding invalid UTF-8) is replaced by a fixed INTERNAL answer,
// whose status and reason it returns, so the peer always gets an answer and
// the audit the true outcome.
func (s *Server) encode(x *exchange, status pb.Status, reason string, resp *pb.Response) ([]byte, pb.Status, string) {
	if resp == nil {
		resp = &pb.Response{}
	}
	resp.Status, resp.Reason = status, reason
	if x.req != nil {
		resp.RequestId = x.req.GetRequestId()
	}
	if s.o.beforeEncode != nil {
		s.o.beforeEncode(resp)
	}
	b, err := wire.EncodeResponse(resp)
	if err == nil {
		return b, status, reason
	}
	s.o.Log.Error(err, "cannot encode a response; answering INTERNAL", "verb", x.verb.String(), "status", status.String())
	if guard.Off(guard.HelperEncodeFallback) {
		return nil, status, reason
	}
	fixed := &pb.Response{RequestId: resp.GetRequestId(), Status: pb.Status_INTERNAL, Reason: role.ReasonInternal}
	if b, err = wire.EncodeResponse(fixed); err != nil {
		return nil, pb.Status_INTERNAL, role.ReasonInternal
	}
	return b, pb.Status_INTERNAL, role.ReasonInternal
}

// send writes an encoded response (nothing for nil).
func (s *Server) send(x *exchange, b []byte) { s.sendFDs(x, b, nil) }

// sendFDs writes an encoded response with descriptors.
func (s *Server) sendFDs(x *exchange, b []byte, fds []int) {
	if b == nil {
		return
	}
	// The answer gets its own short write deadline: the request's deadline
	// may be what ended the exchange (a peer that sent nothing in time).
	_ = x.c.SetWriteDeadline(time.Now().Add(busyWriteTimeout))
	if err := wire.Send(x.c, b, fds); err != nil {
		s.o.Log.V(1).Info("cannot send a response", "verb", x.verb.String(), "error", err.Error())
	}
}

// serve runs the checks in order and answers; it returns the response's
// status, reason and body.
func (s *Server) serve(x *exchange) (pb.Status, string, *pb.Response) {
	cfg := s.o.Config
	// The peer is read first, and the one bounded message is received
	// (not decoded) whatever the peer, so that a refusal reaches the peer
	// instead of a reset of a connection closed with its request unread.
	peer, perr := s.o.Peers.Peer(x.c)
	// A failed read may still carry the credentials, for the record.
	if peer != nil {
		x.rec.PeerUID, x.rec.PeerPID, x.rec.StartTime = peer.UID, peer.PID, peer.StartTime
		x.rec.CgroupID, x.rec.CgroupPath, x.rec.Label, x.rec.Method = peer.CgroupID, peer.CgroupPath, peer.Label, peer.Method.String()
	}
	msg, fds, rerr := wire.RecvClosing(x.c, wire.MaxRequest, role.MaxFDs(s.o.Role), s.closeFDs)
	x.fds = fds
	// Peer, uid and label: before any byte of the request is decoded.
	if perr != nil {
		return pb.Status_PEER_REFUSED, role.ReasonPeerUnreadable, nil
	}
	if peer.UID != cfg.Agent.UID && !guard.Off(guard.HelperPeerUID) {
		return pb.Status_PEER_REFUSED, role.ReasonUID, nil
	}
	// A configured label is always checked: a host whose security module
	// cannot show it is refused, never trusted.
	if cfg.Agent.SELinuxLabel != "" && peer.Label != cfg.Agent.SELinuxLabel && !guard.Off(guard.HelperPeerLabel) {
		return pb.Status_PEER_REFUSED, role.ReasonLabel, nil
	}
	// Then the request, strictly decoded.
	if rerr != nil {
		return pb.Status_BAD_REQUEST, role.ReasonDecode, nil
	}
	req, err := wire.DecodeRequest(msg)
	if err != nil {
		return pb.Status_BAD_REQUEST, role.ReasonDecode, nil
	}
	x.req = req
	x.rec.RequestID, x.rec.OpID = req.GetRequestId(), req.GetOpId()
	x.verb = role.VerbOf(req)
	_ = x.c.SetDeadline(x.accepted.Add(role.Deadline(x.verb)))

	// The peer's unit must be one of the verb's expected units.
	if !guard.Off(guard.HelperPeerUnit) {
		units := role.ExpectedUnits(x.verb, cfg.Agent.Units)
		if _, err := peercred.MatchUnit(peer, s.o.CgroupRoot, units, s.o.Inode); err != nil {
			return pb.Status_PEER_REFUSED, role.ReasonUnit, nil
		}
	}
	// The role, after the decode and before any validation or action.
	if !role.Serves(s.o.Role, x.verb) && !guard.Off(guard.HelperVerbRole) {
		return pb.Status_VERB_NOT_IN_ROLE, role.ReasonVerbNotInRole, nil
	}
	// File descriptors travel with SPAWN only; any others are closed
	// (handle closes x.fds on every path) and the request refused.
	if len(x.fds) > 0 && x.verb != role.VerbSpawn && !guard.Off(guard.HelperFDOnlySpawn) {
		s.closeFDs(x.fds)
		x.fds = nil
		return pb.Status_BAD_REQUEST, role.ReasonUnexpectedFDs, nil
	}
	// The control lane: data verbs never take the connections kept for
	// the control verbs.
	if !role.ControlLane(x.verb) {
		s.mu.Lock()
		if s.data >= role.MaxDataConnections && !guard.Off(guard.HelperControlLane) {
			s.mu.Unlock()
			return pb.Status_BUSY, role.ReasonControlReserved, nil
		}
		s.data++
		s.mu.Unlock()
		defer func() {
			s.mu.Lock()
			s.data--
			s.mu.Unlock()
		}()
	}
	if !s.limiter.Allow(x.verb) {
		return pb.Status_BUSY, role.ReasonRateLimited, nil
	}
	if s.o.hold != nil && !role.ControlLane(x.verb) {
		s.o.hold(x.verb)
	}
	return s.dispatch(x)
}

// dispatch answers a checked request.
func (s *Server) dispatch(x *exchange) (pb.Status, string, *pb.Response) {
	x.dispatched = true
	switch x.verb {
	case role.VerbIdentify:
		id := &pb.Identity{
			ProtocolVersion:   uint32(wire.ProtocolVersion),
			Role:              s.o.Role.String(),
			HelperVersion:     s.o.Version,
			OwnSeccompFilters: s.o.SeccompFilters,
			ConfigDigest:      s.digest,
		}
		// The vmm role names the launcher digest it pins.
		if s.vmm != nil {
			id.LauncherSha256 = s.vmm.o.LauncherSHA256
		}
		return pb.Status_OK, role.ReasonNone, &pb.Response{Result: &pb.Response_Identity{Identity: id}}
	}
	if isFSVerb(x.verb) {
		return s.dispatchFS(x)
	}
	if status, reason, resp, ok := s.dispatchVM(x); ok {
		return status, reason, resp
	}
	// Every other verb of the role is reserved: a later version serves it.
	return pb.Status_NOT_IMPLEMENTED, role.ReasonNotImplemented, nil
}

// ListenerFromEnv returns the one SOCK_SEQPACKET listening socket systemd
// passed (LISTEN_PID, LISTEN_FDS) and clears the variables. Anything else
// (no socket, more than one, another type) is an error: the helper then
// exits with status 2.
func ListenerFromEnv() (*net.UnixListener, error) {
	l, err := listenerFrom(os.Getenv, os.Getpid(), listenFDStart)
	for _, k := range []string{envListenPID, envListenFDs, envListenFDNames} {
		_ = os.Unsetenv(k)
	}
	return l, err
}

// listenerFrom is ListenerFromEnv over the given environment, pid and first
// descriptor.
func listenerFrom(getenv func(string) string, pid, fd int) (*net.UnixListener, error) {
	if getenv(envListenPID) != strconv.Itoa(pid) {
		return nil, errors.New("socket activation: LISTEN_PID does not name this process")
	}
	if getenv(envListenFDs) != "1" {
		return nil, fmt.Errorf("socket activation: LISTEN_FDS=%q, want exactly one socket", getenv(envListenFDs))
	}
	for opt, want := range map[int]int{unix.SO_TYPE: unix.SOCK_SEQPACKET, unix.SO_DOMAIN: unix.AF_UNIX, unix.SO_ACCEPTCONN: 1} {
		got, err := unix.GetsockoptInt(fd, unix.SOL_SOCKET, opt)
		if err != nil {
			return nil, fmt.Errorf("socket activation: descriptor %d: %w", fd, err)
		}
		if got != want {
			return nil, fmt.Errorf("socket activation: descriptor %d is not a listening AF_UNIX SOCK_SEQPACKET socket", fd)
		}
	}
	unix.CloseOnExec(fd)
	f := os.NewFile(uintptr(fd), "listener")
	l, err := net.FileListener(f)
	_ = f.Close()
	if err != nil {
		return nil, fmt.Errorf("socket activation: %w", err)
	}
	ul, ok := l.(*net.UnixListener)
	if !ok {
		_ = l.Close()
		return nil, errors.New("socket activation: not a UNIX listener")
	}
	return ul, nil
}
