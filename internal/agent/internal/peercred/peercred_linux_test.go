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
	"net"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"golang.org/x/sys/unix"
)

const (
	testUnit  = "vrtg-agent.service"
	otherUnit = "other.service"
	testPID   = 4242
)

// socketPair returns both ends of a SOCK_SEQPACKET socket pair.
func socketPair(t *testing.T) (*net.UnixConn, *net.UnixConn) {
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

// statLine is a /proc/<pid>/stat line with the given start time and a
// command name that holds spaces and parentheses.
func statLine(start uint64) string {
	return strconv.Itoa(testPID) + " (a) (b c) S 1 1 1 0 -1 4194560 100 0 0 0 1 1 0 0 20 0 1 0 " + strconv.FormatUint(start, 10) + " 1000 10 0\n"
}

// statusFile is a /proc/<pid>/status fixture.
func statusFile(tgid int, uid uint32) string {
	return "Name:\tvrtg-agent\nTgid:\t" + strconv.Itoa(tgid) + "\nPid:\t" + strconv.Itoa(testPID) +
		"\nUid:\t" + strconv.FormatUint(uint64(uid), 10) + "\t564\t564\t564\nGid:\t564\t564\t564\t564\n"
}

// fakeProc writes a proc tree for testPID and returns its root.
func fakeProc(t *testing.T, cgroup string, start uint64) string {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, strconv.Itoa(testPID))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "stat"), []byte(statLine(start)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "status"), []byte(statusFile(testPID, 564)), 0o600); err != nil {
		t.Fatal(err)
	}
	if cgroup != "" {
		if err := os.WriteFile(filepath.Join(dir, "cgroup"), []byte("0::"+cgroup+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

// fakeCgroup makes a cgroup tree with a directory for each unit and returns
// the root and the inode of the test unit's directory.
func fakeCgroup(t *testing.T) (string, uint64) {
	t.Helper()
	root := t.TempDir()
	for _, u := range []string{testUnit, otherUnit} {
		if err := os.MkdirAll(filepath.Join(root, systemSlice, u), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	ino, present, err := DirInode(filepath.Join(root, systemSlice, testUnit))
	if err != nil || !present {
		t.Fatalf("inode: %v %v", present, err)
	}
	return root, ino
}

// fakeReader is a Reader over a fake proc tree with the given system call
// fakes; pidfd < 0 means no SO_PEERPIDFD.
func fakeReader(proc string, pidfd int, mod func(*sysOps)) *SysReader {
	s := sysOps{
		ucred:       func(int) (*unix.Ucred, error) { return &unix.Ucred{Pid: testPID, Uid: 564, Gid: 564}, nil },
		peerPidfd:   func(int) (int, error) { return pidfd, nil },
		pidfdCgroup: func(int) (int32, uint64, error) { return 0, 0, errNoPidfdInfo },
		pidfdPID:    func(int) int { return testPID },
		peerSec:     func(int) (string, error) { return "", nil },
		readFile:    readSmall,
		closeFD:     func(int) {},
	}
	if mod != nil {
		mod(&s)
	}
	return &SysReader{o: Options{Proc: proc, Cgroup: "/nonexistent"}.withDefaults(), sys: s}
}

// TestPeerUID: the real reader returns this process's credentials over a
// socket pair, with a unit read in one of the verified ways.
func TestPeerUID(t *testing.T) {
	a, b := socketPair(t)
	p, err := NewReader(Options{}).Peer(a)
	if err != nil {
		t.Fatal(err)
	}
	if p.UID != uint32(os.Getuid()) || int(p.PID) != os.Getpid() { // #nosec G115 -- test uid
		t.Errorf("peer = %+v, want uid %d pid %d", p, os.Getuid(), os.Getpid())
	}
	if !p.PIDVerified || p.Method == MethodNone {
		t.Errorf("peer not verified: %+v", p)
	}
	uid, err := ServerUID(b)
	if err != nil || uid != uint32(os.Getuid()) { // #nosec G115 -- test uid
		t.Errorf("ServerUID = %d, %v", uid, err)
	}
	if _, err := ServerLabel(b); err != nil {
		t.Errorf("ServerLabel: %v", err)
	}
}

// TestPeerUnitPidfdInfo: a peer read by its pidfd cgroup id matches the
// unit whose cgroup directory has that inode; another inode, a pid the
// pidfd does not name, or a zero id do not.
func TestPeerUnitPidfdInfo(t *testing.T) {
	a, _ := socketPair(t)
	cg, ino := fakeCgroup(t)
	for _, tc := range []struct {
		name    string
		pid     int32
		id      uint64
		units   []string
		want    string
		wantErr error
	}{
		{"match", testPID, ino, []string{otherUnit, testUnit}, testUnit, nil},
		{"other inode", testPID, ino + 100000, []string{testUnit}, "", ErrNoUnit},
		{"other unit only", testPID, ino, []string{otherUnit}, "", ErrNoUnit},
		{"pid differs", testPID + 1, ino, []string{testUnit}, "", ErrUnverified},
		{"zero id", testPID, 0, []string{testUnit}, "", ErrUnverified},
		{"missing unit directory", testPID, ino, []string{"absent.service"}, "", ErrNoUnit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := fakeReader("/nonexistent", 9, func(s *sysOps) {
				s.pidfdCgroup = func(int) (int32, uint64, error) { return tc.pid, tc.id, nil }
			})
			p, err := r.Peer(a)
			if err != nil {
				t.Fatal(err)
			}
			if p.Method != MethodPidfdInfo {
				t.Fatalf("method = %v", p.Method)
			}
			got, err := MatchUnit(p, cg, tc.units, DirInode)
			if got != tc.want || !errors.Is(err, tc.wantErr) {
				t.Errorf("MatchUnit = %q, %v; want %q, %v", got, err, tc.want, tc.wantErr)
			}
		})
	}
	// An unreadable unit directory is an error, not "another unit".
	p := &Peer{Method: MethodPidfdInfo, CgroupID: ino, PIDVerified: true}
	failing := func(string) (uint64, bool, error) { return 0, false, unix.EACCES }
	if _, err := MatchUnit(p, cg, []string{testUnit}, failing); err == nil || errors.Is(err, ErrNoUnit) {
		t.Errorf("unreadable directory: %v", err)
	}
	// A kernel error other than "no cgroup id" refuses the peer.
	r := fakeReader("/nonexistent", 9, func(s *sysOps) {
		s.pidfdCgroup = func(int) (int32, uint64, error) { return 0, 0, unix.ESRCH }
	})
	if _, err := r.Peer(a); err == nil {
		t.Error("an exited pidfd process was accepted")
	}
}

// TestPeerUnitProc: a peer read through /proc while a pidfd holds it
// matches the unit whose cgroup path equals its own, only while the pidfd
// still names the pid.
func TestPeerUnitProc(t *testing.T) {
	a, _ := socketPair(t)
	proc := fakeProc(t, UnitCgroupPath(testUnit), 777)
	p, err := fakeReader(proc, 9, nil).Peer(a)
	if err != nil {
		t.Fatal(err)
	}
	if p.Method != MethodPidfdProc || !p.PIDVerified || p.StartTime != 777 {
		t.Fatalf("peer = %+v", p)
	}
	if u, err := MatchUnit(p, "/nonexistent", []string{testUnit}, DirInode); u != testUnit || err != nil {
		t.Errorf("MatchUnit = %q, %v", u, err)
	}
	if _, err := MatchUnit(p, "/nonexistent", []string{otherUnit}, DirInode); !errors.Is(err, ErrNoUnit) {
		t.Errorf("other unit: %v", err)
	}
	// A sub-cgroup of the unit is not the unit.
	sub := fakeProc(t, UnitCgroupPath(testUnit)+"/child", 777)
	p, err = fakeReader(sub, 9, nil).Peer(a)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := MatchUnit(p, "/nonexistent", []string{testUnit}, DirInode); !errors.Is(err, ErrNoUnit) {
		t.Errorf("sub-cgroup: %v", err)
	}
	// The pidfd names another process by now: unverified.
	p, err = fakeReader(proc, 9, func(s *sysOps) { s.pidfdPID = func(int) int { return -1 } }).Peer(a)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := MatchUnit(p, "/nonexistent", []string{testUnit}, DirInode); !errors.Is(err, ErrUnverified) {
		t.Errorf("pidfd exited: %v", err)
	}
	// Without a pidfd, the start time brackets the read.
	p, err = fakeReader(proc, -1, nil).Peer(a)
	if err != nil {
		t.Fatal(err)
	}
	if p.Method != MethodPidProc || !p.PIDVerified {
		t.Fatalf("peer = %+v", p)
	}
	if u, err := MatchUnit(p, "/nonexistent", []string{testUnit}, DirInode); u != testUnit || err != nil {
		t.Errorf("MatchUnit = %q, %v", u, err)
	}
}

// TestPeerUnreadableRefused: a /proc entry that cannot be read (missing,
// hidden by ProtectProc=invisible, or malformed) is an error on both /proc
// paths, never a peer without a unit.
func TestPeerUnreadableRefused(t *testing.T) {
	a, _ := socketPair(t)
	noCgroup := fakeProc(t, "", 777)
	empty := t.TempDir()
	hidden := func(s *sysOps) { s.readFile = func(string) ([]byte, error) { return nil, unix.ENOENT } }
	for _, tc := range []struct {
		name  string
		proc  string
		pidfd int
		mod   func(*sysOps)
	}{
		{"pidfd, no cgroup file", noCgroup, 9, nil},
		{"pidfd, no process", empty, 9, nil},
		{"pidfd, hidden", noCgroup, 9, hidden},
		{"pid, no cgroup file", noCgroup, -1, nil},
		{"pid, no process", empty, -1, nil},
		{"pid, hidden", noCgroup, -1, hidden},
		{"credentials", noCgroup, -1, func(s *sysOps) {
			s.ucred = func(int) (*unix.Ucred, error) { return nil, unix.EBADF }
		}},
		{"no peer pid", noCgroup, -1, func(s *sysOps) {
			s.ucred = func(int) (*unix.Ucred, error) { return &unix.Ucred{Uid: 564}, nil }
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if p, err := fakeReader(tc.proc, tc.pidfd, tc.mod).Peer(a); err == nil {
				t.Errorf("accepted: %+v", p)
			}
		})
	}
	// Malformed cgroup files.
	for _, content := range []string{"", "1:name=systemd:/x\n", "0::/a\n0::/b\n", "0::relative\n"} {
		if _, err := ParseCgroupV2([]byte(content)); err == nil {
			t.Errorf("ParseCgroupV2(%q) accepted", content)
		}
	}
	// A peer that was never read is not a unit.
	if _, err := MatchUnit(&Peer{}, "/nonexistent", []string{testUnit}, DirInode); !errors.Is(err, ErrUnverified) {
		t.Errorf("unread peer: %v", err)
	}
	if _, err := MatchUnit(nil, "/nonexistent", []string{testUnit}, DirInode); !errors.Is(err, ErrUnverified) {
		t.Errorf("nil peer: %v", err)
	}
}

// TestPeerPidReuseRefused: without a pidfd, a start time that changes
// between the two reads (the pid was reused) leaves the peer unverified.
func TestPeerPidReuseRefused(t *testing.T) {
	a, _ := socketPair(t)
	proc := fakeProc(t, UnitCgroupPath(testUnit), 777)
	calls := 0
	r := fakeReader(proc, -1, func(s *sysOps) {
		s.readFile = func(path string) ([]byte, error) {
			if filepath.Base(path) == "stat" {
				calls++
				return []byte(statLine(uint64(776 + calls))), nil // #nosec G115 -- small test counter
			}
			return readSmall(path)
		}
	})
	p, err := r.Peer(a)
	if err != nil {
		t.Fatal(err)
	}
	if p.PIDVerified {
		t.Fatalf("pid reuse not noticed: %+v", p)
	}
	if _, err := MatchUnit(p, "/nonexistent", []string{testUnit}, DirInode); !errors.Is(err, ErrUnverified) {
		t.Errorf("MatchUnit: %v", err)
	}
}

// TestPeerLabel: the peer's label is returned as read; a failed read
// refuses the peer.
func TestPeerLabel(t *testing.T) {
	a, _ := socketPair(t)
	proc := fakeProc(t, UnitCgroupPath(testUnit), 777)
	p, err := fakeReader(proc, -1, func(s *sysOps) {
		s.peerSec = func(int) (string, error) { return "system_u:system_r:vrtg_agent_t:s0", nil }
	}).Peer(a)
	if err != nil || p.Label != "system_u:system_r:vrtg_agent_t:s0" {
		t.Errorf("label = %+v, %v", p, err)
	}
	if _, err := fakeReader(proc, -1, func(s *sysOps) {
		s.peerSec = func(int) (string, error) { return "", unix.EINVAL }
	}).Peer(a); err == nil {
		t.Error("an unreadable label was accepted")
	}
}

// TestParseStartTime reads field 22 past a command name with spaces and
// parentheses.
func TestParseStartTime(t *testing.T) {
	if v, err := ParseStartTime([]byte(statLine(123456))); err != nil || v != 123456 {
		t.Errorf("ParseStartTime = %d, %v", v, err)
	}
	for _, bad := range []string{"", "1 (x", "1 (x) S 1 2", statLine(0)} {
		if _, err := ParseStartTime([]byte(bad)); err == nil {
			t.Errorf("ParseStartTime(%q) accepted", bad)
		}
	}
}

// TestValidUnitName refuses anything but a plain service unit name.
func TestValidUnitName(t *testing.T) {
	for _, ok := range []string{"vrtg-agent.service", "x_y:z.service"} {
		if !ValidUnitName(ok) {
			t.Errorf("%q refused", ok)
		}
	}
	for _, bad := range []string{"", ".service", "a@b.service", "vrtg-agent@x.service", "a/b.service", "../x.service", "a.socket", "a b.service", "a..b.service"} {
		if ValidUnitName(bad) {
			t.Errorf("%q accepted", bad)
		}
	}
	if _, err := MatchUnit(&Peer{Method: MethodPidProc, PIDVerified: true, CgroupPath: "/x"}, "/", []string{"../etc"}, DirInode); err == nil {
		t.Error("a unit name with a path was accepted")
	}
}

// TestPeerPidfdErrorRefused: an SO_PEERPIDFD failure other than "the kernel
// has no such option" refuses the peer instead of falling back to the
// weakest /proc read; the refusal still carries the credentials for the
// audit record.
func TestPeerPidfdErrorRefused(t *testing.T) {
	a, _ := socketPair(t)
	proc := fakeProc(t, UnitCgroupPath(testUnit), 777)
	r := fakeReader(proc, -1, func(s *sysOps) {
		s.peerPidfd = func(int) (int, error) { return -1, unix.EMFILE }
	})
	p, err := r.Peer(a)
	if err == nil {
		t.Fatalf("a failed SO_PEERPIDFD was downgraded: %+v", p)
	}
	if p == nil || p.UID != 564 || p.PID != testPID || p.PIDVerified {
		t.Errorf("partial peer for the audit = %+v", p)
	}
	for _, tc := range []struct {
		fd      int
		err     error
		want    int
		wantErr bool
	}{
		{7, nil, 7, false},
		{-1, unix.ENOPROTOOPT, -1, false},
		{-1, unix.EMFILE, -1, true},
		{-1, unix.EINVAL, -1, true},
		{-5, nil, -1, true},
	} {
		got, err := pidfdFromSockopt(tc.fd, tc.err)
		if got != tc.want || (err != nil) != tc.wantErr {
			t.Errorf("pidfdFromSockopt(%d, %v) = %d, %v", tc.fd, tc.err, got, err)
		}
	}
}

// TestPeerThreadRefused: on both /proc paths, a pid that is a thread of
// another process (Tgid differs), or whose real uid is not the connecting
// uid, is refused.
func TestPeerThreadRefused(t *testing.T) {
	a, _ := socketPair(t)
	for _, tc := range []struct {
		name   string
		status string
	}{
		{"thread", statusFile(testPID+1, 564)},
		{"other real uid", statusFile(testPID, 0)},
		{"other effective uid", "Tgid:\t" + strconv.Itoa(testPID) + "\nUid:\t564\t0\t564\t564\n"},
		{"other file system uid", "Tgid:\t" + strconv.Itoa(testPID) + "\nUid:\t564\t564\t564\t0\n"},
		{"no Tgid", "Uid:\t564\t564\t564\t564\n"},
		{"malformed Uid", "Tgid:\t4242\nUid:\t564\n"},
	} {
		for _, pidfd := range []int{9, -1} {
			proc := fakeProc(t, UnitCgroupPath(testUnit), 777)
			if err := os.WriteFile(filepath.Join(proc, strconv.Itoa(testPID), "status"), []byte(tc.status), 0o600); err != nil {
				t.Fatal(err)
			}
			if p, err := fakeReader(proc, pidfd, nil).Peer(a); err == nil {
				t.Errorf("%s (pidfd %d): accepted %+v", tc.name, pidfd, p)
			}
		}
	}
	if tgid, uids, err := ParseStatusIDs([]byte(statusFile(testPID, 564))); err != nil || tgid != testPID || uids != [4]uint32{564, 564, 564, 564} {
		t.Errorf("ParseStatusIDs = %d, %v, %v", tgid, uids, err)
	}
}

// TestPidfdInfoUnsupported: the errors of a kernel that cannot answer
// PIDFD_GET_INFO (including EINVAL before 6.13) fall back to the pidfd and
// /proc read; any other error refuses the peer.
func TestPidfdInfoUnsupported(t *testing.T) {
	for _, e := range []error{unix.ENOTTY, unix.EOPNOTSUPP, unix.EINVAL} {
		if !pidfdInfoUnsupported(e) {
			t.Errorf("%v: not treated as unsupported", e)
		}
	}
	for _, e := range []error{unix.ESRCH, unix.EBADF, unix.EPERM, unix.EFAULT, nil} {
		if pidfdInfoUnsupported(e) {
			t.Errorf("%v: treated as unsupported", e)
		}
	}
}

// TestPeerPidfdInfoStartTime: on the pidfd cgroup id path the audit start
// time is kept only when the pidfd still names the pid after the read.
func TestPeerPidfdInfoStartTime(t *testing.T) {
	a, _ := socketPair(t)
	proc := fakeProc(t, UnitCgroupPath(testUnit), 777)
	info := func(s *sysOps) { s.pidfdCgroup = func(int) (int32, uint64, error) { return testPID, 5, nil } }
	p, err := fakeReader(proc, 9, info).Peer(a)
	if err != nil || p.StartTime != 777 {
		t.Errorf("start time = %+v, %v", p, err)
	}
	p, err = fakeReader(proc, 9, func(s *sysOps) {
		info(s)
		s.pidfdPID = func(int) int { return -1 }
	}).Peer(a)
	if err != nil || p.StartTime != 0 {
		t.Errorf("start time of a pid the pidfd no longer names = %+v, %v", p, err)
	}
}

// TestPeerUserCgroupSpoof: a cgroup path that ends in the agent's unit name
// under a subtree a user controls is not the agent's unit.
func TestPeerUserCgroupSpoof(t *testing.T) {
	a, _ := socketPair(t)
	for _, path := range []string{
		"/user.slice/user-564.slice/x/" + testUnit,
		"/user.slice/user-564.slice/user@564.service/app.slice/" + testUnit,
		"/system.slice/x/" + testUnit,
	} {
		p, err := fakeReader(fakeProc(t, path, 777), 9, nil).Peer(a)
		if err != nil {
			t.Fatal(err)
		}
		if u, err := MatchUnit(p, "/nonexistent", []string{testUnit}, DirInode); !errors.Is(err, ErrNoUnit) {
			t.Errorf("%s: matched %q, %v", path, u, err)
		}
	}
}
