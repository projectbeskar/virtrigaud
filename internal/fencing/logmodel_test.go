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
	"fmt"
	"math/rand"
	"net/http"
	"os"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// The protocol model of the external authority log: random runs of manager
// terms (the real lock, acquisition, revocation and checkpoint code on the
// API server, and the real object log on the object-lock fake) with log
// outages, crashes at every acquisition and revocation step, revocations
// during outages, and etcd restores of the floor record. After every step:
//
//   - EPOCH-UNIQUE: no counter is handed to two terms, and counters rise
//     with terms;
//   - FLOOR-MONOTONE: the floor record's issued counter and applied
//     position never go down (except by a restore);
//   - EFFECT-BEFORE-APPLIED: every revocation at or before the floor
//     record's applied position has had its effect applied;
//   - QUEUE-FIRST: no reservation is appended after a revocation was
//     queued and before that revocation is in the log;
//   - NO-JAM: the log never jams (the model injects no store tampering);
//
// and at the end of each run, after the outage ends and a fresh leader
// evaluates (liveness): every revocation that returned is in the log and
// the queue is empty (P-REV), and the Provider is not held, unless a
// restore took the floor record back (the stated residuals: an etcd restore
// is held until a ceremony, and a restore during an outage may lose a
// queued revocation).

// Model knobs: VIRTRIGAUD_LOG_MODEL_RUNS seeds (default 6), each of
// VIRTRIGAUD_LOG_MODEL_STEPS steps (default 30).
const (
	logModelRunsEnv  = "VIRTRIGAUD_LOG_MODEL_RUNS"
	logModelStepsEnv = "VIRTRIGAUD_LOG_MODEL_STEPS"
	logModelSeedEnv  = "VIRTRIGAUD_LOG_MODEL_SEED"
)

// envInt reads a positive integer from the environment.
func envInt(name string, def int) int {
	if v, err := strconv.Atoi(os.Getenv(name)); err == nil && v > 0 {
		return v
	}
	return def
}

// modelManager is one manager process: its lock, authority and own log
// reader (its own cache, as a separate process has).
type modelManager struct {
	lock *LeaseLock
	auth *Authority
}

// logModel is one run.
type logModel struct {
	t       *testing.T
	rng     *rand.Rand
	cs      kubernetes.Interface
	ns      string
	f       *logFixture
	sink    *revocationSink
	uid     string
	mgrs    []*modelManager
	outage  bool
	trace   []string
	counter map[uint64]string // counter -> term nonce
	terms   map[string]uint64 // term nonce -> its first counter
	lastCtr uint64
	floorHi floorRecord
	// returned are the revocations whose Revoke returned without error.
	returned map[string]bool
	// queuedAt is the log head when each revocation was queued.
	queuedAt map[string]LogPosition
	restored bool
	// lostQueue: a restore dropped a queued revocation (R-REVQUEUE).
	lostQueue bool
	snapshot  map[string]string
}

// fail reports a property violation with the trace.
func (m *logModel) fail(format string, args ...any) {
	m.t.Helper()
	m.t.Fatalf("%s\ntrace:\n  %s", fmt.Sprintf(format, args...), joinTrace(m.trace))
}

func joinTrace(tr []string) string {
	out := ""
	for i, s := range tr {
		if i > 0 {
			out += "\n  "
		}
		out += s
	}
	return out
}

// newManager adds a manager.
func (m *logModel) newManager() *modelManager {
	l := newTestLock(m.t, m.cs, m.ns, fmt.Sprintf("m%d", len(m.mgrs)))
	log := m.f.newLog(m.t, m.f.signer)
	_, err := log.Qualify(context.Background())
	require.NoError(m.t, err)
	a := logAuthority(m.t, m.cs, l, log, m.sink, func(c *Config) { c.CheckpointEvery = 3 })
	mm := &modelManager{lock: l, auth: a}
	m.mgrs = append(m.mgrs, mm)
	return mm
}

// records reads the log through a fresh reader.
func (m *logModel) records() []LogRecord {
	m.t.Helper()
	if m.outage {
		m.f.srv.FailWith("", 0)
		defer m.f.srv.FailWith("", http.StatusServiceUnavailable)
	}
	recs, err := m.f.newLog(m.t, m.f.signer).Records(context.Background(), m.uid)
	if err != nil {
		m.fail("NO-JAM: the log does not read: %v", err)
	}
	return recs
}

