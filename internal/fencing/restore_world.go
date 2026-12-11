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
	"crypto"
	"crypto/x509"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	infrav1alpha1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1alpha1"
	infrav1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
)

// ProviderRef names a fencing Provider.
type ProviderRef struct {
	// Namespace and Name locate the Provider.
	Namespace, Name string
	// UID is its metadata.uid.
	UID string
}

// restoreWorld is one reading, for a restore ceremony, of every fencing
// Provider of the install: each log surveyed over every object version,
// each floor record and initialised marker, and the Lease.
type restoreWorld struct {
	// uid and digest are the request's uid and spec digest.
	uid, digest string
	// restored are the Providers the request covers, primary first.
	restored []ProviderRef
	// others are every other initialised fencing Provider, by uid.
	others []ProviderRef
	// surveys, floors and markers are per Provider uid.
	surveys map[string]LogSurvey
	floors  map[string]floorRecord
	markers map[string]marker
	// lease is the Lease as read; leaseGen its generation (0: none).
	lease    *coordinationv1.Lease
	leaseGen uint64
}

// all is every Provider of w, the restored ones first.
func (w *restoreWorld) all() []ProviderRef {
	return append(slices.Clone(w.restored), w.others...)
}

// isRestored reports whether uid is a restored Provider.
func (w *restoreWorld) isRestored(uid string) bool {
	return slices.ContainsFunc(w.restored, func(p ProviderRef) bool { return p.UID == uid })
}

// consumedEvidence reports whether the logs show that the request's
// ceremony began: a restored log (any version) consumes it, or a log
// records an issuer certification made for it.
func (w *restoreWorld) consumedEvidence() bool {
	for _, p := range w.restored {
		if s := w.surveys[p.UID]; s.Consumed[w.uid] || s.Restored[w.uid] {
			return true
		}
	}
	_, ok := w.certifiedFor()
	return ok
}

// certifiedFor is the issuer certification some log records for the
// request (ok false when none does).
func (w *restoreWorld) certifiedFor() (IssuerCertification, bool) {
	for _, p := range w.all() {
		for _, c := range w.surveys[p.UID].Certified {
			if c.CauseRequestUID == w.uid {
				return c, true
			}
		}
	}
	return IssuerCertification{}, false
}

// openedAt reports whether restored Provider uid's log is in incarnation g,
// and the counter floor its restore record set (from the restore record, or
// the checkpoint that follows it); err when another request opened it.
func (w *restoreWorld) openedAt(uid string, g uint64) (uint64, bool, error) {
	s := w.surveys[uid]
	head := s.Head()
	if head.Position.Incarnation < g {
		return 0, false, nil
	}
	if head.Position.Incarnation > g {
		return 0, false, fmt.Errorf("Provider %s's log is already in incarnation %d, past %d", uid, head.Position.Incarnation, g)
	}
	for _, r := range s.Records {
		switch {
		case r.Position == LogPosition{Incarnation: g, Seq: 1} && r.Restore != nil:
			if r.Restore.Request.RequestUID != w.uid {
				return 0, false, fmt.Errorf("Provider %s's incarnation %d was opened by another request", uid, g)
			}
			return r.Restore.CounterFloor, true, nil
		case r.Position == LogPosition{Incarnation: g, Seq: 2} && r.Checkpoint != nil:
			if !slices.Contains(r.Checkpoint.ConsumedRequests, w.uid) {
				return 0, false, fmt.Errorf("Provider %s's incarnation %d was opened by another request", uid, g)
			}
			return r.Checkpoint.HighestCounter, true, nil
		}
	}
	return 0, false, fmt.Errorf("Provider %s's log is in incarnation %d but its opening records are not readable", uid, g)
}

// advancedTo reports whether other Provider uid's log reached generation g
// (only a generation advance raises it inside an incarnation).
func (w *restoreWorld) advancedTo(uid string, g uint64) bool {
	for _, r := range w.surveys[uid].Records {
		if r.Generation >= g {
			return true
		}
	}
	return false
}

