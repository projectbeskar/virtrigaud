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
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
	"github.com/projectbeskar/virtrigaud/internal/operation"
	"github.com/projectbeskar/virtrigaud/internal/operation/grantverify"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// The manager's side of host-scoped fencing activation (development builds
// started with the fencing authority; hosts enrolled in fencing mode).
//
// A host in fencing mode accepts grants at grant version 3 only, and runs an
// operation only under the epoch it has activated. The attestation driver
// therefore, for such a host:
//
//   - attests it at grant version 3 with the authority half: the term's
//     epoch E, the floor record's issued counter, the external authority
//     log head the evaluation verified, and the activated epoch the host
//     ledger acknowledges for the grant's enrolment (reset to the enrolment's
//     fencing floor with the all-zero holder on a new enrolment); the agent
//     activates E in the same commit;
//   - activates E on a host attested in the ledger's session whose activated
//     epoch is not the term's (a new term, a restarted manager);
//   - pages through the operations the activation did not adopt (the
//     inherited list): an operation an attempt marker names, not closed, is
//     adopted (its next delivery re-sends it at E with its op_id, and the
//     agent adopts it); one that no open marker names holds its VM (no new
//     operation is sent for it) until an operator resolves it;
//   - signs operation grants at grant version 3 only once the host has
//     activated the term's epoch, naming the ledger's adopted attestation
//     session, with the grant epoch re-minted at the term's epoch at every
//     send.
//
// Held mode is the fencing authority's: a held Provider has no term epoch,
// so nothing above is signed for its hosts (reads continue).

// Activation driving bounds.
const (
	// maxActivationPages bounds the inherited-operation pages one
	// activation run reads; the next run continues.
	maxActivationPages = 64
	// hostFencingStateVersion is the fencing state version the manager
	// asks a host in fencing mode for in a challenge.
	hostFencingStateVersion = hostidentity.FencingStateVersion
)

// ledgerMemberHWAcked is the ledger document member holding the activated
// epoch the host ledger acknowledges. It is kept as a member a manager that
// does not know it writes back unchanged (and its tag covers like any member
// it does not know), so a downgraded manager neither drops nor alters it.
const ledgerMemberHWAcked = "fencingHWAcked"

// HostLedgerHWAcked is the activated epoch the host ledger acknowledges for
// one enrolment: raised on every verified activation answer of that
// enrolment, and never carried over to another enrolment.
type HostLedgerHWAcked struct {
	// EnrolmentID is the 16-byte enrolment the acknowledgement is for.
	EnrolmentID []byte
	// Epoch is the acknowledged activated epoch.
	Epoch operation.Epoch
}

// hwAckedJSON is the JSON form of a HostLedgerHWAcked.
type hwAckedJSON struct {
	EnrolmentID string `json:"enrolmentID"`
	Counter     uint64 `json:"counter"`
	Holder      string `json:"holder"`
}

// HWAcked returns the acknowledged activated epoch the ledger records, and
// whether it records one that decodes.
func (r *HostLedgerRecord) HWAcked() (HostLedgerHWAcked, bool) {
	raw, ok := r.unknown[ledgerMemberHWAcked]
	if !ok {
		return HostLedgerHWAcked{}, false
	}
	var j hwAckedJSON
	if err := json.Unmarshal(raw, &j); err != nil {
		return HostLedgerHWAcked{}, false
	}
	eid, err1 := hex.DecodeString(j.EnrolmentID)
	holder, err2 := hex.DecodeString(j.Holder)
	if err1 != nil || err2 != nil || len(eid) != operation.IDLen || len(holder) != operation.IDLen || j.Counter == 0 {
		return HostLedgerHWAcked{}, false
	}
	return HostLedgerHWAcked{EnrolmentID: eid, Epoch: operation.Epoch{Counter: j.Counter, Holder: holder}}, true
}

// setHWAcked records a as the acknowledged activated epoch (on a copy of the
// member map, which clone shares).
func (r *HostLedgerRecord) setHWAcked(a HostLedgerHWAcked) error {
	raw, err := json.Marshal(hwAckedJSON{EnrolmentID: hex.EncodeToString(a.EnrolmentID), Counter: a.Epoch.Counter,
		Holder: hex.EncodeToString(a.Epoch.Holder)})
	if err != nil {
		return err
	}
	next := maps.Clone(r.unknown)
	if next == nil {
		next = unknownMembers{}
	}
	next[ledgerMemberHWAcked] = raw
	r.unknown = next
	return nil
}

