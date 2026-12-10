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

// The mutation guards of the authority restore executor and of what it reads
// and writes (acknowledged tails, the version-aware survey, the uncached
// consumption).
const (
	// guardTailRevocationsCarried: the revocations an acknowledged tail
	// names are carried into the next checkpoint.
	guardTailRevocationsCarried mutationGuard = "fencing-tail-revocations-carried"
	// guardTailAckRange: an acknowledged tail covers only its own range of
	// sequence numbers.
	guardTailAckRange mutationGuard = "fencing-tail-ack-range"
)

// restoreMutationGuards lists the guards declared in this file.
func restoreMutationGuards() []mutationGuard {
	return []mutationGuard{guardTailRevocationsCarried, guardTailAckRange}
}
