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

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/log"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/fencing"
)

// Host revocations of fencing Providers (development builds started with
// the fencing authority): the revocation of a Host's current enrolment is
// recorded in the Provider's external authority log before its effect (the
// enrolment retired by id and its pins removed), and the log, not the Host's
// spec.revoked, is the durable fact; an enrolment the log revokes is never
// pinned again.

// FencingRevocations records and answers host revocations of fencing
// Providers (fencing.Authority).
type FencingRevocations interface {
	// Revoke records the revocation (log record, effect, floor record; a
	// queued record during a log outage) and applies its effect.
	Revoke(ctx context.Context, providerUID string, r fencing.Revocation) (fencing.RevocationOutcome, error)
	// Revoked reports whether the log (or the queue) revokes enrolmentID,
	// failing closed.
	Revoked(ctx context.Context, providerUID, enrolmentID string) (bool, error)
	// RevokedKnown reports whether the last verified read of the
	// Provider's log revokes enrolmentID (no read).
	RevokedKnown(providerUID, enrolmentID string) bool
}

// Compile-time assertion that the fencing authority records revocations.
var _ FencingRevocations = (*fencing.Authority)(nil)

// Events and pacing of host revocations.
const (
	// eventReasonRevocationQueued: a revocation was applied during an
	// external authority log outage and its record is queued.
	eventReasonRevocationQueued = "RevocationQueued"
	// eventReasonRevokedInLog: the Host's current enrolment is revoked in
	// the external authority log, so its pins are removed whatever its spec
	// says.
	eventReasonRevokedInLog = "AgentRevokedInAuthorityLog"
	// revocationRetry is how soon a revocation that is not recorded yet is
	// tried again.
	revocationRetry = 30 * time.Second
	// revocationEventReadTimeout bounds the Host read of the queued
	// revocation Event.
	revocationEventReadTimeout = 5 * time.Second
)

// hostRevocationID is the Host id a revocation record names: its namespace
// and name.
func hostRevocationID(host *infravirtrigaudiov1beta1.Host) string {
	return host.Namespace + "/" + host.Name
}

// RevocationEffect is the fencing authority's revocation effect: it retires
// enrolment r.EnrolmentID of the Host r.HostID names (namespace/name), as a
// revoked Host's enrolment is retired: by id, its open records retired, its
// pins removed. It is idempotent (an enrolment already retired, or a Host
// that is gone, is left as it is), so the authority may apply it again when
// it absorbs the record.
func (r *HostEnrolmentReconciler) RevocationEffect(ctx context.Context, _ string, rv fencing.Revocation) error {
	ns, name, ok := strings.Cut(rv.HostID, "/")
	if !ok || ns == "" || name == "" {
		return fmt.Errorf("revocation effect: %q is not a Host namespace/name", rv.HostID)
	}
	host := &infravirtrigaudiov1beta1.Host{}
	if err := r.liveReader().Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, host); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("revocation effect: read Host %s: %w", rv.HostID, err)
	}
	l, err := loadHostEnrolment(ctx, r.Client, r.Config, host)
	if err != nil {
		return fmt.Errorf("revocation effect: %w", err)
	}
	if !retireEnrolmentByID(&l.state, rv.EnrolmentID) {
		return nil
	}
	// Kept until the log holds (or queues) the record: a revocation whose
	// record is lost (no term, no floor record, a crash before the queue
	// write) is recorded again from here.
	if !mutationOff(guardUnloggedRevocationKept) {
		l.state.markUnlogged(rv.EnrolmentID)
	}
	if err := saveHostEnrolment(ctx, r.Client, r.Config, host, &l); err != nil {
		return fmt.Errorf("revocation effect: %w", err)
	}
	log.FromContext(ctx).Info("Retired a revoked host enrolment: its pins are removed", "host", rv.HostID, "enrolment", rv.EnrolmentID)
	r.event(host, corev1.EventTypeWarning, eventReasonAgentRevoked, "the agent enrolment "+rv.EnrolmentID+" is retired and its key pins removed")
	return nil
}

// retireEnrolmentByID retires enrolment id in st: the current enrolment
// (its pins removed, its renewal ended, its open records retired) or an
// open record. It reports whether st changed.
func retireEnrolmentByID(st *hostEnrolmentState, id string) bool {
	switch {
	case st.Current != nil && st.Current.Record.EnrolmentID == id:
		st.retire(id)
		st.retireOpenRecords()
		st.Current, st.Renewal = nil, nil
		return true
	case st.Pending != nil && st.Pending.EnrolmentID == id, st.Authorised != nil && st.Authorised.Record.EnrolmentID == id:
		st.retireOpenRecords()
		st.retire(id)
		return true
	}
	return false
}

