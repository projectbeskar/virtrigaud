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

	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/fencing"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
	obsmetrics "github.com/projectbeskar/virtrigaud/internal/obs/metrics"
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

// maxActivationPages bounds the inherited-operation pages one activation
// drive reads; the next drive resumes the run from its cursor (a variable so
// that tests can lower it).
var maxActivationPages = 64

// Activation driving constants.
const (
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
		if !ackEnrolmentCurrent(lh.enrolment, enrolment) {
			return false, fmt.Errorf("store %s: the activation names another enrolment than the host's current one: %w", r.StorePrefix(),
				ErrHostLedgerNotAttested)
		}
		return ackActivation(r, enrolment, hw)
	})
}

// ackEnrolmentCurrent reports whether an activation of enrolment may be
// acknowledged in the ledger of a host whose current enrolment is current:
// only for that very enrolment (an answer of a replaced enrolment never
// replaces the acknowledgement).
func ackEnrolmentCurrent(current, enrolment []byte) bool {
	return bytes.Equal(current, enrolment) || mutationOff(guardAckCurrentEnrolment)
}

// ackActivation records in r the acknowledged activated epoch hw of
// enrolment: raised within the enrolment, never lowered, replaced for another
// enrolment (the caller checks it is the host's current one). It reports
// whether r changed.
func ackActivation(r *HostLedgerRecord, enrolment []byte, hw operation.Epoch) (bool, error) {
	if cur, ok := r.HWAcked(); ok && bytes.Equal(cur.EnrolmentID, enrolment) && compareEpoch(cur.Epoch, hw) >= 0 &&
		!mutationOff(guardAckNeverLowered) {
		return false, nil
	}
	return true, r.setHWAcked(HostLedgerHWAcked{EnrolmentID: bytes.Clone(enrolment), Epoch: operation.Epoch{Counter: hw.Counter,
		Holder: bytes.Clone(hw.Holder)}})
}

// hostFencingState is what the driver knows about the fencing of one host,
// for one enrolment (a new enrolment starts it afresh): the epoch it last
// verified the host activated, whether the activation run at that epoch has
// read every page of inherited operations (only then are grants sent at
// grant version 3), the cursor a run resumes from, and the orphan operations
// and adoption requests of the last complete run.
type hostFencingState struct {
	// enrolment is the enrolment the state is for.
	enrolment []byte
	activated operation.Epoch
	// complete reports that the activation run at activated read a page
	// with nothing more to follow.
	complete bool
	// cursor is where an incomplete run resumes (empty: its first page).
	cursor []byte
	// runOrphans and runAdopt are what the run in progress found so far.
	runOrphans map[string][]string
	runAdopt   map[string]bool
	// orphans maps a VM uid to the op_ids (hex) of the inherited
	// operations no matching open attempt marker names, as of the last
	// complete run.
	orphans map[string][]string
	// adopt are the op_ids (hex) of inherited operations a matching open
	// marker names, to re-send at the term's epoch.
	adopt map[string]bool
	// sent are adoption requests re-sent at the term's epoch whose adoption
	// is not verified yet: an adoption check (a listing of the inherited
	// operations, signed by the host) clears each one the host no longer
	// lists, and turns each one it still lists back into a request.
	sent map[string]bool
	// incompleteSince is when the activation run at activated started,
	// while it is incomplete (zero once complete), and incompleteLoggedAt
	// when that was last logged.
	incompleteSince    time.Time
	incompleteLoggedAt time.Time
	// retryAt and backoff pace the next activation drive after one that
	// ended without completing the run.
	retryAt time.Time
	backoff time.Duration
	// providerUID is the Provider the host belongs to.
	providerUID string
	// refusals counts, per adoption request, the re-sends the host or the
	// Provider refused, and adoptRetryAt is when the next may go.
	refusals     map[string]int
	adoptRetryAt map[string]time.Time
	// positionQuarantined: the host reported an authority log position
	// beyond the head without a grant this manager's authority signed
	// naming it; nothing is sent to it at grant version 3 under this
	// enrolment.
	positionQuarantined bool
	// nextTimeSync is when the host's next time synchronisation is due, and
	// timeSyncWait the current back-off after attempts that did not apply;
	// corroboratedAt is when the manager last had its clock floor
	// corroborated by an applied one (before any, when the host was first
	// found ready at the term's epoch); hostOverdue reports that its last
	// verified fencing state carried the overdue clock alarm, and
	// overdueLogged that the overdue condition was logged.
	nextTimeSync   time.Time
	timeSyncWait   time.Duration
	corroboratedAt time.Time
	hostOverdue    bool
	overdueLogged  bool
}