// allRecords decodes every record version of the Provider straight from the
// store (checkpoints notwithstanding), in key order.
func (m *logModel) allRecords() []LogRecord {
	m.t.Helper()
	pp := providerLogPrefix(testLogPrefix, testInstallHex, m.uid)
	var out []LogRecord
	for _, k := range m.f.srv.Keys() {
		if _, ok := parseRecordKey(pp, k); !ok {
			continue
		}
		for _, v := range m.f.srv.Versions(k) {
			o, err := openRecord(v.Body, anchorsOf(m.f.anchor), testAuthorityTD, testInstallID)
			require.NoError(m.t, err)
			out = append(out, o.rec)
		}
	}
	return out
}

// floor reads the floor record (absent: zero).
func (m *logModel) floor() floorRecord {
	f, err := (&objects{client: m.cs, namespace: m.ns, leaseName: LeaderElectionID}).readFloor(context.Background(), m.uid)
	require.NoError(m.t, err)
	return f
}

// crashHook returns a hook that stops at a random point (or nil).
func (m *logModel) crashHook() (func(hookPoint) error, string) {
	if m.rng.Intn(4) != 0 {
		return nil, ""
	}
	points := []hookPoint{hookAfterGenesis, hookBeforeMarker, hookAfterMarker, hookAfterReserve, hookAfterFloor,
		hookAfterCommit, hookAfterRevokeRecord, hookAfterRevokeEffect}
	p := points[m.rng.Intn(len(points))]
	return func(q hookPoint) error {
		if q == p {
			return errHookAbort
		}
		return nil
	}, fmt.Sprintf(" crash@%d", p)
}

// step runs one random action.
func (m *logModel) step() {
	ctx := context.Background()
	switch r := m.rng.Intn(100); {
	case r < 15:
		mm := m.mgrs[m.rng.Intn(len(m.mgrs))]
		becomeLeader(m.t, mm.lock)
		m.trace = append(m.trace, fmt.Sprintf("term %s", mm.lock.Identity()))
	case r < 25:
		m.outage = !m.outage
		code := 0
		if m.outage {
			code = http.StatusServiceUnavailable
		}
		m.f.srv.FailWith("", code)
		m.trace = append(m.trace, fmt.Sprintf("outage=%v", m.outage))
	case r < 60:
		mm := m.mgrs[m.rng.Intn(len(m.mgrs))]
		hook, desc := m.crashHook()
		mm.auth.hook = hook
		st := mm.auth.Evaluate(ctx, m.uid)
		mm.auth.hook = nil
		m.trace = append(m.trace, fmt.Sprintf("evaluate %s%s -> held=%v %s epoch=%d", mm.lock.Identity(), desc, st.Held, st.Reason, st.Epoch.Counter))
		if st.Held && st.Reason == HeldLogJammed {
			m.fail("NO-JAM: held jammed: %s", st.Message)
		}
		if !st.Held {
			m.checkEpoch(st)
		}
	case r < 85:
		mm := m.mgrs[m.rng.Intn(len(m.mgrs))]
		e := testEnrolment(byte(m.rng.Intn(6) + 1))
		var head LogPosition
		if recs := m.records(); len(recs) > 0 {
			head = recs[len(recs)-1].Position
		}
		hook, desc := m.crashHook()
		mm.auth.hook = hook
		out, err := mm.auth.Revoke(ctx, m.uid, Revocation{HostID: "host-" + e[30:], EnrolmentID: e})
		mm.auth.hook = nil
		m.trace = append(m.trace, fmt.Sprintf("revoke %s %s%s -> %s %v", mm.lock.Identity(), e[28:], desc, out, err))
		if m.sink.count(e) == 0 && !errors.Is(err, errHookAbort) {
			m.fail("FAIL-SAFE: revocation %s returned (%s, %v) without its effect", e, out, err)
		}
		if err == nil {
			m.returned[e] = true
		}
		if out == RevocationQueued {
			if _, ok := m.queuedAt[e]; !ok {
				m.queuedAt[e] = head
			}
		}
	case r < 92:
		if fl := m.floor(); fl.exists && m.snapshot == nil {
			m.snapshot = fl.data
			m.trace = append(m.trace, "snapshot floor")
		}
	default:
		if m.snapshot == nil {
			return
		}
		cm, err := m.cs.CoreV1().ConfigMaps(m.ns).Get(ctx, FloorName(m.uid), metav1.GetOptions{})
		require.NoError(m.t, err)
		if cm.Data[floorKeyPending] != m.snapshot[floorKeyPending] && cm.Data[floorKeyPending] != "" && cm.Data[floorKeyPending] != "[]" {
			m.lostQueue = true
		}
		cm.Data = m.snapshot
		_, err = m.cs.CoreV1().ConfigMaps(m.ns).Update(ctx, cm, metav1.UpdateOptions{})
		require.NoError(m.t, err)
		m.restored = true
		m.floorHi = floorRecord{}
		m.trace = append(m.trace, "restore floor")
	}
	m.checkInvariants()
}

