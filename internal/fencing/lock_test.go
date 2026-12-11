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
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	coordinationv1 "k8s.io/api/coordination/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/leaderelection/resourcelock"
)

// patchRecorder records the bodies of PATCH requests on Leases.
type patchRecorder struct {
	mu     sync.Mutex
	bodies []string
	next   http.RoundTripper
}

func (p *patchRecorder) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method == http.MethodPatch && strings.Contains(req.URL.Path, "/leases/") && req.Body != nil {
		raw, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		_ = req.Body.Close()
		req.Body = io.NopCloser(bytes.NewReader(raw))
		p.mu.Lock()
		p.bodies = append(p.bodies, string(raw))
		p.mu.Unlock()
	}
	return p.next.RoundTrip(req)
}

func (p *patchRecorder) take() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := p.bodies
	p.bodies = nil
	return out
}

// recordingClient returns a clientset whose Lease PATCH bodies rec records.
func recordingClient(t *testing.T) (kubernetes.Interface, *patchRecorder) {
	t.Helper()
	cfg := rest.CopyConfig(testEnv(t))
	rec := &patchRecorder{}
	cfg.WrapTransport = func(rt http.RoundTripper) http.RoundTripper { rec.next = rt; return rec }
	cs, err := kubernetes.NewForConfig(cfg)
	require.NoError(t, err)
	return cs, rec
}

// The lock creates the Lease with a term nonce and the generation and no
// epoch; renews are JSON Patches that test the holder, the nonce, the
// transitions and the renew time, and never name an epoch or the
// generation; an epoch the acquisition committed survives every renew.
func TestLeaseLock_RenewNeverTouchesEpochs(t *testing.T) {
	admin, ns := testClient(t)
	cs, rec := recordingClient(t)
	ctx := context.Background()
	l := newTestLock(t, cs, ns, "a")
	becomeLeader(t, l)
	lease := getLease(t, admin, ns)
	assert.Len(t, lease.Annotations[TermNonceAnnotation], 32)
	assert.Equal(t, "1", lease.Annotations[GenerationAnnotation])
	for k := range lease.Annotations {
		assert.False(t, strings.HasPrefix(k, EpochAnnotationPrefix), "created with an epoch: %s", k)
	}

	uid := newUID()
	a := newTestAuthority(t, cs, l, &DirLog{Dir: t.TempDir()})
	st := a.Evaluate(ctx, uid)
	require.False(t, st.Held, "%s: %s", st.Reason, st.Message)
	rec.take()

	for i := 0; i < 3; i++ {
		require.NoError(t, renew(ctx, l))
	}
	bodies := rec.take()
	require.Len(t, bodies, 3)
	for _, b := range bodies {
		assert.NotContains(t, b, "epoch.", "a renew names an epoch")
		assert.NotContains(t, b, "generation", "a renew names the generation")
		for _, path := range []string{`"/spec/holderIdentity"`, `"/spec/leaseTransitions"`, `"/spec/renewTime"`,
			`"/metadata/annotations/fencing.virtrigaud.io~1term-nonce"`} {
			assert.Contains(t, b, `{"op":"test","path":`+path, "a renew does not test %s", path)
		}
	}
	assert.Equal(t, strconv.FormatUint(st.Epoch.Counter, 10), getLease(t, admin, ns).Annotations[EpochAnnotation(uid)])
	nonce, ok := l.Term()
	assert.True(t, ok)
	assert.Equal(t, lease.Annotations[TermNonceAnnotation], nonce, "a renew keeps the nonce")
}

// A lock whose cached Lease is stale cannot write: after another candidate
// took the Lease (with a fresh nonce), the old holder's renew is refused
// and the Lease stays the new holder's; and a takeover computed from a
// Lease the holder has since renewed is refused too.
func TestLeaseLock_StaleWriterRefused(t *testing.T) {
	cs, ns := testClient(t)
	ctx := context.Background()
	a, b := newTestLock(t, cs, ns, "a"), newTestLock(t, cs, ns, "b")
	becomeLeader(t, a)
	nonceA, _ := a.Term()

	// b read the Lease; a renews; b's takeover from its stale read fails.
	recB, _, err := b.Get(ctx)
	require.NoError(t, err)
	time.Sleep(10 * time.Millisecond) // a later renew time than b read
	require.NoError(t, renew(ctx, a))
	now := metav1.NewTime(time.Now())
	take := resourcelock.LeaderElectionRecord{HolderIdentity: "b", LeaseDurationSeconds: 15, AcquireTime: now, RenewTime: now,
		LeaderTransitions: recB.LeaderTransitions + 1}
	require.Error(t, b.Update(ctx, take), "a takeover from a read the holder renewed after")
	assert.Equal(t, "a", *getLease(t, cs, ns).Spec.HolderIdentity)

	// b takes the Lease from a fresh read (as after expiry): new nonce.
	becomeLeader(t, b)
	lease := getLease(t, cs, ns)
	assert.Equal(t, "b", *lease.Spec.HolderIdentity)
	nonceB, ok := b.Term()
	require.True(t, ok)
	assert.NotEqual(t, nonceA, nonceB)
	assert.Equal(t, nonceB, lease.Annotations[TermNonceAnnotation])

	// a's renew from its cached Lease is refused; b still holds.
	now = metav1.NewTime(time.Now())
	require.Error(t, a.Update(ctx, resourcelock.LeaderElectionRecord{HolderIdentity: "a", LeaseDurationSeconds: 15,
		AcquireTime: now, RenewTime: now, LeaderTransitions: recB.LeaderTransitions}))
	assert.Equal(t, "b", *getLease(t, cs, ns).Spec.HolderIdentity)
	_, _, err = a.Get(ctx)
	require.NoError(t, err)
	_, ok = a.Term()
	assert.False(t, ok, "a lost its term")
}