// compareEpoch orders epochs by counter, then by holder bytes (the agent's
// order).
func compareEpoch(a, b operation.Epoch) int {
	switch {
	case a.Counter < b.Counter:
		return -1
	case a.Counter > b.Counter:
		return 1
	}
	return bytes.Compare(a.Holder, b.Holder)
}

// hwAckedFor is the ledger_hw_acked of an attestation grant naming
// enrolment, a fencing-mode enrolment with fencing floor floor, from the
// ledger record rec: the acknowledgement the ledger records for that very
// enrolment; for any other enrolment (a re-enrolment), the epoch a new
// enrolment starts at, the floor with the all-zero holder. An acknowledgement
// is never carried over to another enrolment: it would be above the new
// enrolment's epoch, and the agent would quarantine its store.
func hwAckedFor(rec *HostLedgerRecord, enrolment []byte, floor uint64) operation.Epoch {
	initial := operation.Epoch{Counter: floor, Holder: make([]byte, operation.IDLen)}
	if rec == nil {
		return initial
	}
	a, ok := rec.HWAcked()
	if !ok {
		return initial
	}
	if !bytes.Equal(a.EnrolmentID, enrolment) && !mutationOff(guardHWAckedReset) {
		return initial
	}
	return a.Epoch
}

// AckActivation records hw as the activated epoch of enrolment the ledger
// of store acknowledges, from a verified activation (or version 3
// attestation) answer in the ledger's adopted session: raised within the
// enrolment (never lowered), replaced for another enrolment. A ledger that
// is not attested in session refuses.
func (l *HostLedger) AckActivation(ctx context.Context, provider *infravirtrigaudiov1beta1.Provider, hostID string, store, session [16]byte,
	enrolment []byte, hw operation.Epoch) (*HostLedgerRecord, error) {
	if hw.Counter == 0 || len(hw.Holder) != operation.IDLen || len(enrolment) != operation.IDLen {
		return nil, errors.New("acknowledge activation: malformed epoch or enrolment")
	}
	lh, err := l.resolve(ctx, provider, hostID)
	if err != nil {
		return nil, err
	}
	return l.update(ctx, lh, store, updateOptions{lazyIndex: true}, func(r *HostLedgerRecord, _ *ledgerObject) (bool, error) {
		if err := requireBound(lh, r); err != nil {
			return false, err
		}
		if r.AttestationState != infravirtrigaudiov1beta1.HostAgentLedgerAttestationAttested || r.AttestationID != session {
			return false, fmt.Errorf("store %s: %w", r.StorePrefix(), ErrHostLedgerNotAttested)
		}
		return ackActivation(r, enrolment, hw)
	})
}

// ackActivation records in r the acknowledged activated epoch hw of
// enrolment: raised within the enrolment, never lowered, replaced for another
// enrolment. It reports whether r changed.
func ackActivation(r *HostLedgerRecord, enrolment []byte, hw operation.Epoch) (bool, error) {
	if cur, ok := r.HWAcked(); ok && bytes.Equal(cur.EnrolmentID, enrolment) && compareEpoch(cur.Epoch, hw) >= 0 {
		return false, nil
	}
	return true, r.setHWAcked(HostLedgerHWAcked{EnrolmentID: bytes.Clone(enrolment), Epoch: operation.Epoch{Counter: hw.Counter,
		Holder: bytes.Clone(hw.Holder)}})
}

// hostFencingState is what the driver knows about the fencing of one host:
// the epoch it last verified the host activated, the orphan operations that
// hold its VMs, and the attempts to re-send for adoption.
type hostFencingState struct {
	activated operation.Epoch
	// orphans maps a VM uid to the op_ids (hex) of the inherited
	// operations no open attempt marker names.
	orphans map[string][]string
	// adopt are the op_ids (hex) of inherited operations an open marker
	// names, to re-send at the term's epoch.
	adopt map[string]bool
}

// fencingOf returns a copy of the fencing state of a host.
func (h *HostAnswers) fencingOf(provider *infravirtrigaudiov1beta1.Provider, hostID string) hostFencingState {
	h.fmu.Lock()
	defer h.fmu.Unlock()
	st := h.fencingHosts[hostAnswerKey(provider, hostID)]
	if st == nil {
		return hostFencingState{}
	}
	return hostFencingState{activated: st.activated, orphans: maps.Clone(st.orphans), adopt: maps.Clone(st.adopt)}
}

