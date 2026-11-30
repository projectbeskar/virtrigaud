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
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"github.com/minio/minio-go/v7/pkg/lifecycle"

	"github.com/projectbeskar/virtrigaud/internal/storage"
)

// maxLogObjectBytes bounds an authority log object read (a checkpoint with
// 10,000 revoked enrolments is about 200 KB).
const maxLogObjectBytes = 4 << 20

// The workload identity's environment: a projected web identity token and
// the role to assume with it.
const (
	envWebIdentityTokenFile = "AWS_WEB_IDENTITY_TOKEN_FILE" // #nosec G101 -- an environment variable name, not a credential
	envRoleARN              = "AWS_ROLE_ARN"
)

// logStoreMaxRetries bounds minio-go's retries of one request: an
// evaluation must not wait out a long backoff on an unavailable store (it
// holds the Provider and tries again later).
const logStoreMaxRetries = 2

// S3 error codes the store classifies.
const (
	s3CodePreconditionFailed     = "PreconditionFailed"
	s3CodeNoSuchKey              = "NoSuchKey"
	s3CodeNoSuchVersion          = "NoSuchVersion"
	s3CodeNoSuchLifecycle        = "NoSuchLifecycleConfiguration"
	s3CodeNoObjectLockConfig     = "ObjectLockConfigurationNotFoundError"
	s3CodeNoObjectLockConfigured = "NoSuchObjectLockConfiguration"
	s3HeaderLockMode             = "X-Amz-Object-Lock-Mode"
	s3HeaderRetainUntil          = "X-Amz-Object-Lock-Retain-Until-Date"
	s3VersioningEnabled          = "Enabled"
	s3DefaultRegion              = "us-east-1"
	unnamedLifecycleRule         = "<unnamed>"
)

// S3LogStoreConfig configures an S3LogStore.
type S3LogStoreConfig struct {
	// Endpoint is the S3 endpoint URL: "https://host[:port]" or, for a
	// development store, "http://host[:port]"; a bare host[:port] is
	// TLS; empty is AWS's default endpoint.
	Endpoint string
	// Bucket is the bucket.
	Bucket string
	// Region is the bucket's region (default us-east-1).
	Region string
	// UsePathStyle selects path-style addressing (most non-AWS stores).
	UsePathStyle bool
	// AccessKeyID and SecretAccessKey are static credentials (development
	// builds only). Both empty: the workload's identity, through a web
	// identity token (AWS_WEB_IDENTITY_TOKEN_FILE and AWS_ROLE_ARN); the
	// node's instance role is never used.
	AccessKeyID     string
	SecretAccessKey string
	// Transport is the HTTP transport (nil: the default).
	Transport http.RoundTripper
}

// S3LogStore is the authority log's store on an S3-compatible object store
// with versioning and object lock. Its errors never name the endpoint, the
// bucket or a key prefix: the texts that could are redacted.
type S3LogStore struct {
	client    *minio.Client
	bucket    string
	redaction []string
}

var _ LogStore = (*S3LogStore)(nil)

// NewS3LogStore returns an S3LogStore for cfg. redact names further texts
// (the log's key prefix) that its errors must never show.
func NewS3LogStore(cfg S3LogStoreConfig, redact ...string) (*S3LogStore, error) {
	if cfg.Bucket == "" {
		return nil, errors.New("authority log store: a bucket is required")
	}
	if (cfg.AccessKeyID == "") != (cfg.SecretAccessKey == "") {
		return nil, errors.New("authority log store: static credentials need both an access key id and a secret access key")
	}
	host, secure, err := logStoreEndpoint(cfg.Endpoint)
	if err != nil {
		return nil, err
	}
	region := cfg.Region
	if region == "" {
		region = s3DefaultRegion
	}
	var creds *credentials.Credentials
	switch {
	case cfg.AccessKeyID != "":
		creds = credentials.NewStaticV4(cfg.AccessKeyID, cfg.SecretAccessKey, "")
	case (os.Getenv(envWebIdentityTokenFile) == "" || os.Getenv(envRoleARN) == "") && !mutationOff(guardLogNoInstanceRole):
		// Without a web identity token the IAM chain would fall back to
		// the node's instance role (IMDS), which every pod on the node
		// shares: refused.
		return nil, fmt.Errorf("authority log store: the workload identity needs a web identity token (%s and %s); "+
			"the node's instance role is never used", envWebIdentityTokenFile, envRoleARN)
	default:
		creds = credentials.NewIAM("")
	}
	lookup := minio.BucketLookupDNS
	if cfg.UsePathStyle {
		lookup = minio.BucketLookupPath
	}
	redaction := append(storage.S3EndpointLocations(cfg.Endpoint), cfg.Bucket)
	redaction = append(redaction, redact...)
	client, err := minio.New(host, &minio.Options{
		Creds: creds, Secure: secure, Region: region, BucketLookup: lookup, Transport: cfg.Transport,
		MaxRetries: logStoreMaxRetries,
	})
	if err != nil {
		return nil, fmt.Errorf("authority log store: build the client: %w", storage.RedactError(err, redaction...))
	}
	return &S3LogStore{client: client, bucket: cfg.Bucket, redaction: redaction}, nil
}

