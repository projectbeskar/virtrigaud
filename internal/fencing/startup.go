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

package fencing

import (
	"errors"
	"fmt"
	"time"

	"github.com/projectbeskar/virtrigaud/internal/devgate"
)

// Manager flags of the fencing authority (development builds only).
const (
	// DevFencingAuthorityFlagName enables the fencing authority.
	DevFencingAuthorityFlagName = "dev-fencing-authority"
	// DevAuthorityHoldFlagName holds every fencing Provider.
	DevAuthorityHoldFlagName = "dev-authority-hold"
	// DevAuthorityLogOutageGraceFlagName sets the authority log outage
	// grace (Config.LogOutageGrace; default 0, strict).
	DevAuthorityLogOutageGraceFlagName = "dev-authority-log-outage-grace"
	// DevFencingNamespaceFlagName names the manager namespace (default: the
	// pod's ServiceAccount namespace).
	DevFencingNamespaceFlagName = "dev-fencing-namespace"
	// LeaderElectFlagName is the manager's leader-election flag, mandatory
	// with fencing.
	LeaderElectFlagName = "leader-elect"
	// DevRecoveryMaxPendingFlagName caps the non-final recovery requests
	// per namespace that are evaluated past authorisation
	// (RecoveryReconciler.MaxPendingPerNamespace; 0 is the default).
	DevRecoveryMaxPendingFlagName = "dev-fencing-recovery-max-pending-per-namespace"
	// DevCeremonyGroupFlagName names the group whose members may create
	// authority issuer certificate ConfigMaps (the authority objects
	// admission policy the manager checks names it; default
	// DefaultCeremonyGroup).
	DevCeremonyGroupFlagName = "dev-fencing-ceremony-group"
)

// CheckCeremonyGroup refuses a ceremony group other than the default
// without fencing, and one that is not a ValidCeremonyGroup.
func CheckCeremonyGroup(enabled bool, group string) error {
	switch {
	case group != DefaultCeremonyGroup && !enabled:
		return fmt.Errorf("--%s needs --%s", DevCeremonyGroupFlagName, DevFencingAuthorityFlagName)
	case !ValidCeremonyGroup(group):
		return fmt.Errorf("--%s %q is not a valid group name (1 to 256 printable characters, no quote or backslash, "+
			"not a system group)", DevCeremonyGroupFlagName, group)
	}
	return nil
}

// CheckRecoveryMaxPending refuses a recovery request cap without fencing,
// or outside 0..MaxMaxPendingRecoveryRequests (0: the default,
// DefaultMaxPendingRecoveryRequests).
func CheckRecoveryMaxPending(enabled bool, n int) error {
	switch {
	case n != 0 && !enabled:
		return fmt.Errorf("--%s needs --%s", DevRecoveryMaxPendingFlagName, DevFencingAuthorityFlagName)
	case n < 0 || n > MaxMaxPendingRecoveryRequests:
		return fmt.Errorf("--%s %d is outside 0..%d", DevRecoveryMaxPendingFlagName, n, MaxMaxPendingRecoveryRequests)
	}
	return nil
}

// Election timing of a fencing manager: controller-runtime's defaults,
// stated so the lock's term-local guard counts the same lease duration.
const (
	// LeaseDuration is the leader election's lease duration.
	LeaseDuration = 15 * time.Second
	// RenewDeadline is the leader election's renew deadline.
	RenewDeadline = 10 * time.Second
	// RetryPeriod is the leader election's retry period.
	RetryPeriod = 2 * time.Second
)

// CheckStartup refuses a manager configuration fencing cannot run with:
// fencing in a build without the development gate, fencing without leader
// election (mandatory even with one replica: the election Lease carries the
// epochs), fencing without the operation signer (the install id and the
// authority generation come from it), and the hold or the namespace flag
// without fencing.
func CheckStartup(enabled, hold bool, namespace string, leaderElect, signerLoaded bool) error {
	if !enabled {
		if hold {
			return fmt.Errorf("--%s needs --%s", DevAuthorityHoldFlagName, DevFencingAuthorityFlagName)
		}
		if namespace != "" {
			return fmt.Errorf("--%s needs --%s", DevFencingNamespaceFlagName, DevFencingAuthorityFlagName)
		}
		return nil
	}
	if !devgate.Compiled {
		return fmt.Errorf("--%s: %w", DevFencingAuthorityFlagName, devgate.ErrNotCompiled)
	}
	if !leaderElect {
		return fmt.Errorf("--%s is mandatory with --%s, even with a single replica", LeaderElectFlagName,
			DevFencingAuthorityFlagName)
	}
	if !signerLoaded {
		return errors.New("--" + DevFencingAuthorityFlagName + " needs the development operation signer " +
			"(the install id and the authority generation come from it)")
	}
	return nil
}

// CheckLogOutageGrace refuses an authority log outage grace without fencing,
// below 0 or above MaxLogOutageGrace.
func CheckLogOutageGrace(enabled bool, grace time.Duration) error {
	switch {
	case grace != 0 && !enabled:
		return fmt.Errorf("--%s needs --%s", DevAuthorityLogOutageGraceFlagName, DevFencingAuthorityFlagName)
	case grace < 0 || grace > MaxLogOutageGrace:
		return fmt.Errorf("--%s %s is outside 0..%s", DevAuthorityLogOutageGraceFlagName, grace, MaxLogOutageGrace)
	}
	return nil
}
