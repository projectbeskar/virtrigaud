//go:build virtrigaud_dev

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
	"net"
	"time"

	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
)

// DefaultAdminSocket is the agent's local pool administration socket.
const DefaultAdminSocket = "/run/virtrigaud-agent/admin.sock"

// Admin commands.
const (
	CmdRegister   = "register"
	CmdReregister = "reregister"
	CmdAdopt      = "adopt"
	CmdAckFault   = "ack-fault"
	CmdStatus     = "status"
	// CmdResumeGrow reopens a disk grow held for a retryable reason.
	CmdResumeGrow = "resume-grow"
)

// maxAdminMessage bounds one request or response.
const maxAdminMessage = 1 << 20

// AdminRequest is one pool administration command.
type AdminRequest struct {
	// Command is register, reregister, adopt, ack-fault, resume-grow or
	// status.
	Command string `json:"command"`
	// Name is the pool name (all commands but status and resume-grow).
	Name string `json:"name,omitempty"`
	// VMUID is the VM uid of the binding whose held grow is reopened
	// (resume-grow).
	VMUID string `json:"vmUid,omitempty"`
	// BindingID is that binding's id, 32 lower-case hex digits
	// (resume-grow).
	BindingID string `json:"bindingId,omitempty"`
	// Path is the pool path (register).
	Path string `json:"path,omitempty"`
	// ConfirmOpsLost acknowledges that open operations become lost
	// (reregister).
	ConfirmOpsLost bool `json:"iUnderstandOpsBecomeLost,omitempty"`
	// Purge acknowledges that the pool's content goes to the trash (adopt).
	Purge bool `json:"purge,omitempty"`
	// TakeOverFromHost names the other host a marker names (reregister,
	// adopt).
	TakeOverFromHost string `json:"takeOverFromHost,omitempty"`
	// ConfirmHostDown confirms that that host is down (reregister, adopt);
	// with NoMarker, that any other host that may use the pool is down.
	ConfirmHostDown bool `json:"confirmHostDown,omitempty"`
	// NoMarker acknowledges that the pool's marker is missing or invalid, so
	// no host can be read from it (reregister).
	NoMarker bool `json:"noMarker,omitempty"`
	// ReplacedDevice acknowledges that the filesystem UUID differs from the
	// record because the device or filesystem was replaced (reregister).
	ReplacedDevice bool `json:"replacedDevice,omitempty"`
}

// AdminResponse is the answer to one command.
type AdminResponse struct {
	// OK reports success.
	OK bool `json:"ok"`
	// Error is the failure, when not OK.
	Error string `json:"error,omitempty"`
	// Reason is the closed reason of a refusal.
	Reason Reason `json:"reason,omitempty"`
	// Status is the pools' status after the command.
	Status []Status `json:"status,omitempty"`
	// Adopt is the adoption report.
	Adopt *AdoptReport `json:"adopt,omitempty"`
}

// GrowResumer reopens the held grow of one binding for the resume-grow
// command: only a grow held for a retryable reason, only on a ready pool. It
// returns the binding's pool (for the audit), a detail of the outcome, and a
// *RefusedError for a refusal (a hard hold, no held grow, a pool that is not
// ready). The disk bindings provide it; the pool layer only serves and
// audits the command.
type GrowResumer func(ctx context.Context, vmUID string, bindingID []byte) (pool, detail string, err error)

// ErrNotAgent reports an admin socket served by another user than the
// agent's.
var ErrNotAgent = errors.New("pool: the admin socket is not served by the agent's user")

// CallAdmin sends one command to the agent's admin socket and returns its
// response. The agent serves only root; the caller talks only to a socket
// whose server runs as agentUID (SO_PEERCRED), so that nothing else that
// managed to bind the path receives the command.
func CallAdmin(ctx context.Context, socket string, req AdminRequest, agentUID uint32) (AdminResponse, error) {
	var d net.Dialer
	c, err := d.DialContext(ctx, "unix", socket)
	if err != nil {
		return AdminResponse{}, fmt.Errorf("connect to the agent's admin socket %s: %w", socket, err)
	}
	defer func() { _ = c.Close() }()
	if !guard.Off(guard.PoolAdminServerPeer) {
		uid, err := serverUID(c)
		if err != nil {
			return AdminResponse{}, fmt.Errorf("read the admin socket's server credentials: %w", err)
		}
		if uid != agentUID {
			return AdminResponse{}, fmt.Errorf("%w: uid %d, expected %d", ErrNotAgent, uid, agentUID)
		}
	}
	if dl, ok := ctx.Deadline(); ok {
		_ = c.SetDeadline(dl)
	} else {
		_ = c.SetDeadline(time.Now().Add(10 * time.Minute))
	}
	// A server that refuses before reading may close its side while the
	// request is still being written: its answer is read even then.
	sendErr := json.NewEncoder(c).Encode(req)
	if uc, ok := c.(*net.UnixConn); ok {
		_ = uc.CloseWrite()
	}
	var resp AdminResponse
	if err := json.NewDecoder(io.LimitReader(c, maxAdminMessage)).Decode(&resp); err != nil {
		if sendErr != nil {
			return AdminResponse{}, fmt.Errorf("send the command: %w", sendErr)
		}
		return AdminResponse{}, fmt.Errorf("read the response: %w", err)
	}
	return resp, nil
}