// RevocationQueued is the fencing authority's queue hook: a Warning Event
// on the Host, naming it and the enrolment (no secret), so that a copy of
// the queued revocation lives outside etcd.
func (r *HostEnrolmentReconciler) RevocationQueued(providerUID string, rv fencing.Revocation) {
	ns, name, ok := strings.Cut(rv.HostID, "/")
	if !ok || r.Recorder == nil {
		return
	}
	host := &infravirtrigaudiov1beta1.Host{}
	host.Namespace, host.Name = ns, name
	// Called from inside Revoke: a bounded read.
	ctx, cancel := context.WithTimeout(context.Background(), revocationEventReadTimeout)
	defer cancel()
	if err := r.liveReader().Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, host); err != nil {
		return
	}
	r.event(host, corev1.EventTypeWarning, eventReasonRevocationQueued, "the revocation of agent enrolment "+rv.EnrolmentID+
		" of Provider "+providerUID+" is applied and queued: the external authority log cannot be written now")
}

// revokeInLog records the revocation of the current enrolment of host, of a
// fencing Provider, in the external authority log, which applies its effect
// (RevocationEffect: the state is saved there). It returns the requeue to
// ask for while the revocation is not recorded, and whether the log holds
// or queues its record.
func (r *HostEnrolmentReconciler) revokeInLog(ctx context.Context, host *infravirtrigaudiov1beta1.Host,
	provider *infravirtrigaudiov1beta1.Provider, enrolmentID string) (time.Duration, bool) {
	out, err := r.Revocations.Revoke(ctx, string(provider.UID), fencing.Revocation{HostID: hostRevocationID(host), EnrolmentID: enrolmentID})
	logger := log.FromContext(ctx)
	if !revocationRecorded(out, err) {
		logger.Info("The revocation of a host enrolment is not recorded in the external authority log yet; retrying",
			"host", hostRevocationID(host), "enrolment", enrolmentID, "error", errString(err))
		return revocationRetry, false
	}
	logger.Info("Recorded a host revocation", "host", hostRevocationID(host), "enrolment", enrolmentID, "outcome", string(out))
	if out == fencing.RevocationQueued {
		return revocationRetry, true
	}
	return 0, true
}

// revocationRecorded reports whether Revoke's outcome means the log holds
// the record (logged, already logged), queues it, or needs none (a retired
// Provider): only then is the enrolment dropped from the unlogged list.
func revocationRecorded(out fencing.RevocationOutcome, err error) bool {
	if err != nil && !mutationOff(guardRevocationRecordedOnly) {
		return false
	}
	switch out {
	case fencing.RevocationLogged, fencing.RevocationAlreadyLogged, fencing.RevocationQueued, fencing.RevocationEffectOnly:
		return true
	}
	return mutationOff(guardRevocationRecordedOnly)
}

// Pacing of the unlogged revocations of one Host.
const (
	// unloggedRetryMax bounds the doubling wait between attempts.
	unloggedRetryMax = 10 * time.Minute
	// unloggedWarnAfter is how long an enrolment may stay unrecorded before
	// a Warning Event says so, and how often that Event is repeated.
	unloggedWarnAfter = 24 * time.Hour
	// eventReasonRevocationNotRecorded: a retired enrolment has not been
	// recorded in the external authority log for unloggedWarnAfter.
	eventReasonRevocationNotRecorded = "RevocationNotRecorded"
)

// unloggedBackoff is the pacing state of one Host's unlogged revocations
// (in this process: it restarts with the manager).
type unloggedBackoff struct {
	next  time.Time
	delay time.Duration
	// since and warned are, per enrolment id, when its first unrecorded
	// attempt was and when it was last warned about.
	since  map[string]time.Time
	warned map[string]time.Time
}

