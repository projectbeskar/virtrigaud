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
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/projectbeskar/virtrigaud/internal/obs/metrics"
	"github.com/projectbeskar/virtrigaud/internal/operation/grantverify"
)

// A new authority generation g is certified by the ceremony principal, a
// person holding the trust anchor's key (never the manager): the anchor
// signs g's issuer certificate (a path length 0 CA naming
// spiffe://<trust domain>/virtrigaud/authority/<install>/g<g>, with the
// grant-issuer and record roles), which is written, as public data, into
// the ConfigMap IssuerConfigMapName(g) in the manager namespace. The
// authority objects admission policy lets only members of the ceremony
// group create such a ConfigMap, and nobody change or delete it. The
// manager verifies the certificate itself, records its digest in the
// authority log (issuer_certified), and counts only certified generations
// when it allocates a new one.

// Issuer certificate ConfigMaps.
const (
	// IssuerConfigMapPrefix starts the name of every issuer certificate
	// ConfigMap; the generation follows in decimal.
	IssuerConfigMapPrefix = "virtrigaud-authority-issuer-g"
	// IssuerConfigMapKey is the ConfigMap data key holding the issuer's
	// PEM certificate.
	IssuerConfigMapKey = "issuer.crt"
	// IssuerRequestUIDAnnotation names, on an issuer ConfigMap, the uid of
	// the approved request the certification was made for (required on
	// create by the admission policy; the ConfigMap is never changed).
	IssuerRequestUIDAnnotation = "fencing.virtrigaud.io/request-uid"
	// IssuerSpecDigestAnnotation names, on an issuer ConfigMap, that
	// request's spec digest.
	IssuerSpecDigestAnnotation = "fencing.virtrigaud.io/spec-digest"
	// IssuerConfigMapLabel marks an issuer ConfigMap (value
	// IssuerConfigMapLabelValue, required on create by the admission
	// policy), so the manager lists them by label as well as by name.
	IssuerConfigMapLabel = "fencing.virtrigaud.io/issuer"
	// IssuerConfigMapLabelValue is IssuerConfigMapLabel's value.
	IssuerConfigMapLabelValue = "true"
	// DefaultCeremonyGroup is the default group whose members may create
	// issuer certificate ConfigMaps.
	DefaultCeremonyGroup = "virtrigaud-ceremony"
	// GenerationMargin is the margin M: a generation allocated after a
	// restore whose head is not verified current lies M + 1 above the
	// highest known one, and no certified generation may lie more than
	// M + 1 above the highest certified one before it.
	GenerationMargin = 256
	// ConditionIssuerRecordAnomaly is the condition (and metric) raised
	// when the certified-generation computation ignores an entry.
	ConditionIssuerRecordAnomaly = "IssuerRecordAnomaly"
	// maxIssuerCertBytes bounds an issuer ConfigMap's certificate.
	maxIssuerCertBytes = 16 << 10
	// pemCertificateBlock is the PEM block type of a certificate.
	pemCertificateBlock = "CERTIFICATE"
)

// errIssuerCert is wrapped by every refusal of an issuer certificate.
var errIssuerCert = errors.New("invalid authority issuer certificate")

// IssuerConfigMapName names generation g's issuer certificate ConfigMap.
func IssuerConfigMapName(g uint64) string { return IssuerConfigMapPrefix + strconv.FormatUint(g, 10) }

// IssuerCertificate is a verified issuer certificate.
type IssuerCertificate struct {
	// Generation is the generation it names.
	Generation uint64
	// Cert is the certificate.
	Cert *x509.Certificate
	// Digest is the SHA-256 digest (hex) of its DER encoding.
	Digest string
	// RequestUID and SpecDigest are the request the certification was
	// made for (from the issuer ConfigMap's annotations; empty when the
	// certificate was verified on its own).
	RequestUID string
	SpecDigest string
	// Created is when the issuer ConfigMap was created (zero when the
	// certificate was verified on its own).
	Created time.Time
}

// CertDigest is the SHA-256 digest (hex) of a certificate's DER encoding.
func CertDigest(c *x509.Certificate) string {
	d := sha256.Sum256(c.Raw)
	return hex.EncodeToString(d[:])
}

