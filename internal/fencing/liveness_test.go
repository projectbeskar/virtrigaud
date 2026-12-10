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
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
)

// checkAuthorityInvariants: the Lease epoch is the committed one, the floor
// record covers it, and the log's reservations increase.
func checkAuthorityInvariants(t *testing.T, cs kubernetes.Interface, ns, uid string, log *DirLog, epoch uint64) {
	t.Helper()
	assert.Equal(t, epoch, leaseEpoch(t, cs, ns, uid))
	assert.GreaterOrEqual(t, floorOf(t, cs, ns, uid).issued, epoch)
	reserved, err := log.Reserved(context.Background(), uid)
	require.NoError(t, err)
	for i := 1; i < len(reserved); i++ {
		assert.Greater(t, reserved[i], reserved[i-1])
	}
	assert.Contains(t, reserved, epoch)
}

// A fresh Provider interrupted at any point of its first acquisition (a
// crash or an abort at every step, from the genesis to after the first
// commit) is never left held: the same term, or the next one, acquires.
func TestAuthority_FreshProviderInterrupted(t *testing.T) {
	points := map[string]hookPoint{
		"after genesis": hookAfterGenesis, "before marker": hookBeforeMarker, "after marker": hookAfterMarker,
		"after reserve": hookAfterReserve, "after floor": hookAfterFloor, "after commit": hookAfterCommit,
	}
	for name, point := range points {
		for _, nextTermMode := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, next term %v", name, nextTermMode), func(t *testing.T) {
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
				if nextTermMode {
					_, a = nextTerm(t, cs, ns, log)
				} else {
					a.hook = nil
				}
				e := requireEpoch(t, a, uid)
				checkAuthorityInvariants(t, cs, ns, uid, log, e)
			})
		}
	}
}

// A fresh Provider whose first floor raise fails its test while still the
// leader, or whose term may have ended before the first commit, acquires
// afterwards rather than staying held.
func TestAuthority_FreshProviderTransientFailures(t *testing.T) {
	t.Run("floor test fails, still leader", func(t *testing.T) {
		cs, ns := testClient(t)
		l := newTestLock(t, cs, ns, "a")
		becomeLeader(t, l)
		log := &DirLog{Dir: t.TempDir()}
		a := newTestAuthority(t, cs, l, log)
		uid := newUID()
		once := false
		a.hook = func(p hookPoint) error {
			if p == hookAfterReserve && !once {
				once = true
				f := floorOf(t, cs, ns, uid)
				setFloor(t, cs, ns, uid, f.issued, f.applied, f.writeCounter+1)
			}
			return nil
		}
		e := requireEpoch(t, a, uid)
		checkAuthorityInvariants(t, cs, ns, uid, log, e)
	})
	t.Run("term ends before the first commit", func(t *testing.T) {
		cs, ns := testClient(t)
		l := newTestLock(t, cs, ns, "a")
		var mu sync.Mutex
		var offset time.Duration
		l.now = func() (time.Duration, bool) {
			n, ok := bootNow()
			mu.Lock()
			defer mu.Unlock()
			return n + offset, ok
		}
		becomeLeader(t, l)
		log := &DirLog{Dir: t.TempDir()}
		a := newTestAuthority(t, cs, l, log)
		uid := newUID()
		a.hook = func(p hookPoint) error {
			if p == hookAfterFloor {
				mu.Lock()
				offset = testLeaseDuration
				mu.Unlock()
			}
			return nil
		}
		requireHeld(t, a, uid, HeldNotLeader)
		a.hook = nil
		require.NoError(t, renew(context.Background(), l))
		e := requireEpoch(t, a, uid)
		checkAuthorityInvariants(t, cs, ns, uid, log, e)
	})
}

// The floor record must cover every counter the log reserved up to its
// applied position.
func TestAuthority_FloorBelowLogHeld(t *testing.T) {
	cs, ns := testClient(t)
	l := newTestLock(t, cs, ns, "a")
	becomeLeader(t, l)
	log := &DirLog{Dir: t.TempDir()}
	a := newTestAuthority(t, cs, l, log)
	uid := newUID()
	require.Equal(t, uint64(2), requireEpoch(t, a, uid))
	f := floorOf(t, cs, ns, uid)
	setFloor(t, cs, ns, uid, 1, f.applied, f.writeCounter+1)
	_, a = nextTerm(t, cs, ns, log)
	requireHeld(t, a, uid, HeldStateMismatch)
}

