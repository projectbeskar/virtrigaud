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

package custody

import (
	"errors"
	"fmt"
	"net"
	"syscall"

	"github.com/go-logr/logr"
)

// peerListener closes every accepted Unix connection whose peer user (from
// SO_PEERCRED, which the kernel records at connect time) is not allowed.
type peerListener struct {
	net.Listener
	allowed uint32
	log     logr.Logger
}

// newPeerListener wraps l, which must be a Unix listener.
func newPeerListener(l net.Listener, allowed uint32, log logr.Logger) (net.Listener, error) {
	if _, ok := l.(*net.UnixListener); !ok {
		return nil, errors.New("authority signer: the peer user check needs a Unix socket")
	}
	return &peerListener{Listener: l, allowed: allowed, log: log}, nil
}

// Accept returns the next connection from the allowed user.
func (p *peerListener) Accept() (net.Conn, error) {
	for {
		c, err := p.Listener.Accept()
		if err != nil {
			return nil, err
		}
		uid, err := peerUID(c)
		if err == nil && (uid == p.allowed || mutationOff(guardPeerUID)) {
			return c, nil
		}
		p.log.Info("Connection refused: not the allowed peer user", "kind", "peer_refused")
		_ = c.Close()
	}
}

// peerUID returns the user of c's peer.
func peerUID(c net.Conn) (uint32, error) {
	uc, ok := c.(*net.UnixConn)
	if !ok {
		return 0, errors.New("not a Unix connection")
	}
	raw, err := uc.SyscallConn()
	if err != nil {
		return 0, fmt.Errorf("raw connection: %w", err)
	}
	var cred *syscall.Ucred
	var credErr error
	if err := raw.Control(func(fd uintptr) {
		cred, credErr = syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
	}); err != nil {
		return 0, fmt.Errorf("raw connection control: %w", err)
	}
	if credErr != nil {
		return 0, fmt.Errorf("read the peer credentials: %w", credErr)
	}
	return cred.Uid, nil
}
