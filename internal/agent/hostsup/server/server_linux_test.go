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
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"
	"golang.org/x/sys/unix"

	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/config"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/hostsup/hostsuppb"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/role"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/wire"
	"github.com/projectbeskar/virtrigaud/internal/agent/internal/peercred"
)

// samplePath is the shipped development configuration.
const samplePath = "../../../../packaging/helper/helper.json"

const agentUnit = "vrtg-agent.service"

// testConfig returns the sample configuration with f applied.
func testConfig(t *testing.T, f func(c *config.Config)) *config.Config {
	t.Helper()
	b, err := os.ReadFile(samplePath)
	if err != nil {
		t.Fatal(err)
	}
	c, err := config.Parse(b)
	if err != nil {
		t.Fatal(err)
	}
	if f != nil {
		f(c)
	}
	return c
}

// fakePeers returns a fixed peer or error.
type fakePeers struct {
	mu   sync.Mutex
	peer peercred.Peer
	err  error
}

func (f *fakePeers) Peer(*net.UnixConn) (*peercred.Peer, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := f.peer
	// Like the real reader, a failed read may carry what it read first.
	return &p, f.err
}

func (f *fakePeers) set(p peercred.Peer, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.peer, f.err = p, err
}

// agentPeer is the agent, read through /proc and verified.
func agentPeer() peercred.Peer {
	return peercred.Peer{UID: 564, GID: 564, PID: 1234, StartTime: 99, CgroupPath: peercred.UnitCgroupPath(agentUnit),
		PIDVerified: true, Method: peercred.MethodPidProc}
}

// clock is a settable clock.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// logs collects JSON log lines.
type logs struct {
	mu    sync.Mutex
	lines []map[string]any
}

func (l *logs) add(obj string) {
	var m map[string]any
	if err := json.Unmarshal([]byte(obj), &m); err != nil {
		m = map[string]any{"unparsed": obj}
	}
	l.mu.Lock()
	l.lines = append(l.lines, m)
	l.mu.Unlock()
}

// records returns the log lines with message msg.
func (l *logs) records(msg string) []map[string]any {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []map[string]any
	for _, m := range l.lines {
		if m["msg"] == msg {
			out = append(out, m)
		}
	}
	return out
}

// asMap returns v as an object, or an empty one.
func asMap(v any) map[string]any {
	m, ok := v.(map[string]any)
	if !ok {
		return map[string]any{}
	}
	return m
}

// noNotify discards notifications.
type noNotify struct{}

func (noNotify) Notify(string) error { return nil }

// harness is a server under test.
type harness struct {
	s     *Server
	path  string
	peers *fakePeers
	clock *clock
	logs  *logs
	cfg   *config.Config
}

// start runs a server of role r.
func start(t *testing.T, r role.Role, mod func(o *Options)) *harness {
	t.Helper()
	path := filepath.Join(t.TempDir(), "h.sock")
	ln, err := net.ListenUnix("unixpacket", &net.UnixAddr{Name: path, Net: "unixpacket"})
	if err != nil {
		t.Fatal(err)
	}
	h := &harness{path: path, peers: &fakePeers{peer: agentPeer()}, clock: &clock{t: time.Unix(1_800_000_000, 0)}, logs: &logs{}}
	h.cfg = testConfig(t, nil)
	o := Options{
		Role: r, Config: h.cfg, Listener: ln, Peers: h.peers, CgroupRoot: "/nonexistent",
		Inode:          func(string) (uint64, bool, error) { return 0, false, nil },
		SELinuxEnabled: func() bool { return false },
		Log:            funcr.NewJSON(h.logs.add, funcr.Options{}),
		Notifier:       noNotify{}, Now: h.clock.now, Version: "test", SeccompFilters: 1,
	}
	if mod != nil {
		mod(&o)
	}
	h.cfg = o.Config
	s, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	h.s = s
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Serve(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Serve: %v", err)
		}
	})
	return h
}

