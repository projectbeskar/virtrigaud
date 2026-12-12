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

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	infrav1alpha1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1alpha1"
	infrav1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/operation"
)

// The clock-floor reset executor: batched requests, the batch's records in
// every log, crash and resume, and its refusals (guards fencing-reset-*,
// fencing-restore-no-open-batch).

// fakeTime is a simulated authenticated time source: the wall clock moved
// by offset, with radius.
type fakeTime struct {
	name   string
	offset time.Duration
	radius time.Duration
	err    error
	// key is the source's public key (default: its name).
	key string
}

// Name implements ResetTimeSource.
func (s *fakeTime) Name() string { return s.name }

// KeyDigest implements ResetTimeSource.
func (s *fakeTime) KeyDigest() []byte {
	d := sha256.Sum256([]byte(cmp.Or(s.key, s.name)))
	return d[:]
}

// ReadTime implements ResetTimeSource.
func (s *fakeTime) ReadTime(context.Context) (TimeReading, error) {
	if s.err != nil {
		return TimeReading{}, s.err
	}
	return TimeReading{Midpoint: time.Now().Add(s.offset), Radius: s.radius}, nil
}

// fakeResetHosts is a simulated host side of the reset: every host's clock
// floor (default a year ahead), a fresh challenge nonce each time (held as
// the host's outstanding RESET challenges), and the reset records each host
// applied.
type fakeResetHosts struct {
	mu     sync.Mutex
	floors map[string]time.Time
	calls  map[string]int
	err    error
	// issued are each host's outstanding challenge nonces (hex).
	issued map[string]map[string]bool
	// applied are the record digests each host applied.
	applied map[string]map[string]bool
	// orders are the orders each host received.
	orders map[string][]ResetOrder
	// resetErr fails every delivery (no verified answer); gone forgets
	// every challenge before a delivery; final refuses every delivery.
	resetErr error
	gone     bool
	final    string
	// last is the digest of the last record each host applied, which its
	// RESET challenge answers report; lastOverride, when set, is reported
	// instead.
	last         map[string][]byte
	lastOverride []byte
	// lose applies a delivery and then loses the host's answer; policy
	// refuses every delivery for good before the host sees it (the reset
	// custody's policy, as HostResets.Reset reports it).
	lose   bool
	policy string
}

// poisoned is the default (poisoned) clock floor of a simulated host.
var poisoned = time.Now().Add(365 * 24 * time.Hour).UTC().Truncate(time.Second)

// testHolder is the holder of the simulated hosts' activated epoch.
var testHolder = bytes.Repeat([]byte{0x5A}, 16)

// ResetTarget implements ResetHosts.
func (h *fakeResetHosts) ResetTarget(_ context.Context, p ProviderRef, host string) (ResetTarget, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.calls == nil {
		h.calls = map[string]int{}
	}
	h.calls[host]++
	if h.err != nil {
		return ResetTarget{}, h.err
	}
	floor, ok := h.floors[host]
	if !ok {
		floor = poisoned
	}
	nonce := make([]byte, 16)
	if _, err := rand.Read(nonce); err != nil {
		return ResetTarget{}, err
	}
	if h.issued == nil {
		h.issued = map[string]map[string]bool{}
	}
	if h.issued[host] == nil {
		h.issued[host] = map[string]bool{}
	}
	h.issued[host][hex.EncodeToString(nonce)] = true
	n := byte(len(host))
	last := h.last[host]
	if h.lastOverride != nil {
		last = h.lastOverride
	}
	return ResetTarget{HostID: p.Namespace + "/" + host, EnrolmentID: testEnrolment(n), ChallengeNonce: nonce, ClockFloor: floor,
		Activated: operation.Epoch{Counter: 3, Holder: testHolder}, HostWall: time.Now(),
		AppliedCeremonyDigest: bytes.Clone(last)}, nil
}

// Reset implements ResetHosts as a host's agent would: a record it applied
// already is applied; one whose challenge it does not hold is gone;
// otherwise the challenge is used and the floor reset.
func (h *fakeResetHosts) Reset(_ context.Context, _ ProviderRef, host string, o ResetOrder) (ResetOutcome, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.orders == nil {
		h.orders = map[string][]ResetOrder{}
	}
	h.orders[host] = append(h.orders[host], o)
	if h.resetErr != nil {
		return ResetOutcome{}, h.resetErr
	}
	if h.policy != "" {
		return ResetOutcome{Final: true, Reason: h.policy}, nil
	}
	sb, digest, err := operation.CeremonyRecordOf(o.Record)
	if err != nil {
		return ResetOutcome{}, err
	}
	m, err := operation.DecodeAuthorityRecord(sb.GetBody())
	if err != nil {
		return ResetOutcome{}, err
	}
	if h.applied == nil {
		h.applied = map[string]map[string]bool{}
	}
	if h.applied[host][hex.EncodeToString(digest)] {
		return ResetOutcome{Applied: true, Reason: "already applied"}, nil
	}
	if h.final != "" {
		return ResetOutcome{Final: true, Reason: h.final}, nil
	}
	if h.gone {
		h.issued[host] = nil
	}
	nonce := hex.EncodeToString(m.GetClockFloorReset().GetChallengeNonce())
	if !h.issued[host][nonce] {
		return ResetOutcome{ChallengeGone: true, Reason: "challenge_unknown"}, nil
	}
	delete(h.issued[host], nonce)
	if h.applied[host] == nil {
		h.applied[host] = map[string]bool{}
	}
	h.applied[host][hex.EncodeToString(digest)] = true
	h.floors[host] = m.GetClockFloorReset().GetResetFloor().AsTime()
	if h.last == nil {
		h.last = map[string][]byte{}
	}
	h.last[host] = bytes.Clone(digest)
	if h.lose {
		return ResetOutcome{}, errors.New("the host's answer was lost")
	}
	return ResetOutcome{Applied: true}, nil
}

// appliedCount is how many reset records host applied.
func (h *fakeResetHosts) appliedCount(host string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.applied[host])
}

// resetFixture is a restore fixture with the reset executor: hosts h-ch (of
// ch) and h-other (of other), two agreeing time sources.
type resetFixture struct {
	*restoreFixture
	hosts  *fakeResetHosts
	times  []*fakeTime
	window time.Duration
	skew   time.Duration
	e      *ResetExecutor
}

