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
	"strconv"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	infrav1alpha1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1alpha1"
	infrav1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
)

// HostConditionAwaitingGenerationAttestation is the Host condition that is
// True from a restore ceremony's completion until the host is attested at
// the new authority generation.
const HostConditionAwaitingGenerationAttestation = "AwaitingGenerationAttestation"

// Reasons of HostConditionAwaitingGenerationAttestation.
const (
	// HostReasonGenerationAdvanced: the install's authority generation
	// moved; the host is attested at it next.
	HostReasonGenerationAdvanced = "GenerationAdvanced"
	// HostReasonExcluded: the request excludes the host; it is attested
	// whenever it next answers.
	HostReasonExcluded = "ExcludedFromCeremony"
)

// replayHistory retires, for every restored Provider, every revoked
// enrolment id its log names in any version of any record, incarnation or
// checkpoint (tail revocations included), and notes them as revoked; it
// never touches a Host's spec.
func (x *RestoreExecutor) replayHistory(ctx context.Context, w *restoreWorld) error {
	for _, p := range w.restored {
		s := w.surveys[p.UID]
		ids := slices.Clone(s.Revoked)
		for _, r := range s.Records {
			if r.Checkpoint != nil {
				ids = append(ids, r.Checkpoint.RevokedEnrolments...)
			}
		}
		slices.Sort(ids)
		ids = slices.Compact(ids)
		if len(ids) == 0 || mutationOff(guardExecReplayRevocations) {
			continue
		}
		x.Authority.noteRevokedIDs(p.UID, ids)
		if x.RetireEnrolments == nil {
			return errors.New("no enrolment retirement is configured")
		}
		if err := x.RetireEnrolments(ctx, p, ids); err != nil {
			return fmt.Errorf("retire the revoked enrolments of Provider %s/%s: %w", p.Namespace, p.Name, err)
		}
	}
	return nil
}

// ceremonyTarget is where one Provider's floor record goes at the ceremony.
type ceremonyTarget struct {
	p        ProviderRef
	restored bool
	issued   uint64
	applied  LogPosition
	// checkpoint is the digest of the restored Provider's new checkpoint,
	// and restore the digest of its restore record.
	checkpoint, restore string
	// record is where the Provider's ceremony record sits: its restore
	// record, or its generation advance.
	record LogPosition
}

// ceremonyTargets reads, from the logs after the new incarnations and
// advances, where every Provider's floor record goes: a restored one to its
// new counter floor at the new incarnation's checkpoint, every other one to
// its head (its generation advance).
func ceremonyTargets(w *restoreWorld, g uint64) ([]ceremonyTarget, error) {
	var out []ceremonyTarget
	for _, p := range w.all() {
		s := w.surveys[p.UID]
		head := s.Head()
		t := ceremonyTarget{p: p, restored: w.isRestored(p.UID), applied: head.Position, record: ceremonyRecordOf(w, p, g)}
		if t.restored {
			cp, ok := checkpointAt(s.Records, LogPosition{Incarnation: g, Seq: 2})
			if !ok || cp.Checkpoint == nil {
				return nil, fmt.Errorf("Provider %s's new incarnation has no checkpoint", p.UID)
			}
			t.applied, t.issued, t.checkpoint, t.restore = cp.Position, cp.Checkpoint.HighestCounter, cp.Digest, cp.Checkpoint.HeadDigest
		} else if head.Generation < g {
			return nil, fmt.Errorf("Provider %s's log is not at generation %d", p.UID, g)
		}
		out = append(out, t)
	}
	return out, nil
}

// checkpointAt returns the record at pos in recs.
func checkpointAt(recs []LogRecord, pos LogPosition) (LogRecord, bool) {
	for _, r := range recs {
		if r.Position == pos {
			return r, true
		}
	}
	return LogRecord{}, false
}

