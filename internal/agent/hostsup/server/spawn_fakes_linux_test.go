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
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/cgroupfs"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/config"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/hostsup/hostsuppb"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/layout"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/role"
	"github.com/projectbeskar/virtrigaud/internal/agent/launcher/golden"
	"github.com/projectbeskar/virtrigaud/internal/agent/launcher/profile"
	"github.com/projectbeskar/virtrigaud/internal/agent/launcher/report"
)

// This file holds the unprivileged stand-ins of SPAWN's host: a launcher
// that writes report records and appears in the leaf it was started in,
// children that exit when the test (or a leaf kill) says so, and the /proc
// entries a readiness sample reads.

// testFSize is the selftest profile's fsize parameter in the tests.
const testFSize = 1 << 20

// encodeRecord renders a launcher report record (report.h's layout).
func encodeRecord(r report.Record) []byte {
	b := make([]byte, report.Size)
	le := binary.LittleEndian
	le.PutUint32(b[0:], report.Magic)
	le.PutUint16(b[4:], report.Format)
	le.PutUint16(b[6:], uint16(r.Kind))
	le.PutUint32(b[8:], r.Step)
	le.PutUint32(b[12:], uint32(r.Errno)) // #nosec G115 -- a test value
	le.PutUint32(b[16:], r.LauncherVersion)
	le.PutUint16(b[20:], r.ProfileID)
	le.PutUint16(b[22:], r.ProfileVersion)
	copy(b[24:56], r.FilterSHA256[:])
	le.PutUint32(b[56:], r.LandlockABI)
	le.PutUint32(b[60:], r.UID)
	le.PutUint32(b[64:], r.GID)
	le.PutUint32(b[68:], r.NGroups)
	le.PutUint32(b[72:], r.RlimitsApplied)
	le.PutUint32(b[76:], r.CapLastCap)
	le.PutUint32(b[80:], r.NFDs)
	le.PutUint32(b[84:], r.Flags)
	le.PutUint32(b[88:], r.SGID)
	le.PutUint32(b[92:], r.NAssets)
	return b
}

// selftestFilter is the selftest profile's compiled filter digest.
func selftestFilter(t *testing.T) [32]byte {
	t.Helper()
	f, err := golden.Load("selftest-v1")
	if err != nil {
		t.Fatal(err)
	}
	b, err := hex.DecodeString(f.SHA256)
	if err != nil {
		t.Fatal(err)
	}
	var s [32]byte
	copy(s[:], b)
	return s
}

// readyRecord is the selftest profile's ready record for uid.
func readyRecord(t *testing.T, uid uint32) report.Record {
	return report.Record{
		Kind: report.KindReady, Step: report.StepReport, LauncherVersion: 1, ProfileID: profile.IDSelftest,
		ProfileVersion: 1, FilterSHA256: selftestFilter(t), LandlockABI: 6, UID: uid, GID: uid, NFDs: 2,
	}
}

// fakeProfile returns the compiled-in profile called name.
func fakeProfile(t *testing.T, name string) profile.Profile {
	if name == "" {
		name = "selftest" // a start the test made itself
	}
	for _, p := range profile.All() {
		if p.Name == name {
			return p
		}
	}
	t.Errorf("the fake launcher was asked for profile %q", name)
	return profile.Profile{}
}

// readyRecordFor is a profile's ready record for uid, with the
// supplementary group sgid ("" for none).
func readyRecordFor(t *testing.T, p profile.Profile, uid uint32, sgid string) report.Record {
	r := readyRecord(t, uid)
	r.ProfileID, r.ProfileVersion, r.NFDs, r.NAssets = p.ID, p.Version, uint32(len(p.FDs)), uint32(len(p.Assets)) // #nosec G115 -- test counts
	if p.Name != "selftest" {
		f, err := golden.Load(strings.TrimSuffix(golden.FileName(p.Name, p.Version), ".json"))
		if err != nil {
			t.Fatal(err)
		}
		b, _ := hex.DecodeString(f.SHA256)
		copy(r.FilterSHA256[:], b)
	}
	if sgid != "" {
		g, _ := strconv.ParseUint(sgid, 10, 32)
		r.NGroups, r.SGID = 1, uint32(g)
	}
	return r
}

