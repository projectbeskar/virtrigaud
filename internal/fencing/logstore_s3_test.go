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
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/projectbeskar/virtrigaud/internal/storage/s3lockfake"
)

// Names the store tests use; none may appear in an error text.
const (
	testLogBucket = "authority-log-bucket-7f3a"
	testLogPrefix = "tenant-prefix-91c2/authority"
)

// newFakeLogStore returns a qualifying fake bucket and an S3LogStore on it.
func newFakeLogStore(t *testing.T) (*s3lockfake.Server, *S3LogStore) {
	t.Helper()
	srv := s3lockfake.New(testLogBucket)
	t.Cleanup(srv.Close)
	st, err := NewS3LogStore(S3LogStoreConfig{
		Endpoint: srv.Endpoint(), Bucket: testLogBucket, UsePathStyle: true,
		AccessKeyID: "test-access-key", SecretAccessKey: "test-secret-key",
	}, testLogPrefix)
	require.NoError(t, err)
	return srv, st
}

// The S3 store keeps the contract on a qualifying bucket: conditional create
// refuses a taken key, reads report retention, listings show every version
// and delete marker, retention only extends, and the configuration reads.
func TestS3LogStore_Contract(t *testing.T) {
	srv, st := newFakeLogStore(t)
	ctx := context.Background()
	key := testLogPrefix + "/k1"
	until := srv.Now().Add(48 * time.Hour).Truncate(time.Second)

	created, err := st.ConditionalCreate(ctx, key, []byte("one"), until)
	require.NoError(t, err)
	require.NotEmpty(t, created.VersionID)
	_, err = st.ConditionalCreate(ctx, key, []byte("two"), until)
	require.ErrorIs(t, err, ErrLogObjectExists)
	assert.Len(t, srv.Versions(key), 1, "a refused create writes nothing")
	lastPut := srv.Requests()[len(srv.Requests())-1]
	assert.Equal(t, "*", lastPut.Header.Get("If-None-Match"))
	assert.NotEmpty(t, lastPut.Header.Get("Content-Md5"), "object-lock writes carry a checksum")
	assert.Equal(t, LogRetentionCompliance, lastPut.Header.Get("X-Amz-Object-Lock-Mode"))

	head, err := st.Head(ctx, key)
	require.NoError(t, err)
	assert.Equal(t, created.VersionID, head.VersionID)
	body, obj, err := st.Get(ctx, key, "")
	require.NoError(t, err)
	assert.Equal(t, "one", string(body))
	assert.Equal(t, LogRetentionCompliance, obj.Mode)
	assert.True(t, obj.RetainUntil.Equal(until))
	assert.Equal(t, srv.Now(), obj.LastModified.UTC())

	_, err = st.Head(ctx, testLogPrefix+"/absent")
	require.ErrorIs(t, err, ErrLogObjectAbsent)
	_, _, err = st.Get(ctx, testLogPrefix+"/absent", "")
	require.ErrorIs(t, err, ErrLogObjectAbsent)

	// Retention only extends.
	require.NoError(t, st.ExtendRetention(ctx, key, created.VersionID, until.Add(time.Hour)))
	_, obj, err = st.Get(ctx, key, created.VersionID)
	require.NoError(t, err)
	assert.True(t, obj.RetainUntil.Equal(until.Add(time.Hour)))
	err = st.ExtendRetention(ctx, key, created.VersionID, until)
	require.ErrorIs(t, err, ErrLogRetentionShortening, "the client never asks for a shortening (guard fencing-log-extend-only)")

	// A delete marker: Head reports it, Get of the key is absent, the
	// listing shows both versions, and a create over the marker is a
	// second version (the store's choice; the log detects it).
	mid := srv.PutDeleteMarker(key)
	head, err = st.Head(ctx, key)
	require.NoError(t, err)
	assert.True(t, head.DeleteMarker)
	assert.Equal(t, mid, head.VersionID)
	_, _, err = st.Get(ctx, key, "")
	require.ErrorIs(t, err, ErrLogObjectAbsent)
	_, _, err = st.Get(ctx, key, mid)
	require.ErrorIs(t, err, ErrLogObjectAbsent)
	vs, err := st.ListVersions(ctx, testLogPrefix+"/", "")
	require.NoError(t, err)
	require.Len(t, vs, 2)
	assert.True(t, vs[0].DeleteMarker && vs[0].IsLatest)
	assert.Equal(t, created.VersionID, vs[1].VersionID)

	// Listing from a key on, and across pages.
	srv.SetMaxKeys(1)
	for _, k := range []string{"/k2", "/k3"} {
		_, err := st.ConditionalCreate(ctx, testLogPrefix+k, []byte(k), until)
		require.NoError(t, err)
	}
	vs, err = st.ListVersions(ctx, testLogPrefix+"/", key)
	require.NoError(t, err)
	require.Len(t, vs, 2)
	assert.Equal(t, testLogPrefix+"/k2", vs[0].Key)
	assert.Equal(t, testLogPrefix+"/k3", vs[1].Key)

	lock, err := st.LockStatus(ctx)
	require.NoError(t, err)
	assert.Equal(t, LogLockStatus{ObjectLockEnabled: true, Versioning: "Enabled"}, lock)
	lc, err := st.LifecycleStatus(ctx, testLogPrefix)
	require.NoError(t, err)
	assert.Empty(t, lc.ExpiringRules)
}

