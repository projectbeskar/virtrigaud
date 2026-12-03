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
	"slices"
	"strings"
	"testing"

	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
)

// allReasons are every Reason the pool layer defines.
var allReasons = []Reason{
	ReasonReady, ReasonNotRegistered, ReasonNotMounted, ReasonMarkerInvalid, ReasonForeignHost, ReasonIdentityMismatch,
	ReasonUnsupportedFS, ReasonDuplicatePool, ReasonPoolRolledBack, ReasonJournalLost, ReasonFsyncFault,
	ReasonMarkerChanged, ReasonRecovering, ReasonRecoveryFailed, ReasonLowSpace, ReasonRefused, ReasonGrowHardHold,
	ReasonGrowNotHeld, ReasonGrowEnrolmentFrozen, ReasonGrowBindingBusy,
}

// TestContractReason_Closed: every reason the pool layer has, with any
// detail, maps to "" for a ready pool and otherwise to a value of the
// contract's closed set, never to the agent's detail (which may name a probe
// or a path).
func TestContractReason_Closed(t *testing.T) {
	for _, r := range append(slices.Clone(allReasons), "SOMETHING_NEW") {
		for _, detail := range []string{"", detailVerifyPass, detailForeignStore, "/srv/pools/fast"} {
			st := Status{Name: "fast", Path: "/srv/pools/fast", Reason: r, Detail: detail}
			got := ContractReason(st)
			if !slices.Contains(hostidentity.StoragePoolReasons, got) {
				t.Errorf("ContractReason(%s, %q) = %q, not in the closed set", r, detail, got)
			}
			if strings.Contains(got, "/") || (detail != "" && strings.Contains(got, detail)) {
				t.Errorf("ContractReason(%s, %q) = %q carries the detail", r, detail, got)
			}
			st.Ready = true
			if got := ContractReason(st); got != "" {
				t.Errorf("ContractReason of a ready pool (%s) = %q, want none", r, got)
			}
		}
	}
}

func TestContractReason_Mapping(t *testing.T) {
	for st, want := range map[Status]string{
		{Reason: ReasonNotMounted}:                              hostidentity.StoragePoolNotMounted,
		{Reason: ReasonFsyncFault}:                              hostidentity.StoragePoolFsyncFault,
		{Reason: ReasonDuplicatePool}:                           hostidentity.StoragePoolDuplicate,
		{Reason: ReasonPoolRolledBack}:                          hostidentity.StoragePoolRolledBack,
		{Reason: ReasonLowSpace}:                                hostidentity.StoragePoolLowSpace,
		{Reason: ReasonRecovering}:                              hostidentity.StoragePoolRecovering,
		{Reason: ReasonRecovering, VerifyPass: true}:            hostidentity.StoragePoolReregisteredVerifying,
		{Reason: ReasonRecovering, Detail: detailVerifyPass}:    hostidentity.StoragePoolReregisteredVerifying,
		{Reason: ReasonRecoveryFailed}:                          hostidentity.StoragePoolRecovering,
		{Reason: ReasonGrowHardHold}:                            hostidentity.StoragePoolRecovering,
		{Reason: ReasonNotRegistered, Detail: detailIncomplete}: hostidentity.StoragePoolNotRegistered,
	} {
		if got := ContractReason(st); got != want {
			t.Errorf("ContractReason(%+v) = %q, want %q", st, got, want)
		}
	}
	// Each contract reason the pool layer can produce is reached by its own
	// pool reason (the one-to-one part of the mapping).
	reached := map[string]bool{}
	for _, r := range allReasons {
		reached[ContractReason(Status{Reason: r})] = true
	}
	reached[ContractReason(Status{Reason: ReasonRecovering, VerifyPass: true})] = true
	for _, r := range hostidentity.StoragePoolReasons {
		if !reached[r] {
			t.Errorf("contract reason %s is never reported", r)
		}
	}
}
