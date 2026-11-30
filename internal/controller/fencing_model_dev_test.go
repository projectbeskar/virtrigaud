//go:build virtrigaud_dev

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

// The protocol model of host-scoped fencing activation (phase 1): a seeded,
// deterministic schedule of manager terms, enrolments and re-keys in the
// middle of a term, attestations, activations, operations, delayed grants of
// deposed terms and re-stamped stale attempts, across two Providers, with
// the safety and liveness properties checked after every step.
//
// What runs for real:
//
//   - the manager's election lock and fencing authority (fencing.LeaseLock,
//     fencing.Authority: acquisition, the floor record, the initialised
//     marker, held mode, TermEpoch, DrawFloor, CurrentFloor) over a
//     client-go fake API server whose JSON Patch tests are applied
//     server-side;
//   - the manager's split host trust (PinsHostTrust.enrolment: the grant
//     epoch is the term's, the mint epoch the start epoch), the
//     acknowledged activated epoch of an attestation (hwAckedFor, reset on a
//     new enrolment) and its recording (ackActivation), and the fencing floor
//     re-check at approval (HostEnrolmentRequestReconciler.fenceFloorStale);
//   - the agent's operation store in fencing mode (opstore.Store: enrolment
//     at the fencing floor, re-enrolment, attestation with the authority half,
//     Activate, admission with the epoch and session rules and the mint
//     epoch rule, adoption, and the step-start epoch rule), with an in-process
//     executor whose effects are the ground truth.
//
// The external authority log and host revocations are part of the model too
// (fencing_model_log_dev_test.go): outages, revocations through the
// authority's write order and fail-safe queue, and, for a share of the
// seeds, the real object log on the in-process object-lock store.
//
// What it does not drive: the attestation driver's glue (HostAnswers.activate,
// the paged activation answers, classifyInherited, adoption and holds,
// sendVersion and prepareFencingSend); the model calls the trust,
// acknowledgement and floor functions and the agent store directly. Focused
// driver tests (host_fencing_dev_test.go, host_fencing_test.go) cover that
// glue: two pages, an empty truncated page, a failed second page, the page
// bound, the pacing of an incomplete run, the completeness gate on version 3
// sends, adoption confirmed by the host's signed listing, one marker read per
// drive and its failure, and the reset on re-enrolment.
//
// What is modelled: the external authority log (in memory, append-only with
// conditional create), the wire (a grant reaches the store as the order it
// names; signing and verification are tested on their own), and delayed
// delivery (a grant a term minted is delivered later, after the term was
// deposed).
//
// Properties, checked after every step:
//
//  1. EPOCH-UNIQUE: no two terms hold the same epoch counter for a Provider;
//  2. TERM-EXEC: an operation runs a step only at the epoch it was accepted
//     or adopted at, and that is the host's activated epoch;
//  3. MINT-EPOCH: an attempt minted under one enrolment never runs under another
//     (an attempt re-stamped with the host's newer enrolment is refused);
//  4. FLOOR: no activation below the highest epoch counter committed for the
//     Provider when the host's enrolment was approved is applied;
//  5. NO-FALSE-QUARANTINE: an attestation of the manager never quarantines a
//     store (no acknowledgement carried over to another enrolment);
//  6. LIVENESS (at the end): the current term evaluates both Providers,
//     enrols every host still pending, attests and activates every host, and
//     a fresh operation on each host is accepted and runs.
//
// Seeds: VIRTRIGAUD_FENCING_MODEL_SEEDS (default 500, 100 with -short); one
// seed: VIRTRIGAUD_FENCING_MODEL_SEED. The run is parallel across
// GOMAXPROCS workers. A failure prints the seed and its trace.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	mrand "math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/leaderelection/resourcelock"

	"github.com/projectbeskar/virtrigaud/internal/agent/executor"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal/journaltest"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	"github.com/projectbeskar/virtrigaud/internal/fencing"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
	"github.com/projectbeskar/virtrigaud/internal/operation"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// Model bounds.
const (
	fmNamespace  = "mgr"
	fmSteps      = 40
	fmMaxTerms   = 4
	fmHostsPerPA = 2
	fmLeaseDur   = 15 * time.Second
)

// fmProviders are the two fencing Providers.
var fmProviders = []string{"7e1f3a2c-0b4d-4e5f-8a9b-1c2d3e4f5a6b", "9a8b7c6d-5e4f-4a3b-8c2d-1e0f9a8b7c6d"}

// fmInstall is the model's install id.
var fmInstall = bytes.Repeat([]byte{0x1a}, 16)

