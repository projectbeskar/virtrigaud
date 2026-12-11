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
	"strings"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
)

// Names of the authority objects and their keys.
const (
	// LeaderElectionID is the name of the manager's leader-election Lease
	// (the same Lease a manager without fencing uses, so the two exclude
	// each other during an upgrade).
	LeaderElectionID = "8da97394.virtrigaud.io"

	// annotationPrefix prefixes every authority annotation on the Lease.
	annotationPrefix = "fencing.virtrigaud.io/"
	// TermNonceAnnotation holds the term nonce: 128 random bits, rewritten
	// by the lock whenever the holder changes.
	TermNonceAnnotation = annotationPrefix + "term-nonce"
	// GenerationAnnotation holds the install's authority generation.
	GenerationAnnotation = annotationPrefix + "generation"
	// EpochAnnotationPrefix prefixes the per-Provider epoch counter
	// annotation; the Provider's metadata.uid follows.
	EpochAnnotationPrefix = annotationPrefix + "epoch."

	// FloorConfigMapPrefix prefixes the floor record of a Provider.
	FloorConfigMapPrefix = "virtrigaud-authority-floor-"
	// InitConfigMapPrefix prefixes the initialised marker of a Provider.
	InitConfigMapPrefix = "virtrigaud-authority-init-"
	// RetiredConfigMapPrefix prefixes the retirement tombstone of a
	// Provider.
	RetiredConfigMapPrefix = "virtrigaud-authority-retired-"

	// Floor record data keys.
	floorKeyProviderUID  = "providerUID"
	floorKeyIssued       = "issued"
	floorKeyGeneration   = "generation"
	floorKeyAppliedInc   = "ealAppliedIncarnation"
	floorKeyAppliedSeq   = "ealAppliedSeq"
	floorKeyWriteCounter = "writeCounter"
	floorKeyPending      = "pendingRevocations"
	floorKeyCheckpoint   = "ealCheckpointDigest"
	floorKeyCeremonyAt   = "ceremonyAt"
	// floorKeyCeremonyRecord is where the Provider's ceremony record of the
	// last restore ceremony sits: "<generation>:<incarnation>/<seq>".
	floorKeyCeremonyRecord  = "ceremonyRecord"
	markerKeyProviderUID    = "providerUID"
	markerKeyInstallID      = "installID"
	markerKeyCreatedGen     = "createdGeneration"
	markerKeyGenesisDigest  = "ealGenesisDigest"
	tombstoneKeyProviderUID = "providerUID"
	tombstoneKeyInstallID   = "installID"
	tombstoneKeyRecordInc   = "ealRecordIncarnation"
	tombstoneKeyRecordSeq   = "ealRecordSeq"

	// componentLabel and its value mark the authority objects for people
	// (nothing matches on it: the admission policy matches by name).
	componentLabel     = "app.kubernetes.io/component"
	componentValue     = "fencing-authority"
	managedByLabel     = "app.kubernetes.io/managed-by"
	managedByLabelName = "virtrigaud"
)

// EpochAnnotation is the Lease annotation holding providerUID's epoch.
func EpochAnnotation(providerUID string) string { return EpochAnnotationPrefix + providerUID }

// FloorName is the name of providerUID's floor record ConfigMap.
func FloorName(providerUID string) string { return FloorConfigMapPrefix + providerUID }

// InitName is the name of providerUID's initialised marker ConfigMap.
func InitName(providerUID string) string { return InitConfigMapPrefix + providerUID }

// RetiredName is the name of providerUID's retirement tombstone ConfigMap.
func RetiredName(providerUID string) string { return RetiredConfigMapPrefix + providerUID }

// jsonPointerKey escapes key as one JSON Pointer reference token (RFC 6901:
// "~" as "~0", "/" as "~1").
func jsonPointerKey(key string) string {
	return strings.ReplaceAll(strings.ReplaceAll(key, "~", "~0"), "/", "~1")
}

// annotationPath is the JSON Pointer of annotation key.
func annotationPath(key string) string { return "/metadata/annotations/" + jsonPointerKey(key) }

// dataPath is the JSON Pointer of ConfigMap data key.
func dataPath(key string) string { return "/data/" + jsonPointerKey(key) }

// AppliesTo reports whether a Provider of type t is a fencing Provider: the
// type whose operations already require operation identity (the
// development-only cloudhypervisor type).
func AppliesTo(t infravirtrigaudiov1beta1.ProviderType) bool {
	return t == infravirtrigaudiov1beta1.ProviderTypeCloudHypervisor
}