// ceremonyTrailer reports whether r is a record the ceremony itself appends
// to a restored log before its new incarnation (the consumption, the
// issuer certification, a recovery policy): the head before them is what
// the verdict is about.
func ceremonyTrailer(r LogRecord, requestUID string) bool {
	switch r.Kind {
	case LogRecordRequestConsumed:
		return r.Consumed != nil && r.Consumed.RequestUID == requestUID
	case LogRecordIssuerCertified:
		return r.Certified != nil && r.Certified.CauseRequestUID == requestUID
	case LogRecordRecoveryPolicy:
		return true
	}
	return false
}

// providerVerdict is the verdict on one Provider's log.
type providerVerdict struct {
	// head is the last valid record before the ceremony's own records.
	head LogRecord
	// current reports that head is verified current.
	current bool
	// jammed reports that the log does not read.
	jammed bool
	// reason explains a verdict that is not current.
	reason string
}

// verdict decides whether restored Provider p's log head is verified
// current: the floor record's applied position is the head (or lies among
// the ceremony's own records after it), no valid version lies after a
// jammed log's last valid record, no host proved a position beyond it, and
// a supplied record is not beyond it. A supplied record is verified but
// never makes a head current.
func (x *RestoreExecutor) verdict(w *restoreWorld, p ProviderRef, supplied *LogRecord) providerVerdict {
	s := w.surveys[p.UID]
	f := w.floors[p.UID]
	v := providerVerdict{jammed: s.Jam != nil}
	recs := s.Records
	i := len(recs) - 1
	appliedSeen := false
	for ; i >= 0 && ceremonyTrailer(recs[i], w.uid); i-- {
		appliedSeen = appliedSeen || (f.exists && recs[i].Position == f.applied)
	}
	if i < 0 {
		v.reason = "the log holds no record before the ceremony's own"
		return v
	}
	v.head = recs[i]
	ahead, haveAhead := x.Authority.provenHostPosition(p.UID)
	switch {
	case s.Jam != nil && !s.Consistent:
		v.reason = "a valid record version lies after the last valid record (a masked record)"
	case !f.exists:
		v.reason = "the Provider has no floor record"
	case f.applied != v.head.Position && !appliedSeen && !mutationOff(guardExecVerdictApplied):
		v.reason = fmt.Sprintf("the head %d/%d is not the floor record's applied position %d/%d", v.head.Position.Incarnation,
			v.head.Position.Seq, f.applied.Incarnation, f.applied.Seq)
	case haveAhead && v.head.Position.Less(ahead):
		v.reason = fmt.Sprintf("a host proved log position %d/%d beyond the head", ahead.Incarnation, ahead.Seq)
	case supplied != nil && supplied.ProviderUID == p.UID && (v.head.Position.Less(supplied.Position) ||
		(supplied.Position == v.head.Position && supplied.Digest != v.head.Digest)):
		v.reason = "the supplied record lies beyond the head"
	default:
		v.current = true
	}
	return v
}

// otherHealthy says why other Provider p is held for a log reason ("" when
// it is not): its log must read, have a floor record, and be at the floor
// record's applied position, or one absorbable record past it, with no host
// position beyond its head.
func (x *RestoreExecutor) otherHealthy(w *restoreWorld, p ProviderRef) string {
	s := w.surveys[p.UID]
	f := w.floors[p.UID]
	if s.Jam != nil {
		return "its authority log is jammed: " + s.Jam.Error()
	}
	if !f.exists {
		return "it has no floor record"
	}
	head := s.Head()
	ahead, haveAhead := x.Authority.provenHostPosition(p.UID)
	switch {
	case haveAhead && head.Position.Less(ahead):
		return "a host proved a log position beyond its head"
	case head.Position == f.applied:
		return ""
	case head.Position == f.applied.Next() && head.InstallID == x.Authority.installHex &&
		(head.Kind == LogRecordReserve || head.Kind == LogRecordCheckpoint || head.Kind == LogRecordRequestConsumed ||
			head.Kind == LogRecordRecoveryPolicy || head.Kind == LogRecordIssuerCertified || head.Kind == LogRecordGenerationAdvance ||
			head.Kind == LogRecordRevokeHost || head.Kind == LogRecordHostAction || batchRecordKind(head.Kind)):
		return ""
	}
	return fmt.Sprintf("its log head %d/%d is not at its floor record's applied position %d/%d", head.Position.Incarnation,
		head.Position.Seq, f.applied.Incarnation, f.applied.Seq)
}

