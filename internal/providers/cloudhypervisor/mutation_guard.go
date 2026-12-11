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

// mutationGuard names a safety check of the Provider that a mutation test
// build can switch off, so that a test proves it notices the check's
// removal. In every ordinary build mutationOff is a constant false; only a
// test binary built with the virtrigaud_mutation build tag reads the
// VIRTRIGAUD_MUTATION environment variable.
type mutationGuard string

// The Provider's mutation guards.
const (
	// guardLeaseGateFencingOnly: the lease gate compares only grants at
	// grant version 3 with the armed fencing epoch; identity-mode grants
	// are relayed.
	guardLeaseGateFencingOnly mutationGuard = "lease-gate-fencing-grants-only"
	// guardOwnerListUnreachableReported: an owner-filtered listing names
	// every host it could not list in unreachable_host_ids; none is
	// silently left out.
	guardOwnerListUnreachableReported mutationGuard = "owner-list-unreachable-reported"
	// guardOwnerListAllHostsFilter: an owner-filtered listing in which any
	// host's agent did not apply the filter is answered without
	// owner_filter_applied.
	guardOwnerListAllHostsFilter mutationGuard = "owner-list-all-hosts-filter"
	// guardOwnerListHostStamped: every VM of an owner-filtered listing is
	// tagged with the host the Provider asked, not the host its answer
	// names.
	guardOwnerListHostStamped mutationGuard = "owner-list-host-stamped"
	// guardOwnerListDefiniteFails: a host that answered a refusal, or was
	// not reached for a lasting reason, fails the whole owner-filtered
	// listing instead of being reported unreachable.
	guardOwnerListDefiniteFails mutationGuard = "owner-list-definite-fails"
	// guardOwnerListRefusalNotCounted: an agent's answer to an
	// owner-filtered listing never counts toward the host's breaker.
	guardOwnerListRefusalNotCounted mutationGuard = "owner-list-refusal-not-counted"
)

// mutationGuards lists every Provider mutation guard.
func mutationGuards() []mutationGuard {
	return []mutationGuard{guardLeaseGateFencingOnly, guardOwnerListUnreachableReported, guardOwnerListAllHostsFilter,
		guardOwnerListHostStamped, guardOwnerListDefiniteFails, guardOwnerListRefusalNotCounted}
}