// VerifyIssuerCertificate verifies that cert certifies generation g's
// issuer of the install installID in trustDomain (required): signed by one
// of anchors; a CA with path length 0 that may sign certificates; no
// critical extension the verifier does not handle and no extended key
// usage other than any (either would make chain verification on the hosts
// fail or narrow it); an ECDSA P-256 key; exactly one URI subject
// alternative name, the issuer name of installID and g in trustDomain; the
// grant-issuer and record roles; and valid at now.
func VerifyIssuerCertificate(cert *x509.Certificate, anchors []*x509.Certificate, trustDomain string, installID []byte,
	g uint64, now time.Time) (IssuerCertificate, error) {
	ic, err := VerifyIssuerChain(cert, anchors, trustDomain, installID, g, now)
	if err != nil {
		return IssuerCertificate{}, err
	}
	roles := grantverify.IssuerRoles(cert)
	if (!slices.Contains(roles, grantverify.IssuerRoleGrantIssuer) || !slices.Contains(roles, grantverify.IssuerRoleEAL)) &&
		!mutationOff(guardIssuerCertRoles) {
		return IssuerCertificate{}, fmt.Errorf("%w: it lacks the grant-issuer or record role", errIssuerCert)
	}
	return ic, nil
}

// VerifyIssuerChain is VerifyIssuerCertificate without the role check: the
// issuer profile, chain, name and validity. It accepts issuers issued before
// roles existed (an install's first generations, in the custody Secret).
func VerifyIssuerChain(cert *x509.Certificate, anchors []*x509.Certificate, trustDomain string, installID []byte,
	g uint64, now time.Time) (IssuerCertificate, error) {
	ic, err := VerifyIssuerProfile(cert, anchors, trustDomain, installID, g)
	if err != nil {
		return IssuerCertificate{}, err
	}
	if (now.Before(cert.NotBefore) || now.After(cert.NotAfter)) && !mutationOff(guardIssuerCertValidity) {
		return IssuerCertificate{}, fmt.Errorf("%w: not valid now", errIssuerCert)
	}
	return ic, nil
}

// VerifyIssuerProfile is VerifyIssuerChain without the validity period: the
// anchor signature, the issuer profile, the name and the generation. It is
// for an issuer of an earlier generation, whose certificate may have
// expired while its generation's history stays valid (a certification of a
// new generation must not fail because the install's first issuer expired a
// year after the install).
func VerifyIssuerProfile(cert *x509.Certificate, anchors []*x509.Certificate, trustDomain string, installID []byte,
	g uint64) (IssuerCertificate, error) {
	if cert == nil {
		return IssuerCertificate{}, fmt.Errorf("%w: no certificate", errIssuerCert)
	}
	if trustDomain == "" || len(installID) != recordIDLen {
		return IssuerCertificate{}, fmt.Errorf("%w: no trust domain or install id to verify against", errIssuerCert)
	}
	if !underAnchor(cert, anchors) && !mutationOff(guardIssuerCertAnchor) {
		return IssuerCertificate{}, fmt.Errorf("%w: not signed by the authority anchor", errIssuerCert)
	}
	if (!cert.IsCA || !cert.BasicConstraintsValid || cert.MaxPathLen != 0 || !cert.MaxPathLenZero ||
		cert.KeyUsage&x509.KeyUsageCertSign == 0) && !mutationOff(guardIssuerCertPathLen) {
		return IssuerCertificate{}, fmt.Errorf("%w: not a path length 0 CA", errIssuerCert)
	}
	if (len(cert.UnhandledCriticalExtensions) > 0 || len(cert.UnknownExtKeyUsage) > 0 ||
		slices.ContainsFunc(cert.ExtKeyUsage, func(u x509.ExtKeyUsage) bool { return u != x509.ExtKeyUsageAny })) &&
		!mutationOff(guardIssuerCertExtensions) {
		return IssuerCertificate{}, fmt.Errorf("%w: an unhandled critical extension or an extended key usage", errIssuerCert)
	}
	if pub, ok := cert.PublicKey.(*ecdsa.PublicKey); !ok || pub.Curve != elliptic.P256() {
		return IssuerCertificate{}, fmt.Errorf("%w: not an ECDSA P-256 key", errIssuerCert)
	}
	name, err := grantverify.CertAuthorityName(cert, "")
	if (err != nil || string(name.InstallID) != string(installID) || name.Generation != g ||
		name.TrustDomain != trustDomain) && !mutationOff(guardIssuerCertSAN) {
		return IssuerCertificate{}, fmt.Errorf("%w: it does not name generation %d of this install's authority", errIssuerCert, g)
	}
	return IssuerCertificate{Generation: g, Cert: cert, Digest: CertDigest(cert)}, nil
}

