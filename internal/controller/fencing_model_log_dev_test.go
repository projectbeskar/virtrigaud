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

// The external authority log in the fencing protocol model
// (TestFencingProtocolModel): every seed runs the activation schedule on a
// log with outages and host revocations; one seed in fmObjectLogEvery runs
// it on the real object log (fencing.ObjectLog on the in-process
// object-lock store, records signed by the development signer, checkpoints
// every three records) instead of the in-memory log. Terms are configured
// with or without the outage grace, and with the revocation effect and
// queue hook the Host controller supplies. Added properties, after every
// step:
//
//  7. NO-JAM: no evaluation holds a Provider for a jammed log (the model
//     tampers with no store);
//  8. EFFECT-BEFORE-APPLIED: every revocation at or before a floor record's
//     applied position has had its effect applied;
//  9. QUEUE-FIRST: no reservation is appended while a revocation queued
//     during an outage is not yet in the log;
//
// and at the end, after the outage ends and the fresh term evaluates both
// Providers (liveness): every revocation that returned is in the log and no
// floor record queues any (P-REV).

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/hex"
	"fmt"
	"net/http"
	"strconv"
	"sync"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/projectbeskar/virtrigaud/internal/fencing"
	"github.com/projectbeskar/virtrigaud/internal/operation"
	"github.com/projectbeskar/virtrigaud/internal/storage/s3lockfake"
)

// fmObjectLogEvery: one seed in this many runs on the real object log.
const fmObjectLogEvery = 4

// fmLogEvent is one record appended to the log.
type fmLogEvent struct {
	provider  string
	kind      fencing.LogRecordKind
	pos       fencing.LogPosition
	enrolment string
}

// fmLog wraps the model's authority log: it can be taken down (an outage)
// and it records every append in order.
type fmLog struct {
	inner fencing.AuthorityLog
	srv   *s3lockfake.Server // the object store of an object-log seed

	mu      sync.Mutex
	down    bool
	history []fmLogEvent
	// onAppend is told of every append, before it is recorded.
	onAppend func(fmLogEvent)
}

// setDown takes the log down or brings it back.
func (l *fmLog) setDown(down bool) {
	l.mu.Lock()
	l.down = down
	l.mu.Unlock()
	if l.srv != nil {
		code := 0
		if down {
			code = http.StatusServiceUnavailable
		}
		l.srv.FailWith("", code)
	}
}

func (l *fmLog) isDown() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.down
}

// Records implements fencing.AuthorityLog.
func (l *fmLog) Records(ctx context.Context, uid string) ([]fencing.LogRecord, error) {
	if l.isDown() && l.srv == nil {
		return nil, fmt.Errorf("model log: %w", fencing.ErrLogUnavailable)
	}
	return l.inner.Records(ctx, uid)
}

// Append implements fencing.AuthorityLog.
func (l *fmLog) Append(ctx context.Context, rec fencing.LogRecord) (fencing.LogRecord, error) {
	if l.isDown() && l.srv == nil {
		return fencing.LogRecord{}, fmt.Errorf("model log: %w", fencing.ErrLogUnavailable)
	}
	out, err := l.inner.Append(ctx, rec)
	if err != nil {
		return out, err
	}
	ev := fmLogEvent{provider: rec.ProviderUID, kind: rec.Kind, pos: rec.Position, enrolment: rec.EnrolmentID}
	if l.onAppend != nil {
		l.onAppend(ev)
	}
	l.mu.Lock()
	l.history = append(l.history, ev)
	l.mu.Unlock()
	return out, nil
}

// ObjectLockMode reports the object log's mode (the in-memory log has none).
func (l *fmLog) ObjectLockMode() string {
	if m, ok := l.inner.(interface{ ObjectLockMode() string }); ok {
		return m.ObjectLockMode()
	}
	return ""
}

// logged reports whether enrolment's revocation is in the history.
func (l *fmLog) logged(provider, enrolment string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, ev := range l.history {
		if ev.provider == provider && ev.kind == fencing.LogRecordRevokeHost && ev.enrolment == enrolment {
			return true
		}
	}
	return false
}

