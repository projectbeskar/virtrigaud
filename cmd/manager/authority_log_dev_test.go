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

package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/projectbeskar/virtrigaud/internal/fencing"
	"github.com/projectbeskar/virtrigaud/internal/operation"
	"github.com/projectbeskar/virtrigaud/internal/storage/s3lockfake"
)

// The manager builds the external authority log from its flags on the
// development signer: static credentials from the Secret's files, records
// signed by the signer's generation issuer, and a qualified store; a store
// that does not qualify is still built, and leaves every Provider held.
func TestNewAuthorityLog(t *testing.T) {
	ctx := context.Background()
	log, static, err := newAuthorityLog(ctx, fencing.LogFlags{}, nil)
	require.NoError(t, err)
	assert.Nil(t, log, "no bucket, no log")
	assert.False(t, static)

	srv := s3lockfake.New("authority")
	t.Cleanup(srv.Close)
	key, err := operation.GenerateDevSignerKey()
	require.NoError(t, err)
	kf := filepath.Join(t.TempDir(), "signer.pem")
	require.NoError(t, os.WriteFile(kf, key, 0o600))
	signer, err := operation.LoadSigner(kf)
	require.NoError(t, err)
	creds := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(creds, fencing.LogCredentialAccessKeyFile), []byte("id"), 0o400))
	require.NoError(t, os.WriteFile(filepath.Join(creds, fencing.LogCredentialSecretKeyFile), []byte("secret"), 0o400))
	flags := fencing.LogFlags{Bucket: "authority", Endpoint: srv.Endpoint(), PathStyle: true, Prefix: "p",
		CredentialsDir: creds, Retention: fencing.DefaultLogRetention}

	log, static, err = newAuthorityLog(ctx, flags, signer)
	require.NoError(t, err)
	require.NotNil(t, log)
	assert.True(t, static)
	assert.Equal(t, fencing.LogRetentionCompliance, log.ObjectLockMode(), "qualified at start")
	recs, err := log.Records(ctx, "provider-uid")
	require.NoError(t, err)
	assert.Empty(t, recs)
	g, err := log.Append(ctx, fencing.LogRecord{Kind: fencing.LogRecordGenesis, InstallID: hexOf(signer.InstallID()),
		ProviderUID: "provider-uid", Position: fencing.LogPosition{Incarnation: 1, Seq: 1}, Generation: 1,
		TermNonce: "00112233445566778899aabbccddeeff"})
	require.NoError(t, err, "the development signer signs records")
	recs, err = log.Records(ctx, "provider-uid")
	require.NoError(t, err)
	require.Len(t, recs, 1)
	assert.Equal(t, g.Digest, recs[0].Digest)

	// A store that does not qualify: built, not qualified.
	srv.SetVersioning("Suspended")
	log, _, err = newAuthorityLog(ctx, flags, signer)
	require.NoError(t, err)
	assert.Empty(t, log.ObjectLockMode())
	_, err = log.Records(ctx, "provider-uid")
	require.ErrorIs(t, err, fencing.ErrLogUnconfigured)

	// Missing credentials stop the manager.
	bad := flags
	bad.CredentialsDir = t.TempDir()
	_, _, err = newAuthorityLog(ctx, bad, signer)
	require.Error(t, err)
}

// hexOf is b in lower-case hex.
func hexOf(b []byte) string {
	const digits = "0123456789abcdef"
	out := make([]byte, 0, 2*len(b))
	for _, c := range b {
		out = append(out, digits[c>>4], digits[c&15])
	}
	return string(out)
}