// ParseIssuerCertPEM parses exactly one PEM certificate.
func ParseIssuerCertPEM(data []byte) (*x509.Certificate, error) {
	if len(data) > maxIssuerCertBytes {
		return nil, fmt.Errorf("%w: too large", errIssuerCert)
	}
	block, rest := pem.Decode(data)
	if block == nil || block.Type != pemCertificateBlock || len(block.Headers) != 0 || strings.TrimSpace(string(rest)) != "" {
		return nil, fmt.Errorf("%w: not exactly one PEM certificate", errIssuerCert)
	}
	c, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("%w: it does not parse", errIssuerCert)
	}
	return c, nil
}

// IssuerConfigMap builds generation g's issuer certificate ConfigMap in
// namespace, holding certPEM, bound to the request (uid and spec digest)
// the certification was made for.
func IssuerConfigMap(namespace string, g uint64, certPEM []byte, requestUID, specDigest string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: IssuerConfigMapName(g), Namespace: namespace,
			Labels: map[string]string{"app.kubernetes.io/component": "fencing-authority",
				IssuerConfigMapLabel: IssuerConfigMapLabelValue},
			Annotations: map[string]string{IssuerRequestUIDAnnotation: requestUID, IssuerSpecDigestAnnotation: specDigest}},
		Data: map[string]string{IssuerConfigMapKey: string(certPEM)},
	}
}

// issuerCertOf reads the certificate of an issuer ConfigMap: exactly one
// data key, IssuerConfigMapKey, and no binary data.
func issuerCertOf(cm *corev1.ConfigMap) (*x509.Certificate, error) {
	if len(cm.Data) != 1 || len(cm.BinaryData) != 0 {
		return nil, fmt.Errorf("%w: ConfigMap %s must hold exactly %s", errIssuerCert, cm.Name, IssuerConfigMapKey)
	}
	data, ok := cm.Data[IssuerConfigMapKey]
	if !ok {
		return nil, fmt.Errorf("%w: ConfigMap %s must hold exactly %s", errIssuerCert, cm.Name, IssuerConfigMapKey)
	}
	return ParseIssuerCertPEM([]byte(data))
}

// IssuerVerifier verifies issuer certificates of one install.
type IssuerVerifier struct {
	// Anchors are the authority anchors.
	Anchors []*x509.Certificate
	// TrustDomain is the authority's trust domain (required).
	TrustDomain string
	// InstallID is the install's 16-byte id.
	InstallID []byte
}

// ReadIssuerCertificate reads generation g's issuer ConfigMap from
// namespace (r must read from the API server, not a cache) and verifies its
// certificate at now. A missing ConfigMap is an error that satisfies
// apierrors.IsNotFound.
func (v IssuerVerifier) ReadIssuerCertificate(ctx context.Context, r client.Reader, namespace string, g uint64,
	now time.Time) (IssuerCertificate, error) {
	cm := &corev1.ConfigMap{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: namespace, Name: IssuerConfigMapName(g)}, cm); err != nil {
		return IssuerCertificate{}, fmt.Errorf("read issuer ConfigMap %s: %w", IssuerConfigMapName(g), err)
	}
	return v.verifyConfigMap(cm, g, &now)
}

// VerifyIssuerConfigMap verifies cm as generation g's issuer ConfigMap as
// ReadIssuerCertificate does, at now; with now nil the certificate's
// validity period is not checked (an earlier generation's issuer may have
// expired).
func (v IssuerVerifier) VerifyIssuerConfigMap(cm *corev1.ConfigMap, g uint64, now *time.Time) (IssuerCertificate, error) {
	return v.verifyConfigMap(cm, g, now)
}

