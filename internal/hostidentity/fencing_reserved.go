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

package hostidentity

import (
	"google.golang.org/protobuf/proto"

	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// The wire shape of host-scoped fencing is reserved and not implemented. Its
// fields on the signed answer bodies are known to the generated code, so the
// unknown-field rule no longer catches them: CheckNoFencingFields refuses
// them instead, in every answer, whatever the request asked for.

// AuthorityDomainSeparator is reserved to start the signature input of a
// message signed by the manager's authority rather than by a host (an
// external authority log record): the 30 ASCII bytes
// "virtrigaud.authority-signed.v1" and a zero byte. Reserved; not yet
// implemented: nothing signs or verifies with it. It differs from
// AnswerDomainSeparator, so a host signature can never be read as an
// authority signature or the reverse.
const AuthorityDomainSeparator = "virtrigaud.authority-signed.v1\x00"

// BodyTypeEALRecord is the body type reserved for a record of the manager's
// external authority log, signed under AuthorityDomainSeparator. Reserved;
// not yet implemented: it is outside the closed set of host answers, so
// VerifyAnswer refuses it.
const BodyTypeEALRecord = "provider.v1.EALRecord"

// FencingReservedBodyTypes are the body types reserved for host-scoped
// fencing. VerifyAnswer refuses every one of them.
var FencingReservedBodyTypes = []string{BodyTypeEALRecord}

// CheckNoFencingFields refuses a signed answer body that uses a shape
// reserved for host-scoped fencing: AnswerContext.fencing_version_echo; a
// HostAnswer's fencing state or the AGENT_MODE_FENCING mode; a
// ChallengeAnswer's fencing state or a TIME or RESET purpose; an
// AuthorityAnswer's activation fields (hw, min_generation, eal_position,
// eal_grant, inherited, inherited_truncated, hw_grant, after_op_id_echo).
// Presence counts, not content (an answer that encodes a zero scalar
// explicitly is refused earlier, as not canonically encoded). No agent implements fencing (it answers a request that asks
// for it exactly as one that does not), so an answer that uses one was not
// made by an agent this verifier understands, and is "no answer". The
// manager's verifier and the agent's signer both apply it, to every answer.
// Any other body type is refused.
func CheckNoFencingFields(body proto.Message) error {
	var ctx *providerv1.AnswerContext
	switch b := body.(type) {
	case *providerv1.OperationAnswer:
		ctx = b.GetContext()
	case *providerv1.VMAnswer:
		ctx = b.GetContext()
	case *providerv1.HostAnswer:
		if b.GetFencing() != nil {
			return refuse("the host answer sets the reserved fencing state (13); host-scoped fencing is not yet implemented")
		}
		if b.GetMode() == providerv1.AgentMode_AGENT_MODE_FENCING {
			return refuse("the host answer reports the reserved fencing mode; host-scoped fencing is not yet implemented")
		}
		ctx = b.GetContext()
	case *providerv1.ChallengeAnswer:
		if b.GetFencing() != nil {
			return refuse("the challenge answer sets the reserved fencing state (7); host-scoped fencing is not yet implemented")
		}
		switch b.GetPurpose() {
		case providerv1.ChallengePurpose_CHALLENGE_PURPOSE_TIME, providerv1.ChallengePurpose_CHALLENGE_PURPOSE_RESET:
			return refuse("the challenge answer names a reserved purpose; host-scoped fencing is not yet implemented")
		}
		ctx = b.GetContext()
	case *providerv1.AuthorityAnswer:
		if b.GetHw() != nil || b.GetMinGeneration() != 0 || b.GetEalPosition() != nil || len(b.GetEalGrant()) != 0 ||
			len(b.GetInherited()) != 0 || b.GetInheritedTruncated() || len(b.GetHwGrant()) != 0 || len(b.GetAfterOpIdEcho()) != 0 {
			return refuse("the authority answer sets a reserved fencing field (9-16); host-scoped fencing is not yet implemented")
		}
		ctx = b.GetContext()
	default:
		return refuse("not a host answer body")
	}
	if ctx.GetFencingVersionEcho() != 0 {
		return refuse("the answer context sets the reserved fencing_version_echo (15); host-scoped fencing is not yet implemented")
	}
	return nil
}
