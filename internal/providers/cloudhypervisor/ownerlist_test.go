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
	"context"
	"fmt"
	"sort"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	"github.com/projectbeskar/virtrigaud/internal/agent/server"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
	"github.com/projectbeskar/virtrigaud/internal/resilience"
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

// requireCannotList requires err to be the failure of the whole listing
// naming host.
func requireCannotList(t *testing.T, err error, host string) {
	t.Helper()
	requireHostUnavailable(t, err, CauseHostCannotList)
	info, _ := errorInfo(err, contracts.HostUnavailableReason)
	assert.Equal(t, host, info.GetMetadata()[contracts.HostUnavailableHostKey])
}

// agentRefusal is an agent's refusal with reason (and cause) in the agent
// contract's domain.
func agentRefusal(code codes.Code, reason, cause string) error {
	st := status.New(code, "refused")
	md := map[string]string{}
	if cause != "" {
		md[server.MetadataCause] = cause
	}
	withInfo, err := st.WithDetails(&errdetails.ErrorInfo{Reason: reason, Domain: server.ErrorInfoDomain, Metadata: md})
	if err != nil {
		return st.Err()
	}
	return withInfo.Err()
}

// TestOwnerList_AgentRefusalFailsTheListing: a host whose agent answered a
// refusal cannot vouch for its records, so the whole listing fails
// (HOST_UNAVAILABLE, cause HostCannotList) instead of reporting the host
// unreachable; the refusals never open the host's breaker.
func TestOwnerList_AgentRefusalFailsTheListing(t *testing.T) {
	for name, refusal := range map[string]error{
		"quarantined":          agentRefusal(codes.FailedPrecondition, opstore.ReasonQuarantined, ""),
		"enrolment mismatch":   agentRefusal(codes.Unavailable, opstore.ReasonUnattested, server.CauseEnrolmentMismatch),
		"awaiting attestation": agentRefusal(codes.Unavailable, opstore.ReasonUnattested, server.CauseAwaitingAttestation),
		"store not ready":      agentRefusal(codes.Unavailable, opstore.ReasonUnattested, server.CauseStoreNotReady),
		"store unreadable":     status.Error(codes.Unavailable, "the host's operation store cannot be read"),
		"internal":             status.Error(codes.Internal, "boom"),
	} {
		t.Run(name, func(t *testing.T) {
			p := newPKI(t)
			a := newFakeAgent(t, p, "host-a", fakeAgentOptions{})
			b := newFakeAgent(t, p, "host-b", fakeAgentOptions{})
			answersList(a, &providerv1.ListVMsResponse{OwnerFilterApplied: true}, nil)
			answersList(b, nil, refusal)
			prov := newProvider(t, p, Options{Breaker: &resilience.Config{FailureThreshold: 2, ResetTimeout: time.Hour, HalfOpenMaxCalls: 1}}, a, b)
			client := providerv1.NewProviderClient(served(t, prov))
			for i := 0; i < 3; i++ {
				_, err := client.ListVMs(ctx(t), ownerFilter)
				requireCannotList(t, err, "host-b")
			}
			e, ok := prov.pool.get("host-b")
			require.True(t, ok)
			assert.Equal(t, resilience.StateClosed, e.breaker.GetState(), "an agent's refusal of a listing never opens its breaker")
		})
	}
}

// TestOwnerList_LastingHostFailureFailsTheListing: a host that cannot be
// asked for a lasting reason (an agent API version outside the window, a
// refused Provider certificate) fails the whole listing.
func TestOwnerList_LastingHostFailureFailsTheListing(t *testing.T) {
	t.Run("agent version too old", func(t *testing.T) {
		p := newPKI(t)
		a := newFakeAgent(t, p, "host-a", fakeAgentOptions{})
		answersList(a, &providerv1.ListVMsResponse{OwnerFilterApplied: true}, nil)
		a.apiVersion.Store(APIVersion - 2)
		client := providerv1.NewProviderClient(served(t, newProvider(t, p, Options{}, a)))
		_, err := client.ListVMs(ctx(t), ownerFilter)
		requireCannotList(t, err, "host-a")
	})
	t.Run("Provider certificate refused", func(t *testing.T) {
		p := newPKI(t)
		a := newFakeAgent(t, p, "host-a", fakeAgentOptions{refuseClient: true})
		client := providerv1.NewProviderClient(served(t, newProvider(t, p, Options{}, a)))
		_, err := client.ListVMs(ctx(t), ownerFilter)
		requireCannotList(t, err, "host-a")
	})
}

// TestOwnerList_BudgetRunOutFailsTheListing: a host the listing's own
// budget did not reach fails the whole listing; it is never reported merely
// unreachable.
func TestOwnerList_BudgetRunOutFailsTheListing(t *testing.T) {
	p := newPKI(t)
	a := newFakeAgent(t, p, "host-a", fakeAgentOptions{})
	b := newFakeAgent(t, p, "host-b", fakeAgentOptions{})
	answersList(a, &providerv1.ListVMsResponse{OwnerFilterApplied: true}, nil)
	answersList(b, &providerv1.ListVMsResponse{OwnerFilterApplied: true}, nil)
	prov := newProvider(t, p, Options{}, a, b)
	spent, cancel := context.WithCancel(context.Background())
	cancel()
	hosts := prov.pool.ids()
	results := prov.fanOutOwnerList(spent, hosts, ownerFilter)
	for i, r := range results {
		require.Error(t, r.err, hosts[i])
		assert.True(t, r.definite, "%s was not reached within the budget", hosts[i])
	}
	_, err := prov.mergeOwnerList(hosts, results)
	requireCannotList(t, err, "host-a")
}

// TestOwnerList_OpenBreakerIsUnreachable: a host whose breaker is open is a
// transient transport failure, reported in unreachable_host_ids.
func TestOwnerList_OpenBreakerIsUnreachable(t *testing.T) {
	p := newPKI(t)
	a := newFakeAgent(t, p, "host-a", fakeAgentOptions{})
	b := newFakeAgent(t, p, "host-b", fakeAgentOptions{})
	answersList(a, &providerv1.ListVMsResponse{OwnerFilterApplied: true}, nil)
	b.lis.refuse.Store(true)
	prov := newProvider(t, p, Options{ConnectTimeout: 300 * time.Millisecond,
		Breaker: &resilience.Config{FailureThreshold: 1, ResetTimeout: time.Hour, HalfOpenMaxCalls: 1}}, a, b)
	client := providerv1.NewProviderClient(served(t, prov))
	resp, err := client.ListVMs(ctx(t), ownerFilter)
	require.NoError(t, err)
	assert.Equal(t, []string{"host-b"}, resp.GetUnreachableHostIds())
	e, ok := prov.pool.get("host-b")
	require.True(t, ok)
	require.Equal(t, resilience.StateOpen, e.breaker.GetState(), "the unreachable host opened its breaker")
	resp, err = client.ListVMs(ctx(t), ownerFilter)
	require.NoError(t, err)
	assert.True(t, resp.GetOwnerFilterApplied())
	assert.Equal(t, []string{"host-b"}, resp.GetUnreachableHostIds(), "an open breaker is transient: unreachable")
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
	assert.Equal(t, opstore.MaxOwnerListVMs, maxOwnerListVMsPerHost, "the Provider keeps what the agent may send")
}