// checkEpoch checks EPOCH-UNIQUE for a returned epoch: a counter belongs to
// one term, and a term's first counter is above every earlier term's.
func (m *logModel) checkEpoch(st State) {
	c := st.Epoch.Counter
	if n, ok := m.counter[c]; ok && n != st.TermNonce {
		m.fail("EPOCH-UNIQUE: counter %d handed to two terms", c)
	}
	if _, seen := m.terms[st.TermNonce]; !seen {
		if c <= m.lastCtr {
			m.fail("EPOCH-UNIQUE: the first counter %d of a new term is not above %d", c, m.lastCtr)
		}
		m.terms[st.TermNonce] = c
	}
	m.counter[c] = st.TermNonce
	m.lastCtr = max(m.lastCtr, c)
}

// checkInvariants checks the per-step properties.
func (m *logModel) checkInvariants() {
	fl := m.floor()
	if !fl.exists {
		return
	}
	if m.floorHi.exists && (fl.issued < m.floorHi.issued || fl.applied.Less(m.floorHi.applied)) {
		m.fail("FLOOR-MONOTONE: floor record went from %d@%v to %d@%v", m.floorHi.issued, m.floorHi.applied, fl.issued, fl.applied)
	}
	m.floorHi = fl
	recs := m.records()
	for _, r := range recs {
		if r.Kind == LogRecordRevokeHost && !fl.applied.Less(r.Position) && m.sink.count(r.EnrolmentID) == 0 {
			m.fail("EFFECT-BEFORE-APPLIED: the floor record passed the revocation of %s at %v without its effect", r.EnrolmentID, r.Position)
		}
	}
	all := m.allRecords()
	for e, at := range m.queuedAt {
		var revAt LogPosition
		for _, r := range all {
			if r.Kind == LogRecordRevokeHost && r.EnrolmentID == e {
				revAt = r.Position
				break
			}
		}
		for _, r := range all {
			if r.Kind == LogRecordReserve && at.Less(r.Position) && (revAt.IsZero() || r.Position.Less(revAt)) && !m.restored {
				m.fail("QUEUE-FIRST: reservation at %v appended while the revocation of %s queued at %v was not logged before it",
					r.Position, e, at)
			}
		}
	}
}

// finish ends the outage, lets a fresh leader evaluate, and checks
// liveness and P-REV.
func (m *logModel) finish() {
	m.outage = false
	m.f.srv.FailWith("", 0)
	mm := m.newManager()
	becomeLeader(m.t, mm.lock)
	var st State
	for i := 0; i < 6; i++ {
		st = mm.auth.Evaluate(context.Background(), m.uid)
	}
	m.trace = append(m.trace, fmt.Sprintf("final evaluate -> held=%v %s", st.Held, st.Reason))
	m.checkInvariants()
	if m.restored {
		return
	}
	if st.Held {
		m.fail("LIVENESS: a fresh leader is held after the outage: %s: %s", st.Reason, st.Message)
	}
	m.checkEpoch(st)
	if fl := m.floor(); len(fl.pending) != 0 {
		m.fail("P-REV: %d revocations still queued", len(fl.pending))
	}
	recs := m.records()
	for e := range m.returned {
		if !revokedIn(recs, e) && !m.lostQueue {
			m.fail("P-REV: the revocation of %s returned but is not in the log", e)
		}
	}
}

// TestFencingLogProtocolModel runs the model (see above).
func TestFencingLogProtocolModel(t *testing.T) {
	cs, _ := testClient(t)
	runs, steps := envInt(logModelRunsEnv, 6), envInt(logModelStepsEnv, 30)
	first := int64(envInt(logModelSeedEnv, 1))
	for seed := first; seed < first+int64(runs); seed++ {
		t.Run(fmt.Sprintf("seed-%d", seed), func(t *testing.T) {
			_, ns := testClient(t)
			m := &logModel{t: t, rng: rand.New(rand.NewSource(seed)), cs: cs, ns: ns, f: newLogFixture(t), sink: newRevocationSink(),
				uid: newUID(), counter: map[uint64]string{}, terms: map[string]uint64{}, returned: map[string]bool{}, queuedAt: map[string]LogPosition{}}
			for i := 0; i < 3; i++ {
				m.newManager()
			}
			becomeLeader(t, m.mgrs[0].lock)
			for i := 0; i < steps; i++ {
				m.step()
			}
			m.finish()
		})
	}
}
