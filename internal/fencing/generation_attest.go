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
	"strings"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	infrav1alpha1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1alpha1"
	infrav1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/operation"
)

// The attestation of every host at a new authority generation after a
// restore ceremony (development builds only). The ceremony's request is
// Completed once the authority has moved; each host then still has to be
// attested at the new generation g, and until it is, it refuses grants of g
// and runs nothing new. The GenerationDriver is that per-host task:
//
//   - install-wide and rate-limited: one token bucket paces the
//     attestations of every host of every fencing Provider, and each host
//     has its own back-off after an attempt that did not complete;
//   - an attempt is a challenge and a version 3 attestation at g carrying
//     the host's Provider's ceremony record (the restore record of a
//     restored Provider, the generation advance of every other), named by
//     the grant's ceremony_record_digest; the host attestation driver
//     (HostAnswers) makes it when the host next answers and asks the driver
//     for it (Take), and reports what the host's signed answers show
//     (Observe, Fail);
//   - progress is written to the Host condition
//     AwaitingGenerationAttestation (False once the host is attested at g)
//     and to the completed request's status.hosts;
//   - a host that is down, or that the request excludes, stays pending
//     with no deadline and completes whenever it next answers, without a new
//     request or a new generation;
//   - what is pending is durable: the Host conditions the ceremony set,
//     so a restarted manager resumes the task from them (Resync).

// HostReasonGenerationAttested is the reason of
// HostConditionAwaitingGenerationAttestation once the host is attested at the
// install's authority generation.
const HostReasonGenerationAttested = "GenerationAttested"

// Pacing defaults of the GenerationDriver.
const (
	// DefaultGenerationAttestRate is the install-wide rate of attestation
	// attempts per second.
	DefaultGenerationAttestRate = 5.0
	// DefaultGenerationAttestBurst is the install-wide burst.
	DefaultGenerationAttestBurst = 10
	// DefaultGenerationRetryMin is a host's first back-off after an attempt
	// that did not complete; each further one doubles it.
	DefaultGenerationRetryMin = 5 * time.Second
	// DefaultGenerationRetryMax bounds a host's back-off.
	DefaultGenerationRetryMax = 5 * time.Minute
	// DefaultGenerationFlushInterval is how often progress is written and
	// the pending hosts re-read.
	DefaultGenerationFlushInterval = 15 * time.Second
	// maxScanForAdvance bounds the records searched backwards for a
	// Provider's generation advance after a restart.
	maxScanForAdvance = 4096
	// maxGenerationReasonLen bounds a status reason.
	maxGenerationReasonLen = 480
)

// CeremonyRecords reads a Provider's ceremony record at an authority
// generation: the exact stored object the host is sent (ObjectLog).
type CeremonyRecords interface {
	// CeremonyRecord returns the stored SignedBlob of providerUID's
	// ceremony record at generation g: the restore record that opened
	// incarnation g, or the generation advance to g. at, when not zero, is
	// where it sits.
	CeremonyRecord(ctx context.Context, providerUID string, g uint64, at LogPosition) ([]byte, error)
}

// GenerationAttempt is one attestation at the new generation a host is to
// receive now.
type GenerationAttempt struct {
	// Generation is the authority generation the host is attested at.
	Generation uint64
	// Record is the stored SignedBlob of the host's Provider's ceremony
	// record at Generation.
	Record []byte
}

// genHostKey names a host of a fencing Provider.
type genHostKey struct {
	providerUID, host string
}

// genHost is the progress of one host.
type genHost struct {
	provider ProviderRef
	excluded bool
	step     infrav1alpha1.RecoveryHostStep
	reason   string
	attempts int
	nextAt   time.Time
	backoff  time.Duration
	// written is the condition reason and message last written to the
	// Host (empty: nothing yet).
	written string
	// unsupported reports that the host's agent refused its last attempt
	// for not supporting ceremony records.
	unsupported bool
}