// updateFencing applies f to the fencing state of a host.
func (h *HostAnswers) updateFencing(provider *infravirtrigaudiov1beta1.Provider, hostID string, f func(*hostFencingState)) {
	h.fmu.Lock()
	defer h.fmu.Unlock()
	if h.fencingHosts == nil {
		h.fencingHosts = map[string]*hostFencingState{}
	}
	key := hostAnswerKey(provider, hostID)
	st := h.fencingHosts[key]
	if st == nil {
		st = &hostFencingState{}
		h.fencingHosts[key] = st
	}
	f(st)
}

// fencingHost reports whether the host's last verified host answer comes
// from an agent in fencing mode (it accepts grant version 3), in a build
// that implements it. The caller holds h.mu and passes the host's state.
func fencingHost(s *hostAnswerState) bool {
	return grantverify.FencingCompiled && s != nil && slices.Contains(s.hostGrantVersions, grantverify.FencingGrantVersion)
}

// termEpoch returns the term's epoch for provider, or false while the
// manager holds none (no fencing authority, held, or deposed).
func (h *HostAnswers) termEpoch(provider *infravirtrigaudiov1beta1.Provider) (operation.Epoch, bool) {
	if h.Fencing == nil {
		return operation.Epoch{}, false
	}
	e, _, ok := h.Fencing.TermEpoch(string(provider.UID))
	return e, ok
}

// activatedAtTerm reports whether the host has activated the term's epoch
// for provider (as the last verified activation answer showed).
func (h *HostAnswers) activatedAtTerm(provider *infravirtrigaudiov1beta1.Provider, hostID string) bool {
	e, ok := h.termEpoch(provider)
	if !ok {
		return false
	}
	a := h.fencingOf(provider, hostID).activated
	return a.Counter == e.Counter && bytes.Equal(a.Holder, e.Holder)
}

// attestFencing is the authority half of a version 3 attestation of the host
// of trust t, from a fresh evaluation of the Provider and the ledger record
// cur re-read before signing: the term's epoch, the issued floor, the log
// head and the acknowledged activated epoch for the enrolment. ok is false
// while the Provider is held (nothing is signed).
func (h *HostAnswers) attestFencing(ctx context.Context, provider *infravirtrigaudiov1beta1.Provider, t HostTrust,
	cur *HostLedgerRecord) (operation.Epoch, *contracts.AttestFencingOrder, bool) {
	if h.Fencing == nil || !t.FencingMode {
		return operation.Epoch{}, nil, false
	}
	st := h.Fencing.Evaluate(ctx, string(provider.UID))
	if st.Held || st.LogHead.Seq == 0 || st.IssuedFloor == 0 {
		return operation.Epoch{}, nil, false
	}
	acked := hwAckedFor(cur, t.Enrolment.EnrolmentID, t.FenceFloor)
	return st.Epoch, &contracts.AttestFencingOrder{EALSeq: st.LogHead.Seq, IssuedFloor: st.IssuedFloor,
		HWAcked: contracts.OperationEpoch{Counter: acked.Counter, Holder: acked.Holder}}, true
}

// activationAnswer applies a verified answer va to an activation (or a
// version 3 attestation) at epoch e of the host of trust t, in the ledger's
// session of store: an applied answer whose activated epoch is e is
// acknowledged in the ledger and recorded, and its inherited page
// classified. It returns the cursor of the next page and whether one
// follows.
func (h *HostAnswers) activationAnswer(ctx context.Context, provider *infravirtrigaudiov1beta1.Provider, hostID string, t HostTrust,
	store, session [16]byte, e operation.Epoch, va hostidentity.VerifiedAnswer) ([]byte, bool, error) {
	a := va.Authority
	switch a.GetOutcome() {
	case providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_APPLIED, providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_ALREADY_APPLIED:
	case providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_QUARANTINED:
		if h.Ledger != nil {
			h.holdQuarantined(ctx, provider, hostID, store)
		}
		h.updateFencing(provider, hostID, func(st *hostFencingState) { st.activated = operation.Epoch{} })
		return nil, false, errors.New("the host's agent quarantined its store on the activation")
	default:
		return nil, false, fmt.Errorf("the host refused the activation (%s, %s)", a.GetOutcome(), a.GetOutcomeReason())
	}
	hw := operation.Epoch{Counter: a.GetHw().GetCounter(), Holder: bytes.Clone(a.GetHw().GetHolder())}
	if compareEpoch(hw, e) != 0 {
		return nil, false, fmt.Errorf("the host reports activated epoch %d, not the term's %d", hw.Counter, e.Counter)
	}
	if h.Ledger != nil {
		if _, err := h.Ledger.AckActivation(ctx, provider, hostID, store, session, t.Enrolment.EnrolmentID, hw); err != nil {
			return nil, false, fmt.Errorf("acknowledge the activation in the host's ledger: %w", err)
		}
	}
	h.updateFencing(provider, hostID, func(st *hostFencingState) { st.activated = hw })
	h.classifyInherited(ctx, provider, hostID, a.GetInherited())
	ops := a.GetInherited()
	if !a.GetInheritedTruncated() || len(ops) == 0 {
		return nil, false, nil
	}
	return bytes.Clone(ops[len(ops)-1].GetOpId()), true, nil
}

