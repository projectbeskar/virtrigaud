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

// The idle exit of the fs role.
//
// The fs role's writable pool paths are bound into its mount namespace
// when it starts, so a pool mounted, or mounted again, after the start is
// not seen until the next start. Instead of tying the one helper to every
// pool's mount unit (one pool down would then stop all), the role exits
// once no connection has been open for role.FSIdleExit, and socket
// activation starts it again, in a fresh namespace, on the next request.
//
// The exit is clean: the watch closes the helper's own copy of the
// listening socket only while no connection is open, Serve stops
// accepting and waits for every connection it accepted, then returns nil
// (exit 0). systemd keeps its own copy of the socket, so a request that
// races the exit stays queued on it and re-activates the helper; one
// accepted before the close is served.
//
// The scope and vmm roles never exit when idle (role.IdleExit).

import (
	"context"
	"fmt"
	"net"
	"time"

	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/role"
	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
)

// checkIdleExit refuses an idle exit for any role but the one that may
// have it.
func checkIdleExit(r role.Role, d time.Duration) error {
	if d > 0 && role.IdleExit(r) == 0 && !guard.Off(guard.HelperIdleExitFSOnly) {
		return fmt.Errorf("helper server: the %s role never exits when idle", r)
	}
	return nil
}

// touch wakes the idle watch: a connection was accepted or released.
func (s *Server) touch() {
	select {
	case s.activity <- struct{}{}:
	default:
	}
}

// idleWatch closes the listener once no connection has been open for
// IdleExit, which ends Serve after the connections it accepted are done.
func (s *Server) idleWatch(ctx context.Context, ln *net.UnixListener) {
	t := time.NewTimer(s.o.IdleExit)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.activity:
			if !t.Stop() {
				select {
				case <-t.C:
				default:
				}
			}
			t.Reset(s.o.IdleExit)
		case <-t.C:
			s.mu.Lock()
			exiting := s.active == 0 || guard.Off(guard.HelperIdleExitNoConnection)
			s.mu.Unlock()
			if s.o.idleChecked != nil {
				s.o.idleChecked(exiting)
			}
			if exiting {
				s.o.Log.Info("host helper idle; exiting for socket activation to restart it", "role", s.o.Role.String(),
					"idle", s.o.IdleExit.String())
				_ = ln.Close()
				return
			}
			t.Reset(s.o.IdleExit)
		}
	}
}
