//go:build !virtrigaud_dev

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

package operation

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/projectbeskar/virtrigaud/internal/operation/grantverify"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// TestFencingV3_ReleaseRefuses: a release build implements no part of grant
// version 3: an activation body, a version 3 attestation body and the
// fencing request shapes are refused, whatever the version a caller names.
func TestFencingV3_ReleaseRefuses(t *testing.T) {
	assert.False(t, grantverify.FencingCompiled)
	act := &providerv1.GrantBody{GrantVersion: grantverify.FencingGrantVersion, GrantKind: providerv1.GrantKind_GRANT_KIND_ACTIVATE,
		IssuedAt: timestamppb.New(testEpoch), NotAfter: timestamppb.New(testEpoch.Add(DefaultGrantLifetime))}
	r := grantverify.CheckActivateBody(act)
	if assert.NotNil(t, r) {
		assert.Equal(t, RuleGrantVersion, r.Rule)
		assert.Contains(t, r.Error(), "not yet implemented")
	}
	att := &providerv1.GrantBody{GrantVersion: grantverify.FencingGrantVersion, GrantKind: providerv1.GrantKind_GRANT_KIND_ATTEST}
	if r := grantverify.CheckAttestBodyAt(att, grantverify.FencingGrantVersion); assert.NotNil(t, r) {
		assert.Equal(t, RuleGrantVersion, r.Rule)
	}
	ch := &providerv1.ChallengeRequest{TargetHostId: testHostID, AnswerNonce: bytesOf(1, 16),
		Purpose: providerv1.ChallengePurpose_CHALLENGE_PURPOSE_ATTEST, FencingVersion: 1}
	assert.Equal(t, RuleFencingReserved, ruleOf(t, grantverify.CheckStrictRequestAt(ch, grantverify.FencingGrantVersion)))
	act2 := &providerv1.ActivateRequest{TargetHostId: testHostID, AnswerNonce: bytesOf(1, 16)}
	assert.Equal(t, RuleFencingReserved, ruleOf(t, grantverify.CheckStrictRequestAt(act2, grantverify.FencingGrantVersion)))
}