// newResetFixture builds the fixture with batch window window.
func newResetFixture(t *testing.T, window time.Duration) *resetFixture {
	t.Helper()
	f := &resetFixture{restoreFixture: newRestoreFixture(t), hosts: &fakeResetHosts{floors: map[string]time.Time{}},
		times:  []*fakeTime{{name: "roughtime-a", radius: time.Second}, {name: "hsm-b", offset: 300 * time.Millisecond, radius: time.Second}},
		window: window}
	f.newHost(f.provider, "h-ch")
	f.newHost(f.other, "h-other")
	f.attach()
	return f
}

// attach gives the fixture's reconciler a reset executor on its restore
// executor (after every start).
func (f *resetFixture) attach() {
	var sources []ResetTimeSource
	for _, s := range f.times {
		sources = append(sources, s)
	}
	f.x.Now = func() time.Time { return time.Now().Add(f.skew) }
	f.e = &ResetExecutor{Restore: f.x, Hosts: f.hosts, Records: f.olog, TimeSources: sources, Window: f.window}
	f.r.Reset = f.e
}

// restart starts a new manager term at the Lease's generation.
func (f *resetFixture) restart() {
	f.start(leaseGen(f.t, f.admin, f.ns))
	f.attach()
}

// fileReset files alice's clock_floor_reset of host on Provider p and has
// bob approve it.
func (f *resetFixture) fileReset(name string, p *infrav1beta1.Provider, host string) *infrav1alpha1.FencingRecoveryRequest {
	f.t.Helper()
	return f.fileResetObserved(name, p, host, poisoned.Add(-time.Hour))
}

// fileResetObserved is fileReset with the floor the request observed.
func (f *resetFixture) fileResetObserved(name string, p *infrav1beta1.Provider, host string,
	observed time.Time) *infrav1alpha1.FencingRecoveryRequest {
	f.t.Helper()
	req := f.file(alice, name, func(r *infrav1alpha1.FencingRecoveryRequest) {
		r.Spec.Action = infrav1alpha1.ActionClockFloorReset
		r.Spec.ProviderRef.Name, r.Spec.ProviderUID = p.Name, string(p.UID)
		r.Spec.Reason = "the host's clock floor was poisoned by a bad NTP server"
		r.Spec.Parameters = &infrav1alpha1.RecoveryParameters{ClockFloorReset: &infrav1alpha1.ClockFloorResetParameters{
			Host: host, ObservedFloor: metav1.NewTime(observed)}}
	})
	f.approve(bob, req, infrav1alpha1.DecisionApprove, nil)
	return req
}

// consume reconciles req until it is consumed (settling the APIService),
// and, with a window under a second, until its batch opens.
func (f *resetFixture) consume(req *infrav1alpha1.FencingRecoveryRequest) *infrav1alpha1.FencingRecoveryRequest {
	f.t.Helper()
	for i := 0; i < 4; i++ {
		require.NoError(f.t, f.reconcile(req))
		req = f.get(req)
		c := execCondition(req)
		switch {
		case c != nil && c.Reason == ReasonAPIServiceSettling:
			f.settle()
			continue
		case c != nil && c.Reason == ReasonBatching && f.window < time.Second && strings.Contains(c.Message, "opens at"):
			continue
		}
		break
	}
	return req
}

// batchIn is the open batch uid's log leaves open (nil when none).
func (f *resetFixture) batchIn(uid string) *GenerationBatchOpen {
	f.t.Helper()
	return openBatchOf(f.logRecords(f.t, uid))
}

// kinds counts the records of each kind in uid's log.
func (f *resetFixture) kinds(uid string) map[LogRecordKind]int {
	f.t.Helper()
	out := map[LogRecordKind]int{}
	for _, r := range f.logRecords(f.t, uid) {
		out[r.Kind]++
	}
	return out
}

// resetRecord is the reset record of request uid in Provider p's log.
func (f *resetFixture) resetRecord(p, uid string) *LogRecord {
	f.t.Helper()
	for _, r := range f.logRecords(f.t, p) {
		if r.Kind == LogRecordClockFloorReset && r.Reset.Request.RequestUID == uid {
			rr := r
			return &rr
		}
	}
	return nil
}

