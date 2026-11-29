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
	"encoding/hex"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/client-go/kubernetes"
)

// nextTerm starts a new term: a manager process with a fresh identity
// takes the Lease, with its authority on log.
func nextTerm(t *testing.T, cs kubernetes.Interface, ns string, log AuthorityLog) (*LeaseLock, *Authority) {
	t.Helper()
	l := newTestLock(t, cs, ns, "manager-"+rand.String(6))
	becomeLeader(t, l)
	return l, newTestAuthority(t, cs, l, log)
}

// requireEpoch evaluates uid and requires an epoch.
func requireEpoch(t *testing.T, a *Authority, uid string) uint64 {
	t.Helper()
	st := a.Evaluate(context.Background(), uid)
	require.False(t, st.Held, "%s: %s", st.Reason, st.Message)
	require.Len(t, st.Epoch.Holder, 16)
	return st.Epoch.Counter
}

// requireHeld evaluates uid and requires a hold for reason.
func requireHeld(t *testing.T, a *Authority, uid string, reason HeldReason) {
	t.Helper()
	st := a.Evaluate(context.Background(), uid)
	require.True(t, st.Held, "not held (epoch %d)", st.Epoch.Counter)
	require.Equal(t, reason, st.Reason, st.Message)
}

// cmExists reports whether ConfigMap name exists in ns.
func cmExists(t *testing.T, cs kubernetes.Interface, ns, name string) bool {
	t.Helper()
	_, err := cs.CoreV1().ConfigMaps(ns).Get(context.Background(), name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return false
	}
	require.NoError(t, err)
	return true
}

// The first acquisition writes the genesis, the initialised marker and the
// floor record, reserves counter 2 and commits it; evaluating again in the
// same term reuses it without writing.
func TestAuthority_FirstAcquisition(t *testing.T) {
	cs, ns := testClient(t)
	l := newTestLock(t, cs, ns, "a")
	becomeLeader(t, l)
	log := &DirLog{Dir: t.TempDir()}
	a := newTestAuthority(t, cs, l, log)
	uid := newUID()

	assert.Equal(t, uint64(2), requireEpoch(t, a, uid))
	recs, err := log.Records(context.Background(), uid)
	require.NoError(t, err)
	require.Len(t, recs, 2)
	assert.Equal(t, LogRecordGenesis, recs[0].Kind)
	assert.Equal(t, LogPosition{Incarnation: 1, Seq: 1}, recs[0].Position)
	assert.Equal(t, hex.EncodeToString(testInstallID), recs[0].InstallID)
	assert.Equal(t, LogRecordReserve, recs[1].Kind)
	assert.Equal(t, uint64(2), recs[1].Counter)
	nonce, _ := l.Term()
	assert.Equal(t, nonce, recs[1].TermNonce)

	f := floorOf(t, cs, ns, uid)
	assert.Equal(t, uint64(2), f.issued)
	assert.Equal(t, LogPosition{Incarnation: 1, Seq: 2}, f.applied)
	assert.Equal(t, uint64(2), leaseEpoch(t, cs, ns, uid))
	m, err := a.obj.readMarker(context.Background(), uid)
	require.NoError(t, err)
	assert.Equal(t, recs[0].Digest, m.genesisDigest)

	appends := log.Appends()
	assert.Equal(t, uint64(2), requireEpoch(t, a, uid))
	assert.Equal(t, appends, log.Appends(), "the term's epoch is reused")
}

// Each new term commits a strictly higher counter; the deposed manager's
// authority holds.
func TestAuthority_NewTermIncreases(t *testing.T) {
	cs, ns := testClient(t)
	log := &DirLog{Dir: t.TempDir()}
	uid, uid2 := newUID(), newUID()
	la := newTestLock(t, cs, ns, "a")
	becomeLeader(t, la)
	a := newTestAuthority(t, cs, la, log)
	require.Equal(t, uint64(2), requireEpoch(t, a, uid))
	require.Equal(t, uint64(2), requireEpoch(t, a, uid2))

	lb := newTestLock(t, cs, ns, "b")
	becomeLeader(t, lb)
	b := newTestAuthority(t, cs, lb, log)
	assert.Equal(t, uint64(3), requireEpoch(t, b, uid))
	requireHeld(t, a, uid, HeldNotLeader)

	becomeLeader(t, la)
	assert.Equal(t, uint64(4), requireEpoch(t, a, uid), "a new term of the same process is a new term")
	assert.Equal(t, uint64(3), requireEpoch(t, a, uid2), "Providers count independently")
}

