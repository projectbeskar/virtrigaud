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

package providerv1

import (
	"bytes"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// These tests pin the reserved wire shape of host-scoped fencing: the new
// messages, enum values and HostAuthority methods, the fields added to
// existing messages, and their numbers. Nothing implements fencing yet; the
// shape is fixed so that a later version adds it without renumbering, and a
// change to it must fail here until it has been reviewed.

const (
	fencingEpochMessageName       = "provider.v1.FencingEpoch"
	ealPositionMessageName        = "provider.v1.EALPosition"
	hostFencingStateMessageName   = "provider.v1.HostFencingState"
	inheritedOperationMessageName = "provider.v1.InheritedOperation"
	ealRecordKindEnumName         = "provider.v1.EALRecordKind"
	ealApprovalMessageName        = "provider.v1.EALApproval"
	generationAdvanceMessageName  = "provider.v1.GenerationAdvance"
	ealCheckpointMessageName      = "provider.v1.EALCheckpoint"
	recoveryPolicyMessageName     = "provider.v1.RecoveryPolicy"
	issuerCertifiedMessageName    = "provider.v1.IssuerCertified"
	ealFenceFloorMessageName      = "provider.v1.EALFenceFloor"
	ealHostActionSummaryName      = "provider.v1.EALHostActionSummary"
	ealFinishedHostActionName     = "provider.v1.EALFinishedHostAction"
	genBatchOpenMessageName       = "provider.v1.GenerationBatchOpen"
	genBatchCloseMessageName      = "provider.v1.GenerationBatchClose"
	ealFinishedBatchMessageName   = "provider.v1.EALFinishedBatch"
	authorityRestoreMessageName   = "provider.v1.AuthorityRestore"
	hostActionMessageName         = "provider.v1.HostAction"
	clockFloorResetMessageName    = "provider.v1.ClockFloorReset"
	reservedEALRecordBodyType     = "provider.v1.EALRecord"
	timeProofMessageName          = "provider.v1.TimeProof"
)

func fullFencingEpoch(b byte) *FencingEpoch {
	return &FencingEpoch{Counter: 1 << 20, Holder: fill(b, 16)}
}

func fullHostFencingState() *HostFencingState {
	return &HostFencingState{
		RequestedVersion:      1,
		Version:               1,
		Hw:                    fullFencingEpoch(0xa1),
		HwGrant:               fill(0xa2, 64),
		MinGeneration:         2,
		EalPosition:           &EALPosition{Generation: 2, Seq: 7},
		EalGrant:              fill(0xa3, 64),
		ClockFloor:            timestamppb.New(time.Unix(1700000000, 0)),
		ClockAlarms:           []string{"clock_probation"},
		ClockProbation:        true,
		AppliedCeremonyDigest: fill(0xa4, 32),
	}
}

func fullInheritedOperation() *InheritedOperation {
	return &InheritedOperation{
		OpId:                fill(0xb1, 16),
		Kind:                int32(OperationKind_OPERATION_KIND_CREATE),
		Attempt:             2,
		VmUid:               "66666666-7777-8888-9999-000000000000",
		BindingId:           fill(0xb2, 16),
		State:               OperationRecordState_OPERATION_RECORD_STATE_EXECUTING,
		IrreversibleStarted: true,
	}
}

func fullEALApproval(b byte) *EALApproval {
	return &EALApproval{ApprovalUid: "approval-uid", ApprovalDigest: fill(b, 32), IdentityDigest: fill(b+1, 32)}
}

func fullEALCheckpoint() *EALCheckpoint {
	return &EALCheckpoint{
		Head:                &EALPosition{Generation: 4, Seq: 1024},
		HeadDigest:          fill(0xc1, 32),
		HighestCounter:      1 << 40,
		HighestGeneration:   4,
		RevokedEnrolmentIds: [][]byte{fill(0xc2, 16)},
		ProviderRetired:     true,

		ConsumedRequestUids: []string{"request-uid"},
		RecoveryPolicy:      &RecoveryPolicy{Objects: []*RecoveryPolicyObject{{Role: "secret", Name: "n", Uid: "u", Generation: 3}}},
		CertifiedIssuers:    []*IssuerCertified{{Generation: 4, CertificateDigest: fill(0xc3, 32), CauseRequestUid: "request-uid", CauseSpecDigest: fill(0xc4, 32)}},
		FenceFloors:         []*EALFenceFloor{{RequestUid: "request-uid", Counter: 9}},
		HostActions: []*EALHostActionSummary{{Position: &EALPosition{Generation: 4, Seq: 7}, HostId: "host-a",
			EnrolmentId: fill(0xc5, 16), RequestUid: "request-uid", SpecDigest: fill(0xc6, 32), HostAction: &HostAction{Action: "a"}}},
		FinishedHostActions: []*EALFinishedHostAction{{RequestUid: "request-uid", Completed: true}},
		OpenBatch:           &GenerationBatchOpen{Generation: 5, Cause: "authority_restore", RequestUids: []string{"request-uid"}, LeadRequestUid: "request-uid"},
		FinishedBatches: []*EALFinishedBatch{{Open: &GenerationBatchOpen{Generation: 5},
			Close: &GenerationBatchClose{Generation: 5, Abandoned: true}}},
	}
}

func fullGenerationAdvance() *GenerationAdvance {
	return &GenerationAdvance{Generation: 5, Cause: "authority_restore", CauseRequestUid: "request-uid", VerifiedCurrent: true, IssuerCertDigest: fill(0xc7, 32)}
}

// fullEALRecord sets every field but the payload oneof, which allows one
// member at a time.
func fullEALRecord() *EALRecord {
	return &EALRecord{
		RecordVersion:       1,
		InstallId:           fill(0xd1, 16),
		ProviderUid:         "11111111-2222-3333-4444-555555555555",
		Incarnation:         4,
		Seq:                 1025,
		PrevDigest:          fill(0xd2, 32),
		Kind:                EALRecordKind_EAL_RECORD_KIND_CHECKPOINT,
		AuthorityGeneration: 4,
		Counter:             9,
		TermNonce:           fill(0xd3, 16),
		HostId:              "host-a",
		EnrolmentId:         fill(0xd4, 16),
		RequestUid:          "request-uid",
		SpecDigest:          fill(0xd5, 32),
		Approvals:           []*EALApproval{fullEALApproval(0xd6), fullEALApproval(0xd8)},
		WrittenAt:           timestamppb.New(time.Unix(1700000000, 0)),
	}
}

func TestHostFencing_MessagesRoundTrip(t *testing.T) {
	for _, m := range []proto.Message{
		fullFencingEpoch(0x01),
		&EALPosition{Generation: 1, Seq: 1},
		fullHostFencingState(),
		fullInheritedOperation(),
		fullEALApproval(0x02),
		fullEALCheckpoint(),
		fullGenerationAdvance(),
		&ActivateRequest{TargetHostId: "host-a", AnswerNonce: fill(0x95, 16), Grant: sampleOperationGrant(),
			AuthorityRecord: fullSignedBlob(), AfterOpId: fill(0x96, 16)},
		&AdminRequest{TargetHostId: "host-a", AnswerNonce: fill(0x97, 16), Grant: sampleOperationGrant(), AuthorityRecord: fullSignedBlob()},
		&TimeSyncRequest{TargetHostId: "host-a", AnswerNonce: fill(0x98, 16), Grant: sampleOperationGrant(),
			TimeProofs: []*TimeProof{{Source: "source-a", Nonce: fill(0x99, 16), Midpoint: timestamppb.New(time.Unix(1700000000, 0)),
				RadiusMs: 500, Signature: fill(0x9a, 64)}}},
	} {
		assertEveryFieldSet(t, m)
		roundTrip(t, m)
	}
	// EALRecord: each payload in turn; the oneof holds one member at a time.
	for _, set := range []func(*EALRecord){
		func(r *EALRecord) { r.Payload = &EALRecord_Checkpoint{Checkpoint: fullEALCheckpoint()} },
		func(r *EALRecord) {
			r.Kind = EALRecordKind_EAL_RECORD_KIND_GENERATION_ADVANCE
			r.Payload = &EALRecord_GenerationAdvance{GenerationAdvance: fullGenerationAdvance()}
		},
	} {
		r := fullEALRecord()
		set(r)
		roundTrip(t, r)
	}
	r := fullEALRecord().ProtoReflect()
	fields := r.Descriptor().Fields()
	for i := 0; i < fields.Len(); i++ {
		if fd := fields.Get(i); fd.ContainingOneof() == nil && !r.Has(fd) {
			t.Errorf("EALRecord.%s is not set in the round-trip fixture", fd.Name())
		}
	}
}

func TestHostFencing_FieldNumbersPinned(t *testing.T) {
	checkFields(t, (&FencingEpoch{}).ProtoReflect().Descriptor(), []fieldSpec{
		{"counter", 1, protoreflect.Uint64Kind, "", false},
		{"holder", 2, protoreflect.BytesKind, "", false},
	}, true)
	checkFields(t, (&EALPosition{}).ProtoReflect().Descriptor(), []fieldSpec{
		{"generation", 1, protoreflect.Uint64Kind, "", false},
		{"seq", 2, protoreflect.Uint64Kind, "", false},
	}, true)
	checkFields(t, (&HostFencingState{}).ProtoReflect().Descriptor(), []fieldSpec{
		{"requested_version", 1, protoreflect.Uint32Kind, "", false},
		{"version", 2, protoreflect.Uint32Kind, "", false},
		{"hw", 3, protoreflect.MessageKind, fencingEpochMessageName, false},
		{"hw_grant", 4, protoreflect.BytesKind, "", false},
		{"min_generation", 5, protoreflect.Uint64Kind, "", false},
		{"eal_position", 6, protoreflect.MessageKind, ealPositionMessageName, false},
		{"eal_grant", 7, protoreflect.BytesKind, "", false},
		{"clock_floor", 8, protoreflect.MessageKind, timestampMessageName, false},
		{"clock_alarms", 9, protoreflect.StringKind, "", true},
		{"clock_probation", 10, protoreflect.BoolKind, "", false},
		{"applied_ceremony_digest", 11, protoreflect.BytesKind, "", false},
	}, true)
	checkFields(t, (&InheritedOperation{}).ProtoReflect().Descriptor(), []fieldSpec{
		{"op_id", 1, protoreflect.BytesKind, "", false},
		{"kind", 2, protoreflect.Int32Kind, "", false},
		{"attempt", 3, protoreflect.Uint64Kind, "", false},
		{"vm_uid", 4, protoreflect.StringKind, "", false},
		{"binding_id", 5, protoreflect.BytesKind, "", false},
		{"state", 6, protoreflect.EnumKind, operationRecordStateEnum, false},
		{"irreversible_started", 7, protoreflect.BoolKind, "", false},
	}, true)
	checkFields(t, (&ActivateRequest{}).ProtoReflect().Descriptor(), []fieldSpec{
		{"target_host_id", 1, protoreflect.StringKind, "", false},
		{"answer_nonce", 2, protoreflect.BytesKind, "", false},
		{"grant", 3, protoreflect.MessageKind, operationGrantMessageName, false},
		{"authority_record", 4, protoreflect.MessageKind, signedBlobMessageName, false},
		{"after_op_id", 5, protoreflect.BytesKind, "", false},
	}, true)
	checkFields(t, (&AdminRequest{}).ProtoReflect().Descriptor(), []fieldSpec{
		{"target_host_id", 1, protoreflect.StringKind, "", false},
		{"answer_nonce", 2, protoreflect.BytesKind, "", false},
		{"grant", 3, protoreflect.MessageKind, operationGrantMessageName, false},
		{"authority_record", 4, protoreflect.MessageKind, signedBlobMessageName, false},
	}, true)
	checkFields(t, (&TimeSyncRequest{}).ProtoReflect().Descriptor(), []fieldSpec{
		{"target_host_id", 1, protoreflect.StringKind, "", false},
		{"answer_nonce", 2, protoreflect.BytesKind, "", false},
		{"grant", 3, protoreflect.MessageKind, operationGrantMessageName, false},
		{"time_proofs", 4, protoreflect.MessageKind, timeProofMessageName, true},
	}, true)
	checkFields(t, (&TimeProof{}).ProtoReflect().Descriptor(), []fieldSpec{
		{"source", 1, protoreflect.StringKind, "", false},
		{"nonce", 2, protoreflect.BytesKind, "", false},
		{"midpoint", 3, protoreflect.MessageKind, timestampMessageName, false},
		{"radius_ms", 4, protoreflect.Uint32Kind, "", false},
		{"signature", 5, protoreflect.BytesKind, "", false},
	}, true)
	checkFields(t, (&EALApproval{}).ProtoReflect().Descriptor(), []fieldSpec{
		{"approval_uid", 1, protoreflect.StringKind, "", false},
		{"approval_digest", 2, protoreflect.BytesKind, "", false},
		{"identity_digest", 3, protoreflect.BytesKind, "", false},
	}, true)
	checkFields(t, (&GenerationAdvance{}).ProtoReflect().Descriptor(), []fieldSpec{
		{"generation", 1, protoreflect.Uint64Kind, "", false},
		{"cause", 2, protoreflect.StringKind, "", false},
		{"cause_request_uid", 3, protoreflect.StringKind, "", false},
		{"verified_current", 4, protoreflect.BoolKind, "", false},
		{"issuer_cert_digest", 5, protoreflect.BytesKind, "", false},
	}, true)
	checkFields(t, (&IssuerCertified{}).ProtoReflect().Descriptor(), []fieldSpec{
		{"generation", 1, protoreflect.Uint64Kind, "", false},
		{"certificate_digest", 2, protoreflect.BytesKind, "", false},
		{"cause_request_uid", 3, protoreflect.StringKind, "", false},
		{"cause_spec_digest", 4, protoreflect.BytesKind, "", false},
	}, true)
	checkFields(t, (&EALCheckpoint{}).ProtoReflect().Descriptor(), []fieldSpec{
		{"head", 1, protoreflect.MessageKind, ealPositionMessageName, false},
		{"head_digest", 2, protoreflect.BytesKind, "", false},
		{"highest_counter", 3, protoreflect.Uint64Kind, "", false},
		{"highest_generation", 4, protoreflect.Uint64Kind, "", false},
		{"revoked_enrolment_ids", 5, protoreflect.BytesKind, "", true},
		{"provider_retired", 6, protoreflect.BoolKind, "", false},
		{"consumed_request_uids", 7, protoreflect.StringKind, "", true},
		{"recovery_policy", 8, protoreflect.MessageKind, recoveryPolicyMessageName, false},
		{"certified_issuers", 9, protoreflect.MessageKind, issuerCertifiedMessageName, true},
		{"fence_floors", 10, protoreflect.MessageKind, ealFenceFloorMessageName, true},
		{"host_actions", 11, protoreflect.MessageKind, ealHostActionSummaryName, true},
		{"finished_host_actions", 12, protoreflect.MessageKind, ealFinishedHostActionName, true},
		{"open_batch", 13, protoreflect.MessageKind, genBatchOpenMessageName, false},
		{"finished_batches", 14, protoreflect.MessageKind, ealFinishedBatchMessageName, true},
	}, true)
	checkFields(t, (&EALFinishedBatch{}).ProtoReflect().Descriptor(), []fieldSpec{
		{"open", 1, protoreflect.MessageKind, genBatchOpenMessageName, false},
		{"close", 2, protoreflect.MessageKind, genBatchCloseMessageName, false},
	}, true)
	checkFields(t, (&EALHostActionSummary{}).ProtoReflect().Descriptor(), []fieldSpec{
		{"position", 1, protoreflect.MessageKind, ealPositionMessageName, false},
		{"host_id", 2, protoreflect.StringKind, "", false},
		{"enrolment_id", 3, protoreflect.BytesKind, "", false},
		{"request_uid", 4, protoreflect.StringKind, "", false},
		{"spec_digest", 5, protoreflect.BytesKind, "", false},
		{"host_action", 6, protoreflect.MessageKind, hostActionMessageName, false},
	}, true)
	checkFields(t, (&EALFinishedHostAction{}).ProtoReflect().Descriptor(), []fieldSpec{
		{"request_uid", 1, protoreflect.StringKind, "", false},
		{"completed", 2, protoreflect.BoolKind, "", false},
	}, true)
	checkFields(t, (&EALFenceFloor{}).ProtoReflect().Descriptor(), []fieldSpec{
		{"request_uid", 1, protoreflect.StringKind, "", false},
		{"counter", 2, protoreflect.Uint64Kind, "", false},
	}, true)
	checkFields(t, (&GenerationBatchOpen{}).ProtoReflect().Descriptor(), []fieldSpec{
		{"generation", 1, protoreflect.Uint64Kind, "", false},
		{"cause", 2, protoreflect.StringKind, "", false},
		{"request_uids", 3, protoreflect.StringKind, "", true},
		{"lead_request_uid", 4, protoreflect.StringKind, "", false},
	}, true)
	checkFields(t, (&GenerationBatchClose{}).ProtoReflect().Descriptor(), []fieldSpec{
		{"generation", 1, protoreflect.Uint64Kind, "", false},
		{"cause", 2, protoreflect.StringKind, "", false},
		{"request_uids", 3, protoreflect.StringKind, "", true},
		{"abandoned", 4, protoreflect.BoolKind, "", false},
	}, true)
	rec := (&EALRecord{}).ProtoReflect().Descriptor()
	checkFields(t, rec, []fieldSpec{
		{"record_version", 1, protoreflect.Uint32Kind, "", false},
		{"install_id", 2, protoreflect.BytesKind, "", false},
		{"provider_uid", 3, protoreflect.StringKind, "", false},
		{"incarnation", 4, protoreflect.Uint64Kind, "", false},
		{"seq", 5, protoreflect.Uint64Kind, "", false},
		{"prev_digest", 6, protoreflect.BytesKind, "", false},
		{"kind", 7, protoreflect.EnumKind, ealRecordKindEnumName, false},
		{"authority_generation", 8, protoreflect.Uint64Kind, "", false},
		{"counter", 9, protoreflect.Uint64Kind, "", false},
		{"term_nonce", 10, protoreflect.BytesKind, "", false},
		{"host_id", 11, protoreflect.StringKind, "", false},
		{"enrolment_id", 12, protoreflect.BytesKind, "", false},
		{"request_uid", 13, protoreflect.StringKind, "", false},
		{"spec_digest", 14, protoreflect.BytesKind, "", false},
		{"approvals", 15, protoreflect.MessageKind, ealApprovalMessageName, true},
		{"written_at", 16, protoreflect.MessageKind, timestampMessageName, false},
		{"generation_advance", 20, protoreflect.MessageKind, generationAdvanceMessageName, false},
		{"checkpoint", 21, protoreflect.MessageKind, ealCheckpointMessageName, false},
		{"recovery_policy", 22, protoreflect.MessageKind, recoveryPolicyMessageName, false},
		{"authority_restore", 23, protoreflect.MessageKind, authorityRestoreMessageName, false},
		{"issuer_certified", 24, protoreflect.MessageKind, issuerCertifiedMessageName, false},
		{"host_action", 25, protoreflect.MessageKind, hostActionMessageName, false},
		{"generation_batch_open", 26, protoreflect.MessageKind, genBatchOpenMessageName, false},
		{"generation_batch_close", 27, protoreflect.MessageKind, genBatchCloseMessageName, false},
		{"clock_floor_reset", 28, protoreflect.MessageKind, clockFloorResetMessageName, false},
	}, true)
	// The payloads are the members of one oneof, named payload.
	if rec.Oneofs().Len() != 1 || rec.Oneofs().Get(0).Name() != "payload" {
		t.Fatalf("EALRecord has %d oneofs, want exactly payload", rec.Oneofs().Len())
	}
	if members := rec.Oneofs().Get(0).Fields(); members.Len() != 9 {
		t.Errorf("EALRecord.payload has %d members, want exactly 20 to 28", members.Len())
	} else {
		for n := protoreflect.FieldNumber(20); n <= 28; n++ {
			if members.ByNumber(n) == nil {
				t.Errorf("EALRecord.payload has no member %d", n)
			}
		}
	}
	for _, n := range []protoreflect.FieldNumber{17, 18, 19} {
		if fd := rec.Fields().ByNumber(n); fd != nil {
			t.Errorf("EALRecord: number %d is used by %s, want unassigned", n, fd.Name())
		}
	}
}

func TestHostFencing_EnumValuesPinned(t *testing.T) {
	checkEnum(t, EALRecordKind(0).Descriptor(), []protoreflect.Name{
		"EAL_RECORD_KIND_UNSPECIFIED",
		"EAL_RECORD_KIND_GENESIS",
		"EAL_RECORD_KIND_RESERVE",
		"EAL_RECORD_KIND_CHECKPOINT",
		"EAL_RECORD_KIND_CEREMONY",
		"EAL_RECORD_KIND_GENERATION_ADVANCE",
		"EAL_RECORD_KIND_REVOKE_HOST",
		"EAL_RECORD_KIND_RETIRE_PROVIDER",
		"EAL_RECORD_KIND_ENROL",
		"EAL_RECORD_KIND_REENROL",
		"EAL_RECORD_KIND_PIN_CHANGE",
		"EAL_RECORD_KIND_REQUEST_CONSUMED",
		"EAL_RECORD_KIND_RECOVERY_POLICY",
		"EAL_RECORD_KIND_GENERATION_BATCH_OPEN",
		"EAL_RECORD_KIND_GENERATION_BATCH_CLOSE",
		"EAL_RECORD_KIND_ISSUER_CERTIFIED",
		"EAL_RECORD_KIND_HOST_ACTION",
	})
}

// TestHostFencing_FencingEpochEncodesAsEpoch: a FencingEpoch and an Epoch
// with the same content encode to the same bytes, so a host can report the
// epoch a grant carried exactly.
func TestHostFencing_FencingEpochEncodesAsEpoch(t *testing.T) {
	det := proto.MarshalOptions{Deterministic: true}
	a, err := det.Marshal(&FencingEpoch{Counter: 7, Holder: fill(0x11, 16)})
	if err != nil {
		t.Fatal(err)
	}
	b, err := det.Marshal(&Epoch{Counter: 7, Holder: fill(0x11, 16)})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(a, b) {
		t.Fatalf("FencingEpoch encodes as %x, Epoch as %x", a, b)
	}
}

// TestHostFencing_ReservedBodyType: the authority log record's body type is
// its message's full name, fits the body_type bound, and is not in the
// closed set of body types a verifier accepts today.
func TestHostFencing_ReservedBodyType(t *testing.T) {
	if got := string((&EALRecord{}).ProtoReflect().Descriptor().FullName()); got != reservedEALRecordBodyType {
		t.Errorf("full name %q, want %q", got, reservedEALRecordBodyType)
	}
	if len(reservedEALRecordBodyType) > 64 {
		t.Errorf("%q is longer than 64 bytes", reservedEALRecordBodyType)
	}
	for _, bt := range hostSignedBodyTypes {
		if bt == reservedEALRecordBodyType {
			t.Errorf("%q is in the accepted closed set", reservedEALRecordBodyType)
		}
	}
}

// TestHostFencing_UnsetFieldsEncodeAsBefore: a message that leaves the
// reserved fencing fields unset encodes byte for byte as it did before they
// were added, so every body an agent signs or a manager mints today is
// unchanged; and each reserved field, when set, follows the older fields in
// the deterministic encoding.
func TestHostFencing_UnsetFieldsEncodeAsBefore(t *testing.T) {
	det := proto.MarshalOptions{Deterministic: true}
	for _, c := range []struct {
		name  string
		plain proto.Message
		set   func(proto.Message)
		num   protowire.Number
	}{
		{"AnswerContext.fencing_version_echo", fullAnswerContextNoFencing(),
			setOn(func(m *AnswerContext) { m.FencingVersionEcho = 1 }), 15},
		{"HostAnswer.fencing", fullHostAnswerNoFencing(),
			setOn(func(m *HostAnswer) { m.Fencing = fullHostFencingState() }), 13},
		{"ChallengeAnswer.fencing", fullChallengeAnswerNoFencing(),
			setOn(func(m *ChallengeAnswer) { m.Fencing = fullHostFencingState() }), 7},
		{"AuthorityAnswer.hw", fullAuthorityAnswerNoFencing(),
			setOn(func(m *AuthorityAnswer) { m.Hw = fullFencingEpoch(1) }), 9},
		{"AuthorityAnswer.after_op_id_echo", fullAuthorityAnswerNoFencing(),
			setOn(func(m *AuthorityAnswer) { m.AfterOpIdEcho = fill(1, 16) }), 16},
		{"AuthorityAnswer.hw_grant", fullAuthorityAnswerNoFencing(),
			setOn(func(m *AuthorityAnswer) { m.HwGrant = fill(1, 8) }), 15},
		{"GrantBody.issued_floor", grantBodyNoFencing(),
			setOn(func(m *GrantBody) { m.IssuedFloor = 1 }), 35},
		{"GrantBody.ledger_hw_acked", grantBodyNoFencing(),
			setOn(func(m *GrantBody) { m.LedgerHwAcked = sampleEpoch(1) }), 36},
		{"GetHostInfoRequest.fencing_version", &GetHostInfoRequest{HostId: "h", AnswerNonce: fill(1, 16), LedgerVersion: 1},
			setOn(func(m *GetHostInfoRequest) { m.FencingVersion = 1 }), 8},
		{"ChallengeRequest.fencing_version", &ChallengeRequest{TargetHostId: "h", AnswerNonce: fill(1, 16),
			Purpose: ChallengePurpose_CHALLENGE_PURPOSE_ATTEST},
			setOn(func(m *ChallengeRequest) { m.FencingVersion = 1 }), 4},
		{"AttestRequest.authority_record", &AttestRequest{TargetHostId: "h", AnswerNonce: fill(1, 16), Grant: sampleOperationGrant()},
			setOn(func(m *AttestRequest) { m.AuthorityRecord = fullSignedBlob() }), 4},
	} {
		t.Run(c.name, func(t *testing.T) {
			plain, err := det.Marshal(c.plain)
			if err != nil {
				t.Fatal(err)
			}
			with := proto.Clone(c.plain)
			c.set(with)
			b, err := det.Marshal(with)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.HasPrefix(b, plain) || len(b) == len(plain) {
				t.Fatal("the reserved field does not follow the older fields in the deterministic encoding")
			}
			num, _, n := protowire.ConsumeTag(b[len(plain):])
			if n < 0 || num != c.num {
				t.Fatalf("trailing field %d, want %d", num, c.num)
			}
		})
	}
}

// setOn adapts an edit of one message type to the proto.Message the table
// holds; it does nothing to a message of another type.
func setOn[T proto.Message](edit func(T)) func(proto.Message) {
	return func(m proto.Message) {
		if t, ok := m.(T); ok {
			edit(t)
		}
	}
}

// fullAnswerContextNoFencing is fullAnswerContext without its fencing field.
func fullAnswerContextNoFencing() *AnswerContext {
	c := fullAnswerContext()
	c.FencingVersionEcho = 0
	return c
}

// fullHostAnswerNoFencing is fullHostAnswer without its fencing fields and
// without the storage state, the one field numbered above them.
func fullHostAnswerNoFencing() *HostAnswer {
	a := fullHostAnswer()
	a.Context = fullAnswerContextNoFencing()
	a.Fencing, a.Storage = nil, nil
	return a
}

// fullChallengeAnswerNoFencing is fullChallengeAnswer without its fencing
// fields.
func fullChallengeAnswerNoFencing() *ChallengeAnswer {
	a := fullChallengeAnswer()
	a.Context = fullAnswerContextNoFencing()
	a.Fencing = nil
	return a
}

// fullAuthorityAnswerNoFencing is fullAuthorityAnswer without its fencing
// fields.
func fullAuthorityAnswerNoFencing() *AuthorityAnswer {
	a := fullAuthorityAnswer()
	a.Context = fullAnswerContextNoFencing()
	a.Hw, a.MinGeneration, a.EalPosition, a.EalGrant, a.Inherited, a.InheritedTruncated, a.HwGrant = nil, 0, nil, nil, nil, false, nil
	a.AfterOpIdEcho = nil
	return a
}

// grantBodyNoFencing is sampleGrantBody without its fencing fields.
func grantBodyNoFencing() *GrantBody {
	b := sampleGrantBody()
	b.IssuedFloor, b.LedgerHwAcked = 0, nil
	return b
}
