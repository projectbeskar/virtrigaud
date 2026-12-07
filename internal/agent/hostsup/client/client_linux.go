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

// Package client is the per-host agent's side of the agent-helper protocol
// (development builds only). It opens one connection per call to a helper
// role's socket under /run/virtrigaud-helper, authenticates the server end
// before sending anything (its uid must be 0, and its security label the
// configured one when there is one), and maps the closed statuses to typed
// errors. The agent trusts helper answers for fencing, so an unauthenticated
// helper is refused, never used.
package client

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"time"

	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/config"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/hostsup/hostsuppb"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/role"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/wire"
	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/agent/internal/peercred"
)

// Client settings.
const (
	// DefaultDir is the helpers' socket directory (tmpfiles.d: root, group
	// the agent's, mode 0750).
	DefaultDir = "/run/virtrigaud-helper"
	// DefaultTimeout bounds one call.
	DefaultTimeout = 5 * time.Second
	// socketSuffix ends a role's socket name.
	socketSuffix = ".sock"
	// network is the socket type.
	network = "unixpacket"
)

// The start refusal reasons of an agent that cannot use its helpers.
const (
	// ReasonHelperUnauthenticated: the server end is not root, or not the
	// configured label.
	ReasonHelperUnauthenticated = "helper_unauthenticated"
	// ReasonHelperVersion: the helper speaks another protocol version, or
	// is another role.
	ReasonHelperVersion = "helper_version"
	// ReasonHelperConfig: the helper runs with another configuration.
	ReasonHelperConfig = "helper_config"
	// ReasonHelperUnavailable: the helper cannot be reached or refused the
	// call.
	ReasonHelperUnavailable = "helper_unavailable"
)

// Errors.
var (
	// ErrUnauthenticated: the server end is not a root process with the
	// configured label.
	ErrUnauthenticated = errors.New("the host helper is not authenticated")
	// ErrVersion: another protocol version or role.
	ErrVersion = errors.New("the host helper speaks another protocol version or is another role")
	// ErrConfig: another configuration digest.
	ErrConfig = errors.New("the host helper runs with another configuration")
	// ErrProtocol: a malformed or mismatched response.
	ErrProtocol = errors.New("malformed host helper response")
)

// StatusError is a helper's refusal.
type StatusError struct {
	// Status and Reason are the response's.
	Status pb.Status
	Reason string
}

// Error implements error.
func (e *StatusError) Error() string {
	return fmt.Sprintf("host helper refused: %s (%s)", e.Status, e.Reason)
}

// Reason returns the start refusal reason for an error of this package.
func Reason(err error) string {
	switch {
	case errors.Is(err, ErrUnauthenticated):
		return ReasonHelperUnauthenticated
	case errors.Is(err, ErrVersion):
		return ReasonHelperVersion
	case errors.Is(err, ErrConfig):
		return ReasonHelperConfig
	}
	return ReasonHelperUnavailable
}

// Identity is a helper's answer to IDENTIFY.
type Identity struct {
	// ProtocolVersion, Role and HelperVersion identify the helper.
	ProtocolVersion uint32
	Role            string
	HelperVersion   string
	// LauncherSHA256 is the launcher's digest (vmm role, once it has one).
	LauncherSHA256 []byte
	// SeccompFilters counts the helper's own seccomp filters.
	SeccompFilters uint32
	// ConfigDigest is the digest of the helper's configuration.
	ConfigDigest []byte
}

// Options configures a client.
type Options struct {
	// Dir is the socket directory (default DefaultDir).
	Dir string
	// Labels are the expected security labels of the roles.
	Labels config.HelperLabels
	// ExpectedDigest is the digest of the agent's own reading of the helper
	// configuration. Required for Identify.
	ExpectedDigest []byte
	// Timeout bounds one call (default DefaultTimeout).
	Timeout time.Duration
	// ServerUID and ServerLabel read the server end (default peercred).
	ServerUID   func(*net.UnixConn) (uint32, error)
	ServerLabel func(*net.UnixConn) (string, error)
}

// Client calls the host helpers.
type Client struct {
	o Options
}

// New returns a client.
func New(o Options) *Client {
	if o.Dir == "" {
		o.Dir = DefaultDir
	}
	if o.Timeout <= 0 {
		o.Timeout = DefaultTimeout
	}
	if o.ServerUID == nil {
		o.ServerUID = peercred.ServerUID
	}
	if o.ServerLabel == nil {
		o.ServerLabel = peercred.ServerLabel
	}
	return &Client{o: o}
}

// Identify asks role r who it is and checks the answer: protocol version,
// role and configuration digest.
func (c *Client) Identify(ctx context.Context, r role.Role) (*Identity, error) {
	resp, err := c.call(ctx, r, &pb.Request{Verb: &pb.Request_Identify{Identify: &pb.Identify{}}})
	if err != nil {
		return nil, err
	}
	id := resp.GetIdentity()
	if id == nil {
		return nil, fmt.Errorf("identify %s: no identity: %w", r, ErrProtocol)
	}
	out := &Identity{
		ProtocolVersion: id.GetProtocolVersion(), Role: id.GetRole(), HelperVersion: id.GetHelperVersion(),
		LauncherSHA256: id.GetLauncherSha256(), SeccompFilters: id.GetOwnSeccompFilters(), ConfigDigest: id.GetConfigDigest(),
	}
	switch {
	case out.ProtocolVersion != uint32(wire.ProtocolVersion):
		return out, fmt.Errorf("identify %s: protocol version %d: %w", r, out.ProtocolVersion, ErrVersion)
	case out.Role != r.String():
		return out, fmt.Errorf("identify %s: the helper is role %q: %w", r, out.Role, ErrVersion)
	case len(c.o.ExpectedDigest) == 0 || !bytes.Equal(out.ConfigDigest, c.o.ExpectedDigest):
		return out, fmt.Errorf("identify %s: %w", r, ErrConfig)
	}
	return out, nil
}