// The floor record is raised before the Lease epoch is committed.
func TestAuthority_FloorFirst(t *testing.T) {
	cs, ns := testClient(t)
	l := newTestLock(t, cs, ns, "a")
	becomeLeader(t, l)
	a := newTestAuthority(t, cs, l, &DirLog{Dir: t.TempDir()})
	uid := newUID()
	checked := false
	a.hook = func(p hookPoint) error {
		if p == hookAfterFloor {
			checked = true
			assert.Equal(t, uint64(2), floorOf(t, cs, ns, uid).issued, "floor raised before the commit")
			assert.Zero(t, leaseEpoch(t, cs, ns, uid))
		}
		return nil
	}
	assert.Equal(t, uint64(2), requireEpoch(t, a, uid))
	assert.True(t, checked)
}

// Step 6 failure: another write to the floor record between the
// reservation and the raise makes the raise's test fail; still the leader,
// acquisition restarts, absorbs its own reservation and reserves above
// whatever the floor record holds. Deposed instead, it abandons the counter
// and writes nothing to the Lease.
func TestAuthority_FloorRaiseTestFails(t *testing.T) {
	t.Run("still leader", func(t *testing.T) {
		cs, ns := testClient(t)
		l := newTestLock(t, cs, ns, "a")
		becomeLeader(t, l)
		log := &DirLog{Dir: t.TempDir()}
		a := newTestAuthority(t, cs, l, log)
		uid := newUID()
		require.Equal(t, uint64(2), requireEpoch(t, a, uid))
		_, a = nextTerm(t, cs, ns, log)
		once := false
		a.hook = func(p hookPoint) error {
			if p == hookAfterReserve && !once {
				once = true
				f := floorOf(t, cs, ns, uid)
				setFloor(t, cs, ns, uid, 100, f.applied, f.writeCounter+1)
			}
			return nil
		}
		assert.Equal(t, uint64(101), requireEpoch(t, a, uid))
		f := floorOf(t, cs, ns, uid)
		assert.Equal(t, uint64(101), f.issued)
		assert.Equal(t, uint64(101), leaseEpoch(t, cs, ns, uid))
	})
	t.Run("deposed", func(t *testing.T) {
		cs, ns := testClient(t)
		l := newTestLock(t, cs, ns, "a")
		becomeLeader(t, l)
		log := &DirLog{Dir: t.TempDir()}
		a := newTestAuthority(t, cs, l, log)
		uid := newUID()
		require.Equal(t, uint64(2), requireEpoch(t, a, uid))
		_, a = nextTerm(t, cs, ns, log)
		a.hook = func(p hookPoint) error {
			if p == hookAfterReserve {
				f := floorOf(t, cs, ns, uid)
				setFloor(t, cs, ns, uid, f.issued, f.applied, f.writeCounter+1)
				becomeLeader(t, newTestLock(t, cs, ns, "b"))
			}
			return nil
		}
		requireHeld(t, a, uid, HeldNotLeader)
		assert.Equal(t, uint64(2), leaseEpoch(t, cs, ns, uid), "the abandoned counter is not committed")
	})
}

// Step 7: deposed between the floor record and the commit, the commit's
// tests refuse it and the Lease keeps its epoch.
func TestAuthority_CommitDeposed(t *testing.T) {
	cs, ns := testClient(t)
	l := newTestLock(t, cs, ns, "a")
	becomeLeader(t, l)
	log := &DirLog{Dir: t.TempDir()}
	a := newTestAuthority(t, cs, l, log)
	uid := newUID()
	require.Equal(t, uint64(2), requireEpoch(t, a, uid))
	_, a = nextTerm(t, cs, ns, log)
	a.hook = func(p hookPoint) error {
		if p == hookAfterFloor {
			becomeLeader(t, newTestLock(t, cs, ns, "b"))
		}
		return nil
	}
	requireHeld(t, a, uid, HeldNotLeader)
	assert.Equal(t, uint64(2), leaseEpoch(t, cs, ns, uid))

	// The next leader absorbs nothing more (the floor record already holds
	// the abandoned counter) and issues above it.
	_, c := nextTerm(t, cs, ns, log)
	assert.Equal(t, uint64(4), requireEpoch(t, c, uid))
}

