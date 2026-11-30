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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/kubernetes"
)

// graceAuthority is newTestAuthority with an authority log outage grace and
// a boot clock the test moves.
func graceAuthority(t *testing.T, cs kubernetes.Interface, l *LeaseLock, log AuthorityLog, grace time.Duration,
	clock *time.Duration) *Authority {
	t.Helper()
	a, err := NewAuthority(Config{Client: cs, Lock: l, InstallID: testInstallID, Log: log, LogOutageGrace: grace,
		PolicyCheck: func(context.Context) error { return nil }})
	require.NoError(t, err)
	a.now = func() (time.Duration, bool) { return *clock, true }
	return a
}

// An evaluation reports the authority log head it verified and the floor
// record's issued counter; TermEpoch returns the term's epoch without any
// read while the term lasts and the last evaluation did not hold.
func TestAuthority_EvaluateReportsHeadAndTermEpoch(t *testing.T) {
	cs, ns := testClient(t)
	log := &DirLog{Dir: t.TempDir()}
	l, a := nextTerm(t, cs, ns, log)
	uid := newUID()
	_, _, ok := a.TermEpoch(uid)
	require.False(t, ok, "no epoch before an evaluation")
	st := a.Evaluate(context.Background(), uid)
	require.False(t, st.Held, st.Message)
	assert.Equal(t, LogPosition{Incarnation: 1, Seq: 2}, st.LogHead)
	assert.Equal(t, uint64(2), st.IssuedFloor)
	st2 := a.Evaluate(context.Background(), uid)
	assert.Equal(t, st.LogHead, st2.LogHead, "read back")
	assert.Equal(t, uint64(2), st2.IssuedFloor)
	e, head, ok := a.TermEpoch(uid)
	require.True(t, ok)
	assert.Equal(t, st.Epoch, e)
	assert.Equal(t, st.LogHead, head)

	// Deposed: the next evaluation holds, and the term epoch is gone.
	nextTerm(t, cs, ns, log)
	requireHeld(t, a, uid, HeldNotLeader)
	_, _, ok = a.TermEpoch(uid)
	assert.False(t, ok, "a deposed term has no epoch")
	_ = l
}

// A held evaluation clears the term epoch until an evaluation no longer
// holds.
func TestAuthority_TermEpochClearedByHold(t *testing.T) {
	cs, ns := testClient(t)
	log := &DirLog{Dir: t.TempDir()}
	_, a := nextTerm(t, cs, ns, log)
	uid := newUID()
	requireEpoch(t, a, uid)
	require.NoError(t, log.SetUnavailable(true))
	requireHeld(t, a, uid, HeldLogUnreadable)
	_, _, ok := a.TermEpoch(uid)
	assert.False(t, ok)
	require.NoError(t, log.SetUnavailable(false))
	requireEpoch(t, a, uid)
	_, _, ok = a.TermEpoch(uid)
	assert.True(t, ok)
}

// With the default (no grace) an unreadable log holds; with a grace the
// term's last verified head is used while it is younger than the grace and
// the floor record's applied position still equals it (guards
// fencing-log-grace-bound and fencing-log-grace-applied); an acquisition
// never runs without the log.
func TestAuthority_LogOutageGrace(t *testing.T) {
	cs, ns := testClient(t)
	log := &DirLog{Dir: t.TempDir()}
	l := newTestLock(t, cs, ns, "a")
	becomeLeader(t, l)
	clock := time.Hour
	a := graceAuthority(t, cs, l, log, 5*time.Minute, &clock)
	uid, uid2 := newUID(), newUID()
	e := requireEpoch(t, a, uid)

	require.NoError(t, log.SetUnavailable(true))
	clock += 4 * time.Minute
	st := a.Evaluate(context.Background(), uid)
	require.False(t, st.Held, "within the grace: %s", st.Message)
	assert.True(t, st.LogGrace)
	assert.Equal(t, e, st.Epoch.Counter)

	// Beyond the grace: held.
	clock += 2 * time.Minute
	requireHeld(t, a, uid, HeldLogUnreadable)

	// Back within a fresh grace, but the floor record moved: held.
	require.NoError(t, log.SetUnavailable(false))
	requireEpoch(t, a, uid)
	f := floorOf(t, cs, ns, uid)
	setFloor(t, cs, ns, uid, f.issued, f.applied.Next(), f.writeCounter)
	require.NoError(t, log.SetUnavailable(true))
	requireHeld(t, a, uid, HeldLogUnreadable)

	// A Provider this term holds no epoch for is never acquired without
	// the log.
	requireHeld(t, a, uid2, HeldLogUnreadable)

	// The default is strict.
	b := newTestAuthority(t, cs, l, log)
	require.NoError(t, log.SetUnavailable(false))
	uid3 := newUID()
	requireEpoch(t, b, uid3)
	require.NoError(t, log.SetUnavailable(true))
	requireHeld(t, b, uid3, HeldLogUnreadable)
}

