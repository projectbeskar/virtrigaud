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
	"errors"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// The fields of host-scoped fencing are reserved: generated code knows them,
// so the unknown-field rule no longer refuses them, and nothing implements
// them. These tests pin that each one, when set on an otherwise valid answer
// (whatever the request asked for, the ledger protocol included), makes the
// answer "no answer".

// fencingNotYet is the phrase every fencing refusal carries.
const fencingNotYet = "host-scoped fencing is not yet implemented"

// authorityAnswer is a valid answer to an attestation grant with digest, and
// authorityExp its expectation.
func (f *answerFixture) authorityAnswer(digest []byte) *providerv1.AuthorityAnswer {
	c := f.ctx()
	c.AttestationId = testSession
	return &providerv1.AuthorityAnswer{Context: c, GrantKind: int32(providerv1.GrantKind_GRANT_KIND_ATTEST), GrantDigest: digest,
		Outcome: providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_APPLIED,
		Mark:    &providerv1.LedgerPosition{StoreId: testStore, Seq: 3, Head: testHead}}
}

func (f *answerFixture) authorityExp(digest []byte) hostidentity.AnswerExpectation {
	exp := f.exp(hostidentity.BodyTypeAuthorityAnswer)
	exp.GrantKind, exp.GrantDigest = providerv1.GrantKind_GRANT_KIND_ATTEST, digest
	return exp
}

// fencingCase sets one reserved shape on a fresh, otherwise valid answer.
type fencingCase struct {
	name string
	body func(f *answerFixture) proto.Message
	exp  func(f *answerFixture) hostidentity.AnswerExpectation
}