// listFencingProviders lists every fencing Provider of the cluster.
func listFencingProviders(ctx context.Context, r client.Reader) ([]ProviderRef, error) {
	list := &infrav1beta1.ProviderList{}
	if err := r.List(ctx, list); err != nil {
		return nil, fmt.Errorf("list Providers: %w", err)
	}
	var out []ProviderRef
	for _, p := range list.Items {
		if AppliesTo(p.Spec.Type) {
			out = append(out, ProviderRef{Namespace: p.Namespace, Name: p.Name, UID: string(p.UID)})
		}
	}
	return out, nil
}

// observe reads the world for fr: the covered Providers (as the request
// names them; the evaluation verifies them), every other fencing Provider
// whose authority is initialised (one with an empty log and neither floor
// record nor marker has nothing to advance), each surveyed.
func (x *RestoreExecutor) observe(ctx context.Context, r *RecoveryReconciler, fr *infrav1alpha1.FencingRecoveryRequest,
	digest string) (*restoreWorld, error) {
	return x.observeWorld(ctx, r, string(fr.UID), digest, coveredProviders(fr))
}

// coveredProviders are the Providers fr covers, as it names them (the
// target first).
func coveredProviders(fr *infrav1alpha1.FencingRecoveryRequest) []ProviderRef {
	out := []ProviderRef{{Namespace: fr.Namespace, Name: fr.Spec.ProviderRef.Name, UID: fr.Spec.ProviderUID}}
	for _, ap := range fr.Spec.AdditionalProviders {
		out = append(out, ProviderRef{Namespace: ap.Namespace, Name: ap.Name, UID: ap.UID})
	}
	return out
}

// observeWorld reads the world for request uid (spec digest digest) with
// restored as the restored Providers (none: every initialised fencing
// Provider is one of the others).
func (x *RestoreExecutor) observeWorld(ctx context.Context, r *RecoveryReconciler, uid, digest string,
	restored []ProviderRef) (*restoreWorld, error) {
	w := &restoreWorld{uid: uid, digest: digest, surveys: map[string]LogSurvey{}, floors: map[string]floorRecord{},
		markers: map[string]marker{}, restored: slices.Clone(restored)}
	list := x.Providers
	if list == nil {
		list = func(ctx context.Context) ([]ProviderRef, error) { return listFencingProviders(ctx, r.APIReader) }
	}
	all, err := list(ctx)
	if err != nil {
		return nil, err
	}
	slices.SortFunc(all, func(a, b ProviderRef) int { return strings.Compare(a.UID, b.UID) })
	a := x.Authority
	lease, err := a.cfg.Client.CoordinationV1().Leases(a.obj.namespace).Get(ctx, a.obj.leaseName, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("read the Lease: %w", err)
	}
	w.lease = lease
	if raw, ok := lease.Annotations[GenerationAnnotation]; ok {
		if w.leaseGen, err = parseUint("Lease generation", raw); err != nil {
			return nil, err
		}
	}
	read := func(p ProviderRef) (bool, error) {
		s, err := x.Surveyor.Survey(ctx, p.UID)
		if err != nil {
			return false, fmt.Errorf("survey Provider %s/%s's authority log: %w", p.Namespace, p.Name, err)
		}
		f, err := a.obj.readFloor(ctx, p.UID)
		if err != nil {
			return false, fmt.Errorf("read Provider %s/%s's floor record: %w", p.Namespace, p.Name, err)
		}
		m, err := a.obj.readMarker(ctx, p.UID)
		if err != nil {
			return false, fmt.Errorf("read Provider %s/%s's initialised marker: %w", p.Namespace, p.Name, err)
		}
		w.surveys[p.UID], w.floors[p.UID], w.markers[p.UID] = s, f, m
		return len(s.Records) > 0 || s.Jam != nil || f.exists || m.exists, nil
	}
	for _, p := range w.restored {
		if _, err := read(p); err != nil {
			return nil, err
		}
	}
	for _, p := range all {
		if w.isRestored(p.UID) {
			continue
		}
		initialised, err := read(p)
		if err != nil {
			return nil, err
		}
		if initialised {
			w.others = append(w.others, p)
		}
	}
	return w, nil
}

