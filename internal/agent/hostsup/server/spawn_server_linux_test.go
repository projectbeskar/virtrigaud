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
	"errors"
	"net"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"
	"golang.org/x/sys/unix"

	pb "github.com/projectbeskar/virtrigaud/internal/agent/hostsup/hostsuppb"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/role"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/wire"
)

// exchangeOn sends req (with fds) on a new connection to path and returns
// the response and the descriptors that came with it.
func exchangeOn(t *testing.T, path string, req *pb.Request, fds []int) (*pb.Response, []int) {
	t.Helper()
	resp, got, err := tryExchange(path, req, fds)
	if err != nil {
		t.Fatal(err)
	}
	return resp, got
}

// tryExchange is exchangeOn returning errors, for use off the test
// goroutine.
func tryExchange(path string, req *pb.Request, fds []int) (*pb.Response, []int, error) {
	id := make([]byte, 16)
	if _, err := rand.Read(id); err != nil {
		return nil, nil, err
	}
	req.RequestId = id
	b, err := wire.EncodeRequest(req)
	if err != nil {
		return nil, nil, err
	}
	c, err := net.DialUnix("unixpacket", nil, &net.UnixAddr{Name: path, Net: "unixpacket"})
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = c.Close() }()
	_ = c.SetDeadline(time.Now().Add(30 * time.Second))
	if err := wire.Send(c, b, fds); err != nil {
		return nil, nil, err
	}
	msg, got, err := wire.Recv(c, wire.MaxResponse, 2)
	if err != nil {
		return nil, nil, err
	}
	resp, err := wire.DecodeResponse(msg)
	if err != nil {
		wire.CloseFDs(got)
		return nil, nil, err
	}
	if !bytes.Equal(resp.GetRequestId(), id) {
		wire.CloseFDs(got)
		return nil, nil, errors.New("a response for another request")
	}
	return resp, got, nil
}

// slotReqs builds the slot verbs' requests.
func reserveReq(op []byte) *pb.Request {
	return &pb.Request{OpId: op, Verb: &pb.Request_ReserveSlot{ReserveSlot: &pb.ReserveSlot{}}}
}

func waitReq(op []byte, ms uint32) *pb.Request {
	return &pb.Request{OpId: op, Verb: &pb.Request_Wait{Wait: &pb.Wait{TimeoutMs: ms}}}
}

func spawnRequest(op []byte, gen uint64, sp *pb.Spawn) *pb.Request {
	return &pb.Request{OpId: op, ScopeGeneration: gen, Verb: &pb.Request_Spawn{Spawn: sp}}
}

// TestServerSpawnReturnsPidfd: through the socket, RESERVE_SLOT, SPAWN
// with its descriptors, and WAIT: the started answer carries exactly one
// descriptor (the pidfd), a refused SPAWN none, and WAIT the exit status;
// the helper keeps none of the request's descriptors. KILL_HELPERS then
// releases the slot.
func TestServerSpawnReturnsPidfd(t *testing.T) {
	sh := newSpawnHarness(t, nil)
	sh.b.o.LauncherSHA256 = bytes.Repeat([]byte{7}, 32)
	h := start(t, role.VMM, func(o *Options) { o.VMM = &VMMOptions{}; o.vmmBackend = sh.b })
	op := testOpID(1)
	resp, fds := exchangeOn(t, h.path, reserveReq(op), nil)
	expect(t, "reserve", resp, pb.Status_OK, "")
	slot := resp.GetSlot()
	if slot.GetSlotUid() != sh.cfg.SlotUIDs.Base || len(fds) != 0 {
		t.Fatalf("slot %v fds %v", slot, fds)
	}
	sfds := sh.spawnFDs()
	before := refs(t, sfds)
	resp, fds = exchangeOn(t, h.path, spawnRequest(op, sh.gen, spawnReq(op, slot.GetReservationId(), len(sfds))), sfds)
	expect(t, "spawn", resp, pb.Status_OK, "")
	if len(fds) != 1 {
		t.Fatalf("the started answer carries %d descriptors, want the pidfd", len(fds))
	}
	var st unix.Stat_t
	if err := unix.Fstat(fds[0], &st); err != nil {
		t.Errorf("the pidfd: %v", err)
	}
	_ = unix.Close(fds[0])
	if resp.GetStarted().GetSlotUid() != slot.GetSlotUid() || resp.GetStarted().GetPid() != 40001 {
		t.Errorf("started %v", resp.GetStarted())
	}
	if got := refs(t, sfds); got != before {
		t.Errorf("the helper holds %d of the request's descriptors", got-before)
	}
	// A second SPAWN of the used reservation: refused, no descriptor.
	resp, fds = exchangeOn(t, h.path, spawnRequest(op, sh.gen, spawnReq(op, slot.GetReservationId(), len(sfds))), sfds)
	expect(t, "again", resp, pb.Status_NO_RESERVATION, role.ReasonReservation)
	if len(fds) != 0 {
		t.Errorf("a refusal carries %d descriptors", len(fds))
	}
	resp, _ = exchangeOn(t, h.path, waitReq(op, 10), nil)
	expect(t, "wait running", resp, pb.Status_OK, "")
	if resp.GetWait().GetExited() {
		t.Error("exited while running")
	}
	sh.l.exitChild(40001, &pb.WaitResult{Exited: true, ExitCode: 4})
	for range 2 {
		resp, _ = exchangeOn(t, h.path, waitReq(op, 5000), nil)
		expect(t, "wait exited", resp, pb.Status_OK, "")
		if w := resp.GetWait(); !w.GetExited() || w.GetExitCode() != 4 {
			t.Errorf("wait %v", w)
		}
	}
	resp, _ = exchangeOn(t, h.path, &pb.Request{ScopeGeneration: sh.gen, Verb: &pb.Request_KillHelpers{KillHelpers: &pb.KillHelpers{OpId: op}}}, nil)
	expect(t, "kill helpers", resp, pb.Status_OK, "")
	resp, _ = exchangeOn(t, h.path, waitReq(op, 0), nil)
	expect(t, "wait released", resp, pb.Status_NO_RESERVATION, role.ReasonReservation)
	// The identity names the pinned launcher digest.
	resp, _ = exchangeOn(t, h.path, &pb.Request{Verb: &pb.Request_Identify{Identify: &pb.Identify{}}}, nil)
	if !bytes.Equal(resp.GetIdentity().GetLauncherSha256(), sh.b.o.LauncherSHA256) {
		t.Errorf("identity %v", resp.GetIdentity())
	}
}