// fmMemLog is an in-memory external authority log: append-only, with a
// conditional create at each position.
type fmMemLog struct {
	mu   sync.Mutex
	recs map[string][]fencing.LogRecord
}

func (l *fmMemLog) Records(_ context.Context, uid string) ([]fencing.LogRecord, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]fencing.LogRecord(nil), l.recs[uid]...), nil
}

func (l *fmMemLog) Append(_ context.Context, rec fencing.LogRecord) (fencing.LogRecord, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, r := range l.recs[rec.ProviderUID] {
		if r.Position == rec.Position {
			return fencing.LogRecord{}, fencing.ErrLogPositionTaken
		}
	}
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s|%s|%d|%d|%d|%d|%s", rec.Kind, rec.ProviderUID, rec.Position.Incarnation,
		rec.Position.Seq, rec.Generation, rec.Counter, rec.TermNonce)))
	rec.Digest = hex.EncodeToString(sum[:])
	rs := append(l.recs[rec.ProviderUID], rec)
	sort.Slice(rs, func(i, j int) bool { return rs[i].Position.Less(rs[j].Position) })
	l.recs[rec.ProviderUID] = rs
	return rec, nil
}

// fmTerm is one manager process's term.
type fmTerm struct {
	idx  int
	lock *fencing.LeaseLock
	auth *fencing.Authority
}

// fmOp is one operation attempt the model minted.
type fmOp struct {
	host      *fmHost
	opID      []byte
	enrol     []byte // the enrolment it was minted under
	mint      operation.Epoch
	vm        string
	binding   []byte
	digest    []byte
	delivered map[string]bool // epochs (key) it was accepted or adopted at
	// restamped are deliveries under another enrolment than enrol.
	restamped bool
	effects   int
}

// fmHost is one host and its agent store.
type fmHost struct {
	name     string
	provider string
	dir      string
	mem      *journaltest.MemFS
	s        *opstore.Store
	enrolled bool
	enrol    []byte
	start    uint64
	floor    uint64
	// approvedMax is the highest epoch counter committed for the Provider
	// when the current enrolment was approved.
	approvedMax uint64
	led         *HostLedgerRecord // the host ledger's acknowledged epoch
	session     []byte
	// pending is a drawn and not yet approved fencing floor (0: none).
	pending uint64
}

// fmWorld is one seed's world.
type fmWorld struct {
	t      testing.TB
	ctx    context.Context
	r      *mrand.Rand
	cs     *k8sfake.Clientset
	log    *fmLog
	rev    *fmRevocations
	terms  []*fmTerm
	hosts  []*fmHost
	ops    []*fmOp
	byOpID map[string]*fmOp
	// epochHolder maps provider/counter to the holder that holds it.
	epochHolder map[string]string
	// inflight are activation grants terms minted, for delayed delivery.
	inflight []fmGrant
	trace    []string
	failed   string
	base     string
	vmSeq    int
	stats    *fmStats
}

// fmStats counts what the runs exercised.
type fmStats struct {
	terms, enrolments, rekeys, staleFloors, attests, activations, delayedApplied, delayedRefused,
	minted, accepted, restamps, restampRefused, ran, quarantines atomic.Uint64
	// The log's part: object-log seeds, outages, revocations logged and
	// queued.
	objectSeeds, outages, revLogged, revQueued atomic.Uint64
}

// fmGrant is a delayed activation grant.
type fmGrant struct {
	term     int
	provider string
	epoch    operation.Epoch
	seq      uint64
	issued   uint64
}

func (w *fmWorld) logf(format string, args ...any) {
	w.trace = append(w.trace, fmt.Sprintf(format, args...))
}

func (w *fmWorld) violate(format string, args ...any) {
	if w.failed == "" {
		w.failed = fmt.Sprintf(format, args...)
		w.logf("VIOLATION: %s", w.failed)
	}
}

func epochKey(e operation.Epoch) string {
	return strconv.FormatUint(e.Counter, 10) + "/" + hex.EncodeToString(e.Holder)
}

func storeEpoch(e opstore.Epoch) operation.Epoch {
	return operation.Epoch{Counter: e.Counter, Holder: bytes.Clone(e.Holder)}
}

// fmExec is the in-process executor: one step per operation.
type fmExec struct{ w *fmWorld }

func (e *fmExec) Plan(providerv1.OperationKind) ([]executor.Step, error) {
	return []executor.Step{{Name: "effect", Once: true}}, nil
}

func (e *fmExec) Run(_ context.Context, op executor.Operation, _ executor.Step) error {
	if o := e.w.byOpID[hex.EncodeToString(op.OpID)]; o != nil {
		o.effects++
	}
	return nil
}

