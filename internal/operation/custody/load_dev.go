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

package custody

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/go-logr/logr"

	"github.com/projectbeskar/virtrigaud/internal/operation"
)

// intentKeyLen is the length of the operation-intent MAC key.
const intentKeyLen = 32

// connectRetry is the interval at which Load retries a sidecar that is not
// answering yet (the containers of a pod start in any order).
const connectRetry = 2 * time.Second

// errFlags is wrapped by every flag refusal.
var errFlags = errors.New("authority custody flags")

// Load builds the custody signer from f, or returns nil when no flag is set.
// All three flags are required together. It reads the intent key file and
// connects to the sidecar, retrying until ctx is done (bound it with a
// timeout). It returns the key Secret the manager must not be able to read.
func Load(ctx context.Context, f Flags, log logr.Logger) (*Signer, SecretRef, error) {
	if !f.Set() {
		return nil, SecretRef{}, nil
	}
	if f.Socket == "" || f.KeySecret == "" || f.IntentKeyFile == "" {
		return nil, SecretRef{}, fmt.Errorf("%w: --%s, --%s and --%s are required together", errFlags,
			SocketFlagName, KeySecretFlagName, IntentKeyFileFlagName)
	}
	ref, err := ParseSecretRef(f.KeySecret)
	if err != nil {
		return nil, SecretRef{}, fmt.Errorf("%w: --%s: %w", errFlags, KeySecretFlagName, err)
	}
	key, err := ReadIntentKeyFile(f.IntentKeyFile)
	if err != nil {
		return nil, SecretRef{}, fmt.Errorf("%w: --%s: %w", errFlags, IntentKeyFileFlagName, err)
	}
	auth, err := operation.NewIntentAuthenticator(key)
	if err != nil {
		return nil, SecretRef{}, fmt.Errorf("%w: --%s: %w", errFlags, IntentKeyFileFlagName, err)
	}
	client := NewClient(f.Socket)
	for {
		s, err := NewSigner(ctx, SignerConfig{Client: client, IntentAuth: auth, Logger: log})
		if err == nil {
			return s, ref, nil
		}
		log.Info("Waiting for the authority signer", "socket", f.Socket, "reason", err.Error())
		t := time.NewTimer(connectRetry)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil, SecretRef{}, fmt.Errorf("authority signer at %s: %w", f.Socket, err)
		case <-t.C:
		}
	}
}

// SetPreflight sets the check run before every round of the grant-key loop
// (SignerConfig.Preflight). Call it before Start.
func (s *Signer) SetPreflight(f func(context.Context) error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cfg.Preflight = f
}

// ReadIntentKeyFile reads an operation-intent MAC key file: 64 lowercase
// hexadecimal characters, surrounding white space ignored. The file must give
// other users no access and nobody but its owner write access. Errors never
// quote the file.
func ReadIntentKeyFile(path string) ([]byte, error) {
	if runtime.GOOS != "windows" {
		fi, err := os.Stat(path)
		if err != nil {
			return nil, fmt.Errorf("stat the intent key file: %w", err)
		}
		if perm := fi.Mode().Perm(); perm&0o037 != 0 {
			return nil, fmt.Errorf("the intent key file has mode %#o: other users must have no access and the group no write access",
				perm)
		}
	}
	raw, err := os.ReadFile(path) // #nosec G304 -- an administrator-chosen key file
	if err != nil {
		return nil, fmt.Errorf("read the intent key file: %w", err)
	}
	text := strings.TrimSpace(string(raw))
	key, err := hex.DecodeString(text)
	if err != nil || len(key) != intentKeyLen || strings.ToLower(text) != text {
		return nil, fmt.Errorf("the intent key file must hold %d lowercase hexadecimal characters", 2*intentKeyLen)
	}
	return key, nil
}