// restorePlan is the generation a restore uses and what it rests on.
type restorePlan struct {
	// g is the generation; base the highest certified generation before
	// it (other than g); margin that g lies more than one above base.
	g, base uint64
	margin  bool
	// own is the issuer certification made for the request, when one is
	// verified (a ConfigMap bound to it, or a log record of it).
	own *IssuerCertificate
	// ownLogged is the certification a log already records for it.
	ownLogged *IssuerCertification
	// verdicts are per restored Provider uid.
	verdicts map[string]providerVerdict
	// supplied is the supplied record, verified.
	supplied *LogRecord
}

// suppliedRecord verifies fr's supplied record, if any: it must name a
// covered Provider.
func (x *RestoreExecutor) suppliedRecord(w *restoreWorld, fr *infrav1alpha1.FencingRecoveryRequest) (*LogRecord, error) {
	p := fr.Spec.Parameters
	if p == nil || p.AuthorityRestore == nil || len(p.AuthorityRestore.SuppliedRecord) == 0 {
		return nil, nil
	}
	rec, err := x.Surveyor.OpenSuppliedRecord(p.AuthorityRestore.SuppliedRecord)
	if err != nil {
		return nil, err
	}
	if !w.isRestored(rec.ProviderUID) {
		return nil, errors.New("the supplied record names a Provider the request does not cover")
	}
	return &rec, nil
}

// issuerConfigMaps lists the issuer ConfigMaps of the manager namespace and
// returns, by generation, each whose certificate verifies (with its
// binding).
func (x *RestoreExecutor) issuerConfigMaps(ctx context.Context, r client.Reader) (issuerNames, error) {
	list := &corev1.ConfigMapList{}
	if err := r.List(ctx, list, client.InNamespace(x.Authority.obj.namespace),
		client.MatchingLabels{IssuerConfigMapLabel: IssuerConfigMapLabelValue}); err != nil {
		return issuerNames{}, fmt.Errorf("list the issuer ConfigMaps: %w", err)
	}
	out := issuerNames{verified: map[uint64]IssuerCertificate{}, atNow: map[uint64]bool{}, taken: map[uint64]bool{}}
	now := x.clock()
	for i := range list.Items {
		cm := &list.Items[i]
		rest, ok := strings.CutPrefix(cm.Name, IssuerConfigMapPrefix)
		if !ok {
			continue
		}
		g, err := strconv.ParseUint(rest, 10, 64)
		if err != nil || strconv.FormatUint(g, 10) != rest || g == 0 {
			continue
		}
		// A well-formed name takes its generation whatever its content:
		// a generation is never proposed twice, even past a certificate
		// that does not verify.
		out.taken[g] = true
		if ic, err := x.Issuers.VerifyIssuerConfigMap(cm, g, &now); err == nil {
			out.verified[g], out.atNow[g] = ic, true
			continue
		}
		// An earlier generation's issuer may have expired: its anchor,
		// profile, name and binding still count.
		if ic, err := x.Issuers.VerifyIssuerConfigMap(cm, g, nil); err == nil {
			out.verified[g] = ic
		}
	}
	return out, nil
}

// issuerNames are the issuer ConfigMaps of the manager namespace.
type issuerNames struct {
	// verified are those whose certificate verifies (atNow: also within
	// its validity period now).
	verified map[uint64]IssuerCertificate
	atNow    map[uint64]bool
	// taken are the generations of every well-formed name.
	taken map[uint64]bool
}

