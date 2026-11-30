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
	"encoding/json"
	"fmt"
	"strconv"

	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// floorRecord is a Provider's floor record: the highest counter ever issued
// for it, the generation, and the authority log position whose effect it
// reflects. It is only ever raised.
type floorRecord struct {
	exists       bool
	issued       uint64
	generation   uint64
	applied      LogPosition
	writeCounter uint64
	// pending are the revocations applied during an authority log outage
	// and not yet appended to the log, oldest first.
	pending []pendingRevocation
	// checkpointDigest is the digest (hex) of the last checkpoint this
	// authority applied after verifying its content ("" when none is
	// recorded: a floor record written before it was kept).
	checkpointDigest string
	// data is the ConfigMap data as read: the values the next patch tests.
	data map[string]string
}

// pendingRevocation is a revocation queued in the floor record: its effect
// is applied, its authority log record not yet written.
type pendingRevocation struct {
	// HostID is the Host's id.
	HostID string `json:"hostID"`
	// EnrolmentID is the revoked enrolment id (hex).
	EnrolmentID string `json:"enrolmentID"`
}

// marker is a Provider's initialised marker.
type marker struct {
	exists        bool
	providerUID   string
	installID     string
	genesisDigest string
}

// leaseView is what acquisition reads from the Lease.
type leaseView struct {
	holder        string
	nonce         string
	hasGeneration bool
	generation    uint64
	hasEpoch      bool
	epoch         uint64
	// generationRaw and epochRaw are the annotation values as read.
	generationRaw string
	epochRaw      string
	anyEpoch      bool
	annotations   bool
	rv            string
}

// objects reads and writes the authority objects of one namespace, always
// straight from the API server.
type objects struct {
	client    kubernetes.Interface
	namespace string
	leaseName string
}

// parseUint parses a decimal counter.
func parseUint(name, s string) (uint64, error) {
	v, err := strconv.ParseUint(s, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%s %q is not a decimal counter", name, s)
	}
	return v, nil
}

// readLease reads the Lease's holder, nonce, generation and providerUID's
// epoch.
func (o *objects) readLease(ctx context.Context, providerUID string) (leaseView, error) {
	lease, err := o.client.CoordinationV1().Leases(o.namespace).Get(ctx, o.leaseName, metav1.GetOptions{})
	if err != nil {
		return leaseView{}, fmt.Errorf("read Lease %s/%s: %w", o.namespace, o.leaseName, err)
	}
	return viewLease(lease, providerUID)
}

// viewLease extracts acquisition's view of lease.
func viewLease(lease *coordinationv1.Lease, providerUID string) (leaseView, error) {
	v := leaseView{rv: lease.ResourceVersion, annotations: lease.Annotations != nil}
	if lease.Spec.HolderIdentity != nil {
		v.holder = *lease.Spec.HolderIdentity
	}
	v.nonce = lease.Annotations[TermNonceAnnotation]
	for k := range lease.Annotations {
		if len(k) > len(EpochAnnotationPrefix) && k[:len(EpochAnnotationPrefix)] == EpochAnnotationPrefix {
			v.anyEpoch = true
		}
	}
	var err error
	if v.generationRaw, v.hasGeneration = lease.Annotations[GenerationAnnotation]; v.hasGeneration {
		if v.generation, err = parseUint("Lease generation", v.generationRaw); err != nil {
			return v, err
		}
	}
	if v.epochRaw, v.hasEpoch = lease.Annotations[EpochAnnotation(providerUID)]; v.hasEpoch {
		if v.epoch, err = parseUint("Lease epoch", v.epochRaw); err != nil {
			return v, err
		}
	}
	return v, nil
}

// getConfigMap reads ConfigMap name; a missing one is (nil, nil).
func (o *objects) getConfigMap(ctx context.Context, name string) (*corev1.ConfigMap, error) {
	cm, err := o.client.CoreV1().ConfigMaps(o.namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read ConfigMap %s/%s: %w", o.namespace, name, err)
	}
	return cm, nil
}

// readFloor reads providerUID's floor record.
func (o *objects) readFloor(ctx context.Context, providerUID string) (floorRecord, error) {
	cm, err := o.getConfigMap(ctx, FloorName(providerUID))
	if err != nil || cm == nil {
		return floorRecord{}, err
	}
	f := floorRecord{exists: true, data: cm.Data}
	if cm.Data[floorKeyProviderUID] != providerUID {
		return f, fmt.Errorf("floor record %s names another Provider", cm.Name)
	}
	for _, field := range []struct {
		key string
		dst *uint64
	}{
		{floorKeyIssued, &f.issued}, {floorKeyGeneration, &f.generation}, {floorKeyAppliedInc, &f.applied.Incarnation},
		{floorKeyAppliedSeq, &f.applied.Seq}, {floorKeyWriteCounter, &f.writeCounter},
	} {
		if *field.dst, err = parseUint("floor record "+field.key, cm.Data[field.key]); err != nil {
			return f, err
		}
	}
	f.checkpointDigest = cm.Data[floorKeyCheckpoint]
	if raw, ok := cm.Data[floorKeyPending]; ok && raw != "" {
		if err := json.Unmarshal([]byte(raw), &f.pending); err != nil {
			return f, fmt.Errorf("floor record %s: the pending revocations are not a JSON list", cm.Name)
		}
		for _, p := range f.pending {
			if p.HostID == "" || len(p.EnrolmentID) != 2*recordIDLen {
				return f, fmt.Errorf("floor record %s: a malformed pending revocation", cm.Name)
			}
		}
	}
	return f, nil
}

// readMarker reads providerUID's initialised marker.
func (o *objects) readMarker(ctx context.Context, providerUID string) (marker, error) {
	cm, err := o.getConfigMap(ctx, InitName(providerUID))
	if err != nil || cm == nil {
		return marker{}, err
	}
	return marker{
		exists:        true,
		providerUID:   cm.Data[markerKeyProviderUID],
		installID:     cm.Data[markerKeyInstallID],
		genesisDigest: cm.Data[markerKeyGenesisDigest],
	}, nil
}

// retired reports whether providerUID has a retirement tombstone.
func (o *objects) retired(ctx context.Context, providerUID string) (bool, error) {
	cm, err := o.getConfigMap(ctx, RetiredName(providerUID))
	return cm != nil, err
}

// authorityConfigMap returns a ConfigMap for an authority object.
func (o *objects) authorityConfigMap(name string, data map[string]string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: o.namespace,
			Labels:    map[string]string{componentLabel: componentValue, managedByLabel: managedByLabelName},
		},
		Data: data,
	}
}

// create creates cm exclusively: an existing object is AlreadyExists, never
// taken over.
func (o *objects) create(ctx context.Context, cm *corev1.ConfigMap) error {
	_, err := o.client.CoreV1().ConfigMaps(o.namespace).Create(ctx, cm, metav1.CreateOptions{})
	if err != nil {
		return fmt.Errorf("create ConfigMap %s/%s: %w", o.namespace, cm.Name, err)
	}
	return nil
}

// floorData is the data of a floor record.
func floorData(providerUID string, issued, generation uint64, applied LogPosition, writeCounter uint64) map[string]string {
	return map[string]string{
		floorKeyProviderUID:  providerUID,
		floorKeyIssued:       strconv.FormatUint(issued, 10),
		floorKeyGeneration:   strconv.FormatUint(generation, 10),
		floorKeyAppliedInc:   strconv.FormatUint(applied.Incarnation, 10),
		floorKeyAppliedSeq:   strconv.FormatUint(applied.Seq, 10),
		floorKeyWriteCounter: strconv.FormatUint(writeCounter, 10),
	}
}
