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
	"sync"
	"testing"

	"google.golang.org/protobuf/proto"

	pb "github.com/projectbeskar/virtrigaud/internal/agent/hostsup/hostsuppb"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/role"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/label"
)

// TestClientFSVerbs: the filesystem verbs go to the fs role's socket with
// the target, ids and limits as given, a label as its type and categories
// only (never a context string), and a refusal comes back as a
// *StatusError.
func TestClientFSVerbs(t *testing.T) {
	var mu sync.Mutex
	var got []*pb.Request
	var roles []role.Role
	f := startFake(t, func(r role.Role, req *pb.Request) *pb.Response {
		mu.Lock()
		got, roles = append(got, req), append(roles, r)
		mu.Unlock()
		if req.GetClearQuota() != nil {
			return &pb.Response{RequestId: req.GetRequestId(), Status: pb.Status_TARGET_MISMATCH, Reason: role.ReasonProject}
		}
		return &pb.Response{RequestId: req.GetRequestId(), Status: pb.Status_OK}
	})
	uid0, lab := rootServer("")
	c := New(Options{Dir: f.dir, ExpectedDigest: digest, ServerUID: uid0, ServerLabel: lab})
	tg := Target{Pool: "default", Rel: "staging/vm-1.x.y", Dev: 7, Ino: 8, BtimeNs: 9, Kind: 1}
	ctx := context.Background()
	if err := c.SetProjectQuota(ctx, tg, 1005, 4096); err != nil {
		t.Fatal(err)
	}
	if err := c.Relabel(ctx, tg, label.Key{Type: label.TypeVMDir, C1: 5, C2: 6}); err != nil {
		t.Fatal(err)
	}
	err := c.ClearProjectQuota(ctx, tg, 1005)
	var se *StatusError
	if !errors.As(err, &se) || se.Status != pb.Status_TARGET_MISMATCH || se.Reason != role.ReasonProject {
		t.Fatalf("clear: %v", err)
	}
	if err := c.Relabel(ctx, tg, label.Key{C1: 5, C2: 6}); !errors.Is(err, label.ErrInvalid) {
		t.Errorf("a label without a type was sent: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 3 {
		t.Fatalf("%d requests", len(got))
	}
	for _, r := range roles {
		if r != role.FS {
			t.Errorf("a filesystem verb went to %s", r)
		}
	}
	want := &pb.Target{Pool: "default", Rel: "staging/vm-1.x.y", Dev: 7, Ino: 8, BtimeNs: 9, Kind: 1}
	if q := got[0].GetSetQuota(); !proto.Equal(q.GetTarget(), want) || q.GetProjectId() != 1005 || q.GetHardBytes() != 4096 {
		t.Errorf("set request %v", q)
	}
	if l := got[1].GetRelabel(); !proto.Equal(l.GetTarget(), want) || l.GetType() != pb.LabelType_LABEL_TYPE_VM_DIR || l.GetC1() != 5 || l.GetC2() != 6 {
		t.Errorf("relabel request %v", l)
	}
	if q := got[2].GetClearQuota(); !proto.Equal(q.GetTarget(), want) || q.GetProjectId() != 1005 {
		t.Errorf("clear request %v", q)
	}
}
