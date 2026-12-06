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
		peerPidfd:   func(int) int { return pidfd },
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
	for _, ok := range []string{"vrtg-agent.service", "a@b.service", "x_y:z.service"} {
		if !ValidUnitName(ok) {
			t.Errorf("%q refused", ok)
		}
	}
	for _, bad := range []string{"", ".service", "a/b.service", "../x.service", "a.socket", "a b.service", "a..b.service"} {
		if ValidUnitName(bad) {
			t.Errorf("%q accepted", bad)
		}
	}
	if _, err := MatchUnit(&Peer{Method: MethodPidProc, PIDVerified: true, CgroupPath: "/x"}, "/", []string{"../etc"}, DirInode); err == nil {
		t.Error("a unit name with a path was accepted")
	}
}
