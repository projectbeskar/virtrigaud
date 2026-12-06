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

package peercred

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// soPeerPidfd is SO_PEERPIDFD (Linux 6.5) in the generic socket option
// numbering used by amd64 and arm64; other architectures number it
// differently and fall back to no pidfd.
const soPeerPidfd = 77

// maxProcFile bounds a read of a /proc file.
const maxProcFile = 64 << 10

// errNoPidfdInfo says the kernel has no PIDFD_GET_INFO with a cgroup id.
var errNoPidfdInfo = errors.New("no pidfd cgroup id")

// sysOps are the system calls a Reader makes, replaceable in tests.
type sysOps struct {
	// ucred reads SO_PEERCRED.
	ucred func(fd int) (*unix.Ucred, error)
	// peerPidfd returns a pidfd of the peer, or -1 with no error when the
	// kernel or the architecture offers none; any other failure is an
	// error.
	peerPidfd func(fd int) (int, error)
	// pidfdCgroup returns the pid and cgroup id a pidfd names, or
	// errNoPidfdInfo when the kernel cannot tell.
	pidfdCgroup func(pidfd int) (pid int32, cgroupID uint64, err error)
	// pidfdPID returns the pid a pidfd names now, or -1.
	pidfdPID func(pidfd int) int
	// peerSec reads SO_PEERSEC; "" when no security module labels sockets.
	peerSec func(fd int) (string, error)
	// readFile reads a small file.
	readFile func(path string) ([]byte, error)
	// closeFD closes a descriptor.
	closeFD func(fd int)
}

// defaultSys are the real system calls.
func defaultSys(proc string) sysOps {
	return sysOps{
		ucred: func(fd int) (*unix.Ucred, error) {
			return unix.GetsockoptUcred(fd, unix.SOL_SOCKET, unix.SO_PEERCRED)
		},
		peerPidfd:   PeerPidfd,
		pidfdCgroup: pidfdCgroup,
		pidfdPID:    func(pidfd int) int { return PidfdPID(pidfd, proc) },
		peerSec:     peerSec,
		readFile:    readSmall,
		closeFD:     func(fd int) { _ = unix.Close(fd) },
	}
}

// SysReader reads peers through the kernel.
type SysReader struct {
	o   Options
	sys sysOps
}

// NewReader returns a Reader over the host's /proc and cgroup file system.
func NewReader(o Options) *SysReader {
	o = o.withDefaults()
	return &SysReader{o: o, sys: defaultSys(o.Proc)}
}

// Peer implements Reader. On an error after the credentials were read, the
// returned Peer carries them (UID, GID, PID), for the audit record only.
func (r *SysReader) Peer(c *net.UnixConn) (*Peer, error) {
	if c == nil {
		return nil, errors.New("read peer: no connection")
	}
	raw, err := c.SyscallConn()
	if err != nil {
		return nil, fmt.Errorf("read peer: %w", err)
	}
	var (
		cred             *unix.Ucred
		cerr, lerr, perr error
		label            string
		pidfd            = -1
		controlError     error
	)
	controlError = raw.Control(func(fd uintptr) {
		cred, cerr = r.sys.ucred(int(fd))
		if cerr != nil {
			return
		}
		pidfd, perr = r.sys.peerPidfd(int(fd))
		label, lerr = r.sys.peerSec(int(fd))
	})
	if pidfd >= 0 {
		defer r.sys.closeFD(pidfd)
	}
	switch {
	case controlError != nil:
		return nil, fmt.Errorf("read peer: %w", controlError)
	case cerr != nil:
		return nil, fmt.Errorf("read peer credentials: %w", cerr)
	}
	p := &Peer{UID: cred.Uid, GID: cred.Gid, PID: cred.Pid, Label: label}
	switch {
	case perr != nil:
		// A failure that is not "no pidfd on this kernel" must not
		// downgrade the read to the weakest method.
		return p, fmt.Errorf("read peer pidfd: %w", perr)
	case lerr != nil:
		return p, fmt.Errorf("read peer label: %w", lerr)
	case cred.Pid <= 0:
		return p, errors.New("read peer: no peer process")
	}
	if pidfd >= 0 {
		pid, cg, err := r.sys.pidfdCgroup(pidfd)
		switch {
		case err == nil:
			p.Method = MethodPidfdInfo
			p.CgroupID = cg
			p.PIDVerified = pid == cred.Pid && cg != 0
			// The start time is for the audit record only on this path
			// (the process may be invisible under ProtectProc=invisible),
			// and is kept only when the pidfd still names the pid after
			// the read, so that it never belongs to a reused pid.
			if b, err := r.sys.readFile(r.procPath(cred.Pid, "stat")); err == nil {
				if st, err := ParseStartTime(b); err == nil && r.sys.pidfdPID(pidfd) == int(cred.Pid) {
					p.StartTime = st
				}
			}
			return p, nil
		case !errors.Is(err, errNoPidfdInfo):
			return p, fmt.Errorf("read peer pidfd: %w", err)
		}
		// The kernel has a pidfd but no cgroup id in it: /proc, held by
		// the pidfd.
		p.Method = MethodPidfdProc
		if err := r.readProc(p, cred.Uid); err != nil {
			return p, err
		}
		p.PIDVerified = r.sys.pidfdPID(pidfd) == int(cred.Pid)
		return p, nil
	}
	// No pidfd: /proc, bracketed by the start time.
	p.Method = MethodPidProc
	before, err := r.startTime(cred.Pid)
	if err != nil {
		return p, err
	}
	if err := r.readProc(p, cred.Uid); err != nil {
		return p, err
	}
	after, err := r.startTime(cred.Pid)
	if err != nil {
		return p, err
	}
	p.PIDVerified = before == after
	return p, nil
}

