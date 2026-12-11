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
	"encoding/hex"
	"fmt"
	"slices"

	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// Records that move the authority generation or open an incarnation:
//
//   - generation_advance: the installation's generation moved to g. It is
//     signed by generation g's issuer (its record generation is g), names
//     the ceremony that moved it and the digest of g's issuer certificate,
//     and is written at a Provider's head + 1, the log first.
//   - issuer_certified: the manager verified the anchor certificate of
//     generation g's issuer; the certificate's digest is kept outside etcd
//     and carried forward by checkpoints.
//   - ceremony (restore): sequence 1 of a new incarnation g, chained to the
//     previous incarnation's head, with the new counter floor and the
//     approved request; a checkpoint follows it as sequence 2.

// Bounds of the generation and restore records.
const (
	// maxExcludedHosts bounds a restore record's excluded hosts.
	maxExcludedHosts = 256
	// maxHostNameLen bounds an excluded host name.
	maxHostNameLen = 253
	// maxAcknowledgedTails bounds a restore record's acknowledged tails.
	maxAcknowledgedTails = 64
	// maxTailRevocations bounds the revocations one acknowledged tail
	// carries.
	maxTailRevocations = 1 << 16
)

// advanceCauses are the causes a generation advance may name.
var advanceCauses = map[string]bool{
	CauseAuthorityRestore: true, CauseClockFloorReset: true, CauseWKeyRotate: true, CauseSiteRestore: true,
}

// restoreActions are the actions a restore record may name.
var restoreActions = map[string]bool{CauseAuthorityRestore: true, CauseSiteRestore: true}

// validGeneration reports whether g is a generation an authority may use.
func validGeneration(g uint64) bool { return g >= 1 && g < maxGeneration }

// checkAdvance refuses a generation advance without a usable generation, a
// known cause, a cause request uid or an issuer certificate digest.
func checkAdvance(a GenerationAdvance) error {
	if !validGeneration(a.Generation) {
		return fmt.Errorf("%w: a generation advance to generation %d", errRecordInvalid, a.Generation)
	}
	if !advanceCauses[a.Cause] {
		return fmt.Errorf("%w: a generation advance with an unknown cause", errRecordInvalid)
	}
	if a.CauseRequestUID == "" || len(a.CauseRequestUID) > maxRequestUIDLen {
		return fmt.Errorf("%w: a generation advance names no request", errRecordInvalid)
	}
	if _, err := decodeDigest("issuer certificate digest", a.IssuerCertDigest); err != nil {
		return err
	}
	return nil
}

// advanceMessage converts a generation advance.
func advanceMessage(a GenerationAdvance) (*providerv1.GenerationAdvance, error) {
	if err := checkAdvance(a); err != nil {
		return nil, err
	}
	d, err := decodeDigest("issuer certificate digest", a.IssuerCertDigest)
	if err != nil {
		return nil, err
	}
	return &providerv1.GenerationAdvance{Generation: a.Generation, Cause: a.Cause, CauseRequestUid: a.CauseRequestUID,
		VerifiedCurrent: a.VerifiedCurrent, IssuerCertDigest: d}, nil
}

// advanceOf converts a decoded generation advance of a record signed at
// recordGeneration: the new generation's issuer signs it, so the two must
// be equal (an older issuer cannot announce a newer generation).
func advanceOf(m *providerv1.GenerationAdvance, recordGeneration uint64) (*GenerationAdvance, error) {
	a := &GenerationAdvance{Generation: m.GetGeneration(), Cause: m.GetCause(), CauseRequestUID: m.GetCauseRequestUid(),
		VerifiedCurrent: m.GetVerifiedCurrent(), IssuerCertDigest: hex.EncodeToString(m.GetIssuerCertDigest())}
	if err := checkAdvance(*a); err != nil {
		return nil, err
	}
	if a.Generation != recordGeneration && !mutationOff(guardRecordAdvanceSignedByNew) {
		return nil, fmt.Errorf("%w: a generation advance not signed by the new generation's issuer", errRecordInvalid)
	}
	return a, nil
}

