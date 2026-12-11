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

package systemd

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"golang.org/x/sys/unix"
)

// fakeNotifySocket is a notification socket the test reads.
func fakeNotifySocket(t *testing.T) (*net.UnixConn, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "notify")
	c, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: path, Net: "unixgram"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c, path
}

// recv reads one notification and the descriptors it carries.
func recv(t *testing.T, c *net.UnixConn) (string, []int) {
	t.Helper()
	buf, oob := make([]byte, 4096), make([]byte, unix.CmsgSpace(4*4))
	n, oobn, _, _, err := c.ReadMsgUnix(buf, oob)
	if err != nil {
		t.Fatal(err)
	}
	var fds []int
	if oobn > 0 {
		msgs, err := unix.ParseSocketControlMessage(oob[:oobn])
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range msgs {
			got, err := unix.ParseUnixRights(&m)
			if err != nil {
				t.Fatal(err)
			}
			fds = append(fds, got...)
		}
	}
	return string(buf[:n]), fds
}

// TestStoreSendsDescriptor: Store sends FDSTORE=1 with the name and the
// descriptor itself (the same open file); Remove sends FDSTOREREMOVE=1.
func TestStoreSendsDescriptor(t *testing.T) {
	c, path := fakeNotifySocket(t)
	n := SocketNotifier{Addr: path}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close(); _ = w.Close() }()
	if err := n.Store("vm-a-serial", r); err != nil {
		t.Fatal(err)
	}
	state, fds := recv(t, c)
	if state != "FDSTORE=1\nFDNAME=vm-a-serial" || len(fds) != 1 {
		t.Fatalf("notification %q with %v", state, fds)
	}
	var a, b unix.Stat_t
	if err := unix.Fstat(fds[0], &a); err != nil {
		t.Fatal(err)
	}
	if err := unix.Fstat(int(r.Fd()), &b); err != nil {
		t.Fatal(err)
	}
	_ = unix.Close(fds[0])
	if a.Ino != b.Ino || a.Mode&unix.S_IFMT != unix.S_IFIFO {
		t.Fatal("the stored descriptor is not the pipe")
	}
	if err := n.Remove("vm-a-serial"); err != nil {
		t.Fatal(err)
	}
	if state, fds := recv(t, c); state != "FDSTOREREMOVE=1\nFDNAME=vm-a-serial" || len(fds) != 0 {
		t.Fatalf("removal %q with %v", state, fds)
	}
	for _, bad := range []string{"", "a:b", "a b", string(make([]byte, 256))} {
		if n.Store(bad, r) == nil || n.Remove(bad) == nil {
			t.Errorf("name %q accepted", bad)
		}
	}
	if err := (SocketNotifier{}).Store("x", r); !errors.Is(err, ErrNoFDStore) {
		t.Errorf("no socket: %v", err)
	}
	if err := (SocketNotifier{}).Remove("x"); !errors.Is(err, ErrNoFDStore) {
		t.Errorf("no socket: %v", err)
	}
}

// TestListenFDs: the descriptors systemd passed are read with their names
// and made close-on-exec; variables for another process are ignored.
func TestListenFDs(t *testing.T) {
	// Two consecutive descriptors at a free high number stand for 3 and 4.
	const base = 900
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close(); _ = w.Close() }()
	for i, f := range []*os.File{r, w} {
		if err := unix.Dup3(int(f.Fd()), base+i, 0); err != nil {
			t.Fatal(err)
		}
	}
	pid := os.Getpid()
	got, err := listenFDs(map[string]string{listenPIDEnv: strconv.Itoa(pid), listenFDsEnv: "2",
		listenFDNamesEnv: "vm-a-serial:bad name"}, pid, base)
	if err != nil || len(got) != 2 || got[0].Name != "vm-a-serial" || got[1].Name != "unknown" {
		t.Fatalf("got %+v, %v", got, err)
	}
	for _, g := range got {
		fl, err := unix.FcntlInt(g.File.Fd(), unix.F_GETFD, 0)
		if err != nil || fl&unix.FD_CLOEXEC == 0 {
			t.Errorf("%s: not close-on-exec (%d, %v)", g.Name, fl, err)
		}
		_ = g.File.Close()
	}
	if got, err := listenFDs(map[string]string{listenPIDEnv: "1", listenFDsEnv: "2"}, pid, base); err != nil || got != nil {
		t.Errorf("another process's variables: %+v, %v", got, err)
	}
	if got, err := listenFDs(map[string]string{}, pid, base); err != nil || got != nil {
		t.Errorf("no variables: %+v, %v", got, err)
	}
	if _, err := listenFDs(map[string]string{listenPIDEnv: strconv.Itoa(pid), listenFDsEnv: "x"}, pid, base); err == nil {
		t.Error("a bad count accepted")
	}
}