// logStoreEndpoint splits an endpoint into the host[:port] minio-go wants
// and whether it is TLS. Its errors never quote the endpoint.
func logStoreEndpoint(endpoint string) (string, bool, error) {
	if endpoint == "" {
		return "s3.amazonaws.com", true, nil
	}
	if !strings.Contains(endpoint, "://") {
		return endpoint, true, nil
	}
	u, err := url.Parse(endpoint)
	if err != nil || u.Host == "" || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.User != nil {
		return "", false, errors.New("authority log store: the endpoint is not a plain http or https URL")
	}
	switch u.Scheme {
	case "http":
		return u.Host, false, nil
	case "https":
		return u.Host, true, nil
	default:
		return "", false, errors.New("authority log store: the endpoint scheme is neither http nor https")
	}
}

// fail wraps a store error: redacted, classified as unavailable.
func (s *S3LogStore) fail(what string, err error) error {
	return fmt.Errorf("authority log store: %s: %w: %w", what, ErrLogUnavailable, storage.RedactError(err, s.redaction...))
}

// s3Code is err's S3 error code ("" when it is not an S3 error response).
func s3Code(err error) string {
	return minio.ToErrorResponse(err).Code
}

// Head implements LogStore.
func (s *S3LogStore) Head(ctx context.Context, key string) (LogObject, error) {
	info, err := s.client.StatObject(ctx, s.bucket, key, minio.StatObjectOptions{})
	if err != nil {
		if info.IsDeleteMarker {
			return LogObject{Key: key, VersionID: info.VersionID, IsLatest: true, DeleteMarker: true}, nil
		}
		if code := s3Code(err); code != s3CodeNoSuchKey && code != s3CodeNoSuchVersion &&
			minio.ToErrorResponse(err).StatusCode != http.StatusNotFound {
			return LogObject{}, s.fail("head", err)
		}
		// minio-go does not report the delete-marker header of a 404
		// answer: a key whose current version is a delete marker is told
		// apart from an absent key by listing its versions.
		vs, lerr := s.ListVersions(ctx, key, "")
		if lerr != nil {
			return LogObject{}, lerr
		}
		for _, v := range vs {
			if v.Key == key && v.IsLatest && v.DeleteMarker {
				return v, nil
			}
		}
		return LogObject{}, ErrLogObjectAbsent
	}
	obj := objectFromInfo(key, info)
	obj.IsLatest = true
	return obj, nil
}

// objectFromInfo converts minio-go's object info (retention from the
// object-lock headers, when the store sent them).
func objectFromInfo(key string, info minio.ObjectInfo) LogObject {
	obj := LogObject{Key: key, VersionID: info.VersionID, LastModified: info.LastModified, IsLatest: info.IsLatest,
		DeleteMarker: info.IsDeleteMarker}
	if info.Metadata != nil {
		obj.Mode = info.Metadata.Get(s3HeaderLockMode)
		if t, err := time.Parse(time.RFC3339, info.Metadata.Get(s3HeaderRetainUntil)); err == nil {
			obj.RetainUntil = t
		}
	}
	return obj
}