// A crash after the reservation leaves the log one record ahead; the next
// acquisition absorbs exactly that one and issues above it.
func TestAuthority_AbsorbsOneReservation(t *testing.T) {
	cs, ns := testClient(t)
	l := newTestLock(t, cs, ns, "a")
	becomeLeader(t, l)
	log := &DirLog{Dir: t.TempDir()}
	a := newTestAuthority(t, cs, l, log)
	uid := newUID()
	require.Equal(t, uint64(2), requireEpoch(t, a, uid))
	_, a = nextTerm(t, cs, ns, log)
	a.hook = func(p hookPoint) error {
		if p == hookAfterReserve {
			return errHookAbort
		}
		return nil
	}
	requireHeld(t, a, uid, HeldAuthorityUnreadable)
	_, a = nextTerm(t, cs, ns, log)
	assert.Equal(t, uint64(4), requireEpoch(t, a, uid))
	reserved, err := log.Reserved(context.Background(), uid)
	require.NoError(t, err)
	assert.Equal(t, []uint64{2, 3, 4}, reserved)
}

// An etcd restore that takes the floor record (and the Lease) back more
// than one record behind the log holds the Provider: no counter is issued
// again.
func TestAuthority_RestoredBehindLogHeld(t *testing.T) {
	cs, ns := testClient(t)
	l := newTestLock(t, cs, ns, "a")
	becomeLeader(t, l)
	log := &DirLog{Dir: t.TempDir()}
	a := newTestAuthority(t, cs, l, log)
	uid := newUID()
	for want := uint64(2); want <= 4; want++ {
		require.Equal(t, want, requireEpoch(t, a, uid))
		_, a = nextTerm(t, cs, ns, log)
	}
	// Restored to just after the first reservation.
	setFloor(t, cs, ns, uid, 2, LogPosition{Incarnation: 1, Seq: 2}, 2)
	setLeaseEpoch(t, cs, ns, uid, 2)
	appends := log.Appends()
	requireHeld(t, a, uid, HeldLogAhead)
	assert.Equal(t, appends, log.Appends())
	assert.Equal(t, uint64(2), leaseEpoch(t, cs, ns, uid))

	// A floor record ahead of the log (the log lost records) holds too.
	setFloor(t, cs, ns, uid, 9, LogPosition{Incarnation: 1, Seq: 9}, 3)
	requireHeld(t, a, uid, HeldLogBehind)
}

// Restore to before genesis: the marker, the floor record and the Lease
// epoch are gone but the log has history. The Provider is held
// (eal_ahead_uninitialised); nothing is re-initialised and no counter is
// issued again.
func TestAuthority_RestoreBeforeGenesisHeld(t *testing.T) {
	cs, ns := testClient(t)
	ctx := context.Background()
	l := newTestLock(t, cs, ns, "a")
	becomeLeader(t, l)
	log := &DirLog{Dir: t.TempDir()}
	a := newTestAuthority(t, cs, l, log)
	uid := newUID()
	require.Equal(t, uint64(2), requireEpoch(t, a, uid))
	require.NoError(t, cs.CoreV1().ConfigMaps(ns).Delete(ctx, InitName(uid), metav1.DeleteOptions{}))
	require.NoError(t, cs.CoreV1().ConfigMaps(ns).Delete(ctx, FloorName(uid), metav1.DeleteOptions{}))
	setLeaseEpoch(t, cs, ns, uid, 0)
	_, a = nextTerm(t, cs, ns, log)

	appends := log.Appends()
	requireHeld(t, a, uid, HeldLogAheadUninitialised)
	assert.Equal(t, appends, log.Appends())
	assert.False(t, cmExists(t, cs, ns, InitName(uid)))
	assert.False(t, cmExists(t, cs, ns, FloorName(uid)))
	assert.Zero(t, leaseEpoch(t, cs, ns, uid))

	// The same with another install's history.
	other := newUID()
	_, err := log.Append(ctx, LogRecord{Kind: LogRecordGenesis, InstallID: "ff", ProviderUID: other,
		Position: LogPosition{Incarnation: 1, Seq: 1}, Generation: 1})
	require.NoError(t, err)
	requireHeld(t, a, other, HeldLogAheadUninitialised)
}