// inheritedOpVerdict is what the manager does with one inherited operation.
type inheritedOpVerdict int

const (
	// inheritedAdopt: an open attempt marker names it; it is re-sent at the
	// term's epoch.
	inheritedAdopt inheritedOpVerdict = iota + 1
	// inheritedOrphan: no open marker names it; its VM is held.
	inheritedOrphan
)

// judgeInherited decides on one inherited operation op given whether an
// attempt marker that is not closed names its op_id on its VM. Cancelling is
// not implemented: an operation that would need it is held like an orphan.
func judgeInherited(op *providerv1.InheritedOperation, openMarker bool) inheritedOpVerdict {
	if openMarker || mutationOff(guardOrphanHold) {
		return inheritedAdopt
	}
	return inheritedOrphan
}

// classifyInherited records, for each operation of one inherited page, an
// adoption (re-sent at the term's epoch by the VM controller) or an orphan
// hold of its VM. A VM that cannot be read is held (fail closed).
func (h *HostAnswers) classifyInherited(ctx context.Context, provider *infravirtrigaudiov1beta1.Provider, hostID string,
	ops []*providerv1.InheritedOperation) {
	if len(ops) == 0 {
		return
	}
	logger := log.FromContext(ctx).WithValues("host", hostID)
	markers := h.openMarkers(ctx, provider)
	for _, op := range ops {
		opID := hex.EncodeToString(op.GetOpId())
		open := markers[op.GetVmUid()][opID]
		switch judgeInherited(op, open) {
		case inheritedAdopt:
			h.updateFencing(provider, hostID, func(st *hostFencingState) {
				if st.adopt == nil {
					st.adopt = map[string]bool{}
				}
				st.adopt[opID] = true
			})
		case inheritedOrphan:
			logger.Info("An operation the host holds from an earlier epoch is named by no open attempt; its VM is held",
				"vmUID", op.GetVmUid(), "opID", opID, "irreversibleStarted", op.GetIrreversibleStarted())
			h.updateFencing(provider, hostID, func(st *hostFencingState) {
				if st.orphans == nil {
					st.orphans = map[string][]string{}
				}
				if !slices.Contains(st.orphans[op.GetVmUid()], opID) {
					st.orphans[op.GetVmUid()] = append(st.orphans[op.GetVmUid()], opID)
				}
			})
		}
	}
}

// openMarkers maps, for the VirtualMachines of provider's namespace, each VM
// uid to the op_ids of its attempt markers that are not closed. Without a
// reader, or when the list fails, it is empty, so every inherited operation
// holds its VM.
func (h *HostAnswers) openMarkers(ctx context.Context, provider *infravirtrigaudiov1beta1.Provider) map[string]map[string]bool {
	out := map[string]map[string]bool{}
	if h.VMs == nil {
		return out
	}
	var list infravirtrigaudiov1beta1.VirtualMachineList
	if err := h.VMs.List(ctx, &list, client.InNamespace(provider.Namespace)); err != nil {
		return out
	}
	for i := range list.Items {
		vm := &list.Items[i]
		for _, a := range vm.Status.OperationAttempts {
			if a.Phase == infravirtrigaudiov1beta1.OperationAttemptPhaseTerminal {
				continue
			}
			if out[string(vm.UID)] == nil {
				out[string(vm.UID)] = map[string]bool{}
			}
			out[string(vm.UID)][a.OpID] = true
		}
	}
	return out
}

// orphanHold returns the op_ids of the orphan operations that hold the VM
// vmUID on the host, empty when none.
func (h *HostAnswers) orphanHold(provider *infravirtrigaudiov1beta1.Provider, hostID, vmUID string) []string {
	if h == nil {
		return nil
	}
	return h.fencingOf(provider, hostID).orphans[vmUID]
}