// checkCertification refuses an issuer certification without a usable
// generation, a certificate digest, or the request (uid and spec digest) it
// was made for.
func checkCertification(c IssuerCertification) error {
	if !validGeneration(c.Generation) {
		return fmt.Errorf("%w: an issuer certification of generation %d", errRecordInvalid, c.Generation)
	}
	if _, err := decodeDigest("issuer certificate digest", c.CertificateDigest); err != nil {
		return err
	}
	if c.CauseRequestUID == "" || len(c.CauseRequestUID) > maxRequestUIDLen {
		return fmt.Errorf("%w: an issuer certification names no request", errRecordInvalid)
	}
	if _, err := decodeDigest("cause spec digest", c.CauseSpecDigest); err != nil {
		return err
	}
	return nil
}

// certificationMessage converts an issuer certification.
func certificationMessage(c IssuerCertification) (*providerv1.IssuerCertified, error) {
	if err := checkCertification(c); err != nil {
		return nil, err
	}
	d, err := decodeDigest("issuer certificate digest", c.CertificateDigest)
	if err != nil {
		return nil, err
	}
	sd, err := decodeDigest("cause spec digest", c.CauseSpecDigest)
	if err != nil {
		return nil, err
	}
	return &providerv1.IssuerCertified{Generation: c.Generation, CertificateDigest: d, CauseRequestUid: c.CauseRequestUID,
		CauseSpecDigest: sd}, nil
}

// certificationOf converts a decoded issuer certification.
func certificationOf(m *providerv1.IssuerCertified) (*IssuerCertification, error) {
	c := &IssuerCertification{Generation: m.GetGeneration(), CertificateDigest: hex.EncodeToString(m.GetCertificateDigest()),
		CauseRequestUID: m.GetCauseRequestUid(), CauseSpecDigest: hex.EncodeToString(m.GetCauseSpecDigest())}
	if err := checkCertification(*c); err != nil {
		return nil, err
	}
	return c, nil
}

// checkRestore refuses a restore record at pos without a known action, an
// old head in an older incarnation, a counter floor at least the new
// generation's counter region, distinct excluded hosts in order, an issuer
// certificate digest, or a valid approved request (the requester first and
// at least two distinct people).
func checkRestore(r IncarnationRestore, pos LogPosition) error {
	if !restoreActions[r.Action] {
		return fmt.Errorf("%w: a restore record with an unknown action", errRecordInvalid)
	}
	if r.OldHead.IsZero() || r.OldHead.Seq == 0 || r.OldHead.Incarnation >= pos.Incarnation {
		return fmt.Errorf("%w: a restore record whose old head is not in an older incarnation", errRecordInvalid)
	}
	if r.OldHeadGeneration != 0 && (r.OldHeadGeneration < r.OldHead.Incarnation || r.OldHeadGeneration >= pos.Incarnation) {
		return fmt.Errorf("%w: a restore record whose old head generation is outside its incarnation's", errRecordInvalid)
	}
	if (r.CounterFloor == 0 || r.CounterFloor < pos.Incarnation<<regionShift || r.CounterFloor >= (pos.Incarnation+1)<<regionShift-1) &&
		!mutationOff(guardRestoreCounterRegion) {
		return fmt.Errorf("%w: a restore record whose counter floor is outside the new generation's counter region", errRecordInvalid)
	}
	if len(r.ExcludedHosts) > maxExcludedHosts {
		return fmt.Errorf("%w: a restore record excludes too many hosts", errRecordInvalid)
	}
	for i, h := range r.ExcludedHosts {
		if h == "" || len(h) > maxHostNameLen || (i > 0 && r.ExcludedHosts[i-1] >= h) {
			return fmt.Errorf("%w: a restore record's excluded hosts are not distinct host names in order", errRecordInvalid)
		}
	}
	if _, err := decodeDigest("issuer certificate digest", r.IssuerCertDigest); err != nil {
		return err
	}
	if err := checkAckTails(r.AcknowledgedTails, pos); err != nil {
		return err
	}
	return checkConsumed(r.Request)
}

