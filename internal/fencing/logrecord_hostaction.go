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

	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// Host actions, as a host action record names them (the request's action).
const (
	// HostActionQuarantine quarantines the host's operation store.
	HostActionQuarantine = "quarantine"
	// HostActionFence forces a new acquisition of the Provider's epoch and
	// re-activates the host at it.
	HostActionFence = "fence"
	// HostActionJumpApproval lets the host activate once at a counter
	// beyond its activation jump bound.
	HostActionJumpApproval = "jump_approval"
	// HostActionReenrol opens the host's re-enrolment.
	HostActionReenrol = "reenrol"
)

// HostActionRecord is the content of a host_action record: one host's part
// of an approved recovery request, written before the manager acts on the
// host. The record's HostID and EnrolmentID name the host and the enrolment
// it held when the record was written. A fence also has one Provider-level
// record (no HostID, no EnrolmentID) written before its forced acquisition,
// whose Counter is the fence's counter floor; checkpoints carry it forward.
type HostActionRecord struct {
	// Action is the request's action (a HostAction constant).
	Action string
	// RequestUID and SpecDigest (hex) name the approved request.
	RequestUID string
	SpecDigest string
	// StoreID (hex, 16 bytes) is the host's operation store the action
	// requires: set for a quarantine and a jump approval only.
	StoreID string
	// TargetCounter is the one epoch counter a jump approval lets the host
	// activate at beyond its jump bound (jump approvals only).
	TargetCounter uint64
	// Counter is a fence's counter floor (fences only): its forced
	// acquisition, and every epoch its hosts must activate, is at or above
	// it.
	Counter uint64
}

// maxHostActionNameLen bounds the host name a host action record names (a
// Kubernetes object name).
const maxHostActionNameLen = 253

// hostActionNeedsStore reports whether action requires the host's store.
func hostActionNeedsStore(action string) bool {
	return action == HostActionQuarantine || action == HostActionJumpApproval
}

// checkHostAction refuses a host action record that does not name its
// host enrolment, its request, and exactly the fields its action uses.
func checkHostAction(rec LogRecord) error {
	h := rec.HostAction
	if h == nil {
		return fmt.Errorf("%w: a host action record has no content", errRecordInvalid)
	}
	switch h.Action {
	case HostActionQuarantine, HostActionFence, HostActionJumpApproval, HostActionReenrol:
	default:
		return fmt.Errorf("%w: a host action record names the unknown action %q", errRecordInvalid, h.Action)
	}
	providerLevel := rec.HostID == "" && rec.EnrolmentID == "" && h.Action == HostActionFence
	if !providerLevel {
		if rec.HostID == "" || len(rec.HostID) > maxHostActionNameLen {
			return fmt.Errorf("%w: a host action record names no host", errRecordInvalid)
		}
		if id, err := decodeHexID("enrolment id", rec.EnrolmentID); err != nil || len(id) != recordIDLen {
			return fmt.Errorf("%w: a host action record names no host enrolment", errRecordInvalid)
		}
	}
	if h.RequestUID == "" || len(h.RequestUID) > maxRequestUIDLen {
		return fmt.Errorf("%w: a host action record names no request", errRecordInvalid)
	}
	if _, err := decodeDigest("request spec digest", h.SpecDigest); err != nil {
		return err
	}
	store, err := decodeHexID("store id", h.StoreID)
	switch {
	case err != nil:
		return err
	case hostActionNeedsStore(h.Action) != (len(store) != 0):
		return fmt.Errorf("%w: a %s record's store id is not exactly the one its action needs", errRecordInvalid, h.Action)
	case (h.Action == HostActionJumpApproval) != (h.TargetCounter != 0):
		return fmt.Errorf("%w: a target counter in a record that is not a jump approval, or a jump approval without one",
			errRecordInvalid)
	case (h.Action == HostActionFence) != (h.Counter != 0):
		return fmt.Errorf("%w: a fence counter in a record that is not a fence, or a fence without one", errRecordInvalid)
	}
	return nil
}

// setHostAction puts rec's host action into m.
func setHostAction(m *providerv1.EALRecord, rec LogRecord) error {
	if err := checkHostAction(rec); err != nil {
		return err
	}
	h := rec.HostAction
	spec, err := decodeDigest("request spec digest", h.SpecDigest)
	if err != nil {
		return err
	}
	store, err := decodeHexID("store id", h.StoreID)
	if err != nil {
		return err
	}
	m.RequestUid, m.SpecDigest = h.RequestUID, spec
	m.Payload = &providerv1.EALRecord_HostAction{HostAction: &providerv1.HostAction{Action: h.Action, StoreId: store,
		TargetCounter: h.TargetCounter, Counter: h.Counter}}
	return nil
}

// hostActionOf reads the host action a decoded record carries into rec.
func hostActionOf(m *providerv1.EALRecord, rec *LogRecord) error {
	p := m.GetHostAction()
	if p == nil {
		return fmt.Errorf("%w: a host action record has no payload", errRecordInvalid)
	}
	if len(m.GetApprovals()) != 0 {
		return fmt.Errorf("%w: a host action record carries an approval list", errRecordInvalid)
	}
	h := &HostActionRecord{Action: p.GetAction(), RequestUID: m.GetRequestUid(), SpecDigest: hex.EncodeToString(m.GetSpecDigest()),
		TargetCounter: p.GetTargetCounter(), Counter: p.GetCounter()}
	if len(p.GetStoreId()) != 0 {
		h.StoreID = hex.EncodeToString(p.GetStoreId())
	}
	rec.HostAction = h
	return checkHostAction(*rec)
}