// plan decides the generation: the one certified for the request when
// there is one (a generation is never allocated twice), else one above
// every generation known (the Lease's, every version of every log object,
// host positions and acknowledged counters' regions, the supplied record,
// and the highest certified generation), with the margin unless every
// restored head is verified current.
func (x *RestoreExecutor) plan(ctx context.Context, r client.Reader, w *restoreWorld, fr *infrav1alpha1.FencingRecoveryRequest) (restorePlan, error) {
	pl := restorePlan{verdicts: map[string]providerVerdict{}}
	sup, err := x.suppliedRecord(w, fr)
	if err != nil {
		return pl, fmt.Errorf("%w: the supplied record: %w", errRestoreFinal, err)
	}
	pl.supplied = sup
	allCurrent := true
	for _, p := range w.restored {
		v := x.verdict(w, p, sup)
		pl.verdicts[p.UID] = v
		allCurrent = allCurrent && v.current
	}
	names, err := x.issuerConfigMaps(ctx, r)
	if err != nil {
		return pl, err
	}
	cms := names.verified
	logged := map[uint64]string{}
	for _, p := range w.all() {
		s := w.surveys[p.UID]
		for g := range s.CertifiedConflict {
			return pl, fmt.Errorf("%w: Provider %s's log certifies two issuers of generation %d", errRestoreFinal, p.UID, g)
		}
		for g, c := range s.Certified {
			if d, ok := logged[g]; ok && d != c.CertificateDigest {
				return pl, fmt.Errorf("%w: the logs certify two issuers of generation %d", errRestoreFinal, g)
			}
			logged[g] = c.CertificateDigest
			if c.CauseRequestUID == w.uid {
				cc := c
				pl.ownLogged = &cc
			}
		}
	}
	for g, ic := range cms {
		if ic.RequestUID == w.uid && ic.SpecDigest == w.digest && names.atNow[g] {
			if pl.own != nil && pl.own.Generation != g {
				return pl, fmt.Errorf("%w: two issuer ConfigMaps are bound to the request", errRestoreFinal)
			}
			icc := ic
			pl.own = &icc
		}
	}
	var ownGen uint64
	switch {
	case pl.ownLogged != nil && pl.own != nil && (pl.ownLogged.Generation != pl.own.Generation ||
		pl.ownLogged.CertificateDigest != pl.own.Digest):
		return pl, fmt.Errorf("%w: the logs and the issuer ConfigMap certify different issuers for the request", errRestoreFinal)
	case pl.ownLogged != nil:
		ownGen = pl.ownLogged.Generation
	case pl.own != nil:
		ownGen = pl.own.Generation
	}
	certs := map[uint64]string{}
	for g, ic := range cms {
		if g != ownGen {
			certs[g] = ic.Digest
		}
	}
	others := map[uint64]string{}
	for g, d := range logged {
		if g != ownGen {
			others[g] = d
		}
	}
	res := CertifiedGenerations(IssuerRecordInput{Base: w.leaseGen, Certificates: certs, Logged: others})
	pl.base = res.MaxCertified
	if pl.ownLogged != nil {
		// Once a log records the certification, it is authoritative.
		pl.g = ownGen
		pl.margin = pl.g > pl.base+1
		return pl, nil
	}
	known := max(w.leaseGen, res.MaxCertified)
	for g := range names.taken {
		if g != ownGen && !mutationOff(guardExecTakenNames) {
			known = max(known, g)
		}
	}
	for _, p := range w.all() {
		known = max(known, w.surveys[p.UID].MaxGeneration, w.surveys[p.UID].TailIncarnation)
		// A generation batch's generation is never used again, even one
		// abandoned before anything was written at it.
		known = max(known, highestBatchGeneration(w.surveys[p.UID].Records))
		if ahead, ok := x.Authority.provenHostPosition(p.UID); ok {
			known = max(known, ahead.Incarnation)
		}
		if x.HostEvidence != nil && !mutationOff(guardExecGenerationAboveEvidence) {
			hw, err := x.HostEvidence.HighestAckedCounter(ctx, p.UID)
			if err != nil {
				return pl, fmt.Errorf("read the acknowledged counters of Provider %s: %w", p.UID, err)
			}
			known = max(known, hw>>regionShift)
		}
	}
	if sup != nil {
		known = max(known, sup.Generation)
		if sup.Checkpoint != nil {
			known = max(known, sup.Checkpoint.HighestGeneration)
		}
	}
	pl.g = known + 1
	if !allCurrent && !mutationOff(guardExecMarginWhenUnverified) {
		pl.g = known + GenerationMargin + 1
	}
	if pl.own != nil {
		// A ConfigMap bound to the request is accepted only for the very
		// generation the executor proposes now: never one the status (which
		// the seal does not cover) or a ceremony principal chose.
		if pl.own.Generation != pl.g && !mutationOff(guardExecFreshGeneration) {
			return pl, fmt.Errorf("%w: the issuer ConfigMap bound to the request certifies generation %d, the executor proposes %d",
				errRestoreFinal, pl.own.Generation, pl.g)
		}
		pl.g = pl.own.Generation
	}
	pl.margin = pl.g > pl.base+1
	if err := CheckProposedGeneration(pl.g, res); err != nil {
		return pl, fmt.Errorf("%w: %w", errRestoreFinal, err)
	}
	return pl, nil
}

