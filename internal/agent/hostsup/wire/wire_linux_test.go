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
	"bytes"
	"errors"
	"net"
	"os"
	"testing"

	"golang.org/x/sys/unix"
)

// pair returns both ends of a SOCK_SEQPACKET socket pair.
func pair(t *testing.T) (*net.UnixConn, *net.UnixConn) {
	t.Helper()
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	conn := func(fd int) *net.UnixConn {
		f := os.NewFile(uintptr(fd), "sp")
		c, err := net.FileConn(f)
		_ = f.Close()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close() })
		uc, ok := c.(*net.UnixConn)
		if !ok {
			t.Fatalf("%T is not a UNIX connection", c)
		}
		return uc
	}
	return conn(fds[0]), conn(fds[1])
}

// openFDs counts this process's open descriptors.
func openFDs(t *testing.T) int {
	t.Helper()
	e, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatal(err)
	}
	return len(e)
}

// pipes returns n pipe read ends, closed at cleanup.
func pipes(t *testing.T, n int) []int {
	t.Helper()
	var out []int
	for i := 0; i < n; i++ {
		var p [2]int
		if err := unix.Pipe2(p[:], unix.O_CLOEXEC); err != nil {
			t.Fatal(err)
		}
		out = append(out, p[0])
		w := p[1]
		t.Cleanup(func() { _ = unix.Close(p[0]); _ = unix.Close(w) })
	}
	return out
}

// TestWireRoundTrip: a message and its descriptors arrive intact, the
// descriptors close-on-exec.
func TestWireRoundTrip(t *testing.T) {
	a, b := pair(t)
	msg := []byte{ProtocolVersion, 1, 2, 3}
	if err := Send(a, msg, pipes(t, 2)); err != nil {
		t.Fatal(err)
	}
	got, fds, err := Recv(b, MaxRequest, 2)
	if err != nil {
		t.Fatal(err)
	}
	defer CloseFDs(fds)
	if !bytes.Equal(got, msg) || len(fds) != 2 {
		t.Fatalf("got %v, %d fds", got, len(fds))
	}
	for _, fd := range fds {
		flags, err := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0)
		if err != nil || flags&unix.FD_CLOEXEC == 0 {
			t.Errorf("fd %d flags %#x, %v: not close-on-exec", fd, flags, err)
		}
	}
	// No descriptors: none returned.
	if err := Send(a, msg, nil); err != nil {
		t.Fatal(err)
	}
	if _, fds, err := Recv(b, MaxRequest, 0); err != nil || len(fds) != 0 {
		t.Errorf("Recv = %v, %v", fds, err)
	}
}

// TestWireRefusesTrunc: a message longer than the bound is refused, not cut.
func TestWireRefusesTrunc(t *testing.T) {
	a, b := pair(t)
	if err := Send(a, make([]byte, 100), nil); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Recv(b, 50, 0); !errors.Is(err, ErrTruncated) {
		t.Errorf("Recv = %v, want ErrTruncated", err)
	}
}

// TestWireRefusesCtrunc: more descriptors than the control area holds is
// refused, and none of them stays open.
func TestWireRefusesCtrunc(t *testing.T) {
	a, b := pair(t)
	send := pipes(t, 12)
	before := openFDs(t)
	if err := Send(a, []byte{ProtocolVersion}, send); err != nil {
		t.Fatal(err)
	}
	if _, fds, err := Recv(b, MaxRequest, 0); !errors.Is(err, ErrControlTruncated) || fds != nil {
		t.Errorf("Recv = %v, %v, want ErrControlTruncated", fds, err)
	}
	if after := openFDs(t); after != before {
		t.Errorf("open descriptors %d -> %d", before, after)
	}
}

// TestWireRefusesCredentials: a message with SCM_CREDENTIALS is refused.
func TestWireRefusesCredentials(t *testing.T) {
	a, b := pair(t)
	raw, err := b.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	if err := raw.Control(func(fd uintptr) {
		err = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_PASSCRED, 1)
	}); err != nil {
		t.Fatal(err)
	}
	if err != nil {
		t.Fatal(err)
	}
	if err := Send(a, []byte{ProtocolVersion}, nil); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Recv(b, MaxRequest, 0); !errors.Is(err, ErrCredentials) {
		t.Errorf("Recv = %v, want ErrCredentials", err)
	}
}

// TestWireClosesFDsOnError: descriptors that arrive with a message that is
// refused (too many of them, or the message too long) are all closed.
func TestWireClosesFDsOnError(t *testing.T) {
	a, b := pair(t)
	send := pipes(t, 2)
	for _, tc := range []struct {
		name    string
		msg     []byte
		max     int
		maxFDs  int
		wantErr error
	}{
		{"too many", []byte{ProtocolVersion}, MaxRequest, 1, ErrTooManyFDs},
		{"none allowed", []byte{ProtocolVersion}, MaxRequest, 0, ErrTooManyFDs},
		{"truncated", make([]byte, 64), 8, 2, ErrTruncated},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := openFDs(t)
			if err := Send(a, tc.msg, send); err != nil {
				t.Fatal(err)
			}
			if _, fds, err := Recv(b, tc.max, tc.maxFDs); !errors.Is(err, tc.wantErr) || fds != nil {
				t.Errorf("Recv = %v, %v, want %v", fds, err, tc.wantErr)
			}
			if after := openFDs(t); after != before {
				t.Errorf("open descriptors %d -> %d", before, after)
			}
		})
	}
	// A closed peer is EOF.
	_ = a.Close()
	if _, _, err := Recv(b, MaxRequest, 0); err == nil {
		t.Error("Recv after close succeeded")
	}
}