// moveAuthority moves the authority objects to generation g: every floor
// record first (only ever raised), then the Lease (generation, the restored
// Providers' epochs and a fresh term nonce, under tests of the values read),
// then the restored Providers' missing initialised markers, created
// exclusively. Each write is skipped when it is already done.
func (x *RestoreExecutor) moveAuthority(ctx context.Context, w *restoreWorld, g uint64) error {
	targets, err := ceremonyTargets(w, g)
	if err != nil {
		return err
	}
	at := x.clock().UTC().Truncate(time.Second).Format(time.RFC3339)
	for _, t := range targets {
		if err := x.moveFloor(ctx, t, g, at); err != nil {
			return err
		}
	}
	if err := x.stop(pointAfterFloors); err != nil {
		return err
	}
	if err := x.moveLease(ctx, targets, g); err != nil {
		return err
	}
	if err := x.stop(pointAfterLease); err != nil {
		return err
	}
	for _, t := range targets {
		if !t.restored {
			continue
		}
		m, err := x.Authority.obj.readMarker(ctx, t.p.UID)
		if err != nil {
			return err
		}
		if m.exists {
			continue
		}
		cm := x.Authority.obj.authorityConfigMap(InitName(t.p.UID), map[string]string{
			markerKeyProviderUID: t.p.UID, markerKeyInstallID: x.Authority.installHex,
			markerKeyCreatedGen: strconv.FormatUint(g, 10), markerKeyGenesisDigest: t.restore,
		})
		if err := x.Authority.obj.create(ctx, cm); err != nil && !apierrors.IsAlreadyExists(err) {
			return err
		}
	}
	return nil
}

// moveFloor raises t's floor record to generation g (or creates it, for a
// restored Provider without one), recording the ceremony time.
func (x *RestoreExecutor) moveFloor(ctx context.Context, t ceremonyTarget, g uint64, at string) error {
	f, err := x.Authority.obj.readFloor(ctx, t.p.UID)
	if err != nil {
		return err
	}
	return x.moveFloorFrom(ctx, t, g, at, f)
}

// moveFloorFrom is moveFloor from the floor record f as read: the write
// tests every field it read.
func (x *RestoreExecutor) moveFloorFrom(ctx context.Context, t ceremonyTarget, g uint64, at string, f floorRecord) error {
	a := x.Authority
	issued := f.issued
	if t.restored {
		issued = max(issued, t.issued)
	}
	if !f.exists {
		if !t.restored {
			return fmt.Errorf("Provider %s has no floor record", t.p.UID)
		}
		data := floorData(t.p.UID, issued, g, t.applied, 1)
		data[floorKeyCheckpoint], data[floorKeyCeremonyAt] = t.checkpoint, at
		if !t.record.IsZero() {
			data[floorKeyCeremonyRecord] = ceremonyRecordValue(g, t.record)
		}
		err := a.obj.create(ctx, a.obj.authorityConfigMap(FloorName(t.p.UID), data))
		if err != nil && !apierrors.IsAlreadyExists(err) {
			return err
		}
		return nil
	}
	if f.generation >= g {
		return nil
	}
	if t.applied.Less(f.applied) && !mutationOff(guardExecFloorNotBehind) {
		return fmt.Errorf("Provider %s's floor record is at %d/%d, past the ceremony's %d/%d: it is never moved back", t.p.UID,
			f.applied.Incarnation, f.applied.Seq, t.applied.Incarnation, t.applied.Seq)
	}
	p := &jsonPatch{}
	if !mutationOff(guardExecFloorTests) {
		for _, k := range []string{floorKeyIssued, floorKeyGeneration, floorKeyAppliedInc, floorKeyAppliedSeq, floorKeyWriteCounter} {
			p.testStr(dataPath(k), f.data[k])
		}
	}
	p.str(opReplace, dataPath(floorKeyIssued), strconv.FormatUint(issued, 10))
	p.str(opReplace, dataPath(floorKeyGeneration), strconv.FormatUint(g, 10))
	p.str(opReplace, dataPath(floorKeyAppliedInc), strconv.FormatUint(t.applied.Incarnation, 10))
	p.str(opReplace, dataPath(floorKeyAppliedSeq), strconv.FormatUint(t.applied.Seq, 10))
	p.str(opReplace, dataPath(floorKeyWriteCounter), strconv.FormatUint(f.writeCounter+1, 10))
	if t.checkpoint != "" {
		p.str(opAdd, dataPath(floorKeyCheckpoint), t.checkpoint)
	}
	p.str(opAdd, dataPath(floorKeyCeremonyAt), at)
	if !t.record.IsZero() && !mutationOff(guardCeremonyRecordPositionKept) {
		p.str(opAdd, dataPath(floorKeyCeremonyRecord), ceremonyRecordValue(g, t.record))
	}
	body, err := p.bytes()
	if err != nil {
		return err
	}
	if _, err := a.cfg.Client.CoreV1().ConfigMaps(a.obj.namespace).Patch(ctx, FloorName(t.p.UID), types.JSONPatchType, body,
		metav1.PatchOptions{}); err != nil {
		return fmt.Errorf("move Provider %s's floor record to generation %d: %w", t.p.UID, g, err)
	}
	return nil
}

