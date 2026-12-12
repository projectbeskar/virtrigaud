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

package controller

import (
	"bytes"
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/agent/trust/trusttest"
	"github.com/projectbeskar/virtrigaud/internal/fencing"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// resetChallenger is a Provider client whose RESET challenges a fencing-mode
// host answers (fakeTimeSyncer); tamper corrupts the answer's signature.
type resetChallenger struct {
	contracts.Provider
	*fakeTimeSyncer
	tamper bool
}

// Challenge answers as the host, then corrupts the signature when tamper.
func (c *resetChallenger) Challenge(ctx context.Context, q contracts.ChallengeQuery) (contracts.AuthorityRead, error) {
	r, err := c.fakeTimeSyncer.Challenge(ctx, q)
	if c.tamper && r.Answer != nil {
		r.Answer.Signature = bytes.Clone(r.Answer.Signature)
		r.Answer.Signature[len(r.Answer.Signature)-1] ^= 0xFF
	}
	return r, err
}

// resetResolver resolves every Provider to c.
type resetResolver struct{ c *resetChallenger }

func (r resetResolver) GetProvider(context.Context, *infravirtrigaudiov1beta1.Provider) (contracts.Provider, error) {
	return r.c, nil
}

// TestHostResets_TargetCarriesAppliedDigest: the RESET challenge's verified
// answer gives the digest of the last ceremony record the host applied; an
// answer whose signature does not verify gives nothing.
func TestHostResets_TargetCarriesAppliedDigest(t *testing.T) {
	f := newActivationFixture(t)
	s := f.timeSyncer(t)
	s.applied = bytes.Repeat([]byte{0x3d}, 32)
	c := &resetChallenger{fakeTimeSyncer: s}
	f.h.Trust = &staticTrust{trusts: map[string]HostTrust{trusttest.HostName: f.tr}}
	reader := fake.NewClientBuilder().WithScheme(cloudInitScheme(t)).WithObjects(f.provider.DeepCopy()).Build()
	r := &HostResets{Answers: f.h, Reader: reader, Providers: resetResolver{c: c}}
	p := fencing.ProviderRef{Namespace: f.provider.Namespace, Name: f.provider.Name, UID: string(f.provider.UID)}

	target, err := r.ResetTarget(context.Background(), p, trusttest.HostName)
	require.NoError(t, err)
	assert.Equal(t, s.applied, target.AppliedCeremonyDigest)
	assert.Equal(t, bytes.Repeat([]byte{0x7c}, 16), target.ChallengeNonce)
	require.Len(t, s.queries, 1)
	assert.Equal(t, providerv1.ChallengePurpose_CHALLENGE_PURPOSE_RESET, s.queries[0].Purpose)

	s.applied = nil
	target, err = r.ResetTarget(context.Background(), p, trusttest.HostName)
	require.NoError(t, err)
	assert.Empty(t, target.AppliedCeremonyDigest, "a host that applied no ceremony")

	s.applied, c.tamper = bytes.Repeat([]byte{0x3d}, 32), true
	_, err = r.ResetTarget(context.Background(), p, trusttest.HostName)
	require.ErrorContains(t, err, "did not verify")
}