// checkAckTails refuses acknowledged tails that are not ranges of older
// incarnations than pos's, one per incarnation in ascending order, each
// non-empty and carrying distinct revoked enrolment ids in order.
func checkAckTails(tails []AcknowledgedTail, pos LogPosition) error {
	if len(tails) > maxAcknowledgedTails {
		return fmt.Errorf("%w: a restore record acknowledges too many tails", errRecordInvalid)
	}
	for i, t := range tails {
		if t.Incarnation == 0 || t.Incarnation >= pos.Incarnation || t.LastSeq <= t.AfterSeq ||
			(i > 0 && tails[i-1].Incarnation >= t.Incarnation) {
			return fmt.Errorf("%w: a restore record's acknowledged tails are not ranges of older incarnations in order", errRecordInvalid)
		}
		if (t.AfterGeneration != 0 && t.AfterGeneration < t.Incarnation) || t.AfterGeneration >= pos.Incarnation ||
			(t.MaxGeneration != 0 && t.MaxGeneration < t.Incarnation) || t.MaxGeneration >= pos.Incarnation {
			return fmt.Errorf("%w: an acknowledged tail's generations are outside its incarnation's", errRecordInvalid)
		}
		if len(t.RevokedEnrolments) > maxTailRevocations || len(t.Seqs) > maxTailRevocations {
			return fmt.Errorf("%w: an acknowledged tail carries too many revocations or keys", errRecordInvalid)
		}
		if n := len(t.Seqs); n == 0 || t.Seqs[0] <= t.AfterSeq || t.Seqs[n-1] != t.LastSeq {
			return fmt.Errorf("%w: an acknowledged tail does not list its keys within its range", errRecordInvalid)
		}
		for j := 1; j < len(t.Seqs); j++ {
			if t.Seqs[j-1] >= t.Seqs[j] {
				return fmt.Errorf("%w: an acknowledged tail's keys are not distinct and in order", errRecordInvalid)
			}
		}
		for j, id := range t.RevokedEnrolments {
			if b, err := decodeHexID("revoked enrolment id", id); err != nil || len(b) != recordIDLen ||
				(j > 0 && t.RevokedEnrolments[j-1] >= id) {
				return fmt.Errorf("%w: an acknowledged tail's revocations are not distinct enrolment ids in order", errRecordInvalid)
			}
		}
	}
	return nil
}

// tailMessages converts acknowledged tails.
func tailMessages(tails []AcknowledgedTail) ([]*providerv1.EALAcknowledgedTail, error) {
	out := make([]*providerv1.EALAcknowledgedTail, 0, len(tails))
	for _, t := range tails {
		m := &providerv1.EALAcknowledgedTail{Generation: t.Incarnation, AfterSeq: t.AfterSeq, LastSeq: t.LastSeq,
			Seqs: slices.Clone(t.Seqs), AfterGeneration: t.AfterGeneration, MaxGeneration: t.MaxGeneration}
		for _, id := range t.RevokedEnrolments {
			b, err := decodeHexID("revoked enrolment id", id)
			if err != nil {
				return nil, err
			}
			m.RevokedEnrolmentIds = append(m.RevokedEnrolmentIds, b)
		}
		out = append(out, m)
	}
	return out, nil
}

// tailsOf converts decoded acknowledged tails (checked by checkRestore).
func tailsOf(ms []*providerv1.EALAcknowledgedTail) []AcknowledgedTail {
	var out []AcknowledgedTail
	for _, m := range ms {
		t := AcknowledgedTail{Incarnation: m.GetGeneration(), AfterSeq: m.GetAfterSeq(), LastSeq: m.GetLastSeq(),
			Seqs: slices.Clone(m.GetSeqs()), AfterGeneration: m.GetAfterGeneration(), MaxGeneration: m.GetMaxGeneration()}
		for _, b := range m.GetRevokedEnrolmentIds() {
			t.RevokedEnrolments = append(t.RevokedEnrolments, hex.EncodeToString(b))
		}
		out = append(out, t)
	}
	return out
}

