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

package grantverify

import (
	"bytes"
	"crypto/x509"
	"errors"
	"fmt"

	"google.golang.org/protobuf/proto"

	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// AuthenticatePositionGrant authenticates raw, the exact serialised
// OperationGrant a host keeps as the grant that set its external authority
// log position, as evidence for the manager: the chain runs leaf, issuer,
// one of anchors at the grant's own issued_at (the evidence may be read long
// after the grant key expired; the signature binds issued_at), the
// signature verifies, the grant is a version 3 ACTIVATE, ATTEST or ADMIN
// grant of installID for providerUID and hostID with an eal_seq, and its
// authority generation is the one its issuer names. It returns that
// generation and eal_seq: the log position the grant set. It does not check
// the grant's validity window or enrolment: a grant of an earlier enrolment
// of the host is evidence too.
func AuthenticatePositionGrant(raw []byte, anchors []*x509.Certificate, installID []byte, providerUID, hostID string) (uint64, uint64, error) {
	if len(anchors) == 0 {
		return 0, 0, errors.New("position grant: no trust anchor")
	}
	pool := x509.NewCertPool()
	for _, a := range anchors {
		if a != nil {
			pool.AddCert(a)
		}
	}
	var g providerv1.OperationGrant
	if err := proto.Unmarshal(raw, &g); err != nil || len(g.ProtoReflect().GetUnknown()) != 0 {
		return 0, 0, errors.New("position grant: not an operation grant")
	}
	var body providerv1.GrantBody
	if err := proto.Unmarshal(g.GetBody(), &body); err != nil || len(body.ProtoReflect().GetUnknown()) != 0 {
		return 0, 0, errors.New("position grant: the body is not a grant body")
	}
	if body.GetIssuedAt() == nil {
		return 0, 0, errors.New("position grant: the body has no issued_at")
	}
	name, refusal := (&Verifier{anchors: pool}).authenticate(&g, body.GetIssuedAt().AsTime())
	if refusal != nil {
		return 0, 0, fmt.Errorf("position grant: %w", refusal)
	}
	switch body.GetGrantKind() {
	case providerv1.GrantKind_GRANT_KIND_ACTIVATE, providerv1.GrantKind_GRANT_KIND_ATTEST, providerv1.GrantKind_GRANT_KIND_ADMIN:
	default:
		return 0, 0, fmt.Errorf("position grant: a %s grant sets no log position", body.GetGrantKind())
	}
	switch {
	case body.GetGrantVersion() != FencingGrantVersion:
		return 0, 0, fmt.Errorf("position grant: grant version %d, not %d", body.GetGrantVersion(), FencingGrantVersion)
	case !bytes.Equal(body.GetInstallId(), installID) || !bytes.Equal(name.InstallID, installID):
		return 0, 0, errors.New("position grant: another installation's grant")
	case body.GetProviderUid() != providerUID || body.GetHostId() != hostID:
		return 0, 0, errors.New("position grant: a grant for another Provider or host")
	case body.GetAuthorityGeneration() != name.Generation:
		return 0, 0, errors.New("position grant: the authority generation is not the issuer's")
	case body.GetEalSeq() == 0:
		return 0, 0, errors.New("position grant: the grant names no log position")
	}
	return body.GetAuthorityGeneration(), body.GetEalSeq(), nil
}