// A crash right after the genesis (no marker yet), or right after the
// marker (no floor record yet), resumes: only this install's genesis is in
// the log.
func TestAuthority_GenesisCrashResumes(t *testing.T) {
	for _, point := range []hookPoint{hookAfterGenesis, hookAfterMarker} {
		cs, ns := testClient(t)
		l := newTestLock(t, cs, ns, "a")
		becomeLeader(t, l)
		log := &DirLog{Dir: t.TempDir()}
		a := newTestAuthority(t, cs, l, log)
		uid := newUID()
		a.hook = func(p hookPoint) error {
			if p == point {
				return errHookAbort
			}
			return nil
		}
		requireHeld(t, a, uid, HeldAuthorityUnreadable)
		a.hook = nil
		assert.Equal(t, uint64(2), requireEpoch(t, a, uid))
		recs, err := log.Records(context.Background(), uid)
		require.NoError(t, err)
		require.Len(t, recs, 2)
		assert.Equal(t, LogRecordGenesis, recs[0].Kind)
	}
}

// The initialised marker is created exclusively: one squatted between the
// read and the create is never taken over, and the Provider is held.
func TestAuthority_MarkerSquatHeld(t *testing.T) {
	cs, ns := testClient(t)
	l := newTestLock(t, cs, ns, "a")
	becomeLeader(t, l)
	a := newTestAuthority(t, cs, l, &DirLog{Dir: t.TempDir()})
	uid := newUID()
	a.hook = func(p hookPoint) error {
		if p == hookBeforeMarker {
			_, err := cs.CoreV1().ConfigMaps(ns).Create(context.Background(), &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: InitName(uid)},
				Data:       map[string]string{markerKeyProviderUID: uid, markerKeyInstallID: "squatter"},
			}, metav1.CreateOptions{})
			require.NoError(t, err)
		}
		return nil
	}
	requireHeld(t, a, uid, HeldStateMismatch)
	cm, err := cs.CoreV1().ConfigMaps(ns).Get(context.Background(), InitName(uid), metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, "squatter", cm.Data[markerKeyInstallID])
}

// The region guard refuses a counter that would reach the next
// generation's region.
func TestAuthority_RegionGuard(t *testing.T) {
	cs, ns := testClient(t)
	l := newTestLock(t, cs, ns, "a")
	becomeLeader(t, l)
	log := &DirLog{Dir: t.TempDir()}
	a := newTestAuthority(t, cs, l, log)
	uid := newUID()
	require.Equal(t, uint64(2), requireEpoch(t, a, uid))
	edge := uint64(2)<<regionShift - 1
	f := floorOf(t, cs, ns, uid)
	setFloor(t, cs, ns, uid, edge, f.applied, f.writeCounter+1)
	_, a = nextTerm(t, cs, ns, log)
	requireHeld(t, a, uid, HeldRegionExhausted)
	assert.Equal(t, uint64(2), leaseEpoch(t, cs, ns, uid))

	setFloor(t, cs, ns, uid, edge-1, f.applied, f.writeCounter+2)
	assert.Equal(t, edge, requireEpoch(t, a, uid), "the last counter of the region is issued")
}

// The Lease losing a committed epoch (deleted and re-created) holds the
// Provider once a counter was reserved; a Provider that never reserved one
// resumes.
func TestAuthority_LeaseEpochLostHeld(t *testing.T) {
	cs, ns := testClient(t)
	l := newTestLock(t, cs, ns, "a")
	becomeLeader(t, l)
	a := newTestAuthority(t, cs, l, &DirLog{Dir: t.TempDir()})
	uid := newUID()
	require.Equal(t, uint64(2), requireEpoch(t, a, uid))
	require.NoError(t, cs.CoordinationV1().Leases(ns).Delete(context.Background(), LeaderElectionID, metav1.DeleteOptions{}))
	becomeLeader(t, l)
	requireHeld(t, a, uid, HeldStateMissing)
}