// The outage grace is bounded.
func TestAuthority_LogOutageGraceBounded(t *testing.T) {
	cs, ns := testClient(t)
	l := newTestLock(t, cs, ns, "a")
	_, err := NewAuthority(Config{Client: cs, Lock: l, InstallID: testInstallID, LogOutageGrace: MaxLogOutageGrace + time.Second,
		PolicyCheck: func(context.Context) error { return nil }})
	require.Error(t, err)
}

// DrawFloor returns the epoch committed in this term (acquiring first) and
// refuses while held or when the Lease no longer carries this term's epoch
// (guard fencing-floor-draw-committed); CurrentFloor is the higher of the
// floor record and the Lease.
func TestAuthority_DrawFloor(t *testing.T) {
	cs, ns := testClient(t)
	log := &DirLog{Dir: t.TempDir()}
	_, a := nextTerm(t, cs, ns, log)
	uid := newUID()
	ctx := context.Background()
	_, err := a.CurrentFloor(ctx, uid)
	require.ErrorIs(t, err, ErrFloorUnavailable, "nothing acquired yet")
	f, err := a.DrawFloor(ctx, uid)
	require.NoError(t, err)
	assert.Equal(t, uint64(2), f)
	cur, err := a.CurrentFloor(ctx, uid)
	require.NoError(t, err)
	assert.Equal(t, uint64(2), cur)

	// A newer term commits between the evaluation and the draw's read.
	_, b := nextTerm(t, cs, ns, log)
	c2 := requireEpoch(t, b, uid)
	cur, err = b.CurrentFloor(ctx, uid)
	require.NoError(t, err)
	assert.Equal(t, c2, cur)
	b.hook = func(p hookPoint) error {
		if p == hookDrawFloorRead {
			setLeaseEpoch(t, cs, ns, uid, c2+5)
		}
		return nil
	}
	_, err = b.DrawFloor(ctx, uid)
	require.ErrorIs(t, err, ErrFloorUnavailable)

	// Held: refused.
	_, err = a.DrawFloor(ctx, uid)
	require.ErrorIs(t, err, ErrFloorUnavailable)
}

// While the outage grace stands in for an unreadable log, a term that holds
// no epoch for the Provider (here the Lease moved past the term's epoch)
// holds before any write, never trying to acquire one (guard
// fencing-no-acquire-in-grace): the floor record is left as it was.
func TestAuthority_NoAcquisitionUnderGrace(t *testing.T) {
	cs, ns := testClient(t)
	log := &DirLog{Dir: t.TempDir()}
	l := newTestLock(t, cs, ns, "a")
	becomeLeader(t, l)
	clock := time.Hour
	a := graceAuthority(t, cs, l, log, 5*time.Minute, &clock)
	uid := newUID()
	e := requireEpoch(t, a, uid)
	setLeaseEpoch(t, cs, ns, uid, e+1)
	before := floorOf(t, cs, ns, uid)
	require.NoError(t, log.SetUnavailable(true))
	st := a.Evaluate(context.Background(), uid)
	require.True(t, st.Held)
	assert.Equal(t, HeldLogUnreadable, st.Reason)
	assert.Contains(t, st.Message, "holds no epoch")
	after := floorOf(t, cs, ns, uid)
	assert.Equal(t, before.writeCounter, after.writeCounter, "nothing written")
}

// Forget drops the process's state of a Provider without writing anything.
func TestAuthority_Forget(t *testing.T) {
	cs, ns := testClient(t)
	log := &DirLog{Dir: t.TempDir()}
	_, a := nextTerm(t, cs, ns, log)
	uid := newUID()
	requireEpoch(t, a, uid)
	appends := log.Appends()
	a.Forget(uid)
	_, _, ok := a.TermEpoch(uid)
	assert.False(t, ok)
	_, held := a.serial.Load(uid)
	assert.False(t, held)
	assert.Equal(t, appends, log.Appends())
}
