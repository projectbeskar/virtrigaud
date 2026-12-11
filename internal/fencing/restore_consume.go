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
	"slices"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	infrav1alpha1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1alpha1"
)

// The consumption of an approved restore request reads the request and its
// approvals uncached, through the API reader, between two reads of the
// v1alpha1 APIService that must both find it served locally (no aggregated
// server could answer the reads) at one resourceVersion; and the manager
// must itself have seen that resourceVersion at least
// APIServiceSettleInterval earlier (on its own clock, never the server's
// times), so that a delegation to an aggregated server and back between
// two reads is noticed. The full evaluation then runs again under the
// evaluation lock of every covered Provider, and the consumed records are
// appended in the same critical section, built from that evaluation.

// APIServiceSettleInterval is how long the manager must have seen the
// v1alpha1 APIService at one resourceVersion before it consumes a request.
const APIServiceSettleInterval = 30 * time.Second

// errAPIServiceChanged reports an APIService that changed between the reads
// around a consumption.
var errAPIServiceChanged = errors.New("the v1alpha1 APIService changed while the request was read")

// errNoConsumptionEvidence reports a resumed consumption that no authority
// log backs: no log holds the request's consumed record, a restore record of
// it or its issuer certification.
var errNoConsumptionEvidence = errors.New("no authority log records the request's consumption, restore or issuer certification; " +
	"a resumed ceremony needs one")

// apiServiceRV reads the v1alpha1 APIService uncached and returns its
// resourceVersion; one that delegates to an aggregated server is an error.
func apiServiceRV(ctx context.Context, r client.Reader) (string, error) {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(apiServiceGVK)
	if err := r.Get(ctx, client.ObjectKey{Name: RecoveryAPIServiceName}, u); err != nil {
		return "", fmt.Errorf("read APIService %s: %w", RecoveryAPIServiceName, err)
	}
	svc, found, err := unstructured.NestedFieldNoCopy(u.Object, "spec", "service")
	if (err != nil || (found && svc != nil)) && !mutationOff(guardExecAPIServiceLocal) {
		return "", fmt.Errorf("APIService %s delegates to an aggregated server", RecoveryAPIServiceName)
	}
	// The uid and the resourceVersion together name one version of one
	// object: an APIService deleted and re-created never reuses a version
	// seen before.
	return string(u.GetUID()) + "/" + u.GetResourceVersion(), nil
}

// apiServiceSeen keeps when this process first saw each version (uid and
// resourceVersion) of the APIService, on its own monotonic clock, within
// one leadership term.
type apiServiceSeen struct {
	mu   sync.Mutex
	term string
	seen map[string]time.Time
}

// note records rv as seen now in term, unless seen before in it, and
// returns how long ago it was first seen; a new term forgets everything.
func (s *apiServiceSeen) note(term, rv string, now time.Time) time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.seen == nil || s.term != term {
		s.seen, s.term = map[string]time.Time{}, term
	}
	first, ok := s.seen[rv]
	if !ok {
		s.seen[rv] = now
		if len(s.seen) > 64 {
			for k, t := range s.seen {
				if k != rv && now.Sub(t) > time.Hour {
					delete(s.seen, k)
				}
			}
		}
		return 0
	}
	return now.Sub(first)
}

// noteAPIService reads the APIService and records its resourceVersion as
// seen (every evaluation of a restore request does, so a settled version is
// usually known by the time the approvals are in).
func (x *RestoreExecutor) noteAPIService(ctx context.Context, r client.Reader) {
	if rv, err := apiServiceRV(ctx, r); err == nil {
		x.seen.note(x.term(), rv, x.monotonic())
	}
}

// term is the manager's current term nonce ("" without one).
func (x *RestoreExecutor) term() string {
	n, ok := x.Authority.cfg.Lock.Term()
	if !ok {
		return ""
	}
	return n
}

// lockProviders takes the evaluation lock of every Provider in uids, in uid
// order (so two callers never deadlock), and returns the unlock.
func (a *Authority) lockProviders(uids []string) func() {
	sorted := slices.Clone(uids)
	slices.Sort(sorted)
	sorted = slices.Compact(sorted)
	var held []*sync.Mutex
	for _, u := range sorted {
		held = append(held, a.lockProvider(u))
	}
	return func() {
		for i := len(held) - 1; i >= 0; i-- {
			held[i].Unlock()
		}
	}
}

// consumeOutcome is what consume did.
type consumeOutcome struct {
	// record is the consumed request record (set when the evaluation
	// approved).
	record *ConsumedRequest
	// ev is the evaluation taken in the critical section.
	ev RecoveryEvaluation
	// settle is how long to wait for the APIService to settle (0: it is
	// settled).
	settle time.Duration
}