// GenerationDriver attests every host of every fencing Provider at the new
// authority generation after a restore ceremony (see the comment above). It
// implements GenerationAttestation for the restore executor and the
// controller-runtime Runnable that writes progress; the host attestation
// driver calls Pending, Take, Observe and Fail.
type GenerationDriver struct {
	// Client reads and writes Hosts and recovery requests (status).
	Client client.Client
	// Authority is the fencing authority (its generation).
	Authority *Authority
	// Records reads the ceremony records.
	Records CeremonyRecords
	// Providers, when set, lists the fencing Providers (default: every
	// Provider of a fencing type).
	Providers func(ctx context.Context) ([]ProviderRef, error)
	// Rate and Burst pace the attempts install-wide (defaults
	// DefaultGenerationAttestRate and DefaultGenerationAttestBurst).
	Rate  float64
	Burst int
	// RetryMin and RetryMax bound a host's back-off (defaults
	// DefaultGenerationRetryMin and DefaultGenerationRetryMax).
	RetryMin, RetryMax time.Duration
	// FlushInterval is how often Start writes progress (default
	// DefaultGenerationFlushInterval).
	FlushInterval time.Duration
	// Now is the clock (default time.Now).
	Now func() time.Time

	mu sync.Mutex
	// gen is the generation the hosts are attested at (0: none).
	gen uint64
	// synced reports that the pending hosts of gen are known (Begin or
	// Resync).
	synced  bool
	request types.NamespacedName
	hosts   map[genHostKey]*genHost
	// positions are the ceremony records' positions per Provider (from
	// Begin); records the loaded records.
	positions map[string]LogPosition
	records   map[string][]byte
	tokens    float64
	refilled  time.Time
}

// Compile-time assertion: the driver is the executor's attestation.
var _ GenerationAttestation = (*GenerationDriver)(nil)

// now reads the clock.
func (d *GenerationDriver) now() time.Time {
	if d.Now != nil {
		return d.Now()
	}
	return time.Now()
}

// rate, burst, retryMin, retryMax and flushInterval are the effective
// settings.
func (d *GenerationDriver) rate() float64 {
	if d.Rate > 0 {
		return d.Rate
	}
	return DefaultGenerationAttestRate
}

func (d *GenerationDriver) burst() float64 {
	if d.Burst > 0 {
		return float64(d.Burst)
	}
	return DefaultGenerationAttestBurst
}

func (d *GenerationDriver) retryMin() time.Duration {
	if d.RetryMin > 0 {
		return d.RetryMin
	}
	return DefaultGenerationRetryMin
}

func (d *GenerationDriver) retryMax() time.Duration {
	if d.RetryMax > 0 {
		return d.RetryMax
	}
	return DefaultGenerationRetryMax
}

func (d *GenerationDriver) flushInterval() time.Duration {
	if d.FlushInterval > 0 {
		return d.FlushInterval
	}
	return DefaultGenerationFlushInterval
}

// Begin implements GenerationAttestation: every host of o waits to be
// attested at o.Generation. It does not block; called again for the same
// generation it keeps the progress made.
func (d *GenerationDriver) Begin(_ context.Context, o CeremonyOutcome) error {
	if o.Generation == 0 {
		return errors.New("generation attestation: no generation")
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.moveTo(o.Generation)
	if o.Generation != d.gen {
		// An older ceremony's outcome: the task is at a newer generation.
		return nil
	}
	d.synced = true
	if o.RequestName != "" {
		d.request = types.NamespacedName{Namespace: o.RequestNamespace, Name: o.RequestName}
	}
	for uid, at := range o.Records {
		d.positions[uid] = at
	}
	for _, h := range o.Hosts {
		k := genHostKey{providerUID: h.Provider.UID, host: h.Name}
		if _, ok := d.hosts[k]; !ok {
			d.hosts[k] = &genHost{provider: h.Provider, excluded: h.Excluded, step: pendingStep(h.Excluded)}
		}
	}
	return nil
}

// pendingStep is the step of a host not attested yet.
func pendingStep(excluded bool) infrav1alpha1.RecoveryHostStep {
	if excluded {
		return infrav1alpha1.HostStepExcluded
	}
	return infrav1alpha1.HostStepPending
}

// moveTo starts the task at generation g when it is above the current one
// (a lower or equal g changes nothing). d.mu is held.
func (d *GenerationDriver) moveTo(g uint64) {
	if g <= d.gen && d.hosts != nil {
		return
	}
	d.gen, d.synced = g, false
	d.request = types.NamespacedName{}
	d.hosts = map[genHostKey]*genHost{}
	d.positions = map[string]LogPosition{}
	d.records = map[string][]byte{}
}

// Generation is the authority generation the driver attests hosts at (0:
// none).
func (d *GenerationDriver) Generation() uint64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.gen
}

// Pending reports whether host of the Provider providerUID still waits to be
// attested at the driver's generation.
func (d *GenerationDriver) Pending(providerUID, host string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	h := d.hosts[genHostKey{providerUID: providerUID, host: host}]
	return h != nil && !genDone(h)
}