// Only a reservation of this install at the current generation is absorbed:
// one of another install, or of another generation, one position ahead
// holds the Provider.
func TestAuthority_ForeignRecordNotAbsorbed(t *testing.T) {
	for name, rec := range map[string]LogRecord{
		"another install":    {InstallID: "ff", Generation: 1},
		"another generation": {InstallID: hex.EncodeToString(testInstallID), Generation: 2},
	} {
		t.Run(name, func(t *testing.T) {
			cs, ns := testClient(t)
			l := newTestLock(t, cs, ns, "a")
			becomeLeader(t, l)
			log := &DirLog{Dir: t.TempDir()}
			a := newTestAuthority(t, cs, l, log)
			uid := newUID()
			require.Equal(t, uint64(2), requireEpoch(t, a, uid))
			rec.Kind, rec.ProviderUID, rec.Counter = LogRecordReserve, uid, 9
			rec.Position = floorOf(t, cs, ns, uid).applied.Next()
			_, err := log.Append(context.Background(), rec)
			require.NoError(t, err)
			_, a = nextTerm(t, cs, ns, log)
			want := HeldLogAhead
			if rec.Generation != 1 {
				// A generation change without a generation advance is
				// an anomaly of the log itself.
				want = HeldLogJammed
			}
			requireHeld(t, a, uid, want)
		})
	}
}

// A taking write that applied on the server but whose response was lost
// leaves the lock without the term's nonce: its next write by the same
// identity starts a new term (a fresh nonce) instead of renewing a term it
// cannot name, so the leader gets a term.
func TestLeaseLock_LostResponseGetsATerm(t *testing.T) {
	cs, ns := testClient(t)
	ctx := context.Background()
	first := newTestLock(t, cs, ns, "a")
	becomeLeader(t, first)
	before := getLease(t, cs, ns).Annotations[TermNonceAnnotation]
	// The same process, as if the response to its taking write was lost.
	lost := newTestLock(t, cs, ns, "a")
	require.NoError(t, renew(ctx, lost))
	nonce, ok := lost.Term()
	require.True(t, ok, "a renew gets a term")
	assert.NotEqual(t, before, nonce)
	assert.Equal(t, nonce, getLease(t, cs, ns).Annotations[TermNonceAnnotation])
	require.NoError(t, renew(ctx, lost))
	again, ok := lost.Term()
	require.True(t, ok)
	assert.Equal(t, nonce, again, "a renew of a known term keeps its nonce")
}

// A nonce change under an unchanged holder ends the term the lock knew.
func TestLeaseLock_NonceChangeEndsTerm(t *testing.T) {
	cs, ns := testClient(t)
	ctx := context.Background()
	l := newTestLock(t, cs, ns, "a")
	becomeLeader(t, l)
	_, err := cs.CoordinationV1().Leases(ns).Patch(ctx, LeaderElectionID, types.JSONPatchType,
		[]byte(`[{"op":"replace","path":"`+annotationPath(TermNonceAnnotation)+`","value":"other"}]`), metav1.PatchOptions{})
	require.NoError(t, err)
	_, _, err = l.Get(ctx)
	require.NoError(t, err)
	_, ok := l.Term()
	assert.False(t, ok)
}

// A placeholder write from a stale view (another evaluation of the same
// Provider committed its epoch since the view was read) is refused by the
// resourceVersion test: the committed epoch stays, and acquisition re-reads.
func TestAuthority_StalePlaceholderRefused(t *testing.T) {
	cs, ns := testClient(t)
	ctx := context.Background()
	l := newTestLock(t, cs, ns, "a")
	becomeLeader(t, l)
	log := &DirLog{Dir: t.TempDir()}
	a := newTestAuthority(t, cs, l, log)
	uid := newUID()
	nonce, _ := l.Term()
	stale := getLease(t, cs, ns) // read before the Provider's first commit
	require.Equal(t, uint64(2), requireEpoch(t, a, uid))

	st, retry := a.addPlaceholder(ctx, uid, nonce, stale.ResourceVersion)
	assert.False(t, st.Held, "%s: %s", st.Reason, st.Message)
	assert.True(t, retry, "a refused write asks for a re-read")
	assert.Equal(t, uint64(2), leaseEpoch(t, cs, ns, uid), "the committed epoch is not reset")
	assert.Equal(t, uint64(2), requireEpoch(t, a, uid))
}