// Two requests consumed within one window are one batch (guard
// fencing-reset-window): nothing opens before the window ends; then one
// batch to generation 2, led by the request with the latest notAfter,
// opens in every log and waits for the ceremony principal; once certified,
// every log advances to 2 and gets the batch's close, each host's Provider's
// log the host's reset record, and the Lease, the floor records, the record
// signing and the grant key move to 2, once. Both requests complete and
// every host waits to be attested at 2.
func TestReset_TwoRequestsOneBatchEndToEnd(t *testing.T) {
	ctx := context.Background()
	f := newResetFixture(t, 10*time.Minute)
	ch, other := string(f.provider.UID), string(f.other.UID)

	r1 := f.consume(f.fileReset("reset-ch", f.provider, "h-ch"))
	require.Equal(t, infrav1alpha1.PhaseApproved, r1.Status.Phase, "%+v", execCondition(r1))
	assert.Equal(t, ReasonBatching, execCondition(r1).Reason, execCondition(r1).Message)
	assert.Equal(t, infrav1alpha1.StepConsumed, r1.Status.Execution.Step)
	h, err := f.auth.RecoveryHistory(ctx, ch)
	require.NoError(t, err)
	assert.True(t, h.Consumed[string(r1.UID)], "consumed in its Provider's log")
	requireEpoch(t, f.auth, ch) // no Provider is held by a reset
	time.Sleep(1100 * time.Millisecond)

	r2 := f.consume(f.fileReset("reset-other", f.other, "h-other"))
	require.Equal(t, ReasonBatching, execCondition(r2).Reason, execCondition(r2).Message)
	assert.Nil(t, f.batchIn(ch), "no batch before the window ends")
	assert.Nil(t, f.batchIn(other))

	// The window ends: one batch of both.
	f.skew = 11 * time.Minute
	require.NoError(t, f.reconcile(r1))
	r1 = f.get(r1)
	require.Equal(t, infrav1alpha1.PhaseAwaitingIssuer, r1.Status.Phase, "%+v", execCondition(r1))
	assert.Contains(t, execCondition(r1).Message, "reset-other", "the lead is the request with the latest notAfter")
	b := f.batchIn(ch)
	require.NotNil(t, b)
	assert.Equal(t, uint64(2), b.Generation)
	assert.Equal(t, string(r2.UID), b.LeadRequestUID)
	assert.ElementsMatch(t, []string{string(r1.UID), string(r2.UID)}, b.RequestUIDs)
	require.NotNil(t, f.batchIn(other))
	assert.True(t, f.batchIn(other).Equal(*b))
	require.ErrorIs(t, f.auth.CheckGrantGeneration(2), ErrGenerationBatchOpen)
	assert.Equal(t, int64(2), r1.Status.Generation.Proposed)

	f.principal(r2, 2)
	require.NoError(t, f.reconcile(r1))
	r1 = f.get(r1)
	require.Equal(t, infrav1alpha1.PhaseCompleted, r1.Status.Phase, "%+v", execCondition(r1))
	assert.Equal(t, infrav1alpha1.StepMarkersGated, r1.Status.Execution.Step)
	require.NoError(t, f.reconcile(r2))
	r2 = f.get(r2)
	require.Equal(t, infrav1alpha1.PhaseCompleted, r2.Status.Phase, "%+v", execCondition(r2))

	assert.Equal(t, uint64(2), leaseGen(t, f.admin, f.ns))
	assert.Equal(t, uint64(2), f.auth.Generation())
	assert.Equal(t, uint64(2), f.custody.RecordGeneration())
	assert.Equal(t, uint64(2), f.custody.AuthorityGeneration())
	assert.Equal(t, 1, f.custody.grantMoves, "the grant key moves once for the batch")
	require.NoError(t, f.auth.CheckGrantGeneration(2))
	for _, u := range []string{ch, other} {
		k := f.kinds(u)
		assert.Equal(t, 1, k[LogRecordGenerationBatchOpen], u)
		assert.Equal(t, 1, k[LogRecordGenerationAdvance], u)
		assert.Equal(t, 1, k[LogRecordGenerationBatchClose], u)
		assert.Equal(t, 1, k[LogRecordClockFloorReset], u, "one reset record per host's Provider")
		fl := floorOf(t, f.admin, f.ns, u)
		assert.Equal(t, uint64(2), fl.generation)
		recs := f.logRecords(t, u)
		assert.Equal(t, recs[len(recs)-1].Position, fl.applied, "the floor record is at the close")
		assert.Equal(t, LogRecordGenerationBatchClose, recs[len(recs)-1].Kind)
		assert.ElementsMatch(t, b.RequestUIDs, recs[len(recs)-1].BatchClose.RequestUIDs)
		for _, r := range recs {
			if r.Kind == LogRecordGenerationAdvance {
				assert.Equal(t, GenerationBatchUID(2), r.Advance.CauseRequestUID,
					"the advance names the batch, never a request a host also resets under")
			}
		}
	}
	rec := f.resetRecord(ch, string(r1.UID))
	require.NotNil(t, rec)
	assert.Equal(t, uint64(2), rec.Generation)
	assert.Equal(t, f.ns+"/h-ch", rec.HostID)
	assert.Equal(t, poisoned, rec.Reset.PreconditionFloor.UTC())
	assert.WithinDuration(t, time.Now().Add(-time.Second), rec.Reset.ResetFloor, 5*time.Second,
		"the reset floor is the earliest authenticated lower bound")
	assert.Equal(t, uint64(1), rec.Reset.GenerationFloor)
	assert.Equal(t, "hsm-b,roughtime-a", rec.Reset.CustodySource)
	assert.Len(t, rec.Reset.Request.Approvals, 2, "the requester and the approver")
	assert.Equal(t, CertDigest(f.custody.f.genSigner(t, 2).cert), rec.Reset.IssuerCertDigest)
	require.NotNil(t, f.resetRecord(other, string(r2.UID)), "the other host's reset record is in its Provider's log")
	assert.Nil(t, f.resetRecord(other, string(r1.UID)))

	for _, name := range []string{"h-ch", "h-other"} {
		c := meta.FindStatusCondition(hostOf(t, f, name).Status.Conditions, HostConditionAwaitingGenerationAttestation)
		require.NotNil(t, c, name)
		assert.Equal(t, metav1.ConditionTrue, c.Status)
	}

	// A new term: both Providers acquire at generation 2.
	require.NoError(t, renew(ctx, f.lock))
	requireEpoch(t, f.auth, ch)
	requireEpoch(t, f.auth, other)
}

// hostOf reads Host name of f's namespace.
func hostOf(t *testing.T, f *resetFixture, name string) *infrav1beta1.Host {
	t.Helper()
	h := &infrav1beta1.Host{}
	require.NoError(t, f.cl.Get(context.Background(), client.ObjectKey{Namespace: f.ns, Name: name}, h))
	return h
}

// errCrash stops the executor as a crash would.
var errCrash = errors.New("crash")

// The executor stops (as a crash would) after every step in turn and a
// restarted manager resumes from the logs: every log ends with exactly one
// open, one advance, one close and the host's one reset record; the Lease,
// the record signing and the grant key are at 2; both Providers acquire.
func TestReset_CrashAtEveryStepResumes(t *testing.T) {
	type stopAt struct {
		name  string
		reset resetPoint
		point restorePoint
	}
	stops := []stopAt{
		{"after consume", resetAfterConsume, 0}, {"after the first open", resetAfterOpen, 0},
		{"after certify", resetAfterCertify, 0}, {"after the first advance", resetAfterAdvance, 0},
		{"after the reset record", resetAfterReset, 0}, {"after the first close", resetAfterClose, 0},
		{"after the floor records", 0, pointAfterFloors}, {"after the Lease", 0, pointAfterLease},
		{"after the move", resetAfterMove, 0}, {"after the grant key", resetAfterGrant, 0},
	}
	for _, s := range stops {
		t.Run(s.name, func(t *testing.T) {
			ctx := context.Background()
			f := newResetFixture(t, time.Nanosecond)
			ch, other := string(f.provider.UID), string(f.other.UID)
			stopped := false
			arm := func() {
				f.e.hook = func(p resetPoint) error {
					if !stopped && s.reset != 0 && p == s.reset {
						stopped = true
						return errCrash
					}
					return nil
				}
				f.x.hook = func(p restorePoint) error {
					if !stopped && s.point != 0 && p == s.point {
						stopped = true
						return errCrash
					}
					return nil
				}
			}
			arm()
			req := f.fileReset("reset", f.provider, "h-ch")
			certified := false
			for i := 0; i < 12; i++ {
				err := f.reconcile(req)
				if err != nil && errors.Is(err, errRestoreStopped) {
					require.True(t, stopped)
					f.restart()
					arm()
					continue
				}
				req = f.get(req)
				if req.Status.Phase == infrav1alpha1.PhaseCompleted {
					break
				}
				c := execCondition(req)
				switch {
				case c != nil && c.Reason == ReasonAPIServiceSettling:
					f.settle()
				case req.Status.Phase == infrav1alpha1.PhaseAwaitingIssuer && !certified:
					f.principal(req, 2)
					certified = true
				}
			}
			require.Equal(t, infrav1alpha1.PhaseCompleted, req.Status.Phase, "%+v", execCondition(req))
			require.True(t, stopped, "the executor stopped at the point")
			assert.Equal(t, uint64(2), leaseGen(t, f.admin, f.ns))
			assert.Equal(t, uint64(2), f.custody.RecordGeneration())
			assert.Equal(t, uint64(2), f.custody.AuthorityGeneration())
			for _, u := range []string{ch, other} {
				k := f.kinds(u)
				assert.Equal(t, 1, k[LogRecordGenerationBatchOpen], u)
				assert.Equal(t, 1, k[LogRecordGenerationAdvance], u)
				assert.Equal(t, 1, k[LogRecordGenerationBatchClose], u)
				assert.Equal(t, uint64(2), floorOf(t, f.admin, f.ns, u).generation)
			}
			assert.Equal(t, 1, f.kinds(ch)[LogRecordRequestConsumed], "consumed once, in its Provider's log")
			assert.Zero(t, f.kinds(other)[LogRecordRequestConsumed])
			assert.Equal(t, 1, f.kinds(ch)[LogRecordClockFloorReset])
			assert.Zero(t, f.kinds(other)[LogRecordClockFloorReset])
			require.NoError(t, renew(ctx, f.lock))
			requireEpoch(t, f.auth, ch)
			requireEpoch(t, f.auth, other)
		})
	}
}