// verbs returns a request body for every verb.
func verbs() map[role.Verb]*pb.Request {
	return map[role.Verb]*pb.Request{
		role.VerbIdentify:        {Verb: &pb.Request_Identify{Identify: &pb.Identify{}}},
		role.VerbEnsureScope:     {Verb: &pb.Request_EnsureScope{EnsureScope: &pb.EnsureScope{}}},
		role.VerbScopeStatus:     {Verb: &pb.Request_ScopeStatus{ScopeStatus: &pb.ScopeStatus{}}},
		role.VerbCreateLeaf:      {Verb: &pb.Request_CreateLeaf{CreateLeaf: &pb.CreateLeaf{Kind: pb.LeafKind_LEAF_KIND_HELPER, Name: "x"}}},
		role.VerbKillLeaf:        {Verb: &pb.Request_KillLeaf{KillLeaf: &pb.KillLeaf{Kind: pb.LeafKind_LEAF_KIND_HELPER, Name: "x"}}},
		role.VerbKillHelpers:     {Verb: &pb.Request_KillHelpers{KillHelpers: &pb.KillHelpers{}}},
		role.VerbRemoveLeaf:      {Verb: &pb.Request_RemoveLeaf{RemoveLeaf: &pb.RemoveLeaf{Kind: pb.LeafKind_LEAF_KIND_HELPER, Name: "x"}}},
		role.VerbSpawn:           {Verb: &pb.Request_Spawn{Spawn: &pb.Spawn{Kind: pb.LeafKind_LEAF_KIND_HELPER}}},
		role.VerbScanVMM:         {Verb: &pb.Request_ScanVmm{ScanVmm: &pb.ScanVMM{}}},
		role.VerbReserveSlot:     {Verb: &pb.Request_ReserveSlot{ReserveSlot: &pb.ReserveSlot{}}},
		role.VerbWait:            {Verb: &pb.Request_Wait{Wait: &pb.Wait{TimeoutMs: 1}}},
		role.VerbSetProjectQuota: {Verb: &pb.Request_SetQuota{SetQuota: &pb.SetProjectQuota{}}},
		role.VerbClearQuota:      {Verb: &pb.Request_ClearQuota{ClearQuota: &pb.ClearProjectQuota{}}},
		role.VerbRelabel:         {Verb: &pb.Request_Relabel{Relabel: &pb.Relabel{}}},
	}
}

// call sends a request for v (with fds) on a new connection and returns
// the response.
func (h *harness) call(t *testing.T, v role.Verb, fds []int) *pb.Response {
	t.Helper()
	r, err := h.try(v, fds)
	if err != nil {
		t.Fatalf("%s: %v", v, err)
	}
	return r
}

// try is call returning errors, for use off the test goroutine.
func (h *harness) try(v role.Verb, fds []int) (*pb.Response, error) {
	req := verbs()[v]
	id := make([]byte, 16)
	if _, err := rand.Read(id); err != nil {
		return nil, err
	}
	req.RequestId = id
	b, err := wire.EncodeRequest(req)
	if err != nil {
		return nil, err
	}
	c, err := net.DialUnix("unixpacket", nil, &net.UnixAddr{Name: h.path, Net: "unixpacket"})
	if err != nil {
		return nil, err
	}
	defer func() { _ = c.Close() }()
	_ = c.SetDeadline(time.Now().Add(20 * time.Second))
	if err := wire.Send(c, b, fds); err != nil {
		return nil, err
	}
	msg, _, err := wire.Recv(c, wire.MaxResponse, 0)
	if err != nil {
		return nil, err
	}
	resp, err := wire.DecodeResponse(msg)
	if err != nil {
		return nil, err
	}
	if resp.GetRequestId() != nil && !bytes.Equal(resp.GetRequestId(), id) {
		return nil, errors.New("response for another request")
	}
	return resp, nil
}

// expect checks a response's status and reason.
func expect(t *testing.T, what string, r *pb.Response, s pb.Status, reason string) {
	t.Helper()
	if r.GetStatus() != s || r.GetReason() != reason {
		t.Errorf("%s: %s/%q, want %s/%q", what, r.GetStatus(), r.GetReason(), s, reason)
	}
	if !role.ValidReason(r.GetStatus(), r.GetReason()) {
		t.Errorf("%s: reason %q is not in the closed set of %s", what, r.GetReason(), r.GetStatus())
	}
}

// TestServerIdentify: every role answers IDENTIFY with its role, the
// protocol version and the configuration digest.
func TestServerIdentify(t *testing.T) {
	for _, r := range role.All() {
		h := start(t, r, nil)
		resp := h.call(t, role.VerbIdentify, nil)
		expect(t, r.String(), resp, pb.Status_OK, "")
		id := resp.GetIdentity()
		if id.GetRole() != r.String() || id.GetProtocolVersion() != 1 || id.GetHelperVersion() != "test" ||
			!bytes.Equal(id.GetConfigDigest(), h.cfg.Digest()) || id.GetOwnSeccompFilters() != 1 {
			t.Errorf("%s: identity %v", r, id)
		}
	}
}

