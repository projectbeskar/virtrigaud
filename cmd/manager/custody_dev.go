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
	"flag"
	"fmt"
	"time"

	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/projectbeskar/virtrigaud/internal/controller"
	"github.com/projectbeskar/virtrigaud/internal/operation/custody"
)

// custodyConnectTimeout bounds the wait for the authority signer sidecar at
// startup.
const custodyConnectTimeout = 2 * time.Minute

// custodyCheckTimeout bounds the startup Secret access check.
const custodyCheckTimeout = 30 * time.Second

// registerCustodyFlags registers the custody signer's flags on fs. Only a
// development build has them.
func registerCustodyFlags(fs *flag.FlagSet, f *custody.Flags) {
	fs.StringVar(&f.Socket, custody.SocketFlagName, "",
		"DEVELOPMENT ONLY. Unix socket of the authority signer sidecar (vrtg-authority-signer serve). With it, the "+
			"manager signs operation grants with a one-hour grant key the sidecar certifies, held in memory by the "+
			"leader only and renewed every 30 minutes, instead of the development signer key file. Needs --"+
			custody.KeySecretFlagName+" and --"+custody.IntentKeyFileFlagName+"; cannot be used with --dev-operation-signer-key-file.")
	fs.StringVar(&f.KeySecret, custody.KeySecretFlagName, "",
		"DEVELOPMENT ONLY. <namespace>/<name> of the Secret holding the generation issuer keys, mounted into the "+
			"authority signer sidecar only. The manager refuses to sign while it may get, list or watch that Secret.")
	fs.StringVar(&f.IntentKeyFile, custody.IntentKeyFileFlagName, "",
		"DEVELOPMENT ONLY. File holding the manager's operation-intent MAC key (64 lowercase hexadecimal characters), "+
			"for use with --"+custody.SocketFlagName+".")
}

// loadCustody connects to the authority signer sidecar when its flags are
// set, and returns nil otherwise.
func loadCustody(f custody.Flags) (*custodySetup, error) {
	if !f.Set() {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), custodyConnectTimeout)
	defer cancel()
	s, ref, err := custody.Load(ctx, f, setupLog.WithName("authority-custody"))
	if err != nil {
		return nil, err
	}
	return &custodySetup{signer: s, attach: func(ctx context.Context, restConfig *rest.Config, mgr ctrl.Manager) error {
		// Every request of the check is bounded twice: by the round's call
		// timeout (custody.RoundCallTimeout, the context) and by the REST
		// client's own timeout, so a hung review never leaves the leader
		// signing.
		checkConfig := rest.CopyConfig(restConfig)
		checkConfig.Timeout = custodyCheckTimeout
		direct, err := client.New(checkConfig, client.Options{Scheme: scheme})
		if err != nil {
			return fmt.Errorf("no client for the custody Secret access check: %w", err)
		}
		check := func(ctx context.Context) error {
			return controller.CheckAuthorityCustodySecretAccess(ctx, direct, ref.Namespace, ref.Name)
		}
		checkCtx, checkCancel := context.WithTimeout(ctx, custodyCheckTimeout)
		err = check(checkCtx)
		checkCancel()
		if err != nil {
			return err
		}
		// The check runs again before every round of the grant-key loop;
		// while it fails, the leader drops its grant key and signs nothing.
		s.SetPreflight(check)
		if err := mgr.Add(s); err != nil {
			return fmt.Errorf("add the grant-key loop: %w", err)
		}
		return nil
	}}, nil
}