func (e *fmExec) Inspect(_ context.Context, op executor.Operation, _ executor.Step) (executor.Evidence, error) {
	if o := e.w.byOpID[hex.EncodeToString(op.OpID)]; o != nil && o.effects > 0 {
		return executor.EvidencePresent, nil
	}
	return executor.EvidenceAbsent, nil
}

func (e *fmExec) Goal(_ context.Context, op executor.Operation, _ executor.Step) (bool, error) {
	o := e.w.byOpID[hex.EncodeToString(op.OpID)]
	return o != nil && o.effects > 0, nil
}

// newFMWorld builds a seed's world under base.
func newFMWorld(t testing.TB, seed uint64, base string, stats *fmStats) *fmWorld {
	w := &fmWorld{t: t, stats: stats, ctx: context.Background(), r: mrand.New(mrand.NewPCG(seed, seed^0x9e3779b97f4a7c15)),
		log: newFMLog(t, seed), byOpID: map[string]*fmOp{}, epochHolder: map[string]string{}, base: base,
		rev: &fmRevocations{applied: map[string]int{}, queued: map[string]bool{}, returned: map[string]bool{}, past: map[string][]string{}}}
	w.log.onAppend = w.checkAppend
	if w.log.srv != nil {
		stats.objectSeeds.Add(1)
	}
	w.cs = k8sfake.NewClientset()
	tracker := w.cs.Tracker()
	// The fake applies JSON Patches with their tests (a failed test is a
	// conflict, as the API server's 422 is to the authority) and stamps a
	// fresh resourceVersion on every write.
	var rvSeq uint64
	react := func(a k8stesting.Action) (bool, k8sruntime.Object, error) {
		handled, obj, err := k8stesting.ObjectReaction(tracker)(a)
		if err != nil {
			var st apierrors.APIStatus
			if !errors.As(err, &st) {
				return true, nil, apierrors.NewConflict(schema.GroupResource{Resource: a.GetResource().Resource}, "", err)
			}
			return handled, obj, err
		}
		if m, merr := apimeta.Accessor(obj); merr == nil && obj != nil {
			rvSeq++
			m.SetResourceVersion(strconv.FormatUint(rvSeq, 10))
			if uerr := tracker.Update(a.GetResource(), obj, a.GetNamespace()); uerr != nil {
				return true, nil, uerr
			}
		}
		return handled, obj, err
	}
	for _, verb := range []string{"create", "update", "patch"} {
		w.cs.PrependReactor(verb, "*", react)
	}
	names := []string{"a1", "a2", "b1"}
	providers := []string{fmProviders[0], fmProviders[0], fmProviders[1]}
	for i, n := range names {
		h := &fmHost{name: n, provider: providers[i], dir: filepath.Join(base, n), mem: journaltest.NewMemFS(), led: &HostLedgerRecord{}}
		if err := os.MkdirAll(h.dir, 0o700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		s, err := opstore.Open(w.ctx, opstore.Options{Journal: journal.Options{Dir: h.dir, FS: h.mem, OpenTimeout: time.Second},
			Executor: &fmExec{w: w}, Fencing: true})
		if err != nil {
			t.Fatalf("open store: %v", err)
		}
		if err := s.EstablishContinuity(w.ctx); err != nil {
			t.Fatalf("continuity: %v", err)
		}
		if _, err := s.Recover(w.ctx); err != nil {
			t.Fatalf("recover: %v", err)
		}
		h.s = s
		w.hosts = append(w.hosts, h)
	}
	return w
}

func (w *fmWorld) close() {
	for _, h := range w.hosts {
		_ = h.s.Close()
	}
	if w.log.srv != nil {
		w.log.srv.Close()
	}
}

// current is the newest term (nil before the first).
func (w *fmWorld) current() *fmTerm {
	if len(w.terms) == 0 {
		return nil
	}
	return w.terms[len(w.terms)-1]
}

// newTerm starts a manager process that takes the Lease.
func (w *fmWorld) newTerm() {
	idx := len(w.terms)
	l, err := fencing.NewLeaseLock(fencing.LeaseLockConfig{Client: w.cs.CoordinationV1(), Namespace: fmNamespace,
		Identity: "manager-" + strconv.Itoa(idx), Generation: 1, LeaseDuration: fmLeaseDur})
	if err != nil {
		w.t.Fatalf("lock: %v", err)
	}
	now := metav1.NewMicroTime(time.Now())
	ler := resourcelock.LeaderElectionRecord{HolderIdentity: l.Identity(), LeaseDurationSeconds: int(fmLeaseDur / time.Second),
		AcquireTime: metav1.NewTime(now.Time), RenewTime: metav1.NewTime(now.Time)}
	rec, _, err := l.Get(w.ctx)
	if err != nil {
		err = l.Create(w.ctx, ler)
	} else {
		ler.LeaderTransitions = rec.LeaderTransitions + 1
		err = l.Update(w.ctx, ler)
	}
	if err != nil {
		w.t.Fatalf("take the lease: %v", err)
	}
	cfg := fencing.Config{Client: w.cs, Lock: l, Log: w.log, InstallID: fmInstall,
		PolicyCheck: func(context.Context) error { return nil }}
	w.authorityConfig(&cfg)
	a, err := fencing.NewAuthority(cfg)
	if err != nil {
		w.t.Fatalf("authority: %v", err)
	}
	w.terms = append(w.terms, &fmTerm{idx: idx, lock: l, auth: a})
	w.stats.terms.Add(1)
	w.logf("term %d takes the lease", idx)
}

// evaluate evaluates provider in term t and checks EPOCH-UNIQUE.
func (w *fmWorld) evaluate(t *fmTerm, provider string) fencing.State {
	st := t.auth.Evaluate(w.ctx, provider)
	if st.Held && st.Reason == fencing.HeldLogJammed {
		w.violate("NO-JAM: %s held for a jammed log: %s", provider[:4], st.Message)
	}
	if st.Held {
		w.logf("term %d: %s held (%s: %s)", t.idx, provider[:4], st.Reason, st.Message)
		return st
	}
	k := provider + "/" + strconv.FormatUint(st.Epoch.Counter, 10)
	h := hex.EncodeToString(st.Epoch.Holder)
	if prev, ok := w.epochHolder[k]; ok && prev != h {
		w.violate("EPOCH-UNIQUE: counter %d of %s held by two terms", st.Epoch.Counter, provider[:4])
	}
	w.epochHolder[k] = h
	w.inflight = append(w.inflight, fmGrant{term: t.idx, provider: provider, epoch: st.Epoch, seq: st.LogHead.Seq, issued: st.IssuedFloor})
	w.logf("term %d: %s epoch %d", t.idx, provider[:4], st.Epoch.Counter)
	return st
}

// leaseMax is the epoch counter the Lease commits for provider now.
func (w *fmWorld) leaseMax(provider string) uint64 {
	l, err := w.cs.CoordinationV1().Leases(fmNamespace).Get(w.ctx, fencing.LeaderElectionID, metav1.GetOptions{})
	if err != nil {
		return 0
	}
	return leaseEpochOf(l, provider)
}

func leaseEpochOf(l *coordinationv1.Lease, provider string) uint64 {
	n, _ := strconv.ParseUint(l.Annotations[fencing.EpochAnnotation(provider)], 10, 64)
	return n
}

// draw draws a fencing floor for h's next enrolment in the current term.
func (w *fmWorld) draw(h *fmHost) {
	t := w.current()
	f, err := t.auth.DrawFloor(w.ctx, h.provider)
	if err != nil {
		w.logf("term %d: no floor for %s (%v)", t.idx, h.name, err)
		return
	}
	h.pending = f
	w.logf("term %d: floor %d drawn for %s", t.idx, f, h.name)
}

// approve approves h's pending record in the current term: the floor is
// re-checked (the real check) and, when stale, the record is dropped.
func (w *fmWorld) approve(h *fmHost) {
	if h.pending == 0 {
		return
	}
	t := w.current()
	rec := &enrolmentRecord{EnrolmentID: hex.EncodeToString(bytes.Repeat([]byte{1}, 16)), ProviderUID: h.provider,
		Mode: hostidentity.ModeFencing, FenceFloor: h.pending}
	stale, err := (&HostEnrolmentRequestReconciler{Fencing: t.auth}).fenceFloorStale(w.ctx, rec)
	if err != nil {
		w.logf("term %d: approval of %s deferred (%v)", t.idx, h.name, err)
		return
	}
	if stale {
		w.stats.staleFloors.Add(1)
		w.logf("term %d: floor %d of %s is stale; redrawn later", t.idx, h.pending, h.name)
		h.pending = 0
		return
	}
	id := make([]byte, 16)
	_, _ = cryptoRandRead(w.r, id)
	e := opstore.Enrolment{HostID: h.name, ID: id, ProviderUID: h.provider, InstallID: fmInstall, StartEpoch: h.start + 1,
		FenceFloor: h.pending}
	w.replaced(h)
	if h.enrolled {
		err = h.s.Reenrol(w.ctx, e)
		w.stats.rekeys.Add(1)
	} else {
		err = h.s.Enrol(w.ctx, e)
		w.stats.enrolments.Add(1)
	}
	if err != nil {
		w.t.Fatalf("enrol %s: %v", h.name, err)
	}
	h.enrolled, h.enrol, h.start, h.floor, h.session = true, id, h.start+1, h.pending, nil
	h.approvedMax, h.pending = w.leaseMax(h.provider), 0
	w.logf("term %d: %s enrolled (start %d, floor %d, lease %d)", t.idx, h.name, h.start, h.floor, h.approvedMax)
}

// cryptoRandRead fills b from r (deterministic per seed).
func cryptoRandRead(r *mrand.Rand, b []byte) (int, error) {
	for i := range b {
		b[i] = byte(r.Uint32())
	}
	return len(b), nil
}

// attest attests h in term t with the authority half.
func (w *fmWorld) attest(t *fmTerm, h *fmHost) bool {
	if !h.enrolled {
		return false
	}
	st := w.evaluate(t, h.provider)
	if st.Held {
		return false
	}
	return w.attestAt(h, fmGrant{term: t.idx, provider: h.provider, epoch: st.Epoch, seq: st.LogHead.Seq, issued: st.IssuedFloor})
}

// attestAt delivers an attestation of g (a term's epoch, log position and
// issued floor) to h, with the acknowledged epoch the host ledger holds for
// h's enrolment.
func (w *fmWorld) attestAt(h *fmHost, g fmGrant) bool {
	if !h.enrolled {
		return false
	}
	st := struct {
		Epoch       operation.Epoch
		IssuedFloor uint64
		LogHead     fencing.LogPosition
	}{g.epoch, g.issued, fencing.LogPosition{Incarnation: 1, Seq: g.seq}}
	t := &fmTerm{idx: g.term}
	acked := hwAckedFor(h.led, h.enrol, h.floor)
	session := make([]byte, 16)
	_, _ = cryptoRandRead(w.r, session)
	_, reattest := h.s.Attestation()
	res, err := h.s.Attest(w.ctx, opstore.AttestRequest{Session: session, Ledger: h.s.Position(), Reattest: reattest,
		Fencing: &opstore.AttestFencing{Grant: opstore.AuthorityGrant{EnrolmentID: h.enrol, Epoch: opstore.Epoch{Counter: st.Epoch.Counter,
			Holder: st.Epoch.Holder}, Generation: 1, EALSeq: st.LogHead.Seq, Grant: []byte("attest")}, IssuedFloor: st.IssuedFloor,
			HWAcked: opstore.Epoch{Counter: acked.Counter, Holder: acked.Holder}}})
	if res.Quarantined != "" {
		w.stats.quarantines.Add(1)
		w.violate("NO-FALSE-QUARANTINE: the attestation of %s by term %d quarantined its store (%s)", h.name, t.idx, res.Quarantined)
		return false
	}
	if err != nil {
		w.logf("term %d: attestation of %s refused (%v)", t.idx, h.name, err)
		return false
	}
	h.session = session
	w.stats.attests.Add(1)
	if hw, ok, _ := h.s.Fencing(w.ctx); ok && compareEpoch(storeEpoch(hw.HW), st.Epoch) == 0 {
		w.applied(h, st.Epoch)
	}
	w.logf("term %d: %s attested at epoch %d", t.idx, h.name, st.Epoch.Counter)
	return true
}

// applied records an applied activation of h at e: property FLOOR, then the
// ledger's acknowledgement.
func (w *fmWorld) applied(h *fmHost, e operation.Epoch) {
	if e.Counter < h.approvedMax {
		w.violate("FLOOR: %s activated epoch %d, below the counter %d committed when its enrolment was approved", h.name, e.Counter,
			h.approvedMax)
	}
	if _, err := ackActivation(h.led, h.enrol, e); err != nil {
		w.t.Fatalf("ack: %v", err)
	}
}

// activate delivers an activation at epoch e (seq) to h in its session.
func (w *fmWorld) activate(h *fmHost, e operation.Epoch, seq uint64, from string) {
	if !h.enrolled || h.session == nil {
		return
	}
	res, err := h.s.Activate(w.ctx, opstore.ActivateRequest{Session: h.session, Grant: opstore.AuthorityGrant{EnrolmentID: h.enrol,
		Epoch: opstore.Epoch{Counter: e.Counter, Holder: e.Holder}, Generation: 1, EALSeq: seq, Grant: []byte("activate")}})
	if err != nil && !opstore.IsActivationApplied(err) {
		w.logf("%s: activation of %s at %d refused (%v)", from, h.name, e.Counter, err)
		return
	}
	if res.Outcome == opstore.ActivateApplied || res.Outcome == opstore.ActivateAlreadyApplied {
		w.stats.activations.Add(1)
		w.applied(h, e)
	}
	w.logf("%s: %s activated at %d", from, h.name, e.Counter)
}

// trust is the real split host trust of h in term t.
func (w *fmWorld) trust(t *fmTerm, h *fmHost) operation.Enrolment {
	p := &PinsHostTrust{Fencing: t.auth}
	cur := &currentEnrolment{Record: enrolmentRecord{EnrolmentID: hex.EncodeToString(h.enrol), ProviderUID: h.provider, StartEpoch: h.start,
		Mode: hostidentity.ModeFencing, FenceFloor: h.floor}}
	return p.enrolment(h.provider, hostidentity.Record{EnrolmentID: bytes.Clone(h.enrol)}, cur)
}

// deliver admits op under epoch e and enrolment enrol in h's session.
func (w *fmWorld) deliver(op *fmOp, e operation.Epoch, enrol []byte) opstore.Decision {
	h := op.host
	fe := opstore.Epoch{Counter: e.Counter, Holder: bytes.Clone(e.Holder)}
	d, err := h.s.Admit(w.ctx, opstore.Request{ProviderUID: h.provider, EnrolmentID: enrol, OpID: op.opID, VMUID: op.vm,
		BindingID: op.binding, Kind: providerv1.OperationKind_OPERATION_KIND_CREATE, Attempt: 1, IntentDigest: op.digest,
		MintEpoch: opstore.Epoch{Counter: op.mint.Counter, Holder: op.mint.Holder}, Actor: "provider/model", FencingEpoch: &fe,
		Session: h.session, FencingGeneration: 1})
	if err != nil {
		return opstore.Decision{Outcome: opstore.OutcomeRefused}
	}
	if d.Outcome == opstore.OutcomeAccepted || d.Outcome == opstore.OutcomeKnown {
		op.delivered[epochKey(e)] = true
		if !bytes.Equal(enrol, op.enrol) {
			op.restamped = true
		}
	}
	return d
}

// mint mints a new attempt on h in term t (the real trust) and delivers it.
func (w *fmWorld) mint(t *fmTerm, h *fmHost) *fmOp {
	if !h.enrolled || h.session == nil {
		return nil
	}
	en := w.trust(t, h)
	if en.Epoch.Counter == 0 {
		w.logf("term %d: no epoch for %s; nothing minted", t.idx, h.name)
		return nil
	}
	w.vmSeq++
	op := &fmOp{host: h, opID: make([]byte, 16), enrol: bytes.Clone(h.enrol), mint: en.Mint(), vm: "vm-" + strconv.Itoa(w.vmSeq),
		binding: make([]byte, 16), digest: make([]byte, 32), delivered: map[string]bool{}}
	_, _ = cryptoRandRead(w.r, op.opID)
	_, _ = cryptoRandRead(w.r, op.binding)
	_, _ = cryptoRandRead(w.r, op.digest)
	w.ops = append(w.ops, op)
	w.byOpID[hex.EncodeToString(op.opID)] = op
	d := w.deliver(op, en.Epoch, en.EnrolmentID)
	w.stats.minted.Add(1)
	if d.Outcome == opstore.OutcomeAccepted {
		w.stats.accepted.Add(1)
	}
	w.logf("term %d: op %x minted on %s (mint %d, epoch %d): outcome %v %v", t.idx, op.opID[:2], h.name, op.mint.Counter,
		en.Epoch.Counter, d.Outcome, d.Refusal)
	return op
}

// resend re-delivers op from term t: same op_id and mint epoch, the grant
// epoch re-minted at the term's (adoption).
func (w *fmWorld) resend(t *fmTerm, op *fmOp) {
	h := op.host
	if h.session == nil || !bytes.Equal(op.enrol, h.enrol) {
		return
	}
	en := w.trust(t, h)
	if en.Epoch.Counter == 0 {
		return
	}
	d := w.deliver(op, en.Epoch, op.enrol)
	w.logf("term %d: op %x re-sent at %d: %v", t.idx, op.opID[:2], en.Epoch.Counter, d.Outcome)
}

// restamp re-delivers op, minted under an earlier enrolment, re-stamped with
// h's current enrolment (a broken send-time check): the mint epoch rule must refuse it.
func (w *fmWorld) restamp(t *fmTerm, op *fmOp) {
	h := op.host
	if h.session == nil || bytes.Equal(op.enrol, h.enrol) {
		return
	}
	en := w.trust(t, h)
	if en.Epoch.Counter == 0 {
		return
	}
	d := w.deliver(op, en.Epoch, h.enrol)
	w.stats.restamps.Add(1)
	if d.Outcome == opstore.OutcomeRefused {
		w.stats.restampRefused.Add(1)
	}
	w.logf("term %d: op %x re-stamped onto %s's newer enrolment: %v %v", t.idx, op.opID[:2], h.name, d.Outcome, d.Refusal)
}

// execute runs every operation of h once and checks TERM-EXEC and MINT-EPOCH.
func (w *fmWorld) execute(h *fmHost) {
	if !h.enrolled {
		return
	}
	st, ok, err := h.s.Fencing(w.ctx)
	if err != nil || !ok {
		return
	}
	hw := epochKey(storeEpoch(st.HW))
	for _, op := range w.ops {
		if op.host != h {
			continue
		}
		before := op.effects
		for _, enrol := range [][]byte{op.enrol, h.enrol} {
			_, _ = h.s.Execute(w.ctx, opstore.OpRef{EnrolmentID: enrol, OpID: op.opID}, []byte("p"))
		}
		if op.effects > before {
			if !op.delivered[hw] {
				w.violate("TERM-EXEC: op %x ran on %s at activated epoch %s, at which it was never accepted or adopted", op.opID[:2], h.name, hw)
			}
			if op.restamped && !bytes.Equal(op.enrol, h.enrol) {
				w.violate("MINT-EPOCH: op %x minted under an earlier enrolment of %s ran under its newer one", op.opID[:2], h.name)
			}
			w.stats.ran.Add(1)
			w.logf("op %x ran on %s at %s", op.opID[:2], h.name, hw)
		}
	}
}

// pickHost returns a random host.
func (w *fmWorld) pickHost() *fmHost { return w.hosts[w.r.IntN(len(w.hosts))] }

// pickTerm returns a random term (deposed ones included).
func (w *fmWorld) pickTerm() *fmTerm { return w.terms[w.r.IntN(len(w.terms))] }

// step runs one random event.
func (w *fmWorld) step() {
	switch k := w.r.IntN(100); {
	case k < 8 && len(w.terms) < fmMaxTerms:
		w.newTerm()
	case k < 20:
		t := w.current()
		w.evaluate(t, fmProviders[w.r.IntN(len(fmProviders))])
	case k < 24:
		h := w.pickHost()
		if h.pending == 0 {
			w.draw(h)
		} else {
			w.approve(h)
		}
	case k < 30:
		// A re-key in the middle of the term, then the host attested and
		// running again.
		h := w.pickHost()
		w.draw(h)
		w.approve(h)
		if w.attest(w.current(), h) {
			w.mint(w.current(), h)
			// An attempt of the replaced enrolment, re-stamped with the
			// new one, then the host runs what it holds.
			for _, op := range w.ops {
				if op.host == h && !bytes.Equal(op.enrol, h.enrol) && w.r.IntN(2) == 0 {
					w.restamp(w.current(), op)
				}
			}
			w.execute(h)
		}
	case k < 42:
		w.attest(w.current(), w.pickHost())
	case k < 52:
		h := w.pickHost()
		t := w.current()
		if st := w.evaluate(t, h.provider); !st.Held {
			w.activate(h, st.Epoch, st.LogHead.Seq, "term "+strconv.Itoa(t.idx))
		}
	case k < 58:
		// A delayed activation or attestation grant from any term,
		// delivered now.
		if len(w.inflight) > 0 {
			g := w.inflight[w.r.IntN(len(w.inflight))]
			for _, h := range w.hosts {
				if h.provider != g.provider || w.r.IntN(2) == 0 {
					continue
				}
				from := "delayed grant of term " + strconv.Itoa(g.term)
				before := w.stats.activations.Load() + w.stats.attests.Load()
				if w.r.IntN(2) == 0 {
					w.activate(h, g.epoch, g.seq, from)
				} else if w.attestAt(h, g) {
					w.mint(w.terms[g.term], h)
				}
				if w.stats.activations.Load()+w.stats.attests.Load() > before {
					w.stats.delayedApplied.Add(1)
				} else {
					w.stats.delayedRefused.Add(1)
				}
			}
		}
	case k < 72:
		w.mint(w.pickTerm(), w.pickHost())
	case k < 80:
		if len(w.ops) > 0 {
			w.resend(w.pickTerm(), w.ops[w.r.IntN(len(w.ops))])
		}
	case k < 86:
		if len(w.ops) > 0 {
			w.restamp(w.current(), w.ops[w.r.IntN(len(w.ops))])
		}
	case k < 93:
		w.execute(w.pickHost())
	default:
		w.logStep()
	}
}

// quiesce runs the liveness check: the current term brings every host to a
// fresh, running operation.
func (w *fmWorld) quiesce() {
	w.logf("quiesce")
	w.log.setDown(false)
	w.newTerm()
	t := w.current()
	for _, p := range fmProviders {
		if st := w.evaluate(t, p); st.Held {
			w.violate("LIVENESS: the current term is held for %s (%s)", p[:4], st.Reason)
			return
		}
	}
	for _, h := range w.hosts {
		h.pending = 0
		w.draw(h)
		w.approve(h)
		if !h.enrolled {
			w.violate("LIVENESS: %s cannot be enrolled in the current term", h.name)
			return
		}
		if !w.attest(t, h) {
			w.violate("LIVENESS: %s cannot be attested in the current term", h.name)
			return
		}
		op := w.mint(t, h)
		if op == nil || len(op.delivered) == 0 {
			w.violate("LIVENESS: a fresh operation on %s is not accepted in the current term", h.name)
			return
		}
		w.execute(h)
		if op.effects == 0 {
			w.violate("LIVENESS: a fresh operation on %s does not run in the current term", h.name)
			return
		}
	}
	w.checkRevocationsLogged()
}

// runFMSeed runs one seed and returns its failure (empty: none) and trace.
func runFMSeed(t testing.TB, seed uint64, base string, stats *fmStats) (string, []string) {
	dir := filepath.Join(base, "s"+strconv.FormatUint(seed, 10))
	defer func() { _ = os.RemoveAll(dir) }()
	w := newFMWorld(t, seed, dir, stats)
	defer w.close()
	w.newTerm()
	for i := 0; i < fmSteps && w.failed == ""; i++ {
		w.step()
		w.checkLog()
	}
	if w.failed == "" {
		w.quiesce()
	}
	return w.failed, w.trace
}

// TestFencingProtocolModel runs the fencing activation model (see the file
// comment) over many seeds.
func TestFencingProtocolModel(t *testing.T) {
	seeds := uint64(500)
	if testing.Short() {
		seeds = 100
	}
	if v := os.Getenv("VIRTRIGAUD_FENCING_MODEL_SEEDS"); v != "" {
		n, err := strconv.ParseUint(v, 10, 64)
		if err != nil || n == 0 {
			t.Fatalf("VIRTRIGAUD_FENCING_MODEL_SEEDS=%q", v)
		}
		seeds = n
	}
	first := uint64(1)
	if v := os.Getenv("VIRTRIGAUD_FENCING_MODEL_SEED"); v != "" {
		n, err := strconv.ParseUint(v, 10, 64)
		if err != nil {
			t.Fatalf("VIRTRIGAUD_FENCING_MODEL_SEED=%q", v)
		}
		first, seeds = n, 1
	}
	base := journaltest.FastTempDir(t)
	workers := runtime.GOMAXPROCS(0)
	var next atomic.Uint64
	next.Store(first)
	var mu sync.Mutex
	var failSeed uint64
	var failMsg string
	var failTrace []string
	var done atomic.Uint64
	stats := &fmStats{}
	start := time.Now()
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				s := next.Add(1) - 1
				if s >= first+seeds {
					return
				}
				mu.Lock()
				stop := failMsg != ""
				mu.Unlock()
				if stop {
					return
				}
				msg, trace := runFMSeed(t, s, base, stats)
				done.Add(1)
				if msg != "" {
					mu.Lock()
					if failMsg == "" || s < failSeed {
						failSeed, failMsg, failTrace = s, msg, trace
					}
					mu.Unlock()
				}
			}
		}()
	}
	wg.Wait()
	if failMsg != "" {
		t.Fatalf("seed %d: %s\ntrace:\n  %s", failSeed, failMsg, strings.Join(failTrace, "\n  "))
	}
	t.Logf("fencing protocol model: %d seeds PASS in %s", done.Load(), time.Since(start).Round(time.Millisecond))
	t.Logf("exercised: terms %d, enrolments %d, re-keys %d, stale floors redrawn %d, attestations %d, activations %d, "+
		"delayed grants applied %d / refused %d, ops minted %d / accepted %d / ran %d, re-stamps %d / refused %d",
		stats.terms.Load(), stats.enrolments.Load(), stats.rekeys.Load(), stats.staleFloors.Load(), stats.attests.Load(),
		stats.activations.Load(), stats.delayedApplied.Load(), stats.delayedRefused.Load(), stats.minted.Load(), stats.accepted.Load(),
		stats.ran.Load(), stats.restamps.Load(), stats.restampRefused.Load())
	t.Logf("log: object-log seeds %d, outages %d, revocations logged %d / queued %d", stats.objectSeeds.Load(),
		stats.outages.Load(), stats.revLogged.Load(), stats.revQueued.Load())
}