// procPath is a file of a process under /proc.
func (r *SysReader) procPath(pid int32, name string) string {
	return filepath.Join(r.o.Proc, strconv.Itoa(int(pid)), name)
}

// startTime reads a process's start time.
func (r *SysReader) startTime(pid int32) (uint64, error) {
	b, err := r.sys.readFile(r.procPath(pid, "stat"))
	if err != nil {
		return 0, fmt.Errorf("read peer start time: %w", err)
	}
	v, err := ParseStartTime(b)
	if err != nil {
		return 0, fmt.Errorf("read peer start time: %w", err)
	}
	return v, nil
}

// checkStatus reads /proc/<pid>/status and requires Tgid == pid (a process,
// not a thread id, which /proc also resolves) and all four uids (real,
// effective, saved set, file system) equal to the connecting uid. The
// connection carries the effective uid; requiring all four refuses a
// process that changed identity part way.
func (r *SysReader) checkStatus(pid int32, uid uint32) error {
	b, err := r.sys.readFile(r.procPath(pid, "status"))
	if err != nil {
		return fmt.Errorf("read peer status: %w", err)
	}
	tgid, uids, err := ParseStatusIDs(b)
	if err != nil {
		return fmt.Errorf("read peer status: %w", err)
	}
	if tgid != int64(pid) {
		return fmt.Errorf("read peer status: pid %d is a thread of %d", pid, tgid)
	}
	for _, u := range uids {
		if u != uid {
			return fmt.Errorf("read peer status: uids %v, the connection's is %d", uids, uid)
		}
	}
	return nil
}

// readProc fills the start time and the cgroup path of p from /proc, after
// checking that the pid is a process (not a thread of another one) whose
// uids are all the connecting uid.
func (r *SysReader) readProc(p *Peer, uid uint32) error {
	if err := r.checkStatus(p.PID, uid); err != nil {
		return err
	}
	st, err := r.startTime(p.PID)
	if err != nil {
		return err
	}
	p.StartTime = st
	b, err := r.sys.readFile(r.procPath(p.PID, "cgroup"))
	if err != nil {
		return fmt.Errorf("read peer cgroup: %w", err)
	}
	path, err := ParseCgroupV2(b)
	if err != nil {
		return fmt.Errorf("read peer cgroup: %w", err)
	}
	p.CgroupPath = path
	return nil
}

// readSmall reads a file of at most maxProcFile bytes.
func readSmall(path string) ([]byte, error) {
	f, err := os.Open(path) // #nosec G304 -- a /proc path built from a pid
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	b := make([]byte, maxProcFile+1)
	n, err := f.Read(b)
	if err != nil {
		return nil, err
	}
	if n > maxProcFile {
		return nil, fmt.Errorf("%s is larger than %d bytes", path, maxProcFile)
	}
	return b[:n], nil
}

// PeerPidfd returns a pidfd of a socket's peer process (SO_PEERPIDFD). It
// returns -1 and no error when the architecture numbers the option
// differently or the kernel does not know it (ENOPROTOOPT); any other
// failure is an error, never a silent "no pidfd".
func PeerPidfd(fd int) (int, error) {
	if runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64" {
		return -1, nil
	}
	return pidfdFromSockopt(unix.GetsockoptInt(fd, unix.SOL_SOCKET, soPeerPidfd))
}

// pidfdFromSockopt maps the result of the SO_PEERPIDFD getsockopt.
func pidfdFromSockopt(pidfd int, err error) (int, error) {
	switch {
	case errors.Is(err, unix.ENOPROTOOPT):
		return -1, nil
	case err != nil:
		return -1, fmt.Errorf("SO_PEERPIDFD: %w", err)
	case pidfd < 0:
		return -1, fmt.Errorf("SO_PEERPIDFD returned %d", pidfd)
	}
	return pidfd, nil
}