// genDone reports whether h is attested at the generation.
func genDone(h *genHost) bool {
	return h.step == infrav1alpha1.HostStepAttested || h.step == infrav1alpha1.HostStepActivated
}

// allow takes an install-wide token at now. d.mu is held.
func (d *GenerationDriver) allow(now time.Time) bool {
	if mutationOff(guardGenAttestRateLimited) {
		return true
	}
	if d.refilled.IsZero() {
		d.tokens, d.refilled = d.burst(), now
	}
	if el := now.Sub(d.refilled).Seconds(); el > 0 {
		d.tokens = min(d.burst(), d.tokens+el*d.rate())
		d.refilled = now
	}
	if d.tokens < 1 {
		return false
	}
	d.tokens--
	return true
}

// Take returns the attempt host of providerUID is to receive now, when it is
// pending, its back-off has passed and the install-wide bucket has a token;
// the record is read (and kept) for its Provider. A taken attempt defers the
// host's next by its back-off until Observe or Fail reports on it.
func (d *GenerationDriver) Take(ctx context.Context, providerUID, host string) (GenerationAttempt, bool) {
	d.mu.Lock()
	k := genHostKey{providerUID: providerUID, host: host}
	h := d.hosts[k]
	now := d.now()
	if h == nil || genDone(h) || (now.Before(h.nextAt) && !mutationOff(guardGenAttestBackoff)) || !d.allow(now) {
		d.mu.Unlock()
		return GenerationAttempt{}, false
	}
	g, rec, at := d.gen, d.records[providerUID], d.positions[providerUID]
	h.attempts++
	h.backoff = d.nextBackoff(h.backoff)
	h.nextAt = now.Add(h.backoff)
	d.mu.Unlock()
	if rec == nil {
		if at.IsZero() && d.Authority != nil && !mutationOff(guardCeremonyRecordPositionKept) {
			// A restarted manager: where the ceremony recorded the record.
			if fg, pos, ok, err := d.Authority.CeremonyRecordPosition(ctx, providerUID); err == nil && ok && fg == g {
				at = pos
			}
		}
		var err error
		if rec, err = d.Records.CeremonyRecord(ctx, providerUID, g, at); err != nil {
			d.Fail(providerUID, host, "the ceremony record of the host's Provider cannot be read: "+err.Error())
			return GenerationAttempt{}, false
		}
		d.mu.Lock()
		if d.gen == g {
			d.records[providerUID] = rec
		}
		d.mu.Unlock()
	}
	return GenerationAttempt{Generation: g, Record: rec}, true
}

// nextBackoff doubles b within the retry bounds.
func (d *GenerationDriver) nextBackoff(b time.Duration) time.Duration {
	return min(max(2*b, d.retryMin()), d.retryMax())
}

// Observe records what a verified answer of host of providerUID shows: its
// minimum authority generation, and whether the answer activated the term's
// epoch. At or above the driver's generation the host is done (activated,
// or attested).
func (d *GenerationDriver) Observe(providerUID, host string, minGeneration uint64, activated bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	h := d.hosts[genHostKey{providerUID: providerUID, host: host}]
	if h == nil || d.gen == 0 || (minGeneration < d.gen && !mutationOff(guardGenAttestDoneAtGeneration)) {
		return
	}
	step := infrav1alpha1.HostStepAttested
	if activated {
		step = infrav1alpha1.HostStepActivated
	}
	if genDone(h) && (h.step == infrav1alpha1.HostStepActivated || !activated) {
		return
	}
	h.step, h.reason, h.nextAt, h.backoff = step, fmt.Sprintf("attested at authority generation %d", d.gen), time.Time{}, 0
}

// Fail records that an attempt at host of providerUID did not complete
// (reason, no secret): the host stays pending, its next attempt waits for
// its back-off.
func (d *GenerationDriver) Fail(providerUID, host, reason string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	h := d.hosts[genHostKey{providerUID: providerUID, host: host}]
	if h == nil || genDone(h) {
		return
	}
	h.step, h.unsupported = infrav1alpha1.HostStepFailed, false
	if len(reason) > maxGenerationReasonLen {
		reason = reason[:maxGenerationReasonLen]
	}
	h.reason = fmt.Sprintf("attempt %d did not complete (%s); retried when the host next answers after %s", h.attempts, reason,
		h.backoff)
}

