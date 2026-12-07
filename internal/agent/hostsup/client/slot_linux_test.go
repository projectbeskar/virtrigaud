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

package client

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	pb "github.com/projectbeskar/virtrigaud/internal/agent/hostsup/hostsuppb"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/role"
)

// slotHelper is a fake vmm role for the slot verbs.
type slotHelper struct {
	mu      sync.Mutex
	last    *pb.Request
	gotFDs  int
	respond func(req *pb.Request) (*pb.Response, int)
	// reaped makes the answer's pidfd one of a child already reaped.
	reaped atomic.Bool
}

// reapedPidfd returns a pidfd of a child process that has exited and been
// reaped.
func reapedPidfd() int {
	cmd := exec.Command("true")
	if err := cmd.Start(); err != nil {
		return -1
	}
	fd, err := unix.PidfdOpen(cmd.Process.Pid, 0)
	_ = cmd.Wait()
	if err != nil {
		return -1
	}
	return fd
}

func (s *slotHelper) answer(_ role.Role, req *pb.Request, fds []int) (*pb.Response, []int) {
	s.mu.Lock()
	s.last, s.gotFDs = req, len(fds)
	s.mu.Unlock()
	for _, fd := range fds {
		_ = unix.Close(fd)
	}
	resp, n := s.respond(req)
	resp.RequestId = req.GetRequestId()
	var out []int
	for range n {
		if s.reaped.Load() {
			out = append(out, reapedPidfd())
			continue
		}
		// A pidfd of this test process stands for the workload's.
		fd, _ := unix.PidfdOpen(os.Getpid(), 0)
		out = append(out, fd)
	}
	return resp, out
}

// seen returns the last request and its descriptor count.
func (s *slotHelper) seen() (*pb.Request, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.last, s.gotFDs
}

func slotClient(t *testing.T, s *slotHelper) *Client {
	t.Helper()
	f := startFakeFDs(t, s.answer)
	uid0, label := rootServer("")
	return New(Options{Dir: f.dir, ExpectedDigest: digest, ServerUID: uid0, ServerLabel: label})
}