// fakeLimits are the limits a profile's launcher would set for argv's
// parameters.
func fakeLimits(t *testing.T, p profile.Profile, argv []string) map[profile.Resource]uint64 {
	out := map[profile.Resource]uint64{}
	for _, r := range p.Rlimits {
		var slot uint64
		if r.Slot != "" {
			// A start the test made itself names no parameter: the
			// selftest profile's fsize then.
			v, err := strconv.ParseUint(argValue(argv, "p-"+r.Slot), 10, 64)
			if err != nil {
				v = testFSize
			}
			slot = v
		}
		v, _ := profile.RlimitValue(r, slot)
		out[r.Resource] = v
	}
	return out
}

// fakeChild is a started launcher.
type fakeChild struct {
	pid    int
	pidfd  int
	mu     sync.Mutex
	result *pb.WaitResult
	exit   chan struct{}
	killed bool
	reaped bool
	// admitted is set once the helper opened the gate; admittedIn is the
	// fake tree directory the child was in at that moment.
	admitted   bool
	admittedIn string
	where      func(pid int) string
	// onAdmit, when set, runs at the admission (the child's later fate).
	onAdmit func()
	// killErr, when set, refuses the pidfd kill (as the kernel refuses a
	// helper without CAP_KILL once the workload runs under its own uid).
	killErr error
}

func newFakeChild(t *testing.T, pid int) *fakeChild {
	// Any descriptor stands for the pidfd on the wire.
	fd, err := unix.Eventfd(0, unix.EFD_CLOEXEC)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = unix.Close(fd) })
	return &fakeChild{pid: pid, pidfd: fd, exit: make(chan struct{})}
}

// end makes the child exit with res (once).
func (c *fakeChild) end(res *pb.WaitResult) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.result != nil {
		return
	}
	c.result = res
	close(c.exit)
}

func (c *fakeChild) PID() int { return c.pid }

func (c *fakeChild) DupPidFD() (int, error) {
	return unix.FcntlInt(uintptr(c.pidfd), unix.F_DUPFD_CLOEXEC, 0)
}

func (c *fakeChild) Peek() (*pb.WaitResult, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.result, nil
}

func (c *fakeChild) Reap() (*pb.WaitResult, error) {
	<-c.exit
	c.mu.Lock()
	defer c.mu.Unlock()
	c.reaped = true
	return c.result, nil
}

func (c *fakeChild) Kill() error {
	c.mu.Lock()
	if c.killErr != nil {
		defer c.mu.Unlock()
		return c.killErr
	}
	c.killed = true
	c.mu.Unlock()
	c.end(&pb.WaitResult{Exited: true, Signal: int32(unix.SIGKILL)})
	return nil
}

func (c *fakeChild) Admit() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.admitted {
		return errors.New("fake: admitted twice")
	}
	c.admitted = true
	if c.where != nil {
		c.admittedIn = c.where(c.pid)
	}
	if c.onAdmit != nil {
		c.onAdmit()
	}
	return nil
}

func (c *fakeChild) wasAdmitted() (bool, string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.admitted, c.admittedIn
}

func (c *fakeChild) Release() {}

func (c *fakeChild) wasKilled() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.killed
}

func (c *fakeChild) wasReaped() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.reaped
}

// procState is what the fake /proc shows of a started child.
type procState struct {
	uid, gid  string
	groups    string
	caps      map[string]string
	nnp       string
	seccomp   string
	filters   string
	cgroup    string
	limits    map[string][2]string
	noEntry   bool
	startTime uint64
}

// fakeLauncher starts fake children.
type fakeLauncher struct {
	t    *testing.T
	k    *fakeCgroupTree
	proc string

	mu       sync.Mutex
	next     int
	children map[int]*fakeChild
	specs    []*startSpec
	// records is written to the report pipe (nil: a ready record for the
	// started uid).
	records [][]byte
	// exitAtStart makes the child exit at once with this status.
	exitAtStart *pb.WaitResult
	// intruder, when set, is placed in the leaf too.
	intruder int
	// startErr fails the start.
	startErr error
	// pending are the started children's /proc makers.
	pending map[int]*pendingChild
	// killErr is every new child's pidfd kill refusal.
	killErr error
	// state changes what /proc shows.
	state func(*procState)
	// arrive, when set, runs in the start before the child appears.
	arrive func()
	// stdin and stdout are what the last start's descriptors 0 and 1 were.
	stdin, stdout unix.Stat_t
}

