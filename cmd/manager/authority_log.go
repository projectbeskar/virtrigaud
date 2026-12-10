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
	"crypto/x509"
	"errors"
	"fmt"
	"time"

	"github.com/projectbeskar/virtrigaud/internal/fencing"
	"github.com/projectbeskar/virtrigaud/internal/operation"
)

// authorityLogQualifyTimeout bounds the qualification at start (a store that
// does not answer leaves every fencing Provider held, and the log qualifies
// again on later evaluations).
const authorityLogQualifyTimeout = 30 * time.Second

// anchorSource is a signer that names its authority anchor (the development
// signer and the custody signer).
type anchorSource interface {
	Anchor() *x509.Certificate
}

// trustDomainSource is a signer that names its authority's trust domain.
type trustDomainSource interface {
	TrustDomain() string
}

// newAuthorityLog builds the external authority log from flags (development
// builds only; nil without a bucket): the S3 store with the configured or
// the workload's credentials, records signed by signer's generation issuer
// in its record role, verified to signer's anchor. It runs the qualification
// once; a store that does not qualify is still returned (every fencing
// Provider stays held, eal_unconfigured, until it does). Neither the
// credentials, the endpoint, the bucket nor the prefix is logged.
func newAuthorityLog(ctx context.Context, flags fencing.LogFlags, signer operation.Signer) (*fencing.ObjectLog, bool, error) {
	if !flags.Configured() {
		return nil, false, nil
	}
	recSigner, ok := signer.(operation.AuthorityRecordSigner)
	if !ok {
		return nil, false, errors.New("the operation signer cannot sign authority log records")
	}
	anchors, ok := signer.(anchorSource)
	if !ok || anchors.Anchor() == nil {
		return nil, false, errors.New("the operation signer names no authority anchor")
	}
	td, ok := signer.(trustDomainSource)
	if !ok || td.TrustDomain() == "" {
		return nil, false, errors.New("the operation signer names no authority trust domain")
	}
	cfg := fencing.S3LogStoreConfig{Endpoint: flags.Endpoint, Bucket: flags.Bucket, Region: flags.Region,
		UsePathStyle: flags.PathStyle}
	static := flags.CredentialsDir != ""
	if static {
		id, secret, err := fencing.ReadLogCredentials(flags.CredentialsDir)
		if err != nil {
			return nil, false, err
		}
		cfg.AccessKeyID, cfg.SecretAccessKey = id, secret
	}
	store, err := fencing.NewS3LogStore(cfg, flags.Prefix)
	if err != nil {
		return nil, false, err
	}
	log, err := fencing.NewObjectLog(fencing.ObjectLogConfig{
		Store: store, Prefix: flags.Prefix, InstallID: recSigner.InstallID(), TrustDomain: td.TrustDomain(), Signer: recSigner,
		Anchors: []*x509.Certificate{anchors.Anchor()}, Retention: flags.Retention, StaticCredentials: static,
	})
	if err != nil {
		return nil, false, fmt.Errorf("build the external authority log: %w", err)
	}
	qctx, cancel := context.WithTimeout(ctx, authorityLogQualifyTimeout)
	defer cancel()
	if _, err := log.Qualify(qctx); err != nil {
		setupLog.Error(err, "the external authority log's store does not qualify; every fencing Provider stays held")
	}
	return log, static, nil
}
