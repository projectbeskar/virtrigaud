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
	"context"
	"crypto/rand"
	"fmt"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/projectbeskar/virtrigaud/internal/operation/grantverify"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// AdminMintRequest is the input of MintAdminGrant: one host's part of an
// approved recovery request (host-scoped fencing, development builds).
type AdminMintRequest struct {
	// ProviderUID is the Provider's metadata.uid.
	ProviderUID string
	// TargetNamespace is the Provider's namespace.
	TargetNamespace string
	// HostID is the Host the grant is for.
	HostID string
	// EnrolmentID is the host's 16-byte active enrolment.
	EnrolmentID []byte
	// Epoch is the manager term's epoch for the Provider (a non-zero
	// holder); for a jump approval, the epoch the host may activate at.
	Epoch Epoch
	// EALSeq is the sequence number of the external authority log head the
	// manager verified while preparing the grant, at least 1.
	EALSeq uint64
	// Action is grantverify.AdminActionQuarantine or
	// grantverify.AdminActionJumpApproval.
	Action string
	// RequestUID is the approved request's metadata.uid.
	RequestUID string
	// SpecDigest is the request's 32-byte spec digest.
	SpecDigest []byte
	// StoreID is the 16-byte operation store the action requires.
	StoreID []byte
	// RecordDigest is, for a jump approval, the SHA-256 digest of the body
	// of the host action record the request carries; nil otherwise.
	RecordDigest []byte
	// IssuedAt is the manager's clock at signing.
	IssuedAt time.Time
	// Lifetime is the grant's validity from IssuedAt; 0 means
	// DefaultGrantLifetime. It may not exceed MaxGrantLifetime.
	Lifetime time.Duration
}

// MintAdminGrant builds a GRANT_KIND_ADMIN GrantBody at FencingGrantVersion
// for r (fields 1-8, 20-26, 30, 31, and 29 for a jump approval; every other
// field unset) with a fresh random 16-byte single-use nonce, checks it with
// grantverify.CheckAdminBody, serialises it once and has s sign those exact
// bytes. A release build refuses it (host-scoped fencing is
// development-only); a nil signer is refused with ErrNoSigner.
func MintAdminGrant(ctx context.Context, s Signer, r AdminMintRequest) (*providerv1.OperationGrant, error) {
	const what = "mint administrative grant"
	if isNilSigner(s) {
		return nil, fmt.Errorf("%s: %w", what, ErrNoSigner)
	}
	version, err := authorityGrantVersion(FencingGrantVersion, what)
	if err != nil {
		return nil, err
	}
	lifetime, err := grantLifetime(r.Lifetime, r.IssuedAt, what)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, grantverify.IDLen)
	if _, err := rand.Read(nonce); err != nil {
		return nil, fmt.Errorf("%s: draw the single-use nonce: %w", what, err)
	}
	body := &providerv1.GrantBody{
		GrantVersion:         version,
		GrantKind:            providerv1.GrantKind_GRANT_KIND_ADMIN,
		InstallId:            append([]byte(nil), s.InstallID()...),
		ProviderUid:          r.ProviderUID,
		HostId:               r.HostID,
		EnrolmentId:          append([]byte(nil), r.EnrolmentID...),
		AuthorityGeneration:  s.AuthorityGeneration(),
		Epoch:                r.Epoch.toProto(),
		TargetNamespace:      r.TargetNamespace,
		RequestUid:           r.RequestUID,
		Action:               r.Action,
		SpecDigest:           append([]byte(nil), r.SpecDigest...),
		SingleUseNonce:       nonce,
		Precondition:         &providerv1.GrantPrecondition{StoreId: append([]byte(nil), r.StoreID...)},
		EalSeq:               r.EALSeq,
		CeremonyRecordDigest: append([]byte(nil), r.RecordDigest...),
		IssuedAt:             timestamppb.New(r.IssuedAt),
		NotAfter:             timestamppb.New(r.IssuedAt.Add(lifetime)),
	}
	if len(r.RecordDigest) == 0 {
		body.CeremonyRecordDigest = nil
	}
	if refusal := grantverify.CheckAdminBody(body); refusal != nil {
		return nil, fmt.Errorf("%s: %w", what, refusal)
	}
	return signGrantBody(ctx, s, body, what)
}