// A second request approved while a batch is open is neither consumed nor
// batched; it waits for the next batch (guard fencing-reset-one-batch). A
// restore request is not consumed while the batch is open either (guard
// fencing-restore-no-open-batch).
func TestReset_SecondBatchWaits(t *testing.T) {
	ctx := context.Background()
	f := newResetFixture(t, time.Nanosecond)
	ch := string(f.provider.UID)
	r1 := f.consume(f.fileReset("reset-1", f.provider, "h-ch"))
	require.Equal(t, infrav1alpha1.PhaseAwaitingIssuer, r1.Status.Phase, "%+v", execCondition(r1))
	require.NotNil(t, f.batchIn(ch))

	r2 := f.consume(f.fileReset("reset-2", f.other, "h-other"))
	require.Equal(t, infrav1alpha1.PhaseApproved, r2.Status.Phase, "%+v", execCondition(r2))
	c := execCondition(r2)
	require.NotNil(t, c)
	assert.Equal(t, ReasonBatching, c.Reason)
	assert.Contains(t, c.Message, "generation batch 2 is open")
	h, err := f.auth.RecoveryHistory(ctx, string(f.other.UID))
	require.NoError(t, err)
	assert.False(t, h.Consumed[string(r2.UID)], "not consumed while another batch is open")
	assert.Equal(t, []string{string(r1.UID)}, f.batchIn(ch).RequestUIDs)

	restore := f.file(alice, "restore", nil)
	f.approve(bob, restore, infrav1alpha1.DecisionApprove, nil)
	require.NoError(t, f.reconcile(restore))
	restore = f.get(restore)
	require.Equal(t, infrav1alpha1.PhaseApproved, restore.Status.Phase)
	rc := execCondition(restore)
	require.NotNil(t, rc)
	assert.Equal(t, ReasonPreconditionFailed, rc.Reason)
	assert.Contains(t, rc.Message, "generation batch 2")
}

// A batch whose lead expires before the ceremony principal certifies its
// generation is abandoned in every log: nothing was written at it, the grant
// gate opens, and the request expires (guard
// fencing-reset-abandon-on-failure). A consumed request whose batch never
// opened by its notAfter expires (guard fencing-reset-pending-expires).
func TestReset_ExpiryAbandons(t *testing.T) {
	ctx := context.Background()
	f := newResetFixture(t, time.Nanosecond)
	ch, other := string(f.provider.UID), string(f.other.UID)
	req := f.consume(f.fileReset("reset", f.provider, "h-ch"))
	require.Equal(t, infrav1alpha1.PhaseAwaitingIssuer, req.Status.Phase, "%+v", execCondition(req))
	f.skew = 2 * time.Hour
	require.NoError(t, f.reconcile(req))
	req = f.get(req)
	require.Equal(t, infrav1alpha1.PhaseExpired, req.Status.Phase, "%+v", execCondition(req))
	for _, u := range []string{ch, other} {
		assert.Nil(t, f.batchIn(u), "the batch is closed")
		assert.Equal(t, 1, f.kinds(u)[LogRecordGenerationBatchClose])
		assert.Zero(t, f.kinds(u)[LogRecordGenerationAdvance], "nothing at the batch's generation")
	}
	f.auth.noteBatch(ch, f.logRecords(t, ch))
	f.auth.noteBatch(other, f.logRecords(t, other))
	require.NoError(t, f.auth.CheckGrantGeneration(2))
	assert.Equal(t, uint64(1), leaseGen(t, f.admin, f.ns))

	// Consumed, but the window outlived its notAfter.
	f.skew = 0
	f.window = 30 * time.Minute
	f.e.Window = f.window
	late := f.consume(f.fileReset("late", f.other, "h-other"))
	require.Equal(t, ReasonBatching, execCondition(late).Reason, execCondition(late).Message)
	h, err := f.auth.RecoveryHistory(ctx, other)
	require.NoError(t, err)
	require.True(t, h.Consumed[string(late.UID)])
	f.skew = 2 * time.Hour
	require.NoError(t, f.reconcile(late))
	late = f.get(late)
	assert.Equal(t, infrav1alpha1.PhaseExpired, late.Status.Phase, "%+v", execCondition(late))
	assert.Equal(t, 1, f.kinds(other)[LogRecordGenerationBatchOpen], "no batch opens for it (only the first, abandoned)")
}