// No log, an unavailable log, the operator hold, a failing policy check and
// a retired Provider all hold.
func TestAuthority_Holds(t *testing.T) {
	cs, ns := testClient(t)
	ctx := context.Background()
	l := newTestLock(t, cs, ns, "a")
	becomeLeader(t, l)
	uid := newUID()

	requireHeld(t, newTestAuthority(t, cs, l, nil), uid, HeldLogUnconfigured)
	st := newTestAuthority(t, cs, l, nil).Evaluate(ctx, uid)
	assert.False(t, st.LogConfigured)
	assert.Equal(t, uint64(1), st.Generation)

	log := &DirLog{Dir: t.TempDir()}
	require.NoError(t, log.SetUnavailable(true))
	requireHeld(t, newTestAuthority(t, cs, l, log), uid, HeldLogUnreadable)
	require.NoError(t, log.SetUnavailable(false))

	a, err := NewAuthority(Config{Client: cs, Lock: l, Log: log, InstallID: testInstallID, OperatorHold: true,
		PolicyCheck: func(context.Context) error { return nil }})
	require.NoError(t, err)
	requireHeld(t, a, uid, HeldOperator)
	a, err = NewAuthority(Config{Client: cs, Lock: l, Log: log, InstallID: testInstallID,
		PolicyCheck: func(context.Context) error { return errors.New("policy missing") }})
	require.NoError(t, err)
	requireHeld(t, a, uid, HeldPolicyMissing)

	b := newTestAuthority(t, cs, l, log)
	require.Equal(t, uint64(2), requireEpoch(t, b, uid))
	require.NoError(t, b.Retire(ctx, uid))
	requireHeld(t, b, uid, HeldRetired)
	assert.True(t, cmExists(t, cs, ns, RetiredName(uid)))
	assert.True(t, cmExists(t, cs, ns, InitName(uid)), "retirement deletes nothing")
	assert.True(t, cmExists(t, cs, ns, FloorName(uid)))
	require.NoError(t, b.Retire(ctx, uid), "retiring twice is a no-op")
}

// A retirement appended to the log without its tombstone (a crash) is
// absorbed: the tombstone is created and the Provider is held as retired.
func TestAuthority_RetirementAbsorbed(t *testing.T) {
	cs, ns := testClient(t)
	ctx := context.Background()
	l := newTestLock(t, cs, ns, "a")
	becomeLeader(t, l)
	log := &DirLog{Dir: t.TempDir()}
	a := newTestAuthority(t, cs, l, log)
	uid := newUID()
	require.Equal(t, uint64(2), requireEpoch(t, a, uid))
	_, err := log.Append(ctx, LogRecord{Kind: LogRecordRetireProvider, InstallID: hex.EncodeToString(testInstallID),
		ProviderUID: uid, Position: LogPosition{Incarnation: 1, Seq: 3}, Generation: 1})
	require.NoError(t, err)
	requireHeld(t, a, uid, HeldRetired)
	assert.True(t, cmExists(t, cs, ns, RetiredName(uid)))
	assert.Equal(t, LogPosition{Incarnation: 1, Seq: 3}, floorOf(t, cs, ns, uid).applied)
}

// Malformed log order, a marker of another install and a floor record
// without a marker all hold.
func TestAuthority_Mismatches(t *testing.T) {
	cs, ns := testClient(t)
	ctx := context.Background()
	l := newTestLock(t, cs, ns, "a")
	becomeLeader(t, l)
	log := &DirLog{Dir: t.TempDir()}
	a := newTestAuthority(t, cs, l, log)

	gap := newUID()
	for _, seq := range []uint64{1, 3} {
		_, err := log.Append(ctx, LogRecord{Kind: LogRecordGenesis, ProviderUID: gap,
			Position: LogPosition{Incarnation: 1, Seq: seq}, Generation: 1})
		require.NoError(t, err)
	}
	requireHeld(t, a, gap, HeldLogJammed)

	orphan := newUID()
	_, err := cs.CoreV1().ConfigMaps(ns).Create(ctx, a.obj.authorityConfigMap(FloorName(orphan),
		floorData(orphan, 1, 1, LogPosition{Incarnation: 1, Seq: 1}, 1)), metav1.CreateOptions{})
	require.NoError(t, err)
	requireHeld(t, a, orphan, HeldStateMismatch)
}
