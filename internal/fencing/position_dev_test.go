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

package fencing

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/projectbeskar/virtrigaud/internal/operation"
)

// A host position beyond the head, proved by an activation grant this
// authority signed, holds the Provider while the head is below it (guard
// fencing-host-position-hold); a bare claim or a grant of another host or
// anchor only quarantines the host and holds nothing.
func TestAuthority_ReportHostPosition(t *testing.T) {
	cs, ns := testClient(t)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	signer, err := operation.NewDevSigner(key, testInstallID, time.Now)
	require.NoError(t, err)
	log := &DirLog{Dir: t.TempDir()}
	l := newTestLock(t, cs, ns, "a")
	becomeLeader(t, l)
	a, err := NewAuthority(Config{Client: cs, Lock: l, InstallID: testInstallID, Log: log,
		PolicyCheck: func(context.Context) error { return nil }, GrantAnchors: []*x509.Certificate{signer.Anchor()}})
	require.NoError(t, err)
	uid, other := newUID(), newUID()
	st := a.Evaluate(context.Background(), uid)
	require.False(t, st.Held, st.Message)
	requireEpoch(t, a, other)
	head := st.LogHead

	grant := func(provider, host string, seq uint64) []byte {
		g, err := operation.MintActivateGrant(context.Background(), signer, operation.ActivateMintRequest{ProviderUID: provider,
			HostID: host, EnrolmentID: bytes.Repeat([]byte{1}, 16), Epoch: operation.Epoch{Counter: 9, Holder: bytes.Repeat([]byte{2}, 16)},
			EALSeq: seq, AttestationID: bytes.Repeat([]byte{3}, 16), IssuedAt: time.Now()})
		require.NoError(t, err)
		raw, err := proto.Marshal(g)
		require.NoError(t, err)
		return raw
	}
	ahead := LogPosition{Incarnation: head.Incarnation, Seq: head.Seq + 5}
	assert.Equal(t, HostPositionConsistent, a.ReportHostPosition(uid, "h1", head, head, grant(uid, "h1", head.Seq)))
	assert.Equal(t, HostPositionQuarantineHost, a.ReportHostPosition(uid, "h1", head, ahead, nil), "a bare claim")
	assert.Equal(t, HostPositionQuarantineHost, a.ReportHostPosition(uid, "h1", head, ahead, grant(uid, "h2", ahead.Seq)),
		"another host's grant")
	assert.Equal(t, HostPositionQuarantineHost, a.ReportHostPosition(uid, "h1", head, ahead, grant(uid, "h1", ahead.Seq+1)),
		"a grant naming another position")
	requireEpoch(t, a, uid)

	assert.Equal(t, HostPositionHoldProvider, a.ReportHostPosition(uid, "h1", head, ahead, grant(uid, "h1", ahead.Seq)))
	requireHeld(t, a, uid, HeldLogBehindHostPosition)
	requireEpoch(t, a, other)
}