func newFakeLauncher(t *testing.T, k *fakeCgroupTree) *fakeLauncher {
	l := &fakeLauncher{t: t, k: k, proc: t.TempDir(), children: map[int]*fakeChild{}}
	k.onKill = func(pid int) {
		l.mu.Lock()
		c := l.children[pid]
		l.mu.Unlock()
		if c != nil {
			c.end(&pb.WaitResult{Exited: true, Signal: int32(unix.SIGKILL)})
		}
	}
	// A child the helper moves into a leaf shows that leaf in its /proc
	// cgroup, with the test's changes; an intruder joins it there.
	k.onPlace = func(dir string, pid int) {
		l.mu.Lock()
		p := l.pending[pid]
		intruder := l.intruder
		l.mu.Unlock()
		if p == nil {
			return
		}
		// Held at its gate, the child exists whatever it does once
		// admitted (noEntry takes effect at its admission).
		st := p.state(layout.ScopeCgroupPath + "/" + filepath.Base(filepath.Dir(dir)) + "/" + filepath.Base(dir))
		gone := st.noEntry
		st.noEntry = false
		l.writeProc(pid, st)
		if gone {
			l.mu.Lock()
			if c := l.children[pid]; c != nil {
				c.onAdmit = func() { _ = os.RemoveAll(filepath.Join(l.proc, strconv.Itoa(pid))) }
			}
			l.mu.Unlock()
		}
		if intruder != 0 {
			k.writeProcs(dir, append(k.readProcs(dir), intruder))
			k.recompute()
		}
	}
	return l
}

// fakeHelperCgroup is where a fake launcher starts: the helper's own
// cgroup, outside the VM scope.
const fakeHelperCgroup = "/vrtg.slice/vrtg-helper-vmm.service"

// pendingChild is how a fake child's /proc entry is made once it moved.
type pendingChild struct {
	state func(cgroup string) *procState
}

// argValue returns a launcher argument's value.
func argValue(argv []string, key string) string {
	for _, a := range argv {
		if v, ok := strings.CutPrefix(a, "--"+key+"="); ok {
			return v
		}
	}
	return ""
}

func (l *fakeLauncher) start(s *startSpec) (child, error) {
	if l.arrive != nil {
		l.arrive()
	}
	l.mu.Lock()
	if l.startErr != nil {
		l.mu.Unlock()
		return nil, l.startErr
	}
	l.next++
	pid := 40000 + l.next
	c := newFakeChild(l.t, pid)
	c.killErr = l.killErr
	c.where = l.k.where
	l.children[pid] = c
	l.specs = append(l.specs, s)
	_ = unix.Fstat(int(s.files[0].Fd()), &l.stdin)  // #nosec G115 -- a descriptor number
	_ = unix.Fstat(int(s.files[1].Fd()), &l.stdout) // #nosec G115 -- a descriptor number
	recs, exitAtStart, intruder, state := l.records, l.exitAtStart, l.intruder, l.state
	l.mu.Unlock()
	uid64, _ := strconv.ParseUint(argValue(s.argv, "uid"), 10, 32)
	uid := uint32(uid64)
	prof := fakeProfile(l.t, argValue(s.argv, "profile"))
	if recs == nil {
		recs = [][]byte{encodeRecord(readyRecordFor(l.t, prof, uid, argValue(s.argv, "sgid")))}
	}
	for _, r := range recs {
		if _, err := s.files[3].Write(r); err != nil {
			return nil, err
		}
	}
	_ = intruder // added to the leaf when the helper moves the child there
	mk := func(cgroup string) *procState {
		st := &procState{
			uid: fmt.Sprint(uid), gid: fmt.Sprint(uid), groups: argValue(s.argv, "sgid"), caps: map[string]string{}, nnp: "1",
			seccomp: "2", filters: "2", cgroup: cgroup, startTime: 777, limits: map[string][2]string{},
		}
		for _, f := range capFields {
			st.caps[f] = "0000000000000000"
		}
		for res, v := range fakeLimits(l.t, prof, s.argv) {
			st.limits[limitNames[res]] = [2]string{fmt.Sprint(v), fmt.Sprint(v)}
		}
		if state != nil {
			state(st)
		}
		return st
	}
	l.mu.Lock()
	if l.pending == nil {
		l.pending = map[int]*pendingChild{}
	}
	l.pending[pid] = &pendingChild{state: mk}
	l.mu.Unlock()
	// Started in the helper's own cgroup, held at its gate (it exists).
	held := mk(fakeHelperCgroup)
	held.noEntry = false
	l.writeProc(pid, held)
	if exitAtStart != nil {
		c.end(exitAtStart)
	}
	return c, nil
}