func fencingCases() []fencingCase {
	digest := bytes.Repeat([]byte{4}, 32)
	plainExp := func(bt string) func(f *answerFixture) hostidentity.AnswerExpectation {
		return func(f *answerFixture) hostidentity.AnswerExpectation { return f.exp(bt) }
	}
	ledgerHostExp := func(f *answerFixture) hostidentity.AnswerExpectation {
		return f.ledgerExp(hostidentity.BodyTypeHostAnswer)
	}
	challengeExp := func(f *answerFixture) hostidentity.AnswerExpectation { return f.challengeExp() }
	authorityExp := func(f *answerFixture) hostidentity.AnswerExpectation { return f.authorityExp(digest) }
	state := func() *providerv1.HostFencingState {
		return &providerv1.HostFencingState{RequestedVersion: 1, Version: 1, Hw: &providerv1.FencingEpoch{Counter: 1, Holder: make([]byte, 16)}}
	}
	auth := func(set func(*providerv1.AuthorityAnswer)) func(f *answerFixture) proto.Message {
		return func(f *answerFixture) proto.Message { a := f.authorityAnswer(digest); set(a); return a }
	}
	return []fencingCase{
		{"OperationAnswer echo", func(f *answerFixture) proto.Message { a := f.opAnswer(); a.Context.FencingVersionEcho = 1; return a },
			plainExp(hostidentity.BodyTypeOperationAnswer)},
		{"VMAnswer echo", func(f *answerFixture) proto.Message { a := f.vmAnswer(); a.Context.FencingVersionEcho = 1; return a },
			plainExp(hostidentity.BodyTypeVMAnswer)},
		{"HostAnswer echo", func(f *answerFixture) proto.Message { a := f.hostAnswer(); a.Context.FencingVersionEcho = 1; return a },
			plainExp(hostidentity.BodyTypeHostAnswer)},
		{"HostAnswer fencing", func(f *answerFixture) proto.Message { a := f.hostAnswer(); a.Fencing = state(); return a },
			plainExp(hostidentity.BodyTypeHostAnswer)},
		{"HostAnswer fencing empty", func(f *answerFixture) proto.Message {
			a := f.hostAnswer()
			a.Fencing = &providerv1.HostFencingState{}
			return a
		}, plainExp(hostidentity.BodyTypeHostAnswer)},
		{"HostAnswer fencing mode", func(f *answerFixture) proto.Message {
			a := f.hostAnswer()
			a.Mode = providerv1.AgentMode_AGENT_MODE_FENCING
			return a
		}, plainExp(hostidentity.BodyTypeHostAnswer)},
		{"ledger HostAnswer fencing", func(f *answerFixture) proto.Message { a := f.ledgerHostAnswer(); a.Fencing = state(); return a },
			ledgerHostExp},
		{"ledger HostAnswer echo", func(f *answerFixture) proto.Message {
			a := f.ledgerHostAnswer()
			a.Context.FencingVersionEcho = 1
			return a
		}, ledgerHostExp},
		{"ChallengeAnswer fencing", func(f *answerFixture) proto.Message { a := f.challengeAnswer(); a.Fencing = state(); return a },
			challengeExp},
		{"ChallengeAnswer echo", func(f *answerFixture) proto.Message {
			a := f.challengeAnswer()
			a.Context.FencingVersionEcho = 1
			return a
		}, challengeExp},
		{"ChallengeAnswer purpose TIME", func(f *answerFixture) proto.Message {
			a := f.challengeAnswer()
			a.Purpose = providerv1.ChallengePurpose_CHALLENGE_PURPOSE_TIME
			return a
		}, func(f *answerFixture) hostidentity.AnswerExpectation {
			exp := f.challengeExp()
			exp.ChallengePurpose = providerv1.ChallengePurpose_CHALLENGE_PURPOSE_TIME
			return exp
		}},
		{"ChallengeAnswer purpose RESET", func(f *answerFixture) proto.Message {
			a := f.challengeAnswer()
			a.Purpose = providerv1.ChallengePurpose_CHALLENGE_PURPOSE_RESET
			return a
		}, func(f *answerFixture) hostidentity.AnswerExpectation {
			exp := f.challengeExp()
			exp.ChallengePurpose = providerv1.ChallengePurpose_CHALLENGE_PURPOSE_RESET
			return exp
		}},
		{"AuthorityAnswer echo", auth(func(a *providerv1.AuthorityAnswer) { a.Context.FencingVersionEcho = 1 }), authorityExp},
		{"AuthorityAnswer hw", auth(func(a *providerv1.AuthorityAnswer) { a.Hw = &providerv1.FencingEpoch{} }), authorityExp},
		{"AuthorityAnswer min_generation", auth(func(a *providerv1.AuthorityAnswer) { a.MinGeneration = 1 }), authorityExp},
		{"AuthorityAnswer eal_position", auth(func(a *providerv1.AuthorityAnswer) { a.EalPosition = &providerv1.EALPosition{} }), authorityExp},
		{"AuthorityAnswer eal_grant", auth(func(a *providerv1.AuthorityAnswer) { a.EalGrant = []byte{0} }), authorityExp},
		{"AuthorityAnswer inherited", auth(func(a *providerv1.AuthorityAnswer) {
			a.Inherited = []*providerv1.InheritedOperation{{}}
		}), authorityExp},
		{"AuthorityAnswer inherited_truncated", auth(func(a *providerv1.AuthorityAnswer) { a.InheritedTruncated = true }), authorityExp},
		{"AuthorityAnswer hw_grant", auth(func(a *providerv1.AuthorityAnswer) { a.HwGrant = []byte{0} }), authorityExp},
		{"AuthorityAnswer after_op_id_echo", auth(func(a *providerv1.AuthorityAnswer) { a.AfterOpIdEcho = make([]byte, 16) }), authorityExp},
	}
}

// TestVerifyAnswer_RefusesReservedFencingFields: a validly signed answer
// that uses any reserved fencing shape is refused, and CheckNoFencingFields
// says so on its own.
func TestVerifyAnswer_RefusesReservedFencingFields(t *testing.T) {
	f := newAnswerFixture(t)
	for _, c := range fencingCases() {
		t.Run(c.name, func(t *testing.T) {
			body := c.body(f)
			_, err := hostidentity.VerifyAnswer(f.signBody(t, body), c.exp(f))
			if !errors.Is(err, hostidentity.ErrAnswer) || !strings.Contains(err.Error(), fencingNotYet) {
				t.Fatalf("VerifyAnswer = %v, want ErrAnswer for a reserved fencing shape", err)
			}
			if err := hostidentity.CheckNoFencingFields(body); !errors.Is(err, hostidentity.ErrAnswer) {
				t.Fatalf("CheckNoFencingFields = %v, want ErrAnswer", err)
			}
		})
	}
}

