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
	"context"
	"errors"
	"os"
	"sync/atomic"
	"testing"

	"golang.org/x/sys/unix"

	pb "github.com/projectbeskar/virtrigaud/internal/agent/hostsup/hostsuppb"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/layout"
)

// TestClientVMSpawn: a VMM spawn names its VM leaf and bound uid, carries no
// reservation or limits and needs no operation id; the answer must be for
// that uid with a pidfd of the process it names; malformed requests are
// refused before anything is sent.
func TestClientVMSpawn(t *testing.T) {
	var vmUID atomic.Uint32
	vmUID.Store(1000007)
	var answerPID atomic.Int32
	answerPID.Store(int32(os.Getpid())) // #nosec G115 -- a pid
	s := &slotHelper{respond: func(req *pb.Request) (*pb.Response, int) {
		if req.GetCreateLeaf() != nil {
			return &pb.Response{Status: pb.Status_OK, Result: &pb.Response_Leaf{Leaf: &pb.LeafInfo{CgroupId: 7, VmUid: 1000007}}}, 0
		}
		return &pb.Response{Status: pb.Status_OK, Result: &pb.Response_Started{Started: &pb.Started{
			Pid: answerPID.Load(), StartTime: 9, VmUid: vmUID.Load(),
			Readiness: &pb.ReadinessReport{FilterId: "cloud-hypervisor/1", LandlockAbi: 6, PostExecSampled: true},
		}}}, 1
	}}
	c := slotClient(t, s)
	ctx := context.Background()
	li, err := c.CreateLeaf(ctx, 42, layout.KindVM, "vm-a", LeafLimits{MemoryMax: 4 << 30})
	if err != nil || li.VMUID != 1000007 || li.CgroupID != 7 {
		t.Fatalf("leaf %+v %v", li, err)
	}
	var p [2]int
	if err := unix.Pipe2(p[:], unix.O_CLOEXEC); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(p[0]); _ = unix.Close(p[1]) }()
	req := SpawnRequest{VM: "vm-a", VMUID: li.VMUID, Gen: 42, Profile: pb.Profile_PROFILE_CLOUD_HYPERVISOR, ProfileVersion: 1,
		Params: []SpawnParam{{Slot: 0, Number: 2}, {Slot: 1, Number: 1024}}, Stdout: p[1], Stderr: p[1], Files: []int{p[1], p[1], p[1]}}
	st, err := c.Spawn(ctx, req)
	if err != nil || st.VMUID != 1000007 || st.SlotUID != 0 || st.PidFD < 0 || st.StartTime != 9 {
		t.Fatalf("started %+v %v", st, err)
	}
	_ = unix.Close(st.PidFD)
	last, n := s.seen()
	sp := last.GetSpawn()
	if n != 5 || sp.GetKind() != pb.LeafKind_LEAF_KIND_VM || sp.GetLeaf() != "vm-a" || sp.GetVmUid() != 1000007 ||
		len(sp.GetReservationId()) != 0 || sp.GetLimits() != nil || len(last.GetOpId()) != 0 || last.GetScopeGeneration() != 42 ||
		sp.GetFdCount() != 5 {
		t.Fatalf("spawn request %v with %d descriptors", last, n)
	}
	vmUID.Store(1000008)
	if _, err := c.Spawn(ctx, req); !errors.Is(err, ErrProtocol) {
		t.Errorf("an answer for another uid: %v", err)
	}
	vmUID.Store(1000007)
	answerPID.Store(1)
	if _, err := c.Spawn(ctx, req); !errors.Is(err, ErrProtocol) {
		t.Errorf("a pidfd of another pid: %v", err)
	}
	for name, mod := range map[string]func(r *SpawnRequest){
		"bad name":    func(r *SpawnRequest) { r.VM = "VM_A" },
		"reservation": func(r *SpawnRequest) { r.ReservationID = make([]byte, 16) },
		"limits":      func(r *SpawnRequest) { r.Limits = LeafLimits{MemoryMax: 1} },
		"no uid":      func(r *SpawnRequest) { r.VMUID = 0 },
		"short op":    func(r *SpawnRequest) { r.Op = []byte{1} },
	} {
		r := req
		mod(&r)
		before, _ := s.seen()
		if _, err := c.Spawn(ctx, r); err == nil {
			t.Errorf("%s: sent", name)
		}
		if after, _ := s.seen(); after != before {
			t.Errorf("%s: a request reached the helper", name)
		}
	}
}
