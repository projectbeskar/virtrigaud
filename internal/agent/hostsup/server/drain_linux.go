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
	"context"
	"errors"
	"net"
	"time"

	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/role"
)

// ErrRestart is returned by Serve when the vmm role's own binary or the
// launcher it pins changed on disk: the helper answered the SPAWN that
// noticed it, refused new slots and workloads, waited until its running
// workloads exited and their statuses were collected (at most
// role.DrainMax), and stopped accepting. The command exits with status 3;
// the unit's Restart= and the socket bring up the new binary, and the
// listening socket, which systemd holds, keeps queueing the agent's
// requests meanwhile.
var ErrRestart = errors.New("the helper's binary or launcher changed: exit for a restart")

// drainWatch waits for the vmm backend to start draining, then for its
// workloads (bounded by the drain maximum), and closes the listener for
// Serve to return ErrRestart. It ends with ctx.
func (s *Server) drainWatch(ctx context.Context, ln *net.UnixListener) {
	select {
	case <-ctx.Done():
		return
	case <-s.vmm.drain:
	}
	limit := s.o.drainMax
	if limit <= 0 {
		limit = role.DrainMax
	}
	s.o.Log.Info("the helper's binary or launcher changed: draining for a restart", "role", s.o.Role.String(), "max", limit.String())
	t := time.NewTimer(limit)
	defer t.Stop()
	for !s.vmm.slots.idle() {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.o.Log.Info("drain deadline passed with workloads running or uncollected", "role", s.o.Role.String())
			s.restart.Store(true)
			_ = ln.Close()
			return
		case <-s.vmm.slots.changed:
		}
	}
	s.restart.Store(true)
	_ = ln.Close()
}
