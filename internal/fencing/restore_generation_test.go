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
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	infrav1alpha1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1alpha1"
	infrav1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/operation"
)

// The attestation of every host at a new generation after a restore
// ceremony (guards fencing-gen-attest-*, fencing-ceremony-record-at-generation).

// staticRecords answers every Provider's ceremony record with its uid's
// bytes, or fails.
type staticRecords struct {
	calls int
	fail  bool
}

func (s *staticRecords) CeremonyRecord(_ context.Context, providerUID string, _ uint64, _ LogPosition) ([]byte, error) {
	s.calls++
	if s.fail {
		return nil, errors.New("the log is unavailable")
	}
	return []byte("record of " + providerUID), nil
}

// genDriver is a driver at generation g over hosts h1, h2 and h3 of Provider
// p (h3 excluded) with a fixed clock, burst 2, one token a second and a
// 5-second first back-off, on a fake client holding the Hosts and a
// Completed request listing them.
func genDriver(t *testing.T, g uint64) (*GenerationDriver, *time.Time, client.Client, *staticRecords) {
	t.Helper()
	p := ProviderRef{Namespace: "ns", Name: "p", UID: "p-uid"}
	req := &infrav1alpha1.FencingRecoveryRequest{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "restore"},
		Status: infrav1alpha1.FencingRecoveryRequestStatus{Phase: infrav1alpha1.PhaseCompleted}}
	objs := []client.Object{req}
	var hosts []CeremonyHost
	for _, name := range []string{"h1", "h2", "h3"} {
		objs = append(objs, &infrav1beta1.Host{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: name},
			Spec: infrav1beta1.HostSpec{ProviderRef: infrav1beta1.LocalObjectReference{Name: "p"}}})
		hosts = append(hosts, CeremonyHost{Provider: p, Namespace: "ns", Name: name, Excluded: name == "h3"})
	}
	st, n := hostStatuses(hosts)
	require.Zero(t, n)
	req.Status.Hosts = st
	c := fake.NewClientBuilder().WithScheme(recoveryScheme(t)).WithObjects(objs...).
		WithStatusSubresource(&infrav1beta1.Host{}, &infrav1alpha1.FencingRecoveryRequest{}).Build()
	now := time.Unix(1_800_000_000, 0)
	recs := &staticRecords{}
	d := &GenerationDriver{Client: c, Records: recs, Rate: 1, Burst: 2, RetryMin: 5 * time.Second, RetryMax: 20 * time.Second,
		Now: func() time.Time { return now }}
	require.NoError(t, d.Begin(context.Background(), CeremonyOutcome{RequestUID: "uid", RequestNamespace: "ns", RequestName: "restore",
		Generation: g, Records: map[string]LogPosition{"p-uid": {Incarnation: g, Seq: 1}}, Hosts: hosts}))
	return d, &now, c, recs
}

// hostCondition is the AwaitingGenerationAttestation condition of Host name.
func hostCondition(t *testing.T, c client.Client, name string) *metav1.Condition {
	t.Helper()
	h := &infrav1beta1.Host{}
	require.NoError(t, c.Get(context.Background(), client.ObjectKey{Namespace: "ns", Name: name}, h))
	return meta.FindStatusCondition(h.Status.Conditions, HostConditionAwaitingGenerationAttestation)
}

// requestSteps is the request's host steps by name.
func requestSteps(t *testing.T, c client.Client) (map[string]infrav1alpha1.RecoveryHostStep, infrav1alpha1.FencingRecoveryPhase) {
	t.Helper()
	fr := &infrav1alpha1.FencingRecoveryRequest{}
	require.NoError(t, c.Get(context.Background(), client.ObjectKey{Namespace: "ns", Name: "restore"}, fr))
	out := map[string]infrav1alpha1.RecoveryHostStep{}
	for _, h := range fr.Status.Hosts {
		out[h.Name] = h.Step
	}
	return out, fr.Status.Phase
}

