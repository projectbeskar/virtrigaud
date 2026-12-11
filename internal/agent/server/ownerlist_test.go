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

package server_test

import (
	"context"
	"fmt"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	"github.com/projectbeskar/virtrigaud/internal/agent/server"
	"github.com/projectbeskar/virtrigaud/internal/agent/trust/trusttest"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// createFor is a Create of uid on the host for the VirtualMachine
// namespace/name.
func createFor(uid, namespace, name string) *providerv1.CreateRequest {
	return &providerv1.CreateRequest{Name: name, TargetHostId: trusttest.HostName,
		Owner: &providerv1.ObjectIdentity{Uid: uid, Namespace: namespace, Name: name}}
}

// createAndWait sends a Create of uid for namespace/name and waits for it.
func (e *opsEnv) createAndWait(uid, namespace, name string) {
	e.t.Helper()
	task, err := e.send(e.newOp(providerv1.OperationKind_OPERATION_KIND_CREATE, uid, randID(), 1, createFor(uid, namespace, name)))
	if err != nil {
		e.t.Fatalf("create %s: %v", uid, err)
	}
	if st := e.waitDone(task); st.GetOutcome() != providerv1.TaskOutcome_TASK_OUTCOME_SUCCEEDED {
		e.t.Fatalf("create %s: %v", uid, st.GetOutcome())
	}
}

const (
	uidWeb   = "0a000000-0000-4000-8000-000000000001"
	uidDB    = "0a000000-0000-4000-8000-000000000002"
	uidWebB  = "0a000000-0000-4000-8000-000000000003"
	uidOddly = "0a000000-0000-4000-8000-000000000004"
)

// TestListVMs_OwnerFilterFromTheStore: the owner-filtered listing reports
// the VM the store recorded for that namespace and name, on this host, with
// its owner UID and marked owner_filter_applied; another name, or the same
// name in another namespace, is not reported, and a name with no VM gives an
// empty, marked answer.
func TestListVMs_OwnerFilterFromTheStore(t *testing.T) {
	e := newOpsEnv(t)
	e.createAndWait(uidWeb, "team-a", "web")
	e.createAndWait(uidDB, "team-a", "db")
	e.createAndWait(uidWebB, "team-b", "web")

	resp, err := e.client().ListVMs(ctx(t), &providerv1.ListVMsRequest{OwnerNamespace: "team-a", OwnerName: "web"})
	if err != nil {
		t.Fatal(err)
	}
	if !resp.GetOwnerFilterApplied() || len(resp.GetVms()) != 1 || len(resp.GetUnreachableHostIds()) != 0 {
		t.Fatalf("answer: %v", resp)
	}
	vm := resp.GetVms()[0]
	if vm.GetId() != uidWeb || vm.GetHostId() != trusttest.HostName || vm.GetOwnerNamespace() != "team-a" ||
		vm.GetOwnerName() != "web" || vm.GetProviderRaw()[server.RawOwnerUID] != uidWeb {
		t.Fatalf("VM: %v", vm)
	}
	if _, ok := vm.GetProviderRaw()[server.RawOwnerStampState]; ok {
		t.Fatalf("a recorded owner is reported unreadable: %v", vm)
	}
	resp, err = e.client().ListVMs(ctx(t), &providerv1.ListVMsRequest{OwnerNamespace: "team-a", OwnerName: "cache"})
	if err != nil {
		t.Fatal(err)
	}
	if !resp.GetOwnerFilterApplied() || len(resp.GetVms()) != 0 {
		t.Fatalf("a name with no VM: %v", resp)
	}
}

// TestListVMs_UnreadableOwnerReported: a VM record that names no owner is
// reported to every listing with owner_stamp_state "unreadable" and its
// owner UID.
func TestListVMs_UnreadableOwnerReported(t *testing.T) {
	e := newOpsEnv(t)
	// A request whose owner name Kubernetes would not admit records none.
	e.createAndWait(uidOddly, "team-a", "Web")
	resp, err := e.client().ListVMs(ctx(t), &providerv1.ListVMsRequest{OwnerNamespace: "team-z", OwnerName: "anything"})
	if err != nil {
		t.Fatal(err)
	}
	if !resp.GetOwnerFilterApplied() || len(resp.GetVms()) != 1 {
		t.Fatalf("answer: %v", resp)
	}
	vm := resp.GetVms()[0]
	if vm.GetProviderRaw()[server.RawOwnerStampState] != server.OwnerStampUnreadable || vm.GetId() != uidOddly ||
		vm.GetOwnerNamespace() != "" || vm.GetOwnerName() != "" || vm.GetHostId() != trusttest.HostName {
		t.Fatalf("VM: %v", vm)
	}
}

// TestListVMs_Bounded: an answer carries at most opstore.MaxOwnerListVMs
// VMs.
func TestListVMs_Bounded(t *testing.T) {
	e := newOpsEnv(t)
	for i := 0; i < opstore.MaxOwnerListVMs+2; i++ {
		e.createAndWait(fmt.Sprintf("0b000000-0000-4000-8000-%012d", i), "team-a", "web")
	}
	resp, err := e.client().ListVMs(ctx(t), &providerv1.ListVMsRequest{OwnerNamespace: "team-a", OwnerName: "web"})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.GetVms()) != opstore.MaxOwnerListVMs || !resp.GetOwnerFilterApplied() {
		t.Fatalf("%d VMs, want %d", len(resp.GetVms()), opstore.MaxOwnerListVMs)
	}
}

