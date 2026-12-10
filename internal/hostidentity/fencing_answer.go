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
	"bytes"
	"slices"

	"google.golang.org/protobuf/proto"

	"github.com/projectbeskar/virtrigaud/internal/operation/grantverify"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// The manager's side of the fencing fields of host answers (host-scoped
// fencing, development builds only). An answer signed with a certificate
// whose enrolment record is in identity mode, or verified by a release build,
// keeps the rule of CheckNoFencingFields: no fencing field at all. An answer
// signed with a fencing-mode certificate, which the manager expects from that
// host (AnswerExpectation.FencingMode), is checked against the rules the
// agent signs it under.

// FencingStateVersion is the highest HostFencingState version this manager
// understands.
const FencingStateVersion uint32 = 1

// MaxInheritedPage is the most inherited operations one authority answer
// carries.
const MaxInheritedPage = 1024

// fencingAnswerID is the length of an op_id, a binding id and an epoch
// holder in a fencing answer.
const fencingAnswerID = 16

// fencingRecord reports whether rec puts its host in fencing mode in this
// build.
func fencingRecord(rec Record) bool {
	return rec.Mode == ModeFencing && FencingRecordsCompiled && grantverify.FencingCompiled
}

// checkFencingAnswer applies the fencing field rules to body, an answer
// signed with a certificate carrying rec, for a request exp describes.
func checkFencingAnswer(body proto.Message, rec Record, exp AnswerExpectation) error {
	fencing := fencingRecord(rec)
	if fencing != (exp.FencingMode && FencingRecordsCompiled && grantverify.FencingCompiled) && !mutationOff(guardAnswerFencingMode) {
		return refuse("the certificate's enrolment mode is not the mode the manager holds for the host")
	}
	if !fencing {
		return CheckNoFencingFields(body)
	}
	var st *providerv1.HostFencingState
	var ctx *providerv1.AnswerContext
	switch b := body.(type) {
	case *providerv1.HostAnswer:
		if b.GetMode() != providerv1.AgentMode_AGENT_MODE_FENCING {
			return refuse("a host in fencing mode reports another mode")
		}
		st, ctx = b.GetFencing(), b.GetContext()
	case *providerv1.ChallengeAnswer:
		if b.GetPurpose() == providerv1.ChallengePurpose_CHALLENGE_PURPOSE_RESET && !mutationOff(guardAnswerResetPurpose) {
			return refuse("the challenge answer names a purpose that is not implemented")
		}
		st, ctx = b.GetFencing(), b.GetContext()
	case *providerv1.AuthorityAnswer:
		if b.GetContext().GetFencingVersionEcho() != 0 {
			return refuse("an authority answer echoes a fencing version")
		}
		return checkActivationFields(b, exp)
	case *providerv1.OperationAnswer:
		ctx = b.GetContext()
	case *providerv1.VMAnswer:
		ctx = b.GetContext()
	default:
		return refuse("not a host answer body")
	}
	echo := ctx.GetFencingVersionEcho()
	switch {
	case echo != exp.FencingVersion && !mutationOff(guardAnswerFencingEcho):
		return refuse("the answer echoes fencing version %d, not the requested %d", echo, exp.FencingVersion)
	case (st != nil) != (echo != 0) && !mutationOff(guardAnswerFencingStatePresence):
		return refuse("a fencing state %v for a request whose fencing version is %d", st != nil, echo)
	case st == nil:
		return nil
	case st.GetRequestedVersion() != echo || st.GetVersion() < 1 || st.GetVersion() > min(echo, FencingStateVersion):
		return refuse("fencing state version %d for requested %d", st.GetVersion(), st.GetRequestedVersion())
	case (st.GetEalPosition() == nil) != (len(st.GetEalGrant()) == 0):
		return refuse("an authority log position without its grant, or the reverse")
	case st.GetClockProbation() || len(st.GetAppliedCeremonyDigest()) != 0:
		return refuse("clock probation or an applied ceremony in a fencing state; neither is implemented")
	}
	if err := checkClockAlarms(st.GetClockAlarms()); err != nil {
		return err
	}
	return checkFencingEpoch(st.GetHw(), "the fencing state's activated epoch")
}

// checkClockAlarms refuses clock alarms that are not words of ClockAlarmWords
// in strictly ascending order.
func checkClockAlarms(words []string) error {
	if mutationOff(guardAnswerClockAlarms) {
		return nil
	}
	for i, w := range words {
		if !slices.Contains(ClockAlarmWords, w) {
			return refuse("a clock alarm outside the closed set")
		}
		if i > 0 && words[i-1] >= w {
			return refuse("the clock alarms are not in strictly ascending order")
		}
	}
	return nil
}

// checkFencingEpoch refuses an activated epoch that is unset, has a zero
// counter or a holder that is not 16 bytes.
func checkFencingEpoch(e *providerv1.FencingEpoch, what string) error {
	if e == nil || e.GetCounter() == 0 || len(e.GetHolder()) != fencingAnswerID {
		return refuse("%s is unset or malformed", what)
	}
	return nil
}

// checkActivationFields applies the rules of the activation fields of an
// authority answer of a host in fencing mode: only an activation or a
// version 3 attestation carries them; the cursor echo is the request's; the
// activated epoch, when set, is well formed; a log position comes with its
// grant; at most MaxInheritedPage inherited operations, each naming a
// well-formed operation.
func checkActivationFields(b *providerv1.AuthorityAnswer, exp AnswerExpectation) error {
	set := b.GetHw() != nil || b.GetMinGeneration() != 0 || b.GetEalPosition() != nil || len(b.GetEalGrant()) != 0 ||
		len(b.GetInherited()) != 0 || b.GetInheritedTruncated() || len(b.GetHwGrant()) != 0
	switch exp.GrantKind {
	case providerv1.GrantKind_GRANT_KIND_ACTIVATE, providerv1.GrantKind_GRANT_KIND_ATTEST:
	default:
		if set || len(b.GetAfterOpIdEcho()) != 0 {
			return refuse("activation fields in an answer to a %s grant", exp.GrantKind)
		}
		return nil
	}
	if !bytes.Equal(b.GetAfterOpIdEcho(), exp.AfterOpID) && !mutationOff(guardAnswerCursorEcho) {
		return refuse("the answer echoes another inherited operations cursor than the request's")
	}
	if b.GetHw() != nil {
		if err := checkFencingEpoch(b.GetHw(), "the answer's activated epoch"); err != nil {
			return err
		}
	}
	if (b.GetEalPosition() == nil) != (len(b.GetEalGrant()) == 0) {
		return refuse("an authority log position without its grant, or the reverse")
	}
	if len(b.GetInherited()) > MaxInheritedPage {
		return refuse("%d inherited operations, above %d", len(b.GetInherited()), MaxInheritedPage)
	}
	for _, op := range b.GetInherited() {
		_, defined := providerv1.OperationKind_name[op.GetKind()]
		switch {
		case len(op.GetOpId()) != fencingAnswerID || len(op.GetBindingId()) != fencingAnswerID:
			return refuse("an inherited operation with a malformed op_id or binding_id")
		case op.GetKind() == 0 || !defined:
			return refuse("an inherited operation of an undefined kind")
		case op.GetAttempt() == 0 || op.GetVmUid() == "":
			return refuse("an inherited operation without an attempt or a VM")
		}
	}
	return nil
}
