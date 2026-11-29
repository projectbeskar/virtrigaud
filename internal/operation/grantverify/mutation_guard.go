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

package grantverify

// mutationGuard names a safety check of the verifier that a mutation test
// build can switch off, so that a test proves it notices the check's
// removal (as the per-host agent's and the manager's guards do). In every
// ordinary build mutationOff is a constant false and the compiler removes
// the branch; only a test binary built with the virtrigaud_mutation build tag
// reads the VIRTRIGAUD_MUTATION environment variable.
type mutationGuard string

// The verifier's mutation guards.
const (
	// guardGenerationBinding: a body's authority_generation and install_id
	// are those the chain's issuer names.
	guardGenerationBinding mutationGuard = "verify-generation-binding"
	// guardLeafAuthorityName: the leaf names the issuer's authority with the
	// grant role.
	guardLeafAuthorityName mutationGuard = "verify-leaf-authority-name"
	// guardLeafLifetimeCap: a grant-signing leaf is valid for at most
	// MaxLeafLifetime.
	guardLeafLifetimeCap mutationGuard = "verify-leaf-lifetime-cap"
)

// mutationGuards lists every verifier mutation guard.
func mutationGuards() []mutationGuard {
	return []mutationGuard{guardGenerationBinding, guardLeafAuthorityName, guardLeafLifetimeCap}
}
