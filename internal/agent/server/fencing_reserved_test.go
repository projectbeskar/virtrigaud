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

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/projectbeskar/virtrigaud/internal/agent/trust/trusttest"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// Host-scoped fencing is reserved and not implemented. These tests pin what
// the agent does with its shapes today.

// TestFencing_GetHostInfoIgnoresFencingVersion: a GetHostInfo that asks for
// a fencing version is answered exactly as one that does not: no fencing
// state, no echo, the identity mode; with the ledger protocol too.
func TestFencing_GetHostInfoIgnoresFencingVersion(t *testing.T) {
	e := newEnv(t)
	pc := providerv1.NewProviderClient(e.dial(e.provider(), 0))
	for _, ledger := range []uint32{0, 2} {
		for _, v := range []uint32{1, 3, 1 << 31} {
			info, err := pc.GetHostInfo(ctx(t), &providerv1.GetHostInfoRequest{AnswerNonce: nonce(7), LedgerVersion: ledger, FencingVersion: v})
			require.NoError(t, err)
			a := verifyAnswer(t, e, info.GetHostAnswer())
			assert.Nil(t, a.GetFencing(), "fencing_version %d", v)
			assert.Zero(t, a.GetContext().GetFencingVersionEcho(), "fencing_version %d", v)
			assert.Equal(t, providerv1.AgentMode_AGENT_MODE_IDENTITY, a.GetMode())
			assert.Equal(t, ledger, a.GetContext().GetLedgerVersionEcho())
		}
	}
}

// TestFencing_AuthorityRequestsRefused: the agent refuses a challenge with a
// fencing_version or a TIME or RESET purpose and an attestation with an
// authority record (INVALID_ARGUMENT, before anything is decided, as it
// refused the fields when it did not know them), and does not serve the
// reserved Activate, Admin and TimeSync methods (Unimplemented).
func TestFencing_AuthorityRequestsRefused(t *testing.T) {
	e := newAuthEnv(t)
	for name, req := range map[string]*providerv1.ChallengeRequest{
		"fencing_version": {TargetHostId: trusttest.HostName, AnswerNonce: nonce(1), Purpose: pAttest, FencingVersion: 1},
		"purpose TIME":    {TargetHostId: trusttest.HostName, AnswerNonce: nonce(1), Purpose: providerv1.ChallengePurpose_CHALLENGE_PURPOSE_TIME},
		"purpose RESET":   {TargetHostId: trusttest.HostName, AnswerNonce: nonce(1), Purpose: providerv1.ChallengePurpose_CHALLENGE_PURPOSE_RESET},
	} {
		_, err := e.ha.Challenge(ctx(t), req)
		assert.Equal(t, codes.InvalidArgument, status.Code(err), "%s: %v", name, err)
	}

	// A valid attestation grant for a real challenge, refused only for the
	// authority record beside it; the challenge stays outstanding.
	c := e.challenge(t, pAttest)
	g := e.attestGrant(t, c.GetChallengeNonce(), e.store.Position(), nil)
	record := &providerv1.SignedBlob{Body: []byte{1}, Signature: []byte{2}, SignerCertificate: []byte{3}, BodyType: "provider.v1.EALRecord"}
	_, err := e.ha.Attest(ctx(t), &providerv1.AttestRequest{TargetHostId: trusttest.HostName, AnswerNonce: nonce(0x32), Grant: g,
		AuthorityRecord: record})
	assert.Equal(t, codes.InvalidArgument, status.Code(err), "attest with authority_record: %v", err)
	_, attested := e.store.Attestation()
	assert.False(t, attested, "nothing was applied")
	wantOutcome(t, e.attest(t, g), providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_APPLIED, "")

	_, err = e.ha.Activate(ctx(t), &providerv1.ActivateRequest{TargetHostId: trusttest.HostName, AnswerNonce: nonce(5), Grant: g})
	assert.Equal(t, codes.Unimplemented, status.Code(err), "Activate: %v", err)
	_, err = e.ha.Admin(ctx(t), &providerv1.AdminRequest{TargetHostId: trusttest.HostName, AnswerNonce: nonce(6), Grant: g})
	assert.Equal(t, codes.Unimplemented, status.Code(err), "Admin: %v", err)
	_, err = e.ha.TimeSync(ctx(t), &providerv1.TimeSyncRequest{TargetHostId: trusttest.HostName, AnswerNonce: nonce(7), Grant: g})
	assert.Equal(t, codes.Unimplemented, status.Code(err), "TimeSync: %v", err)
}

// TestFencing_ReservedMethodsNotServedWithoutAuthority: a server without an
// Authority (a release build) serves none of the host authority methods,
// the reserved ones included.
func TestFencing_ReservedMethodsNotServedWithoutAuthority(t *testing.T) {
	e := newEnv(t)
	ha := providerv1.NewHostAuthorityClient(e.dial(e.provider(), 0))
	_, err := ha.Activate(ctx(t), &providerv1.ActivateRequest{TargetHostId: trusttest.HostName, AnswerNonce: nonce(1)})
	assert.Equal(t, codes.Unimplemented, status.Code(err), "Activate: %v", err)
	_, err = ha.Admin(ctx(t), &providerv1.AdminRequest{TargetHostId: trusttest.HostName, AnswerNonce: nonce(2)})
	assert.Equal(t, codes.Unimplemented, status.Code(err), "Admin: %v", err)
	_, err = ha.TimeSync(ctx(t), &providerv1.TimeSyncRequest{TargetHostId: trusttest.HostName, AnswerNonce: nonce(3)})
	assert.Equal(t, codes.Unimplemented, status.Code(err), "TimeSync: %v", err)
}
