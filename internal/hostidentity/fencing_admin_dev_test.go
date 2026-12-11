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

package hostidentity_test

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// TestFencingAdmin_Answers: an answer to an administrative grant from a host
// in fencing mode verifies with its outcomes and the precondition reason;
// one that carries activation fields, or comes from a host in identity
// mode, does not.
func TestFencingAdmin_Answers(t *testing.T) {
	f := fencingFixture(t)
	digest := bytes.Repeat([]byte{7}, 32)
	ad := func(outcome providerv1.AuthorityOutcome, reason string) *providerv1.AuthorityAnswer {
		return &providerv1.AuthorityAnswer{Context: f.ctx(), GrantKind: int32(providerv1.GrantKind_GRANT_KIND_ADMIN),
			GrantDigest: digest, Outcome: outcome, OutcomeReason: reason}
	}
	e := f.exp(hostidentity.BodyTypeAuthorityAnswer)
	e.FencingMode, e.GrantKind, e.GrantDigest = true, providerv1.GrantKind_GRANT_KIND_ADMIN, digest
	for _, a := range []*providerv1.AuthorityAnswer{
		ad(providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_APPLIED, ""),
		ad(providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_ALREADY_APPLIED, ""),
		ad(providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_QUARANTINED, ""),
		ad(providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_REFUSED, "PRECONDITION_FAILED"),
		ad(providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_REFUSED, "REQUEST_CONSUMED"),
	} {
		_, err := hostidentity.VerifyAnswer(f.signFencing(t, a), e)
		require.NoError(t, err, a.GetOutcome().String()+" "+a.GetOutcomeReason())
	}
	bad := ad(providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_APPLIED, "")
	bad.Hw = &providerv1.FencingEpoch{Counter: 9, Holder: bytes.Repeat([]byte{1}, 16)}
	raw, err := proto.MarshalOptions{Deterministic: true}.Marshal(bad)
	require.NoError(t, err)
	_, err = hostidentity.VerifyAnswer(signRaw(t, f.pki.HostKey, f.cert, hostidentity.BodyTypeAuthorityAnswer, raw), e)
	require.ErrorIs(t, err, hostidentity.ErrAnswer, "activation fields in an administrative answer")

	g := newAnswerFixture(t)
	ei := g.exp(hostidentity.BodyTypeAuthorityAnswer)
	ei.GrantKind, ei.GrantDigest = providerv1.GrantKind_GRANT_KIND_ADMIN, digest
	a := &providerv1.AuthorityAnswer{Context: g.ctx(), GrantKind: int32(providerv1.GrantKind_GRANT_KIND_ADMIN), GrantDigest: digest,
		Outcome: providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_APPLIED}
	raw, err = proto.MarshalOptions{Deterministic: true}.Marshal(a)
	require.NoError(t, err)
	_, err = hostidentity.VerifyAnswer(signRaw(t, g.pki.HostKey, g.cert, hostidentity.BodyTypeAuthorityAnswer, raw), ei)
	require.ErrorIs(t, err, hostidentity.ErrAnswer, "an identity-mode host never answers an administrative grant")
}
