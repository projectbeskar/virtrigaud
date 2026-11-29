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

package hostidentity

// mutationGuard names a safety check of the host answer verifier that a
// mutation test build can switch off, so that a test proves it notices the
// check's removal. In every ordinary build mutationOff is a constant false
// and the compiler removes the branch; only a test binary built with the
// virtrigaud_mutation build tag reads the VIRTRIGAUD_MUTATION environment
// variable.
type mutationGuard string

// The host answer verifier's mutation guards (host-scoped fencing).
const (
	// guardAnswerFencingMode: the certificate's enrolment mode must be the
	// mode the manager holds for the host.
	guardAnswerFencingMode mutationGuard = "answer-fencing-mode"
	// guardAnswerFencingEcho: a host, challenge, operation or VM answer of a
	// host in fencing mode echoes exactly the requested fencing version.
	guardAnswerFencingEcho mutationGuard = "answer-fencing-echo"
	// guardAnswerCursorEcho: an activation answer echoes the request's
	// inherited operations cursor.
	guardAnswerCursorEcho mutationGuard = "answer-cursor-echo"
)

// mutationGuards lists every host answer verifier mutation guard.
func mutationGuards() []mutationGuard {
	return []mutationGuard{guardAnswerFencingMode, guardAnswerFencingEcho, guardAnswerCursorEcho}
}