// The refusals before a request is consumed: a host of another Provider, a
// host whose floor is not ahead of the authenticated time or is below the
// floor the request observed are final; time sources that disagree or are
// imprecise, a held fencing Provider and a restore in progress wait (guards
// fencing-reset-host-of-provider, -floor-ahead, -observed-floor,
// -time-agreement, -time-radius, -others-healthy, -no-restore). An
// unauthorised requester and an expired request are refused by the
// evaluation.
func TestReset_Refusals(t *testing.T) {
	ctx := context.Background()
	f := newResetFixture(t, time.Hour)
	ch := string(f.provider.UID)
	observed := poisoned.Add(-time.Hour)
	final := func(name string, p *infrav1beta1.Provider, host, want string) {
		t.Helper()
		req := f.consume(f.fileResetObserved(name, p, host, observed))
		require.Equal(t, infrav1alpha1.PhaseRejected, req.Status.Phase, "%s: %+v", name, execCondition(req))
		c := execCondition(req)
		require.NotNil(t, c)
		assert.Equal(t, ReasonPreconditionFailed, c.Reason)
		assert.Contains(t, c.Message, want, name)
	}
	waits := func(name string, p *infrav1beta1.Provider, host, want string) *infrav1alpha1.FencingRecoveryRequest {
		t.Helper()
		req := f.consume(f.fileReset(name, p, host))
		require.Equal(t, infrav1alpha1.PhaseApproved, req.Status.Phase, "%s: %+v", name, execCondition(req))
		c := execCondition(req)
		require.NotNil(t, c)
		assert.Equal(t, ReasonPreconditionFailed, c.Reason)
		assert.Contains(t, c.Message, want, name)
		h, err := f.auth.RecoveryHistory(ctx, string(p.UID))
		require.NoError(t, err)
		assert.False(t, h.Consumed[string(req.UID)], name+": not consumed")
		return req
	}
	final("foreign-host", f.provider, "h-other", "is not a Host of Provider")
	final("no-host", f.provider, "h-none", "does not exist")
	f.hosts.floors["h-ch"] = time.Now().UTC()
	observed = time.Now().Add(-time.Hour)
	final("not-ahead", f.provider, "h-ch", "nothing to reset")
	observed = poisoned.Add(-time.Hour)
	f.hosts.floors["h-ch"] = poisoned.Add(-2 * time.Hour)
	final("below-observed", f.provider, "h-ch", "below the floor the request observed")
	delete(f.hosts.floors, "h-ch")

	f.times[1].offset = time.Minute
	waits("disagree", f.provider, "h-ch", "disagree")
	f.times[1].offset, f.times[1].radius = 0, time.Minute
	waits("imprecise", f.provider, "h-ch", "radius")
	f.times[1].radius = time.Second
	f.hosts.err = errors.New("the agent is unreachable")
	waits("unreachable", f.provider, "h-ch", "unreachable")
	f.hosts.err = nil

	// A held fencing Provider (its log jammed) keeps every reset waiting.
	other := string(f.other.UID)
	head := floorOf(t, f.admin, f.ns, other).applied
	marker := f.log.srv.PutDeleteMarker(f.log.key(other, head.Next()))
	waits("held", f.provider, "h-ch", "held for an authority log reason")
	require.True(t, f.log.srv.RemoveVersion(f.log.key(other, head.Next()), marker))

	// A restore in progress.
	restore := f.file(alice, "restore", nil)
	f.approve(bob, restore, infrav1alpha1.DecisionApprove, nil)
	f.settle()
	require.NoError(t, f.reconcile(restore))
	require.Equal(t, infrav1alpha1.PhaseAwaitingIssuer, f.get(restore).Status.Phase, "%+v", execCondition(f.get(restore)))
	waits("restoring", f.other, "h-other", "restore ceremony")
	_ = ch
}

// An unauthorised requester is rejected, and an expired request expires,
// before the executor reads any host or log.
func TestReset_UnauthorisedAndExpired(t *testing.T) {
	ctx := context.Background()
	f := newResetFixture(t, time.Hour)
	erin := testUser{name: "erin", uid: "uid-erin"}
	_, err := f.admin.RbacV1().Roles(f.ns).Create(ctx, &rbacv1.Role{
		ObjectMeta: metav1.ObjectMeta{Name: "file-only"},
		Rules: []rbacv1.PolicyRule{{APIGroups: []string{infrav1alpha1.GroupVersion.Group},
			Resources: []string{RecoveryRequestResource}, Verbs: []string{"create", "get"}}},
	}, metav1.CreateOptions{})
	require.NoError(t, err)
	_, err = f.admin.RbacV1().RoleBindings(f.ns).Create(ctx, roleBindingFor("file-only", "file-only", erin.name), metav1.CreateOptions{})
	require.NoError(t, err)
	time.Sleep(1100 * time.Millisecond)
	denied := f.file(erin, "denied", func(r *infrav1alpha1.FencingRecoveryRequest) {
		r.Spec.Action = infrav1alpha1.ActionClockFloorReset
		r.Spec.Parameters = &infrav1alpha1.RecoveryParameters{ClockFloorReset: &infrav1alpha1.ClockFloorResetParameters{
			Host: "h-ch", ObservedFloor: metav1.NewTime(poisoned.Add(-time.Hour))}}
	})
	require.NoError(t, f.reconcile(denied))
	denied = f.get(denied)
	assert.Equal(t, infrav1alpha1.PhaseRejected, denied.Status.Phase)
	assert.Equal(t, ReasonRequesterNotAuthorized, meta.FindStatusCondition(denied.Status.Conditions, RecoveryConditionApproved).Reason)

	expired := f.fileReset("expired", f.provider, "h-ch")
	f.r.Now = func() time.Time { return time.Now().Add(2 * time.Hour) }
	require.NoError(t, f.reconcile(expired))
	expired = f.get(expired)
	assert.Equal(t, infrav1alpha1.PhaseExpired, expired.Status.Phase)
	assert.Zero(t, f.hosts.calls["h-ch"], "no host is challenged for a refused request")
}

// The authenticated floor is the earliest lower bound of agreeing readings
// within the radius bound, named by the sorted source names.
func TestReset_AuthenticatedFloor(t *testing.T) {
	ctx := context.Background()
	a := &fakeTime{name: "roughtime-a", radius: time.Second}
	b := &fakeTime{name: "hsm-b", offset: 1500 * time.Millisecond, radius: 500 * time.Millisecond}
	e := &ResetExecutor{TimeSources: []ResetTimeSource{a, b}}
	floor, src, err := e.authenticatedFloor(ctx)
	require.NoError(t, err)
	assert.Equal(t, "hsm-b,roughtime-a", src.names)
	assert.Equal(t, []string{hex.EncodeToString(b.KeyDigest()), hex.EncodeToString(a.KeyDigest())}, src.keys,
		"the key digests in the order of the names")
	assert.WithinDuration(t, time.Now().Add(-time.Second), floor, 200*time.Millisecond, "a's lower bound is the earlier")
	b.offset = 5 * time.Second
	_, _, err = e.authenticatedFloor(ctx)
	require.ErrorContains(t, err, "disagree")
	b.offset, b.radius = 0, 11*time.Second
	_, _, err = e.authenticatedFloor(ctx)
	require.ErrorContains(t, err, "radius")
	_, _, err = (&ResetExecutor{TimeSources: []ResetTimeSource{&fakeTime{name: "Bad Name"}}}).authenticatedFloor(ctx)
	require.Error(t, err)
	_, _, err = (&ResetExecutor{TimeSources: []ResetTimeSource{&fakeTime{name: "a", err: fmt.Errorf("down")}}}).authenticatedFloor(ctx)
	require.ErrorContains(t, err, "down")
}

