/*
Copyright 2025.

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

// Package scheduler is the operator-side placement scheduler for ADR-0007's
// clustered/orchestrator provider (P1, decision D4). It exposes a single pure
// function, Schedule, that chooses which Host in a HostPool a VirtualMachine
// should run on.
//
// # The brain owns the decision
//
// ADR-0007 D1 puts every scheduling decision in the operator and none in the
// provider. This package is that decision, factored out as a pure function so it
// is unit-testable without a cluster: no Kubernetes client, no I/O, no clock, no
// package-level mutable state. Everything Schedule needs — the resolved resource
// request, the optional VMPlacementPolicy, the pool policy, the candidate Hosts
// with their live status, the VM's current binding, and the already-placed VMs —
// arrives in the Request; the caller (a later ADR-0007 slice's controller)
// resolves those inputs and records the Result on VirtualMachine.status.placement.
//
// # Filter, then score
//
// Schedule is a deliberately dumb filter+score scheduler (D4: "start deliberately
// dumb"). It first FILTERS candidates down to the feasible set by applying hard
// constraints, then SCORES the survivors by the pool strategy plus soft
// preferences, and picks the best with a deterministic tie-break. See filter.go
// and score.go for the exact predicates and ordering.
//
//   - Filter (hard, all must hold): host is Ready and schedulable (not cordoned);
//     the request fits in the host's FREE capacity (its allocatable total times
//     the pool's overcommit ratio, minus the resources already committed to it
//     by bound, pending and assumed VMs in Request.PlacedVMs); the VMPlacementPolicy hard
//     constraints (host allow/deny list, node-selector against Host.spec.labels,
//     required CPU features, minimum per-host resources); D6 storage/network
//     visibility (the VM's required pool/network as a Host.spec.labels
//     requirement); the required machine type; strict host (anti-)affinity; and
//     required VM (anti-)affinity evaluated against the already-placed VMs.
//   - Score (soft, ranks the survivors): the pool Strategy (Spread favors the most
//     free (uncommitted) capacity / fewest bound VMs; BinPack favors the tightest host that
//     still fits), with soft VMPlacementPolicy constraints and preferred
//     (anti-)affinity applied as a preference bonus/penalty that ranks above the
//     raw strategy score. Ties break by ascending host id, so the same inputs
//     always yield the same host.
//
// # Idempotent on re-run
//
// Per D4, Schedule is idempotent: when the VM is already bound (Request.CurrentBinding
// is set) and that host still passes every filter, Schedule re-selects it without
// scoring, so a re-reconcile never churns a healthy placement. The one exception is
// a drained host: a bound host that is now cordoned (schedulable=false) or NotReady
// fails the filter, drops out of the feasible set, and the VM is re-placed
// elsewhere — which is exactly what an operator-initiated host drain needs.
//
// # Scope
//
// This package is the pure function and its tests only. The VirtualMachine
// controller resolves its inputs — including the committed placements it reads
// from the informer cache plus the in-flight ones held by the assume cache
// (package assume) — and records the result. VMPlacementPolicy constructs that do not map onto the flat Host+labels
// model (vSphere/Proxmox datastore/cluster/folder vocabulary, live-utilization
// caps, secure-boot/TPM security constraints) are honored where they map and
// documented where they are deferred; this package invents no new API.
package scheduler

import (
	"fmt"
	"time"

	v1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
)

// Host label conventions from ADR-0007 D6. The VM's required storage pools and
// networks (resolved by the caller from the VM's disks/attachments) become a
// Host.spec.labels requirement: only a host that asserts the matching label with
// value labelValueTrue can see that pool / carry that network, and only such a
// host is a feasible placement.
const (
	// LabelStoragePoolPrefix + pool name is the Host.spec.labels key that asserts
	// the host can see that storage pool, e.g. "storage.virtrigaud.io/pool-nfs01".
	LabelStoragePoolPrefix = "storage.virtrigaud.io/pool-"
	// LabelNetworkPrefix + network name is the Host.spec.labels key that asserts
	// the host has that network, e.g. "net.virtrigaud.io/br-vlan100".
	LabelNetworkPrefix = "net.virtrigaud.io/"
	// labelValueTrue is the value a visibility label must carry to count as present
	// (ADR-0007 D6 examples use "true").
	labelValueTrue = "true"
)

// scopeStrict is the VMPlacementPolicy affinity/anti-affinity Scope value that
// makes a rule a HARD filter. Any other scope (including the empty default and
// "preferred") is treated as a SOFT score preference — the conservative choice, so
// a mis-set scope can never accidentally make every host infeasible.
const scopeStrict = "strict"

// ResourceRequest is the VM's resolved resource demand. The caller resolves these
// numbers from VirtualMachine.spec.resources / the referenced VMClass before
// calling; the scheduler takes plain numbers and does no CRD lookups. Capacity fit
// is checked on CPU and MemoryMiB only (ADR-0007 D4); storage is a visibility
// constraint (D6), not a capacity-fit dimension here.
type ResourceRequest struct {
	// CPU is the number of vCPUs the VM needs.
	CPU int32
	// MemoryMiB is the memory the VM needs, in MiB.
	MemoryMiB int64
}

// PlacedVM is one VM that holds, or is about to hold, resources on a host: a VM
// bound there (status.placement.host), one whose Create is in flight there
// (status.placement.pendingHost), or one the caller has just scheduled there and
// whose record may not be visible yet (an assumption; ADR-0007 Addendum A,
// scheduler-accuracy amendment).
//
// Every PlacedVM counts toward its host's COMMITTED capacity: the scheduler sums
// Resources per host and subtracts the sum from the host's effective capacity
// before the fit check and the strategy score. A PlacedVM that is not
// CapacityOnly is also matched by the policy's VM (anti-)affinity label
// selectors and counted for the spread/binpack tie-break and the
// host-anti-affinity VM cap; the caller decides that scope (today: the
// scheduled VM's own namespace).
type PlacedVM struct {
	// Name is the VM's name (for the decision trace only).
	Name string
	// UID is the VM's stable identity (the caller uses the Kubernetes UID). The
	// scheduler counts each (UID, HostID) pair once, at the larger of the
	// listed sizes per resource, so a VM listed both from its durable record
	// and from an in-flight assumption (a create, or an admitted resize not yet
	// applied), or with the same host in placement.host and
	// placement.pendingHost, is not counted twice.
	// It also ignores every entry whose UID equals Request.VMUID, so a VM never
	// competes with itself. An empty UID is never de-duplicated.
	UID string
	// HostID is the host this VM is bound to, pending on, or assumed on (a Host
	// CR name). An entry with an empty HostID is ignored.
	HostID string
	// Labels are the VM's labels, matched by (anti-)affinity selectors.
	Labels map[string]string
	// Resources is the CPU/memory the VM holds on HostID. It is summed into the
	// host's committed capacity. The pool's overcommit ratios apply to the
	// host's capacity, never to this sum.
	Resources ResourceRequest
	// CapacityOnly marks a VM outside the scheduled VM's affinity scope (for
	// example another namespace's VM on the same Provider): it counts toward
	// committed capacity but is never matched by (anti-)affinity selectors nor
	// counted as a bound VM.
	CapacityOnly bool
}

// HostCommitted is committed capacity summed per host by the caller
// (Request.Committed): the vCPUs and memory (MiB) of the VMs summed on the
// host, and how many of them are in the scheduled VM's affinity scope (counted
// as bound VMs, like PlacedVMs entries not marked CapacityOnly).
type HostCommitted struct {
	CPU       int64
	MemoryMiB int64
	// VMs is how many VMs were summed; ScopedVMs how many of them are in the
	// affinity scope (only ScopedVMs reaches the scheduling decision).
	VMs       int
	ScopedVMs int
}

// Add sums one VM holding r on the host into c (saturating, like the
// scheduler's own sums); scoped marks a VM in the affinity scope.
func (c HostCommitted) Add(r ResourceRequest, scoped bool) HostCommitted {
	c.CPU = SaturatingAdd(c.CPU, nonNegative(int64(r.CPU)))
	c.MemoryMiB = SaturatingAdd(c.MemoryMiB, nonNegative(r.MemoryMiB))
	c.VMs++
	if scoped {
		c.ScopedVMs++
	}
	return c
}

// NeedsPlacedVMLabels reports whether scheduling under policy matches placed
// VMs' labels (VM affinity or anti-affinity terms): every VM in the
// scheduled VM's affinity scope must then be listed in Request.PlacedVMs, not
// summed into Request.Committed.
func NeedsPlacedVMLabels(policy *v1beta1.VMPlacementPolicy) bool {
	if policy == nil {
		return false
	}
	return (policy.Spec.Affinity != nil && policy.Spec.Affinity.VMAffinity != nil) ||
		(policy.Spec.AntiAffinity != nil && policy.Spec.AntiAffinity.VMAntiAffinity != nil)
}

// Request is the pure, self-contained input to Schedule. It carries no Kubernetes
// client and no I/O handle: the caller resolves everything before calling.
type Request struct {
	// Resources is the VM's resolved CPU/memory demand.
	Resources ResourceRequest

	// Policy is the optional VMPlacementPolicy governing this VM (from
	// spec.placementRef). nil means "no policy": fit + strategy only.
	Policy *v1beta1.VMPlacementPolicy

	// Pool carries the scheduling strategy and overcommit ratios for the HostPool
	// the VM is being placed into.
	Pool v1beta1.HostPoolSpec

	// Candidates are the pool's Hosts with their live status (populated by the
	// inventory-sync controller). The scheduler does not fetch them.
	Candidates []v1beta1.Host

	// CurrentBinding is the host id this VM is already bound to
	// (VirtualMachine.status.placement.host), or "" when unbound. It drives the
	// idempotent re-selection in D4.
	CurrentBinding string

	// PlacedVMs is every VM that holds or is about to hold resources on a
	// candidate: bound, pending and assumed VMs of the same Provider, in any
	// namespace. Each counts toward its host's committed capacity; those not
	// marked CapacityOnly also drive VM (anti-)affinity matching and per-host
	// bound-VM counts. Caller-supplied.
	PlacedVMs []PlacedVM

	// Committed is committed capacity the caller has already summed per host
	// for VMs it does NOT list in PlacedVMs (nil: none). It is added to what
	// PlacedVMs commits. The caller keeps the two disjoint — a VM (UID, host)
	// is either listed or summed, never both — excludes the scheduled VM from
	// it, and sums a VM into it only when nothing needs it individually: not
	// when an assumption of the same UID must be merged with it, and not when
	// it is in the scheduled VM's affinity scope while the policy has VM
	// (anti-)affinity terms (NeedsPlacedVMLabels), which match labels.
	Committed map[string]HostCommitted

	// VMUID identifies the VM being scheduled (its Kubernetes UID). PlacedVMs
	// entries with this UID are ignored: the VM's own binding, pending host or
	// earlier assumption never counts against its own placement. Empty means
	// there is no self entry to skip.
	VMUID string

	// ExcludedHosts are hosts (Host CR names) the caller has ruled out for THIS
	// VM, whatever their fit — e.g. a host where a Create of the VM was refused
	// with a name conflict (ADR-0007 Addendum A, A2 amendment;
	// VirtualMachine.status.placement.excludedHosts). They are rejected first,
	// with the RejectionExcludedForVM category, so a caller can tell "every
	// candidate is excluded" apart from any other no-fit.
	ExcludedHosts []string

	// RequiredStoragePools are the storage pools the VM's disks need (resolved by
	// the caller). Each becomes a required Host.spec.labels visibility check
	// (LabelStoragePoolPrefix + name), ADR-0007 D6.
	RequiredStoragePools []string

	// RequiredNetworks are the networks the VM's attachments need (resolved by the
	// caller). Each becomes a required Host.spec.labels visibility check
	// (LabelNetworkPrefix + name), ADR-0007 D6.
	RequiredNetworks []string

	// RequiredMachineType, when non-empty, requires the host to advertise it in
	// status.machineTypes. Caller-resolved (VMClass/firmware); VMPlacementPolicy
	// carries no machine-type vocabulary, so this is a Request input, not a policy
	// field.
	RequiredMachineType string

	// RequiredStorageBytes, when positive, is the disk space the VM's disk
	// needs on the host's storage: a migration target's source disk virtual
	// size (ADR-0007 Addendum B, B7.4). A host whose
	// status.allocatableStorageBytes is lower — or not reported, so the space
	// cannot be proven — is filtered out. It is a filter only: the free space
	// the inventory reports is not reduced by other VMs' pending disks.
	RequiredStorageBytes int64

	// RequiredHost, when non-empty, is the only host the VM may be placed on:
	// the host its migration already imported its disk to (ADR-0007
	// Addendum B), which exists nowhere else on host-local storage. Every
	// other candidate is filtered out (RejectionNotRequiredHost).
	RequiredHost string

	// HeartbeatMaxAge, when positive, rejects every candidate whose
	// status.lastHeartbeatTime is absent or older than HeartbeatMaxAge at Now
	// (RejectionHeartbeatStale). The caller sets it for the hosts of a
	// Provider whose type runs a per-host agent, so a Ready health left by a
	// Host controller that stopped writing cannot outlive the maximum host
	// inventory age; zero (every other Provider) checks nothing.
	HeartbeatMaxAge time.Duration

	// RequireStorageReady, set by the caller for the hosts of a Provider
	// whose type runs a per-host agent, rejects every candidate whose
	// StorageReady condition is False (its default storage pool is not ready),
	// and makes the RequiredStorageBytes check use the free space of the
	// host's default pool (status.agentStorage.pools[0]) less the headroom
	// the agent leaves, when the host's report is current (StorageReady True
	// and observed within HeartbeatMaxAge); a host without a current report
	// is rejected for a disk-space need (the space cannot be proven). An absent or Unknown condition rejects nothing. False
	// (every other Provider) checks nothing.
	RequireStorageReady bool

	// Now is the clock HeartbeatMaxAge is measured on (zero: time.Now()).
	Now time.Time
}

// Result is the scheduler's decision for a feasible placement.
type Result struct {
	// HostID is the chosen host — the Host CR name to bind the VM to and to send
	// as target_host_id on the wire (a later slice).
	HostID string

	// Reason is a human-readable decision trace suitable for
	// VirtualMachine.status.placement.reason: which strategy ran, the winning
	// host's score inputs, and how many hosts were feasible.
	Reason string
}

// Schedule chooses a Host for the VM described by req. It filters the candidates
// to the feasible set, honors idempotent re-selection of the current binding, then
// scores and picks the best survivor with a deterministic tie-break.
//
// It returns a *NoFeasibleHostError (matching ErrNoFeasibleHost) when no candidate
// survives the filters, with the per-host breakdown of which filter eliminated
// each one. It returns an ordinary error only for a malformed input the caller
// must fix (an unparseable pool overcommit ratio, a malformed affinity label
// selector). It never panics.
func Schedule(req Request) (Result, error) {
	ec, err := newEvalContext(req)
	if err != nil {
		return Result{}, err
	}

	// FILTER: reduce candidates to the feasible set, recording why each rejected
	// host was eliminated so a no-fit is explainable.
	feasible := make([]*v1beta1.Host, 0, len(req.Candidates))
	rejections := make([]HostRejection, 0, len(req.Candidates))
	for i := range req.Candidates {
		h := &req.Candidates[i]
		reason, detail, ferr := ec.filterHost(h)
		if ferr != nil {
			return Result{}, ferr
		}
		if reason == "" {
			feasible = append(feasible, h)
			continue
		}
		rej := HostRejection{HostID: h.Name, Reason: reason, Detail: detail}
		if sf := ec.capacityShortfall(h, reason); sf != nil {
			rej.Shortfall = sf
			rej.Detail = sf.String()
		}
		rejections = append(rejections, rej)
	}

	if len(feasible) == 0 {
		nf := newNoFeasibleHostError(len(req.Candidates), rejections)
		nf.Request = req.Resources
		return Result{}, nf
	}

	// IDEMPOTENCY (D4): a VM already bound re-selects its current host when that
	// host is still feasible — no scoring, no churn. A drained host (cordoned /
	// NotReady) already failed the filter above and is not in `feasible`, so this
	// naturally falls through to re-placement.
	if req.CurrentBinding != "" {
		for _, h := range feasible {
			if h.Name == req.CurrentBinding {
				return Result{
					HostID: h.Name,
					Reason: fmt.Sprintf("re-selected current binding %q (idempotent; host still feasible among %d of %d candidate host(s))%s",
						h.Name, len(feasible), len(req.Candidates), ec.policySuffix()),
				}, nil
			}
		}
	}

	// SCORE: rank the survivors by pool strategy + soft preferences, deterministic
	// tie-break by host id.
	best, err := ec.pickBest(feasible)
	if err != nil {
		return Result{}, err
	}
	return best, nil
}
