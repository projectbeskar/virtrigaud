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
	"time"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/fencing"
)

// What the controllers contribute to an authority restore ceremony
// (development builds with the fencing authority): the highest epoch counter
// the hosts' ledgers acknowledge (it raises the new counter floors), the
// retirement of every enrolment the restored logs revoke, and the rule that
// an operation marker older than the last ceremony is never retired as
// unknown to its host.

// FencingCeremonies answers when the last restore ceremony moved a fencing
// Provider (fencing.Authority).
type FencingCeremonies interface {
	// CeremonyCutoff returns the time of the last restore ceremony that
	// moved the Provider (ok false when none did).
	CeremonyCutoff(ctx context.Context, providerUID string) (time.Time, bool, error)
}

// Compile-time assertions: the fencing authority answers ceremony cutoffs,
// the host ledger acknowledged counters.
var (
	_ FencingCeremonies    = (*fencing.Authority)(nil)
	_ fencing.HostEvidence = (*HostLedger)(nil)
)

// predatesCeremony reports whether an operation marker that last changed at
// changed predates the last restore ceremony of provider (false without a
// ceremony source, or before any ceremony).
func (h *HostAnswers) predatesCeremony(ctx context.Context, provider *infravirtrigaudiov1beta1.Provider, changed time.Time) (bool, error) {
	if h.Ceremonies == nil || provider == nil {
		return false, nil
	}
	cut, ok, err := h.Ceremonies.CeremonyCutoff(ctx, string(provider.UID))
	if err != nil {
		return false, fmt.Errorf("read the last restore ceremony of Provider %s: %w", provider.Name, err)
	}
	return ok && !changed.After(cut), nil
}

// HighestAckedCounter implements fencing.HostEvidence: the highest epoch
// counter any ledger of providerUID's hosts acknowledges from a verified
// activation answer. A ledger object that does not verify is skipped (it
// proves nothing).
func (l *HostLedger) HighestAckedCounter(ctx context.Context, providerUID string) (uint64, error) {
	var ledgers corev1.SecretList
	if err := l.APIReader.List(ctx, &ledgers, client.InNamespace(l.Config.Namespace),
		client.MatchingLabels{k8sLabelComponent: hostLedgerComponent}); err != nil {
		return 0, fmt.Errorf("list host ledgers: %w", err)
	}
	var hi uint64
	for i := range ledgers.Items {
		rec, err := l.verifySecret(ctx, &ledgers.Items[i], [16]byte{})
		if err != nil || rec.ProviderUID != providerUID {
			continue
		}
		if a, ok := rec.HWAcked(); ok {
			hi = max(hi, a.Epoch.Counter)
		}
	}
	return hi, nil
}

// RetireRevokedEnrolments retires, on every Host of Provider p, each
// enrolment ids name (its pins removed, its open records retired, the id
// kept on the never-reuse list), as a revocation's effect does. It never
// touches a Host's spec. The restore ceremony calls it for every enrolment
// the restored authority logs revoke in any version.
func (r *HostEnrolmentReconciler) RetireRevokedEnrolments(ctx context.Context, p fencing.ProviderRef, ids []string) error {
	list := &infravirtrigaudiov1beta1.HostList{}
	if err := r.liveReader().List(ctx, list, client.InNamespace(p.Namespace)); err != nil {
		return fmt.Errorf("list the Hosts of Provider %s/%s: %w", p.Namespace, p.Name, err)
	}
	for i := range list.Items {
		host := &list.Items[i]
		if host.Spec.ProviderRef.Name != p.Name {
			continue
		}
		l, err := loadHostEnrolment(ctx, r.Client, r.Config, host)
		if err != nil {
			return fmt.Errorf("retire revoked enrolments of Host %s/%s: %w", host.Namespace, host.Name, err)
		}
		changed := false
		for _, id := range ids {
			if retireEnrolmentByID(&l.state, id) && !mutationOff(guardCeremonyRetiresEnrolments) {
				changed = true
			}
		}
		if !changed {
			continue
		}
		if err := saveHostEnrolment(ctx, r.Client, r.Config, host, &l); err != nil {
			return fmt.Errorf("retire revoked enrolments of Host %s/%s: %w", host.Namespace, host.Name, err)
		}
		log.FromContext(ctx).Info("A restore ceremony retired a revoked host enrolment: its pins are removed",
			"host", host.Namespace+"/"+host.Name)
		r.event(host, corev1.EventTypeWarning, eventReasonRevokedInLog,
			"a restore ceremony retired an agent enrolment the external authority log revokes; its key pins are removed")
	}
	return nil
}
