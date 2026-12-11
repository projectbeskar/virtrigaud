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
	"sync"
	"testing"
	"time"

	pb "github.com/projectbeskar/virtrigaud/internal/agent/hostsup/hostsuppb"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/layout"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/role"
)

// recorder answers every request with a canned response and records it.
type recorder struct {
	mu   sync.Mutex
	reqs map[role.Role][]*pb.Request
	resp func(r role.Role, req *pb.Request) *pb.Response
}

func (rc *recorder) answer(r role.Role, req *pb.Request) *pb.Response {
	rc.mu.Lock()
	if rc.reqs == nil {
		rc.reqs = map[role.Role][]*pb.Request{}
	}
	rc.reqs[r] = append(rc.reqs[r], req)
	rc.mu.Unlock()
	resp := rc.resp(r, req)
	resp.RequestId = req.GetRequestId()
	return resp
}

func (rc *recorder) last(r role.Role) *pb.Request {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	l := rc.reqs[r]
	return l[len(l)-1]
}

func vmClient(t *testing.T, rc *recorder) *Client {
	t.Helper()
	f := startFake(t, rc.answer)
	uid0, label := rootServer("")
	return New(Options{Dir: f.dir, ExpectedDigest: digest, ServerUID: uid0, ServerLabel: label})
}