// writeProc writes the fake /proc entry of pid.
func (l *fakeLauncher) writeProc(pid int, st *procState) {
	if st.noEntry {
		return
	}
	dir := filepath.Join(l.proc, strconv.Itoa(pid))
	task := filepath.Join(dir, "task", strconv.Itoa(pid))
	if err := os.MkdirAll(task, 0o700); err != nil {
		l.t.Fatal(err)
	}
	var status strings.Builder
	fmt.Fprintf(&status, "Name:\tvrtg-launcher-s\nUid:\t%s\t%s\t%s\t%s\nGid:\t%s\t%s\t%s\t%s\nGroups:\t%s\n",
		st.uid, st.uid, st.uid, st.uid, st.gid, st.gid, st.gid, st.gid, st.groups)
	for _, f := range capFields {
		fmt.Fprintf(&status, "%s\t%s\n", f, st.caps[f])
	}
	fmt.Fprintf(&status, "NoNewPrivs:\t%s\nSeccomp:\t%s\nSeccomp_filters:\t%s\n", st.nnp, st.seccomp, st.filters)
	var lim strings.Builder
	lim.WriteString("Limit                     Soft Limit           Hard Limit           Units     \n")
	for name, v := range st.limits {
		fmt.Fprintf(&lim, "%-25s %-20s %-20s %-10s\n", name, v[0], v[1], "x")
	}
	stat := fmt.Sprintf("%d (vrtg-launcher-s) S%s %d 0 0\n", pid, strings.Repeat(" 0", 18), st.startTime)
	for name, data := range map[string]string{
		filepath.Join(task, "status"): status.String(), filepath.Join(dir, "status"): status.String(),
		filepath.Join(dir, "cgroup"): "0::" + st.cgroup + "\n",
		filepath.Join(dir, "limits"): lim.String(), filepath.Join(dir, "stat"): stat,
	} {
		if err := os.WriteFile(name, []byte(data), 0o600); err != nil {
			l.t.Fatal(err)
		}
	}
}

// exitChild makes the child of pid exit with res: it leaves its leaf.
func (l *fakeLauncher) exitChild(pid int, res *pb.WaitResult) {
	l.k.exit(pid)
	l.child(pid).end(res)
}

// child returns the started child of pid.
func (l *fakeLauncher) child(pid int) *fakeChild {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.children[pid]
}

// lastSpec returns the last start's spec.
func (l *fakeLauncher) lastSpec() *startSpec {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.specs) == 0 {
		return nil
	}
	return l.specs[len(l.specs)-1]
}

// starts counts the starts.
func (l *fakeLauncher) starts() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.specs)
}

// spawnHarness is a vmm backend with every SPAWN dependency faked.
type spawnHarness struct {
	t    *testing.T
	k    *fakeCgroupTree
	l    *fakeLauncher
	b    *vmmBackend
	gen  uint64
	cfg  *config.Config
	pool string
	now  *clock
	// acl is what the fake reads as every pool descriptor's access ACL
	// (nil: one entry for the reserved uid, set per request by aclFor).
	mu  sync.Mutex
	acl func(fd int) ([]byte, error)
	// launcherErr fails the launcher's verification.
	launcherErr error
	// sweepErr fails the slot sweep.
	sweepErr error
	swept    []uint32
	self     *fakeSelf
	inUse    map[uint32]bool
}

// fakeSelf is the helper's own binary.
type fakeSelf struct {
	mu sync.Mutex
	ch bool
}

func (f *fakeSelf) changed() bool { f.mu.Lock(); defer f.mu.Unlock(); return f.ch }
func (f *fakeSelf) set(v bool)    { f.mu.Lock(); f.ch = v; f.mu.Unlock() }

func newSpawnHarness(t *testing.T, mod func(*config.Config)) *spawnHarness {
	t.Helper()
	return newSpawnHarnessOpts(t, mod, nil)
}

