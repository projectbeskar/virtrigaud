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
)

// mutationGuards lists every Provider mutation guard.
func mutationGuards() []mutationGuard {
	return []mutationGuard{guardLeaseGateFencingOnly}
}