// restartServer runs a vmm server over its own duplicate of a shared
// listening socket (as each start of a socket-activated unit gets one).
type restartServer struct {
	done chan error
	stop context.CancelFunc
}

func runVMMServer(t *testing.T, shared *net.UnixListener, sh *spawnHarness, drainMax time.Duration) *restartServer {
	t.Helper()
	f, err := shared.File()
	if err != nil {
		t.Fatal(err)
	}
	l, err := net.FileListener(f)
	_ = f.Close()
	if err != nil {
		t.Fatal(err)
	}
	ul, ok := l.(*net.UnixListener)
	if !ok {
		t.Fatal("not a UNIX listener")
	}
	s, err := New(Options{
		Role: role.VMM, Config: sh.cfg, Listener: ul, Peers: &fakePeers{peer: agentPeer()}, CgroupRoot: "/nonexistent",
		Inode:          func(string) (uint64, bool, error) { return 0, false, nil },
		SELinuxEnabled: func() bool { return false },
		Log:            funcr.New(func(string, string) {}, funcr.Options{}),
		Notifier:       noNotify{}, Version: "test", SeccompFilters: 1,
		VMM: &VMMOptions{}, vmmBackend: sh.b, drainMax: drainMax,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	r := &restartServer{done: make(chan error, 1), stop: cancel}
	go func() { r.done <- s.Serve(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-r.done:
		case <-time.After(10 * time.Second):
			t.Error("a server did not stop")
		}
	})
	return r
}

func (r *restartServer) result(t *testing.T, within time.Duration) (error, bool) {
	t.Helper()
	select {
	case err := <-r.done:
		r.done <- err
		return err, true
	case <-time.After(within):
		return nil, false
	}
}

// TestServerRestartAfterBinaryChange: a SPAWN that finds the helper's
// binary changed is answered (LAUNCHER_UNVERIFIED), then the server drains
// and Serve returns ErrRestart (exit status 3). The listening socket stays
// with its owner, so a request sent meanwhile queues and is answered by the
// next server on the same socket: the socket-activation restart.
func TestServerRestartAfterBinaryChange(t *testing.T) {
	sh := newSpawnHarness(t, nil)
	path := filepath.Join(t.TempDir(), "vmm.sock")
	shared, err := net.ListenUnix("unixpacket", &net.UnixAddr{Name: path, Net: "unixpacket"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = shared.Close() })
	first := runVMMServer(t, shared, sh, time.Minute)
	op := testOpID(1)
	resp, _ := exchangeOn(t, path, reserveReq(op), nil)
	expect(t, "reserve", resp, pb.Status_OK, "")
	sh.self.set(true)
	sfds := sh.spawnFDs()
	resp, _ = exchangeOn(t, path, spawnRequest(op, sh.gen, spawnReq(op, resp.GetSlot().GetReservationId(), len(sfds))), sfds)
	expect(t, "spawn after the change", resp, pb.Status_LAUNCHER_UNVERIFIED, role.ReasonHelperChanged)
	err, ok := first.result(t, 10*time.Second)
	if !ok || !errors.Is(err, ErrRestart) {
		t.Fatalf("Serve: %v (returned %v), want ErrRestart", err, ok)
	}
	// A request queued on the socket while no helper runs is answered by
	// the next start.
	type answer struct {
		resp *pb.Response
		err  error
	}
	got := make(chan answer, 1)
	go func() {
		r, _, err := tryExchange(path, &pb.Request{Verb: &pb.Request_Identify{Identify: &pb.Identify{}}}, nil)
		got <- answer{r, err}
	}()
	select {
	case <-got:
		t.Fatal("answered with no helper running")
	case <-time.After(100 * time.Millisecond):
	}
	next := newSpawnHarness(t, nil)
	runVMMServer(t, shared, next, time.Minute)
	select {
	case a := <-got:
		if a.err != nil {
			t.Fatal(a.err)
		}
		expect(t, "queued identify", a.resp, pb.Status_OK, "")
	case <-time.After(10 * time.Second):
		t.Fatal("the queued request was not answered by the restarted helper")
	}
}

// TestServerDrainWaitsForWorkloads: a draining helper keeps serving its
// running workload (WAIT, KILL) and exits only once it exited and its
// status was collected; a drain that outlives its maximum exits anyway.
func TestServerDrainWaitsForWorkloads(t *testing.T) {
	sh := newSpawnHarness(t, nil)
	path := filepath.Join(t.TempDir(), "vmm.sock")
	shared, err := net.ListenUnix("unixpacket", &net.UnixAddr{Name: path, Net: "unixpacket"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = shared.Close() })
	srv := runVMMServer(t, shared, sh, time.Minute)
	op := testOpID(1)
	resp, _ := exchangeOn(t, path, reserveReq(op), nil)
	sfds := sh.spawnFDs()
	resp, fds := exchangeOn(t, path, spawnRequest(op, sh.gen, spawnReq(op, resp.GetSlot().GetReservationId(), len(sfds))), sfds)
	expect(t, "spawn", resp, pb.Status_OK, "")
	for _, fd := range fds {
		_ = unix.Close(fd)
	}
	sh.mu.Lock()
	sh.launcherErr = ErrLauncherUnverified
	sh.mu.Unlock()
	next := sh.cfg.SlotUIDs.Base + 1
	sh.setACL(func(int) ([]byte, error) { return aclBytes(next), nil })
	op2 := testOpID(2)
	resp, _ = exchangeOn(t, path, reserveReq(op2), nil)
	sfds = sh.spawnFDs()
	resp, _ = exchangeOn(t, path, spawnRequest(op2, sh.gen, spawnReq(op2, resp.GetSlot().GetReservationId(), len(sfds))), sfds)
	expect(t, "launcher changed", resp, pb.Status_LAUNCHER_UNVERIFIED, role.ReasonLauncherDigest)
	resp, _ = exchangeOn(t, path, reserveReq(testOpID(3)), nil)
	expect(t, "reserve while draining", resp, pb.Status_BUSY, role.ReasonDraining)
	if _, done := srv.result(t, 200*time.Millisecond); done {
		t.Fatal("exited with a workload running")
	}
	sh.l.exitChild(40001, &pb.WaitResult{Exited: true, ExitCode: 0})
	if _, done := srv.result(t, 200*time.Millisecond); done {
		t.Fatal("exited before the status was collected")
	}
	resp, _ = exchangeOn(t, path, waitReq(op, 5000), nil)
	expect(t, "collect", resp, pb.Status_OK, "")
	if err, ok := srv.result(t, 10*time.Second); !ok || !errors.Is(err, ErrRestart) {
		t.Fatalf("Serve: %v (returned %v)", err, ok)
	}

	// Past the drain maximum, an uncollected workload does not hold the
	// restart.
	sh2 := newSpawnHarness(t, nil)
	path2 := filepath.Join(t.TempDir(), "vmm2.sock")
	shared2, err := net.ListenUnix("unixpacket", &net.UnixAddr{Name: path2, Net: "unixpacket"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = shared2.Close() })
	srv2 := runVMMServer(t, shared2, sh2, 100*time.Millisecond)
	resp, _ = exchangeOn(t, path2, reserveReq(op), nil)
	sfds = sh2.spawnFDs()
	resp, fds = exchangeOn(t, path2, spawnRequest(op, sh2.gen, spawnReq(op, resp.GetSlot().GetReservationId(), len(sfds))), sfds)
	expect(t, "spawn 2", resp, pb.Status_OK, "")
	for _, fd := range fds {
		_ = unix.Close(fd)
	}
	sh2.b.startDrain()
	if err, ok := srv2.result(t, 10*time.Second); !ok || !errors.Is(err, ErrRestart) {
		t.Fatalf("Serve past the drain maximum: %v (returned %v)", err, ok)
	}
	sh2.l.exitChild(40001, &pb.WaitResult{Exited: true})
}
