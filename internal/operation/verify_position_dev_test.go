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

package operation

import (
	"context"
	"crypto/x509"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/projectbeskar/virtrigaud/internal/operation/grantverify"
)

// A host's kept activation grant authenticates as evidence of the log
// position it set, at its own issued_at, and only for its own install,
// Provider and host, under the pinned anchor and untampered.
func TestAuthenticatePositionGrant(t *testing.T) {
	ctx := context.Background()
	pki := validPKI(t)
	act, err := MintActivateGrant(ctx, pki, ActivateMintRequest{ProviderUID: testProviderUID, HostID: testHostID,
		EnrolmentID: testEnrolment, Epoch: Epoch{Counter: 9, Holder: bytesOf(0xC9, IDLen)}, EALSeq: 5,
		AttestationID: bytesOf(0xA1, 16), IssuedAt: testEpoch})
	require.NoError(t, err)
	raw, err := proto.Marshal(act)
	require.NoError(t, err)
	anchors := []*x509.Certificate{pki.anchor}
	g, seq, err := grantverify.AuthenticatePositionGrant(raw, anchors, pki.InstallID(), testProviderUID, testHostID)
	require.NoError(t, err, "verified at its own issued_at, whatever the time now")
	assert.Equal(t, pki.AuthorityGeneration(), g)
	assert.Equal(t, uint64(5), seq)

	other := validPKI(t)
	for name, try := range map[string]func() error{
		"another anchor": func() error {
			_, _, err := grantverify.AuthenticatePositionGrant(raw, []*x509.Certificate{other.anchor}, pki.InstallID(), testProviderUID, testHostID)
			return err
		},
		"another host": func() error {
			_, _, err := grantverify.AuthenticatePositionGrant(raw, anchors, pki.InstallID(), testProviderUID, "other-host")
			return err
		},
		"another Provider": func() error {
			_, _, err := grantverify.AuthenticatePositionGrant(raw, anchors, pki.InstallID(), "other-uid", testHostID)
			return err
		},
		"another install": func() error {
			_, _, err := grantverify.AuthenticatePositionGrant(raw, anchors, bytesOf(0x77, IDLen), testProviderUID, testHostID)
			return err
		},
		"tampered": func() error {
			c := append([]byte(nil), raw...)
			c[len(c)-1] ^= 1
			_, _, err := grantverify.AuthenticatePositionGrant(c, anchors, pki.InstallID(), testProviderUID, testHostID)
			return err
		},
		"garbage": func() error {
			_, _, err := grantverify.AuthenticatePositionGrant([]byte("x"), anchors, pki.InstallID(), testProviderUID, testHostID)
			return err
		},
		"no anchors": func() error {
			_, _, err := grantverify.AuthenticatePositionGrant(raw, nil, pki.InstallID(), testProviderUID, testHostID)
			return err
		},
	} {
		assert.Error(t, try(), name)
	}
}
