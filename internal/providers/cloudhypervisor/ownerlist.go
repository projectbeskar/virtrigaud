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
	"errors"
	"time"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// The owner-filtered ListVMs.
//
// Before a clustered VirtualMachine is scheduled for the first time, the
// manager asks the Provider, with one ListVMs carrying owner_namespace and
// owner_name, whether any of its hosts already holds a VM for that
// VirtualMachine. The Provider asks every host it fronts — each agent answers
// from its own operation store, for this Provider only — with bounded
// concurrency and a per-host deadline inside the caller's, and merges the
// answers:
//
//   - a host that answered with the filter applied contributes its VMs, each
//     tagged with that host (the Provider, not the agent, names the host it
//     asked);
//   - a host that could not be asked or did not answer — unreachable, its
//     breaker open, past its deadline, refusing, or failing the listing — is
//     named in unreachable_host_ids: unknown, never empty, and never left
//     out. The manager treats it as the contract says (it proceeds on the
//     hosts that answered; a VM it already knows on that host is not gone);
//   - a host whose agent does not apply the filter (an older agent: it
//     answers Unimplemented, or without owner_filter_applied) makes the whole
//     answer unmarked, so the manager holds the VirtualMachine
//     (ProviderLacksListOwnerFilter) rather than read an incomplete answer as
//     a filtered one.
//
// An unfiltered ListVMs is not served: a per-host agent lists only with the
// filter. Nothing is changed on any host.

// Limits of the owner-filtered listing.
const (
	// ownerListHostConcurrency bounds the hosts asked at once in one listing.
	ownerListHostConcurrency = 8
	// ownerListConcurrency bounds the listings that run at once, so a burst
	// of new VirtualMachines cannot multiply the calls to every host.
	ownerListConcurrency = 4
	// ownerListResponseMargin is kept from the caller's deadline so that the
	// merged answer reaches it before it gives up.
	ownerListResponseMargin = 2 * time.Second
	// maxOwnerListVMsPerHost bounds the VMs taken from one host's answer,
	// as the agent bounds them (opstore.MaxOwnerListVMs). Every VM an agent
	// reports is a candidate, and two candidates already hold the
	// VirtualMachine, so a longer answer cut to this bound holds it just as
	// the whole answer would.
	maxOwnerListVMsPerHost = 16
)

// ownerListHostTimeout bounds how long one host is waited for, inside the
// caller's deadline and the Provider's call timeout. A variable so that tests
// can shorten it.
var ownerListHostTimeout = 10 * time.Second

// ownerListSlotWait is how long a listing waits for one of the
// ownerListConcurrency slots before it fails closed as busy
// (RESOURCE_EXHAUSTED; the manager holds the VM and retries). A variable so
// that tests can shorten it.
var ownerListSlotWait = 5 * time.Second

// ownerHostResult is one host's part of an owner-filtered listing.
type ownerHostResult struct {
	vms []*providerv1.VMInfo
	// unfiltered is set when the host's agent does not apply the filter.
	unfiltered bool
	// err is set when the host could not be listed.
	err error
}

// checkOwnerFilter applies the request rules of the owner-filtered ListVMs:
// both fields, of the shape Kubernetes admits for a namespace and a
// VirtualMachine name.
func checkOwnerFilter(req *providerv1.ListVMsRequest) error {
	ns, name := req.GetOwnerNamespace(), req.GetOwnerName()
	switch {
	case ns == "" || name == "":
		return status.Error(codes.InvalidArgument, "owner_namespace and owner_name are set together")
	case len(validation.IsDNS1123Label(ns)) != 0 || len(validation.IsDNS1123Subdomain(name)) != 0:
		return status.Error(codes.InvalidArgument, "owner_namespace or owner_name is not a name Kubernetes admits")
	}
	return nil
}

// ListVMs implements providerv1.ProviderServer: the owner-filtered listing
// across every fronted host (see the comment at the top of this file). An
// unfiltered listing is Unimplemented.
func (p *Provider) ListVMs(ctx context.Context, req *providerv1.ListVMsRequest) (*providerv1.ListVMsResponse, error) {
	if req.GetOwnerNamespace() == "" && req.GetOwnerName() == "" {
		return p.UnimplementedProviderServer.ListVMs(ctx, req)
	}
	if err := checkOwnerFilter(req); err != nil {
		return nil, err
	}
	if p.inventoryFailedClosed() {
		// No host is known to be still authorised: the whole answer is
		// unknown.
		return nil, hostUnavailable("", false, CauseInventoryStale)
	}
	slotCtx, cancel := context.WithTimeout(ctx, ownerListSlotWait)
	select {
	case p.ownerListSlots <- struct{}{}:
		cancel()
	case <-slotCtx.Done():
		cancel()
		if err := ctx.Err(); err != nil {
			return nil, status.FromContextError(err).Err()
		}
		p.log.Warn("owner-filtered ListVMs: no slot free; failing closed as busy", "listingsAtOnce", ownerListConcurrency)
		return nil, status.Error(codes.ResourceExhausted, "the Provider is busy with other owner-filtered listings; retry")
	}
	defer func() { <-p.ownerListSlots }()

	hosts := p.pool.ids()
	filter := &providerv1.ListVMsRequest{OwnerNamespace: req.GetOwnerNamespace(), OwnerName: req.GetOwnerName()}
	budget, cancelBudget := withMargin(ctx, ownerListResponseMargin)
	defer cancelBudget()
	results := p.fanOutOwnerList(budget, hosts, filter)
	if err := ctx.Err(); err != nil {
		// The caller gave up: nothing it could use is left to return.
		return nil, status.FromContextError(err).Err()
	}
	return p.mergeOwnerList(hosts, results), nil
}

