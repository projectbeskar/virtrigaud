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
	"fmt"
	"os"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// The file descriptor store protocol (sd_notify FDSTORE=1, sd_listen_fds).
const (
	listenPIDEnv     = "LISTEN_PID"
	listenFDsEnv     = "LISTEN_FDS"
	listenFDNamesEnv = "LISTEN_FDNAMES"
	// listenFDsStart is the first descriptor systemd passes.
	listenFDsStart = 3
	// maxListenFDs bounds the descriptors read from LISTEN_FDS.
	maxListenFDs = 4096
)

// Store implements a file descriptor store over the notification socket:
// it sends f to systemd with FDSTORE=1 under name (the unit must allow a
// store, FileDescriptorStoreMax=). systemd keeps its own copy, polls it and
// drops it once it reports POLLHUP or POLLERR. Without a notification
// socket it returns ErrNoFDStore.
func (n SocketNotifier) Store(name string, f *os.File) error {
	if !ValidFDName(name) {
		return fmt.Errorf("store a descriptor: %q is not a descriptor name", name)
	}
	if n.Addr == "" {
		return ErrNoFDStore
	}
	rc, err := f.SyscallConn()
	if err != nil {
		return fmt.Errorf("store descriptor %s: %w", name, err)
	}
	var serr error
	if err := rc.Control(func(fd uintptr) {
		serr = n.send("FDSTORE=1\nFDNAME="+name, unix.UnixRights(int(fd))) // #nosec G115 -- a descriptor number
	}); err != nil {
		return fmt.Errorf("store descriptor %s: %w", name, err)
	}
	if serr != nil {
		return fmt.Errorf("store descriptor %s: %w", name, serr)
	}
	return nil
}

// Remove drops every descriptor stored under name (FDSTOREREMOVE=1).
// Without a notification socket it returns ErrNoFDStore.
func (n SocketNotifier) Remove(name string) error {
	if !ValidFDName(name) {
		return fmt.Errorf("remove stored descriptors: %q is not a descriptor name", name)
	}
	if n.Addr == "" {
		return ErrNoFDStore
	}
	if err := n.send("FDSTOREREMOVE=1\nFDNAME="+name, nil); err != nil {
		return fmt.Errorf("remove stored descriptors %s: %w", name, err)
	}
	return nil
}

// send writes one notification datagram, with ancillary data oob (an
// unconnected socket: a connected datagram socket cannot carry it through
// the net package). A leading '@' names an abstract socket.
func (n SocketNotifier) send(state string, oob []byte) error {
	fd, err := unix.Socket(unix.AF_UNIX, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(fd) }()
	return unix.Sendmsg(fd, []byte(state), oob, &unix.SockaddrUnix{Name: n.Addr}, 0)
}

// ListenFDs returns the descriptors systemd passed this process
// (LISTEN_FDS, named by LISTEN_FDNAMES), each made close-on-exec, and
// unsets the three variables so that no child sees them. Variables meant
// for another process (LISTEN_PID not this one) are ignored. Call it before
// the process starts any child: until then the descriptors are inherited.
func ListenFDs() ([]NamedFD, error) {
	env := map[string]string{}
	for _, k := range []string{listenPIDEnv, listenFDsEnv, listenFDNamesEnv} {
		env[k] = os.Getenv(k)
		_ = os.Unsetenv(k)
	}
	return listenFDs(env, os.Getpid(), listenFDsStart)
}

// listenFDs reads the descriptors named by env for process pid, starting at
// descriptor base.
func listenFDs(env map[string]string, pid, base int) ([]NamedFD, error) {
	if env[listenPIDEnv] == "" && env[listenFDsEnv] == "" {
		return nil, nil
	}
	p, err := strconv.Atoi(env[listenPIDEnv])
	if err != nil || p != pid {
		return nil, nil
	}
	n, err := strconv.Atoi(env[listenFDsEnv])
	if err != nil || n < 0 || n > maxListenFDs {
		return nil, fmt.Errorf("%s=%q is not a descriptor count", listenFDsEnv, env[listenFDsEnv])
	}
	var names []string
	if s := env[listenFDNamesEnv]; s != "" {
		names = strings.Split(s, ":")
	}
	out := make([]NamedFD, 0, n)
	for i := 0; i < n; i++ {
		fd := base + i
		unix.CloseOnExec(fd)
		name := "unknown"
		if i < len(names) && ValidFDName(names[i]) {
			name = names[i]
		}
		out = append(out, NamedFD{Name: name, File: os.NewFile(uintptr(fd), name)}) // #nosec G115 -- a descriptor number
	}
	return out, nil
}
