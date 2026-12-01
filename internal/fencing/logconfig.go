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
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/projectbeskar/virtrigaud/internal/devgate"
)

// Manager flags of the external authority log (development builds only).
const (
	// DevAuthorityLogBucketFlagName names the log's bucket; setting it
	// configures the log.
	DevAuthorityLogBucketFlagName = "dev-authority-log-s3-bucket"
	// DevAuthorityLogEndpointFlagName is the S3 endpoint URL.
	DevAuthorityLogEndpointFlagName = "dev-authority-log-s3-endpoint"
	// DevAuthorityLogRegionFlagName is the bucket's region.
	DevAuthorityLogRegionFlagName = "dev-authority-log-s3-region"
	// DevAuthorityLogPathStyleFlagName selects path-style addressing.
	DevAuthorityLogPathStyleFlagName = "dev-authority-log-s3-path-style"
	// DevAuthorityLogPrefixFlagName is the key prefix of the install's
	// logs.
	DevAuthorityLogPrefixFlagName = "dev-authority-log-prefix"
	// DevAuthorityLogCredentialsDirFlagName names a directory (a Secret
	// volume) holding static credentials; empty uses the workload's
	// identity.
	DevAuthorityLogCredentialsDirFlagName = "dev-authority-log-credentials-dir" // #nosec G101 -- a flag name, not a credential
	// DevAuthorityLogRetentionFlagName is the retention records are written
	// with.
	DevAuthorityLogRetentionFlagName = "dev-authority-log-retention"
)

// Static credential files in the credentials directory (the keys of the
// Secret mounted there).
const (
	// LogCredentialAccessKeyFile holds the access key id.
	LogCredentialAccessKeyFile = "accessKeyID"
	// LogCredentialSecretKeyFile holds the secret access key.
	LogCredentialSecretKeyFile = "secretAccessKey"
	// DefaultLogPrefix is the default key prefix.
	DefaultLogPrefix = "virtrigaud-authority-log"
	// maxLogCredentialBytes bounds a credential file.
	maxLogCredentialBytes = 4 << 10
)

// LogFlags are the external authority log's manager flags.
type LogFlags struct {
	// Bucket, Endpoint, Region and PathStyle locate the S3 bucket.
	Bucket    string
	Endpoint  string
	Region    string
	PathStyle bool
	// Prefix is the key prefix.
	Prefix string
	// CredentialsDir is the static credentials' directory ("" for the
	// workload identity).
	CredentialsDir string
	// Retention is the records' retention.
	Retention time.Duration
}

// Register registers the flags on fs. devOnly prefixes each usage text.
func (f *LogFlags) Register(fs *flag.FlagSet, devOnly string) {
	fs.StringVar(&f.Bucket, DevAuthorityLogBucketFlagName, "", devOnly+"Bucket of the external authority log, on an "+
		"S3-compatible store with versioning and object lock; setting it configures the log, which the store must "+
		"qualify for before any fencing Provider leaves held mode. Needs --"+DevFencingAuthorityFlagName+".")
	fs.StringVar(&f.Endpoint, DevAuthorityLogEndpointFlagName, "", devOnly+"S3 endpoint URL of the external authority "+
		"log (https://host[:port]; http:// for a development store; empty: AWS). Needs --"+DevAuthorityLogBucketFlagName+".")
	fs.StringVar(&f.Region, DevAuthorityLogRegionFlagName, "", devOnly+"Region of the external authority log's bucket "+
		"(default us-east-1). Needs --"+DevAuthorityLogBucketFlagName+".")
	fs.BoolVar(&f.PathStyle, DevAuthorityLogPathStyleFlagName, false, devOnly+"Use path-style addressing for the "+
		"external authority log's store (most stores other than AWS). Needs --"+DevAuthorityLogBucketFlagName+".")
	fs.StringVar(&f.Prefix, DevAuthorityLogPrefixFlagName, DefaultLogPrefix, devOnly+"Key prefix of the install's "+
		"external authority logs in the bucket. Needs --"+DevAuthorityLogBucketFlagName+".")
	fs.StringVar(&f.CredentialsDir, DevAuthorityLogCredentialsDirFlagName, "", devOnly+"Directory holding static "+
		"credentials for the external authority log's store (files "+LogCredentialAccessKeyFile+" and "+
		LogCredentialSecretKeyFile+", normally a Secret volume mounted into the manager only); empty uses the "+
		"workload's identity. Static credentials are a development convenience. Needs --"+DevAuthorityLogBucketFlagName+".")
	fs.DurationVar(&f.Retention, DevAuthorityLogRetentionFlagName, DefaultLogRetention, devOnly+"COMPLIANCE retention "+
		"each external authority log record is written with (at least "+MinLogRetention.String()+"). Needs --"+
		DevAuthorityLogBucketFlagName+".")
}