// fanOutOwnerList asks every host in hosts, at most ownerListHostConcurrency
// at once, and returns one result for each, in order. A host whose turn did
// not come before budget ended was not asked: its result is that error.
func (p *Provider) fanOutOwnerList(budget context.Context, hosts []string, filter *providerv1.ListVMsRequest) []ownerHostResult {
	results := make([]ownerHostResult, len(hosts))
	slots := make(chan struct{}, ownerListHostConcurrency)
	done := make(chan struct{})
	for i, host := range hosts {
		go func() {
			defer func() { done <- struct{}{} }()
			select {
			case slots <- struct{}{}:
			case <-budget.Done():
				results[i] = ownerHostResult{err: budget.Err()}
				return
			}
			defer func() { <-slots }()
			results[i] = p.listHostForOwner(budget, host, filter)
		}()
	}
	for range hosts {
		<-done
	}
	return results
}

// listHostForOwner asks host's agent for the owner-filtered listing, within
// ownerListHostTimeout.
func (p *Provider) listHostForOwner(ctx context.Context, host string, filter *providerv1.ListVMsRequest) ownerHostResult {
	hctx, cancel := context.WithTimeout(ctx, ownerListHostTimeout)
	defer cancel()
	resp := &providerv1.ListVMsResponse{}
	err := p.forward(hctx, host, providerv1.Provider_ListVMs_FullMethodName, filter, resp, false, 0)
	switch {
	case status.Code(err) == codes.Unimplemented:
		// The agent's own answer (forward is asked for no minimum API
		// version): it does not serve the owner-filtered listing.
		return ownerHostResult{unfiltered: true}
	case err != nil:
		return ownerHostResult{err: err}
	case !resp.GetOwnerFilterApplied():
		return ownerHostResult{unfiltered: true}
	}
	vms := resp.GetVms()
	if len(vms) > maxOwnerListVMsPerHost {
		vms = vms[:maxOwnerListVMsPerHost]
	}
	for _, vm := range vms {
		if !mutationOff(guardOwnerListHostStamped) {
			// The host the Provider asked, over a connection whose agent
			// proved that identity, not whatever the answer says.
			vm.HostId = host
		}
	}
	return ownerHostResult{vms: vms}
}

// mergeOwnerList merges the hosts' results into one answer: the VMs of the
// hosts that answered with the filter applied, every other host in
// unreachable_host_ids, and no owner_filter_applied when any host's agent
// does not apply the filter.
func (p *Provider) mergeOwnerList(hosts []string, results []ownerHostResult) *providerv1.ListVMsResponse {
	resp := &providerv1.ListVMsResponse{OwnerFilterApplied: true}
	var unfiltered []string
	for i, host := range hosts {
		r := results[i]
		switch {
		case r.unfiltered:
			unfiltered = append(unfiltered, logID(host))
		case r.err != nil:
			p.log.Warn("owner-filtered ListVMs: a host could not be listed; reporting it unreachable, its VMs unknown",
				"host", logID(host), "cause", ownerListFailureCause(r.err))
			if !mutationOff(guardOwnerListUnreachableReported) {
				resp.UnreachableHostIds = append(resp.UnreachableHostIds, host)
			}
		default:
			resp.Vms = append(resp.Vms, r.vms...)
		}
	}
	if len(unfiltered) > 0 && !mutationOff(guardOwnerListAllHostsFilter) {
		p.log.Warn("owner-filtered ListVMs: an agent does not apply the owner filter; answering without owner_filter_applied",
			"hosts", unfiltered)
		return &providerv1.ListVMsResponse{}
	}
	return resp
}

// ownerListFailureCause names why a host could not be listed, for the log:
// the HOST_UNAVAILABLE cause, or the status code. Never the error message,
// which may quote the agent.
func ownerListFailureCause(err error) string {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return "NotAsked"
	}
	for _, d := range status.Convert(err).Details() {
		if info, ok := d.(*errdetails.ErrorInfo); ok && info.GetReason() == contracts.HostUnavailableReason {
			return info.GetMetadata()[MetadataCause]
		}
	}
	return status.Code(err).String()
}

// withMargin returns ctx with its deadline brought forward by margin (or by
// half of what is left, when less than twice the margin is left). A caller
// without a deadline gets a plain cancellable copy.
func withMargin(ctx context.Context, margin time.Duration) (context.Context, context.CancelFunc) {
	deadline, ok := ctx.Deadline()
	if !ok {
		return context.WithCancel(ctx)
	}
	if left := time.Until(deadline); left < 2*margin {
		margin = left / 2
	}
	return context.WithDeadline(ctx, deadline.Add(-margin))
}