// TestListVMs_RequestRules: an unfiltered listing is Unimplemented, a filter
// with one field or a name Kubernetes would not admit is InvalidArgument.
func TestListVMs_RequestRules(t *testing.T) {
	e := newOpsEnv(t)
	for _, tc := range []struct {
		req  *providerv1.ListVMsRequest
		code codes.Code
	}{
		{&providerv1.ListVMsRequest{}, codes.Unimplemented},
		{&providerv1.ListVMsRequest{OwnerNamespace: "team-a"}, codes.InvalidArgument},
		{&providerv1.ListVMsRequest{OwnerName: "web"}, codes.InvalidArgument},
		{&providerv1.ListVMsRequest{OwnerNamespace: "team-a", OwnerName: "Web"}, codes.InvalidArgument},
		{&providerv1.ListVMsRequest{OwnerNamespace: "team.a", OwnerName: "web"}, codes.InvalidArgument},
	} {
		_, err := e.client().ListVMs(ctx(t), tc.req)
		if status.Code(err) != tc.code {
			t.Errorf("%v: %v, want %v", tc.req, err, tc.code)
		}
	}
}

// otherProviderStore answers the listing of its store as if the store were
// enrolled with another Provider.
type otherProviderStore struct{ server.Operations }

func (o otherProviderStore) ListOwnerVMs(ctx context.Context, providerUID, namespace, name string) (opstore.OwnerListing, error) {
	l, err := o.Operations.ListOwnerVMs(ctx, providerUID, namespace, name)
	if l.Enrolment != nil {
		l.Enrolment.ProviderUID = "another-provider"
	}
	return l, err
}

// TestListVMs_RefusedForAnotherProvidersStore: a store whose active
// enrolment is of another Provider than the host certificate names lists
// nothing: the call is refused UNATTESTED (not empty), so the Provider
// reports the host unknown.
func TestListVMs_RefusedForAnotherProvidersStore(t *testing.T) {
	e := newOpsEnv(t, func(o *server.Options) { o.Operations = otherProviderStore{o.Operations} })
	e.createAndWait(uidWeb, "team-a", "web")
	_, err := e.client().ListVMs(ctx(t), &providerv1.ListVMsRequest{OwnerNamespace: "team-a", OwnerName: "web"})
	if status.Code(err) != codes.Unavailable || reasonOf(err) != opstore.ReasonUnattested {
		t.Fatalf("%v, want Unavailable UNATTESTED", err)
	}
}

// TestListVMs_RefusedWhileQuarantined: a quarantined store, whose records
// may be lost, lists nothing: the call is refused, not answered empty.
func TestListVMs_RefusedWhileQuarantined(t *testing.T) {
	e := newOpsEnv(t)
	e.createAndWait(uidWeb, "team-a", "web")
	e.agent.set(providerv1.AgentState_AGENT_STATE_QUARANTINED, string(journal.LostRolledBack))
	_, err := e.client().ListVMs(ctx(t), &providerv1.ListVMsRequest{OwnerNamespace: "team-a", OwnerName: "web"})
	if status.Code(err) != codes.FailedPrecondition || reasonOf(err) != opstore.ReasonQuarantined {
		t.Fatalf("%v, want FailedPrecondition QUARANTINED", err)
	}
}
