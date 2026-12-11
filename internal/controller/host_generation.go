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

package controller

import (
	"context"
	"fmt"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/fencing"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
)

// The attestation of a host in fencing mode at a new authority generation
// after a restore ceremony (development builds with the fencing authority).
// The generation driver (fencing.GenerationDriver) owns the task and its
// pacing; the attestation driver here makes each attempt when the host
// answers: while the host is pending, instead of an ordinary attestation or
// activation it re-attests the host (ATTEST when it awaits its first
// attestation, REATTEST otherwise) with a version 3 attestation at the new
// generation that carries the host's Provider's ceremony record, and it
// reports every verified answer's minimum generation back to the driver.

// GenerationAttestor is the per-host attestation at a new authority
// generation (fencing.GenerationDriver).
type GenerationAttestor interface {
	// Pending reports whether the host still waits to be attested at the
	// new generation.
	Pending(providerUID, host string) bool
	// Take returns the attempt the host is to receive now (false: not
	// now).
	Take(ctx context.Context, providerUID, host string) (fencing.GenerationAttempt, bool)
	// Observe reports a verified answer's minimum generation, and whether
	// it activated the term's epoch.
	Observe(providerUID, host string, minGeneration uint64, activated bool)
	// Fail reports an attempt that did not complete.
	Fail(providerUID, host, reason string)
	// Unsupported reports an attempt the host's agent refused because it
	// does not support ceremony records.
	Unsupported(providerUID, host string)
}

// Compile-time assertion: the generation driver is the attestor.
var _ GenerationAttestor = (*fencing.GenerationDriver)(nil)

// generationPending reports whether the host of trust t (in fencing mode)
// waits to be attested at a new generation.
func (h *HostAnswers) generationPending(provider *infravirtrigaudiov1beta1.Provider, hostID string, t HostTrust) bool {
	return h.Generations != nil && t.FencingMode && h.Generations.Pending(string(provider.UID), hostID)
}

// generationAttempt is the attempt the pending host is to receive now (ok
// false: not now, the driver paces it).
func (h *HostAnswers) generationAttempt(ctx context.Context, provider *infravirtrigaudiov1beta1.Provider,
	hostID string) (fencing.GenerationAttempt, bool) {
	return h.Generations.Take(ctx, string(provider.UID), hostID)
}

// noteGeneration reports a verified answer of the host to the generation
// driver: its minimum generation, and whether it activated the term's epoch.
func (h *HostAnswers) noteGeneration(provider *infravirtrigaudiov1beta1.Provider, hostID string, minGeneration uint64, activated bool) {
	if h.Generations == nil || minGeneration == 0 {
		return
	}
	h.Generations.Observe(string(provider.UID), hostID, minGeneration, activated)
}

// generationRefusedRecord reports, for an attempt carrying a ceremony
// record that got no signed answer, whether the agent refused the request
// itself as invalid: an agent that does not support ceremony records refuses
// a request that carries one. It reports it to the generation driver.
func (h *HostAnswers) generationRefusedRecord(provider *infravirtrigaudiov1beta1.Provider, hostID string, record []byte, err error) bool {
	if h.Generations == nil || record == nil || !contracts.IsInvalidSpec(err) || mutationOff(guardGenerationAgentUnsupported) {
		return false
	}
	h.Generations.Unsupported(string(provider.UID), hostID)
	return true
}

// generationFailed reports that an attempt carrying a ceremony record did
// not complete (record nil: an ordinary attestation, nothing to report).
func (h *HostAnswers) generationFailed(provider *infravirtrigaudiov1beta1.Provider, hostID string, record []byte, format string,
	args ...any) {
	if h.Generations == nil || record == nil {
		return
	}
	h.Generations.Fail(string(provider.UID), hostID, fmt.Sprintf(format, args...))
}
