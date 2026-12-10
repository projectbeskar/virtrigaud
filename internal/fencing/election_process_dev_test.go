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

package fencing

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/tools/leaderelection"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

// The multi-process election test: several manager processes (this test
// binary re-run as children) elect through the fencing lock with the real
// client-go leader elector against envtest's API server, and each leader
// acquires epochs for a set of Providers on a shared directory-backed
// authority log. The parent kills, pauses, stops at acquisition steps and
// gracefully stops leaders, and checks that every committed counter is
// unique and increasing, that the Lease epochs never go down, that no renew
// PATCH names an epoch, and that a deposed leader commits nothing.

// Child election timing: short, so a round takes seconds.
const (
	childLeaseDuration = 4 * time.Second
	childRenewDeadline = 3 * time.Second
	childRetryPeriod   = 500 * time.Millisecond
)

// Child environment.
const (
	envKubeconfig = "VIRTRIGAUD_FENCING_CHILD_KUBECONFIG"
	envNamespace  = "VIRTRIGAUD_FENCING_CHILD_NAMESPACE"
	envIdentity   = "VIRTRIGAUD_FENCING_CHILD_IDENTITY"
	envLogDir     = "VIRTRIGAUD_FENCING_CHILD_LOGDIR"
	envUIDs       = "VIRTRIGAUD_FENCING_CHILD_UIDS"
	envStopAt     = "VIRTRIGAUD_FENCING_CHILD_STOP_AT"
	envRounds     = "VIRTRIGAUD_FENCING_ELECTION_ROUNDS"
)

func init() { childMain = runElectionChild }

// stopPoints names the acquisition points a child can be stopped at.
var stopPoints = map[string]hookPoint{
	"after-reserve": hookAfterReserve,
	"after-floor":   hookAfterFloor,
	"after-commit":  hookAfterCommit,
}

// renewWatch flags a lock PATCH (one that writes /spec/) naming an epoch or
// the generation.
type renewWatch struct {
	next http.RoundTripper
	out  io.Writer
	mu   *sync.Mutex
}

func (w renewWatch) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method == http.MethodPatch && strings.Contains(req.URL.Path, "/leases/") && req.Body != nil {
		raw, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		_ = req.Body.Close()
		req.Body = io.NopCloser(bytes.NewReader(raw))
		if strings.Contains(string(raw), `"/spec/renewTime"`) &&
			(strings.Contains(string(raw), "epoch.") || strings.Contains(string(raw), "generation")) {
			w.mu.Lock()
			_, _ = fmt.Fprintf(w.out, "VIOLATION renew patch names an epoch: %s\n", raw)
			w.mu.Unlock()
		}
	}
	start := time.Now()
	resp, err := w.next.RoundTrip(req)
	if strings.Contains(req.URL.Path, "/leases/") {
		status := "error"
		if err == nil {
			status = strconv.Itoa(resp.StatusCode)
		}
		w.mu.Lock()
		_, _ = fmt.Fprintf(w.out, "TRACE %s %s %s %s\n", time.Now().Format("15:04:05.000"), req.Method, status, time.Since(start))
		w.mu.Unlock()
	}
	return resp, err
}

