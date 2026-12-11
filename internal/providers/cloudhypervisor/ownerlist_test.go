//go:build virtrigaud_dev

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

package cloudhypervisor

import (
	"fmt"
	"sort"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/projectbeskar/virtrigaud/internal/agent/server"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// ownerFilter is the owner-filtered request of the tests.
var ownerFilter = &providerv1.ListVMsRequest{OwnerNamespace: "team-a", OwnerName: "web"}

// candidate is a VM an agent reports for the filter.
func candidate(id, hostID string) *providerv1.VMInfo {
	return &providerv1.VMInfo{Id: id, HostId: hostID, OwnerNamespace: "team-a", OwnerName: "web",
		ProviderRaw: map[string]string{server.RawOwnerUID: id}}
}

// answersList makes a answer ListVMs with resp (or err), and every other
// call as defaultRespond does.
func answersList(a *fakeAgent, resp *providerv1.ListVMsResponse, err error) {
	a.setRespond(func(method string, raw []byte) (proto.Message, error) {
		if method != providerv1.Provider_ListVMs_FullMethodName {
			return defaultRespond(method, raw)
		}
		if err != nil {
			return nil, err
		}
		return resp, nil
	})
}

// listCalls returns the ListVMs requests a received.
func listCalls(t *testing.T, a *fakeAgent) []*providerv1.ListVMsRequest {
	t.Helper()
	var out []*providerv1.ListVMsRequest
	for _, c := range a.received() {
		if c.method != providerv1.Provider_ListVMs_FullMethodName {
			continue
		}
		req := &providerv1.ListVMsRequest{}
		require.NoError(t, proto.Unmarshal(c.raw, req))
		out = append(out, req)
	}
	return out
}

func vmKeys(vms []*providerv1.VMInfo) []string {
	var out []string
	for _, v := range vms {
		out = append(out, v.GetHostId()+"/"+v.GetId())
	}
	sort.Strings(out)
	return out
}

// TestOwnerList_FanOutMerges: every fronted host is asked once with the
// filter; the answers are merged, each VM tagged with the host the Provider
// asked (not the host_id the agent's answer names), and the merged answer
// is marked owner_filter_applied with no host unreachable.
func TestOwnerList_FanOutMerges(t *testing.T) {
	p := newPKI(t)
	a := newFakeAgent(t, p, "host-a", fakeAgentOptions{})
	b := newFakeAgent(t, p, "host-b", fakeAgentOptions{})
	c := newFakeAgent(t, p, "host-c", fakeAgentOptions{})
	answersList(a, &providerv1.ListVMsResponse{OwnerFilterApplied: true, Vms: []*providerv1.VMInfo{candidate("uid-1", "host-elsewhere")}}, nil)
	answersList(b, &providerv1.ListVMsResponse{OwnerFilterApplied: true}, nil)
	answersList(c, &providerv1.ListVMsResponse{OwnerFilterApplied: true, Vms: []*providerv1.VMInfo{candidate("uid-2", "")}}, nil)
	client := providerv1.NewProviderClient(served(t, newProvider(t, p, Options{}, a, b, c)))

	resp, err := client.ListVMs(ctx(t), ownerFilter)
	require.NoError(t, err)
	assert.True(t, resp.GetOwnerFilterApplied())
	assert.Empty(t, resp.GetUnreachableHostIds())
	assert.Equal(t, []string{"host-a/uid-1", "host-c/uid-2"}, vmKeys(resp.GetVms()))
	for _, ag := range []*fakeAgent{a, b, c} {
		calls := listCalls(t, ag)
		require.Len(t, calls, 1, "%s is asked once", ag.name)
		assert.True(t, proto.Equal(ownerFilter, calls[0]), "%s is asked with the filter only: %v", ag.name, calls[0])
	}
}

// TestOwnerList_HostDownIsUnreachable: a host that cannot be reached is
// named in unreachable_host_ids — unknown, never left out — and the hosts
// that answered still contribute; the answer stays marked.
func TestOwnerList_HostDownIsUnreachable(t *testing.T) {
	p := newPKI(t)
	a := newFakeAgent(t, p, "host-a", fakeAgentOptions{})
	b := newFakeAgent(t, p, "host-b", fakeAgentOptions{})
	answersList(a, &providerv1.ListVMsResponse{OwnerFilterApplied: true, Vms: []*providerv1.VMInfo{candidate("uid-1", "host-a")}}, nil)
	answersList(b, &providerv1.ListVMsResponse{OwnerFilterApplied: true, Vms: []*providerv1.VMInfo{candidate("uid-2", "host-b")}}, nil)
	b.lis.refuse.Store(true)
	client := providerv1.NewProviderClient(served(t, newProvider(t, p, Options{ConnectTimeout: 300 * time.Millisecond}, a, b)))

	resp, err := client.ListVMs(ctx(t), ownerFilter)
	require.NoError(t, err, "a host that cannot be reached never fails the whole listing")
	assert.True(t, resp.GetOwnerFilterApplied())
	assert.Equal(t, []string{"host-b"}, resp.GetUnreachableHostIds())
	assert.Equal(t, []string{"host-a/uid-1"}, vmKeys(resp.GetVms()), "nothing is invented for the host that did not answer")
}

// TestOwnerList_FailedListingIsUnreachable: a host whose agent fails the
// listing (its store cannot be read, or it refuses) is unreachable, not
// empty.
func TestOwnerList_FailedListingIsUnreachable(t *testing.T) {
	p := newPKI(t)
	a := newFakeAgent(t, p, "host-a", fakeAgentOptions{})
	b := newFakeAgent(t, p, "host-b", fakeAgentOptions{})
	answersList(a, &providerv1.ListVMsResponse{OwnerFilterApplied: true}, nil)
	answersList(b, nil, status.Error(codes.Unavailable, "the host's operation store cannot be read"))
	client := providerv1.NewProviderClient(served(t, newProvider(t, p, Options{}, a, b)))
	resp, err := client.ListVMs(ctx(t), ownerFilter)
	require.NoError(t, err)
	assert.True(t, resp.GetOwnerFilterApplied())
	assert.Equal(t, []string{"host-b"}, resp.GetUnreachableHostIds())
	assert.Empty(t, resp.GetVms())
}

// TestOwnerList_SlowHostTimesOut: a host that does not answer within the
// per-host deadline is unreachable, and the listing answers in time with the
// other hosts' VMs.
func TestOwnerList_SlowHostTimesOut(t *testing.T) {
	prev := ownerListHostTimeout
	ownerListHostTimeout = 400 * time.Millisecond
	t.Cleanup(func() { ownerListHostTimeout = prev })
	p := newPKI(t)
	a := newFakeAgent(t, p, "host-a", fakeAgentOptions{})
	b := newFakeAgent(t, p, "host-b", fakeAgentOptions{})
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	answersList(a, &providerv1.ListVMsResponse{OwnerFilterApplied: true, Vms: []*providerv1.VMInfo{candidate("uid-1", "host-a")}}, nil)
	b.setRespond(func(method string, raw []byte) (proto.Message, error) {
		if method == providerv1.Provider_ListVMs_FullMethodName {
			<-release
		}
		return defaultRespond(method, raw)
	})
	client := providerv1.NewProviderClient(served(t, newProvider(t, p, Options{}, a, b)))
	start := time.Now()
	resp, err := client.ListVMs(ctx(t), ownerFilter)
	require.NoError(t, err)
	assert.Less(t, time.Since(start), 5*time.Second, "the slow host is not waited for past its deadline")
	assert.True(t, resp.GetOwnerFilterApplied())
	assert.Equal(t, []string{"host-b"}, resp.GetUnreachableHostIds())
	assert.Equal(t, []string{"host-a/uid-1"}, vmKeys(resp.GetVms()))
}

// TestOwnerList_UnfilteredAgentUnmarksTheAnswer: an agent that does not
// apply the filter — it answers Unimplemented, or without
// owner_filter_applied — makes the whole answer unmarked (and empty), so
// the manager holds the VM (ProviderLacksListOwnerFilter) instead of reading
// it as a filtered answer.
func TestOwnerList_UnfilteredAgentUnmarksTheAnswer(t *testing.T) {
	for name, older := range map[string]func(*fakeAgent){
		"Unimplemented": func(f *fakeAgent) {
			answersList(f, nil, status.Error(codes.Unimplemented, "method ListVMs not implemented"))
		},
		"not marked": func(f *fakeAgent) {
			answersList(f, &providerv1.ListVMsResponse{Vms: []*providerv1.VMInfo{candidate("uid-x", "host-b")}}, nil)
		},
	} {
		t.Run(name, func(t *testing.T) {
			p := newPKI(t)
			a := newFakeAgent(t, p, "host-a", fakeAgentOptions{})
			b := newFakeAgent(t, p, "host-b", fakeAgentOptions{})
			answersList(a, &providerv1.ListVMsResponse{OwnerFilterApplied: true, Vms: []*providerv1.VMInfo{candidate("uid-1", "host-a")}}, nil)
			older(b)
			client := providerv1.NewProviderClient(served(t, newProvider(t, p, Options{}, a, b)))
			resp, err := client.ListVMs(ctx(t), ownerFilter)
			require.NoError(t, err)
			assert.False(t, resp.GetOwnerFilterApplied())
			assert.Empty(t, resp.GetVms())
		})
	}
}

// TestOwnerList_PerHostBound: at most maxOwnerListVMsPerHost VMs are taken
// from one host's answer.
func TestOwnerList_PerHostBound(t *testing.T) {
	p := newPKI(t)
	a := newFakeAgent(t, p, "host-a", fakeAgentOptions{})
	many := &providerv1.ListVMsResponse{OwnerFilterApplied: true}
	for i := 0; i < maxOwnerListVMsPerHost+5; i++ {
		many.Vms = append(many.Vms, candidate(fmt.Sprintf("uid-%02d", i), "host-a"))
	}
	answersList(a, many, nil)
	client := providerv1.NewProviderClient(served(t, newProvider(t, p, Options{}, a)))
	resp, err := client.ListVMs(ctx(t), ownerFilter)
	require.NoError(t, err)
	assert.Len(t, resp.GetVms(), maxOwnerListVMsPerHost)
	assert.True(t, resp.GetOwnerFilterApplied())
}

// TestOwnerList_RequestRules: an unfiltered listing is Unimplemented as
// before; a filter with one field, or a name Kubernetes would not admit, is
// InvalidArgument; no host is asked.
func TestOwnerList_RequestRules(t *testing.T) {
	p := newPKI(t)
	a := newFakeAgent(t, p, "host-a", fakeAgentOptions{})
	client := providerv1.NewProviderClient(served(t, newProvider(t, p, Options{}, a)))
	_, err := client.ListVMs(ctx(t), &providerv1.ListVMsRequest{})
	require.Equal(t, codes.Unimplemented, status.Code(err))
	assert.Contains(t, err.Error(), "method ListVMs not implemented")
	for _, req := range []*providerv1.ListVMsRequest{
		{OwnerNamespace: "team-a"}, {OwnerName: "web"}, {OwnerNamespace: "Team-A", OwnerName: "web"},
		{OwnerNamespace: "team-a", OwnerName: "web_1"},
	} {
		_, err := client.ListVMs(ctx(t), req)
		assert.Equal(t, codes.InvalidArgument, status.Code(err), "%v", req)
	}
	assert.Empty(t, listCalls(t, a))
}

// TestOwnerList_NoHosts: a Provider that fronts no host answers an empty,
// marked listing.
func TestOwnerList_NoHosts(t *testing.T) {
	p := newPKI(t)
	client := providerv1.NewProviderClient(served(t, newProvider(t, p, Options{})))
	resp, err := client.ListVMs(ctx(t), ownerFilter)
	require.NoError(t, err)
	assert.True(t, resp.GetOwnerFilterApplied())
	assert.Empty(t, resp.GetVms())
	assert.Empty(t, resp.GetUnreachableHostIds())
}

// TestOwnerList_BusyFailsClosed: a listing that gets no slot in time fails
// closed with RESOURCE_EXHAUSTED and asks no host.
func TestOwnerList_BusyFailsClosed(t *testing.T) {
	prev := ownerListSlotWait
	ownerListSlotWait = 50 * time.Millisecond
	t.Cleanup(func() { ownerListSlotWait = prev })
	p := newPKI(t)
	a := newFakeAgent(t, p, "host-a", fakeAgentOptions{})
	prov := newProvider(t, p, Options{}, a)
	for i := 0; i < ownerListConcurrency; i++ {
		prov.ownerListSlots <- struct{}{}
	}
	client := providerv1.NewProviderClient(served(t, prov))
	_, err := client.ListVMs(ctx(t), ownerFilter)
	assert.Equal(t, codes.ResourceExhausted, status.Code(err), "%v", err)
	assert.Empty(t, listCalls(t, a))
}

// TestOwnerList_CapabilityAndKeys: the Provider reports the owner filter,
// and the agent's provider_raw keys are the contract's.
func TestOwnerList_CapabilityAndKeys(t *testing.T) {
	p := newPKI(t)
	client := providerv1.NewProviderClient(served(t, newProvider(t, p, Options{})))
	caps, err := client.GetCapabilities(ctx(t), &providerv1.GetCapabilitiesRequest{})
	require.NoError(t, err)
	assert.True(t, caps.GetSupportsListOwnerFilter())
	assert.Equal(t, contracts.VMInfoOwnerUIDKey, server.RawOwnerUID)
	assert.Equal(t, contracts.VMInfoOwnerStampStateKey, server.RawOwnerStampState)
	assert.Equal(t, contracts.OwnerStampUnreadable, server.OwnerStampUnreadable)
}