// counterFloor is restored Provider p's new counter floor at g: one above
// its floor record's issued counter, the Lease's epoch, every counter any
// version of any object of its log names, every acknowledged counter of
// its hosts and the supplied record's, and at least g's region; below the
// end of the region.
func (x *RestoreExecutor) counterFloor(ctx context.Context, w *restoreWorld, p ProviderRef, g uint64, sup *LogRecord) (uint64, error) {
	hi := max(w.floors[p.UID].issued, w.surveys[p.UID].MaxCounter)
	if v, err := viewLease(w.lease, p.UID); err == nil && v.hasEpoch {
		hi = max(hi, v.epoch)
	}
	if x.HostEvidence != nil {
		hw, err := x.HostEvidence.HighestAckedCounter(ctx, p.UID)
		if err != nil {
			return 0, fmt.Errorf("read the acknowledged counters of Provider %s: %w", p.UID, err)
		}
		hi = max(hi, hw)
	}
	if sup != nil && sup.ProviderUID == p.UID {
		hi = max(hi, sup.Counter)
		if sup.Checkpoint != nil {
			hi = max(hi, sup.Checkpoint.HighestCounter)
		}
		if sup.Restore != nil {
			hi = max(hi, sup.Restore.CounterFloor)
		}
	}
	f := max(hi+1, g<<regionShift)
	if f >= (g+1)<<regionShift-1 {
		return 0, fmt.Errorf("%w: Provider %s's counter floor would leave generation %d's region", errRestoreFinal, p.UID, g)
	}
	return f, nil
}

// restoreLog is the recovery history an evaluation of a restore request
// reads: the authority's, with the consumption of every log version the
// survey saw; for a jammed log, the survey's verified prefix (its newest
// recovery policy must be the one in force: a jammed log takes no record).
type restoreLog struct {
	a      *Authority
	w      *restoreWorld
	locked bool
}

// RecoveryHistory implements RecoveryLog.
func (l restoreLog) RecoveryHistory(ctx context.Context, providerUID string) (RecoveryHistory, error) {
	var h RecoveryHistory
	var err error
	if l.locked {
		h, err = l.a.recoveryHistoryLocked(ctx, providerUID)
	} else {
		h, err = l.a.RecoveryHistory(ctx, providerUID)
	}
	s, ok := l.w.surveys[providerUID]
	if err != nil {
		if !ok || s.Jam == nil {
			return h, err
		}
		h = historyOf(s.Records)
	}
	for u := range s.Consumed {
		h.Consumed[u] = true
	}
	return h, nil
}