// TestGenerationDriver_RateLimitAndBackoff: attempts draw from one
// install-wide bucket and each host waits for its own doubling back-off
// after an attempt that did not complete.
func TestGenerationDriver_RateLimitAndBackoff(t *testing.T) {
	ctx := context.Background()
	d, now, _, recs := genDriver(t, 7)
	a, ok := d.Take(ctx, "p-uid", "h1")
	require.True(t, ok)
	assert.Equal(t, uint64(7), a.Generation)
	assert.Equal(t, []byte("record of p-uid"), a.Record)
	_, ok = d.Take(ctx, "p-uid", "h2")
	require.True(t, ok)
	_, ok = d.Take(ctx, "p-uid", "h3")
	assert.False(t, ok, "the install-wide burst is spent")
	*now = now.Add(time.Second)
	_, ok = d.Take(ctx, "p-uid", "h3")
	require.True(t, ok, "a token a second")
	assert.Equal(t, 1, recs.calls, "the Provider's record is read once")

	*now = now.Add(10 * time.Second)
	d.Fail("p-uid", "h1", "the host refused the attestation (REFUSED, JUMP_TOO_LARGE)")
	assert.True(t, d.Pending("p-uid", "h1"))
	*now = now.Add(-6 * time.Second) // 5 s after h1's attempt
	_, ok = d.Take(ctx, "p-uid", "h1")
	assert.True(t, ok, "after the first back-off")
	*now = now.Add(9 * time.Second)
	_, ok = d.Take(ctx, "p-uid", "h1")
	assert.False(t, ok, "the back-off doubled to 10 s")
	*now = now.Add(2 * time.Second)
	_, ok = d.Take(ctx, "p-uid", "h1")
	assert.True(t, ok)
	_, ok = d.Take(ctx, "p-uid", "nobody")
	assert.False(t, ok, "a host the ceremony did not name")
}

// TestGenerationDriver_Completion: a host is done only when its signed
// answer shows the new generation; progress is written to the Host
// condition and the request's status.hosts while the request stays
// Completed; a host that does not answer stays pending, an excluded one
// excluded, and both complete when they answer.
func TestGenerationDriver_Completion(t *testing.T) {
	ctx := context.Background()
	d, now, c, _ := genDriver(t, 7)
	d.Observe("p-uid", "h1", 6, true)
	assert.True(t, d.Pending("p-uid", "h1"), "an answer below the generation")
	d.Observe("p-uid", "h1", 7, true)
	assert.False(t, d.Pending("p-uid", "h1"))
	_, ok := d.Take(ctx, "p-uid", "h1")
	assert.False(t, ok, "a done host is not attested again")
	_, _ = d.Take(ctx, "p-uid", "h3")
	d.Fail("p-uid", "h3", "no signed answer")
	require.NoError(t, d.Flush(ctx))

	hc := hostCondition(t, c, "h1")
	require.NotNil(t, hc)
	assert.Equal(t, metav1.ConditionFalse, hc.Status)
	assert.Equal(t, HostReasonGenerationAttested, hc.Reason)
	hc = hostCondition(t, c, "h2")
	require.NotNil(t, hc)
	assert.Equal(t, metav1.ConditionTrue, hc.Status, "a host that never answered stays pending")
	hc = hostCondition(t, c, "h3")
	require.NotNil(t, hc)
	assert.Equal(t, HostReasonExcluded, hc.Reason)
	steps, phase := requestSteps(t, c)
	assert.Equal(t, infrav1alpha1.PhaseCompleted, phase)
	assert.Equal(t, infrav1alpha1.HostStepActivated, steps["h1"])
	assert.Equal(t, infrav1alpha1.HostStepPending, steps["h2"])
	assert.Equal(t, infrav1alpha1.HostStepExcluded, steps["h3"], "an excluded host stays excluded until it is attested")

	// Much later, the hosts answer: no new request, no new generation.
	*now = now.Add(time.Hour)
	d.Observe("p-uid", "h2", 7, false)
	d.Observe("p-uid", "h3", 7, true)
	require.NoError(t, d.Flush(ctx))
	steps, phase = requestSteps(t, c)
	assert.Equal(t, infrav1alpha1.PhaseCompleted, phase)
	assert.Equal(t, infrav1alpha1.HostStepAttested, steps["h2"])
	assert.Equal(t, infrav1alpha1.HostStepActivated, steps["h3"])
	assert.Equal(t, metav1.ConditionFalse, hostCondition(t, c, "h3").Status)
	assert.Equal(t, uint64(7), d.Generation())

	// Begun again for the same generation, the progress is kept; for a
	// higher one, everything is pending again.
	require.NoError(t, d.Begin(ctx, CeremonyOutcome{Generation: 7, Hosts: []CeremonyHost{{Provider: ProviderRef{UID: "p-uid"}, Name: "h1"}}}))
	assert.False(t, d.Pending("p-uid", "h1"))
	require.NoError(t, d.Begin(ctx, CeremonyOutcome{Generation: 8, Hosts: []CeremonyHost{{Provider: ProviderRef{UID: "p-uid"}, Name: "h1"}}}))
	assert.True(t, d.Pending("p-uid", "h1"))
	require.NoError(t, d.Begin(ctx, CeremonyOutcome{Generation: 7, Hosts: []CeremonyHost{{Provider: ProviderRef{UID: "p-uid"}, Name: "h9"}}}))
	assert.False(t, d.Pending("p-uid", "h9"), "an older ceremony's outcome is ignored")
	assert.Equal(t, uint64(8), d.Generation())
	require.Error(t, d.Begin(ctx, CeremonyOutcome{}))
}

