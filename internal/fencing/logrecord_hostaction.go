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
	"time"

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
// it held when the record was written. A request also has Provider-level
// records (no HostID, no EnrolmentID): a fence's counter floor, written
// before its forced acquisition, and the finished record that ends the
// request. Checkpoints carry the per-host records and the fence floor of a
// request until its finished record, and the finished request after it.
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
	// Finished marks the Provider-level record that ends the request;
	// Completed is its outcome (the action took effect on every host).
	Finished  bool
	Completed bool
	// RekeyRequest is a re-enrolment's exact re-key request annotation
	// value (an RFC 3339 time), set on its per-host records only.
	RekeyRequest string
}

// maxHostActionNameLen bounds the host name a host action record names (a
// Kubernetes object name).
const maxHostActionNameLen = 253

// hostActionNeedsStore reports whether action requires the host's store.
func hostActionNeedsStore(action string) bool {
	return action == HostActionQuarantine || action == HostActionJumpApproval
}

// checkHostAction refuses a host action record that does not name its
// request and exactly the fields its kind uses: a per-host record names its
// host enrolment and the fields of its action; a Provider-level record is a
// fence's counter floor or a finished record, and nothing else.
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
	if h.RequestUID == "" || len(h.RequestUID) > maxRequestUIDLen {
		return fmt.Errorf("%w: a host action record names no request", errRecordInvalid)
	}
	if _, err := decodeDigest("request spec digest", h.SpecDigest); err != nil {
		return err
	}
	store, err := decodeHexID("store id", h.StoreID)
	if err != nil {
		return err
	}
	if rec.HostID == "" && rec.EnrolmentID == "" {
		switch {
		case h.Finished && (len(store) != 0 || h.TargetCounter != 0 || h.Counter != 0 || h.RekeyRequest != ""):
			return fmt.Errorf("%w: a finished record names a host action's fields", errRecordInvalid)
		case !h.Finished && (h.Action != HostActionFence || h.Counter == 0 || len(store) != 0 || h.TargetCounter != 0 ||
			h.RekeyRequest != "" || h.Completed):
			return fmt.Errorf("%w: a Provider-level host action record that is neither a fence floor nor a finished record",
				errRecordInvalid)
		}
		return nil
	}
	if rec.HostID == "" || len(rec.HostID) > maxHostActionNameLen {
		return fmt.Errorf("%w: a host action record names no host", errRecordInvalid)
	}
	if id, err := decodeHexID("enrolment id", rec.EnrolmentID); err != nil || len(id) != recordIDLen {
		return fmt.Errorf("%w: a host action record names no host enrolment", errRecordInvalid)
	}
	switch {
	case h.Finished || h.Completed:
		return fmt.Errorf("%w: a per-host record marked finished", errRecordInvalid)
	case hostActionNeedsStore(h.Action) != (len(store) != 0):
		return fmt.Errorf("%w: a %s record's store id is not exactly the one its action needs", errRecordInvalid, h.Action)
	case (h.Action == HostActionJumpApproval) != (h.TargetCounter != 0):
		return fmt.Errorf("%w: a target counter in a record that is not a jump approval, or a jump approval without one",
			errRecordInvalid)
	case (h.Action == HostActionFence) != (h.Counter != 0):
		return fmt.Errorf("%w: a fence counter in a record that is not a fence, or a fence without one", errRecordInvalid)
	case (h.Action == HostActionReenrol) != (h.RekeyRequest != ""):
		return fmt.Errorf("%w: a re-key request value in a record that is not a re-enrolment, or a re-enrolment without one",
			errRecordInvalid)
	}
	if h.RekeyRequest != "" {
		if _, err := time.Parse(time.RFC3339, h.RekeyRequest); err != nil || len(h.RekeyRequest) > maxRekeyRequestLen {
			return fmt.Errorf("%w: a re-enrolment's re-key request value is not an RFC 3339 time", errRecordInvalid)
		}
	}
	return nil
}

// maxRekeyRequestLen bounds a re-key request value.
const maxRekeyRequestLen = 64

// hostActionMessage is the wire payload of h.
func hostActionMessage(h HostActionRecord) (*providerv1.HostAction, error) {
	store, err := decodeHexID("store id", h.StoreID)
	if err != nil {
		return nil, err
	}
	return &providerv1.HostAction{Action: h.Action, StoreId: store, TargetCounter: h.TargetCounter, Counter: h.Counter,
		Finished: h.Finished, Completed: h.Completed, RekeyRequest: h.RekeyRequest}, nil
}

// hostActionRecordOf is the payload p of a record of request (uid, spec
// digest).
func hostActionRecordOf(p *providerv1.HostAction, requestUID string, specDigest []byte) *HostActionRecord {
	h := &HostActionRecord{Action: p.GetAction(), RequestUID: requestUID, SpecDigest: hex.EncodeToString(specDigest),
		TargetCounter: p.GetTargetCounter(), Counter: p.GetCounter(), Finished: p.GetFinished(), Completed: p.GetCompleted(),
		RekeyRequest: p.GetRekeyRequest()}
	if len(p.GetStoreId()) != 0 {
		h.StoreID = hex.EncodeToString(p.GetStoreId())
	}
	return h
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
	pm, err := hostActionMessage(*h)
	if err != nil {
		return err
	}
	m.RequestUid, m.SpecDigest = h.RequestUID, spec
	m.Payload = &providerv1.EALRecord_HostAction{HostAction: pm}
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
	rec.HostAction = hostActionRecordOf(p, m.GetRequestUid(), m.GetSpecDigest())
	return checkHostAction(*rec)
}

