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

// Package custody is the operation-grant signing custody (development builds
// only, the virtrigaud_dev build tag): the authority signer sidecar that
// holds the generation issuer keys, and the manager's signer that holds only
// a short-lived grant key the sidecar certifies.
//
// The key hierarchy is
//
//	authority anchor     offline, held by the operator; pinned by every agent
//	  issuer, gen g      certified by the anchor; its key is held by the sidecar
//	    grant key        drawn in the leader manager's memory; the sidecar
//	                     certifies it for one hour, the manager renews it
//	                     every 30 minutes
//
// The sidecar listens on a Unix socket only (no network listener), runs as
// its own user, refuses every peer but the manager's user (unless explicitly
// told not to check), and decides the
// grant key's validity from its own clock: the request carries a public key
// and a generation and nothing else, so a caller cannot ask for a longer
// lifetime. Agents refuse a grant-key leaf valid for longer than one hour and
// five minutes in any case (grantverify.MaxLeafLifetime).
//
// The Secret-minimum backend reads the issuer keys from a Kubernetes Secret
// that is mounted into the sidecar container alone; the manager's
// ServiceAccount needs, and must have, no RBAC read on it. The manager
// refuses to sign while it can read that Secret.
//
// In a release build the package compiles only the refusals: no signer and no
// sidecar.
package custody