// runElectionChild is a manager process: it elects through the fencing lock
// and, while leading, evaluates every Provider every 100 ms, printing each
// newly committed epoch as "EPOCH <uid> <counter> <nonce> <identity>".
func runElectionChild() int {
	var mu sync.Mutex
	say := func(format string, args ...any) {
		mu.Lock()
		defer mu.Unlock()
		_, _ = fmt.Fprintf(os.Stdout, format+"\n", args...)
	}
	cfg, err := clientcmd.BuildConfigFromFlags("", os.Getenv(envKubeconfig))
	if err != nil {
		say("ERROR kubeconfig: %v", err)
		return 2
	}
	cfg.Timeout = childRenewDeadline / 2
	cfg.WrapTransport = func(rt http.RoundTripper) http.RoundTripper { return renewWatch{next: rt, out: os.Stdout, mu: &mu} }
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		say("ERROR client: %v", err)
		return 2
	}
	identity := os.Getenv(envIdentity)
	lock, err := NewLeaseLock(LeaseLockConfig{Client: cs.CoordinationV1(), Namespace: os.Getenv(envNamespace),
		Identity: identity, Generation: 1, LeaseDuration: childLeaseDuration})
	if err != nil {
		say("ERROR lock: %v", err)
		return 2
	}
	a, err := NewAuthority(Config{Client: cs, Lock: lock, Log: &DirLog{Dir: os.Getenv(envLogDir)}, InstallID: testInstallID,
		PolicyCheck: func(context.Context) error { return nil }})
	if err != nil {
		say("ERROR authority: %v", err)
		return 2
	}
	if p, ok := stopPoints[os.Getenv(envStopAt)]; ok {
		a.hook = func(at hookPoint) error {
			if at == p {
				say("AT %s", os.Getenv(envStopAt))
				select {} // until killed
			}
			return nil
		}
	}
	uids := strings.Split(os.Getenv(envUIDs), ",")
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM)
	defer cancel()
	leaderelection.RunOrDie(ctx, leaderelection.LeaderElectionConfig{
		Lock: lock, LeaseDuration: childLeaseDuration, RenewDeadline: childRenewDeadline, RetryPeriod: childRetryPeriod,
		ReleaseOnCancel: true, Name: "fencing-election-test",
		Callbacks: leaderelection.LeaderCallbacks{
			OnStartedLeading: func(ctx context.Context) {
				say("LEADING %s", identity)
				go func() {
					// Report a resume after a stop: a gap in this ticker.
					last := time.Now()
					for ctx.Err() == nil {
						time.Sleep(100 * time.Millisecond)
						if time.Since(last) > time.Second {
							say("RESUMED %s", identity)
						}
						last = time.Now()
					}
				}()
				for ctx.Err() == nil {
					for _, uid := range uids {
						// Every use is reported, so a resumed deposed
						// process using a cached epoch would show.
						st := a.Evaluate(ctx, uid)
						if !st.Held {
							say("EPOCH %s %d %s %s %d", uid, st.Epoch.Counter, st.TermNonce, identity, time.Now().UnixNano())
						}
					}
					time.Sleep(100 * time.Millisecond)
				}
			},
			OnStoppedLeading: func() { say("STOPPED %s", identity) },
		},
	})
	return 0
}

// epochReport is one EPOCH line.
type epochReport struct {
	uid      string
	counter  uint64
	nonce    string
	identity string
	at       int64
}

// child is a running child process.
type child struct {
	identity string
	cmd      *exec.Cmd
	mu       sync.Mutex
	lines    []string
	done     chan struct{}
	// stopping is set once the test sent the child SIGKILL or SIGTERM.
	stopping atomic.Bool
}

// signal sends sig to c, marking it stopping for SIGKILL and SIGTERM. A
// child that has already exited is not an error.
func (c *child) signal(sig syscall.Signal) {
	if sig == syscall.SIGKILL || sig == syscall.SIGTERM {
		c.stopping.Store(true)
	}
	_ = c.cmd.Process.Signal(sig)
}

func (c *child) has(prefix string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, l := range c.lines {
		if strings.HasPrefix(l, prefix) {
			return true
		}
	}
	return false
}

// electionHarness runs children against one namespace and log.
type electionHarness struct {
	t          *testing.T
	admin      kubernetes.Interface
	ns         string
	kubeconfig string
	logDir     string
	uids       []string
	mu         sync.Mutex
	children   []*child
	next       int
}