// Get implements LogStore.
func (s *S3LogStore) Get(ctx context.Context, key, versionID string) ([]byte, LogObject, error) {
	o, err := s.client.GetObject(ctx, s.bucket, key, minio.GetObjectOptions{VersionID: versionID})
	if err != nil {
		return nil, LogObject{}, s.fail("get", err)
	}
	defer func() { _ = o.Close() }()
	info, err := o.Stat()
	if err != nil {
		// A delete marker answers 405 (named version) or 404, often
		// without a body (and so without an S3 code).
		switch minio.ToErrorResponse(err).StatusCode {
		case http.StatusNotFound, http.StatusMethodNotAllowed:
			return nil, LogObject{}, ErrLogObjectAbsent
		}
		return nil, LogObject{}, s.fail("get", err)
	}
	body, err := io.ReadAll(io.LimitReader(o, maxLogObjectBytes+1))
	if err != nil {
		return nil, LogObject{}, s.fail("read", err)
	}
	if len(body) > maxLogObjectBytes {
		return nil, LogObject{}, fmt.Errorf("authority log store: an object exceeds %d bytes: %w", maxLogObjectBytes, ErrLogJammed)
	}
	obj := objectFromInfo(key, info)
	if obj.Mode == "" {
		// The store did not report the retention with the object: ask.
		mode, until, rerr := s.client.GetObjectRetention(ctx, s.bucket, key, info.VersionID)
		switch {
		case rerr == nil && mode != nil && until != nil:
			obj.Mode, obj.RetainUntil = string(*mode), *until
		case rerr != nil && s3Code(rerr) != s3CodeNoObjectLockConfigured:
			return nil, LogObject{}, s.fail("read the retention", rerr)
		}
	}
	return body, obj, nil
}

// ConditionalCreate implements LogStore.
func (s *S3LogStore) ConditionalCreate(ctx context.Context, key string, body []byte, retainUntil time.Time) (LogObject, error) {
	opts := minio.PutObjectOptions{
		ContentType:     "application/octet-stream",
		Mode:            minio.Compliance,
		RetainUntilDate: retainUntil.UTC().Truncate(time.Second),
		// Object-lock writes need an integrity checksum; the body is sent
		// in one request (no streaming signature), over TLS in production.
		SendContentMd5:       true,
		DisableContentSha256: true,
		DisableMultipart:     true,
	}
	opts.SetMatchETagExcept("*")
	info, err := s.client.PutObject(ctx, s.bucket, key, bytes.NewReader(body), int64(len(body)), opts)
	if err != nil {
		if s3Code(err) == s3CodePreconditionFailed {
			return LogObject{}, ErrLogObjectExists
		}
		return LogObject{}, s.fail("conditional create", err)
	}
	return LogObject{Key: key, VersionID: info.VersionID, IsLatest: true, LastModified: info.LastModified,
		Mode: LogRetentionCompliance, RetainUntil: opts.RetainUntilDate}, nil
}

// ListVersions implements LogStore.
func (s *S3LogStore) ListVersions(ctx context.Context, prefix, startAfter string) ([]LogObject, error) {
	var out []LogObject
	for info := range s.client.ListObjects(ctx, s.bucket, minio.ListObjectsOptions{
		Prefix: prefix, StartAfter: startAfter, Recursive: true, WithVersions: true,
	}) {
		if info.Err != nil {
			return nil, s.fail("list versions", info.Err)
		}
		out = append(out, LogObject{Key: info.Key, VersionID: info.VersionID, IsLatest: info.IsLatest,
			DeleteMarker: info.IsDeleteMarker, LastModified: info.LastModified})
	}
	return out, nil
}

// ExtendRetention implements LogStore.
func (s *S3LogStore) ExtendRetention(ctx context.Context, key, versionID string, retainUntil time.Time) error {
	mode, until, err := s.client.GetObjectRetention(ctx, s.bucket, key, versionID)
	if err != nil && s3Code(err) != s3CodeNoObjectLockConfigured {
		return s.fail("read the retention", err)
	}
	if mode != nil && string(*mode) != LogRetentionCompliance {
		return fmt.Errorf("authority log store: a version is not under COMPLIANCE retention: %w", ErrLogUnconfigured)
	}
	retainUntil = retainUntil.UTC().Truncate(time.Second)
	if until != nil && retainUntil.Before(*until) && !mutationOff(guardLogExtendOnly) {
		return ErrLogRetentionShortening
	}
	return s.putRetention(ctx, key, versionID, retainUntil)
}