// Past the batch's generation advance, a request whose authenticated time
// cannot be read is retried MaxResetTimeAttempts times, then left out with
// the reason; the batch closes without it and the authority moves on, so
// no fencing Provider stays held for a time source that stays down (guard
// fencing-reset-time-gives-up).
func TestReset_TimeDownPastAdvanceLeavesRequestOut(t *testing.T) {
	f := newResetFixture(t, time.Nanosecond)
	ch, other := string(f.provider.UID), string(f.other.UID)
	req := f.consume(f.fileReset("reset", f.provider, "h-ch"))
	require.Equal(t, infrav1alpha1.PhaseAwaitingIssuer, req.Status.Phase, "%+v", execCondition(req))
	f.principal(req, 2)
	f.times[1].err = errors.New("source down")
	for i := 1; i < MaxResetTimeAttempts; i++ {
		_ = f.reconcile(req)
		req = f.get(req)
		require.Equal(t, infrav1alpha1.PhaseExecuting, req.Status.Phase, "attempt %d: %+v", i, execCondition(req))
		assert.Contains(t, execCondition(req).Message, "source down")
		assert.Equal(t, 1, f.kinds(ch)[LogRecordGenerationAdvance], "past the commit point")
		assert.NotNil(t, f.batchIn(ch), "the batch stays open while it retries")
	}
	_ = f.reconcile(req)
	req = f.get(req)
	require.Equal(t, infrav1alpha1.PhaseFailed, req.Status.Phase, "%+v", execCondition(req))
	assert.Contains(t, execCondition(req).Message, "could not be read")
	for _, u := range []string{ch, other} {
		assert.Nil(t, f.batchIn(u), "the batch is closed")
		assert.Zero(t, f.kinds(u)[LogRecordClockFloorReset])
		recs := f.logRecords(t, u)
		require.Equal(t, LogRecordGenerationBatchClose, recs[len(recs)-1].Kind)
		assert.Empty(t, recs[len(recs)-1].BatchClose.RequestUIDs)
	}
	assert.Equal(t, uint64(2), leaseGen(t, f.admin, f.ns), "the authority moved to the batch's generation")
	require.NoError(t, f.auth.CheckGrantGeneration(2))
}

// A checkpoint carries every closed batch (its open and its close), so a
// request a closed batch names, whose status write never landed, is ended
// as the batch ended it once the batch's records lie behind a checkpoint:
// Completed, and never batched again (guard
// fencing-batch-finished-carried). A checkpoint that drops a finished batch
// does not verify.
func TestReset_FinishedBatchCarriedByCheckpoint(t *testing.T) {
	ctx := context.Background()
	f := newResetFixture(t, time.Nanosecond)
	ch, other := string(f.provider.UID), string(f.other.UID)
	req := f.consume(f.fileReset("reset", f.provider, "h-ch"))
	require.Equal(t, infrav1alpha1.PhaseAwaitingIssuer, req.Status.Phase, "%+v", execCondition(req))
	f.principal(req, 2)
	require.NoError(t, f.reconcile(req))
	req = f.get(req)
	require.Equal(t, infrav1alpha1.PhaseCompleted, req.Status.Phase, "%+v", execCondition(req))

	// Every record of the batch lies behind a checkpoint.
	require.NoError(t, renew(ctx, f.lock))
	f.auth.cfg.CheckpointEvery = 1
	requireEpoch(t, f.auth, ch)
	requireEpoch(t, f.auth, other)
	f.auth.cfg.CheckpointEvery = DefaultCheckpointEvery
	for _, u := range []string{ch, other} {
		recs := f.logRecords(t, u)
		require.Equal(t, LogRecordCheckpoint, recs[0].Kind, u)
		for _, r := range recs[1:] {
			assert.False(t, batchRecordKind(r.Kind), "every batch record lies behind the checkpoint")
		}
		fb := recs[0].Checkpoint.FinishedBatches
		require.Len(t, fb, 1, u)
		assert.Equal(t, uint64(2), fb[0].Open.Generation)
		assert.Equal(t, []string{string(req.UID)}, fb[0].Close.RequestUIDs)
		assert.Equal(t, uint64(2), highestBatchGeneration(recs), "the batch's generation is not forgotten")
	}

	// A status that says otherwise (a write that never landed).
	req.Status.Phase = infrav1alpha1.PhaseExecuting
	require.NoError(t, f.cl.Status().Update(ctx, req))
	f.restart()
	require.NoError(t, f.reconcile(req))
	req = f.get(req)
	require.Equal(t, infrav1alpha1.PhaseCompleted, req.Status.Phase, "%+v", execCondition(req))
	for _, u := range []string{ch, other} {
		assert.Nil(t, f.batchIn(u), "no new batch opens for a request a closed batch carried out")
		assert.Zero(t, f.kinds(u)[LogRecordGenerationBatchOpen])
	}

	// A checkpoint that drops the finished batch does not verify.
	recs := f.logRecords(t, other)
	forged := checkpointOf(recs)
	require.Len(t, forged.FinishedBatches, 1)
	forged.FinishedBatches = nil
	_, err := f.olog.Append(ctx, LogRecord{Kind: LogRecordCheckpoint, InstallID: testInstallHex, ProviderUID: other,
		Position: recs[len(recs)-1].Position.Next(), Generation: 2, TermNonce: testNonce, Checkpoint: &forged})
	require.NoError(t, err)
	_, err = f.log.readAll(t, other)
	require.ErrorIs(t, err, ErrLogJammed, "a checkpoint that drops a finished batch is a jam")
}