// TestGenerationDriver_AgentUnsupported: a host whose agent refuses
// ceremony records stays pending with a condition that says the agent must
// be upgraded; a deleted Host is no longer waited for.
func TestGenerationDriver_AgentUnsupported(t *testing.T) {
	ctx := context.Background()
	d, _, c, _ := genDriver(t, 7)
	_, ok := d.Take(ctx, "p-uid", "h1")
	require.True(t, ok)
	d.Unsupported("p-uid", "h1")
	require.NoError(t, d.Flush(ctx))
	hc := hostCondition(t, c, "h1")
	require.NotNil(t, hc)
	assert.Equal(t, metav1.ConditionTrue, hc.Status)
	assert.Equal(t, HostReasonAgentUpgradeNeeded, hc.Reason)
	assert.Contains(t, hc.Message, GenerationAgentUnsupported)
	assert.True(t, d.Pending("p-uid", "h1"))

	require.NoError(t, c.Delete(ctx, &infrav1beta1.Host{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "h2"}}))
	d.Fail("p-uid", "h2", "no signed answer")
	require.NoError(t, d.Flush(ctx))
	assert.False(t, d.Pending("p-uid", "h2"), "a deleted Host is dropped")
}

// TestGenerationDriver_RecordUnreadable: a record that cannot be read fails
// the attempt; the host is retried after its back-off.
func TestGenerationDriver_RecordUnreadable(t *testing.T) {
	ctx := context.Background()
	d, now, _, recs := genDriver(t, 7)
	recs.fail = true
	_, ok := d.Take(ctx, "p-uid", "h1")
	assert.False(t, ok)
	assert.True(t, d.Pending("p-uid", "h1"))
	recs.fail = false
	*now = now.Add(5 * time.Second)
	_, ok = d.Take(ctx, "p-uid", "h1")
	assert.True(t, ok)
}

