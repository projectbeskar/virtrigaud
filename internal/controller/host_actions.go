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
	"bytes"
	"context"
	"fmt"

	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/fencing"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
	"github.com/projectbeskar/virtrigaud/internal/operation"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// Host actions of approved recovery requests (development builds with the
// fencing authority): the host action executor (fencing.HostActionExecutor)
// owns each request's progress; the attestation driver here hands it every
// verified answer of a host in fencing mode, and delivers the
// administrative grants it asks for (a quarantine, a jump approval), each
// answer verified as signed by the host before it counts.

// HostActionDriver is the per-host side of the host action executor.
type HostActionDriver interface {
	// Pending reports whether a host action waits on the host.
	Pending(providerUID, host string) bool
	// Observe applies a verified answer of the host.
	Observe(ctx context.Context, providerUID, host string, v fencing.HostActionView)
	// Take returns the administrative grant the host is to receive now.
	Take(ctx context.Context, providerUID, host string, v fencing.HostActionView) (fencing.HostActionAttempt, bool)
	// Delivered reports the verified answer to the grant Take returned.
	Delivered(providerUID, host string, applied, final bool, reason string)
}

// Compile-time assertion: the executor is the driver.
var _ HostActionDriver = (*fencing.HostActionExecutor)(nil)

// HostActionAgentUnsupported is the host reason of an administrative grant
// that the host's agent does not serve (an agent built before
// administrative grants): the attempt is retried, so the host completes
// once its agent is upgraded.
const HostActionAgentUnsupported = "the host's agent does not support administrative grants; upgrade the agent"

// Agent refusal reasons that an administrative grant meets again whenever
// it is sent: the host fails for good.
var finalAdminRefusals = map[string]bool{
	"PRECONDITION_FAILED":  true,
	"REQUEST_CONSUMED":     true,
	"REQUEST_JOURNAL_FULL": true,
}

// hostActionView is what the verified answer v of the host of trust t
// shows the host action executor: the answer's enrolment and store, and the
// epoch the host last activated under that enrolment as this process
// verified it.
func (h *HostAnswers) hostActionView(provider *infravirtrigaudiov1beta1.Provider, hostID string, v hostidentity.VerifiedAnswer) fencing.HostActionView {
	view := fencing.HostActionView{EnrolmentID: bytes.Clone(v.Context.GetEnrolmentId()), StoreID: bytes.Clone(v.Position.StoreID[:])}
	if fs := h.fencingOf(provider, hostID); bytes.Equal(fs.enrolment, view.EnrolmentID) || mutationOff(guardHostActionActivatedScoped) {
		view.Activated = fs.activated
	}
	return view
}

// driveHostAction is the attestation driver's host action step for a
// verified answer v of the host of trust t (fencing mode only): the
// executor sees the answer, and an administrative grant it asks for is
// delivered and its signed answer verified and reported.
func (h *HostAnswers) driveHostAction(ctx context.Context, provider *infravirtrigaudiov1beta1.Provider, reader contracts.HostAnswerReader,
	hostID string, t HostTrust, v hostidentity.VerifiedAnswer) {
	if h.HostActions == nil || (!t.FencingMode && !mutationOff(guardHostActionFencingOnly)) || !h.HostActions.Pending(string(provider.UID), hostID) {
		return
	}
	view := h.hostActionView(provider, hostID, v)
	h.HostActions.Observe(ctx, string(provider.UID), hostID, view)
	a, ok := h.HostActions.Take(ctx, string(provider.UID), hostID, view)
	if !ok {
		return
	}
	applied, final, reason := h.deliverAdmin(ctx, provider, reader, hostID, t, a)
	h.HostActions.Delivered(string(provider.UID), hostID, applied, final, reason)
	if !applied {
		log.FromContext(ctx).Info("A host action was not applied at the host", "host", hostID, "action", a.Action, "reason", reason,
			"final", final)
	}
}

