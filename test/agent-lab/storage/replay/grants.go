//go:build virtrigaud_dev && linux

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

package replay

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/projectbeskar/virtrigaud/internal/agent/server"
	"github.com/projectbeskar/virtrigaud/internal/operation"
	"github.com/projectbeskar/virtrigaud/internal/operation/grantverify"
	"github.com/projectbeskar/virtrigaud/internal/operation/signtest"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
	"github.com/projectbeskar/virtrigaud/test/agent-lab/harness"
	"github.com/projectbeskar/virtrigaud/test/agent-lab/internal/labpki"
	"github.com/projectbeskar/virtrigaud/test/agent-lab/storage/check"
)

// ErrOperation marks an agent-side outcome: the agent refused an operation
// (a refusal carrying its own error domain) or reported it anything but
// SUCCEEDED. Anything else (a transport, internal or authentication error)
// is an infrastructure failure.
var ErrOperation = errors.New("the agent did not perform an operation")

// attempt is one operation attempt as a manager sends it, and as the record
// keeps it so that the checker can deliver it again.
type attempt struct {
	vm                          string
	binding, opID, salt, holder []byte
	request                     []byte
	kind                        providerv1.OperationKind
	// expectKnown sets expect_known: the attempt was accepted before (the
	// manager holds its receipt), so an agent that lost the record must
	// refuse it rather than run it as a first delivery.
	expectKnown bool
}

// kindOf is the operation kind of a record operation.
func kindOf(k string) (providerv1.OperationKind, error) {
	switch k {
	case check.OpCreate:
		return providerv1.OperationKind_OPERATION_KIND_CREATE, nil
	case check.OpGrow:
		return providerv1.OperationKind_OPERATION_KIND_RECONFIGURE, nil
	case check.OpDelete:
		return providerv1.OperationKind_OPERATION_KIND_DELETE, nil
	}
	return 0, fmt.Errorf("no operation kind for %q", k)
}

// attemptOf is the attempt the record keeps for op.
func attemptOf(op *check.Op) (attempt, error) {
	k, err := kindOf(op.Kind)
	if err != nil {
		return attempt{}, err
	}
	if len(op.Request) == 0 || len(op.Salt) == 0 || len(op.EpochHolder) == 0 {
		return attempt{}, fmt.Errorf("%s: the record keeps no request to deliver again", op.Name)
	}
	b, err := decodeHex(op.Binding)
	if err != nil {
		return attempt{}, err
	}
	id, err := decodeHex(op.OpID)
	if err != nil {
		return attempt{}, err
	}
	return attempt{vm: op.VM, binding: b, opID: id, salt: op.Salt, holder: op.EpochHolder, request: op.Request, kind: k}, nil
}

// sender mints grants under the fixture's grant anchor and sends attempts.
type sender struct {
	f      *harness.Fixture
	grants *signtest.Signer
}

func newSender(f *harness.Fixture) (*sender, error) {
	anchor, key, err := labpki.LoadGrantAnchor(f.IdentityDir())
	if err != nil {
		return nil, err
	}
	g, err := signtest.New(anchor, key, f.Record.InstallID, signtest.Options{})
	if err != nil {
		return nil, err
	}
	return &sender{f: f, grants: g}, nil
}

// send mints a grant for a (issued now: a delivery of the same attempt
// again reuses its op id, salt and request, as a manager's re-send does) and
// sends it; it returns the task reference.
func (s *sender) send(ctx context.Context, cc grpc.ClientConnInterface, a attempt) (string, error) {
	epoch := operation.Epoch{Counter: 1, Holder: a.holder}
	g, err := operation.MintOperationGrant(ctx, s.grants, operation.MintRequest{
		Identity: operation.Identity{ProviderUID: s.f.Record.ProviderUID, HostID: s.f.Record.Host, EnrolmentID: s.f.Record.EnrolmentID,
			Epoch: epoch, VMUID: a.vm, BindingID: a.binding, OpID: a.opID, Kind: a.kind, Attempt: 1, MintEpoch: epoch},
		DigestSalt: a.salt, Request: a.request, IssuedAt: time.Now(), GrantVersion: operation.LedgerGrantVersion, ExpectKnown: a.expectKnown})
	if err != nil {
		return "", fmt.Errorf("mint the grant: %w", err)
	}
	row, ok := grantverify.RowFor(a.kind)
	if !ok {
		return "", fmt.Errorf("no method for %v", a.kind)
	}
	env := &providerv1.OperationEnvelope{Request: a.request, Grant: g}
	var outer, resp proto.Message
	switch a.kind {
	case providerv1.OperationKind_OPERATION_KIND_CREATE:
		outer, resp = &providerv1.CreateRequest{OperationEnvelope: env}, &providerv1.CreateResponse{}
	case providerv1.OperationKind_OPERATION_KIND_RECONFIGURE:
		outer, resp = &providerv1.ReconfigureRequest{OperationEnvelope: env}, &providerv1.TaskResponse{}
	default:
		outer, resp = &providerv1.DeleteRequest{OperationEnvelope: env}, &providerv1.TaskResponse{}
	}
	cctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	if err := cc.Invoke(cctx, row.FullMethod, outer, resp); err != nil {
		if agentRefusal(err) {
			return "", fmt.Errorf("%w: refused: %v", ErrOperation, err)
		}
		return "", err
	}
	var task string
	switch r := resp.(type) {
	case *providerv1.CreateResponse:
		task = r.GetTask().GetId()
	case *providerv1.TaskResponse:
		task = r.GetTask().GetId()
	}
	if task == "" {
		return "", errors.New("the agent answered no task")
	}
	return task, nil
}

// agentRefusal reports an error the agent itself answered: a status with an
// ErrorInfo detail in the agent's error domain. Transport, internal, unknown
// and authentication errors carry none.
func agentRefusal(err error) bool {
	st, ok := status.FromError(err)
	if !ok {
		return false
	}
	for _, d := range st.Details() {
		if info, ok := d.(*errdetails.ErrorInfo); ok && info.GetDomain() == server.ErrorInfoDomain {
			return true
		}
	}
	return false
}

// decodeHex decodes a 16-byte identifier in hexadecimal.
func decodeHex(s string) ([]byte, error) {
	b, err := hex.DecodeString(s)
	if err != nil || len(b) != idSize {
		return nil, fmt.Errorf("identifier %q is not %d bytes of hex", s, idSize)
	}
	return b, nil
}