// Lifecycle rules: only enabled rules that can match the prefix and remove
// something count.
func TestS3LogStore_LifecycleRules(t *testing.T) {
	srv, st := newFakeLogStore(t)
	ctx := context.Background()
	rule := func(id, status, filter, action string) string {
		return `<Rule><ID>` + id + `</ID><Status>` + status + `</Status><Filter>` + filter + `</Filter>` + action + `</Rule>`
	}
	doc := `<LifecycleConfiguration>` +
		rule("other-prefix", "Enabled", "<Prefix>elsewhere/</Prefix>", "<Expiration><Days>1</Days></Expiration>") +
		rule("disabled", "Disabled", "", "<Expiration><Days>1</Days></Expiration>") +
		rule("abort-only", "Enabled", "", "<AbortIncompleteMultipartUpload><DaysAfterInitiation>1</DaysAfterInitiation></AbortIncompleteMultipartUpload>") +
		rule("noncurrent", "Enabled", "<Prefix>tenant-prefix-91c2/</Prefix>", "<NoncurrentVersionExpiration><NoncurrentDays>3</NoncurrentDays></NoncurrentVersionExpiration>") +
		rule("whole-bucket", "Enabled", "", "<Expiration><Days>30</Days></Expiration>") +
		rule("deeper", "Enabled", "<Prefix>"+testLogPrefix+"/x/</Prefix>", "<Transition><Days>5</Days><StorageClass>GLACIER</StorageClass></Transition>") +
		`</LifecycleConfiguration>`
	srv.SetLifecycleXML(doc)
	lc, err := st.LifecycleStatus(ctx, testLogPrefix)
	require.NoError(t, err)
	assert.Equal(t, []string{"noncurrent", "whole-bucket", "deeper"}, lc.ExpiringRules)
}

// Store errors are unavailable, and never name the endpoint, the bucket or
// the prefix.
func TestS3LogStore_ErrorsRedacted(t *testing.T) {
	srv, st := newFakeLogStore(t)
	ctx := context.Background()
	srv.FailWith("", http.StatusInternalServerError)
	_, err := st.ListVersions(ctx, testLogPrefix+"/", "")
	require.ErrorIs(t, err, ErrLogUnavailable)
	_, _, err2 := st.Get(ctx, testLogPrefix+"/k", "")
	require.ErrorIs(t, err2, ErrLogUnavailable)
	srv.Close()
	_, err3 := st.ConditionalCreate(ctx, testLogPrefix+"/k", []byte("x"), time.Now().Add(time.Hour))
	require.ErrorIs(t, err3, ErrLogUnavailable)
	host := strings.TrimPrefix(srv.Endpoint(), "http://")
	for _, e := range []error{err, err2, err3} {
		for _, secret := range []string{testLogBucket, testLogPrefix, host, srv.Endpoint(), "test-secret-key", "test-access-key"} {
			assert.NotContains(t, e.Error(), secret)
		}
	}
}

// A store that misconfigures nothing qualifies, and the probe is written
// under the probe prefix with COMPLIANCE retention.
func TestQualifyLogStore_Passes(t *testing.T) {
	srv, st := newFakeLogStore(t)
	q, err := QualifyLogStore(context.Background(), st, testLogPrefix, testLogPrefix+"/probe", srv.Now())
	require.NoError(t, err)
	assert.Equal(t, LogRetentionCompliance, q.ObjectLockMode)
	keys := srv.Keys()
	require.Len(t, keys, 1)
	assert.True(t, strings.HasPrefix(keys[0], testLogPrefix+"/probe/"))
	vs := srv.Versions(keys[0])
	require.Len(t, vs, 1)
	assert.Equal(t, s3lockfake.ModeCompliance, vs[0].Mode)
}

