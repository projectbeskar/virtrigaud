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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// Host-scoped fencing is reserved and not implemented. The Provider relays
// the fencing fields of the requests it routes exactly as it relayed them
// when they were unknown fields (byte for byte; the agent judges them), and
// routes none of the three reserved host authority methods.

// reservedFencingMethods are the host authority methods reserved for
// host-scoped fencing.
var reservedFencingMethods = map[string]bool{
	providerv1.HostAuthority_Activate_FullMethodName: true,
	providerv1.HostAuthority_Admin_FullMethodName:    true,
	providerv1.HostAuthority_TimeSync_FullMethodName: true,
}

// TestFencingReserved_FieldsForwardedUnchanged: a GetHostInfo with a
// fencing_version, a challenge with a fencing_version and an attestation
// with an authority record reach the addressed agent byte for byte.
func TestFencingReserved_FieldsForwardedUnchanged(t *testing.T) {
	p := newPKI(t)
	a := newAuthorityAgent(t, p, "host-a")
	cc := served(t, newProvider(t, p, Options{}, a))
	nonce := make([]byte, nonceLen)
	grant := &providerv1.OperationGrant{Body: []byte("opaque"), Signature: []byte("sig"), SignerCertChain: [][]byte{[]byte("leaf")}}
	record := &providerv1.SignedBlob{Body: []byte{1}, Signature: []byte{2}, SignerCertificate: []byte{3}, BodyType: "provider.v1.EALRecord"}

	host := &providerv1.GetHostInfoRequest{HostId: "host-a", AnswerNonce: nonce, FencingVersion: 1}
	_, err := providerv1.NewProviderClient(cc).GetHostInfo(ctx(t), host)
	require.NoError(t, err)

	authority := map[string]proto.Message{
		providerv1.HostAuthority_Challenge_FullMethodName: &providerv1.ChallengeRequest{TargetHostId: "host-a", AnswerNonce: nonce,
			Purpose: providerv1.ChallengePurpose_CHALLENGE_PURPOSE_ATTEST, FencingVersion: 1},
		providerv1.HostAuthority_Attest_FullMethodName: &providerv1.AttestRequest{TargetHostId: "host-a", AnswerNonce: nonce, Grant: grant,
			AuthorityRecord: record},
	}
	sent := [][]byte{mustMarshal(t, host)}
	for method, req := range authority {
		raw := mustMarshal(t, req)
		sent = append(sent, raw)
		_, err := invokeRaw(t, cc, method, raw)
		require.NoError(t, err, method)
	}
	got := a.received()
	require.Len(t, got, len(sent))
	for i := range sent {
		assert.Equal(t, sent[i], got[i].raw, "request %d (%s) forwarded byte for byte", i, got[i].method)
	}
}

// TestFencingReserved_MethodsNotRouted: Activate, Admin and TimeSync are
// answered Unimplemented by the Provider itself (not the agent's
// HOST_AUTHORITY_UNSUPPORTED, which names an agent too old), and no agent
// receives them.
func TestFencingReserved_MethodsNotRouted(t *testing.T) {
	p := newPKI(t)
	a := newAuthorityAgent(t, p, "host-a")
	ha := providerv1.NewHostAuthorityClient(served(t, newProvider(t, p, Options{}, a)))
	nonce := make([]byte, nonceLen)
	grant := &providerv1.OperationGrant{Body: []byte("opaque"), Signature: []byte("sig"), SignerCertChain: [][]byte{[]byte("leaf")}}

	_, err := ha.Activate(ctx(t), &providerv1.ActivateRequest{TargetHostId: "host-a", AnswerNonce: nonce, Grant: grant})
	assertReservedUnimplemented(t, err, "Activate")
	_, err = ha.Admin(ctx(t), &providerv1.AdminRequest{TargetHostId: "host-a", AnswerNonce: nonce, Grant: grant})
	assertReservedUnimplemented(t, err, "Admin")
	_, err = ha.TimeSync(ctx(t), &providerv1.TimeSyncRequest{TargetHostId: "host-a", AnswerNonce: nonce, Grant: grant})
	assertReservedUnimplemented(t, err, "TimeSync")
	assert.Empty(t, a.received(), "no reserved method reaches an agent")
	for m := range reservedFencingMethods {
		_, routed := authorityRoutes[m]
		assert.False(t, routed, "%s is routed", m)
	}
}

func assertReservedUnimplemented(t *testing.T, err error, method string) {
	t.Helper()
	assert.Equal(t, codes.Unimplemented, status.Code(err), "%s: %v", method, err)
	assert.False(t, contracts.HasErrorInfoReason(err, contracts.HostAuthorityUnsupportedReason), "%s: not an agent-version refusal", method)
}

func mustMarshal(t *testing.T, m proto.Message) []byte {
	t.Helper()
	b, err := proto.Marshal(m)
	require.NoError(t, err)
	return b
}