// call sends one request to role r on a new connection and returns an OK
// response; any other status is a *StatusError.
func (c *Client) call(ctx context.Context, r role.Role, req *pb.Request) (*pb.Response, error) {
	resp, _, err := c.callFDs(ctx, r, req, nil, 0)
	return resp, err
}

// callFDs is call with descriptors: fds travel with the request, and an OK
// response may carry up to maxFDs descriptors, which the caller owns. A
// refusal that carries any is a protocol error (they are closed).
func (c *Client) callFDs(ctx context.Context, r role.Role, req *pb.Request, fds []int, maxFDs int) (*pb.Response, []int, error) {
	if r == role.Unknown {
		return nil, nil, errors.New("host helper call: no role")
	}
	// A verb that waits on the host (a kill, a scope creation) gets the
	// helper's own bound for it.
	ctx, cancel := context.WithTimeout(ctx, max(c.o.Timeout, role.Deadline(role.VerbOf(req))))
	defer cancel()
	id := make([]byte, wire.IDLen)
	if _, err := rand.Read(id); err != nil {
		return nil, nil, fmt.Errorf("host helper call: request id: %w", err)
	}
	req.RequestId = id
	b, err := wire.EncodeRequest(req)
	if err != nil {
		return nil, nil, err
	}
	path := filepath.Join(c.o.Dir, r.String()+socketSuffix)
	var d net.Dialer
	nc, err := d.DialContext(ctx, network, path)
	if err != nil {
		return nil, nil, fmt.Errorf("host helper %s: %w", r, err)
	}
	conn, ok := nc.(*net.UnixConn)
	if !ok {
		_ = nc.Close()
		return nil, nil, fmt.Errorf("host helper %s: not a UNIX connection", r)
	}
	defer func() { _ = conn.Close() }()
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	// The server end is authenticated before anything is sent.
	if err := c.authenticate(conn, r); err != nil {
		return nil, nil, err
	}
	if err := wire.Send(conn, b, fds); err != nil {
		return nil, nil, fmt.Errorf("host helper %s: %w", r, err)
	}
	msg, got, err := wire.Recv(conn, wire.MaxResponse, maxFDs)
	if err != nil {
		return nil, nil, fmt.Errorf("host helper %s: %w", r, err)
	}
	fail := func(err error) (*pb.Response, []int, error) {
		wire.CloseFDs(got)
		return nil, nil, err
	}
	resp, err := wire.DecodeResponse(msg)
	if err != nil {
		return fail(fmt.Errorf("host helper %s: %w: %v", r, ErrProtocol, err))
	}
	if !bytes.Equal(resp.GetRequestId(), id) {
		return fail(fmt.Errorf("host helper %s: response to another request: %w", r, ErrProtocol))
	}
	if !role.ValidReason(resp.GetStatus(), resp.GetReason()) {
		return fail(fmt.Errorf("host helper %s: reason %q outside the closed set of %s: %w", r, resp.GetReason(), resp.GetStatus(), ErrProtocol))
	}
	if resp.GetStatus() != pb.Status_OK {
		if len(got) > 0 {
			return fail(fmt.Errorf("host helper %s: a refusal with descriptors: %w", r, ErrProtocol))
		}
		return nil, nil, &StatusError{Status: resp.GetStatus(), Reason: resp.GetReason()}
	}
	return resp, got, nil
}

// authenticate checks that the server end is root and, when a label is
// configured for the role, has that label.
//
// Under socket activation (Accept=no) the listening socket is systemd's, so
// SO_PEERCRED names its creator, PID 1: the uid-0 check then proves what
// the root-owned 0750 socket directory already guarantees (only root can
// place a socket there), not which process serves. SO_PEERSEC is the
// stronger check: systemd labels the socket from the service executable's
// context.
func (c *Client) authenticate(conn *net.UnixConn, r role.Role) error {
	if guard.Off(guard.ClientServerAuth) {
		return nil
	}
	uid, err := c.o.ServerUID(conn)
	if err != nil {
		return fmt.Errorf("host helper %s: %w: %v", r, ErrUnauthenticated, err)
	}
	if uid != 0 {
		return fmt.Errorf("host helper %s: the server runs as uid %d, not root: %w", r, uid, ErrUnauthenticated)
	}
	if want := c.o.Labels.LabelFor(r.String()); want != "" {
		got, err := c.o.ServerLabel(conn)
		if err != nil {
			return fmt.Errorf("host helper %s: %w: %v", r, ErrUnauthenticated, err)
		}
		if got != want {
			return fmt.Errorf("host helper %s: the server's label is not the configured one: %w", r, ErrUnauthenticated)
		}
	}
	return nil
}