// Every property the log needs is checked; a store that lacks one does not
// qualify, and the refusal names the property (each guard's test).
func TestQualifyLogStore_RefusesEachMissingProperty(t *testing.T) {
	cases := []struct {
		name   string
		guard  mutationGuard
		break_ func(*s3lockfake.Server)
		want   string
	}{
		{"no object lock", guardQualifyObjectLock, func(s *s3lockfake.Server) { s.SetObjectLock(false, "") }, "object lock is not enabled"},
		{"governance default", guardQualifyNoGovernance, func(s *s3lockfake.Server) { s.SetObjectLock(true, s3lockfake.ModeGovernance) }, "GOVERNANCE"},
		{"versioning suspended", guardQualifyVersioning, func(s *s3lockfake.Server) { s.SetVersioning("Suspended") }, "versioning is not enabled"},
		{"expiring lifecycle", guardQualifyLifecycle, func(s *s3lockfake.Server) {
			s.SetLifecycleXML(`<LifecycleConfiguration><Rule><ID>x</ID><Status>Enabled</Status><Filter></Filter>` +
				`<Expiration><Days>1</Days></Expiration></Rule></LifecycleConfiguration>`)
		}, "lifecycle rule"},
		{"no create-if-absent", guardQualifyCreateIfAbsent, func(s *s3lockfake.Server) { s.IgnoreIfNoneMatch(true) }, "create-if-absent"},
		{"no read-after-write", guardQualifyReadAfterWrite, func(s *s3lockfake.Server) { s.LagNewKeys(time.Minute) }, "read-after-write"},
		{"retention dropped", guardQualifyCompliance, func(s *s3lockfake.Server) { s.IgnoreRetention(true) }, "COMPLIANCE retention was not applied"},
		{"unversioned listing", guardQualifyVersionListing, func(s *s3lockfake.Server) { s.UnversionedListing(true) }, "version listing"},
		{"retention shortened", guardQualifyExtendOnly, func(s *s3lockfake.Server) { s.AllowShortenRetention(true) }, "not extend-only"},
		{"extension lost", guardQualifyExtension, func(s *s3lockfake.Server) { s.IgnoreRetentionUpdates(true) }, "extended retention does not read back"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			srv, st := newFakeLogStore(t)
			c.break_(srv)
			_, err := QualifyLogStore(context.Background(), st, testLogPrefix, testLogPrefix+"/probe", srv.Now())
			require.Error(t, err, "guard %s", c.guard)
			require.ErrorIs(t, err, ErrLogUnconfigured)
			assert.Contains(t, err.Error(), c.want)
		})
	}
}

// An unreachable store is unavailable, not unconfigured.
func TestQualifyLogStore_Unavailable(t *testing.T) {
	srv, st := newFakeLogStore(t)
	srv.FailWith("", http.StatusServiceUnavailable)
	_, err := QualifyLogStore(context.Background(), st, testLogPrefix, testLogPrefix+"/probe", srv.Now())
	require.ErrorIs(t, err, ErrLogUnavailable)
	assert.NotErrorIs(t, err, ErrLogUnconfigured)
}

// Without static credentials the store needs a web identity token; the
// node's instance role (IMDS) is never fallen back to (guard
// fencing-log-no-instance-role).
func TestS3LogStore_WorkloadIdentityOnly(t *testing.T) {
	t.Setenv("AWS_WEB_IDENTITY_TOKEN_FILE", "")
	t.Setenv("AWS_ROLE_ARN", "")
	_, err := NewS3LogStore(S3LogStoreConfig{Endpoint: "https://store.invalid", Bucket: testLogBucket})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "instance role is never used")
	t.Setenv("AWS_WEB_IDENTITY_TOKEN_FILE", t.TempDir()+"/token")
	_, err = NewS3LogStore(S3LogStoreConfig{Endpoint: "https://store.invalid", Bucket: testLogBucket})
	require.Error(t, err, "a token without a role")
	t.Setenv("AWS_ROLE_ARN", "arn:aws:iam::000000000000:role/authority-log")
	_, err = NewS3LogStore(S3LogStoreConfig{Endpoint: "https://store.invalid", Bucket: testLogBucket})
	require.NoError(t, err)
}
