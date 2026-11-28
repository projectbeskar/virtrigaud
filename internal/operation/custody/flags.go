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
	"fmt"
	"strings"
)

// Manager flags of the custody signer. Only a development build registers
// them, so a release manager started with any of them stops at flag
// parsing.
const (
	// SocketFlagName names the authority signer sidecar's Unix socket.
	SocketFlagName = "dev-authority-custody-socket"
	// KeySecretFlagName names, as <namespace>/<name>, the Secret holding
	// the issuer keys (mounted into the sidecar only). The manager refuses
	// to sign while it may read it.
	KeySecretFlagName = "dev-authority-custody-key-secret" // #nosec G101 -- a flag name, not a credential
	// IntentKeyFileFlagName names the manager's operation-intent MAC key
	// file: 64 lowercase hexadecimal characters of random bytes.
	IntentKeyFileFlagName = "dev-operation-intent-key-file"
)

// Flags are the custody signer's manager flags.
type Flags struct {
	// Socket is SocketFlagName.
	Socket string
	// KeySecret is KeySecretFlagName.
	KeySecret string
	// IntentKeyFile is IntentKeyFileFlagName.
	IntentKeyFile string
}

// Set reports whether any flag is set.
func (f Flags) Set() bool { return f.Socket != "" || f.KeySecret != "" || f.IntentKeyFile != "" }

// SecretRef is a Secret's namespace and name.
type SecretRef struct {
	// Namespace of the Secret.
	Namespace string
	// Name of the Secret.
	Name string
}

// String renders r as <namespace>/<name>.
func (r SecretRef) String() string { return r.Namespace + "/" + r.Name }

// ParseSecretRef parses <namespace>/<name>; both parts must be non-empty
// and neither may contain another '/'.
func ParseSecretRef(s string) (SecretRef, error) {
	ns, name, ok := strings.Cut(s, "/")
	if !ok || ns == "" || name == "" || strings.Contains(name, "/") {
		return SecretRef{}, fmt.Errorf("%q is not <namespace>/<name>", s)
	}
	return SecretRef{Namespace: ns, Name: name}, nil
}