// moveLease moves the Lease to generation g with the restored Providers'
// epochs at their new counter floors and a fresh term nonce, testing the
// holder, this term's nonce and the resourceVersion read; then this process
// forgets its term (the next renew starts a new one). Done once the Lease
// is at g.
func (x *RestoreExecutor) moveLease(ctx context.Context, targets []ceremonyTarget, g uint64) error {
	a := x.Authority
	lease, err := a.cfg.Client.CoordinationV1().Leases(a.obj.namespace).Get(ctx, a.obj.leaseName, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("read the Lease: %w", err)
	}
	return x.moveLeaseFrom(ctx, targets, g, lease)
}

// moveLeaseFrom is moveLease from the Lease as read: the write tests the
// holder, this term's nonce and the resourceVersion read.
func (x *RestoreExecutor) moveLeaseFrom(ctx context.Context, targets []ceremonyTarget, g uint64, lease *coordinationv1.Lease) error {
	a := x.Authority
	lv, err := viewLease(lease, "")
	if err != nil {
		return err
	}
	if lv.hasGeneration && lv.generation >= g {
		return nil
	}
	nonce, ok := a.cfg.Lock.Term()
	if !ok {
		return errors.New("the term may have ended; the Lease is moved in the next term")
	}
	p := &jsonPatch{}
	if !mutationOff(guardExecLeaseTests) {
		p.testStr("/spec/holderIdentity", a.cfg.Lock.Identity())
		p.testStr(annotationPath(TermNonceAnnotation), nonce)
		p.testStr("/metadata/resourceVersion", lease.ResourceVersion)
	}
	op := opAdd
	if lv.hasGeneration {
		op = opReplace
	}
	p.str(op, annotationPath(GenerationAnnotation), strconv.FormatUint(g, 10))
	for _, t := range targets {
		if !t.restored {
			continue
		}
		ev, err := viewLease(lease, t.p.UID)
		if err != nil {
			return err
		}
		if ev.hasEpoch && ev.epoch >= t.issued {
			continue
		}
		op := opAdd
		if ev.hasEpoch {
			op = opReplace
		}
		p.str(op, annotationPath(EpochAnnotation(t.p.UID)), strconv.FormatUint(t.issued, 10))
	}
	fresh, err := NewTermNonce()
	if err != nil {
		return err
	}
	p.str(opReplace, annotationPath(TermNonceAnnotation), fresh)
	if err := a.patchLease(ctx, p); err != nil {
		return fmt.Errorf("move the Lease to generation %d: %w", g, err)
	}
	a.cfg.Lock.endTerm()
	return nil
}

// floorsAtGeneration reports whether every Provider's floor record is at
// generation g with the ceremony time recorded (operation markers older
// than it are then never retired as unknown).
func (x *RestoreExecutor) floorsAtGeneration(ctx context.Context, w *restoreWorld, g uint64) (bool, error) {
	for _, p := range w.all() {
		f, err := x.Authority.obj.readFloor(ctx, p.UID)
		if err != nil {
			return false, err
		}
		if !f.exists || f.generation < g || f.data[floorKeyCeremonyAt] == "" {
			return false, nil
		}
	}
	return true, nil
}

// ceremonyRecordValue is the floor record value naming the ceremony record
// of generation g at pos.
func ceremonyRecordValue(g uint64, pos LogPosition) string {
	return fmt.Sprintf("%d:%d/%d", g, pos.Incarnation, pos.Seq)
}

// CeremonyRecordPosition returns where providerUID's ceremony record of the
// last restore ceremony sits and its generation, as the ceremony recorded it
// in the floor record (an authority object only the manager writes); ok is
// false when the floor record names none. It reads the floor record
// uncached.
func (a *Authority) CeremonyRecordPosition(ctx context.Context, providerUID string) (uint64, LogPosition, bool, error) {
	f, err := a.obj.readFloor(ctx, providerUID)
	if err != nil {
		return 0, LogPosition{}, false, err
	}
	raw := f.data[floorKeyCeremonyRecord]
	if !f.exists || raw == "" {
		return 0, LogPosition{}, false, nil
	}
	var g uint64
	var pos LogPosition
	if n, err := fmt.Sscanf(raw, "%d:%d/%d", &g, &pos.Incarnation, &pos.Seq); err != nil || n != 3 || g == 0 || pos.Seq == 0 ||
		ceremonyRecordValue(g, pos) != raw {
		return 0, LogPosition{}, false, fmt.Errorf("floor record of %s: the ceremony record position %q does not parse", providerUID, raw)
	}
	return g, pos, true, nil
}