// PidfdPID returns the pid a pidfd names now (its fdinfo "Pid:" line), or -1
// when the process has exited or the line cannot be read. proc is the proc
// file system root.
func PidfdPID(pidfd int, proc string) int {
	b, err := readSmall(filepath.Join(proc, "self", "fdinfo", strconv.Itoa(pidfd)))
	if err != nil {
		return -1
	}
	for _, line := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(line, "Pid:"); ok {
			n, err := strconv.Atoi(strings.TrimSpace(v))
			if err != nil {
				return -1
			}
			return n
		}
	}
	return -1
}

// pidfdCgroup asks the kernel for the pid and the cgroup id of a pidfd
// (PIDFD_GET_INFO). A kernel without the ioctl, or one that does not report
// a cgroup id, gives errNoPidfdInfo; an exited process gives an error.
func pidfdCgroup(pidfd int) (int32, uint64, error) {
	info := unix.PidfdInfo{Mask: unix.PIDFD_INFO_CGROUPID}
	if err := unix.IoctlPidfdInfo(pidfd, &info); err != nil {
		if pidfdInfoUnsupported(err) {
			return 0, 0, errNoPidfdInfo
		}
		return 0, 0, fmt.Errorf("pidfd info: %w", err)
	}
	if info.Mask&unix.PIDFD_INFO_CGROUPID == 0 {
		return 0, 0, errNoPidfdInfo
	}
	return int32(info.Pid), info.Cgroupid, nil // #nosec G115 -- a pid fits in int32
}

// pidfdInfoUnsupported reports whether a PIDFD_GET_INFO error means the
// kernel cannot answer it: ENOTTY or EOPNOTSUPP where the ioctl is unknown,
// and EINVAL on kernels that know pidfd ioctls but not this one (before
// 6.13). Such a peer falls back to /proc while its pidfd is held, which
// still verifies the pid afterwards and checks the status ids, so this is
// not a downgrade to the unpinned read. Every other error refuses the peer.
func pidfdInfoUnsupported(err error) bool {
	return errors.Is(err, unix.ENOTTY) || errors.Is(err, unix.EOPNOTSUPP) || errors.Is(err, unix.EINVAL)
}

// peerSec reads a socket's peer label; no label (ENOPROTOOPT: no security
// module labels sockets) is "".
func peerSec(fd int) (string, error) {
	s, err := unix.GetsockoptString(fd, unix.SOL_SOCKET, unix.SO_PEERSEC)
	if err != nil {
		if errors.Is(err, unix.ENOPROTOOPT) {
			return "", nil
		}
		return "", err
	}
	return strings.TrimRight(s, "\x00"), nil
}

// ServerUID returns the uid of the process at the other end of a UNIX
// socket connection (SO_PEERCRED): a client uses it to check that it reached
// the server it meant to.
func ServerUID(c *net.UnixConn) (uint32, error) {
	var uid uint32
	err := control(c, func(fd int) error {
		cred, err := unix.GetsockoptUcred(fd, unix.SOL_SOCKET, unix.SO_PEERCRED)
		if err != nil {
			return err
		}
		uid = cred.Uid
		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("read server uid: %w", err)
	}
	return uid, nil
}

// ServerLabel returns the security label of the process at the other end of
// a UNIX socket connection (SO_PEERSEC); "" when no security module labels
// sockets.
func ServerLabel(c *net.UnixConn) (string, error) {
	var label string
	err := control(c, func(fd int) error {
		var err error
		label, err = peerSec(fd)
		return err
	})
	if err != nil {
		return "", fmt.Errorf("read server label: %w", err)
	}
	return label, nil
}

// control runs f on a connection's descriptor.
func control(c *net.UnixConn, f func(fd int) error) error {
	if c == nil {
		return errors.New("no connection")
	}
	raw, err := c.SyscallConn()
	if err != nil {
		return err
	}
	var ferr error
	if err := raw.Control(func(fd uintptr) { ferr = f(int(fd)) }); err != nil {
		return err
	}
	return ferr
}

// DirInode is the InodeFunc of the host: the inode of a directory, opened
// O_PATH|O_DIRECTORY|O_NOFOLLOW; a missing one is not present.
func DirInode(path string) (uint64, bool, error) {
	fd, err := unix.Open(path, unix.O_PATH|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, syscall.ENOENT) {
			return 0, false, nil
		}
		return 0, false, fmt.Errorf("open %s: %w", path, err)
	}
	defer func() { _ = unix.Close(fd) }()
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return 0, false, fmt.Errorf("stat %s: %w", path, err)
	}
	return st.Ino, true, nil
}