// newSpawnHarnessOpts is newSpawnHarness with omod changing the backend's
// options before the backend is built (and checks its launcher and own
// binary at start).
func newSpawnHarnessOpts(t *testing.T, mod func(*config.Config), omod func(*VMMOptions)) *spawnHarness {
	t.Helper()
	k := newFakeCgroupTree(t)
	scope := k.scopePath()
	for _, d := range []string{scope, filepath.Join(scope, layout.AnchorDir), filepath.Join(scope, layout.HelpersDir), filepath.Join(scope, layout.VMsDir)} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
		k.initDir(d)
	}
	var st unix.Stat_t
	if err := unix.Stat(scope, &st); err != nil {
		t.Fatal(err)
	}
	h := &spawnHarness{t: t, k: k, gen: st.Ino, cfg: testConfig(t, mod), pool: t.TempDir(),
		now: &clock{t: time.Unix(1_800_000_000, 0)}, self: &fakeSelf{}, inUse: map[uint32]bool{}}
	h.l = newFakeLauncher(t, k)
	var pst unix.Stat_t
	if err := unix.Stat(h.pool, &pst); err != nil {
		t.Fatal(err)
	}
	launcher := filepath.Join(t.TempDir(), "vrtg-launcher")
	if err := os.WriteFile(launcher, []byte("launcher"), 0o755); err != nil {
		t.Fatal(err)
	}
	o := VMMOptions{
		OpenScope:   func() (cgroupfs.Dir, error) { return k.open(scope) },
		Wait:        cgroupfs.WaitOptions{PollEvery: 5 * time.Millisecond},
		Proc:        h.l.proc,
		Now:         h.now.now,
		PoolDevices: func() (map[uint64]bool, error) { return map[uint64]bool{pst.Dev: true}, nil },
		start:       h.l.start,
		verifyLauncher: func() (*os.File, error) {
			h.mu.Lock()
			err := h.launcherErr
			h.mu.Unlock()
			if err != nil {
				return nil, err
			}
			return os.Open(launcher)
		},
		getACL: func(fd int) ([]byte, error) {
			h.mu.Lock()
			f := h.acl
			h.mu.Unlock()
			return f(fd)
		},
		seccompFilters: 1,
	}
	if omod != nil {
		omod(&o)
	}
	h.b = newVMMBackend(o, h.cfg)
	h.b.self = h.self
	h.b.slots.sweep = func(uid uint32) error {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.swept = append(h.swept, uid)
		return h.sweepErr
	}
	h.b.slots.inUse = func() (map[uint32]bool, error) {
		h.mu.Lock()
		defer h.mu.Unlock()
		out := map[uint32]bool{}
		for k, v := range h.inUse {
			out[k] = v
		}
		return out, nil
	}
	h.setACL(nil)
	return h
}

// aclBytes renders an access ACL with a named-user entry per uid.
// (read-only for the slot: valid for a read-only and a read-write
// descriptor; the owning group and others get nothing).
func aclBytes(uids ...uint32) []byte {
	var es []aclEnt
	for _, u := range uids {
		es = append(es, aclEnt{aclUser, aclRead, u})
	}
	return aclWith(aclRead, 0, 0, es...)
}

// aclEnt is one ACL entry.
type aclEnt struct {
	tag, perm uint16
	id        uint32
}

// aclWith renders an access ACL: the owner rw, the given named entries,
// the owning group's, the mask's and others' permissions.
func aclWith(mask, group, other uint16, named ...aclEnt) []byte {
	b := binary.LittleEndian.AppendUint32(nil, aclVersion)
	entry := func(tag uint16, perm uint16, id uint32) {
		b = binary.LittleEndian.AppendUint16(b, tag)
		b = binary.LittleEndian.AppendUint16(b, perm)
		b = binary.LittleEndian.AppendUint32(b, id)
	}
	entry(aclUserObj, aclRead|aclWrite, ^uint32(0))
	for _, e := range named {
		entry(e.tag, e.perm, e.id)
	}
	entry(aclGroupObj, group, ^uint32(0))
	entry(aclMask, mask, ^uint32(0))
	entry(aclOther, other, ^uint32(0))
	return b
}

// aclFor makes every pool descriptor's ACL one entry for uid.
func (h *spawnHarness) aclFor(uid uint32) {
	h.setACL(func(int) ([]byte, error) { return aclBytes(uid), nil })
}