// recordUnloggedRevocations asks the authority to record every enrolment of
// host's unlogged list (paced: 30 seconds doubling up to 10 minutes), then
// drops from the list each one the log now holds or queues. It returns
// when to try again (0: the list is empty).
func (r *HostEnrolmentReconciler) recordUnloggedRevocations(ctx context.Context, host *infravirtrigaudiov1beta1.Host,
	provider *infravirtrigaudiov1beta1.Provider) time.Duration {
	key := hostRevocationID(host)
	now := r.now()
	b := unloggedBackoff{delay: revocationRetry / 2}
	if v, ok := r.unloggedPacing.Load(key); ok {
		b, _ = v.(unloggedBackoff)
		if now.Before(b.next) {
			return b.next.Sub(now)
		}
	}
	l, err := loadHostEnrolment(ctx, r.Client, r.Config, host)
	if err != nil {
		return revocationRetry
	}
	if b.since == nil {
		b.since, b.warned = map[string]time.Time{}, map[string]time.Time{}
	}
	var done []string
	for _, id := range l.state.UnloggedRevocations {
		out, err := r.Revocations.Revoke(ctx, string(provider.UID), fencing.Revocation{HostID: key, EnrolmentID: id})
		if revocationRecorded(out, err) {
			done = append(done, id)
			delete(b.since, id)
			delete(b.warned, id)
			continue
		}
		log.FromContext(ctx).Info("A retired host enrolment is not recorded in the external authority log yet; retrying",
			"host", key, "enrolment", id, "error", errString(err))
		if _, ok := b.since[id]; !ok {
			b.since[id] = now
		}
		if now.Sub(b.since[id]) >= unloggedWarnAfter && now.Sub(b.warned[id]) >= unloggedWarnAfter {
			b.warned[id] = now
			r.event(host, corev1.EventTypeWarning, eventReasonRevocationNotRecorded, "the revocation of agent enrolment "+id+
				" is applied but has not been recorded in the external authority log for "+now.Sub(b.since[id]).Round(time.Hour).String()+
				"; check the log's store and the fencing authority")
		}
	}
	if len(done) > 0 {
		// The effects of those calls saved nothing new (the enrolments are
		// retired already); read again before dropping them.
		if l, err = loadHostEnrolment(ctx, r.Client, r.Config, host); err != nil {
			return revocationRetry
		}
		if l.state.clearUnlogged(done...) {
			if err := saveHostEnrolment(ctx, r.Client, r.Config, host, &l); err != nil {
				return revocationRetry
			}
		}
	}
	if len(l.state.UnloggedRevocations) == 0 {
		r.unloggedPacing.Delete(key)
		return 0
	}
	b.delay = min(max(2*b.delay, revocationRetry), unloggedRetryMax)
	b.next = now.Add(b.delay)
	r.unloggedPacing.Store(key, b)
	return b.delay
}

// markUnlogged adds ids to the unlogged list (once each).
func (st *hostEnrolmentState) markUnlogged(ids ...string) {
	for _, id := range ids {
		if id != "" && !slices.Contains(st.UnloggedRevocations, id) {
			st.UnloggedRevocations = append(st.UnloggedRevocations, id)
		}
	}
}

// clearUnlogged drops ids from the unlogged list and reports whether it
// changed.
func (st *hostEnrolmentState) clearUnlogged(ids ...string) bool {
	n := len(st.UnloggedRevocations)
	st.UnloggedRevocations = slices.DeleteFunc(st.UnloggedRevocations, func(id string) bool { return slices.Contains(ids, id) })
	if len(st.UnloggedRevocations) == 0 {
		st.UnloggedRevocations = nil
	}
	return len(st.UnloggedRevocations) != n
}

// liveEnrolmentIDs are the ids of the current enrolment and the open
// records.
func (st *hostEnrolmentState) liveEnrolmentIDs() []string {
	var ids []string
	if st.Current != nil {
		ids = append(ids, st.Current.Record.EnrolmentID)
	}
	if st.Pending != nil {
		ids = append(ids, st.Pending.EnrolmentID)
	}
	if st.Authorised != nil {
		ids = append(ids, st.Authorised.Record.EnrolmentID)
	}
	return ids
}

// fencingRevocations reports whether host revocations of provider go
// through the external authority log.
func (r *HostEnrolmentReconciler) fencingRevocations(provider *infravirtrigaudiov1beta1.Provider) bool {
	return r.Revocations != nil && fencing.AppliesTo(provider.Spec.Type) && !mutationOff(guardRevocationThroughLog)
}

// revokedBeforePin checks, before a fencing-mode record is pinned, that the
// external authority log does not revoke its enrolment: refused is the
// refusal to record when it does; err (fail closed: nothing is pinned, the
// request is retried) when the log cannot say. Without revocations, or for
// a record that is not in fencing mode, nothing is checked.
func revokedBeforePin(ctx context.Context, revs FencingRevocations, rec enrolmentRecord) (refused, err error) {
	if revs == nil || !rec.fencing() || mutationOff(guardNoRepinRevokedEnrolment) {
		return nil, nil
	}
	revoked, err := revs.Revoked(ctx, rec.ProviderUID, rec.EnrolmentID)
	if err != nil {
		return nil, err
	}
	if revoked {
		return fmt.Errorf("%s: the enrolment is revoked in the external authority log", reasonEnrolHostRevoked), nil
	}
	return nil, nil
}
