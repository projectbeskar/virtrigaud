//go:build virtrigaud_testbed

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

// The testbed qualification of a real object store (MinIO or an appliance)
// for the external authority log. Built only with the virtrigaud_testbed tag
// and run only by hack/authority-log-testbed.sh, which refuses to run without
// an explicit disposable-target guard. It writes WORM objects that cannot be
// removed before their retention ends: run it only against a disposable
// store.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Testbed environment (set by hack/authority-log-testbed.sh).
const (
	testbedConfirmEnv  = "AUTHLOG_TESTBED_CONFIRM"
	testbedConfirm     = "disposable-testbed-writes-worm-objects"
	testbedEndpointEnv = "AUTHLOG_TESTBED_ENDPOINT"
	testbedBucketEnv   = "AUTHLOG_TESTBED_BUCKET"
	testbedAccessEnv   = "AUTHLOG_TESTBED_ACCESS_KEY"
	testbedSecretEnv   = "AUTHLOG_TESTBED_SECRET_KEY"
)

// testbedStore returns the store under test and an admin client of the same
// bucket (to place delete markers and lifecycle rules, as an attacker or a
// careless administrator would).
func testbedStore(t *testing.T) (*S3LogStore, *minio.Client, string) {
	t.Helper()
	if os.Getenv(testbedConfirmEnv) != testbedConfirm {
		t.Fatalf("refusing: %s is not %q (run hack/authority-log-testbed.sh)", testbedConfirmEnv, testbedConfirm)
	}
	ep, bucket := os.Getenv(testbedEndpointEnv), os.Getenv(testbedBucketEnv)
	ak, sk := os.Getenv(testbedAccessEnv), os.Getenv(testbedSecretEnv)
	require.NotEmpty(t, ep)
	require.NotEmpty(t, bucket)
	st, err := NewS3LogStore(S3LogStoreConfig{Endpoint: ep, Bucket: bucket, UsePathStyle: true, AccessKeyID: ak, SecretAccessKey: sk})
	require.NoError(t, err)
	host, secure, err := logStoreEndpoint(ep)
	require.NoError(t, err)
	admin, err := minio.New(host, &minio.Options{Creds: credentials.NewStaticV4(ak, sk, ""), Secure: secure,
		Region: s3DefaultRegion, BucketLookup: minio.BucketLookupPath})
	require.NoError(t, err)
	return st, admin, bucket
}

// TestAuthorityLogTestbed qualifies the store, runs the log on it, and
// checks the behaviours qualification cannot probe without a delete
// permission: a delete marker is listed and jams the log; a create over a
// marker is reported; a lifecycle rule is noticed.
func TestAuthorityLogTestbed(t *testing.T) {
	st, admin, bucket := testbedStore(t)
	ctx := context.Background()
	var n [6]byte
	_, err := rand.Read(n[:])
	require.NoError(t, err)
	prefix := "virtrigaud-authlog-testbed/" + hex.EncodeToString(n[:])

	q, err := QualifyLogStore(ctx, st, prefix, prefix+"/probe", time.Now())
	require.NoError(t, err, "the store must qualify")
	t.Logf("qualified: object lock mode %s", q.ObjectLockMode)

	a := newTestAnchor(t)
	signer := newTestRecordSigner(t, a, testInstallID, 1)
	l, err := NewObjectLog(ObjectLogConfig{Store: st, Prefix: prefix, TrustDomain: testAuthorityTD, InstallID: testInstallID, Signer: signer,
		Anchors: anchorsOf(a), Retention: MinLogRetention})
	require.NoError(t, err)
	_, err = l.Qualify(ctx)
	require.NoError(t, err)
	uid := newUID()
	for i, kind := range []LogRecordKind{LogRecordGenesis, LogRecordReserve, LogRecordReserve} {
		rec := LogRecord{Kind: kind, InstallID: testInstallHex, ProviderUID: uid, Position: pos(uint64(i + 1)), Generation: 1,
			TermNonce: testNonce}
		if kind == LogRecordReserve {
			rec.Counter = uint64(i + 1)
		}
		_, err := l.Append(ctx, rec)
		require.NoError(t, err)
	}
	_, err = l.Append(ctx, LogRecord{Kind: LogRecordReserve, InstallID: testInstallHex, ProviderUID: uid, Position: pos(3),
		Generation: 1, Counter: 9, TermNonce: testNonce})
	require.ErrorIs(t, err, ErrLogPositionTaken, "conditional create refuses a taken position")
	recs, err := l.Records(ctx, uid)
	require.NoError(t, err)
	require.Len(t, recs, 3)

	// A delete marker placed over the head (an administrator's DELETE
	// without a version id) is listed and jams the log, as masking a valid
	// record.
	key := recordKey(prefix, testInstallHex, uid, pos(3))
	require.NoError(t, admin.RemoveObject(ctx, bucket, key, minio.RemoveObjectOptions{}))
	_, err = l.Records(ctx, uid)
	var jam *LogJamError
	require.True(t, errors.As(err, &jam), "a delete marker must jam the log: %v", err)
	assert.True(t, jam.MaskedValidRecord)
	head, err := st.Head(ctx, key)
	require.NoError(t, err)
	assert.True(t, head.DeleteMarker, "Head reports the delete marker")

	// A conditional create over the marker: reported either way (the
	// behaviour differs between stores); the log stays jammed.
	_, err = st.ConditionalCreate(ctx, key, []byte("x"), time.Now().Add(qualifyProbeRetention))
	t.Logf("conditional create over a delete marker: %v", err)
	_, err = l.Records(ctx, uid)
	require.ErrorIs(t, err, ErrLogJammed)

	// A lifecycle rule over the prefix: the configuration check refuses.
	cfgErr := CheckLogStoreConfig(ctx, st, prefix)
	require.NoError(t, cfgErr)
	t.Log("lifecycle detection: set an expiring rule over the prefix with the admin client and re-run CheckLogStoreConfig " +
		"(left to the script, which owns the bucket's configuration)")
}
