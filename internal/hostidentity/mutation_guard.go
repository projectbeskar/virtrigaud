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
	// guardAnswerFencingReasons: the upper-case outcome reasons of grant
	// version 3 are accepted only from a host in fencing mode.
	guardAnswerFencingReasons mutationGuard = "answer-fencing-reasons-scope"
	// guardAnswerFencingStatePresence: a host or challenge answer of a host
	// in fencing mode carries its fencing state exactly when it echoes a
	// fencing version.
	guardAnswerFencingStatePresence mutationGuard = "answer-fencing-state-presence"
	// guardAnswerStorageStrip: an answer of an agent that reports its
	// storage state, to a request that asked for it, carries it (a missing
	// one is a request stripped in transit, never "not reported").
	guardAnswerStorageStrip mutationGuard = "answer-storage-strip-detection"
	// guardAnswerStorageReasons: a not-ready storage pool's reason is one of
	// the closed set, never a free string (which could carry a path).
	guardAnswerStorageReasons mutationGuard = "answer-storage-reason-closed"
	// guardAnswerClockAlarms: a fencing state's clock alarms are words of the
	// closed set, in strictly ascending order.
	guardAnswerClockAlarms mutationGuard = "answer-clock-alarms-closed"
	// guardAnswerResetPurpose: a challenge answer of a host in fencing mode
	// never names the RESET purpose.
	guardAnswerResetPurpose mutationGuard = "answer-reset-purpose-refused"
)

// mutationGuards lists every host answer verifier mutation guard.
func mutationGuards() []mutationGuard {
	return []mutationGuard{guardAnswerFencingMode, guardAnswerFencingEcho, guardAnswerCursorEcho, guardAnswerFencingReasons,
		guardAnswerFencingStatePresence, guardAnswerStorageStrip, guardAnswerStorageReasons, guardAnswerClockAlarms,
		guardAnswerResetPurpose}
}
