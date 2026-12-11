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

package grpc

import (
	"context"
	"fmt"
	"time"

	"github.com/projectbeskar/virtrigaud/internal/operation"
	"github.com/projectbeskar/virtrigaud/internal/operation/grantverify"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// Compile-time assertion that the client calls the host authority service.
var _ contracts.HostAuthorityCaller = (*Client)(nil)

// Compile-time assertion that the client delivers activation grants.
var _ contracts.HostActivator = (*Client)(nil)

// Compile-time assertion that the client delivers time synchronisation
// grants.
var _ contracts.HostTimeSyncer = (*Client)(nil)

// Compile-time assertion that the client delivers administrative grants.
var _ contracts.HostAdministrator = (*Client)(nil)

// Compile-time assertion that the client relays RESET grants.
var _ contracts.HostResetter = (*Client)(nil)

// authorityCallTimeout bounds one host authority call.
const authorityCallTimeout = 30 * time.Second

// ledgerPosition converts p for a mint request.
func ledgerPosition(p contracts.LedgerPosition) operation.LedgerPosition {
	return operation.LedgerPosition{StoreID: append([]byte(nil), p.StoreID...), Seq: p.Seq, Head: append([]byte(nil), p.Head...)}
}

// authorityClient returns the host authority client of a client in
// operation-identity mode, or operation.ErrNoSigner.
func (c *Client) authorityClient(what string) (providerv1.HostAuthorityClient, error) {
	if !operation.SignerCompiled || c.opSigner == nil {
		return nil, fmt.Errorf("%s: %w", what, operation.ErrNoSigner)
	}
	return providerv1.NewHostAuthorityClient(c.conn), nil
}

// Challenge implements contracts.HostAuthorityCaller.
func (c *Client) Challenge(ctx context.Context, q contracts.ChallengeQuery) (contracts.AuthorityRead, error) {
	ha, err := c.authorityClient("challenge")
	if err != nil {
		return contracts.AuthorityRead{}, err
	}
	nonce, err := drawAnswerNonce()
	if err != nil {
		return contracts.AuthorityRead{}, err
	}
	read := contracts.AuthorityRead{SignedRead: contracts.SignedRead{Nonce: nonce}}
	ctx, cancel := context.WithTimeout(ctx, authorityCallTimeout)
	defer cancel()
	resp, err := ha.Challenge(ctx, &providerv1.ChallengeRequest{TargetHostId: q.HostID, AnswerNonce: nonce, Purpose: q.Purpose,
		FencingVersion: q.FencingVersion})
	if err != nil {
		read.Answer = answerFromStatus(err)
		return read, c.mapGRPCError("challenge", err)
	}
	read.Answer = answerFromField(resp.GetHostAnswer())
	return read, nil
}

// Attest implements contracts.HostAuthorityCaller: it mints an attestation
// grant over exactly what o names and delivers it.
func (c *Client) Attest(ctx context.Context, o contracts.AttestOrder) (contracts.AuthorityRead, error) {
	ha, err := c.authorityClient("attest")
	if err != nil {
		return contracts.AuthorityRead{}, err
	}
	nonce, err := drawAnswerNonce()
	if err != nil {
		return contracts.AuthorityRead{}, err
	}
	req := operation.AttestMintRequest{ProviderUID: o.ProviderUID, HostID: o.HostID, EnrolmentID: o.EnrolmentID,
		Epoch: operation.Epoch{Counter: o.Epoch.Counter, Holder: o.Epoch.Holder}, ChallengeNonce: o.ChallengeNonce,
		Ledger: ledgerPosition(o.Ledger), IssuedAt: time.Now()}
	if o.Checkpoint != nil {
		cp := ledgerPosition(*o.Checkpoint)
		req.Checkpoint = &cp
	}
	var record *providerv1.SignedBlob
	if f := o.Fencing; f != nil {
		req.Fencing = &operation.AttestFencing{EALSeq: f.EALSeq, IssuedFloor: f.IssuedFloor,
			HWAcked: operation.Epoch{Counter: f.HWAcked.Counter, Holder: f.HWAcked.Holder}, CeremonyRecord: f.CeremonyRecord}
		if len(f.CeremonyRecord) > 0 {
			if record, _, err = operation.CeremonyRecordOf(f.CeremonyRecord); err != nil {
				return contracts.AuthorityRead{}, fmt.Errorf("attest: %w", err)
			}
		}
	}
	grant, err := operation.MintAttestGrant(ctx, c.opSigner, req)
	if err != nil {
		return contracts.AuthorityRead{}, fmt.Errorf("attest: %w", err)
	}
	read := contracts.AuthorityRead{SignedRead: contracts.SignedRead{Nonce: nonce}, GrantDigest: grantverify.GrantDigest(grant)}
	ctx, cancel := context.WithTimeout(ctx, authorityCallTimeout)
	defer cancel()
	resp, err := ha.Attest(ctx, &providerv1.AttestRequest{TargetHostId: o.HostID, AnswerNonce: nonce, Grant: grant,
		AuthorityRecord: record})
	if err != nil {
		read.Answer = answerFromStatus(err)
		return read, c.mapGRPCError("attest", err)
	}
	read.Answer = answerFromField(resp.GetHostAnswer())
	return read, nil
}

// LedgerMark implements contracts.HostAuthorityCaller: it mints a ledger
// mark grant over exactly what o names and delivers it.
func (c *Client) LedgerMark(ctx context.Context, o contracts.LedgerMarkOrder) (contracts.AuthorityRead, error) {
	ha, err := c.authorityClient("ledger mark")
	if err != nil {
		return contracts.AuthorityRead{}, err
	}
	nonce, err := drawAnswerNonce()
	if err != nil {
		return contracts.AuthorityRead{}, err
	}
	grant, err := operation.MintLedgerMarkGrant(ctx, c.opSigner, operation.LedgerMarkMintRequest{ProviderUID: o.ProviderUID,
		HostID: o.HostID, EnrolmentID: o.EnrolmentID, Epoch: operation.Epoch{Counter: o.Epoch.Counter, Holder: o.Epoch.Holder},
		AttestationID: o.AttestationID, Ledger: ledgerPosition(o.Ledger), IssuedAt: time.Now(), GrantVersion: o.GrantVersion})
	if err != nil {
		return contracts.AuthorityRead{}, fmt.Errorf("ledger mark: %w", err)
	}
	read := contracts.AuthorityRead{SignedRead: contracts.SignedRead{Nonce: nonce}, GrantDigest: grantverify.GrantDigest(grant)}
	ctx, cancel := context.WithTimeout(ctx, authorityCallTimeout)
	defer cancel()
	resp, err := ha.LedgerMark(ctx, &providerv1.LedgerMarkRequest{TargetHostId: o.HostID, AnswerNonce: nonce, Grant: grant})
	if err != nil {
		read.Answer = answerFromStatus(err)
		return read, c.mapGRPCError("ledgerMark", err)
	}
	read.Answer = answerFromField(resp.GetHostAnswer())
	return read, nil
}

// RetireIfUnknown implements contracts.HostAuthorityCaller: it mints a
// retire-if-unknown grant over exactly what o names and delivers it.
func (c *Client) RetireIfUnknown(ctx context.Context, o contracts.RetireOrder) (contracts.AuthorityRead, error) {
	ha, err := c.authorityClient("retire-if-unknown")
	if err != nil {
		return contracts.AuthorityRead{}, err
	}
	nonce, err := drawAnswerNonce()
	if err != nil {
		return contracts.AuthorityRead{}, err
	}
	id := o.Identity
	grant, err := operation.MintRetireGrant(ctx, c.opSigner, operation.RetireMintRequest{
		Identity: operation.Identity{ProviderUID: id.ProviderUID, HostID: id.HostID, EnrolmentID: id.EnrolmentID,
			Epoch: operation.Epoch{Counter: id.Epoch.Counter, Holder: id.Epoch.Holder}, VMUID: id.VMUID, BindingID: id.BindingID,
			OpID: id.OpID, Kind: o.Kind, Attempt: id.Attempt,
			MintEpoch: operation.Epoch{Counter: id.MintEpoch.Counter, Holder: id.MintEpoch.Holder}},
		IntentDigest: o.IntentDigest, AttestationID: o.AttestationID, IssuedAt: time.Now(), GrantVersion: o.GrantVersion})
	if err != nil {
		return contracts.AuthorityRead{}, fmt.Errorf("retire-if-unknown: %w", err)
	}
	read := contracts.AuthorityRead{SignedRead: contracts.SignedRead{Nonce: nonce}, GrantDigest: grantverify.GrantDigest(grant)}
	ctx, cancel := context.WithTimeout(ctx, authorityCallTimeout)
	defer cancel()
	resp, err := ha.RetireIfUnknown(ctx, &providerv1.RetireIfUnknownRequest{TargetHostId: id.HostID, AnswerNonce: nonce, Grant: grant})
	if err != nil {
		read.Answer = answerFromStatus(err)
		return read, c.mapGRPCError("retireIfUnknown", err)
	}
	read.Answer = answerFromField(resp.GetHostAnswer())
	return read, nil
}

// Activate implements contracts.HostActivator: it mints an activation grant
// over exactly what o names and delivers it with the inherited operations
// cursor.
func (c *Client) Activate(ctx context.Context, o contracts.ActivateOrder) (contracts.AuthorityRead, error) {
	ha, err := c.authorityClient("activate")
	if err != nil {
		return contracts.AuthorityRead{}, err
	}
	nonce, err := drawAnswerNonce()
	if err != nil {
		return contracts.AuthorityRead{}, err
	}
	grant, err := operation.MintActivateGrant(ctx, c.opSigner, operation.ActivateMintRequest{ProviderUID: o.ProviderUID,
		HostID: o.HostID, EnrolmentID: o.EnrolmentID, Epoch: operation.Epoch{Counter: o.Epoch.Counter, Holder: o.Epoch.Holder},
		EALSeq: o.EALSeq, AttestationID: o.AttestationID, IssuedAt: time.Now()})
	if err != nil {
		return contracts.AuthorityRead{}, fmt.Errorf("activate: %w", err)
	}
	read := contracts.AuthorityRead{SignedRead: contracts.SignedRead{Nonce: nonce}, GrantDigest: grantverify.GrantDigest(grant)}
	ctx, cancel := context.WithTimeout(ctx, authorityCallTimeout)
	defer cancel()
	resp, err := ha.Activate(ctx, &providerv1.ActivateRequest{TargetHostId: o.HostID, AnswerNonce: nonce, Grant: grant,
		AfterOpId: append([]byte(nil), o.AfterOpID...)})
	if err != nil {
		read.Answer = answerFromStatus(err)
		return read, c.mapGRPCError("activate", err)
	}
	read.Answer = answerFromField(resp.GetHostAnswer())
	return read, nil
}

// Admin implements contracts.HostAdministrator: it mints an administrative
// grant over exactly what o names, with a fresh single-use nonce, and
// delivers it with the host action record o carries (a jump approval). The
// grant names the record's body digest.
func (c *Client) Admin(ctx context.Context, o contracts.AdminOrder) (contracts.AuthorityRead, error) {
	ha, err := c.authorityClient("admin")
	if err != nil {
		return contracts.AuthorityRead{}, err
	}
	nonce, err := drawAnswerNonce()
	if err != nil {
		return contracts.AuthorityRead{}, err
	}
	var record *providerv1.SignedBlob
	var digest []byte
	if len(o.AuthorityRecord) > 0 {
		if record, digest, err = operation.CeremonyRecordOf(o.AuthorityRecord); err != nil {
			return contracts.AuthorityRead{}, fmt.Errorf("admin: %w", err)
		}
	}
	grant, err := operation.MintAdminGrant(ctx, c.opSigner, operation.AdminMintRequest{ProviderUID: o.ProviderUID,
		TargetNamespace: o.TargetNamespace, HostID: o.HostID, EnrolmentID: o.EnrolmentID,
		Epoch: operation.Epoch{Counter: o.Epoch.Counter, Holder: o.Epoch.Holder}, EALSeq: o.EALSeq, Action: o.Action,
		RequestUID: o.RequestUID, SpecDigest: o.SpecDigest, StoreID: o.StoreID, RecordDigest: digest, IssuedAt: time.Now()})
	if err != nil {
		return contracts.AuthorityRead{}, fmt.Errorf("admin: %w", err)
	}
	read := contracts.AuthorityRead{SignedRead: contracts.SignedRead{Nonce: nonce}, GrantDigest: grantverify.GrantDigest(grant)}
	ctx, cancel := context.WithTimeout(ctx, authorityCallTimeout)
	defer cancel()
	resp, err := ha.Admin(ctx, &providerv1.AdminRequest{TargetHostId: o.HostID, AnswerNonce: nonce, Grant: grant,
		AuthorityRecord: record})
	if err != nil {
		read.Answer = answerFromStatus(err)
		return read, c.mapGRPCError("admin", err)
	}
	read.Answer = answerFromField(resp.GetHostAnswer())
	return read, nil
}

// TimeSync implements contracts.HostTimeSyncer: it mints a time
// synchronisation grant over exactly what o names, issued at the manager's
// clock now, and delivers it.
func (c *Client) TimeSync(ctx context.Context, o contracts.TimeSyncOrder) (contracts.AuthorityRead, error) {
	ha, err := c.authorityClient("time sync")
	if err != nil {
		return contracts.AuthorityRead{}, err
	}
	nonce, err := drawAnswerNonce()
	if err != nil {
		return contracts.AuthorityRead{}, err
	}
	grant, err := operation.MintTimeSyncGrant(ctx, c.opSigner, operation.TimeSyncMintRequest{ProviderUID: o.ProviderUID,
		HostID: o.HostID, EnrolmentID: o.EnrolmentID, Epoch: operation.Epoch{Counter: o.Epoch.Counter, Holder: o.Epoch.Holder},
		ChallengeNonce: o.ChallengeNonce, IssuedAt: time.Now()})
	if err != nil {
		return contracts.AuthorityRead{}, fmt.Errorf("time sync: %w", err)
	}
	read := contracts.AuthorityRead{SignedRead: contracts.SignedRead{Nonce: nonce}, GrantDigest: grantverify.GrantDigest(grant)}
	ctx, cancel := context.WithTimeout(ctx, authorityCallTimeout)
	defer cancel()
	resp, err := ha.TimeSync(ctx, &providerv1.TimeSyncRequest{TargetHostId: o.HostID, AnswerNonce: nonce, Grant: grant,
		TimeProofs: o.TimeProofs})
	if err != nil {
		read.Answer = answerFromStatus(err)
		return read, c.mapGRPCError("timeSync", err)
	}
	read.Answer = answerFromField(resp.GetHostAnswer())
	return read, nil
}

// ResetClock implements contracts.HostResetter: it relays the RESET grant o
// carries, minted by the reset custody, with the stored reset record, by
// HostAuthority Admin. It needs the client's host authority path (a client
// in operation-identity mode of a development build).
func (c *Client) ResetClock(ctx context.Context, o contracts.ResetClockOrder) (contracts.AuthorityRead, error) {
	ha, err := c.authorityClient("clock-floor reset")
	if err != nil {
		return contracts.AuthorityRead{}, err
	}
	if o.Grant == nil {
		return contracts.AuthorityRead{}, fmt.Errorf("clock-floor reset: no grant")
	}
	record, _, err := operation.CeremonyRecordOf(o.Record)
	if err != nil {
		return contracts.AuthorityRead{}, fmt.Errorf("clock-floor reset: %w", err)
	}
	nonce, err := drawAnswerNonce()
	if err != nil {
		return contracts.AuthorityRead{}, err
	}
	read := contracts.AuthorityRead{SignedRead: contracts.SignedRead{Nonce: nonce}, GrantDigest: grantverify.GrantDigest(o.Grant)}
	ctx, cancel := context.WithTimeout(ctx, authorityCallTimeout)
	defer cancel()
	resp, err := ha.Admin(ctx, &providerv1.AdminRequest{TargetHostId: o.HostID, AnswerNonce: nonce, Grant: o.Grant,
		AuthorityRecord: record})
	if err != nil {
		read.Answer = answerFromStatus(err)
		return read, c.mapGRPCError("admin", err)
	}
	read.Answer = answerFromField(resp.GetHostAnswer())
	return read, nil
}