// TestClientScopeVerbs: the scope answers are checked and converted,
// layout entries included; a refusal is a typed status error.
func TestClientScopeVerbs(t *testing.T) {
	boot := bytes.Repeat([]byte{7}, 16)
	rc := &recorder{resp: func(r role.Role, req *pb.Request) *pb.Response {
		if req.GetScopeStatus() != nil {
			return &pb.Response{Status: pb.Status_SCOPE_UNKNOWN, Reason: role.ReasonScopeMissing}
		}
		return &pb.Response{Status: pb.Status_OK, Result: &pb.Response_Scope{Scope: &pb.ScopeInfo{
			BootId: boot, CgroupId: 77, Dropped: []string{"WantsMountsFor"},
			Properties: []*pb.PropertyReadback{{Name: "Slice", Value: "vrtg.slice"}, {Name: layoutAnchor, Value: "present"}, {Name: layoutComplete, Value: "true"}, {Name: layoutMountOrder, Value: "uncovered srv-x.mount"}},
		}}}
	}}
	c := vmClient(t, rc)
	si, err := c.EnsureScope(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if si.MountOrder != "uncovered srv-x.mount" || si.MountOrderCovered() {
		t.Errorf("mount order %q", si.MountOrder)
	}
	if si.CgroupID != 77 || !bytes.Equal(si.BootID[:], boot) || !si.Anchored || !si.LayoutComplete || len(si.Dropped) != 1 || len(si.Properties) != 4 {
		t.Errorf("scope info %+v", si)
	}
	_, err = c.ScopeStatus(context.Background())
	if !IsStatus(err, pb.Status_SCOPE_UNKNOWN, role.ReasonScopeMissing) || IsStatus(err, pb.Status_SCOPE_UNKNOWN, role.ReasonUnreadable) {
		t.Errorf("status: %v", err)
	}

	// An answer without an identity is a protocol error.
	bad := &recorder{resp: func(role.Role, *pb.Request) *pb.Response {
		return &pb.Response{Status: pb.Status_OK, Result: &pb.Response_Scope{Scope: &pb.ScopeInfo{BootId: boot}}}
	}}
	if _, err := vmClient(t, bad).EnsureScope(context.Background()); !errors.Is(err, ErrProtocol) {
		t.Errorf("no cgroup id: %v", err)
	}
}

// TestClientLeafVerbs: every leaf verb goes to the vmm role with the
// generation; the kill wait follows the caller's deadline.
func TestClientLeafVerbs(t *testing.T) {
	rc := &recorder{resp: func(role.Role, *pb.Request) *pb.Response {
		return &pb.Response{Status: pb.Status_OK, Result: &pb.Response_Leaf{Leaf: &pb.LeafInfo{CgroupId: 5, Populated: false}}}
	}}
	c := vmClient(t, rc)
	ctx := context.Background()
	li, err := c.CreateLeaf(ctx, 42, layout.KindHelper, "0123456789abcdef0123456789abcdef", LeafLimits{MemoryMax: 1 << 20, PidsMax: 4})
	if err != nil || li.CgroupID != 5 {
		t.Fatalf("CreateLeaf = %+v, %v", li, err)
	}
	r := rc.last(role.VMM)
	if r.GetScopeGeneration() != 42 || r.GetCreateLeaf().GetKind() != pb.LeafKind_LEAF_KIND_HELPER || r.GetCreateLeaf().GetLimits().GetPidsMax() != 4 {
		t.Errorf("request %v", r)
	}
	dctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	// A VM leaf carries the VM's uid, and the answer must bind that uid.
	if _, err := c.CreateVMLeaf(ctx, 42, "vm-1", LeafLimits{}, 0); err == nil {
		t.Error("a VM leaf without a uid is refused")
	}
	if _, err := c.CreateVMLeaf(ctx, 42, "VM_1", LeafLimits{}, 300001); !errors.Is(err, layout.ErrName) {
		t.Errorf("a bad VM leaf name: %v", err)
	}
	if _, err := c.CreateVMLeaf(ctx, 42, "vm-1", LeafLimits{}, 300001); !errors.Is(err, ErrProtocol) {
		t.Errorf("an answer without the binding: %v", err)
	}
	if r := rc.last(role.VMM).GetCreateLeaf(); r.GetKind() != pb.LeafKind_LEAF_KIND_VM || r.GetVmUid() != 300001 || r.GetName() != "vm-1" {
		t.Errorf("create VM leaf %v", r)
	}
	bound := &recorder{resp: func(role.Role, *pb.Request) *pb.Response {
		return &pb.Response{Status: pb.Status_OK, Result: &pb.Response_Leaf{Leaf: &pb.LeafInfo{CgroupId: 6, VmUid: 300001}}}
	}}
	if li, err := vmClient(t, bound).CreateVMLeaf(ctx, 42, "vm-1", LeafLimits{MemoryMax: 1 << 30}, 300001); err != nil || li.VMUID != 300001 {
		t.Errorf("CreateVMLeaf = %+v, %v", li, err)
	}
	if err := c.KillLeaf(dctx, 42, layout.KindVM, "vm-1"); err != nil {
		t.Fatal(err)
	}
	if ms := rc.last(role.VMM).GetKillLeaf().GetDeadlineMs(); ms < 17000 || ms > 19000 {
		t.Errorf("kill wait %d ms for a 20 s deadline", ms)
	}
	op := bytes.Repeat([]byte{1}, 16)
	if err := c.KillHelpers(ctx, 42, op); err != nil {
		t.Fatal(err)
	}
	if r := rc.last(role.VMM); !bytes.Equal(r.GetKillHelpers().GetOpId(), op) || r.GetKillHelpers().GetDeadlineMs() != 0 {
		t.Errorf("kill helpers %v", r)
	}
	if err := c.KillHelpers(ctx, 42, []byte{1}); err == nil {
		t.Error("a short operation id was sent")
	}
	if err := c.RemoveLeaf(ctx, 42, layout.KindHelper, "0123456789abcdef0123456789abcdef"); err != nil {
		t.Fatal(err)
	}
	if err := c.RemoveLeaf(ctx, 42, layout.KindUnknown, "x"); !errors.Is(err, layout.ErrName) {
		t.Errorf("unknown kind: %v", err)
	}
}

// TestClientScanFor asks about one VM leaf; a name outside the VM grammar is
// refused without a request.
func TestClientScanFor(t *testing.T) {
	rc := &recorder{resp: func(role.Role, *pb.Request) *pb.Response {
		return &pb.Response{Status: pb.Status_OK, Result: &pb.Response_Scan{Scan: &pb.ScanResult{}}}
	}}
	c := vmClient(t, rc)
	if _, err := c.ScanVMMFor(context.Background(), "vm-a"); err != nil {
		t.Fatal(err)
	}
	rc.mu.Lock()
	reqs := rc.reqs[role.VMM]
	rc.mu.Unlock()
	if len(reqs) != 1 || reqs[0].GetScanVmm().GetVm() != "vm-a" {
		t.Fatalf("requests %v", reqs)
	}
	if _, err := c.ScanVMMFor(context.Background(), "../x"); !errors.Is(err, ErrProtocol) {
		t.Fatalf("a bad name: %v", err)
	}
}

// TestClientScan converts the scan answer.
func TestClientScan(t *testing.T) {
	rc := &recorder{resp: func(role.Role, *pb.Request) *pb.Response {
		return &pb.Response{Status: pb.Status_OK, Result: &pb.Response_Scan{Scan: &pb.ScanResult{
			Entries: []*pb.ScanEntry{{Pid: 9, StartTime: 3, Uid: 1000001, Cgroup: "/x", Comm: "qemu-img"}}, Unknown: true,
			Vmms: []*pb.ScanEntry{{Pid: 11, StartTime: 4, Uid: 1000002, Cgroup: "/vrtg.slice/vrtg-vms.scope/vms/vm-a", Comm: "cloud-hyperviso"}},
		}}}
	}}
	res, err := vmClient(t, rc).ScanVMM(context.Background())
	if err != nil || len(res.Entries) != 1 || res.Entries[0].PID != 9 || !res.Unknown || res.Overflow ||
		len(res.VMMs) != 1 || res.VMMs[0].PID != 11 || res.VMMs[0].StartTime != 4 || res.VMMs[0].UID != 1000002 {
		t.Errorf("scan %+v, %v", res, err)
	}
}