// The executor begins the attestation of every host at the new generation
// when the ceremony completes (guard fencing-gen-attest-begun); each host is
// sent its own Provider's ceremony record (guard
// fencing-ceremony-record-at-generation); a host down at the time completes
// later; a restarted manager resumes the task from the Host conditions,
// finding the records again without the executor.
func TestRestore_GenerationAttestation(t *testing.T) {
	ctx := context.Background()
	f := newRestoreFixture(t)
	uid, other := string(f.provider.UID), string(f.other.UID)
	f.restoreEtcd()
	f.newHost(f.provider, "h-ch")
	f.newHost(f.other, "h-other")
	f.newHost(f.other, "h-away")
	newDriver := func() *GenerationDriver {
		return &GenerationDriver{Client: f.cl, Authority: f.auth, Records: f.olog, Providers: f.x.Providers}
	}
	d := newDriver()
	f.x.Attestation = d
	req := f.runToAwaitingIssuer(func(r *infrav1alpha1.FencingRecoveryRequest) {
		acknowledge(r)
		r.Spec.ExcludedHosts = []string{"h-away"}
	})
	g := uint64(req.Status.Generation.Proposed)
	f.principal(req, g)
	require.NoError(t, f.reconcile(req))
	require.Equal(t, infrav1alpha1.PhaseCompleted, f.get(req).Status.Phase)

	require.Equal(t, g, d.Generation())
	for _, h := range []struct{ uid, name string }{{uid, "h-ch"}, {other, "h-other"}, {other, "h-away"}} {
		assert.True(t, d.Pending(h.uid, h.name), h.name)
	}
	a, ok := d.Take(ctx, uid, "h-ch")
	require.True(t, ok)
	assert.Equal(t, g, a.Generation)
	r := openCeremony(t, f, a.Record)
	assert.Equal(t, LogRecordCeremony, r.Kind)
	assert.Equal(t, at(g, 1), r.Position)
	assert.Equal(t, uid, r.ProviderUID)
	a, ok = d.Take(ctx, other, "h-other")
	require.True(t, ok)
	r = openCeremony(t, f, a.Record)
	require.Equal(t, LogRecordGenerationAdvance, r.Kind)
	assert.Equal(t, g, r.Advance.Generation)
	assert.False(t, r.Advance.VerifiedCurrent, "the margin was taken")
	assert.Equal(t, other, r.ProviderUID)

	d.Observe(uid, "h-ch", g, true)
	d.Fail(other, "h-other", "no signed answer")
	require.NoError(t, d.Flush(ctx))
	steps := map[string]infrav1alpha1.RecoveryHostStep{}
	cur := f.get(req)
	for _, hs := range cur.Status.Hosts {
		steps[hs.Name] = hs.Step
	}
	assert.Equal(t, infrav1alpha1.PhaseCompleted, cur.Status.Phase)
	assert.Equal(t, infrav1alpha1.HostStepActivated, steps["h-ch"])
	assert.Equal(t, infrav1alpha1.HostStepFailed, steps["h-other"])
	assert.Equal(t, infrav1alpha1.HostStepExcluded, steps["h-away"])

	// The Host conditions are only a hint: someone clears h-other's.
	host := &infrav1beta1.Host{}
	require.NoError(t, f.cl.Get(ctx, client.ObjectKey{Namespace: f.ns, Name: "h-other"}, host))
	base := host.DeepCopy()
	meta.RemoveStatusCondition(&host.Status.Conditions, HostConditionAwaitingGenerationAttestation)
	require.NoError(t, f.cl.Status().Patch(ctx, host, client.MergeFrom(base)))

	// More records than a search from the head would cover land in the
	// other log before the manager restarts.
	head := floorOf(t, f.admin, f.ns, other).applied
	for i := uint64(1); i <= maxScanForAdvance+4; i++ {
		_, err := f.olog.Append(ctx, LogRecord{Kind: LogRecordReserve, InstallID: testInstallHex, ProviderUID: other,
			Position: LogPosition{Incarnation: head.Incarnation, Seq: head.Seq + i}, Generation: g, Counter: 1000 + i, TermNonce: testNonce})
		require.NoError(t, err)
	}

	// A restarted manager: every host of every fencing Provider is pending
	// again until its own answer shows the generation (the conditions are
	// not trusted, a cleared one included); the records are found where
	// the ceremony recorded them, past any search from the head.
	f.start(g)
	d2 := newDriver()
	d2.Authority = f.auth
	require.NoError(t, d2.Resync(ctx))
	assert.Equal(t, g, d2.Generation())
	assert.True(t, d2.Pending(uid, "h-ch"), "no answer at the generation verified since the restart")
	assert.True(t, d2.Pending(other, "h-other"), "a cleared condition is only a hint")
	assert.True(t, d2.Pending(other, "h-away"))
	a, ok = d2.Take(ctx, other, "h-away")
	require.True(t, ok, "the record is found past %d records after it", maxScanForAdvance)
	r = openCeremony(t, f, a.Record)
	require.Equal(t, LogRecordGenerationAdvance, r.Kind)
	assert.Equal(t, g, r.Advance.Generation)
	d2.Observe(uid, "h-ch", g, true)
	d2.Observe(other, "h-away", g, true)
	d2.Observe(other, "h-other", g, true)
	require.NoError(t, d2.Flush(ctx))
	cur = f.get(req)
	for _, hs := range cur.Status.Hosts {
		assert.Contains(t, []infrav1alpha1.RecoveryHostStep{infrav1alpha1.HostStepActivated, infrav1alpha1.HostStepAttested}, hs.Step, hs.Name)
	}
	assert.Equal(t, infrav1alpha1.PhaseCompleted, cur.Status.Phase)
	steps = map[string]infrav1alpha1.RecoveryHostStep{}
	for _, hs := range cur.Status.Hosts {
		steps[hs.Name] = hs.Step
	}
	assert.Equal(t, infrav1alpha1.HostStepActivated, steps["h-away"])

	// The record of another generation is not the one asked for.
	_, err := f.olog.CeremonyRecord(ctx, uid, g+1, at(g, 1))
	require.ErrorIs(t, err, errNoCeremonyRecord)
	_, err = f.olog.CeremonyRecord(ctx, other, g+1, LogPosition{})
	require.ErrorIs(t, err, errNoCeremonyRecord)
}