// fmRevocations is the model's view of host revocations.
type fmRevocations struct {
	mu sync.Mutex
	// applied counts the effects applied per provider/enrolment.
	applied map[string]int
	// queued are revocations queued during an outage (provider/enrolment).
	queued map[string]bool
	// returned are revocations whose Revoke returned without error.
	returned map[string]bool
	// past are each host's replaced enrolments (hex).
	past map[string][]string
}

func revKey(provider, enrolment string) string { return provider + "/" + enrolment }

// newFMLog builds a seed's log: in memory, or, every fmObjectLogEvery seeds,
// the real object log.
func newFMLog(t interface{ Fatalf(string, ...any) }, seed uint64) *fmLog {
	if seed%fmObjectLogEvery != 0 {
		return &fmLog{inner: &fmMemLog{recs: map[string][]fencing.LogRecord{}}}
	}
	srv := s3lockfake.New("model-authority-log")
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("anchor key: %v", err)
	}
	signer, err := operation.NewDevSigner(key, fmInstall, time.Now)
	if err != nil {
		t.Fatalf("signer: %v", err)
	}
	store, err := fencing.NewS3LogStore(fencing.S3LogStoreConfig{Endpoint: srv.Endpoint(), Bucket: "model-authority-log",
		UsePathStyle: true, AccessKeyID: "model", SecretAccessKey: "model"})
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	ol, err := fencing.NewObjectLog(fencing.ObjectLogConfig{Store: store, Prefix: "model", TrustDomain: operation.DevAuthorityTrustDomain, InstallID: fmInstall, Signer: signer,
		Anchors: []*x509.Certificate{signer.Anchor()}, Retention: fencing.MinLogRetention, Now: srv.Now})
	if err != nil {
		t.Fatalf("object log: %v", err)
	}
	if _, err := ol.Qualify(context.Background()); err != nil {
		t.Fatalf("qualify: %v", err)
	}
	return &fmLog{inner: ol, srv: srv}
}

// authorityConfig adds the log's part of a term's authority configuration:
// the revocation effect and queue hook, checkpoints and, for some terms, the
// outage grace.
func (w *fmWorld) authorityConfig(cfg *fencing.Config) {
	cfg.RevocationEffect = func(_ context.Context, provider string, r fencing.Revocation) error {
		w.rev.mu.Lock()
		w.rev.applied[revKey(provider, r.EnrolmentID)]++
		w.rev.mu.Unlock()
		return nil
	}
	cfg.OnRevocationQueued = func(provider string, r fencing.Revocation) {
		w.rev.mu.Lock()
		w.rev.queued[revKey(provider, r.EnrolmentID)] = true
		w.rev.mu.Unlock()
	}
	cfg.CheckpointEvery = 3
	if w.r.IntN(2) == 0 {
		cfg.LogOutageGrace = fencing.MaxLogOutageGrace
	}
}

// checkAppend checks QUEUE-FIRST as a record is appended.
func (w *fmWorld) checkAppend(ev fmLogEvent) {
	if ev.kind != fencing.LogRecordReserve {
		return
	}
	w.rev.mu.Lock()
	var waiting []string
	for k := range w.rev.queued {
		waiting = append(waiting, k)
	}
	w.rev.mu.Unlock()
	for _, k := range waiting {
		provider, enrolment := k[:len(fmProviders[0])], k[len(fmProviders[0])+1:]
		if provider == ev.provider && !w.log.logged(provider, enrolment) {
			w.violate("QUEUE-FIRST: reservation at %d/%d appended while the revocation of %s queued in an outage is not logged",
				ev.pos.Incarnation, ev.pos.Seq, enrolment[24:])
		}
	}
}