// verifyConfigMap is VerifyIssuerConfigMap.
func (v IssuerVerifier) verifyConfigMap(cm *corev1.ConfigMap, g uint64, now *time.Time) (IssuerCertificate, error) {
	cert, err := issuerCertOf(cm)
	if err != nil {
		return IssuerCertificate{}, err
	}
	uid, spec := cm.Annotations[IssuerRequestUIDAnnotation], cm.Annotations[IssuerSpecDigestAnnotation]
	if _, derr := decodeDigest("spec digest", spec); (!validRequestUIDAnnotation(uid) || derr != nil) &&
		!mutationOff(guardIssuerConfigMapBinding) {
		return IssuerCertificate{}, fmt.Errorf("%w: ConfigMap %s names no request uid and spec digest", errIssuerCert, cm.Name)
	}
	var ic IssuerCertificate
	if now != nil {
		ic, err = VerifyIssuerCertificate(cert, v.Anchors, v.TrustDomain, v.InstallID, g, *now)
	} else if ic, err = VerifyIssuerProfile(cert, v.Anchors, v.TrustDomain, v.InstallID, g); err == nil {
		roles := grantverify.IssuerRoles(cert)
		if !slices.Contains(roles, grantverify.IssuerRoleGrantIssuer) || !slices.Contains(roles, grantverify.IssuerRoleEAL) {
			err = fmt.Errorf("%w: it lacks the grant-issuer or record role", errIssuerCert)
		}
	}
	if err != nil {
		return IssuerCertificate{}, err
	}
	ic.RequestUID, ic.SpecDigest, ic.Created = uid, spec, cm.CreationTimestamp.Time
	return ic, nil
}

// IssuerRecordInput is what the certified-generation computation counts.
type IssuerRecordInput struct {
	// Base is the generation in force (the Lease's): it and every
	// generation below it are taken as certified history.
	Base uint64
	// Record is the custody issuer record (the enumeration of issuer keys
	// only the ceremony principal can extend), when HaveRecord. The
	// Secret minimum has none.
	Record     []uint64
	HaveRecord bool
	// Certificates maps each generation whose issuer ConfigMap verified to
	// the certificate's digest (hex).
	Certificates map[uint64]string
	// Logged maps each generation the authority logs record as certified
	// (issuer_certified) to the digest they recorded.
	Logged map[uint64]string
}

// IssuerRecordAnomaly is an entry the computation ignored.
type IssuerRecordAnomaly struct {
	// Generation is the entry's generation.
	Generation uint64
	// Reason says why it was ignored.
	Reason string
}

// IssuerRecordResult is the outcome of the certified-generation
// computation.
type IssuerRecordResult struct {
	// MaxCertified is the highest certified generation (at least Base).
	MaxCertified uint64
	// Certified are the certified generations above Base, ascending.
	Certified []uint64
	// Anomalies are the ignored entries, ascending by generation.
	Anomalies []IssuerRecordAnomaly
}

// CertifiedGenerations counts, above in.Base and in ascending order, only
// certified generations: an issuer whose anchor certificate verified (a
// ConfigMap) or that an authority log recorded as verified, with the same
// digest where both exist, and that the custody issuer record holds when
// there is one. Every other entry (an issuer record entry without a
// certificate, a certificate the issuer record lacks, a digest that differs
// from the logged one) and every certified generation more than M + 1
// above the highest certified one before it is an anomaly and is ignored.
func CertifiedGenerations(in IssuerRecordInput) IssuerRecordResult {
	cands := map[uint64]bool{}
	inRecord := map[uint64]bool{}
	for _, g := range in.Record {
		cands[g], inRecord[g] = true, true
	}
	for g := range in.Certificates {
		cands[g] = true
	}
	for g := range in.Logged {
		cands[g] = true
	}
	gens := make([]uint64, 0, len(cands))
	for g := range cands {
		if g > in.Base {
			gens = append(gens, g)
		}
	}
	slices.Sort(gens)
	out := IssuerRecordResult{MaxCertified: in.Base}
	for _, g := range gens {
		cert, haveCert := in.Certificates[g]
		logged, haveLog := in.Logged[g]
		reason := ""
		switch {
		case haveCert && haveLog && cert != logged && !mutationOff(guardIssuerLogDigest):
			reason = "the issuer certificate differs from the one the authority log recorded"
		case !haveCert && !haveLog && !mutationOff(guardIssuerRecordCertifiedOnly):
			reason = "no anchor certificate of the issuer"
		case in.HaveRecord && !inRecord[g] && !mutationOff(guardIssuerRecordCertifiedOnly):
			reason = "the custody issuer record does not hold the issuer"
		case g > out.MaxCertified+GenerationMargin+1 && !mutationOff(guardIssuerRecordMargin):
			reason = fmt.Sprintf("more than %d above the highest certified generation %d", GenerationMargin+1, out.MaxCertified)
		}
		if reason != "" {
			out.Anomalies = append(out.Anomalies, IssuerRecordAnomaly{Generation: g, Reason: reason})
			continue
		}
		out.MaxCertified = g
		out.Certified = append(out.Certified, g)
	}
	return out
}

