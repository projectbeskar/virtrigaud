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

package pool

import (
	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
)

// ContractReason is the reason a host answer carries for a pool in status st
// (StoragePoolState.reason): "" when the pool is ready, otherwise one value of
// the contract's closed set (hostidentity.StoragePoolReasons). The detail is
// never carried: it may name a probe or a field, and the contract carries no
// path or identifier. The agent's own reasons that the contract does not
// have map to the closest contract reason: a pool that owes a verification
// pass is REREGISTERED_VERIFYING, a failed recovery (retried) and any reason
// that is not a pool state are RECOVERING.
func ContractReason(st Status) string {
	if st.Ready {
		return ""
	}
	switch st.Reason {
	case ReasonNotRegistered:
		return hostidentity.StoragePoolNotRegistered
	case ReasonNotMounted:
		return hostidentity.StoragePoolNotMounted
	case ReasonMarkerInvalid:
		return hostidentity.StoragePoolMarkerInvalid
	case ReasonForeignHost:
		return hostidentity.StoragePoolForeignHost
	case ReasonIdentityMismatch:
		return hostidentity.StoragePoolIdentityMismatch
	case ReasonUnsupportedFS:
		return hostidentity.StoragePoolUnsupportedFS
	case ReasonDuplicatePool:
		return hostidentity.StoragePoolDuplicate
	case ReasonPoolRolledBack:
		return hostidentity.StoragePoolRolledBack
	case ReasonJournalLost:
		return hostidentity.StoragePoolJournalLost
	case ReasonFsyncFault:
		return hostidentity.StoragePoolFsyncFault
	case ReasonMarkerChanged:
		return hostidentity.StoragePoolMarkerChanged
	case ReasonLowSpace:
		return hostidentity.StoragePoolLowSpace
	case ReasonRecovering:
		if st.VerifyPass || st.Detail == detailVerifyPass {
			return hostidentity.StoragePoolReregisteredVerifying
		}
		return hostidentity.StoragePoolRecovering
	case ReasonRecoveryFailed:
		return hostidentity.StoragePoolRecovering
	}
	if guard.Off(guard.StorageReasonClosed) {
		return string(st.Reason)
	}
	return hostidentity.StoragePoolRecovering
}