// TestVerifyAnswer_WithoutReservedFencingFieldsAsBefore: the same answers
// without the reserved shapes verify, as they did before the shapes existed.
func TestVerifyAnswer_WithoutReservedFencingFieldsAsBefore(t *testing.T) {
	f := newAnswerFixture(t)
	digest := bytes.Repeat([]byte{4}, 32)
	for name, c := range map[string]struct {
		body proto.Message
		exp  hostidentity.AnswerExpectation
	}{
		"operation":   {f.opAnswer(), f.exp(hostidentity.BodyTypeOperationAnswer)},
		"vm":          {f.vmAnswer(), f.exp(hostidentity.BodyTypeVMAnswer)},
		"host":        {f.hostAnswer(), f.exp(hostidentity.BodyTypeHostAnswer)},
		"ledger host": {f.ledgerHostAnswer(), f.ledgerExp(hostidentity.BodyTypeHostAnswer)},
		"challenge":   {f.challengeAnswer(), f.challengeExp()},
		"authority":   {f.authorityAnswer(digest), f.authorityExp(digest)},
	} {
		t.Run(name, func(t *testing.T) {
			if err := hostidentity.CheckNoFencingFields(c.body); err != nil {
				t.Fatalf("CheckNoFencingFields = %v", err)
			}
			if _, err := hostidentity.VerifyAnswer(f.signBody(t, c.body), c.exp); err != nil {
				t.Fatalf("VerifyAnswer = %v", err)
			}
		})
	}
	if err := hostidentity.CheckNoFencingFields(&providerv1.OperationReceipt{}); !errors.Is(err, hostidentity.ErrAnswer) {
		t.Fatalf("CheckNoFencingFields(receipt) = %v, want ErrAnswer", err)
	}
}

// TestVerifyAnswer_RefusesAuthorityLogRecord: the body type reserved for an
// authority log record is its message's full name, is outside the accepted
// set, and is refused whatever the request expected.
func TestVerifyAnswer_RefusesAuthorityLogRecord(t *testing.T) {
	f := newAnswerFixture(t)
	if len(hostidentity.FencingReservedBodyTypes) != 1 || hostidentity.FencingReservedBodyTypes[0] != hostidentity.BodyTypeEALRecord {
		t.Fatalf("fencing reserved body types = %v", hostidentity.FencingReservedBodyTypes)
	}
	rec := &providerv1.EALRecord{RecordVersion: 1, Kind: providerv1.EALRecordKind_EAL_RECORD_KIND_GENESIS}
	if got := string(rec.ProtoReflect().Descriptor().FullName()); got != hostidentity.BodyTypeEALRecord {
		t.Fatalf("reserved body type %q is not the full name %q", hostidentity.BodyTypeEALRecord, got)
	}
	for _, expected := range []string{hostidentity.BodyTypeEALRecord, hostidentity.BodyTypeHostAnswer, hostidentity.BodyTypeAuthorityAnswer} {
		if _, err := hostidentity.VerifyAnswer(f.signBody(t, rec), f.exp(expected)); !errors.Is(err, hostidentity.ErrAnswer) {
			t.Fatalf("VerifyAnswer expecting %s = %v, want ErrAnswer", expected, err)
		}
	}
	if slices.Contains(hostidentity.ReservedBodyTypes, hostidentity.BodyTypeEALRecord) {
		t.Error("the authority log record is listed among the host ledger body types")
	}
	if hostidentity.AuthorityDomainSeparator == hostidentity.AnswerDomainSeparator ||
		hostidentity.AuthorityDomainSeparator != "virtrigaud.authority-signed.v1\x00" {
		t.Errorf("authority domain separator %q", hostidentity.AuthorityDomainSeparator)
	}
}