// GenerationAgentUnsupported is the failure reason of an attempt the host's
// agent refused because it does not support ceremony records (an agent
// built before them refuses the request that carries one): the agent must
// be upgraded before it can follow the new generation.
const GenerationAgentUnsupported = "the host's agent does not support ceremony records; upgrade the agent"

// HostReasonAgentUpgradeNeeded is the reason of
// HostConditionAwaitingGenerationAttestation while the host's agent refuses
// ceremony records.
const HostReasonAgentUpgradeNeeded = "AgentUpgradeNeeded"

// Unsupported records that host of providerUID refused its attempt because
// its agent does not support ceremony records: it stays pending, with that
// reason in its condition, and is retried after its back-off (an upgraded
// agent completes it).
func (d *GenerationDriver) Unsupported(providerUID, host string) {
	d.Fail(providerUID, host, GenerationAgentUnsupported)
	d.mu.Lock()
	defer d.mu.Unlock()
	if h := d.hosts[genHostKey{providerUID: providerUID, host: host}]; h != nil && !genDone(h) {
		h.unsupported = true
	}
}

// Start implements manager.Runnable: until ctx ends it re-reads the pending
// hosts when the authority's generation moved (Resync) and writes progress
// (Flush) every FlushInterval.
func (d *GenerationDriver) Start(ctx context.Context) error {
	t := time.NewTicker(d.flushInterval())
	defer t.Stop()
	for {
		if err := d.Resync(ctx); err != nil {
			log.FromContext(ctx).Info("The hosts awaiting attestation at the new authority generation were not re-read", "error", err.Error())
		}
		if err := d.Flush(ctx); err != nil {
			log.FromContext(ctx).Info("The progress of the attestation at the new authority generation was not written", "error", err.Error())
		}
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
	}
}

// NeedLeaderElection implements manager.LeaderElectionRunnable: only the
// leader attests hosts.
func (d *GenerationDriver) NeedLeaderElection() bool { return true }