// A release (empty holder) rotates the nonce and ends the term.
func TestLeaseLock_ReleaseRotatesNonce(t *testing.T) {
	cs, ns := testClient(t)
	ctx := context.Background()
	l := newTestLock(t, cs, ns, "a")
	becomeLeader(t, l)
	before, _ := l.Term()
	rec, _, err := l.Get(ctx)
	require.NoError(t, err)
	now := metav1.NewTime(time.Now())
	require.NoError(t, l.Update(ctx, resourcelock.LeaderElectionRecord{LeaseDurationSeconds: 1, AcquireTime: now, RenewTime: now,
		LeaderTransitions: rec.LeaderTransitions}))
	_, ok := l.Term()
	assert.False(t, ok)
	after := getLease(t, cs, ns).Annotations[TermNonceAnnotation]
	assert.NotEqual(t, before, after)
	assert.Len(t, after, 32)
}

// A Lease left by a manager without fencing (no annotation at all) is taken
// over under a resourceVersion test, gets a nonce, and the acquisition adds
// the generation before the first epoch.
func TestLeaseLock_TakesOverAPlainLease(t *testing.T) {
	cs, ns := testClient(t)
	ctx := context.Background()
	holder, dur, tr := "old-manager", int32(15), int32(4)
	past := metav1.NewMicroTime(time.Now().Add(-time.Minute))
	_, err := cs.CoordinationV1().Leases(ns).Create(ctx, &coordinationv1.Lease{
		ObjectMeta: metav1.ObjectMeta{Name: LeaderElectionID, Namespace: ns},
		Spec: coordinationv1.LeaseSpec{HolderIdentity: &holder, LeaseDurationSeconds: &dur, LeaseTransitions: &tr,
			AcquireTime: &past, RenewTime: &past},
	}, metav1.CreateOptions{})
	require.NoError(t, err)
	l := newTestLock(t, cs, ns, "a")
	becomeLeader(t, l)
	lease := getLease(t, cs, ns)
	assert.Len(t, lease.Annotations[TermNonceAnnotation], 32)
	assert.NotContains(t, lease.Annotations, GenerationAnnotation)
	assert.Equal(t, int32(5), *lease.Spec.LeaseTransitions)

	uid := newUID()
	st := newTestAuthority(t, cs, l, &DirLog{Dir: t.TempDir()}).Evaluate(ctx, uid)
	require.False(t, st.Held, "%s: %s", st.Reason, st.Message)
	assert.Equal(t, "1", getLease(t, cs, ns).Annotations[GenerationAnnotation])
}

// The term-local guard: once the lease duration less the margin has passed
// on the boot clock since the last renew, the term is over and nothing is
// written.
func TestLeaseLock_TermLocalGuard(t *testing.T) {
	cs, ns := testClient(t)
	ctx := context.Background()
	l := newTestLock(t, cs, ns, "a")
	var offset time.Duration
	var mu sync.Mutex
	l.now = func() (time.Duration, bool) {
		n, ok := bootNow()
		mu.Lock()
		defer mu.Unlock()
		return n + offset, ok
	}
	becomeLeader(t, l)
	_, ok := l.Term()
	require.True(t, ok)
	mu.Lock()
	offset = testLeaseDuration - termMargin
	mu.Unlock()
	_, ok = l.Term()
	assert.False(t, ok)

	log := &DirLog{Dir: t.TempDir()}
	st := newTestAuthority(t, cs, l, log).Evaluate(ctx, newUID())
	assert.True(t, st.Held)
	assert.Equal(t, HeldNotLeader, st.Reason)
	assert.Zero(t, log.Appends(), "nothing is written after the term")
}

// Every mutationGuard constant declared in mutation_guard.go,
// mutation_guard_restore.go, mutation_guard_hostaction.go and
// mutation_guard_batch.go is listed by
// mutationGuards exactly once, and an
// ordinary build switches none off.
func TestMutationGuardsListed(t *testing.T) {
	var decls []ast.Decl
	for _, name := range []string{"mutation_guard.go", "mutation_guard_restore.go", "mutation_guard_hostaction.go",
		"mutation_guard_batch.go"} {
		f, err := parser.ParseFile(token.NewFileSet(), name, nil, 0)
		require.NoError(t, err)
		decls = append(decls, f.Decls...)
	}
	var declared []mutationGuard
	for _, d := range decls {
		gd, ok := d.(*ast.GenDecl)
		if !ok || gd.Tok != token.CONST {
			continue
		}
		for _, spec := range gd.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if id, isID := vs.Type.(*ast.Ident); !ok || !isID || id.Name != "mutationGuard" {
				continue
			}
			for _, v := range vs.Values {
				lit, ok := v.(*ast.BasicLit)
				require.True(t, ok)
				s, err := strconv.Unquote(lit.Value)
				require.NoError(t, err)
				declared = append(declared, mutationGuard(s))
			}
		}
	}
	require.NotEmpty(t, declared)
	listed := mutationGuards()
	assert.ElementsMatch(t, declared, listed)
	seen := map[mutationGuard]bool{}
	for _, g := range listed {
		assert.False(t, seen[g], "%s listed twice", g)
		seen[g] = true
		if !testingMutationBuild {
			assert.False(t, mutationOff(g), "%s is off in an ordinary build", g)
		}
	}
}