// HostActionSummary is a per-host host action record a checkpoint carries
// forward.
type HostActionSummary struct {
	// Position is where the record sits.
	Position LogPosition
	// HostID and EnrolmentID (hex) are the record's.
	HostID      string
	EnrolmentID string
	// HostAction is the record's content.
	HostAction HostActionRecord
}

// FinishedHostAction is a finished host action request a checkpoint carries
// forward.
type FinishedHostAction struct {
	// RequestUID is the request.
	RequestUID string
	// Completed is the request's outcome.
	Completed bool
}

// record is s as the host action record it summarises.
func (s HostActionSummary) record() LogRecord {
	h := s.HostAction
	return LogRecord{Kind: LogRecordHostAction, Position: s.Position, HostID: s.HostID, EnrolmentID: s.EnrolmentID, HostAction: &h}
}

// checkpointHostActionMessages converts and checks a checkpoint's host
// action summaries (each a valid per-host record, ascending by request and
// host, one per pair) and finished requests (ascending, distinct).
func checkpointHostActionMessages(sums []HostActionSummary, fin []FinishedHostAction) ([]*providerv1.EALHostActionSummary,
	[]*providerv1.EALFinishedHostAction, error) {
	var out []*providerv1.EALHostActionSummary
	for i, s := range sums {
		if s.HostID == "" || checkHostAction(s.record()) != nil || (i > 0 && !summaryBefore(sums[i-1], s)) {
			return nil, nil, fmt.Errorf("%w: the checkpoint's host action records are not valid per-host records in order", errRecordInvalid)
		}
		enrol, err := decodeHexID("enrolment id", s.EnrolmentID)
		if err != nil {
			return nil, nil, err
		}
		spec, err := decodeDigest("request spec digest", s.HostAction.SpecDigest)
		if err != nil {
			return nil, nil, err
		}
		pm, err := hostActionMessage(s.HostAction)
		if err != nil {
			return nil, nil, err
		}
		out = append(out, &providerv1.EALHostActionSummary{Position: &providerv1.EALPosition{Generation: s.Position.Incarnation,
			Seq: s.Position.Seq}, HostId: s.HostID, EnrolmentId: enrol, RequestUid: s.HostAction.RequestUID, SpecDigest: spec,
			HostAction: pm})
	}
	var fout []*providerv1.EALFinishedHostAction
	for i, f := range fin {
		if f.RequestUID == "" || len(f.RequestUID) > maxRequestUIDLen || (i > 0 && fin[i-1].RequestUID >= f.RequestUID) {
			return nil, nil, fmt.Errorf("%w: the checkpoint's finished host actions are not distinct requests in order", errRecordInvalid)
		}
		fout = append(fout, &providerv1.EALFinishedHostAction{RequestUid: f.RequestUID, Completed: f.Completed})
	}
	return out, fout, nil
}

// checkpointHostActionsOf reads and checks a decoded checkpoint's host
// action summaries and finished requests.
func checkpointHostActionsOf(cp *providerv1.EALCheckpoint) ([]HostActionSummary, []FinishedHostAction, error) {
	var sums []HostActionSummary
	for _, m := range cp.GetHostActions() {
		if m.GetPosition() == nil || m.GetHostAction() == nil {
			return nil, nil, fmt.Errorf("%w: a checkpoint host action record without its position or payload", errRecordInvalid)
		}
		s := HostActionSummary{Position: LogPosition{Incarnation: m.GetPosition().GetGeneration(), Seq: m.GetPosition().GetSeq()},
			HostID: m.GetHostId(), HostAction: *hostActionRecordOf(m.GetHostAction(), m.GetRequestUid(), m.GetSpecDigest())}
		if len(m.GetEnrolmentId()) != 0 {
			s.EnrolmentID = hex.EncodeToString(m.GetEnrolmentId())
		}
		if s.HostID == "" || s.Position.Seq == 0 || checkHostAction(s.record()) != nil || (len(sums) > 0 && !summaryBefore(sums[len(sums)-1], s)) {
			return nil, nil, fmt.Errorf("%w: the checkpoint's host action records are not valid per-host records in order", errRecordInvalid)
		}
		sums = append(sums, s)
	}
	var fin []FinishedHostAction
	for _, m := range cp.GetFinishedHostActions() {
		f := FinishedHostAction{RequestUID: m.GetRequestUid(), Completed: m.GetCompleted()}
		if f.RequestUID == "" || len(f.RequestUID) > maxRequestUIDLen || (len(fin) > 0 && fin[len(fin)-1].RequestUID >= f.RequestUID) {
			return nil, nil, fmt.Errorf("%w: the checkpoint's finished host actions are not distinct requests in order", errRecordInvalid)
		}
		fin = append(fin, f)
	}
	return sums, fin, nil
}

// summaryBefore reports whether a sorts strictly before b by (request,
// host).
func summaryBefore(a, b HostActionSummary) bool {
	if a.HostAction.RequestUID != b.HostAction.RequestUID {
		return a.HostAction.RequestUID < b.HostAction.RequestUID
	}
	return a.HostID < b.HostID
}