// ReportIssuerRecord publishes the computation's anomalies (the
// IssuerRecordAnomaly metric) and returns the condition status it implies:
// True with a message naming the ignored generations, or False.
func ReportIssuerRecord(res IssuerRecordResult) (metav1.ConditionStatus, string) {
	metrics.SetFencingIssuerRecordAnomalies(len(res.Anomalies))
	if len(res.Anomalies) == 0 {
		return metav1.ConditionFalse, "every issuer entry is certified"
	}
	parts := make([]string, 0, len(res.Anomalies))
	for _, a := range res.Anomalies {
		parts = append(parts, fmt.Sprintf("generation %d: %s", a.Generation, a.Reason))
	}
	return metav1.ConditionTrue, "ignored: " + joinLimited(parts, 8)
}

// ErrProposedGeneration reports a proposed generation the certified issuer
// record does not allow.
var ErrProposedGeneration = errors.New("proposed authority generation not allowed")

// CheckProposedGeneration refuses a proposed generation g that does not
// exceed every certified generation, or lies more than M + 1 above the
// highest certified one.
func CheckProposedGeneration(g uint64, res IssuerRecordResult) error {
	if !validGeneration(g) {
		return fmt.Errorf("%w: %d is outside 1..%d", ErrProposedGeneration, g, maxGeneration-1)
	}
	if g <= res.MaxCertified && !mutationOff(guardProposedAboveCertified) {
		return fmt.Errorf("%w: %d does not exceed the highest certified generation %d", ErrProposedGeneration, g, res.MaxCertified)
	}
	if g > res.MaxCertified+GenerationMargin+1 && !mutationOff(guardProposedWithinMargin) {
		return fmt.Errorf("%w: %d lies more than %d above the highest certified generation %d", ErrProposedGeneration, g,
			GenerationMargin+1, res.MaxCertified)
	}
	return nil
}

// RecomputedProposal is what the ceremony principal's tool read itself, to
// compute the proposed generation independently of the request's status
// (which the seal does not cover).
type RecomputedProposal struct {
	// MaxCertified is the highest certified generation (issuer ConfigMaps
	// that verify and the logs' certifications).
	MaxCertified uint64
	// Logged is the highest generation (or tail incarnation) any version
	// of any covered log's objects names.
	Logged uint64
	// Taken is the highest generation an issuer ConfigMap name takes.
	Taken uint64
	// HiddenRecord reports a covered jammed log with a valid record hidden
	// after its last valid record (its own survey).
	HiddenRecord bool
	// ManagerUnverified reports that the manager did not verify every
	// restored head current (a head the tool cannot judge, since it does
	// not read the floor records).
	ManagerUnverified bool
}

// CheckRecomputedProposal refuses a proposed generation g below the one the
// tool computes: one above the highest of MaxCertified, Logged and Taken,
// plus the margin when its own survey found a hidden record, or when the
// manager did not verify every head current. The manager's verdict can only
// add the margin, never remove it. A higher g is not refused here: the
// manager also counts what the tool cannot read (the Lease, host-proved
// positions, acknowledged counters), and it accepts the certification only
// for the generation it proposes itself.
func CheckRecomputedProposal(g uint64, in RecomputedProposal) error {
	known := max(in.MaxCertified, in.Taken)
	if !mutationOff(guardToolCountsLogs) {
		known = max(known, in.Logged)
	}
	margin := in.ManagerUnverified
	if !mutationOff(guardToolOwnSurveyMargin) {
		margin = margin || in.HiddenRecord
	}
	want := known + 1
	if margin {
		want = known + GenerationMargin + 1
	}
	if g < want {
		why := "no margin: every restored head current"
		if margin {
			why = "with the margin: a restored head not verified current"
		}
		return fmt.Errorf("%w: the request proposes %d, the tool computes at least %d (%s)", ErrProposedGeneration, g, want, why)
	}
	return nil
}
