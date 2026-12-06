//go:build linux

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

package wire

import (
	"errors"
	"fmt"
	"io"
	"net"

	"golang.org/x/sys/unix"
)

// Framing errors.
var (
	// ErrTruncated: the message did not fit (MSG_TRUNC).
	ErrTruncated = errors.New("message truncated")
	// ErrControlTruncated: the control data did not fit (MSG_CTRUNC).
	ErrControlTruncated = errors.New("control data truncated")
	// ErrCredentials: the message carried SCM_CREDENTIALS.
	ErrCredentials = errors.New("credentials in a message")
	// ErrControl: the message carried control data other than SCM_RIGHTS.
	ErrControl = errors.New("unexpected control message")
	// ErrTooManyFDs: more file descriptors than allowed.
	ErrTooManyFDs = errors.New("too many file descriptors")
)

// Send writes msg as one SOCK_SEQPACKET message, with fds as SCM_RIGHTS
// when there are any. The caller keeps ownership of fds.
func Send(c *net.UnixConn, msg []byte, fds []int) error {
	if c == nil {
		return errors.New("send: no connection")
	}
	var oob []byte
	if len(fds) > 0 {
		oob = unix.UnixRights(fds...)
	}
	n, oobn, err := c.WriteMsgUnix(msg, oob, nil)
	if err != nil {
		return fmt.Errorf("send: %w", err)
	}
	if n != len(msg) || oobn != len(oob) {
		return fmt.Errorf("send: short write (%d of %d bytes)", n, len(msg))
	}
	return nil
}

// Recv reads one SOCK_SEQPACKET message of at most max bytes and at most
// maxFDs file descriptors, received close-on-exec (MSG_CMSG_CLOEXEC). A
// truncated message or control area, SCM_CREDENTIALS, any other control
// message, or too many descriptors is an error. On any error every received
// descriptor is closed, so the caller never owns one it did not accept. An
// empty read (the peer closed) is io.EOF.
func Recv(c *net.UnixConn, max, maxFDs int) ([]byte, []int, error) {
	return RecvClosing(c, max, maxFDs, CloseFDs)
}

// RecvClosing is Recv with the closer of the descriptors of a refused
// message given by the caller (a server that must not block on a close).
func RecvClosing(c *net.UnixConn, max, maxFDs int, closeFDs func([]int)) ([]byte, []int, error) {
	if c == nil {
		return nil, nil, errors.New("recv: no connection")
	}
	if max <= 0 || maxFDs < 0 {
		return nil, nil, errors.New("recv: bad bounds")
	}
	raw, err := c.SyscallConn()
	if err != nil {
		return nil, nil, fmt.Errorf("recv: %w", err)
	}
	buf := make([]byte, max)
	// Room for the allowed descriptors and for one credentials message, so
	// that a credentials message is seen and refused rather than only
	// truncating the control area.
	oob := make([]byte, unix.CmsgSpace(4*maxFDs)+unix.CmsgSpace(unix.SizeofUcred))
	var n, oobn, flags int
	var rerr error
	if err := raw.Read(func(fd uintptr) bool {
		n, oobn, flags, _, rerr = unix.Recvmsg(int(fd), buf, oob, unix.MSG_CMSG_CLOEXEC)
		return !errors.Is(rerr, unix.EAGAIN) && !errors.Is(rerr, unix.EINTR)
	}); err != nil {
		return nil, nil, fmt.Errorf("recv: %w", err)
	}
	fds, cerr := controlFDs(oob[:max0(oobn)])
	fail := func(err error) ([]byte, []int, error) {
		closeFDs(fds)
		return nil, nil, err
	}
	switch {
	case rerr != nil:
		return fail(fmt.Errorf("recv: %w", rerr))
	case flags&unix.MSG_TRUNC != 0:
		return fail(ErrTruncated)
	case flags&unix.MSG_CTRUNC != 0:
		return fail(ErrControlTruncated)
	case cerr != nil:
		return fail(cerr)
	case len(fds) > maxFDs:
		return fail(fmt.Errorf("%d descriptors: %w", len(fds), ErrTooManyFDs))
	case n == 0:
		return fail(io.EOF)
	}
	return buf[:n], fds, nil
}

// max0 is n, or 0 when negative.
func max0(n int) int {
	if n < 0 {
		return 0
	}
	return n
}

// controlFDs returns every descriptor of the SCM_RIGHTS messages in oob,
// and an error for anything else in it. The descriptors are returned even
// with an error, so that the caller can close them.
func controlFDs(oob []byte) ([]int, error) {
	if len(oob) == 0 {
		return nil, nil
	}
	msgs, err := unix.ParseSocketControlMessage(oob)
	if err != nil {
		return nil, fmt.Errorf("parse control data: %w", err)
	}
	var fds []int
	var bad error
	for i := range msgs {
		m := msgs[i]
		switch {
		case m.Header.Level == unix.SOL_SOCKET && m.Header.Type == unix.SCM_RIGHTS:
			got, err := unix.ParseUnixRights(&m)
			fds = append(fds, got...)
			if err != nil && bad == nil {
				bad = fmt.Errorf("parse rights: %w", err)
			}
		case m.Header.Level == unix.SOL_SOCKET && m.Header.Type == unix.SCM_CREDENTIALS:
			if bad == nil {
				bad = ErrCredentials
			}
		default:
			if bad == nil {
				bad = ErrControl
			}
		}
	}
	return fds, bad
}

// CloseFDs closes every descriptor of fds.
func CloseFDs(fds []int) {
	for _, fd := range fds {
		_ = unix.Close(fd)
	}
}