// TestClientWorkloads: RESERVE_SLOT, SPAWN (with stdout, stderr and the
// profile's descriptors; the answer's pidfd is the caller's) and WAIT go to
// the vmm role with the operation id; an answer without its pidfd, or a
// refusal carrying descriptors, is a protocol error.
func TestClientWorkloads(t *testing.T) {
	op := bytes.Repeat([]byte{3}, 16)
	rid := bytes.Repeat([]byte{9}, 16)
	var pidfds atomic.Int32
	pidfds.Store(1)
	var answerPID atomic.Int32
	answerPID.Store(int32(os.Getpid())) // #nosec G115 -- a pid
	s := &slotHelper{respond: func(req *pb.Request) (*pb.Response, int) {
		switch {
		case req.GetReserveSlot() != nil:
			return &pb.Response{Status: pb.Status_OK, Result: &pb.Response_Slot{Slot: &pb.SlotInfo{SlotUid: 3000000, ReservationId: rid, ExpiresUnix: 100}}}, 0
		case req.GetSpawn() != nil:
			return &pb.Response{Status: pb.Status_OK, Result: &pb.Response_Started{Started: &pb.Started{
				Pid: answerPID.Load(), StartTime: 5, SlotUid: 3000000, Readiness: &pb.ReadinessReport{FilterId: "selftest/1", LandlockAbi: 6, PostExecSampled: true},
			}}}, int(pidfds.Load())
		case req.GetWait() != nil:
			return &pb.Response{Status: pb.Status_OK, Result: &pb.Response_Wait{Wait: &pb.WaitResult{Exited: true, ExitCode: 2}}}, 0
		}
		return &pb.Response{Status: pb.Status_BAD_REQUEST, Reason: role.ReasonInvalid}, 0
	}}
	c := slotClient(t, s)
	ctx := context.Background()
	slot, err := c.ReserveSlot(ctx, op)
	if err != nil || slot.UID != 3000000 || !bytes.Equal(slot.ReservationID, rid) || slot.Expires.Unix() != 100 {
		t.Fatalf("slot %+v %v", slot, err)
	}
	if last, _ := s.seen(); !bytes.Equal(last.GetOpId(), op) {
		t.Errorf("reserve op %x", last.GetOpId())
	}
	var p [2]int
	if err := unix.Pipe2(p[:], unix.O_CLOEXEC); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(p[0]); _ = unix.Close(p[1]) }()
	req := SpawnRequest{Op: op, Gen: 42, ReservationID: rid, Profile: pb.Profile_PROFILE_SELFTEST, ProfileVersion: 1,
		Params: []SpawnParam{{Slot: 0, Enum: 1, IsEnum: true}, {Slot: 1, Number: 4096}}, Stdout: p[1], Stderr: p[1], Files: []int{p[1], p[1]}}
	st, err := c.Spawn(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if st.PID != answerPID.Load() || st.SlotUID != 3000000 || st.FilterID != "selftest/1" || !st.PostExecSampled || st.PidFD < 0 {
		t.Errorf("started %+v", st)
	}
	_ = unix.Close(st.PidFD)
	last, n := s.seen()
	sp := last.GetSpawn()
	if n != 4 || sp.GetFdCount() != 4 || last.GetScopeGeneration() != 42 || sp.GetLeaf() != "03030303030303030303030303030303" ||
		sp.GetParams()[0].GetEnumValue() != 1 || sp.GetParams()[1].GetNumber() != 4096 || sp.GetKind() != pb.LeafKind_LEAF_KIND_HELPER {
		t.Errorf("spawn request %v with %d descriptors", last, n)
	}
	w, err := c.Wait(ctx, op, time.Hour)
	if err != nil || !w.Exited || w.ExitCode != 2 {
		t.Errorf("wait %+v %v", w, err)
	}
	if last, _ := s.seen(); last.GetWait().GetTimeoutMs() != 30000 {
		t.Errorf("wait timeout %d ms, want capped at 30000", last.GetWait().GetTimeoutMs())
	}
	// A pidfd of another process than the answer names.
	answerPID.Store(1)
	if _, err := c.Spawn(ctx, req); !errors.Is(err, ErrProtocol) {
		t.Errorf("pidfd of another pid: %v", err)
	}
	answerPID.Store(int32(os.Getpid())) // #nosec G115 -- a pid
	// A workload that exited and was reaped before the client read its pidfd
	// (the kernel then reports Pid -1) is still a successful start.
	s.reaped.Store(true)
	st, err = c.Spawn(ctx, req)
	if err != nil || st.PidFD < 0 {
		t.Errorf("reaped workload's pidfd: %+v %v", st, err)
	} else {
		_ = unix.Close(st.PidFD)
	}
	s.reaped.Store(false)
	pidfds.Store(0)
	if _, err := c.Spawn(ctx, req); !errors.Is(err, ErrProtocol) {
		t.Errorf("no pidfd: %v", err)
	}
	if _, err := c.ReserveSlot(ctx, []byte{1}); err == nil {
		t.Error("a short operation id was sent")
	}
	// A refusal with descriptors.
	bad := slotClient(t, &slotHelper{respond: func(*pb.Request) (*pb.Response, int) {
		return &pb.Response{Status: pb.Status_NO_RESERVATION, Reason: role.ReasonReservation}, 1
	}})
	if _, err := bad.Spawn(ctx, req); !errors.Is(err, ErrProtocol) {
		t.Errorf("refusal with a descriptor: %v", err)
	}
	refuse := slotClient(t, &slotHelper{respond: func(*pb.Request) (*pb.Response, int) {
		return &pb.Response{Status: pb.Status_NO_RESERVATION, Reason: role.ReasonReservation}, 0
	}})
	if _, err := refuse.Spawn(ctx, req); !IsStatus(err, pb.Status_NO_RESERVATION, role.ReasonReservation) {
		t.Errorf("refusal: %v", err)
	}
}