// A reset executor reads at least two independent time sources of
// distinct names; a single one only when explicitly allowed (development
// and test installs) (guard fencing-reset-two-sources).
func TestReset_ExecutorNeedsTwoTimeSources(t *testing.T) {
	a, b := &fakeTime{name: "roughtime-a"}, &fakeTime{name: "hsm-b"}
	incomplete := "restore executor:"
	for name, tc := range map[string]struct {
		sources []ResetTimeSource
		single  bool
		want    string
	}{
		"one source":              {[]ResetTimeSource{a}, false, "at least 2 independent sources"},
		"one name twice":          {[]ResetTimeSource{a, &fakeTime{name: "roughtime-a"}}, false, "the same name"},
		"one key twice":           {[]ResetTimeSource{a, &fakeTime{name: "hsm-b", key: "roughtime-a"}}, false, "the same key"},
		"one source when allowed": {[]ResetTimeSource{a}, true, incomplete},
		"two sources":             {[]ResetTimeSource{a, b}, false, incomplete},
	} {
		t.Run(name, func(t *testing.T) {
			e := &ResetExecutor{Restore: &RestoreExecutor{}, Hosts: &fakeResetHosts{}, Records: &ObjectLog{}, TimeSources: tc.sources,
				AllowSingleTimeSource: tc.single}
			require.ErrorContains(t, e.check(), tc.want)
		})
	}
}

// runToAdvance files and consumes a reset of h-ch and certifies its batch's
// generation 2 (the batch window is a nanosecond), ready to pass its
// advance at the next reconcile.
func (f *resetFixture) runToAdvance(t *testing.T) *infrav1alpha1.FencingRecoveryRequest {
	t.Helper()
	req := f.consume(f.fileReset("reset", f.provider, "h-ch"))
	require.Equal(t, infrav1alpha1.PhaseAwaitingIssuer, req.Status.Phase, "%+v", execCondition(req))
	f.principal(req, 2)
	return req
}

// The RESET grant is delivered from the stored record: the host applies it
// once, the order carries the exact stored record read back from the log,
// the host's activated epoch and the Provider's namespace; a delivery that
// gets no verified answer is retried, and the existing record's grant is
// delivered again rather than a new record written (guard
// fencing-reset-record-read).
func TestReset_DeliversTheStoredRecord(t *testing.T) {
	ctx := context.Background()
	f := newResetFixture(t, time.Nanosecond)
	ch := string(f.provider.UID)
	req := f.runToAdvance(t)
	f.hosts.resetErr = errors.New("the host did not answer")
	require.Error(t, f.reconcile(req), "transient")
	req = f.get(req)
	require.Equal(t, infrav1alpha1.PhaseExecuting, req.Status.Phase, "%+v", execCondition(req))
	assert.Contains(t, execCondition(req).Message, "did not answer")
	assert.Equal(t, 1, f.kinds(ch)[LogRecordClockFloorReset])

	f.hosts.resetErr = nil
	require.NoError(t, f.reconcile(req))
	req = f.get(req)
	require.Equal(t, infrav1alpha1.PhaseCompleted, req.Status.Phase, "%+v", execCondition(req))
	assert.Equal(t, 1, f.kinds(ch)[LogRecordClockFloorReset], "the existing record's grant is delivered again")
	assert.Equal(t, 1, f.hosts.appliedCount("h-ch"))
	rec := f.resetRecord(ch, string(req.UID))
	require.NotNil(t, rec)
	orders := f.hosts.orders["h-ch"]
	require.Len(t, orders, 2)
	stored, err := f.olog.RecordBlob(ctx, ch, rec.Position)
	require.NoError(t, err)
	for _, o := range orders {
		assert.Equal(t, stored, o.Record, "the exact stored record")
		assert.Equal(t, f.ns, o.TargetNamespace)
		assert.Equal(t, operation.Epoch{Counter: 3, Holder: testHolder}, o.Epoch)
		assert.WithinDuration(t, rec.Reset.ResetFloor, o.CustodyTime, 5*time.Second)
	}
	recs := f.logRecords(t, ch)
	assert.ElementsMatch(t, []string{string(req.UID)}, recs[len(recs)-1].BatchClose.RequestUIDs)

	// Only a reset record of the batch's generation is read.
	var adv LogRecord
	for _, r := range recs {
		if r.Kind == LogRecordGenerationAdvance {
			adv = r
		}
	}
	_, err = f.olog.ResetRecord(ctx, ch, 2, adv.Position)
	require.ErrorIs(t, err, errNoResetRecord)
	_, err = f.olog.ResetRecord(ctx, ch, 3, rec.Position)
	require.ErrorIs(t, err, errNoResetRecord)
}

// A host whose challenge is gone before its grant arrives is recorded again
// with a new challenge, and resets with it; one whose challenge is always
// gone is left out after MaxResetRecords records, and the batch closes
// without it (guard fencing-reset-record-again).
func TestReset_ChallengeGoneRecordsAgain(t *testing.T) {
	f := newResetFixture(t, time.Nanosecond)
	ch := string(f.provider.UID)
	req := f.runToAdvance(t)
	f.hosts.gone = true
	require.Error(t, f.reconcile(req), "transient")
	assert.Equal(t, infrav1alpha1.PhaseExecuting, f.get(req).Status.Phase)
	f.hosts.gone = false
	require.NoError(t, f.reconcile(req))
	req = f.get(req)
	require.Equal(t, infrav1alpha1.PhaseCompleted, req.Status.Phase, "%+v", execCondition(req))
	assert.Equal(t, 2, f.kinds(ch)[LogRecordClockFloorReset], "recorded again with a new challenge")
	assert.Equal(t, 1, f.hosts.appliedCount("h-ch"))

	g := newResetFixture(t, time.Nanosecond)
	ch = string(g.provider.UID)
	req = g.runToAdvance(t)
	g.hosts.gone = true
	for i := 0; i < MaxResetRecords; i++ {
		require.Error(t, g.reconcile(req), "transient")
		require.Equal(t, infrav1alpha1.PhaseExecuting, g.get(req).Status.Phase, "run %d", i)
	}
	require.NoError(t, g.reconcile(req))
	req = g.get(req)
	require.Equal(t, infrav1alpha1.PhaseFailed, req.Status.Phase, "%+v", execCondition(req))
	assert.Contains(t, execCondition(req).Message, "was gone before its grant arrived")
	assert.Equal(t, MaxResetRecords, g.kinds(ch)[LogRecordClockFloorReset])
	assert.Zero(t, g.hosts.appliedCount("h-ch"))
	recs := g.logRecords(t, ch)
	require.Equal(t, LogRecordGenerationBatchClose, recs[len(recs)-1].Kind)
	assert.Empty(t, recs[len(recs)-1].BatchClose.RequestUIDs, "a host that did not apply its reset is not named")
}

