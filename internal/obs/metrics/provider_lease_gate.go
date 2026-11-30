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

package metrics

import "github.com/prometheus/client_golang/prometheus"

// Lease gate states: the bounded values of the reason label of
// virtrigaud_provider_lease_gate_armed.
const (
	// LeaseGateArmed: the gate is armed.
	LeaseGateArmed = "armed"
	// LeaseGateNoEpoch: the Lease names no epoch for the Provider.
	LeaseGateNoEpoch = "no_epoch"
	// LeaseGateLeaseMissing: the Lease does not exist.
	LeaseGateLeaseMissing = "lease_missing"
	// LeaseGateForbidden: the Provider may not read the Lease.
	LeaseGateForbidden = "forbidden"
	// LeaseGateUnread: the Lease has not been read recently (an API error,
	// or not yet).
	LeaseGateUnread = "unread"
)

// leaseGateReasons are every state, so each is reported (0 or 1).
var leaseGateReasons = []string{LeaseGateArmed, LeaseGateNoEpoch, LeaseGateLeaseMissing, LeaseGateForbidden, LeaseGateUnread}

// providerLeaseGateArmed is 1 for the lease gate's current state, 0 for the
// others (host-scoped fencing, development builds).
var providerLeaseGateArmed = registerer.NewGaugeVec(
	prometheus.GaugeOpts{
		Name: "virtrigaud_provider_lease_gate_armed",
		Help: "1 for the current state of the Provider's lease gate (reason armed, no_epoch, lease_missing, forbidden or unread), " +
			"else 0, by provider type.",
	},
	[]string{"provider_type", "reason"},
)

// SetProviderLeaseGateState records the lease gate's state reason, one of the
// LeaseGate* constants.
func SetProviderLeaseGateState(providerType, reason string) {
	for _, r := range leaseGateReasons {
		v := 0.0
		if r == reason {
			v = 1
		}
		providerLeaseGateArmed.WithLabelValues(providerType, r).Set(v)
	}
}