// fencingOf returns a copy of the fencing state of a host.
func (h *HostAnswers) fencingOf(provider *infravirtrigaudiov1beta1.Provider, hostID string) hostFencingState {
	h.fmu.Lock()
	defer h.fmu.Unlock()
	st := h.fencingHosts[hostAnswerKey(provider, hostID)]
	if st == nil {
		return hostFencingState{}
	}
	return hostFencingState{enrolment: bytes.Clone(st.enrolment), activated: st.activated, complete: st.complete,
		cursor: bytes.Clone(st.cursor), orphans: maps.Clone(st.orphans), adopt: maps.Clone(st.adopt), sent: maps.Clone(st.sent),
		incompleteSince: st.incompleteSince, incompleteLoggedAt: st.incompleteLoggedAt, retryAt: st.retryAt, backoff: st.backoff,
		providerUID: st.providerUID, refusals: maps.Clone(st.refusals), adoptRetryAt: maps.Clone(st.adoptRetryAt),
		positionQuarantined: st.positionQuarantined, nextTimeSync: st.nextTimeSync, timeSyncWait: st.timeSyncWait, corroboratedAt: st.corroboratedAt,
		hostOverdue: st.hostOverdue, overdueLogged: st.overdueLogged}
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
	st.providerUID = string(provider.UID)
	f(st)
}

// forgetFencing drops the fencing state of a host (the Host is gone).
func (h *HostAnswers) forgetFencing(provider *infravirtrigaudiov1beta1.Provider, hostID string) {
	h.fmu.Lock()
	defer h.fmu.Unlock()
	delete(h.fencingHosts, hostAnswerKey(provider, hostID))
}

// scopeTo resets st when it is for another enrolment than enrolment: an
// activation, its orphans and its adoptions never carry over to a new
// enrolment.
func (st *hostFencingState) scopeTo(enrolment []byte) {
	if bytes.Equal(st.enrolment, enrolment) || mutationOff(guardFencingStateScope) {
		st.enrolment = bytes.Clone(enrolment)
		return
	}
	*st = hostFencingState{enrolment: bytes.Clone(enrolment)}
}

// fencingHost reports whether grants for the host go at grant version 3: the
// manager holds its current enrolment in fencing mode (its own record) and,
// as well, its last verified host answer comes from an agent that accepts
// grant version 3, in a build that implements it. The caller holds h.mu and
// passes the host's state.
func fencingHost(s *hostAnswerState) bool {
	return grantverify.FencingCompiled && s != nil && s.fencingMode
}