// TestPeerUID: a peer with another uid is refused; its request is received
// but never decoded, so even a malformed one is answered PEER_REFUSED, not
// BAD_REQUEST.
func TestPeerUID(t *testing.T) {
	h := start(t, role.VMM, nil)
	p := agentPeer()
	p.UID = 1000
	h.peers.set(p, nil)
	expect(t, "uid 1000", h.call(t, role.VerbIdentify, nil), pb.Status_PEER_REFUSED, role.ReasonUID)
	p.UID = 0
	h.peers.set(p, nil)
	expect(t, "root", h.call(t, role.VerbIdentify, nil), pb.Status_PEER_REFUSED, role.ReasonUID)
	// A malformed payload from a wrong uid: the uid check comes first.
	p.UID = 1000
	h.peers.set(p, nil)
	c, err := net.DialUnix("unixpacket", nil, &net.UnixAddr{Name: h.path, Net: "unixpacket"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	if err := wire.Send(c, []byte{wire.ProtocolVersion, 0xff, 0xff, 0xff}, nil); err != nil {
		t.Fatal(err)
	}
	msg, _, err := wire.Recv(c, wire.MaxResponse, 0)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := wire.DecodeResponse(msg)
	if err != nil {
		t.Fatal(err)
	}
	expect(t, "malformed payload from a wrong uid", resp, pb.Status_PEER_REFUSED, role.ReasonUID)
}

// TestPeerUnitProc: a peer in another unit, or below the agent's unit, is
// refused.
func TestPeerUnitProc(t *testing.T) {
	h := start(t, role.FS, nil)
	for _, path := range []string{"/system.slice/other.service", peercred.UnitCgroupPath(agentUnit) + "/x", "/user.slice"} {
		p := agentPeer()
		p.CgroupPath = path
		h.peers.set(p, nil)
		expect(t, path, h.call(t, role.VerbIdentify, nil), pb.Status_PEER_REFUSED, role.ReasonUnit)
	}
	p := agentPeer()
	p.Method = peercred.MethodPidfdProc
	h.peers.set(p, nil)
	expect(t, "pidfd-proc", h.call(t, role.VerbIdentify, nil), pb.Status_OK, "")
}

// TestPeerUnitPidfdInfo: a peer read by its pidfd cgroup id is accepted
// only when the id is the agent unit's directory inode.
func TestPeerUnitPidfdInfo(t *testing.T) {
	const ino = 4711
	h := start(t, role.Scope, func(o *Options) {
		o.Inode = func(path string) (uint64, bool, error) {
			if filepath.Base(path) == agentUnit {
				return ino, true, nil
			}
			return 0, false, nil
		}
	})
	p := peercred.Peer{UID: 564, PID: 1, CgroupID: ino, PIDVerified: true, Method: peercred.MethodPidfdInfo}
	h.peers.set(p, nil)
	expect(t, "agent inode", h.call(t, role.VerbIdentify, nil), pb.Status_OK, "")
	p.CgroupID = ino + 1
	h.peers.set(p, nil)
	expect(t, "other inode", h.call(t, role.VerbIdentify, nil), pb.Status_PEER_REFUSED, role.ReasonUnit)
}

// TestPeerUnreadableRefused: a peer that cannot be read, or whose unit
// cannot be tied to the connecting process or read, is refused, never
// served.
func TestPeerUnreadableRefused(t *testing.T) {
	failing := errors.New("cannot read /proc")
	h := start(t, role.FS, func(o *Options) {
		o.Inode = func(string) (uint64, bool, error) { return 0, false, unix.EACCES }
	})
	h.peers.set(peercred.Peer{}, failing)
	expect(t, "unreadable peer", h.call(t, role.VerbIdentify, nil), pb.Status_PEER_REFUSED, role.ReasonPeerUnreadable)
	p := agentPeer()
	p.PIDVerified = false
	h.peers.set(p, nil)
	expect(t, "pid not verified", h.call(t, role.VerbIdentify, nil), pb.Status_PEER_REFUSED, role.ReasonUnit)
	p = peercred.Peer{UID: 564, PID: 1, CgroupID: 5, PIDVerified: true, Method: peercred.MethodPidfdInfo}
	h.peers.set(p, nil)
	expect(t, "unit directory unreadable", h.call(t, role.VerbIdentify, nil), pb.Status_PEER_REFUSED, role.ReasonUnit)
	h.peers.set(peercred.Peer{UID: 564, PID: 1}, nil)
	expect(t, "no method", h.call(t, role.VerbIdentify, nil), pb.Status_PEER_REFUSED, role.ReasonUnit)
}

// TestPeerRefusalRecordsCredentials: a peer whose read failed after its
// credentials is refused, and the record names its uid and pid.
func TestPeerRefusalRecordsCredentials(t *testing.T) {
	h := start(t, role.VMM, nil)
	h.peers.set(peercred.Peer{UID: 1000, PID: 77}, errors.New("SO_PEERPIDFD: EMFILE"))
	expect(t, "partial read", h.call(t, role.VerbIdentify, nil), pb.Status_PEER_REFUSED, role.ReasonPeerUnreadable)
	recs := h.logs.records(msgRequest)
	if len(recs) != 1 || recs[0]["peer_uid"] != float64(1000) || recs[0]["peer_pid"] != float64(77) {
		t.Errorf("records = %v", recs)
	}
}

// TestPeerLabel: with an agent label configured, a peer with another label,
// or none (a host whose security module cannot show one), is refused.
func TestPeerLabel(t *testing.T) {
	const label = "system_u:system_r:vrtg_agent_t:s0"
	h := start(t, role.VMM, func(o *Options) {
		o.Config = testConfig(t, func(c *config.Config) { c.Agent.SELinuxLabel = label })
	})
	for _, tc := range []struct {
		label  string
		status pb.Status
		reason string
	}{
		{label, pb.Status_OK, ""},
		{"system_u:system_r:unconfined_t:s0", pb.Status_PEER_REFUSED, role.ReasonLabel},
		{"", pb.Status_PEER_REFUSED, role.ReasonLabel},
	} {
		p := agentPeer()
		p.Label = tc.label
		h.peers.set(p, nil)
		expect(t, "label "+tc.label, h.call(t, role.VerbIdentify, nil), tc.status, tc.reason)
	}
	// Without a configured label, the peer's label is not compared.
	h2 := start(t, role.VMM, nil)
	p := agentPeer()
	p.Label = "anything"
	h2.peers.set(p, nil)
	expect(t, "no label configured", h2.call(t, role.VerbIdentify, nil), pb.Status_OK, "")
}

// TestServerRoleRefusal: a verb of another role is refused as not in the
// role, whatever its body.
func TestServerRoleRefusal(t *testing.T) {
	for _, r := range role.All() {
		h := start(t, r, nil)
		for _, v := range role.Verbs() {
			if role.Serves(r, v) {
				continue
			}
			expect(t, r.String()+" "+v.String(), h.call(t, v, nil), pb.Status_VERB_NOT_IN_ROLE, role.ReasonVerbNotInRole)
		}
	}
}

// TestServerNotImplemented: every verb of a role but IDENTIFY is reserved
// and answers NOT_IMPLEMENTED.
func TestServerNotImplemented(t *testing.T) {
	for _, r := range role.All() {
		h := start(t, r, nil)
		for _, v := range role.VerbsOf(r) {
			if v == role.VerbIdentify || isFSVerb(v) {
				continue
			}
			expect(t, r.String()+" "+v.String(), h.call(t, v, nil), pb.Status_NOT_IMPLEMENTED, role.ReasonNotImplemented)
		}
	}
}

// TestServerBadRequest: a request that does not decode is refused.
func TestServerBadRequest(t *testing.T) {
	h := start(t, role.VMM, nil)
	c, err := net.DialUnix("unixpacket", nil, &net.UnixAddr{Name: h.path, Net: "unixpacket"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	if err := wire.Send(c, []byte{wire.ProtocolVersion, 0xff, 0xff}, nil); err != nil {
		t.Fatal(err)
	}
	msg, _, err := wire.Recv(c, wire.MaxResponse, 0)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := wire.DecodeResponse(msg)
	if err != nil {
		t.Fatal(err)
	}
	expect(t, "garbage", resp, pb.Status_BAD_REQUEST, role.ReasonDecode)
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
		r, w := p[0], p[1]
		out = append(out, r)
		t.Cleanup(func() { _ = unix.Close(r); _ = unix.Close(w) })
	}
	return out
}

// refs counts this process's descriptors open on the same files as fds.
func refs(t *testing.T, fds []int) int {
	t.Helper()
	const dir = "/proc/self/fd/"
	want := map[string]bool{}
	for _, fd := range fds {
		l, err := os.Readlink(dir + strconv.Itoa(fd))
		if err != nil {
			t.Fatal(err)
		}
		want[l] = true
	}
	e, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, d := range e {
		if l, err := os.Readlink(dir + d.Name()); err == nil && want[l] {
			n++
		}
	}
	return n
}

// TestWireClosesFDsOnErrorServer: descriptors sent with any request but
// SPAWN are refused and closed before the answer; a role that takes no
// descriptors refuses the message itself.
func TestWireClosesFDsOnErrorServer(t *testing.T) {
	h := start(t, role.VMM, nil)
	send := pipes(t, 2)
	before := refs(t, send)
	expect(t, "IDENTIFY with descriptors", h.call(t, role.VerbIdentify, send), pb.Status_BAD_REQUEST, role.ReasonUnexpectedFDs)
	expect(t, "WAIT with descriptors", h.call(t, role.VerbWait, send), pb.Status_BAD_REQUEST, role.ReasonUnexpectedFDs)
	if after := refs(t, send); after != before {
		t.Errorf("open descriptors %d -> %d: the helper kept received descriptors", before, after)
	}
	// SPAWN may carry them (not implemented yet; still closed).
	expect(t, "SPAWN with descriptors", h.call(t, role.VerbSpawn, send), pb.Status_NOT_IMPLEMENTED, role.ReasonNotImplemented)
	if after := refs(t, send); after != before {
		t.Errorf("open descriptors %d -> %d after SPAWN", before, after)
	}
	hs := start(t, role.Scope, nil)
	expect(t, "scope with descriptors", hs.call(t, role.VerbIdentify, send), pb.Status_BAD_REQUEST, role.ReasonDecode)
	if after := refs(t, send); after != before {
		t.Errorf("open descriptors %d -> %d after the scope role", before, after)
	}
}

// heldData starts a vmm server whose data verbs park in the hold hook, and
// parks n WAIT requests. release lets them go and returns their responses.
func heldData(t *testing.T, n int, mod func(o *Options)) (*harness, func() []*pb.Response) {
	t.Helper()
	parked := make(chan struct{}, 64)
	gate := make(chan struct{})
	h := start(t, role.VMM, func(o *Options) {
		// Only the first n data requests park; any later one (which the
		// lane should have refused) answers at once, so that a missing
		// lane fails the test quickly instead of timing out.
		var count atomic.Int32
		o.hold = func(role.Verb) {
			if int(count.Add(1)) > n {
				return
			}
			parked <- struct{}{}
			<-gate
		}
		if mod != nil {
			mod(o)
		}
	})
	results := make(chan *pb.Response, n)
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		go func() {
			r, err := h.try(role.VerbWait, nil)
			if err != nil {
				errs <- err
				return
			}
			results <- r
		}()
	}
	for i := 0; i < n; i++ {
		select {
		case <-parked:
		case err := <-errs:
			t.Fatalf("a parked request failed: %v", err)
		case <-time.After(20 * time.Second):
			t.Fatalf("only %d of %d data requests parked", i, n)
		}
	}
	released := false
	release := func() []*pb.Response {
		if !released {
			close(gate)
			released = true
		}
		var out []*pb.Response
		for i := 0; i < n; i++ {
			select {
			case r := <-results:
				out = append(out, r)
			case err := <-errs:
				t.Errorf("a parked request failed: %v", err)
			}
		}
		return out
	}
	t.Cleanup(func() {
		if !released {
			close(gate)
		}
	})
	return h, release
}

// TestServerControlLane: with every data connection held (12 parked WAITs),
// the control verbs are still answered, and a further data verb is refused
// as BUSY instead of taking a control connection.
func TestServerControlLane(t *testing.T) {
	h, release := heldData(t, role.MaxDataConnections, nil)
	expect(t, "KILL_HELPERS", h.call(t, role.VerbKillHelpers, nil), pb.Status_NOT_IMPLEMENTED, role.ReasonNotImplemented)
	expect(t, "IDENTIFY", h.call(t, role.VerbIdentify, nil), pb.Status_OK, "")
	expect(t, "KILL_LEAF", h.call(t, role.VerbKillLeaf, nil), pb.Status_NOT_IMPLEMENTED, role.ReasonNotImplemented)
	expect(t, "a 13th WAIT", h.call(t, role.VerbWait, nil), pb.Status_BUSY, role.ReasonControlReserved)
	expect(t, "RESERVE_SLOT", h.call(t, role.VerbReserveSlot, nil), pb.Status_BUSY, role.ReasonControlReserved)
	for _, r := range release() {
		expect(t, "parked WAIT", r, pb.Status_NOT_IMPLEMENTED, role.ReasonNotImplemented)
	}
	expect(t, "WAIT after release", h.call(t, role.VerbWait, nil), pb.Status_NOT_IMPLEMENTED, role.ReasonNotImplemented)
}

// TestServerRateLimit: IDENTIFY is served up to its burst, then refused as
// rate limited until the bucket refills; a rate-limited request gets no
// record of its own and is counted.
func TestServerRateLimit(t *testing.T) {
	h := start(t, role.Scope, nil)
	rate, _ := role.RateLimit(role.VerbIdentify)
	for i := 0; i < rate.Burst; i++ {
		expect(t, "within the burst", h.call(t, role.VerbIdentify, nil), pb.Status_OK, "")
	}
	expect(t, "over the burst", h.call(t, role.VerbIdentify, nil), pb.Status_BUSY, role.ReasonRateLimited)
	if n := len(h.logs.records(msgRequest)); n != rate.Burst {
		t.Errorf("%d request records, want %d (the rate-limited request has none)", n, rate.Burst)
	}
	h.clock.add(time.Second)
	for i := 0; i < rate.PerSec; i++ {
		expect(t, "after a second", h.call(t, role.VerbIdentify, nil), pb.Status_OK, "")
	}
	expect(t, "over the rate", h.call(t, role.VerbIdentify, nil), pb.Status_BUSY, role.ReasonRateLimited)
	// Another verb has its own bucket: ENSURE_SCOPE is served up to its
	// own (low) burst while IDENTIFY's is empty, then refused.
	for i := 0; i < role.EnsureScopeRate.Burst; i++ {
		expect(t, "ENSURE_SCOPE", h.call(t, role.VerbEnsureScope, nil), pb.Status_NOT_IMPLEMENTED, role.ReasonNotImplemented)
	}
	expect(t, "ENSURE_SCOPE over its burst", h.call(t, role.VerbEnsureScope, nil), pb.Status_BUSY, role.ReasonRateLimited)
	h.s.auditor.Summary()
	sums := h.logs.records(msgSummary)
	if len(sums) != 1 {
		t.Fatalf("%d summaries", len(sums))
	}
	if got := asMap(sums[0]["rate_limited"])["IDENTIFY"]; got != float64(2) {
		t.Errorf("rate_limited IDENTIFY = %v, want 2", got)
	}
}

// TestServerAuditOnePerRequest: every answered request has exactly one
// record carrying the peer's pid, start time, cgroup and label, the verb,
// the status and a per-verb message id.
func TestServerAuditOnePerRequest(t *testing.T) {
	h := start(t, role.VMM, nil)
	p := agentPeer()
	p.Label = "lbl"
	h.peers.set(p, nil)
	h.call(t, role.VerbIdentify, nil)
	h.call(t, role.VerbCreateLeaf, nil)
	h.call(t, role.VerbRelabel, nil)
	recs := h.logs.records(msgRequest)
	if len(recs) != 3 {
		t.Fatalf("%d records for 3 requests", len(recs))
	}
	want := []struct{ verb, status string }{{"IDENTIFY", "OK"}, {"CREATE_LEAF", "NOT_IMPLEMENTED"}, {"RELABEL", "VERB_NOT_IN_ROLE"}}
	for i, r := range recs {
		if r["verb"] != want[i].verb || r["status"] != want[i].status || r["audit"] != true || r["peer_pid"] != float64(1234) ||
			r["peer_start_time"] != float64(99) || r["peer_label"] != "lbl" || r["peer_cgroup"] != peercred.UnitCgroupPath(agentUnit) ||
			len(fmt.Sprint(r["request_id"])) != 32 {
			t.Errorf("record %d = %v", i, r)
		}
		if id, _ := r["message_id"].(string); len(id) != 32 {
			t.Errorf("record %d: message id %q", i, id)
		}
	}
	if recs[0]["message_id"] == recs[1]["message_id"] {
		t.Error("two verbs share a message id")
	}
}

// TestServerAuditStateChangingUnsampled: once the audit budget is spent,
// cheap requests and every refusal before a verb's handler (a state-changing
// verb outside the role, or refused for the control lane, included) are
// suppressed and counted, while every state-changing request that reaches
// its handler is still logged.
func TestServerAuditStateChangingUnsampled(t *testing.T) {
	saved := auditBudget
	auditBudget = role.Rate{PerSec: 1, Burst: 3}
	t.Cleanup(func() { auditBudget = saved })
	h := start(t, role.VMM, nil)
	for i := 0; i < 5; i++ {
		h.call(t, role.VerbScanVMM, nil)
	}
	if n := len(h.logs.records(msgRequest)); n != 3 {
		t.Fatalf("%d records of cheap requests, want the budget of 3", n)
	}
	h.call(t, role.VerbCreateLeaf, nil)  // state-changing, reaches its handler
	h.call(t, role.VerbRelabel, nil)     // state-changing, refused before (not in role)
	h.call(t, role.VerbReserveSlot, nil) // state-changing, reaches its handler
	recs := h.logs.records(msgRequest)
	if len(recs) != 5 {
		t.Fatalf("%d records, want 5: a dispatched state-changing request was suppressed, or a refusal was not", len(recs))
	}
	for i, verb := range []string{"CREATE_LEAF", "RESERVE_SLOT"} {
		if recs[3+i]["verb"] != verb {
			t.Errorf("record %d = %v, want %s", 3+i, recs[3+i]["verb"], verb)
		}
	}
	h.s.auditor.Summary()
	sum := h.logs.records(msgSummary)
	if len(sum) != 1 || sum[0]["suppressed"] != float64(3) || asMap(sum[0]["refused"])["RELABEL/VERB_NOT_IN_ROLE"] != float64(1) {
		t.Errorf("summary = %v, want 3 suppressed and the refusal counted", sum)
	}
	// A state-changing request refused for the control lane changed
	// nothing: it is audited within the budget, not always.
	h2, release := heldData(t, role.MaxDataConnections, nil)
	recsBefore := len(h2.logs.records(msgRequest))
	h2.call(t, role.VerbReserveSlot, nil)
	if got := h2.logs.records(msgRequest); len(got) != recsBefore+1 || got[len(got)-1]["reason"] != role.ReasonControlReserved {
		t.Errorf("the BUSY refusal within the budget was not logged")
	}
	release()
}

// TestServerAuditPeerRefusalBudget: refusals of the peer before decoding
// keep a budget of their own, so a flood of other requests does not hide
// them.
func TestServerAuditPeerRefusalBudget(t *testing.T) {
	saved := auditBudget
	auditBudget = role.Rate{PerSec: 1, Burst: 2}
	t.Cleanup(func() { auditBudget = saved })
	h := start(t, role.VMM, nil)
	for i := 0; i < 4; i++ {
		h.call(t, role.VerbScanVMM, nil)
	}
	before := len(h.logs.records(msgRequest))
	p := agentPeer()
	p.UID = 1000
	h.peers.set(p, nil)
	expect(t, "impersonation", h.call(t, role.VerbIdentify, nil), pb.Status_PEER_REFUSED, role.ReasonUID)
	recs := h.logs.records(msgRequest)
	if len(recs) != before+1 || recs[len(recs)-1]["reason"] != role.ReasonUID || recs[len(recs)-1]["peer_uid"] != float64(1000) {
		t.Errorf("the peer refusal was suppressed with the other records: %d -> %d", before, len(recs))
	}
}

// TestServerRateLimitStateChanging: each state-changing verb has its own
// bucket; a request over it is answered BUSY, gets no record (it changed
// nothing) and is counted; another state-changing verb is unaffected.
func TestServerRateLimitStateChanging(t *testing.T) {
	h := start(t, role.VMM, nil)
	rate := role.StateChangingRate
	for i := 0; i < rate.Burst; i++ {
		expect(t, "within the burst", h.call(t, role.VerbCreateLeaf, nil), pb.Status_NOT_IMPLEMENTED, role.ReasonNotImplemented)
	}
	expect(t, "over the burst", h.call(t, role.VerbCreateLeaf, nil), pb.Status_BUSY, role.ReasonRateLimited)
	if n := len(h.logs.records(msgRequest)); n != rate.Burst {
		t.Errorf("%d records, want %d: a rate-limited request was logged", n, rate.Burst)
	}
	expect(t, "another verb", h.call(t, role.VerbKillLeaf, nil), pb.Status_NOT_IMPLEMENTED, role.ReasonNotImplemented)
	h.clock.add(time.Second)
	for i := 0; i < rate.PerSec; i++ {
		expect(t, "after a second", h.call(t, role.VerbCreateLeaf, nil), pb.Status_NOT_IMPLEMENTED, role.ReasonNotImplemented)
	}
	expect(t, "over the rate", h.call(t, role.VerbCreateLeaf, nil), pb.Status_BUSY, role.ReasonRateLimited)
	h.s.auditor.Summary()
	sums := h.logs.records(msgSummary)
	if len(sums) != 1 || asMap(sums[0]["rate_limited"])["CREATE_LEAF"] != float64(2) {
		t.Errorf("summary = %v, want 2 rate-limited CREATE_LEAF", sums)
	}
}

// TestServerSummary: the summary counts served, refused (by status) and
// rate-limited requests per verb, and starts a new period.
func TestServerSummary(t *testing.T) {
	h := start(t, role.Scope, nil)
	h.call(t, role.VerbIdentify, nil)
	h.call(t, role.VerbIdentify, nil)
	h.call(t, role.VerbWait, nil)
	h.clock.add(time.Minute)
	h.s.auditor.Summary()
	h.s.auditor.Summary()
	sums := h.logs.records(msgSummary)
	if len(sums) != 2 {
		t.Fatalf("%d summaries", len(sums))
	}
	s := sums[0]
	if asMap(s["served"])["IDENTIFY"] != float64(2) || asMap(s["refused"])["WAIT/VERB_NOT_IN_ROLE"] != float64(1) ||
		s["message_id"] != summaryMessageID || s["period_s"] != float64(60) || s["role"] != "scope" {
		t.Errorf("summary = %v", s)
	}
	if len(asMap(sums[1]["served"])) != 0 {
		t.Errorf("second summary did not start a new period: %v", sums[1])
	}
}

// TestServerFUSEDescriptorsClosedAside: a received descriptor on FUSE
// (whose close may block on its daemon) is closed by the closer, not in
// the connection, and is closed all the same.
func TestServerFUSEDescriptorsClosedAside(t *testing.T) {
	closed := make(chan int, 16)
	h := start(t, role.VMM, func(o *Options) {
		o.isFUSE = func(int) bool { return true }
		o.closedFD = func(fd int) { closed <- fd }
	})
	send := pipes(t, 2)
	before := refs(t, send)
	expect(t, "IDENTIFY with FUSE descriptors", h.call(t, role.VerbIdentify, send), pb.Status_BAD_REQUEST, role.ReasonUnexpectedFDs)
	for i := 0; i < len(send); i++ {
		select {
		case <-closed:
		case <-time.After(10 * time.Second):
			t.Fatalf("the closer closed %d of %d descriptors", i, len(send))
		}
	}
	if after := refs(t, send); after != before {
		t.Errorf("open descriptors %d -> %d", before, after)
	}
	// A pipe is not on FUSE.
	if onFUSE(send[0]) {
		t.Error("a pipe reads as FUSE")
	}
}

// TestServerConnectionBudget: with 16 connections held (silent peers), a
// 17th is refused BUSY (lanes_full) without blocking the accept loop, and
// once the holders go the helper serves again.
func TestServerConnectionBudget(t *testing.T) {
	accepted := make(chan struct{}, 64)
	released := make(chan struct{}, 64)
	h := start(t, role.VMM, func(o *Options) {
		o.FirstMessageTimeout = 5 * time.Second
		o.accepted = func() { accepted <- struct{}{} }
		o.released = func() { released <- struct{}{} }
	})
	dial := func() *net.UnixConn {
		c, err := net.DialUnix("unixpacket", nil, &net.UnixAddr{Name: h.path, Net: "unixpacket"})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	wait := func(ch chan struct{}, n int, what string) {
		for i := 0; i < n; i++ {
			select {
			case <-ch:
			case <-time.After(10 * time.Second):
				t.Fatalf("only %d of %d connections %s", i, n, what)
			}
		}
	}
	var holders []*net.UnixConn
	for i := 0; i < role.MaxConnections; i++ {
		holders = append(holders, dial())
	}
	wait(accepted, role.MaxConnections, "accepted")
	over := dial()
	defer func() { _ = over.Close() }()
	_ = over.SetDeadline(time.Now().Add(2 * time.Second))
	msg, _, err := wire.Recv(over, wire.MaxResponse, 0)
	if err != nil {
		t.Fatalf("the 17th connection got no answer: %v", err)
	}
	resp, err := wire.DecodeResponse(msg)
	if err != nil {
		t.Fatal(err)
	}
	expect(t, "17th connection", resp, pb.Status_BUSY, role.ReasonLanesFull)
	for _, c := range holders {
		_ = c.Close()
	}
	wait(released, role.MaxConnections, "released")
	expect(t, "after the holders left", h.call(t, role.VerbIdentify, nil), pb.Status_OK, "")
}

// TestServerFirstMessageTimeout: a peer that connects and sends nothing
// is answered BAD_REQUEST and loses its slot after the short first-message
// wait, not after a verb's deadline.
func TestServerFirstMessageTimeout(t *testing.T) {
	h := start(t, role.Scope, func(o *Options) { o.FirstMessageTimeout = 50 * time.Millisecond })
	c, err := net.DialUnix("unixpacket", nil, &net.UnixAddr{Name: h.path, Net: "unixpacket"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	begin := time.Now()
	_ = c.SetDeadline(begin.Add(role.DefaultDeadline))
	msg, _, err := wire.Recv(c, wire.MaxResponse, 0)
	if err != nil {
		t.Fatalf("no answer to a silent connection: %v", err)
	}
	resp, err := wire.DecodeResponse(msg)
	if err != nil {
		t.Fatal(err)
	}
	expect(t, "silent peer", resp, pb.Status_BAD_REQUEST, role.ReasonDecode)
	if d := time.Since(begin); d >= role.DefaultDeadline {
		t.Errorf("the silent connection was held %v", d)
	}
}

// TestTemporaryAcceptError: descriptor, buffer and memory shortages and
// aborted connections are retried; anything else ends Serve.
func TestTemporaryAcceptError(t *testing.T) {
	for _, e := range []error{unix.EMFILE, unix.ENFILE, unix.ENOBUFS, unix.ENOMEM, unix.ECONNABORTED} {
		if !temporaryAcceptError(&net.OpError{Op: "accept", Err: os.NewSyscallError("accept4", e)}) {
			t.Errorf("%v is not retried", e)
		}
	}
	for _, e := range []error{unix.EBADF, unix.EINVAL, unix.ENOTSOCK, errors.New("x")} {
		if temporaryAcceptError(&net.OpError{Op: "accept", Err: e}) {
			t.Errorf("%v is retried", e)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if waitBackoff(ctx, time.Hour) {
		t.Error("waitBackoff outlived its context")
	}
	if !waitBackoff(context.Background(), time.Millisecond) {
		t.Error("waitBackoff did not wait")
	}
}

// TestListenerFrom: exactly one listening SOCK_SEQPACKET socket for this
// pid is accepted.
func TestListenerFrom(t *testing.T) {
	dir := t.TempDir()
	fdOf := func(network string) int {
		l, err := net.ListenUnix(network, &net.UnixAddr{Name: filepath.Join(dir, network), Net: network})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = l.Close() })
		f, err := l.File()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = f.Close() })
		fd, err := unix.Dup(int(f.Fd()))
		if err != nil {
			t.Fatal(err)
		}
		return fd
	}
	env := func(pid, n string) func(string) string {
		return func(k string) string {
			switch k {
			case envListenPID:
				return pid
			case envListenFDs:
				return n
			}
			return ""
		}
	}
	pid := os.Getpid()
	ps := strconv.Itoa(pid)
	ok := fdOf("unixpacket")
	l, err := listenerFrom(env(ps, "1"), pid, ok)
	if err != nil {
		t.Fatalf("listenerFrom: %v", err)
	}
	_ = l.Close()
	stream := fdOf("unix")
	defer func() { _ = unix.Close(stream) }()
	for _, tc := range []struct {
		name string
		env  func(string) string
		fd   int
	}{
		{"other pid", env(strconv.Itoa(pid+1), "1"), stream},
		{"two sockets", env(ps, "2"), stream},
		{"none", env(ps, ""), stream},
		{"stream socket", env(ps, "1"), stream},
	} {
		if _, err := listenerFrom(tc.env, pid, tc.fd); err == nil {
			t.Errorf("%s accepted", tc.name)
		}
	}
}
