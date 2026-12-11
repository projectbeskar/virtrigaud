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
	"strings"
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
//   - a host that could not be reached for a transient transport reason (the
//     connection could not be made, the call timed out within its per-host
//     deadline, or its breaker is open) is named in unreachable_host_ids:
//     unknown, never empty, and never left out. The manager proceeds on the
//     hosts that answered, the residual the contract accepts;
//   - a host that answered but cannot vouch for its records (it refused the
//     listing: a quarantined store, an agent that is not attested or not
//     ready, an enrolment of another Provider, a store it cannot read, any
//     other refusal), that could not be asked for a lasting reason (its
//     Hello failed, its API version is outside the window, a certificate was
//     refused, it left the inventory), or that the listing's own budget did
//     not reach, fails the WHOLE answer: Unavailable with HOST_UNAVAILABLE
//     (cause HostCannotList). The manager then holds the VirtualMachine
//     (UniquenessCheckFailed) instead of proceeding without that host;
//   - a host whose agent does not apply the filter (an older agent: it
//     answers Unimplemented, or without owner_filter_applied) makes the whole
//     answer unmarked, so the manager holds the VirtualMachine
//     (ProviderLacksListOwnerFilter) rather than read an incomplete answer as
//     a filtered one. It takes precedence over a failed host.
//
// An unfiltered ListVMs is not served: a per-host agent lists only with the
// filter. The listing changes no VM and no record on any host; asking a host
// does run the Provider's usual per-call relays to it (a pending freeze
// confirmation or renewed certificate), as every routed call does.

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
	// maxOwnerListVMsPerHost bounds the VMs taken from one host's answer:
	// the agent's own bound, opstore.MaxOwnerListVMs (a test checks they are
	// equal; the Provider does not link the agent's store). Every VM an agent
	// reports is a candidate, and two candidates already hold the
	// VirtualMachine, so a longer answer cut to this bound holds it just as
	// the whole answer would.
	maxOwnerListVMsPerHost = 16
)

// The merge relies on at least two VMs being kept from a host: a negative
// constant does not convert to uint, so this does not compile below two.
const _ = uint(maxOwnerListVMsPerHost - 2)

// CauseHostCannotList is the HOST_UNAVAILABLE cause of an owner-filtered
// listing failed as a whole because a host cannot vouch for its records (see
// the comment at the top of this file).
const CauseHostCannotList = "HostCannotList"

// transientListCauses are the HOST_UNAVAILABLE causes of a host that is
// reported in unreachable_host_ids rather than failing the listing.
var transientListCauses = map[string]bool{
	CauseAgentUnreachable: true,
	CauseAgentTimeout:     true,
	CauseBreakerOpen:      true,
}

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
	// definite is set, with err, when the host cannot vouch for its
	// records or was not reached for a lasting reason: the whole listing
	// fails.
	definite bool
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
	return p.mergeOwnerList(hosts, results)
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
				// Not asked: the listing's budget ran out first.
				results[i] = ownerHostResult{err: budget.Err(), definite: true}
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
		return ownerHostResult{err: err, definite: ctx.Err() != nil || !transientListFailure(err)}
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

// transientListFailure reports whether err, a host's failed listing within
// the listing's budget, is a transient transport failure: the host could not
// be reached, timed out, or its breaker is open. Every other failure (an
// answer of the agent, a Hello or version refusal, a refused certificate, a
// host that left the inventory) is not.
func transientListFailure(err error) bool {
	if mutationOff(guardOwnerListDefiniteFails) {
		return true
	}
	if c := status.Code(err); c == codes.DeadlineExceeded || c == codes.Canceled {
		// The per-host deadline expired before the call was made (while
		// waiting for the host's Hello slot).
		return true
	}
	for _, d := range status.Convert(err).Details() {
		if info, ok := d.(*errdetails.ErrorInfo); ok && info.GetReason() == contracts.HostUnavailableReason &&
			info.GetDomain() == contracts.HostUnavailableErrorDomain {
			return transientListCauses[info.GetMetadata()[MetadataCause]]
		}
	}
	return false
}

// maxCannotListNamed bounds the hosts a failed listing names in its message.
const maxCannotListNamed = 8

// mergeOwnerList merges the hosts' results into one answer: the VMs of the
// hosts that answered with the filter applied and the transiently
// unreachable hosts in unreachable_host_ids; no owner_filter_applied when any
// host's agent does not apply the filter; otherwise a HOST_UNAVAILABLE
// failure of the whole listing when any host cannot vouch for its records.
func (p *Provider) mergeOwnerList(hosts []string, results []ownerHostResult) (*providerv1.ListVMsResponse, error) {
	resp := &providerv1.ListVMsResponse{OwnerFilterApplied: true}
	var unfiltered, cannot []string
	first := ""
	for i, host := range hosts {
		r := results[i]
		switch {
		case r.unfiltered:
			unfiltered = append(unfiltered, logID(host))
		case r.err != nil && r.definite:
			cause := ownerListFailureCause(r.err)
			p.log.Warn("owner-filtered ListVMs: a host cannot vouch for its records; failing the listing",
				"host", logID(host), "cause", cause)
			if first == "" {
				first = host
			}
			if len(cannot) < maxCannotListNamed {
				cannot = append(cannot, logID(host)+": "+cause)
			}
		case r.err != nil:
			p.log.Warn("owner-filtered ListVMs: a host could not be reached; reporting it unreachable, its VMs unknown",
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
		return &providerv1.ListVMsResponse{}, nil
	}
	if first != "" {
		return nil, cannotList(first, cannot)
	}
	return resp, nil
}

// cannotList is the failure of a whole owner-filtered listing: Unavailable
// with HOST_UNAVAILABLE (cause CauseHostCannotList), the first such host
// under the host key, and the hosts with their causes (never an agent's
// message) in the message.
func cannotList(first string, named []string) error {
	st := status.New(codes.Unavailable, "the owner-filtered listing cannot be answered: a host cannot vouch for its VMs ("+
		strings.Join(named, "; ")+")")
	withInfo, err := st.WithDetails(&errdetails.ErrorInfo{Reason: contracts.HostUnavailableReason,
		Domain:   contracts.HostUnavailableErrorDomain,
		Metadata: map[string]string{MetadataCause: CauseHostCannotList, contracts.HostUnavailableHostKey: first}})
	if err != nil {
		return st.Err()
	}
	return withInfo.Err()
}

// ownerListFailureCause names why a host could not be listed, for the log
// and the failure's message: NotAsked, the HOST_UNAVAILABLE cause, the
// agent's reason (with its cause), or the status code. Never an error
// message, which may quote the agent.
func ownerListFailureCause(err error) string {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return "NotAsked"
	}
	for _, d := range status.Convert(err).Details() {
		info, ok := d.(*errdetails.ErrorInfo)
		switch {
		case !ok:
			continue
		case info.GetReason() == contracts.HostUnavailableReason:
			return info.GetMetadata()[MetadataCause]
		case info.GetMetadata()[MetadataCause] != "":
			return info.GetReason() + "/" + info.GetMetadata()[MetadataCause]
		default:
			return info.GetReason()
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