// fencingModeOf reports whether the manager held the host's enrolment in
// fencing mode at its last verified host answer, in a build that implements
// it.
func (h *HostAnswers) fencingModeOf(provider *infravirtrigaudiov1beta1.Provider, hostID string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return fencingHost(h.hosts[hostAnswerKey(provider, hostID)])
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
// for provider under enrolment (as the last verified activation answer
// showed), whether or not every inherited page was read.
func (h *HostAnswers) activatedAtTerm(provider *infravirtrigaudiov1beta1.Provider, hostID string, enrolment []byte) bool {
	e, ok := h.termEpoch(provider)
	if !ok {
		return false
	}
	st := h.fencingOf(provider, hostID)
	return bytes.Equal(st.enrolment, enrolment) && compareEpoch(st.activated, e) == 0
}

// readyAtTerm reports whether grants at grant version 3 may go to the host
// under enrolment: it activated the term's epoch and the activation run at
// it read every inherited page (so every orphan holds its VM and every
// adoption is known).
func (h *HostAnswers) readyAtTerm(provider *infravirtrigaudiov1beta1.Provider, hostID string, enrolment []byte) bool {
	if !h.activatedAtTerm(provider, hostID, enrolment) {
		return false
	}
	st := h.fencingOf(provider, hostID)
	if st.positionQuarantined && !mutationOff(guardPositionQuarantine) {
		return false
	}
	return st.complete || mutationOff(guardActivationComplete)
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

// pageResult is what one verified activation page left to do.
type pageResult int

const (
	// pageDone: the run read its last page; it is complete.
	pageDone pageResult = iota + 1
	// pageNext: another page follows, after the returned cursor.
	pageNext
	// pageAgain: the host had nothing to list now but more may follow
	// (an empty truncated page): the same cursor is asked again later.
	pageAgain
)

// activationAnswer applies a verified answer va, the page after cursor, to an
// activation (or a version 3 attestation, with an empty cursor) at epoch e of
// the host of trust t, in the ledger's session of store: an applied answer
// whose activated epoch is e is acknowledged in the ledger and recorded, and
// its inherited page classified into the run at e (a new run when the state
// was at another epoch or enrolment, or this is a first page). The run is
// complete only on a page with nothing more to follow. It returns the next
// cursor and what is left.
func (h *HostAnswers) activationAnswer(ctx context.Context, provider *infravirtrigaudiov1beta1.Provider, hostID string, t HostTrust,
	store, session [16]byte, e operation.Epoch, cursor []byte, va hostidentity.VerifiedAnswer, markers *markerCache) ([]byte, pageResult, error) {
	a := va.Authority
	enrol := t.Enrolment.EnrolmentID
	switch a.GetOutcome() {
	case providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_APPLIED, providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_ALREADY_APPLIED:
	case providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_QUARANTINED:
		if h.Ledger != nil {
			h.holdQuarantined(ctx, provider, hostID, store)
		}
		h.updateFencing(provider, hostID, func(st *hostFencingState) {
			st.scopeTo(enrol)
			st.activated, st.complete, st.cursor = operation.Epoch{}, false, nil
		})
		return nil, 0, errors.New("the host's agent quarantined its store on the activation")
	default:
		return nil, 0, fmt.Errorf("the host refused the activation (%s, %s)", a.GetOutcome(), a.GetOutcomeReason())
	}
	hw := operation.Epoch{Counter: a.GetHw().GetCounter(), Holder: bytes.Clone(a.GetHw().GetHolder())}
	if compareEpoch(hw, e) != 0 {
		return nil, 0, fmt.Errorf("the host reports activated epoch %d, not the term's %d", hw.Counter, e.Counter)
	}
	if err := h.judgeHostPosition(provider, hostID, enrol, a); err != nil {
		return nil, 0, err
	}
	if !mutationOff(guardGenerationObserved) {
		// The host activated the term's epoch at its minimum generation:
		// at or above a new generation it is attested at it.
		h.noteGeneration(provider, hostID, a.GetMinGeneration(), true)
	}
	if h.Ledger != nil {
		if _, err := h.Ledger.AckActivation(ctx, provider, hostID, store, session, enrol, hw); err != nil {
			return nil, 0, fmt.Errorf("acknowledge the activation in the host's ledger: %w", err)
		}
	}
	h.updateFencing(provider, hostID, func(st *hostFencingState) {
		st.scopeTo(enrol)
		if compareEpoch(st.activated, hw) != 0 || len(cursor) == 0 {
			// A new run: at a new epoch, or from the first page again.
			st.activated, st.complete, st.cursor = hw, false, nil
			st.runOrphans, st.runAdopt = map[string][]string{}, map[string]bool{}
			if st.incompleteSince.IsZero() {
				st.incompleteSince = h.now()
			}
		}
	})
	ops := a.GetInherited()
	if err := h.classifyInherited(ctx, provider, hostID, ops, markers); err != nil {
		return nil, 0, err
	}
	switch {
	case !a.GetInheritedTruncated():
		h.updateFencing(provider, hostID, func(st *hostFencingState) {
			st.complete, st.cursor = true, nil
			st.orphans, st.adopt, st.sent = st.runOrphans, st.runAdopt, nil
			st.refusals, st.adoptRetryAt = nil, nil
			st.runOrphans, st.runAdopt = nil, nil
			st.incompleteSince, st.retryAt, st.backoff = time.Time{}, time.Time{}, 0
		})
		return nil, pageDone, nil
	case len(ops) == 0 && !mutationOff(guardActivationComplete):
		h.updateFencing(provider, hostID, func(st *hostFencingState) { st.cursor = bytes.Clone(cursor) })
		return bytes.Clone(cursor), pageAgain, nil
	case len(ops) == 0:
		// The mutant takes an empty truncated page as the end.
		h.updateFencing(provider, hostID, func(st *hostFencingState) { st.complete = true })
		return nil, pageDone, nil
	}
	next := bytes.Clone(ops[len(ops)-1].GetOpId())
	h.updateFencing(provider, hostID, func(st *hostFencingState) { st.cursor = bytes.Clone(next) })
	return next, pageNext, nil
}

// inheritedOpVerdict is what the manager does with one inherited operation.
type inheritedOpVerdict int

const (
	// inheritedAdopt: an open attempt marker names it with the same kind,
	// attempt and binding; it is re-sent at the term's epoch.
	inheritedAdopt inheritedOpVerdict = iota + 1
	// inheritedOrphan: no such open marker names it; its VM is held.
	inheritedOrphan
)

// openMarker is what an open attempt marker says about its operation.
type openMarker struct {
	kind    providerv1.OperationKind
	attempt uint64
	binding string
}

// judgeInherited decides on one inherited operation op given the open
// attempt marker that names its op_id on its VM (nil: none). A marker whose
// kind, attempt or binding is not the operation's does not name it.
// Cancelling is not implemented: an operation that would need it is held
// like an orphan.
func judgeInherited(op *providerv1.InheritedOperation, m *openMarker) inheritedOpVerdict {
	if mutationOff(guardOrphanHold) {
		return inheritedAdopt
	}
	if m == nil {
		return inheritedOrphan
	}
	if (int32(m.kind) != op.GetKind() || m.attempt != op.GetAttempt() || m.binding != hex.EncodeToString(op.GetBindingId())) &&
		!mutationOff(guardInheritedIdentity) {
		return inheritedOrphan
	}
	return inheritedAdopt
}

// classifyInherited records, for each operation of one inherited page, an
// adoption or an orphan hold in the run in progress. The markers are read
// uncached; when they cannot be read the page is not classified and the run
// fails (it is retried from the same cursor).
func (h *HostAnswers) classifyInherited(ctx context.Context, provider *infravirtrigaudiov1beta1.Provider, hostID string,
	ops []*providerv1.InheritedOperation, cache *markerCache) error {
	if len(ops) == 0 {
		return nil
	}
	logger := log.FromContext(ctx).WithValues("host", hostID)
	if cache == nil {
		cache = &markerCache{}
	}
	markers, err := cache.get(ctx, h, provider)
	if err != nil && !mutationOff(guardMarkerListFailClosed) {
		return fmt.Errorf("read the attempt markers of the inherited operations: %w", err)
	}
	for _, op := range ops {
		opID := hex.EncodeToString(op.GetOpId())
		var m *openMarker
		if om, ok := markers[op.GetVmUid()][opID]; ok {
			m = &om
		}
		switch judgeInherited(op, m) {
		case inheritedAdopt:
			h.updateFencing(provider, hostID, func(st *hostFencingState) {
				if st.runAdopt == nil {
					st.runAdopt = map[string]bool{}
				}
				st.runAdopt[opID] = true
			})
		case inheritedOrphan:
			logger.Info("An operation the host holds from an earlier epoch is named by no matching open attempt; its VM is held",
				"vmUID", op.GetVmUid(), "opID", opID, "irreversibleStarted", op.GetIrreversibleStarted())
			h.updateFencing(provider, hostID, func(st *hostFencingState) {
				if st.runOrphans == nil {
					st.runOrphans = map[string][]string{}
				}
				if !slices.Contains(st.runOrphans[op.GetVmUid()], opID) {
					st.runOrphans[op.GetVmUid()] = append(st.runOrphans[op.GetVmUid()], opID)
				}
			})
		}
	}
	return nil
}

// openMarkers maps, for the VirtualMachines of provider's namespace (read
// uncached), each VM uid to its attempt markers that are not closed, by
// op_id. Without a reader it is an error: nothing can be adopted.
func (h *HostAnswers) openMarkers(ctx context.Context, provider *infravirtrigaudiov1beta1.Provider) (map[string]map[string]openMarker, error) {
	out := map[string]map[string]openMarker{}
	if h.VMs == nil {
		return out, errors.New("no VirtualMachine reader")
	}
	var list infravirtrigaudiov1beta1.VirtualMachineList
	if err := h.VMs.List(ctx, &list, client.InNamespace(provider.Namespace)); err != nil {
		return out, err
	}
	for i := range list.Items {
		vm := &list.Items[i]
		for _, a := range vm.Status.OperationAttempts {
			if a.Phase == infravirtrigaudiov1beta1.OperationAttemptPhaseTerminal {
				continue
			}
			if out[string(vm.UID)] == nil {
				out[string(vm.UID)] = map[string]openMarker{}
			}
			out[string(vm.UID)][a.OpID] = openMarker{kind: wireKinds[contracts.OperationKind(a.Kind)],
				attempt: uint64(a.Attempt), binding: a.BindingID} // #nosec G115 -- CRD minimum 1
		}
	}
	return out, nil
}

// markerCache reads the open attempt markers of a Provider's namespace once
// for one activation drive, whatever number of pages it reads.
type markerCache struct {
	loaded  bool
	markers map[string]map[string]openMarker
	err     error
}

// get returns the markers, reading them at the first call.
func (c *markerCache) get(ctx context.Context, h *HostAnswers, provider *infravirtrigaudiov1beta1.Provider) (
	map[string]map[string]openMarker, error) {
	if !c.loaded {
		c.markers, c.err = h.openMarkers(ctx, provider)
		c.loaded = c.err == nil
	}
	return c.markers, c.err
}

// orphanHold returns the op_ids of the orphan operations that hold the VM
// vmUID on the host, empty when none.
func (h *HostAnswers) orphanHold(provider *infravirtrigaudiov1beta1.Provider, hostID, vmUID string) []string {
	if h == nil {
		return nil
	}
	return h.fencingOf(provider, hostID).orphans[vmUID]
}

// adoptionPending reports whether the attempt opID on the host is to be
// re-sent at the term's epoch for adoption.
func (h *HostAnswers) adoptionPending(provider *infravirtrigaudiov1beta1.Provider, hostID, opID string) bool {
	if h == nil || h.Fencing == nil {
		return false
	}
	st := h.fencingOf(provider, hostID)
	return st.adopt[opID] && !h.now().Before(st.adoptRetryAt[opID])
}

// Bounds of refused adoption re-sends.
const (
	// adoptionMaxRefusals is how many re-sends of one adoption request the
	// host or the Provider may refuse before its VM is held as an orphan.
	adoptionMaxRefusals = 5
	// adoptionRetryMin is the wait after the first refused re-send; each
	// further refusal doubles it, up to adoptionRetryMax.
	adoptionRetryMin = 2 * time.Second
	adoptionRetryMax = 5 * time.Minute
)

// adoptionRefused records that a re-send at grant version 3 of the adoption
// request opID (an operation of the VM vmUID) was refused: the next re-send
// waits (2 s doubling to 5 minutes), and after adoptionMaxRefusals refusals
// the request becomes an orphan hold of the VM.
func (h *HostAnswers) adoptionRefused(provider *infravirtrigaudiov1beta1.Provider, hostID, opID, vmUID string) {
	if h == nil {
		return
	}
	now := h.now()
	h.updateFencing(provider, hostID, func(st *hostFencingState) {
		if !st.adopt[opID] {
			return
		}
		if st.refusals == nil {
			st.refusals, st.adoptRetryAt = map[string]int{}, map[string]time.Time{}
		}
		st.refusals[opID]++
		n := st.refusals[opID]
		if n >= adoptionMaxRefusals && !mutationOff(guardAdoptionRefusalBound) {
			delete(st.adopt, opID)
			delete(st.adoptRetryAt, opID)
			if st.orphans == nil {
				st.orphans = map[string][]string{}
			}
			if !slices.Contains(st.orphans[vmUID], opID) {
				st.orphans[vmUID] = append(st.orphans[vmUID], opID)
			}
			return
		}
		wait := adoptionRetryMin << min(n-1, 20)
		st.adoptRetryAt[opID] = now.Add(min(wait, adoptionRetryMax))
	})
}

// adoptionSent records that the attempt opID was re-sent to the host at grant
// version 3, the send answered: its adoption request waits for an adoption
// check (verifyAdoptions) instead of being sent again on every reconcile.
func (h *HostAnswers) adoptionSent(provider *infravirtrigaudiov1beta1.Provider, hostID, opID string) {
	if h == nil {
		return
	}
	h.updateFencing(provider, hostID, func(st *hostFencingState) {
		if !st.adopt[opID] {
			return
		}
		delete(st.adopt, opID)
		delete(st.refusals, opID)
		delete(st.adoptRetryAt, opID)
		if mutationOff(guardAdoptionVerified) {
			// The mutant takes the send as the adoption.
			return
		}
		if st.sent == nil {
			st.sent = map[string]bool{}
		}
		st.sent[opID] = true
	})
}

// adoptionsToVerify reports whether the host has adoption requests re-sent
// and not verified yet.
func (h *HostAnswers) adoptionsToVerify(provider *infravirtrigaudiov1beta1.Provider, hostID string) bool {
	return len(h.fencingOf(provider, hostID).sent) > 0
}

// verifyAdoptions checks the adoption requests the host was re-sent: it lists
// the operations the activated epoch has not adopted (an activation at the
// same epoch, which changes nothing at the host, paged to its end; the
// answers are signed by the host and verified). An operation no longer listed
// was adopted, and its request is cleared; one still listed was not, and is
// re-sent. An incomplete listing changes nothing (checked again later).
func (h *HostAnswers) verifyAdoptions(ctx context.Context, provider *infravirtrigaudiov1beta1.Provider, auth contracts.HostAuthorityCaller,
	hostID string, t HostTrust, rec *HostLedgerRecord) error {
	act, ok := auth.(contracts.HostActivator)
	if !ok || h.Fencing == nil {
		return errors.New("the Provider client cannot deliver activation grants")
	}
	// The check reuses the term's epoch the host activated, read without
	// evaluating (which could acquire a new one): it never changes the
	// host's activated epoch.
	e, head, ok := h.Fencing.TermEpoch(string(provider.UID))
	fs := h.fencingOf(provider, hostID)
	if !ok || head.Seq == 0 || (compareEpoch(e, fs.activated) != 0 || !bytes.Equal(fs.enrolment, t.Enrolment.EnrolmentID)) &&
		!mutationOff(guardAdoptionCheckAtActivated) {
		return errors.New("the host has not activated the term's epoch; no adoption is checked")
	}
	st := struct {
		Epoch   operation.Epoch
		LogHead fencing.LogPosition
	}{e, head}
	listed := map[string]bool{}
	var cursor []byte
	for range maxActivationPages {
		va, err := h.activationPage(ctx, provider, act, hostID, t, rec, st.Epoch, st.LogHead.Seq, cursor)
		if err != nil {
			return err
		}
		a := va.Authority
		if a.GetOutcome() != providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_APPLIED &&
			a.GetOutcome() != providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_ALREADY_APPLIED {
			return fmt.Errorf("the host refused the adoption check (%s, %s)", a.GetOutcome(), a.GetOutcomeReason())
		}
		if compareEpoch(operation.Epoch{Counter: a.GetHw().GetCounter(), Holder: a.GetHw().GetHolder()}, st.Epoch) != 0 {
			return errors.New("the host reports another activated epoch than the term's")
		}
		for _, op := range a.GetInherited() {
			listed[hex.EncodeToString(op.GetOpId())] = true
		}
		ops := a.GetInherited()
		switch {
		case !a.GetInheritedTruncated():
			h.updateFencing(provider, hostID, func(fs *hostFencingState) {
				for opID := range fs.sent {
					if listed[opID] {
						if fs.adopt == nil {
							fs.adopt = map[string]bool{}
						}
						fs.adopt[opID] = true
					}
				}
				fs.sent = nil
			})
			return nil
		case len(ops) == 0:
			return errors.New("the host's inherited list is not complete now; the adoptions are checked again later")
		}
		cursor = bytes.Clone(ops[len(ops)-1].GetOpId())
	}
	return errors.New("the adoption check did not reach the end of the inherited list; it is checked again later")
}

// activationPage delivers one activation at epoch e with log position seq and
// the inherited cursor to the host, and verifies its signed answer.
func (h *HostAnswers) activationPage(ctx context.Context, provider *infravirtrigaudiov1beta1.Provider, act contracts.HostActivator,
	hostID string, t HostTrust, rec *HostLedgerRecord, e operation.Epoch, seq uint64, cursor []byte) (hostidentity.VerifiedAnswer, error) {
	if !h.buckets.allow(trafficActivation, h.now()) {
		return hostidentity.VerifiedAnswer{}, errLedgerBucket
	}
	ar, err := act.Activate(ctx, contracts.ActivateOrder{HostID: hostID, ProviderUID: string(provider.UID),
		EnrolmentID: bytes.Clone(t.Enrolment.EnrolmentID), Epoch: contracts.OperationEpoch{Counter: e.Counter,
			Holder: bytes.Clone(e.Holder)}, EALSeq: seq, AttestationID: bytes.Clone(rec.AttestationID[:]), AfterOpID: cursor})
	if ar.Answer == nil {
		return hostidentity.VerifiedAnswer{}, fmt.Errorf("no signed answer to the activation: %w", err)
	}
	exp := t.expectation(provider, hostID, hostidentity.BodyTypeAuthorityAnswer, ar.Nonce, h.now())
	exp.GrantKind, exp.GrantDigest, exp.AfterOpID = providerv1.GrantKind_GRANT_KIND_ACTIVATE, ar.GrantDigest, cursor
	va, err := hostidentity.VerifyAnswer(blobOf(ar.Answer), exp)
	if err != nil {
		return hostidentity.VerifiedAnswer{}, fmt.Errorf("the answer to the activation did not verify: %w", err)
	}
	return va, nil
}

// activate activates the term's epoch at the host of trust t, attested in
// the ledger's session rec, and pages through its inherited operations,
// resuming an incomplete run at the same epoch from its cursor. A failed
// page, an empty truncated page or the page bound leave the run incomplete
// with its cursor, to resume at a later drive, paced per host (doubling up to
// activationRetryMax); the markers are read once per drive.
func (h *HostAnswers) activate(ctx context.Context, provider *infravirtrigaudiov1beta1.Provider, auth contracts.HostAuthorityCaller,
	hostID string, t HostTrust, rec *HostLedgerRecord) error {
	act, ok := auth.(contracts.HostActivator)
	if !ok || h.Fencing == nil {
		return errors.New("the Provider client cannot deliver activation grants")
	}
	fs := h.fencingOf(provider, hostID)
	if now := h.now(); bytes.Equal(fs.enrolment, t.Enrolment.EnrolmentID) && now.Before(fs.retryAt) {
		return fmt.Errorf("the host's activation run is retried at %s", fs.retryAt.Format(time.RFC3339))
	}
	st := h.Fencing.Evaluate(ctx, string(provider.UID))
	if st.Held || st.LogHead.Seq == 0 {
		return fmt.Errorf("the Provider is held (%s); nothing is activated", st.Reason)
	}
	var cursor []byte
	if bytes.Equal(fs.enrolment, t.Enrolment.EnrolmentID) && compareEpoch(fs.activated, st.Epoch) == 0 && !fs.complete {
		cursor = fs.cursor
	}
	markers := &markerCache{}
	err := func() error {
		for range maxActivationPages {
			va, err := h.activationPage(ctx, provider, act, hostID, t, rec, st.Epoch, st.LogHead.Seq, cursor)
			if err != nil {
				return err
			}
			next, res, err := h.activationAnswer(ctx, provider, hostID, t, rec.StoreID, rec.AttestationID, st.Epoch, cursor, va, markers)
			if err != nil {
				return err
			}
			switch res {
			case pageDone:
				return nil
			case pageAgain:
				return errActivationIncomplete
			}
			cursor = next
		}
		return errActivationIncomplete
	}()
	h.afterActivation(ctx, provider, hostID)
	if errors.Is(err, errActivationIncomplete) {
		return nil
	}
	return err
}

// errActivationIncomplete ends a drive whose run is left incomplete (an
// empty truncated page, or the page bound).
var errActivationIncomplete = errors.New("the activation run is incomplete")

// Pacing of an incomplete activation run.
const (
	// activationRetryMin is the first wait before a drive after one that
	// left the run incomplete; each further one doubles it.
	activationRetryMin = 2 * time.Second
	// activationRetryMax bounds the wait.
	activationRetryMax = 5 * time.Minute
	// activationIncompleteLogEvery bounds how often an incomplete run is
	// logged per host.
	activationIncompleteLogEvery = 5 * time.Minute
)

// afterActivation paces the host's next drive when its run is still
// incomplete, logs that (rate-limited) and records the metrics.
func (h *HostAnswers) afterActivation(ctx context.Context, provider *infravirtrigaudiov1beta1.Provider, hostID string) {
	now := h.now()
	var since time.Time
	logIt := false
	e, ok := h.termEpoch(provider)
	h.updateFencing(provider, hostID, func(st *hostFencingState) {
		if completeAtTerm(st, e, ok) {
			st.retryAt, st.backoff = time.Time{}, 0
			return
		}
		if st.incompleteSince.IsZero() {
			// The first failed drive at a new epoch.
			st.incompleteSince = now
		}
		st.backoff = min(max(2*st.backoff, activationRetryMin), activationRetryMax)
		st.retryAt = now.Add(st.backoff)
		since = st.incompleteSince
		if now.Sub(st.incompleteLoggedAt) >= activationIncompleteLogEvery {
			st.incompleteLoggedAt, logIt = now, true
		}
	})
	if logIt && !since.IsZero() {
		log.FromContext(ctx).Info("The host's activation run at the term's epoch is not complete; nothing is sent to it at grant version 3",
			"host", hostID, "incompleteFor", now.Sub(since).Round(time.Second).String())
	}
	h.recordActivationMetrics()
}

// completeAtTerm reports whether st's activation run is complete at the
// term's epoch e (ok: the manager holds one): a run completed at an earlier
// epoch does not count.
func completeAtTerm(st *hostFencingState, e operation.Epoch, ok bool) bool {
	if mutationOff(guardActivationPacingAtTerm) {
		return st.complete
	}
	return st.complete && ok && compareEpoch(st.activated, e) == 0
}

// recordActivationMetrics records how many hosts have an incomplete
// activation run and how long the oldest has been incomplete.
func (h *HostAnswers) recordActivationMetrics() {
	now := h.now()
	h.fmu.Lock()
	n, oldest := 0, time.Duration(0)
	for _, st := range h.fencingHosts {
		var e operation.Epoch
		ok := false
		if h.Fencing != nil {
			e, _, ok = h.Fencing.TermEpoch(st.providerUID)
		}
		if completeAtTerm(st, e, ok) || st.incompleteSince.IsZero() {
			continue
		}
		n++
		oldest = max(oldest, now.Sub(st.incompleteSince))
	}
	h.fmu.Unlock()
	obsmetrics.SetFencingActivationIncomplete(n, oldest.Seconds())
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
// host that has not activated the term's epoch (or whose activation run has
// not read every inherited page), or while the manager holds no epoch for
// the Provider: nothing is sent.
var errFencingNotActivated = fmt.Errorf("%w: the host has not completed its activation of the manager term's epoch", errLedgerNotAttested)

// prepareFencingSend sets the version 3 fields of the send p to the host:
// the ledger's adopted attestation session, and the grant epoch re-minted at
// the term's epoch. Nothing is sent when the host has not completed its
// activation of the term's epoch under the attempt's enrolment.
func (h *HostAnswers) prepareFencingSend(provider *infravirtrigaudiov1beta1.Provider, hostID string, p *contracts.PreparedOperation) error {
	if !h.readyAtTerm(provider, hostID, p.Identity.EnrolmentID) {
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

// FencingHostPositions judges host-reported authority log positions
// (fencing.Authority).
type FencingHostPositions interface {
	// ReportHostPosition judges a host's position claimed and the grant
	// that set it against the log head head; a verified grant beyond the
	// head holds the Provider from then on.
	ReportHostPosition(providerUID, hostID string, head, claimed fencing.LogPosition, grant []byte) fencing.HostPositionVerdict
}

// judgeHostPosition judges the authority log position a host reported in an
// activation (or version 3 attestation) answer a, with the grant that set it,
// against the log head the term last verified: beyond the head with a grant
// this manager's authority signed naming it, the Provider is held (the log
// was taken back); beyond it without one, only this host is quarantined
// under enrolment (nothing more is sent to it at grant version 3). Either is
// an error that stops recording the answer.
func (h *HostAnswers) judgeHostPosition(provider *infravirtrigaudiov1beta1.Provider, hostID string, enrolment []byte,
	a *providerv1.AuthorityAnswer) error {
	pos := a.GetEalPosition()
	hp, ok := h.Fencing.(FencingHostPositions)
	if pos == nil || !ok {
		return nil
	}
	_, head, ok := h.Fencing.TermEpoch(string(provider.UID))
	if !ok {
		return nil
	}
	claimed := fencing.LogPosition{Incarnation: pos.GetGeneration(), Seq: pos.GetSeq()}
	switch hp.ReportHostPosition(string(provider.UID), hostID, head, claimed, a.GetEalGrant()) {
	case fencing.HostPositionHoldProvider:
		return fmt.Errorf("the host proved authority log position %d/%d beyond the log head %d/%d; the Provider is held",
			claimed.Incarnation, claimed.Seq, head.Incarnation, head.Seq)
	case fencing.HostPositionQuarantineHost:
		h.updateFencing(provider, hostID, func(st *hostFencingState) {
			st.scopeTo(enrolment)
			st.positionQuarantined = true
		})
		return fmt.Errorf("the host reports authority log position %d/%d beyond the log head %d/%d without a grant naming it; "+
			"the host is quarantined", claimed.Incarnation, claimed.Seq, head.Incarnation, head.Seq)
	}
	return nil
}

// Compile-time assertion that the fencing authority judges host positions.
var _ FencingHostPositions = (*fencing.Authority)(nil)