// takeAdoption reports whether the attempt opID on the host is to be re-sent
// at the term's epoch for adoption, and clears the request.
func (h *HostAnswers) takeAdoption(provider *infravirtrigaudiov1beta1.Provider, hostID, opID string) bool {
	if h == nil || h.Fencing == nil {
		return false
	}
	took := false
	h.updateFencing(provider, hostID, func(st *hostFencingState) {
		took = st.adopt[opID]
		delete(st.adopt, opID)
	})
	return took
}

// activate activates the term's epoch at the host of trust t, attested in
// the ledger's session rec, and pages through its inherited operations.
func (h *HostAnswers) activate(ctx context.Context, provider *infravirtrigaudiov1beta1.Provider, auth contracts.HostAuthorityCaller,
	hostID string, t HostTrust, rec *HostLedgerRecord) error {
	act, ok := auth.(contracts.HostActivator)
	if !ok || h.Fencing == nil {
		return errors.New("the Provider client cannot deliver activation grants")
	}
	if !h.buckets.allow(trafficAttest, h.now()) {
		return errLedgerBucket
	}
	st := h.Fencing.Evaluate(ctx, string(provider.UID))
	if st.Held || st.LogHead.Seq == 0 {
		return fmt.Errorf("the Provider is held (%s); nothing is activated", st.Reason)
	}
	var cursor []byte
	for range maxActivationPages {
		ar, err := act.Activate(ctx, contracts.ActivateOrder{HostID: hostID, ProviderUID: string(provider.UID),
			EnrolmentID: bytes.Clone(t.Enrolment.EnrolmentID), Epoch: contracts.OperationEpoch{Counter: st.Epoch.Counter,
				Holder: bytes.Clone(st.Epoch.Holder)}, EALSeq: st.LogHead.Seq, AttestationID: bytes.Clone(rec.AttestationID[:]),
			AfterOpID: cursor})
		if ar.Answer == nil {
			return fmt.Errorf("no signed answer to the activation: %w", err)
		}
		exp := t.expectation(provider, hostID, hostidentity.BodyTypeAuthorityAnswer, ar.Nonce, h.now())
		exp.GrantKind, exp.GrantDigest, exp.AfterOpID = providerv1.GrantKind_GRANT_KIND_ACTIVATE, ar.GrantDigest, cursor
		va, err := hostidentity.VerifyAnswer(blobOf(ar.Answer), exp)
		if err != nil {
			return fmt.Errorf("the answer to the activation did not verify: %w", err)
		}
		next, more, err := h.activationAnswer(ctx, provider, hostID, t, rec.StoreID, rec.AttestationID, st.Epoch, va)
		if err != nil || !more {
			return err
		}
		cursor = next
	}
	return nil
}

// fencingEpochFor re-mints the grant epoch of a send at grant version 3: the
// term's epoch for the Provider (the attempt keeps its mint epoch).
func (h *HostAnswers) fencingEpochFor(provider *infravirtrigaudiov1beta1.Provider) (contracts.OperationEpoch, bool) {
	e, ok := h.termEpoch(provider)
	if !ok {
		return contracts.OperationEpoch{}, false
	}
	return contracts.OperationEpoch{Counter: e.Counter, Holder: bytes.Clone(e.Holder)}, true
}

// errFencingNotActivated is the refusal of a send at grant version 3 to a
// host that has not activated the term's epoch, or while the manager holds
// no epoch for the Provider: nothing is sent.
var errFencingNotActivated = fmt.Errorf("%w: the host has not activated the manager term's epoch", errLedgerNotAttested)

// prepareFencingSend sets the version 3 fields of the send p to the host:
// the ledger's adopted attestation session, and the grant epoch re-minted at
// the term's epoch. Nothing is sent when the host has not activated the
// term's epoch.
func (h *HostAnswers) prepareFencingSend(provider *infravirtrigaudiov1beta1.Provider, hostID string, p *contracts.PreparedOperation) error {
	if !h.activatedAtTerm(provider, hostID) {
		return errFencingNotActivated
	}
	e, ok := h.fencingEpochFor(provider)
	if !ok {
		return errFencingNotActivated
	}
	st := h.ledgerOf(provider, hostID)
	p.Identity.Epoch = e
	if !mutationOff(guardOperationSession) {
		p.AttestationID = bytes.Clone(st.session[:])
	}
	return nil
}
