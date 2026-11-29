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

package answer_test

import (
	"bytes"
	"fmt"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/projectbeskar/virtrigaud/internal/agent/answer"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	"github.com/projectbeskar/virtrigaud/internal/agent/trust/trusttest"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// TestFencingAnswer_MaxPageSigns: an activation answer with the largest page
// the store makes (maximum-length VM uids filling the size budget left by
// two large grants, or the count bound with short ones) is signed within the
// answer bounds.
func TestFencingAnswer_MaxPageSigns(t *testing.T) {
	p := trusttest.NewWithRecord(t, func(r *hostidentity.Record) { r.Mode, r.FenceFloor = hostidentity.ModeFencing, 9 })
	for _, c := range []struct {
		vmLen, grant int
	}{{1024, 16 << 10}, {1024, 1 << 10}, {36, 1 << 10}, {1024, 24 << 10}} {
		grantBytes := bytes.Repeat([]byte{5}, c.grant)
		budget := opstore.MaxInheritedBytes - 2*len(grantBytes)
		var page []opstore.InheritedOp
		used := 0
		for i := 0; len(page) < opstore.MaxInherited; i++ {
			v := opstore.OpView{Ref: opstore.OpRef{EnrolmentID: p.Record.EnrolmentID, OpID: bytes.Repeat([]byte{byte(i)}, 16)},
				VMUID: fmt.Sprintf("%0*d", c.vmLen, i), BindingID: bytes.Repeat([]byte{0xff}, 16),
				Kind: providerv1.OperationKind_OPERATION_KIND_ADOPT, Attempt: 1<<64 - 1, State: opstore.StateOutcomeUnknown, Irrev: true}
			if used+opstore.InheritedEntrySize(v) > budget {
				break
			}
			used += opstore.InheritedEntrySize(v)
			page = append(page, opstore.InheritedOp{View: v})
		}
		h := testHost(p)
		f := &opstore.FencingState{HW: opstore.Epoch{Counter: 1<<63 - 1, Holder: bytes.Repeat([]byte{1}, 16)}, HWGrant: grantBytes,
			MinGeneration: 1<<23 - 1, EALPosition: &opstore.EALPosition{Generation: 1<<23 - 1, Seq: 1<<64 - 1}, EALGrant: grantBytes}
		a, err := answer.AuthorityAnswer(answer.Authority{Host: h, GrantKind: providerv1.GrantKind_GRANT_KIND_ACTIVATE,
			GrantDigest: bytes.Repeat([]byte{2}, 32), Outcome: providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_APPLIED, Fencing: f,
			Inherited: page, Truncated: true, AfterOpID: bytes.Repeat([]byte{3}, 16)})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := answer.SignAs(p.HostKey, leafDER(t, p), p.Record, a); err != nil {
			t.Fatalf("vm uid %d, grants %d: %d entries do not sign: %v", c.vmLen, c.grant, len(page), err)
		}
		for _, e := range a.GetInherited() {
			if n := len(e.GetVmUid()) + inheritedOverheadOf(e); n > opstore.InheritedEntrySize(opstore.OpView{VMUID: e.GetVmUid()}) {
				t.Fatalf("an entry encodes to %d bytes, above its bound", n)
			}
		}
	}
}

// inheritedOverheadOf is the encoded size of e in its repeated field, less
// its vm_uid.
func inheritedOverheadOf(e *providerv1.InheritedOperation) int {
	one := &providerv1.AuthorityAnswer{Inherited: []*providerv1.InheritedOperation{e}}
	return protoSize(one) - len(e.GetVmUid())
}

// protoSize is proto.Size.
func protoSize(m *providerv1.AuthorityAnswer) int { return proto.Size(m) }