func (h *electionHarness) start(stopAt string) *child {
	h.t.Helper()
	h.mu.Lock()
	h.next++
	id := fmt.Sprintf("manager-%d", h.next)
	h.mu.Unlock()
	cmd := exec.Command(os.Args[0], "-test.run=^$") // #nosec G204 -- re-runs this test binary
	cmd.Env = append(os.Environ(), childEnv+"=1", envKubeconfig+"="+h.kubeconfig, envNamespace+"="+h.ns,
		envIdentity+"="+id, envLogDir+"="+h.logDir, envUIDs+"="+strings.Join(h.uids, ","), envStopAt+"="+stopAt)
	out, err := cmd.StdoutPipe()
	require.NoError(h.t, err)
	errPath := filepath.Join(h.logDir, id+".stderr")
	errFile, err := os.Create(errPath) // #nosec G304 -- under the test's directory
	require.NoError(h.t, err)
	cmd.Stderr = errFile
	require.NoError(h.t, cmd.Start())
	_ = errFile.Close()
	c := &child{identity: id, cmd: cmd, done: make(chan struct{})}
	h.t.Cleanup(func() {
		if !h.t.Failed() {
			return
		}
		c.mu.Lock()
		h.t.Logf("%s stdout:\n%s", id, strings.Join(c.lines, "\n"))
		c.mu.Unlock()
		if raw, err := os.ReadFile(errPath); err == nil { // #nosec G304 -- under the test's directory
			if len(raw) > 4000 {
				raw = raw[len(raw)-4000:]
			}
			h.t.Logf("%s stderr (tail):\n%s", id, raw)
		}
	})
	go func() {
		sc := bufio.NewScanner(out)
		sc.Buffer(make([]byte, 64*1024), 1<<20)
		for sc.Scan() {
			c.mu.Lock()
			c.lines = append(c.lines, sc.Text())
			c.mu.Unlock()
		}
		werr := cmd.Wait()
		c.mu.Lock()
		c.lines = append(c.lines, fmt.Sprintf("EXIT %s %v at %s", cmd.ProcessState, werr, time.Now().Format("15:04:05.000")))
		c.mu.Unlock()
		close(c.done)
	}()
	h.mu.Lock()
	h.children = append(h.children, c)
	h.mu.Unlock()
	h.t.Cleanup(func() { _ = cmd.Process.Kill(); <-c.done })
	return c
}

// ensureLive starts plain children until n are alive.
func (h *electionHarness) ensureLive(n int) {
	h.t.Helper()
	h.mu.Lock()
	live := 0
	for _, c := range h.children {
		select {
		case <-c.done:
		default:
			if !c.stopping.Load() {
				live++
			}
		}
	}
	h.mu.Unlock()
	for ; live < n; live++ {
		h.start("")
	}
}

// leader waits for a live child other than exclude holding the Lease and
// returns it.
func (h *electionHarness) leader(timeout time.Duration, exclude ...*child) *child {
	h.t.Helper()
	var found *child
	require.Eventually(h.t, func() bool {
		l, err := h.admin.CoordinationV1().Leases(h.ns).Get(context.Background(), LeaderElectionID, metav1.GetOptions{})
		if err != nil || l.Spec.HolderIdentity == nil {
			return false
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		for _, c := range h.children {
			select {
			case <-c.done:
				continue
			default:
			}
			excluded := c.stopping.Load() // killed: the Lease may still name it until it expires
			for _, x := range exclude {
				excluded = excluded || x == c
			}
			if !excluded && c.identity == *l.Spec.HolderIdentity && c.has("LEADING") {
				found = c
				return true
			}
		}
		return false
	}, timeout, 50*time.Millisecond)
	return found
}

// waitEpochs waits until c reported an epoch for every Provider.
func (h *electionHarness) waitEpochs(c *child, timeout time.Duration) {
	h.t.Helper()
	require.Eventually(h.t, func() bool {
		for _, uid := range h.uids {
			if !c.has("EPOCH " + uid + " ") {
				return false
			}
		}
		return true
	}, timeout, 50*time.Millisecond, "%s reported no epoch for every Provider", c.identity)
}

// reports collects every EPOCH line and every VIOLATION.
func (h *electionHarness) reports() ([]epochReport, []string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []epochReport
	var violations []string
	for _, c := range h.children {
		c.mu.Lock()
		for _, l := range c.lines {
			f := strings.Fields(l)
			switch {
			case len(f) == 6 && f[0] == "EPOCH":
				n, _ := strconv.ParseUint(f[2], 10, 64)
				at, _ := strconv.ParseInt(f[5], 10, 64)
				out = append(out, epochReport{uid: f[1], counter: n, nonce: f[3], identity: f[4], at: at})
			case strings.HasPrefix(l, "VIOLATION"), strings.HasPrefix(l, "ERROR"):
				violations = append(violations, c.identity+": "+l)
			}
		}
		c.mu.Unlock()
	}
	return out, violations
}

// leaseSampler polls the Lease and records any epoch that went down.
func (h *electionHarness) leaseSampler(ctx context.Context) func() []string {
	var mu sync.Mutex
	var problems []string
	last := map[string]uint64{}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for ctx.Err() == nil {
			l, err := h.admin.CoordinationV1().Leases(h.ns).Get(ctx, LeaderElectionID, metav1.GetOptions{})
			if err == nil {
				for _, uid := range h.uids {
					v, ok := l.Annotations[EpochAnnotation(uid)]
					if !ok {
						continue
					}
					n, _ := strconv.ParseUint(v, 10, 64)
					mu.Lock()
					if n < last[uid] {
						problems = append(problems, fmt.Sprintf("Lease epoch of %s went down from %d to %d", uid, last[uid], n))
					}
					last[uid] = n
					mu.Unlock()
				}
			}
			time.Sleep(50 * time.Millisecond)
		}
	}()
	return func() []string {
		<-done
		mu.Lock()
		defer mu.Unlock()
		return problems
	}
}