// consume runs the consumption of fr: the APIService read before, the
// request read uncached, the full evaluation (approvals listed uncached)
// under every covered Provider's evaluation lock, the APIService read
// after, and, in the same critical section when appendRecords is set, the
// ceremony hold of the covered Providers and the request_consumed record
// of every covered Provider whose log reads, built from that evaluation.
// With resume set the evaluation does not refuse a request already
// consumed (its own ceremony resumes and needs the approver list again).
func (x *RestoreExecutor) consume(ctx context.Context, r *RecoveryReconciler, fr *infrav1alpha1.FencingRecoveryRequest,
	w *restoreWorld, appendRecords, resume bool, certifiedAt time.Time) (consumeOutcome, error) {
	return x.consumeWith(ctx, r, fr, w, consumeOptions{appendRecords: appendRecords, resume: resume, certifiedAt: certifiedAt,
		hold: appendRecords})
}

// consumeOptions are consume's options: appendRecords, resume and
// certifiedAt as consume takes them, and hold, which places the ceremony
// hold on the covered Providers with the records (a restore; a clock-floor
// reset holds no Provider).
type consumeOptions struct {
	appendRecords, resume, hold bool
	certifiedAt                 time.Time
}

// consumeWith is consume with its options.
func (x *RestoreExecutor) consumeWith(ctx context.Context, r *RecoveryReconciler, fr *infrav1alpha1.FencingRecoveryRequest,
	w *restoreWorld, o consumeOptions) (consumeOutcome, error) {
	appendRecords, resume, certifiedAt := o.appendRecords, o.resume, o.certifiedAt
	if resume && !w.consumedEvidence() && !mutationOff(guardExecResumeNeedsLogEvidence) {
		// The relaxed evaluation of a resumed ceremony needs a log's
		// evidence of the request's full consumption.
		return consumeOutcome{}, errNoConsumptionEvidence
	}
	rv, err := apiServiceRV(ctx, r.APIReader)
	if err != nil {
		return consumeOutcome{}, err
	}
	if since := x.seen.note(x.term(), rv, x.monotonic()); since < x.settleInterval() && !mutationOff(guardExecAPIServiceSettled) {
		return consumeOutcome{settle: x.settleInterval() - since}, nil
	}
	uids := make([]string, 0, len(w.restored))
	for _, p := range w.restored {
		uids = append(uids, p.UID)
	}
	unlock := x.Authority.lockProviders(uids)
	defer unlock()
	fresh := &infrav1alpha1.FencingRecoveryRequest{}
	if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(fr), fresh); err != nil {
		return consumeOutcome{}, fmt.Errorf("read the request uncached: %w", err)
	}
	if fresh.UID != fr.UID {
		return consumeOutcome{}, errors.New("the request was replaced by another of the same name")
	}
	ev := r.evaluateWith(ctx, fresh, evalSources{log: restoreLog{a: x.Authority, w: w, locked: true}, lists: r.APIReader,
		resume: resume, certifiedAt: certifiedAt})
	if ev.Status.Phase != infrav1alpha1.PhaseApproved || ev.Transient != nil {
		return consumeOutcome{ev: ev}, nil
	}
	after, err := apiServiceRV(ctx, r.APIReader)
	if err != nil {
		return consumeOutcome{}, err
	}
	if after != rv && !mutationOff(guardExecAPIServiceSameRV) {
		return consumeOutcome{}, errAPIServiceChanged
	}
	c, err := ConsumedRecord(r.InstallID, fresh, ev)
	if err != nil {
		return consumeOutcome{}, err
	}
	if appendRecords {
		if o.hold {
			x.Authority.holdCeremony(uids, string(fr.UID))
		}
		for _, p := range w.restored {
			if w.surveys[p.UID].Jam != nil {
				// A jammed log takes no record: its restore record carries
				// the request instead.
				continue
			}
			if _, err := x.Authority.consumeRequestLocked(ctx, p.UID, c); err != nil {
				return consumeOutcome{}, fmt.Errorf("consume the request in Provider %s/%s's log: %w", p.Namespace, p.Name, err)
			}
		}
	}
	return consumeOutcome{record: &c, ev: ev}, nil
}

// holdCeremony holds every Provider in uids for the restore ceremony of
// request requestUID (the holds of several requests are kept apart).
func (a *Authority) holdCeremony(uids []string, requestUID string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, u := range uids {
		if a.ceremony[u] == nil {
			a.ceremony[u] = map[string]bool{}
		}
		a.ceremony[u][requestUID] = true
	}
}

// releaseCeremony ends the ceremony hold request requestUID placed, and only
// that one.
func (a *Authority) releaseCeremony(requestUID string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for u, reqs := range a.ceremony {
		delete(reqs, requestUID)
		if len(reqs) == 0 {
			delete(a.ceremony, u)
		}
	}
}

// ceremonyHolders are the requests whose ceremony holds providerUID,
// sorted.
func (a *Authority) ceremonyHolders(providerUID string) []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]string, 0, len(a.ceremony[providerUID]))
	for r := range a.ceremony[providerUID] {
		out = append(out, r)
	}
	slices.Sort(out)
	return out
}