// Resync re-reads the pending hosts from the cluster when the driver knows
// none for the authority's generation g (a restarted manager, or a new
// leader). Nothing is pending unless a restore ceremony moved the install to
// g: some fencing Provider's floor record (an authority object only the
// manager writes) names its ceremony record at g. Then every Host of every
// fencing Provider is pending: the manager has verified no answer of it at
// g yet, and the Host conditions, which anyone allowed to write Host status
// can change, are only a hint (a host's own signed answer at g completes it,
// for a host already there through its next challenge). The request the
// ceremony executed is the one its records name (the request's spec names
// the excluded hosts); without it, the Completed request proposing g, and
// the conditions say which hosts are excluded. It does nothing while the
// generation's hosts are known.
func (d *GenerationDriver) Resync(ctx context.Context) error {
	g := d.Authority.Generation()
	d.mu.Lock()
	if g < d.gen || (g == d.gen && d.synced) {
		d.mu.Unlock()
		return nil
	}
	d.mu.Unlock()
	list := d.Providers
	if list == nil {
		list = func(ctx context.Context) ([]ProviderRef, error) { return listFencingProviders(ctx, d.Client) }
	}
	providers, err := list(ctx)
	if err != nil {
		return err
	}
	positions := map[string]LogPosition{}
	for _, p := range providers {
		fg, pos, ok, err := d.Authority.CeremonyRecordPosition(ctx, p.UID)
		if err != nil {
			return err
		}
		if ok && fg == g {
			positions[p.UID] = pos
		}
	}
	type found struct {
		ref      ProviderRef
		host     string
		excluded bool
	}
	var pending []found
	if len(positions) > 0 || mutationOff(guardGenAttestPendingFromCeremony) {
		for _, p := range providers {
			hosts := &infrav1beta1.HostList{}
			if err := d.Client.List(ctx, hosts, client.InNamespace(p.Namespace)); err != nil {
				if meta.IsNoMatchError(err) {
					break
				}
				return fmt.Errorf("list the Hosts of Provider %s/%s: %w", p.Namespace, p.Name, err)
			}
			for _, h := range hosts.Items {
				if h.Spec.ProviderRef.Name != p.Name {
					continue
				}
				c := meta.FindStatusCondition(h.Status.Conditions, HostConditionAwaitingGenerationAttestation)
				if mutationOff(guardGenAttestPendingFromCeremony) && (c == nil || c.Status != metav1.ConditionTrue) {
					continue
				}
				pending = append(pending, found{ref: p, host: h.Name, excluded: c != nil && c.Reason == HostReasonExcluded})
			}
		}
	}
	uid := d.requestUIDOf(ctx, g, positions)
	req, excluded, err := d.requestOf(ctx, g, uid)
	if err != nil {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.moveTo(g)
	if d.gen != g || d.synced {
		return nil
	}
	d.synced, d.request = true, req
	for uid, pos := range positions {
		d.positions[uid] = pos
	}
	for _, f := range pending {
		k := genHostKey{providerUID: f.ref.UID, host: f.host}
		if excluded != nil {
			f.excluded = excluded[f.host]
		}
		if _, ok := d.hosts[k]; !ok {
			d.hosts[k] = &genHost{provider: f.ref, excluded: f.excluded, step: pendingStep(f.excluded)}
		}
	}
	return nil
}

// requestUIDOf is the uid of the request the ceremony at g executed, as one
// of the ceremony records names it ("" when none can be read).
func (d *GenerationDriver) requestUIDOf(ctx context.Context, g uint64, positions map[string]LogPosition) string {
	for uid, pos := range positions {
		blob, err := d.Records.CeremonyRecord(ctx, uid, g, pos)
		if err != nil {
			continue
		}
		if r := ceremonyRequestUID(blob); r != "" {
			return r
		}
	}
	return ""
}

// ceremonyRequestUID is the request uid a stored ceremony record names (""
// when it does not decode).
func ceremonyRequestUID(blob []byte) string {
	sb, _, err := operation.CeremonyRecordOf(blob)
	if err != nil {
		return ""
	}
	m, err := operation.DecodeAuthorityRecord(sb.GetBody())
	if err != nil {
		return ""
	}
	if a := m.GetGenerationAdvance(); a != nil {
		return a.GetCauseRequestUid()
	}
	return m.GetRequestUid()
}

// requestOf names the authority restore request of the ceremony at g: the
// one whose uid the ceremony records name (uid), or else the newest
// Completed request proposing g; none when no request is found. excluded
// are the hosts its spec excludes (nil without a request).
func (d *GenerationDriver) requestOf(ctx context.Context, g uint64, uid string) (types.NamespacedName, map[string]bool, error) {
	list := &infrav1alpha1.FencingRecoveryRequestList{}
	if err := d.Client.List(ctx, list); err != nil {
		if meta.IsNoMatchError(err) {
			return types.NamespacedName{}, nil, nil
		}
		return types.NamespacedName{}, nil, fmt.Errorf("list the recovery requests: %w", err)
	}
	var best *infrav1alpha1.FencingRecoveryRequest
	for i := range list.Items {
		r := &list.Items[i]
		if uid != "" && string(r.UID) == uid {
			best = r
			break
		}
		gs := r.Status.Generation
		if r.Status.Phase != infrav1alpha1.PhaseCompleted || gs == nil || gs.Proposed <= 0 || uint64(gs.Proposed) != g { // #nosec G115 -- checked positive
			continue
		}
		if best == nil || r.CreationTimestamp.After(best.CreationTimestamp.Time) {
			best = r
		}
	}
	if best == nil {
		return types.NamespacedName{}, nil, nil
	}
	excluded := map[string]bool{}
	for _, h := range best.Spec.ExcludedHosts {
		excluded[h] = true
	}
	return types.NamespacedName{Namespace: best.Namespace, Name: best.Name}, excluded, nil
}

// genSnapshot is a copy of one host's progress for Flush.
type genSnapshot struct {
	key genHostKey
	genHost
}

// snapshot copies the driver's progress. d.mu is held.
func (d *GenerationDriver) snapshot() (uint64, types.NamespacedName, []genSnapshot) {
	out := make([]genSnapshot, 0, len(d.hosts))
	for k, h := range d.hosts {
		out = append(out, genSnapshot{key: k, genHost: *h})
	}
	slices.SortFunc(out, func(a, b genSnapshot) int {
		if c := strings.Compare(a.key.providerUID, b.key.providerUID); c != 0 {
			return c
		}
		return strings.Compare(a.key.host, b.key.host)
	})
	return d.gen, d.request, out
}

// Flush writes the progress: each host's condition (False once attested at
// the generation; True with the last failure otherwise) where it changed,
// then the request's status.hosts. A request that is gone, or a Host, is
// skipped.
func (d *GenerationDriver) Flush(ctx context.Context) error {
	d.mu.Lock()
	g, req, hosts := d.snapshot()
	d.mu.Unlock()
	if g == 0 {
		return nil
	}
	var errs []error
	for _, h := range hosts {
		want := conditionOf(g, h.genHost)
		if want.Reason+"\x00"+want.Message == h.written {
			continue
		}
		gone, err := d.writeHost(ctx, h, want)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if gone {
			// The Host was deleted: it is no longer waited for.
			d.mu.Lock()
			if d.gen == g {
				delete(d.hosts, h.key)
			}
			d.mu.Unlock()
			continue
		}
		d.mu.Lock()
		if cur := d.hosts[h.key]; cur != nil && d.gen == g {
			cur.written = want.Reason + "\x00" + want.Message
		}
		d.mu.Unlock()
	}
	if req.Name != "" {
		if err := d.writeRequest(ctx, req, hosts); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// conditionOf is the AwaitingGenerationAttestation condition of h at
// generation g.
func conditionOf(g uint64, h genHost) metav1.Condition {
	switch {
	case genDone(&h):
		return metav1.Condition{Type: HostConditionAwaitingGenerationAttestation, Status: metav1.ConditionFalse,
			Reason: HostReasonGenerationAttested, Message: fmt.Sprintf("the host is attested at authority generation %d", g)}
	case h.excluded:
		return metav1.Condition{Type: HostConditionAwaitingGenerationAttestation, Status: metav1.ConditionTrue,
			Reason: HostReasonExcluded, Message: fmt.Sprintf("the authority generation moved to %d; the restore request excludes the host, "+
				"which is attested at it when it next answers", g)}
	}
	msg := fmt.Sprintf("the authority generation moved to %d; the host is attested at it next", g)
	if h.reason != "" {
		msg += "; " + h.reason
	}
	reason := HostReasonGenerationAdvanced
	if h.unsupported {
		reason = HostReasonAgentUpgradeNeeded
	}
	return metav1.Condition{Type: HostConditionAwaitingGenerationAttestation, Status: metav1.ConditionTrue,
		Reason: reason, Message: msg}
}

// writeHost sets want on the Host of h; gone reports that the Host does not
// exist.
func (d *GenerationDriver) writeHost(ctx context.Context, h genSnapshot, want metav1.Condition) (gone bool, err error) {
	host := &infrav1beta1.Host{}
	if err := d.Client.Get(ctx, client.ObjectKey{Namespace: h.provider.Namespace, Name: h.key.host}, host); err != nil {
		if apierrors.IsNotFound(err) {
			return true, nil
		}
		return false, fmt.Errorf("read Host %s/%s: %w", h.provider.Namespace, h.key.host, err)
	}
	cur := meta.FindStatusCondition(host.Status.Conditions, HostConditionAwaitingGenerationAttestation)
	if cur != nil && cur.Status == want.Status && cur.Reason == want.Reason && cur.Message == want.Message {
		return false, nil
	}
	base := host.DeepCopy()
	want.ObservedGeneration = host.Generation
	meta.SetStatusCondition(&host.Status.Conditions, want)
	if err := d.Client.Status().Patch(ctx, host, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
		return false, fmt.Errorf("write Host %s/%s: %w", h.provider.Namespace, h.key.host, err)
	}
	return false, nil
}

// writeRequest sets the steps of hosts in the request's status.hosts (its
// list, as the ceremony wrote it, is kept in order; a host it does not list
// is not added). The phase stays Completed.
func (d *GenerationDriver) writeRequest(ctx context.Context, name types.NamespacedName, hosts []genSnapshot) error {
	fr := &infrav1alpha1.FencingRecoveryRequest{}
	if err := d.Client.Get(ctx, name, fr); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("read FencingRecoveryRequest %s: %w", name, err)
	}
	by := map[genHostKey]genHost{}
	for _, h := range hosts {
		by[h.key] = h.genHost
	}
	next := fr.Status.DeepCopy()
	changed := false
	for i, st := range next.Hosts {
		h, ok := by[genHostKey{providerUID: st.ProviderUID, host: st.Name}]
		if !ok {
			continue
		}
		step, reason := h.step, h.reason
		if reason == "" {
			reason = st.Reason
		}
		if h.excluded && !genDone(&h) && !mutationOff(guardGenAttestExcludedStep) {
			step = infrav1alpha1.HostStepExcluded
		}
		if st.Step != step || st.Reason != reason {
			next.Hosts[i].Step, next.Hosts[i].Reason = step, reason
			changed = true
		}
	}
	if !changed {
		return nil
	}
	fr.Status = *next
	if err := d.Client.Status().Update(ctx, fr); err != nil {
		return fmt.Errorf("write FencingRecoveryRequest %s status: %w", name, err)
	}
	return nil
}