// checkTermsDoNotOverlap: the epochs of different terms are never in use
// at the same time: ordered by first use, each term's last use comes before
// the next term's first.
func checkTermsDoNotOverlap(t *testing.T, reports []epochReport) {
	t.Helper()
	type span struct {
		nonce, identity string
		first, last     int64
	}
	spans := map[string]*span{}
	for _, r := range reports {
		s, ok := spans[r.nonce]
		if !ok {
			spans[r.nonce] = &span{nonce: r.nonce, identity: r.identity, first: r.at, last: r.at}
			continue
		}
		s.first, s.last = min(s.first, r.at), max(s.last, r.at)
	}
	ordered := make([]*span, 0, len(spans))
	for _, s := range spans {
		ordered = append(ordered, s)
	}
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].first < ordered[j].first })
	for i := 1; i < len(ordered); i++ {
		if prev, cur := ordered[i-1], ordered[i]; prev.last >= cur.first {
			t.Errorf("terms overlap: %s (%s) used an epoch at %d, after %s (%s) first used one at %d",
				prev.nonce, prev.identity, prev.last, cur.nonce, cur.identity, cur.first)
		}
	}
}

// check verifies the invariants over everything reported so far.
func (h *electionHarness) check() {
	t := h.t
	t.Helper()
	reports, violations := h.reports()
	assert.Empty(t, violations)
	checkTermsDoNotOverlap(t, reports)
	owner := map[string]string{}
	perIdentity := map[string]uint64{}
	log := &DirLog{Dir: h.logDir}
	for _, uid := range h.uids {
		recs, err := log.Records(context.Background(), uid)
		require.NoError(t, err)
		reservedBy := map[uint64]string{}
		var prev uint64
		for _, r := range recs {
			if r.Kind != LogRecordReserve {
				continue
			}
			assert.Greater(t, r.Counter, prev, "reservations increase")
			prev = r.Counter
			reservedBy[r.Counter] = r.TermNonce
		}
		var maxReported uint64
		for _, r := range reports {
			if r.uid != uid {
				continue
			}
			key := fmt.Sprintf("%s/%d", uid, r.counter)
			if o, ok := owner[key]; ok && o != r.identity {
				t.Errorf("counter %s committed by both %s and %s", key, o, r.identity)
			}
			owner[key] = r.identity
			assert.Equal(t, reservedBy[r.counter], r.nonce, "counter %s reserved by the reporting term", key)
			pk := r.identity + "/" + uid
			if r.counter < perIdentity[pk] {
				t.Errorf("%s used counter %d of %s after %d", r.identity, r.counter, uid, perIdentity[pk])
			}
			perIdentity[pk] = r.counter
			maxReported = max(maxReported, r.counter)
		}
		f := floorOf(t, h.admin, h.ns, uid)
		le := leaseEpoch(t, h.admin, h.ns, uid)
		assert.GreaterOrEqual(t, le, maxReported, "the Lease holds the newest committed epoch")
		assert.GreaterOrEqual(t, f.issued, le, "the floor record is at or above the Lease")
	}
}