// A jammed tail with a gap, end to end through the executor: delete markers
// at two keys after the head (none in between) leave the log jammed but
// consistent; the ceremony opens incarnation 2 without the margin, its
// restore record acknowledges exactly the two keys (not the gap), the log
// reads again, and a record that later appears in the gap jams it again
// (guard fencing-tail-ack-exact).
func TestRestore_TailJamAcknowledgedExactly(t *testing.T) {
	ctx := context.Background()
	f := newRestoreFixture(t)
	uid := string(f.provider.UID)
	head := floorOf(t, f.admin, f.ns, uid).applied
	gap := head.Next().Next()
	f.log.srv.PutDeleteMarker(f.log.key(uid, head.Next()))
	f.log.srv.PutDeleteMarker(f.log.key(uid, gap.Next()))
	requireHeld(t, f.auth, uid, HeldLogJammed)

	req := f.runToAwaitingIssuer(nil)
	require.Equal(t, int64(2), req.Status.Generation.Proposed, "jammed but consistent: no margin")
	f.principal(req, 2)
	require.NoError(t, f.reconcile(req))
	require.Equal(t, infrav1alpha1.PhaseCompleted, f.get(req).Status.Phase, "%+v", execCondition(f.get(req)))

	blob, err := f.olog.CeremonyRecord(ctx, uid, 2, LogPosition{})
	require.NoError(t, err)
	r := openCeremony(t, f, blob)
	require.NotNil(t, r.Restore)
	assert.True(t, r.Restore.VerifiedCurrent)
	assert.Equal(t, head, r.Restore.OldHead)
	require.Len(t, r.Restore.AcknowledgedTails, 1)
	tl := r.Restore.AcknowledgedTails[0]
	assert.Equal(t, head.Incarnation, tl.Incarnation)
	assert.Equal(t, head.Seq, tl.AfterSeq)
	assert.Equal(t, []uint64{head.Seq + 1, head.Seq + 3}, tl.Seqs, "exactly the keys found, not the gap")
	_, err = f.log.readAll(t, uid)
	require.NoError(t, err, "the acknowledged keys no longer jam")

	f.log.forge(t, f.log.signer, f.log.key(uid, gap), LogRecord{Kind: LogRecordReserve, InstallID: testInstallHex, ProviderUID: uid,
		Position: gap, Generation: 1, Counter: 77, TermNonce: testNonce}, nil, 0)
	_, err = f.log.readAll(t, uid)
	require.ErrorIs(t, err, ErrLogJammed, "a key that appears later in the gap is not acknowledged")
}