// deliverAdmin delivers the administrative grant a and judges the host's
// verified answer: applied when it shows the action's effect, final when the
// host refuses it for good.
func (h *HostAnswers) deliverAdmin(ctx context.Context, provider *infravirtrigaudiov1beta1.Provider, reader contracts.HostAnswerReader,
	hostID string, t HostTrust, a fencing.HostActionAttempt) (applied, final bool, reason string) {
	adm, ok := reader.(contracts.HostAdministrator)
	if !ok {
		return false, false, "the Provider client cannot deliver administrative grants"
	}
	ar, err := adm.Admin(ctx, contracts.AdminOrder{HostID: hostID, ProviderUID: string(provider.UID), TargetNamespace: a.TargetNamespace,
		EnrolmentID: bytes.Clone(a.EnrolmentID), Epoch: contracts.OperationEpoch{Counter: a.Epoch.Counter, Holder: bytes.Clone(a.Epoch.Holder)},
		EALSeq: a.EALSeq, Action: a.Action, RequestUID: a.RequestUID, SpecDigest: bytes.Clone(a.SpecDigest), StoreID: bytes.Clone(a.StoreID),
		AuthorityRecord: bytes.Clone(a.Record)})
	if ar.Answer == nil {
		if contracts.IsNotSupported(err) && !mutationOff(guardHostActionAgentUnsupported) {
			// An agent built before administrative grants answers
			// Unimplemented; it is retried, so an upgraded agent completes.
			return false, false, HostActionAgentUnsupported
		}
		return false, false, fmt.Sprintf("no signed answer to the administrative grant: %v", err)
	}
	exp := t.expectation(provider, hostID, hostidentity.BodyTypeAuthorityAnswer, ar.Nonce, h.now())
	exp.GrantKind, exp.GrantDigest = providerv1.GrantKind_GRANT_KIND_ADMIN, ar.GrantDigest
	va, err := hostidentity.VerifyAnswer(blobOf(ar.Answer), exp)
	if err != nil {
		return false, false, fmt.Sprintf("the answer to the administrative grant did not verify: %v", err)
	}
	return judgeAdminAnswer(a.Action, va.Authority, h.hostActivated(provider, hostID, a.EnrolmentID), a.Epoch.Counter)
}

// hostActivated is the epoch the host activated under enrolment, as this
// process verified it (zero when not known).
func (h *HostAnswers) hostActivated(provider *infravirtrigaudiov1beta1.Provider, hostID string, enrolment []byte) operation.Epoch {
	if fs := h.fencingOf(provider, hostID); bytes.Equal(fs.enrolment, enrolment) {
		return fs.activated
	}
	return operation.Epoch{}
}

// judgeAdminAnswer judges a verified answer to an administrative grant of
// action: a quarantine is applied when the host answers QUARANTINED, a jump
// approval when it answers APPLIED or ALREADY_APPLIED, or REQUEST_CONSUMED
// once the host activated at or above the approval's counter target (it
// used the approval); a refusal the host repeats whenever the grant is sent
// (another store, a request already used), or a quarantined host asked for
// a jump approval, is final.
func judgeAdminAnswer(action string, a *providerv1.AuthorityAnswer, activated operation.Epoch, target uint64) (applied, final bool,
	reason string) {
	out := a.GetOutcome()
	switch {
	case out == providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_QUARANTINED && action == fencing.HostActionQuarantine:
		return true, false, "the host quarantined its store"
	case out == providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_QUARANTINED:
		return false, true, "the host's store is quarantined"
	case (out == providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_APPLIED || out == providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_ALREADY_APPLIED) &&
		action == fencing.HostActionJumpApproval && !mutationOff(guardHostActionJudgeAction):
		return true, false, "the host holds the jump approval"
	case (out == providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_APPLIED || out == providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_ALREADY_APPLIED) &&
		mutationOff(guardHostActionJudgeAction):
		return true, false, "applied"
	case out == providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_REFUSED && a.GetOutcomeReason() == "REQUEST_CONSUMED" &&
		action == fencing.HostActionQuarantine && !mutationOff(guardHostActionQuarantineConsumed):
		// The host journalled this quarantine's request already: it
		// executed the grant (an agent applies a journalled quarantine
		// again and answers QUARANTINED; one that answers this executed it).
		return true, false, "the host executed the quarantine already"
	case out == providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_REFUSED && a.GetOutcomeReason() == "REQUEST_CONSUMED" &&
		action == fencing.HostActionJumpApproval && target != 0 && activated.Counter >= target && !mutationOff(guardHostActionJumpUsed):
		return true, false, fmt.Sprintf("the host used the jump approval (activated epoch counter %d)", activated.Counter)
	case out == providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_REFUSED:
		return false, finalAdminRefusals[a.GetOutcomeReason()], fmt.Sprintf("the host refused (%s)", a.GetOutcomeReason())
	}
	return false, false, fmt.Sprintf("the host answered %s (%s)", out, a.GetOutcomeReason())
}

// HostRekeyTaken reports whether the enrolment state of Host
// namespace/name (its pins Secret, which only the manager writes) took the
// exact re-key request value: the open window's value, or the last value it
// used or refused. The host action executor judges a re-enrolment's window
// requested only by that, or by a fresh annotation of that very value.
func HostRekeyTaken(ctx context.Context, c client.Reader, cfg *HostEnrolmentConfig, namespace, name, value string) (bool, error) {
	if cfg == nil {
		return false, nil
	}
	host := &infravirtrigaudiov1beta1.Host{}
	if err := c.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, host); err != nil {
		return false, err
	}
	l, err := loadHostEnrolment(ctx, c, cfg, host)
	if err != nil {
		return false, err
	}
	st := l.state
	return value != "" && ((st.Rekey != nil && st.Rekey.Value == value) || st.LastRekeyRequest == value), nil
}