// Configured reports whether the flags configure a log.
func (f LogFlags) Configured() bool { return f.Bucket != "" }

// CheckLogFlags refuses log flags fencing cannot run with: any log flag in a
// build without the development gate or without the fencing authority, a log
// flag without the bucket, a prefix that is empty or starts or ends with a
// slash, and a retention below MinLogRetention.
func CheckLogFlags(fencingEnabled bool, f LogFlags) error {
	others := f.Endpoint != "" || f.Region != "" || f.PathStyle || f.CredentialsDir != "" ||
		(f.Prefix != "" && f.Prefix != DefaultLogPrefix) || (f.Retention != 0 && f.Retention != DefaultLogRetention)
	if !f.Configured() && !others {
		return nil
	}
	if !devgate.Compiled {
		return fmt.Errorf("--%s: %w", DevAuthorityLogBucketFlagName, devgate.ErrNotCompiled)
	}
	if !f.Configured() {
		return fmt.Errorf("the external authority log flags need --%s", DevAuthorityLogBucketFlagName)
	}
	if !fencingEnabled {
		return fmt.Errorf("--%s needs --%s", DevAuthorityLogBucketFlagName, DevFencingAuthorityFlagName)
	}
	if f.Prefix == "" || strings.HasPrefix(f.Prefix, "/") || strings.HasSuffix(f.Prefix, "/") {
		return fmt.Errorf("--%s must be non-empty, without a leading or trailing slash", DevAuthorityLogPrefixFlagName)
	}
	if f.Retention < MinLogRetention {
		return fmt.Errorf("--%s %s is below the minimum %s", DevAuthorityLogRetentionFlagName, f.Retention, MinLogRetention)
	}
	if _, _, err := logStoreEndpoint(f.Endpoint); err != nil {
		return fmt.Errorf("--%s: %w", DevAuthorityLogEndpointFlagName, err)
	}
	return nil
}

// ReadLogCredentials reads the static credentials in dir. Neither the
// values nor the files' content ever appear in an error.
func ReadLogCredentials(dir string) (accessKeyID, secretAccessKey string, err error) {
	read := func(name string) (string, error) {
		p := filepath.Join(dir, name)
		fi, err := os.Stat(p)
		if err != nil {
			return "", fmt.Errorf("read the external authority log credential %s: %w", name, errors.Unwrap(err))
		}
		if fi.Size() > maxLogCredentialBytes {
			return "", fmt.Errorf("the external authority log credential %s is too large", name)
		}
		raw, err := os.ReadFile(p) // #nosec G304 -- a file of the operator-chosen credentials directory
		if err != nil {
			return "", fmt.Errorf("read the external authority log credential %s", name)
		}
		v := strings.TrimSpace(string(raw))
		if v == "" {
			return "", fmt.Errorf("the external authority log credential %s is empty", name)
		}
		return v, nil
	}
	if accessKeyID, err = read(LogCredentialAccessKeyFile); err != nil {
		return "", "", err
	}
	if secretAccessKey, err = read(LogCredentialSecretKeyFile); err != nil {
		return "", "", err
	}
	return accessKeyID, secretAccessKey, nil
}