// A restore of a log that took a generation advance inside its incarnation:
// a first ceremony restores ch and advances the other Provider's log to
// generation 2 inside incarnation 1; then the other log jams and a second
// ceremony restores it at generation 3. Its restore record names the old
// head's authority generation (2, not its incarnation 1), and its
// acknowledged tail the generation of the head it follows, so hosts can
// judge positions whose generation is past the incarnation (guard
// fencing-restore-old-head-generation).
func TestRestore_OldHeadGenerationAfterAdvance(t *testing.T) {
	ctx := context.Background()
	f := newRestoreFixture(t)
	uid, other := string(f.provider.UID), string(f.other.UID)
	f.log.srv.PutDeleteMarker(f.log.key(uid, floorOf(t, f.admin, f.ns, uid).applied.Next()))
	first := f.runToAwaitingIssuer(nil)
	f.principal(first, 2)
	require.NoError(t, f.reconcile(first))
	require.Equal(t, infrav1alpha1.PhaseCompleted, f.get(first).Status.Phase)
	require.NoError(t, renew(ctx, f.lock))
	requireEpoch(t, f.auth, other)

	head := floorOf(t, f.admin, f.ns, other).applied
	require.Equal(t, uint64(1), head.Incarnation, "the other log advanced inside incarnation 1")
	f.log.srv.PutDeleteMarker(f.log.key(other, head.Next()))
	requireHeld(t, f.auth, other, HeldLogJammed)
	second := f.runToAwaitingIssuer(func(r *infrav1alpha1.FencingRecoveryRequest) {
		r.Spec.ProviderRef.Name, r.Spec.ProviderUID = f.other.Name, other
	})
	require.Equal(t, int64(3), second.Status.Generation.Proposed)
	f.principal(second, 3)
	require.NoError(t, f.reconcile(second))
	require.Equal(t, infrav1alpha1.PhaseCompleted, f.get(second).Status.Phase, "%+v", execCondition(f.get(second)))

	blob, err := f.olog.CeremonyRecord(ctx, other, 3, LogPosition{})
	require.NoError(t, err)
	r := openCeremony(t, f, blob)
	require.NotNil(t, r.Restore)
	assert.Equal(t, head, r.Restore.OldHead)
	assert.Equal(t, uint64(2), r.Restore.OldHeadGeneration, "the old head was signed under generation 2, past its incarnation")
	require.Len(t, r.Restore.AcknowledgedTails, 1)
	assert.Equal(t, uint64(2), r.Restore.AcknowledgedTails[0].AfterGeneration)
}

// openCeremony verifies blob as a stored record of the fixture's log and
// returns it.
func openCeremony(t *testing.T, f *restoreFixture, blob []byte) LogRecord {
	t.Helper()
	_, _, err := operation.CeremonyRecordOf(blob)
	require.NoError(t, err, "the record decodes as the host is sent it")
	r, err := f.olog.OpenSuppliedRecord(blob)
	require.NoError(t, err)
	return r
}
