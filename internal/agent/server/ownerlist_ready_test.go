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

package server_test

import (
	"testing"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	"github.com/projectbeskar/virtrigaud/internal/agent/server"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// listFilter is the owner-filtered request of these tests.
var listFilter = &providerv1.ListVMsRequest{OwnerNamespace: "team-a", OwnerName: "web"}

// causeOf is the cause in err's ErrorInfo metadata.
func causeOf(err error) string {
	for _, d := range status.Convert(err).Details() {
		if info, ok := d.(*errdetails.ErrorInfo); ok {
			return info.GetMetadata()[server.MetadataCause]
		}
	}
	return ""
}

// requireUnattested requires err to be the UNATTESTED refusal with cause.
func requireUnattested(t *testing.T, err error, cause string) {
	t.Helper()
	if status.Code(err) != codes.Unavailable || reasonOf(err) != opstore.ReasonUnattested || causeOf(err) != cause {
		t.Fatalf("%v (cause %q), want Unavailable UNATTESTED with cause %q", err, causeOf(err), cause)
	}
}

// TestListVMs_RefusedAwaitingAttestation: an agent with an Authority that has
// not been attested since it started answers no listing (UNATTESTED,
// awaiting_attestation); once attested it answers.
func TestListVMs_RefusedAwaitingAttestation(t *testing.T) {
	e := newAuthEnv(t)
	_, err := e.client().ListVMs(ctx(t), listFilter)
	requireUnattested(t, err, server.CauseAwaitingAttestation)

	c := e.challenge(t, pAttest).GetChallengeNonce()
	wantOutcome(t, e.attest(t, e.attestGrant(t, c, e.store.Position(), nil)), providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_APPLIED, "")
	resp, err := e.client().ListVMs(ctx(t), listFilter)
	if err != nil || !resp.GetOwnerFilterApplied() {
		t.Fatalf("after the attestation: %v, %v", resp, err)
	}
}

// TestListVMs_RefusedAfterLedgerAheadQuarantine: an attestation beyond the
// store's chain quarantines it; the agent then answers no listing.
func TestListVMs_RefusedAfterLedgerAheadQuarantine(t *testing.T) {
	e := newAuthEnv(t)
	c := e.challenge(t, pAttest).GetChallengeNonce()
	pos := e.store.Position()
	pos.Seq += 5
	wantOutcome(t, e.attest(t, e.attestGrant(t, c, pos, nil)), providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_QUARANTINED,
		string(journal.LostLedgerAhead))
	e.agent.set(providerv1.AgentState_AGENT_STATE_QUARANTINED, string(journal.LostLedgerAhead))
	_, err := e.client().ListVMs(ctx(t), listFilter)
	if status.Code(err) != codes.FailedPrecondition || reasonOf(err) != opstore.ReasonQuarantined {
		t.Fatalf("%v, want FailedPrecondition QUARANTINED", err)
	}
}

// TestListVMs_RefusedWhileNotReady: an agent whose store has not established
// continuity, or that reports a cause the readiness gate names, answers no
// listing.
func TestListVMs_RefusedWhileNotReady(t *testing.T) {
	e := newOpsEnv(t)
	e.agent.set(providerv1.AgentState_AGENT_STATE_UNATTESTED, "")
	_, err := e.client().ListVMs(ctx(t), listFilter)
	requireUnattested(t, err, server.CauseStoreNotReady)

	e.agent.set(providerv1.AgentState_AGENT_STATE_READY, "")
	e.agent.setCause(server.CauseFreezeIncomplete)
	_, err = e.client().ListVMs(ctx(t), listFilter)
	requireUnattested(t, err, server.CauseFreezeIncomplete)
}

// TestListVMs_StoreQuarantinedAfterTheReadinessCheck: a store quarantined
// before the agent's state says so (the readiness check passes) is caught by
// the store itself: the listing is refused QUARANTINED, never answered.
func TestListVMs_StoreQuarantinedAfterTheReadinessCheck(t *testing.T) {
	e := newOpsEnv(t)
	e.createAndWait(uidWeb, "team-a", "web")
	e.store.Journal().Quarantine(journal.LostLedgerAhead, "test")
	_, err := e.client().ListVMs(ctx(t), listFilter)
	if status.Code(err) != codes.FailedPrecondition || reasonOf(err) != opstore.ReasonQuarantined {
		t.Fatalf("%v, want FailedPrecondition QUARANTINED", err)
	}
}