// RecordRecoveryPolicy implements RecoveryLog.
func (l restoreLog) RecordRecoveryPolicy(ctx context.Context, providerUID string, observed RecoveryPolicy,
	now time.Time) (RecoveryPolicy, error) {
	var p RecoveryPolicy
	var err error
	if l.locked {
		p, err = l.a.recordRecoveryPolicyLocked(ctx, providerUID, observed, now)
	} else {
		p, err = l.a.RecordRecoveryPolicy(ctx, providerUID, observed, now)
	}
	if err == nil {
		return p, nil
	}
	s, ok := l.w.surveys[providerUID]
	if !ok || s.Jam == nil {
		return p, err
	}
	h := historyOf(s.Records)
	if h.Policy != nil && h.Policy.SameObjects(observed) {
		return *clonePolicy(h.Policy), nil
	}
	// A jammed log takes no record. The policy objects are the install's:
	// another log that reads and records the same objects says since when
	// they are in force.
	var found *RecoveryPolicy
	for _, q := range l.w.all() {
		qs := l.w.surveys[q.UID]
		if q.UID == providerUID || qs.Jam != nil {
			continue
		}
		if qp := historyOf(qs.Records).Policy; qp != nil && qp.SameObjects(observed) &&
			(found == nil || qp.EffectiveSince.After(found.EffectiveSince)) {
			found = clonePolicy(qp)
		}
	}
	switch {
	case found != nil:
		if h.Policy != nil && !mutationOff(guardPolicyMonotone) {
			// Never earlier than what this log recorded last.
			found.EffectiveSince = latest(found.EffectiveSince, h.Policy.EffectiveSince)
		}
		return *found, nil
	case h.Policy == nil:
		// No policy was ever recorded in this log: it would record the
		// observed policy as its first, in force since its objects' times.
		return *clonePolicy(&observed), nil
	}
	return RecoveryPolicy{}, fmt.Errorf("%w: the jammed log's newest recovery policy is not the one in force, no log that reads "+
		"records the one in force, and a jammed log takes no record", ErrRecoveryHistoryUnavailable)
}

// verdictStatus is the status of the verdicts the plan rests on.
func (pl restorePlan) status(w *restoreWorld, cert *IssuerCertificate) *infrav1alpha1.RecoveryGenerationStatus {
	st := &infrav1alpha1.RecoveryGenerationStatus{Proposed: int64(pl.g), Base: int64(pl.base), Margin: pl.margin, // #nosec G115 -- below 2^23
		IssuerConfigMap: IssuerConfigMapName(pl.g)}
	if cert != nil {
		st.Certified, st.IssuerCertificateDigest = true, cert.Digest
	}
	for _, p := range w.all() {
		ps := infrav1alpha1.RecoveryProviderLogStatus{UID: p.UID, Namespace: p.Namespace, Name: p.Name, Restored: w.isRestored(p.UID)}
		s := w.surveys[p.UID]
		ps.Jammed = s.Jam != nil
		head := s.Head()
		if v, ok := pl.verdicts[p.UID]; ok {
			head = v.head
			ps.VerifiedCurrent, ps.Reason = v.current, v.reason
		}
		if !head.Position.IsZero() {
			ps.Head = &infrav1alpha1.RecoveryLogPosition{Incarnation: int64(head.Position.Incarnation), // #nosec G115 -- generations are below 2^23
				Seq: int64(head.Position.Seq), Digest: head.Digest} // #nosec G115 -- sequence numbers fit
		}
		st.Providers = append(st.Providers, ps)
		if len(st.Providers) == 1024 {
			break
		}
	}
	return st
}

// errRestoreFinal marks a refusal the request can never get past.
var errRestoreFinal = errors.New("authority restore refused")

// certKeyEqual reports whether a and b carry the same public key.
func certKeyEqual(a, b *x509.Certificate) bool {
	type equaler interface{ Equal(x crypto.PublicKey) bool }
	ka, ok := a.PublicKey.(equaler)
	return ok && ka.Equal(b.PublicKey)
}

// HeadBeforeCeremony is the last record of recs (a log read from its newest
// checkpoint) before the records request requestUID's restore ceremony
// itself appends (its consumption, its issuer certification, a recovery
// policy): the head the ceremony's verdict is about. ok is false when recs
// hold nothing else.
func HeadBeforeCeremony(recs []LogRecord, requestUID string) (LogRecord, bool) {
	i := len(recs) - 1
	for i >= 0 && ceremonyTrailer(recs[i], requestUID) {
		i--
	}
	if i < 0 {
		return LogRecord{}, false
	}
	return recs[i], true
}
