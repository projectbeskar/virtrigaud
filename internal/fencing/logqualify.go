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
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Qualification probes. Each start writes one small probe object under the
// log's prefix (outside every Provider's log), retained for
// qualifyProbeRetention, and checks the store's behaviour on it.
const (
	// qualifyProbeRetention is a probe object's first retention.
	qualifyProbeRetention = 24 * time.Hour
	// qualifyProbeExtension is how much longer the extension probe asks
	// for.
	qualifyProbeExtension = time.Hour
	// qualifyProbeDir is the probe objects' directory under the install's
	// prefix.
	qualifyProbeDir = "qualification"
	// qualifyProbeBody prefixes a probe object's content.
	qualifyProbeBody = "virtrigaud authority log qualification probe\n"
)

// LogQualification is what a qualified store reported.
type LogQualification struct {
	// ObjectLockMode is the retention mode the store applied to the probe
	// (COMPLIANCE).
	ObjectLockMode string
}

// unqualified returns an ErrLogUnconfigured error naming the property the
// store lacks.
func unqualified(property string) error {
	return fmt.Errorf("%w: the store does not qualify: %s", ErrLogUnconfigured, property)
}

// CheckLogStoreConfig checks the store's configuration properties: object
// lock enabled with no GOVERNANCE default, versioning enabled, and no
// enabled lifecycle rule that could expire, transition or remove anything
// under prefix. A store that fails is ErrLogUnconfigured; a store that
// cannot be read is ErrLogUnavailable.
func CheckLogStoreConfig(ctx context.Context, store LogStore, prefix string) error {
	lock, err := store.LockStatus(ctx)
	if err != nil {
		return err
	}
	if !lock.ObjectLockEnabled && !mutationOff(guardQualifyObjectLock) {
		return unqualified("object lock is not enabled on the bucket")
	}
	if lock.DefaultMode == LogRetentionGovernance && !mutationOff(guardQualifyNoGovernance) {
		return unqualified("the bucket's default retention is GOVERNANCE, which a privileged caller can bypass")
	}
	if lock.Versioning != s3VersioningEnabled && !mutationOff(guardQualifyVersioning) {
		return unqualified("versioning is not enabled on the bucket")
	}
	lc, err := store.LifecycleStatus(ctx, prefix)
	if err != nil {
		return err
	}
	if len(lc.ExpiringRules) > 0 && !mutationOff(guardQualifyLifecycle) {
		return unqualified(fmt.Sprintf("%d lifecycle rule(s) could expire or remove objects of the log", len(lc.ExpiringRules)))
	}
	return nil
}

// QualifyLogStore checks that store provides every property the external
// authority log needs, its configuration (CheckLogStoreConfig) and its
// behaviour on a probe object written under probePrefix (a directory of the
// log's prefix that no Provider's log uses): atomic create-if-absent,
// COMPLIANCE retention set at the write, read-after-write for a new key, a
// version listing that names the version, extend-only retention (the store
// refuses a shortening, when the store can be asked for one) and a working
// extension. A store that fails any check is ErrLogUnconfigured, and the
// fencing authority keeps every Provider held on it.
//
// Delete-marker visibility cannot be probed without a delete permission the
// log's credentials must not have; the log checks every listing for delete
// markers instead, and the testbed qualification script probes it.
func QualifyLogStore(ctx context.Context, store LogStore, logPrefix, probePrefix string, now time.Time) (LogQualification, error) {
	var q LogQualification
	if err := CheckLogStoreConfig(ctx, store, logPrefix); err != nil {
		return q, err
	}
	var nonce [8]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return q, fmt.Errorf("authority log qualification: read random: %w", err)
	}
	key := fmt.Sprintf("%s/%020d-%s", strings.TrimSuffix(probePrefix, "/"), now.UnixNano(), hex.EncodeToString(nonce[:]))
	body := []byte(qualifyProbeBody + hex.EncodeToString(nonce[:]) + "\n")
	retain := now.Add(qualifyProbeRetention).UTC().Truncate(time.Second)

	created, err := store.ConditionalCreate(ctx, key, body, retain)
	if err != nil {
		if errors.Is(err, ErrLogObjectExists) {
			return q, unqualified("a conditional create of a fresh key was refused")
		}
		return q, err
	}
	_, err = store.ConditionalCreate(ctx, key, append(body, '!'), retain)
	switch {
	case errors.Is(err, ErrLogObjectExists):
	case errors.Is(err, ErrLogUnavailable):
		return q, err
	case !mutationOff(guardQualifyCreateIfAbsent):
		return q, unqualified("a second conditional create of the same key was not refused (no atomic create-if-absent)")
	}

	head, err := store.Head(ctx, key)
	if err != nil && !errors.Is(err, ErrLogObjectAbsent) {
		return q, err
	}
	if (err != nil || head.DeleteMarker || (created.VersionID != "" && head.VersionID != created.VersionID)) &&
		!mutationOff(guardQualifyReadAfterWrite) {
		return q, unqualified("a new key does not read back at once (no read-after-write consistency)")
	}
	got, obj, err := store.Get(ctx, key, "")
	if err != nil && !errors.Is(err, ErrLogObjectAbsent) {
		return q, err
	}
	if (err != nil || !bytes.Equal(got, body)) && !mutationOff(guardQualifyReadAfterWrite) {
		return q, unqualified("a new key does not read back what was written")
	}
	if (obj.Mode != LogRetentionCompliance || obj.RetainUntil.Before(retain)) && !mutationOff(guardQualifyCompliance) {
		return q, unqualified("the write's COMPLIANCE retention was not applied")
	}
	q.ObjectLockMode = obj.Mode

	versions, err := store.ListVersions(ctx, key, "")
	if err != nil {
		return q, err
	}
	if !listedOnce(versions, key, obj.VersionID) && !mutationOff(guardQualifyVersionListing) {
		return q, unqualified("the version listing does not name the written version exactly once")
	}

	if p, ok := store.(logRetentionProber); ok {
		shorter := retain.Add(-time.Hour)
		if err := p.shortenRetention(ctx, key, obj.VersionID, shorter); err == nil && !mutationOff(guardQualifyExtendOnly) {
			return q, unqualified("the store shortened a COMPLIANCE retention (retention is not extend-only)")
		}
		if _, after, err := store.Get(ctx, key, obj.VersionID); err != nil {
			return q, err
		} else if after.RetainUntil.Before(retain) && !mutationOff(guardQualifyExtendOnly) {
			return q, unqualified("the store shortened a COMPLIANCE retention (retention is not extend-only)")
		}
	}
	longer := retain.Add(qualifyProbeExtension)
	if err := store.ExtendRetention(ctx, key, obj.VersionID, longer); err != nil {
		if errors.Is(err, ErrLogUnavailable) {
			return q, err
		}
		return q, unqualified("a COMPLIANCE retention cannot be extended")
	}
	if _, after, err := store.Get(ctx, key, obj.VersionID); err != nil {
		return q, err
	} else if after.RetainUntil.Before(longer) && !mutationOff(guardQualifyExtension) {
		return q, unqualified("an extended retention does not read back")
	}
	return q, nil
}

// listedOnce reports whether versions name key exactly once, as a current
// object version with versionID (when the store gave one) and a real
// version id (not "null").
func listedOnce(versions []LogObject, key, versionID string) bool {
	n := 0
	for _, v := range versions {
		if v.Key != key {
			continue
		}
		n++
		if v.DeleteMarker || !v.IsLatest || v.VersionID == "" || v.VersionID == "null" ||
			(versionID != "" && v.VersionID != versionID) {
			return false
		}
	}
	return n == 1
}
