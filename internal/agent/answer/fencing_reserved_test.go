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

package answer_test

import (
	"bytes"
	"errors"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/projectbeskar/virtrigaud/internal/agent/answer"
	"github.com/projectbeskar/virtrigaud/internal/agent/trust/trusttest"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// TestSign_NeverSignsFencingFields: host-scoped fencing is not implemented,
// so whatever built an answer, the agent's signer refuses one that uses a
// shape reserved for it (the guard fencing-fields-never-signed), and the
// answers it builds itself never use one.
func TestSign_NeverSignsFencingFields(t *testing.T) {
	p := trusttest.New(t)
	h := testHost(p)
	host := func() *providerv1.HostAnswer {
		a, err := answer.HostAnswer(h)
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	asked := func() *providerv1.HostAnswer {
		hh := attestedHost(p)
		hh.LedgerRequested = 1
		a, err := answer.HostAnswer(hh)
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	op := func() *providerv1.OperationAnswer {
		return &providerv1.OperationAnswer{Context: host().GetContext(), OpId: bytes.Repeat([]byte{1}, 16),
			OpEnrolmentId: p.Record.EnrolmentID, State: providerv1.OperationRecordState_OPERATION_RECORD_STATE_NO_RECORD}
	}
	vm := func() *providerv1.VMAnswer {
		return &providerv1.VMAnswer{Context: host().GetContext(), VmUid: "vm-uid-1", BindingId: bytes.Repeat([]byte{2}, 16),
			Presence: providerv1.VMPresence_VM_PRESENCE_NO_RECORD}
	}
	ch := func() *providerv1.ChallengeAnswer {
		a, err := answer.ChallengeAnswer(answer.Challenge{Host: h, Purpose: providerv1.ChallengePurpose_CHALLENGE_PURPOSE_ATTEST,
			Nonce: bytes.Repeat([]byte{3}, 16)})
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	au := func() *providerv1.AuthorityAnswer {
		a, err := answer.AuthorityAnswer(answer.Authority{Host: h, GrantKind: providerv1.GrantKind_GRANT_KIND_ATTEST,
			Outcome: providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_REFUSED, Reason: answer.ReasonChallengeUnknown})
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	state := func() *providerv1.HostFencingState {
		return &providerv1.HostFencingState{RequestedVersion: 1, Version: 1}
	}

	// Each body passes every other signer rule: it is signed once the
	// reserved shape is removed.
	for name, body := range map[string]func() proto.Message{
		"host": func() proto.Message { return host() }, "ledger host": func() proto.Message { return asked() },
		"operation": func() proto.Message { return op() }, "vm": func() proto.Message { return vm() },
		"challenge": func() proto.Message { return ch() }, "authority": func() proto.Message { return au() },
	} {
		if _, err := answer.Sign(p.HostKey, leafDER(t, p), body()); err != nil {
			t.Fatalf("%s: Sign = %v", name, err)
		}
	}

	refused := map[string]func() proto.Message{
		"host fencing state":       func() proto.Message { a := host(); a.Fencing = state(); return a },
		"host empty fencing state": func() proto.Message { a := host(); a.Fencing = &providerv1.HostFencingState{}; return a },
		"host fencing mode":        func() proto.Message { a := host(); a.Mode = providerv1.AgentMode_AGENT_MODE_FENCING; return a },
		"host echo":                func() proto.Message { a := host(); a.Context.FencingVersionEcho = 1; return a },
		"ledger host fencing":      func() proto.Message { a := asked(); a.Fencing = state(); return a },
		"operation echo":           func() proto.Message { a := op(); a.Context.FencingVersionEcho = 1; return a },
		"vm echo":                  func() proto.Message { a := vm(); a.Context.FencingVersionEcho = 1; return a },
		"challenge fencing state":  func() proto.Message { a := ch(); a.Fencing = state(); return a },
		"challenge echo":           func() proto.Message { a := ch(); a.Context.FencingVersionEcho = 1; return a },
		"challenge purpose TIME": func() proto.Message {
			a := ch()
			a.Purpose = providerv1.ChallengePurpose_CHALLENGE_PURPOSE_TIME
			return a
		},
		"challenge purpose RESET": func() proto.Message {
			a := ch()
			a.Purpose = providerv1.ChallengePurpose_CHALLENGE_PURPOSE_RESET
			return a
		},
		"authority hw":                  func() proto.Message { a := au(); a.Hw = &providerv1.FencingEpoch{}; return a },
		"authority min_generation":      func() proto.Message { a := au(); a.MinGeneration = 1; return a },
		"authority eal_position":        func() proto.Message { a := au(); a.EalPosition = &providerv1.EALPosition{}; return a },
		"authority eal_grant":           func() proto.Message { a := au(); a.EalGrant = []byte{1}; return a },
		"authority inherited":           func() proto.Message { a := au(); a.Inherited = []*providerv1.InheritedOperation{{}}; return a },
		"authority inherited_truncated": func() proto.Message { a := au(); a.InheritedTruncated = true; return a },
		"authority hw_grant":            func() proto.Message { a := au(); a.HwGrant = []byte{1}; return a },
		"authority after_op_id_echo":    func() proto.Message { a := au(); a.AfterOpIdEcho = make([]byte, 16); return a },
		"authority echo":                func() proto.Message { a := au(); a.Context.FencingVersionEcho = 1; return a },
	}
	for name, body := range refused {
		t.Run(name, func(t *testing.T) {
			if _, err := answer.Sign(p.HostKey, leafDER(t, p), body()); !errors.Is(err, answer.ErrSign) {
				t.Fatalf("Sign = %v, want ErrSign", err)
			}
		})
	}

	// The answers the agent builds never use a reserved shape.
	if a := asked(); a.GetFencing() != nil || a.GetMode() != providerv1.AgentMode_AGENT_MODE_IDENTITY || a.GetContext().GetFencingVersionEcho() != 0 {
		t.Fatalf("the agent built a host answer with a fencing shape: %v", a)
	}
	if a := ch(); a.GetFencing() != nil || a.GetContext().GetFencingVersionEcho() != 0 {
		t.Fatalf("the agent built a challenge answer with a fencing shape: %v", a)
	}
	if a := au(); a.GetHw() != nil || len(a.GetInherited()) != 0 || a.GetContext().GetFencingVersionEcho() != 0 {
		t.Fatalf("the agent built an authority answer with a fencing shape: %v", a)
	}
}