// floorApplied reads provider's floor record's applied position (zero
// without one).
func (w *fmWorld) floorApplied(provider string) (fencing.LogPosition, string) {
	cm, err := w.cs.CoreV1().ConfigMaps(fmNamespace).Get(w.ctx, fencing.FloorName(provider), metav1.GetOptions{})
	if err != nil {
		return fencing.LogPosition{}, ""
	}
	inc, _ := strconv.ParseUint(cm.Data["ealAppliedIncarnation"], 10, 64)
	seq, _ := strconv.ParseUint(cm.Data["ealAppliedSeq"], 10, 64)
	return fencing.LogPosition{Incarnation: inc, Seq: seq}, cm.Data["pendingRevocations"]
}

// checkLog checks EFFECT-BEFORE-APPLIED after a step.
func (w *fmWorld) checkLog() {
	w.log.mu.Lock()
	hist := append([]fmLogEvent(nil), w.log.history...)
	w.log.mu.Unlock()
	for _, p := range fmProviders {
		applied, _ := w.floorApplied(p)
		for _, ev := range hist {
			if ev.provider != p || ev.kind != fencing.LogRecordRevokeHost || applied.Less(ev.pos) {
				continue
			}
			w.rev.mu.Lock()
			n := w.rev.applied[revKey(p, ev.enrolment)]
			w.rev.mu.Unlock()
			if n == 0 {
				w.violate("EFFECT-BEFORE-APPLIED: the floor record of %s passed the revocation at %d/%d without its effect",
					p[:4], ev.pos.Incarnation, ev.pos.Seq)
			}
		}
	}
}

// logStep runs one of the log's actions: an outage toggle, or the
// revocation of a host's replaced enrolment by any term.
func (w *fmWorld) logStep() {
	if w.r.IntN(3) == 0 {
		down := !w.log.isDown()
		w.log.setDown(down)
		if down {
			w.stats.outages.Add(1)
		}
		w.logf("log down=%v", down)
		return
	}
	h := w.pickHost()
	w.rev.mu.Lock()
	past := w.rev.past[h.name]
	w.rev.mu.Unlock()
	var e string
	if len(past) == 0 {
		b := make([]byte, 16)
		_, _ = cryptoRandRead(w.r, b)
		e = hex.EncodeToString(b)
	} else {
		e = past[w.r.IntN(len(past))]
	}
	t := w.pickTerm()
	out, err := t.auth.Revoke(w.ctx, h.provider, fencing.Revocation{HostID: h.name, EnrolmentID: e})
	w.logf("term %d: revoke %s of %s -> %s %v", t.idx, e[24:], h.name, out, err)
	w.rev.mu.Lock()
	defer w.rev.mu.Unlock()
	if w.rev.applied[revKey(h.provider, e)] == 0 {
		w.violate("FAIL-SAFE: the revocation of %s returned (%s, %v) without its effect", e[24:], out, err)
	}
	if err == nil {
		w.rev.returned[revKey(h.provider, e)] = true
	}
	switch out {
	case fencing.RevocationLogged:
		w.stats.revLogged.Add(1)
	case fencing.RevocationQueued:
		w.stats.revQueued.Add(1)
	}
}

// replaced records h's enrolment as replaced by a re-key.
func (w *fmWorld) replaced(h *fmHost) {
	if !h.enrolled {
		return
	}
	w.rev.mu.Lock()
	w.rev.past[h.name] = append(w.rev.past[h.name], hex.EncodeToString(h.enrol))
	w.rev.mu.Unlock()
}

// checkRevocationsLogged checks P-REV at the end of a seed.
func (w *fmWorld) checkRevocationsLogged() {
	for _, p := range fmProviders {
		if _, pending := w.floorApplied(p); pending != "" && pending != "[]" {
			w.violate("P-REV: %s still queues revocations %s", p[:4], pending)
		}
	}
	w.rev.mu.Lock()
	defer w.rev.mu.Unlock()
	for k := range w.rev.returned {
		provider, enrolment := k[:len(fmProviders[0])], k[len(fmProviders[0])+1:]
		if !w.log.logged(provider, enrolment) {
			w.violate("P-REV: the revocation of %s returned but is not in the log", enrolment[24:])
		}
	}
}