// cloneTails returns a deep copy of tails.
func cloneTails(tails []AcknowledgedTail) []AcknowledgedTail {
	if tails == nil {
		return nil
	}
	out := make([]AcknowledgedTail, len(tails))
	for i, t := range tails {
		out[i] = t
		out[i].RevokedEnrolments = slices.Clone(t.RevokedEnrolments)
		out[i].Seqs = slices.Clone(t.Seqs)
	}
	return out
}

// restoreMessage converts a restore record's payload; the request goes into
// the record's request fields (setConsumed).
func restoreMessage(r IncarnationRestore, pos LogPosition) (*providerv1.AuthorityRestore, error) {
	if err := checkRestore(r, pos); err != nil {
		return nil, err
	}
	d, err := decodeDigest("issuer certificate digest", r.IssuerCertDigest)
	if err != nil {
		return nil, err
	}
	tails, err := tailMessages(r.AcknowledgedTails)
	if err != nil {
		return nil, err
	}
	return &providerv1.AuthorityRestore{
		Action: r.Action, CounterFloor: r.CounterFloor, VerifiedCurrent: r.VerifiedCurrent,
		OldHead:           &providerv1.EALPosition{Generation: r.OldHead.Incarnation, Seq: r.OldHead.Seq},
		OldHeadGeneration: r.OldHeadGeneration,
		ExcludedHosts:     slices.Clone(r.ExcludedHosts), IssuerCertDigest: d, AcknowledgedTails: tails,
	}, nil
}

// restoreOf converts a decoded restore record at pos.
func restoreOf(m *providerv1.EALRecord, pos LogPosition) (*IncarnationRestore, error) {
	p := m.GetAuthorityRestore()
	if p.GetOldHead() == nil {
		return nil, fmt.Errorf("%w: a restore record without its old head", errRecordInvalid)
	}
	c, err := consumedOf(m)
	if err != nil {
		return nil, err
	}
	r := &IncarnationRestore{
		Action: p.GetAction(), CounterFloor: p.GetCounterFloor(), VerifiedCurrent: p.GetVerifiedCurrent(),
		OldHead:           LogPosition{Incarnation: p.GetOldHead().GetGeneration(), Seq: p.GetOldHead().GetSeq()},
		OldHeadGeneration: p.GetOldHeadGeneration(),
		ExcludedHosts:     slices.Clone(p.GetExcludedHosts()), IssuerCertDigest: hex.EncodeToString(p.GetIssuerCertDigest()),
		Request: *c, AcknowledgedTails: tailsOf(p.GetAcknowledgedTails()),
	}
	if err := checkRestore(*r, pos); err != nil {
		return nil, err
	}
	return r, nil
}

// certifiedMessages converts a checkpoint's issuer certifications, refusing
// a generation named twice; they are returned in ascending generation
// order.
func certifiedMessages(cs []IssuerCertification) ([]*providerv1.IssuerCertified, error) {
	sorted := slices.Clone(cs)
	slices.SortFunc(sorted, func(a, b IssuerCertification) int {
		switch {
		case a.Generation < b.Generation:
			return -1
		case a.Generation > b.Generation:
			return 1
		}
		return 0
	})
	out := make([]*providerv1.IssuerCertified, 0, len(sorted))
	for i, c := range sorted {
		if i > 0 && sorted[i-1].Generation == c.Generation {
			return nil, fmt.Errorf("%w: the checkpoint names one generation's issuer twice", errRecordInvalid)
		}
		m, err := certificationMessage(c)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, nil
}

// certifiedOf converts a decoded checkpoint's issuer certifications, which
// must be distinct generations in ascending order.
func certifiedOf(ms []*providerv1.IssuerCertified) ([]IssuerCertification, error) {
	var out []IssuerCertification
	for i, m := range ms {
		c, err := certificationOf(m)
		if err != nil {
			return nil, err
		}
		if i > 0 && out[i-1].Generation >= c.Generation {
			return nil, fmt.Errorf("%w: the checkpoint's issuer certifications are not distinct generations in order", errRecordInvalid)
		}
		out = append(out, *c)
	}
	return out, nil
}