// CeremonyCutoff returns the time of the last restore ceremony that moved
// providerUID's floor record (ok false when none did): an operation marker
// that last changed at or before it may not be retired as unknown to its
// host (it may predate what the host's store holds). It reads the floor
// record uncached.
func (a *Authority) CeremonyCutoff(ctx context.Context, providerUID string) (time.Time, bool, error) {
	f, err := a.obj.readFloor(ctx, providerUID)
	if err != nil {
		return time.Time{}, false, err
	}
	raw := f.data[floorKeyCeremonyAt]
	if !f.exists || raw == "" {
		return time.Time{}, false, nil
	}
	t, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return time.Time{}, false, fmt.Errorf("floor record of %s: the ceremony time %q does not parse", providerUID, raw)
	}
	return t, true, nil
}

// ceremonyHosts lists the hosts of every Provider of w (none when the Host
// kind is not served), with whether the request excludes each.
func (x *RestoreExecutor) ceremonyHosts(ctx context.Context, r client.Reader, w *restoreWorld,
	fr *infrav1alpha1.FencingRecoveryRequest) ([]CeremonyHost, error) {
	var out []CeremonyHost
	for _, p := range w.all() {
		list := &infrav1beta1.HostList{}
		if err := r.List(ctx, list, client.InNamespace(p.Namespace)); err != nil {
			if meta.IsNoMatchError(err) {
				return nil, nil
			}
			return nil, fmt.Errorf("list the Hosts of Provider %s/%s: %w", p.Namespace, p.Name, err)
		}
		for _, h := range list.Items {
			if h.Spec.ProviderRef.Name != p.Name {
				continue
			}
			out = append(out, CeremonyHost{Provider: p, Namespace: h.Namespace, Name: h.Name, Restored: w.isRestored(p.UID),
				Excluded: slices.Contains(fr.Spec.ExcludedHosts, h.Name)})
		}
	}
	return out, nil
}

// markHosts sets HostConditionAwaitingGenerationAttestation on every host.
func (x *RestoreExecutor) markHosts(ctx context.Context, c client.Client, hosts []CeremonyHost, g uint64) error {
	for _, h := range hosts {
		host := &infrav1beta1.Host{}
		if err := c.Get(ctx, client.ObjectKey{Namespace: h.Namespace, Name: h.Name}, host); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return fmt.Errorf("read Host %s/%s: %w", h.Namespace, h.Name, err)
		}
		reason, msg := HostReasonGenerationAdvanced, fmt.Sprintf("the authority generation moved to %d; the host is attested at it next", g)
		if h.Excluded {
			reason, msg = HostReasonExcluded, fmt.Sprintf("the authority generation moved to %d; the restore request excludes the host, "+
				"which is attested at it when it next answers", g)
		}
		cur := meta.FindStatusCondition(host.Status.Conditions, HostConditionAwaitingGenerationAttestation)
		if cur != nil && cur.Status == metav1.ConditionTrue && cur.Reason == reason && cur.Message == msg {
			continue
		}
		base := host.DeepCopy()
		meta.SetStatusCondition(&host.Status.Conditions, metav1.Condition{Type: HostConditionAwaitingGenerationAttestation,
			Status: metav1.ConditionTrue, Reason: reason, Message: msg, ObservedGeneration: host.Generation})
		if err := c.Status().Patch(ctx, host, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
			return fmt.Errorf("mark Host %s/%s: %w", h.Namespace, h.Name, err)
		}
	}
	return nil
}

// hostStatuses is the status list of hosts (at most
// infrav1alpha1.MaxRecoveryStatusHosts) and how many are left out.
func hostStatuses(hosts []CeremonyHost) ([]infrav1alpha1.RecoveryHostStatus, int32) {
	var out []infrav1alpha1.RecoveryHostStatus
	for i, h := range hosts {
		if i == infrav1alpha1.MaxRecoveryStatusHosts {
			return out, int32(len(hosts) - i) // #nosec G115 -- bounded by the cluster's Hosts
		}
		st := infrav1alpha1.RecoveryHostStatus{ProviderUID: h.Provider.UID, Namespace: h.Namespace, Name: h.Name,
			Step: infrav1alpha1.HostStepPending, Reason: "waiting to be attested at the new generation"}
		if h.Excluded {
			st.Step, st.Reason = infrav1alpha1.HostStepExcluded, "excluded by the request; attested when it next answers"
		}
		out = append(out, st)
	}
	return out, 0
}