// TestElection_MultiProcess runs the fault classes against three to four
// manager processes.
func TestElection_MultiProcess(t *testing.T) {
	cfg := testEnv(t)
	admin, ns := testClient(t)
	user, err := env.AddUser(envtest.User{Name: "system:serviceaccount:" + ns + ":manager", Groups: []string{"system:masters"}}, cfg)
	require.NoError(t, err)
	kc, err := user.KubeConfig()
	require.NoError(t, err)
	kubeconfig := filepath.Join(t.TempDir(), "kubeconfig")
	require.NoError(t, os.WriteFile(kubeconfig, kc, 0o600))
	rounds := 2
	if v, err := strconv.Atoi(os.Getenv(envRounds)); err == nil && v > 0 {
		rounds = v
	}
	h := &electionHarness{t: t, admin: admin, ns: ns, kubeconfig: kubeconfig, logDir: t.TempDir(),
		uids: []string{newUID(), newUID()}}
	ctx, cancel := context.WithCancel(context.Background())
	stopSampler := h.leaseSampler(ctx)
	settle := 3 * childLeaseDuration

	for i := 0; i < 3; i++ {
		h.start("")
	}
	h.waitEpochs(h.leader(settle), settle)

	for round := 0; round < rounds; round++ {
		// SIGKILL the leader.
		h.ensureLive(3)
		l := h.leader(settle)
		l.signal(syscall.SIGKILL)
		h.start("")
		h.waitEpochs(h.leader(settle), settle)

		// SIGSTOP the leader past its lease, then let it run again: it is
		// deposed, commits nothing more, and stops leading.
		h.ensureLive(3)
		l = h.leader(settle)
		l.signal(syscall.SIGSTOP)
		next := h.leader(settle, l)
		h.waitEpochs(next, settle)
		require.NoError(t, l.cmd.Process.Signal(syscall.SIGCONT))
		require.Eventually(t, func() bool { return l.has("RESUMED") && l.has("STOPPED") }, settle, 50*time.Millisecond)
		l.signal(syscall.SIGKILL)
		h.start("")

		// Stop a new leader at each acquisition step and SIGKILL it there.
		for name := range stopPoints {
			cur := h.leader(settle)
			// Leave the stopper alone with the Lease: kill every other
			// live process, so the stopper leads and stops at name.
			stopper := h.start(name)
			h.mu.Lock()
			others := append([]*child(nil), h.children...)
			h.mu.Unlock()
			for _, c := range others {
				if c != stopper {
					c.signal(syscall.SIGKILL)
				}
			}
			require.Eventually(t, func() bool {
				select {
				case <-stopper.done:
					return true
				default:
				}
				return stopper.has("AT ") || stopper.has("EPOCH")
			}, settle, 50*time.Millisecond)
			assert.True(t, stopper.has("AT "+name), "the stopper stopped at %s", name)
			stopper.signal(syscall.SIGKILL)
			h.start("")
			h.waitEpochs(h.leader(settle, cur, stopper), settle)
		}

		// SIGTERM: a graceful stop releases the Lease (empty holder, new
		// nonce) and another process leads well before the lease expires.
		h.ensureLive(3)
		l = h.leader(settle)
		before := getLease(t, admin, ns).Annotations[TermNonceAnnotation]
		start := time.Now()
		l.signal(syscall.SIGTERM)
		<-l.done
		next = h.leader(settle, l)
		assert.NotEqual(t, before, getLease(t, admin, ns).Annotations[TermNonceAnnotation])
		h.waitEpochs(next, settle)
		t.Logf("round %d: graceful handover in %s", round, time.Since(start))
		h.start("")
		h.check()
	}

	cancel()
	assert.Empty(t, stopSampler())
	h.check()

	// With the admission policy installed, deleting the Lease is refused.
	policy, binding := AuthorityPolicy(ns, "system:serviceaccount:"+ns+":manager", LeaderElectionID, DefaultCeremonyGroup)
	policy.Name = AuthorityPolicyName + "-" + ns
	binding.Name, binding.Spec.PolicyName = policy.Name, policy.Name
	bctx := context.Background()
	_, err = admin.AdmissionregistrationV1().ValidatingAdmissionPolicies().Create(bctx, policy, metav1.CreateOptions{})
	require.NoError(t, err)
	_, err = admin.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Create(bctx, binding, metav1.CreateOptions{})
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = admin.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Delete(bctx, binding.Name, metav1.DeleteOptions{})
		_ = admin.AdmissionregistrationV1().ValidatingAdmissionPolicies().Delete(bctx, policy.Name, metav1.DeleteOptions{})
	})
	require.Eventually(t, func() bool {
		err := admin.CoordinationV1().Leases(ns).Delete(bctx, LeaderElectionID, metav1.DeleteOptions{})
		return err != nil && strings.Contains(err.Error(), "never deleted")
	}, 30*time.Second, 200*time.Millisecond)
}
