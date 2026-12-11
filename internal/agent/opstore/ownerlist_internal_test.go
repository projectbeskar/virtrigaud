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

package opstore

import (
	"testing"

	pb "github.com/projectbeskar/virtrigaud/internal/agent/journal/journalpb"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// TestOwnerCandidate_OtherProviderNeverReported: a VM record of another
// Provider is never a candidate, whatever owner it records and even when it
// records none; a record of this Provider is one when its owner matches, and
// one without a complete owner is reported unreadable.
func TestOwnerCandidate_OtherProviderNeverReported(t *testing.T) {
	const mine, other = "provider-mine", "provider-other"
	for _, tc := range []struct {
		name       string
		rec        *pb.VMRecord
		candidate  bool
		unreadable bool
	}{
		{"another Provider's VM of the same owner", &pb.VMRecord{VmUid: "u1", ProviderUid: other, OwnerNamespace: "team-a", OwnerName: "web"}, false, false},
		{"another Provider's VM naming no owner", &pb.VMRecord{VmUid: "u2", ProviderUid: other}, false, false},
		{"this Provider's VM of the owner", &pb.VMRecord{VmUid: "u3", ProviderUid: mine, OwnerNamespace: "team-a", OwnerName: "web"}, true, false},
		{"this Provider's VM of another owner", &pb.VMRecord{VmUid: "u4", ProviderUid: mine, OwnerNamespace: "team-a", OwnerName: "db"}, false, false},
		{"this Provider's VM of the name in another namespace", &pb.VMRecord{VmUid: "u5", ProviderUid: mine, OwnerNamespace: "team-b", OwnerName: "web"}, false, false},
		{"a record naming nothing", &pb.VMRecord{VmUid: "u6"}, true, true},
		{"a record naming an owner but no Provider", &pb.VMRecord{VmUid: "u7", OwnerNamespace: "team-a", OwnerName: "web"}, true, true},
		{"a record naming this Provider but no owner name", &pb.VMRecord{VmUid: "u8", ProviderUid: mine, OwnerNamespace: "team-a"}, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, ok := ownerCandidate(tc.rec, mine, "team-a", "web")
			if ok != tc.candidate {
				t.Fatalf("candidate = %v, want %v", ok, tc.candidate)
			}
			if ok && (c.Unreadable != tc.unreadable || c.VMUID != tc.rec.GetVmUid()) {
				t.Fatalf("reported %+v", c)
			}
		})
	}
}

// TestRecordOwner_OnlyACreateOfANewRecord: only a Create records an owner,
// only on a record naming none, only an owner Kubernetes admits; a record's
// owner never changes.
func TestRecordOwner_OnlyACreateOfANewRecord(t *testing.T) {
	create := Request{ProviderUID: "p", Kind: providerv1.OperationKind_OPERATION_KIND_CREATE, OwnerNamespace: "team-a", OwnerName: "web"}
	vm := &pb.VMRecord{}
	recordOwner(vm, create)
	if vm.GetProviderUid() != "p" || vm.GetOwnerNamespace() != "team-a" || vm.GetOwnerName() != "web" {
		t.Fatalf("a Create's owner is not recorded: %+v", vm)
	}
	again := create
	again.OwnerName = "other"
	recordOwner(vm, again)
	if vm.GetOwnerName() != "web" {
		t.Fatalf("a recorded owner changed: %+v", vm)
	}
	power := create
	power.Kind = providerv1.OperationKind_OPERATION_KIND_POWER_ON
	vm2 := &pb.VMRecord{}
	recordOwner(vm2, power)
	if vm2.GetProviderUid() != "" || vm2.GetOwnerName() != "" {
		t.Fatalf("a power operation recorded an owner: %+v", vm2)
	}
	bad := create
	bad.OwnerName = "Web"
	vm3 := &pb.VMRecord{}
	recordOwner(vm3, bad)
	if vm3.GetProviderUid() != "" || vm3.GetOwnerName() != "" {
		t.Fatalf("an owner Kubernetes would not admit was recorded: %+v", vm3)
	}
}