// putRetention asks for COMPLIANCE retention until retainUntil, with no
// governance bypass.
func (s *S3LogStore) putRetention(ctx context.Context, key, versionID string, retainUntil time.Time) error {
	m := minio.Compliance
	if err := s.client.PutObjectRetention(ctx, s.bucket, key, minio.PutObjectRetentionOptions{
		Mode: &m, RetainUntilDate: &retainUntil, VersionID: versionID,
	}); err != nil {
		return s.fail("set the retention", err)
	}
	return nil
}

// shortenRetention implements logRetentionProber.
func (s *S3LogStore) shortenRetention(ctx context.Context, key, versionID string, retainUntil time.Time) error {
	return s.putRetention(ctx, key, versionID, retainUntil.UTC().Truncate(time.Second))
}

// LockStatus implements LogStore.
func (s *S3LogStore) LockStatus(ctx context.Context) (LogLockStatus, error) {
	var st LogLockStatus
	enabled, mode, _, _, err := s.client.GetObjectLockConfig(ctx, s.bucket)
	switch {
	case err == nil:
		st.ObjectLockEnabled = enabled == "Enabled"
		if mode != nil {
			st.DefaultMode = string(*mode)
		}
	case s3Code(err) == s3CodeNoObjectLockConfig:
	default:
		return st, s.fail("read the object-lock configuration", err)
	}
	v, err := s.client.GetBucketVersioning(ctx, s.bucket)
	if err != nil {
		return st, s.fail("read the versioning configuration", err)
	}
	st.Versioning = v.Status
	return st, nil
}

// LifecycleStatus implements LogStore.
func (s *S3LogStore) LifecycleStatus(ctx context.Context, prefix string) (LogLifecycleStatus, error) {
	cfg, err := s.client.GetBucketLifecycle(ctx, s.bucket)
	if err != nil {
		if s3Code(err) == s3CodeNoSuchLifecycle {
			return LogLifecycleStatus{}, nil
		}
		return LogLifecycleStatus{}, s.fail("read the lifecycle configuration", err)
	}
	var st LogLifecycleStatus
	for _, r := range cfg.Rules {
		if lifecycleRuleCovers(r, prefix) && lifecycleRuleRemoves(r) {
			id := r.ID
			if id == "" {
				id = unnamedLifecycleRule
			}
			st.ExpiringRules = append(st.ExpiringRules, id)
		}
	}
	return st, nil
}

// lifecycleRuleCovers reports whether enabled rule r can match a key under
// prefix. A rule filtered by tags or sizes is taken to match (the log cannot
// tell), and so is a rule whose prefix is a prefix of the log's or the
// reverse.
func lifecycleRuleCovers(r lifecycle.Rule, prefix string) bool {
	if !strings.EqualFold(r.Status, "Enabled") {
		return false
	}
	rp := r.Prefix
	switch {
	case r.RuleFilter.Prefix != "":
		rp = r.RuleFilter.Prefix
	case r.RuleFilter.And.Prefix != "":
		rp = r.RuleFilter.And.Prefix
	}
	return strings.HasPrefix(prefix, rp) || strings.HasPrefix(rp, prefix)
}

// lifecycleRuleRemoves reports whether r expires, transitions or removes
// anything (an action other than aborting incomplete multipart uploads).
func lifecycleRuleRemoves(r lifecycle.Rule) bool {
	return !r.Expiration.IsNull() || r.NoncurrentVersionExpiration.NoncurrentDays != 0 ||
		r.NoncurrentVersionExpiration.NewerNoncurrentVersions != 0 || !r.DelMarkerExpiration.IsNull() ||
		!r.AllVersionsExpiration.IsNull() || !r.Transition.IsNull() || !r.NoncurrentVersionTransition.IsStorageClassEmpty()
}
