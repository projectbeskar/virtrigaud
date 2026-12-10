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

package answer

import (
	"bytes"
	"errors"
	"fmt"
	"slices"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/projectbeskar/virtrigaud/internal/agent/clockfloor"
	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
	"github.com/projectbeskar/virtrigaud/internal/operation/grantverify"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// FencingStateVersion is the highest HostFencingState version this agent
// implements.
const FencingStateVersion uint32 = 1

// FencingMode reports whether rec puts the host in fencing mode: a
// fencing-mode enrolment record in a build that implements host-scoped
// fencing (a development build).
func FencingMode(rec hostidentity.Record) bool {
	return rec.Mode == hostidentity.ModeFencing && hostidentity.FencingRecordsCompiled && grantverify.FencingCompiled
}

// GrantVersionFor is the one grant version a host whose certificate carries
// rec accepts: FencingGrantVersion in fencing mode, GrantVersion otherwise.
func GrantVersionFor(rec hostidentity.Record) uint32 {
	if FencingMode(rec) && !guard.Off(guard.FencingModeGrantVersion) {
		return grantverify.FencingGrantVersion
	}
	return GrantVersion
}

// fencingState is the HostFencingState of h for a host or challenge answer:
// set only to a request that asked for a fencing version, from the store's
// fencing state (nil, and so no answer, when the store holds none).
func fencingState(h Host) *providerv1.HostFencingState {
	if h.FencingRequested == 0 && !guard.Off(guard.FencingStateOnlyWhenAsked) {
		return nil
	}
	f := h.View.Fencing
	if f == nil {
		return nil
	}
	st := &providerv1.HostFencingState{
		RequestedVersion: h.FencingRequested,
		Version:          max(min(h.FencingRequested, FencingStateVersion), 1),
		Hw:               fencingEpoch(f.HW),
		HwGrant:          bytes.Clone(f.HWGrant),
		MinGeneration:    f.MinGeneration,
		EalGrant:         bytes.Clone(f.EALGrant),
	}
	if f.EALPosition != nil {
		st.EalPosition = &providerv1.EALPosition{Generation: f.EALPosition.Generation, Seq: f.EALPosition.Seq}
	}
	if !h.ClockFloor.IsZero() {
		st.ClockFloor = timestamppb.New(h.ClockFloor)
	}
	st.ClockAlarms = slices.Clone(h.ClockAlarms)
	return st
}

// checkClockAlarms refuses clock alarms that are not words of the closed set
// (clockfloor.AlarmWords) in strictly ascending order.
func checkClockAlarms(words []string) error {
	known := clockfloor.AlarmWords()
	for i, w := range words {
		if !slices.Contains(known, w) {
			return fmt.Errorf("%w: clock alarm %q is not in the closed set", errFencingField, w)
		}
		if i > 0 && words[i-1] >= w {
			return fmt.Errorf("%w: clock alarms are not in strictly ascending order", errFencingField)
		}
	}
	return nil
}

// fencingEpoch is the wire form of an epoch.
func fencingEpoch(e opstore.Epoch) *providerv1.FencingEpoch {
	return &providerv1.FencingEpoch{Counter: e.Counter, Holder: bytes.Clone(e.Holder)}
}

// setActivationFields fills the activation fields of an authority answer of
// a host in fencing mode from a.Fencing, a.Inherited, a.Truncated and
// a.AfterOpID; it refuses them for a host in identity mode.
func setActivationFields(out *providerv1.AuthorityAnswer, a Authority) error {
	if !FencingMode(a.Host.Record) {
		if a.Fencing != nil || len(a.Inherited) != 0 || a.Truncated || len(a.AfterOpID) != 0 {
			return fmt.Errorf("%w: activation fields in an answer of a host in identity mode", ErrSign)
		}
		return nil
	}
	if n := len(a.AfterOpID); n != 0 && n != idLen {
		return fmt.Errorf("%w: after_op_id of %d bytes", ErrSign, n)
	}
	if len(a.Inherited) > opstore.MaxInherited {
		return fmt.Errorf("%w: %d inherited operations, above %d", ErrSign, len(a.Inherited), opstore.MaxInherited)
	}
	out.AfterOpIdEcho = bytes.Clone(a.AfterOpID)
	if f := a.Fencing; f != nil {
		out.Hw = fencingEpoch(f.HW)
		out.HwGrant = bytes.Clone(f.HWGrant)
		out.MinGeneration = f.MinGeneration
		if f.EALPosition != nil {
			out.EalPosition = &providerv1.EALPosition{Generation: f.EALPosition.Generation, Seq: f.EALPosition.Seq}
			out.EalGrant = bytes.Clone(f.EALGrant)
		}
	}
	for _, op := range a.Inherited {
		v := op.View
		out.Inherited = append(out.Inherited, &providerv1.InheritedOperation{
			OpId: bytes.Clone(v.Ref.OpID), Kind: int32(v.Kind), Attempt: v.Attempt, VmUid: v.VMUID,
			BindingId: bytes.Clone(v.BindingID), State: RecordState(opstore.OpAnswerView{Found: true, Op: v}),
			IrreversibleStarted: v.Irrev,
		})
	}
	out.InheritedTruncated = a.Truncated
	return nil
}

// errFencingField refuses an answer of a host in fencing mode that sets a
// fencing field where it may not.
var errFencingField = errors.New("fencing field")

// checkFencingFields refuses, before signing, an answer body of a host in
// fencing mode that breaks a fencing field rule: a host answer names the
// fencing mode; a host or challenge answer carries the fencing state exactly
// when the context echoes a fencing version, with that version as its
// requested version, a version from 1 to FencingStateVersion, and an
// authority log grant exactly with a position, clock alarms of the closed
// set in ascending order and no clock probation; no challenge names the
// RESET purpose; an operation or VM answer echoes no fencing version.
func checkFencingFields(body proto.Message) error {
	var st *providerv1.HostFencingState
	var ctx *providerv1.AnswerContext
	switch b := body.(type) {
	case *providerv1.HostAnswer:
		if b.GetMode() != providerv1.AgentMode_AGENT_MODE_FENCING {
			return fmt.Errorf("%w: a host answer of a host in fencing mode reports another mode", errFencingField)
		}
		st, ctx = b.GetFencing(), b.GetContext()
	case *providerv1.ChallengeAnswer:
		if b.GetPurpose() == providerv1.ChallengePurpose_CHALLENGE_PURPOSE_RESET {
			return fmt.Errorf("%w: a challenge answer names a purpose this agent does not implement", errFencingField)
		}
		st, ctx = b.GetFencing(), b.GetContext()
	case *providerv1.AuthorityAnswer:
		if (b.GetEalPosition() == nil) != (len(b.GetEalGrant()) == 0) {
			return fmt.Errorf("%w: an authority log position without its grant, or the reverse", errFencingField)
		}
		return nil
	case *providerv1.OperationAnswer, *providerv1.VMAnswer:
		return nil
	default:
		return fmt.Errorf("%w: not a host answer body", errFencingField)
	}
	echo := ctx.GetFencingVersionEcho()
	switch {
	case (st != nil) != (echo != 0):
		return fmt.Errorf("%w: a fencing state %v for a request whose fencing version is %d", errFencingField, st != nil, echo)
	case st == nil:
		return nil
	case st.GetRequestedVersion() != echo || st.GetVersion() < 1 || st.GetVersion() > FencingStateVersion:
		return fmt.Errorf("%w: fencing state version %d for requested %d", errFencingField, st.GetVersion(), st.GetRequestedVersion())
	case (st.GetEalPosition() == nil) != (len(st.GetEalGrant()) == 0):
		return fmt.Errorf("%w: an authority log position without its grant, or the reverse", errFencingField)
	case st.GetHw() == nil || len(st.GetHw().GetHolder()) != idLen:
		return fmt.Errorf("%w: a fencing state without an activated epoch", errFencingField)
	case st.GetClockProbation() || len(st.GetAppliedCeremonyDigest()) != 0:
		return fmt.Errorf("%w: clock probation or a ceremony in the fencing state of an agent that implements neither", errFencingField)
	}
	return checkClockAlarms(st.GetClockAlarms())
}