// setACL sets what every pool descriptor's ACL reads as (nil: exactly one
// entry for the first slot uid).
func (h *spawnHarness) setACL(f func(fd int) ([]byte, error)) {
	if f == nil {
		uid := h.cfg.SlotUIDs.Base
		f = func(int) ([]byte, error) { return aclBytes(uid), nil }
	}
	h.mu.Lock()
	h.acl = f
	h.mu.Unlock()
}

// op returns the i-th test operation id.
func testOpID(i int) []byte {
	b := make([]byte, 16)
	b[0], b[15] = 0xab, byte(i)
	return b
}

// reserve reserves a slot for op.
func (h *spawnHarness) reserve(op []byte) *pb.SlotInfo {
	h.t.Helper()
	info, so := h.b.reserve(op)
	if so != nil {
		h.t.Fatalf("reserve: %s/%s (%v)", so.status, so.reason, so.err)
	}
	return info
}

// spawnFDs opens the descriptors of a selftest SPAWN: stdout and stderr
// pipes (write ends), the source read-only and the output read-write on
// the pool. They are closed with the test.
func (h *spawnHarness) spawnFDs(modes ...int) []int {
	h.t.Helper()
	var fds []int
	for i := 0; i < 2; i++ {
		var p [2]int
		if err := unix.Pipe2(p[:], unix.O_CLOEXEC); err != nil {
			h.t.Fatal(err)
		}
		_ = unix.Close(p[0])
		fds = append(fds, p[1])
	}
	if len(modes) == 0 {
		modes = []int{unix.O_RDONLY, unix.O_RDWR}
	}
	for i, m := range modes {
		name := filepath.Join(h.pool, fmt.Sprintf("f%d-%d", len(fds), i))
		if err := os.WriteFile(name, nil, 0o600); err != nil {
			h.t.Fatal(err)
		}
		fd, err := unix.Open(name, m|unix.O_CLOEXEC, 0)
		if err != nil {
			h.t.Fatal(err)
		}
		fds = append(fds, fd)
	}
	h.t.Cleanup(func() {
		for _, fd := range fds {
			_ = unix.Close(fd)
		}
	})
	return fds
}

// spawnReq is a selftest SPAWN for op with reservation id.
func spawnReq(op, id []byte, nfds int) *pb.Spawn {
	name, _ := layout.HelperLeafName(op)
	return &pb.Spawn{
		Kind: pb.LeafKind_LEAF_KIND_HELPER, Leaf: name, ReservationId: id,
		Profile: pb.Profile_PROFILE_SELFTEST, ProfileVersion: 1,
		Params: []*pb.SpawnParam{
			{Slot: 0, Value: &pb.SpawnParam_EnumValue{EnumValue: 0}},
			{Slot: 1, Value: &pb.SpawnParam_Number{Number: testFSize}},
		},
		FdCount: uint32(nfds), // #nosec G115 -- a test count
	}
}

// spawn reserves a slot for op and spawns the selftest profile.
func (h *spawnHarness) spawn(op []byte) spawnOutcome {
	h.t.Helper()
	info := h.reserve(op)
	fds := h.spawnFDs()
	return h.b.spawn(context.Background(), h.gen, op, spawnReq(op, info.GetReservationId(), len(fds)), fds)
}

func expectSpawn(t *testing.T, what string, o spawnOutcome, s pb.Status, reason string) {
	t.Helper()
	if o.status != s || o.reason != reason {
		t.Fatalf("%s: %s/%q (%v), want %s/%q", what, o.status, o.reason, o.err, s, reason)
	}
	if !role.ValidReason(o.status, o.reason) {
		t.Errorf("%s: reason %q outside the closed set of %s", what, o.reason, o.status)
	}
	if s != pb.Status_OK && o.pidfd >= 0 {
		t.Errorf("%s: a refusal carries a pidfd", what)
	}
}

// waitFor polls cond until it holds or the test's patience ends.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	tick := time.NewTicker(2 * time.Millisecond)
	defer tick.Stop()
	for !cond() {
		select {
		case <-ctx.Done():
			t.Fatalf("timed out waiting for %s", what)
		case <-tick.C:
		}
	}
}

// errFake is a fake failure.
var errFake = errors.New("fake failure")