// A host that refuses its RESET grant for good, or that never answers, is
// left out with the reason; the batch closes without it.
func TestReset_RefusedOrSilentHostLeftOut(t *testing.T) {
	f := newResetFixture(t, time.Nanosecond)
	ch := string(f.provider.UID)
	req := f.runToAdvance(t)
	f.hosts.final = "REQUEST_CONSUMED"
	require.NoError(t, f.reconcile(req))
	req = f.get(req)
	require.Equal(t, infrav1alpha1.PhaseFailed, req.Status.Phase, "%+v", execCondition(req))
	assert.Contains(t, execCondition(req).Message, "REQUEST_CONSUMED")
	recs := f.logRecords(t, ch)
	require.Equal(t, LogRecordGenerationBatchClose, recs[len(recs)-1].Kind)
	assert.Empty(t, recs[len(recs)-1].BatchClose.RequestUIDs)

	g := newResetFixture(t, time.Nanosecond)
	req = g.runToAdvance(t)
	g.hosts.resetErr = errors.New("unreachable")
	for i := 1; i < MaxResetDeliveryAttempts; i++ {
		_ = g.reconcile(req)
		require.Equal(t, infrav1alpha1.PhaseExecuting, g.get(req).Status.Phase, "attempt %d", i)
	}
	_ = g.reconcile(req)
	req = g.get(req)
	require.Equal(t, infrav1alpha1.PhaseFailed, req.Status.Phase, "%+v", execCondition(req))
	assert.Contains(t, execCondition(req).Message, "could not be delivered")

	// A host that cannot be challenged past the advance is retried too.
	k := newResetFixture(t, time.Nanosecond)
	req = k.runToAdvance(t)
	k.hosts.err = errors.New("no RESET challenge")
	for i := 1; i < MaxResetDeliveryAttempts; i++ {
		_ = k.reconcile(req)
		require.Equal(t, infrav1alpha1.PhaseExecuting, k.get(req).Status.Phase, "attempt %d", i)
	}
	_ = k.reconcile(req)
	req = k.get(req)
	require.Equal(t, infrav1alpha1.PhaseFailed, req.Status.Phase, "%+v", execCondition(req))
	assert.Contains(t, execCondition(req).Message, "no RESET challenge")
}

// A host that applied its reset but whose answer was lost, retried once the
// reset custody's policy refuses the record's grant (the host's floor is no
// longer the record's precondition floor), is applied: its verified RESET
// challenge answer names the record as the last ceremony it applied, no
// grant is minted again, and the batch's close names the request (guard
// fencing-reset-applied-digest). A host that reports another digest is not
// applied: the policy refusal leaves the request out.
func TestReset_LostAnswerAppliedByDigest(t *testing.T) {
	f := newResetFixture(t, time.Nanosecond)
	ch := string(f.provider.UID)
	req := f.runToAdvance(t)
	f.hosts.lose = true
	require.Error(t, f.reconcile(req), "transient: the answer was lost")
	req = f.get(req)
	require.Equal(t, infrav1alpha1.PhaseExecuting, req.Status.Phase, "%+v", execCondition(req))
	require.Equal(t, 1, f.hosts.appliedCount("h-ch"), "the host applied the reset")

	f.hosts.lose, f.hosts.policy = false, "the reset custody's policy refuses the reset: the host's floor is not ahead"
	n := len(f.hosts.orders["h-ch"])
	require.NoError(t, f.reconcile(req))
	req = f.get(req)
	require.Equal(t, infrav1alpha1.PhaseCompleted, req.Status.Phase, "%+v", execCondition(req))
	assert.Len(t, f.hosts.orders["h-ch"], n, "no RESET grant is minted again")
	assert.Equal(t, 1, f.kinds(ch)[LogRecordClockFloorReset])
	recs := f.logRecords(t, ch)
	require.Equal(t, LogRecordGenerationBatchClose, recs[len(recs)-1].Kind)
	assert.Equal(t, []string{string(req.UID)}, recs[len(recs)-1].BatchClose.RequestUIDs, "the close names the request")

	// Another digest (another record, or one for another host) is not the
	// request's: the policy refusal leaves the request out.
	g := newResetFixture(t, time.Nanosecond)
	ch = string(g.provider.UID)
	req = g.runToAdvance(t)
	g.hosts.lose = true
	require.Error(t, g.reconcile(req), "transient: the answer was lost")
	g.hosts.lose, g.hosts.policy = false, "the reset custody's policy refuses the reset"
	g.hosts.lastOverride = bytes.Repeat([]byte{0xAB}, 32)
	require.NoError(t, g.reconcile(req))
	req = g.get(req)
	require.Equal(t, infrav1alpha1.PhaseFailed, req.Status.Phase, "%+v", execCondition(req))
	assert.Contains(t, execCondition(req).Message, "policy refuses")
	recs = g.logRecords(t, ch)
	require.Equal(t, LogRecordGenerationBatchClose, recs[len(recs)-1].Kind)
	assert.Empty(t, recs[len(recs)-1].BatchClose.RequestUIDs)
}

// appliedResetRecord matches the reported digest against the request's
// records for the answering host enrolment only.
func TestReset_AppliedResetRecordBinding(t *testing.T) {
	d := bytes.Repeat([]byte{7}, 32)
	rec := LogRecord{Digest: hex.EncodeToString(d), HostID: "ns/h", EnrolmentID: testEnrolment(1)}
	target := ResetTarget{HostID: "ns/h", EnrolmentID: testEnrolment(1), AppliedCeremonyDigest: d}
	assert.True(t, appliedResetRecord([]LogRecord{rec}, target))
	for name, mut := range map[string]func(*ResetTarget){
		"no digest":       func(x *ResetTarget) { x.AppliedCeremonyDigest = nil },
		"short digest":    func(x *ResetTarget) { x.AppliedCeremonyDigest = d[:31] },
		"other digest":    func(x *ResetTarget) { x.AppliedCeremonyDigest = bytes.Repeat([]byte{8}, 32) },
		"other host":      func(x *ResetTarget) { x.HostID = "ns/other" },
		"other enrolment": func(x *ResetTarget) { x.EnrolmentID = testEnrolment(2) },
	} {
		x := target
		mut(&x)
		assert.False(t, appliedResetRecord([]LogRecord{rec}, x), name)
	}
	assert.False(t, appliedResetRecord(nil, target), "no record")
}
