//go:build virtrigaud_dev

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

package server

import (
	"context"
	"encoding/hex"
	"sync"
	"time"

	"github.com/go-logr/logr"

	pb "github.com/projectbeskar/virtrigaud/internal/agent/hostsup/hostsuppb"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/role"
	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
)

// Audit settings.
const (
	// DefaultSummaryEvery is how often the summary record is written.
	DefaultSummaryEvery = 60 * time.Second
	// auditKey marks every audit line.
	auditKey = "audit"
	// msgRequest and msgSummary are the log messages.
	msgRequest = "host helper request"
	msgSummary = "host helper summary"
)

// auditBudget bounds the individual records of requests that change no
// state (and of refusals before the verb is known), well below the unit's
// journald rate limit: a flood of cheap or malformed requests is then
// counted in the summary instead of making journald drop lines, so the
// records of state-changing requests, which bypass the budget, always
// reach the journal.
var auditBudget = role.Rate{PerSec: 100, Burst: 200}

// peerRefusalBudget is a budget of its own for refusals of the peer before
// its request is decoded (unreadable peer, uid, label): a flood of other
// requests cannot reduce failed impersonation attempts to a count.
var peerRefusalBudget = role.Rate{PerSec: 20, Burst: 40}

// messageIDs are the journal MESSAGE_ID of each verb's records.
var messageIDs = map[role.Verb]string{
	role.VerbNone:            "d63f98826da145da9df12a9a72597ef4",
	role.VerbIdentify:        "b90ed3ecc15b4d468ea7d8e183e486a8",
	role.VerbEnsureScope:     "caabd11410e44f21869e29d6358a4517",
	role.VerbScopeStatus:     "a4d130a5349347e99701c565985c6f87",
	role.VerbCreateLeaf:      "7fdf78f7d4f4405181485d9cedf7410e",
	role.VerbKillLeaf:        "9e0647fc715c444e866e738c9857b68f",
	role.VerbKillHelpers:     "efced98441e442dd8baff406931df19d",
	role.VerbRemoveLeaf:      "d604bdcd206247e482d47f537bdd8b21",
	role.VerbSpawn:           "af4bedcb2a04420a89e475a72e0e5cce",
	role.VerbScanVMM:         "6700f9b527574db1aa7727d1d420b644",
	role.VerbReserveSlot:     "1b725d63dbba4a12b14da12d977800a6",
	role.VerbWait:            "600a3949ea844d639ca93fdc38463e51",
	role.VerbSetProjectQuota: "74d3b2ee85bf4edabe50337484b26354",
	role.VerbClearQuota:      "686878cf632c480cb0faceaa7b84772e",
	role.VerbRelabel:         "007e8329d7d34eb28bf2ba76fbfb1392",
}

// summaryMessageID is the MESSAGE_ID of the summary record.
const summaryMessageID = "822e149a123d4ce0951d309f1fa8f991"

// Record is the audit record of one request.
type Record struct {
	// RequestID and OpID are the request's ids (empty before decoding).
	RequestID, OpID []byte
	// PeerUID, PeerPID, StartTime, CgroupID and CgroupPath identify the
	// peer process; Label is its security label; Method how its unit was
	// read.
	PeerUID    uint32
	PeerPID    int32
	StartTime  uint64
	CgroupID   uint64
	CgroupPath string
	Label      string
	Method     string
	// Verb is the request's verb (VerbNone before decoding).
	Verb role.Verb
	// Target is the closed target of the verb ("" when it has none).
	Target string
	// Status and Reason are the response's.
	Status pb.Status
	Reason string
	// Duration is how long the request took.
	Duration time.Duration
	// Dispatched says the request reached its verb's handler (it passed
	// the peer, decode, role, lane and rate checks).
	Dispatched bool
}

// Auditor writes the audit records of a helper and keeps the counters of
// its summary.
type Auditor struct {
	log  logr.Logger
	role role.Role
	now  func() time.Time

	mu          sync.Mutex
	budget      *bucket
	peerBudget  *bucket
	served      map[string]uint64
	refused     map[string]uint64
	rateLimited map[string]uint64
	suppressed  uint64
	since       time.Time
}

// NewAuditor returns an auditor for role r.
func NewAuditor(log logr.Logger, r role.Role, now func() time.Time) *Auditor {
	t := now()
	a := &Auditor{log: log, role: r, now: now, budget: newBucket(auditBudget, t), peerBudget: newBucket(peerRefusalBudget, t), since: t}
	a.reset()
	return a
}

// reset clears the counters (mu held, or before use).
func (a *Auditor) reset() {
	a.served, a.refused, a.rateLimited, a.suppressed = map[string]uint64{}, map[string]uint64{}, map[string]uint64{}, 0
}

// Record counts a response and writes its record: always for a
// state-changing verb that reached its handler, otherwise within the audit
// budget (beyond it the record is counted as suppressed in the summary).
// A refusal before the handler changed nothing, so it shares the budget.
func (a *Auditor) Record(r Record) {
	a.mu.Lock()
	if r.Status == pb.Status_OK {
		a.served[r.Verb.String()]++
	} else {
		a.refused[r.Verb.String()+"/"+r.Status.String()]++
	}
	always := r.Dispatched && role.StateChanging(r.Verb) && !guard.Off(guard.HelperAuditStateChanging)
	b := a.budget
	if r.Verb == role.VerbNone && r.Status == pb.Status_PEER_REFUSED {
		b = a.peerBudget
	}
	write := always || b.take(a.now())
	if !write {
		a.suppressed++
	}
	a.mu.Unlock()
	if !write {
		return
	}
	a.log.Info(msgRequest, auditKey, true, "message_id", messageIDs[r.Verb], "role", a.role.String(),
		"request_id", hex.EncodeToString(r.RequestID), "op_id", hex.EncodeToString(r.OpID),
		"peer_uid", r.PeerUID, "peer_pid", r.PeerPID, "peer_start_time", r.StartTime,
		"peer_cgroup_id", r.CgroupID, "peer_cgroup", r.CgroupPath, "peer_label", r.Label, "peer_method", r.Method,
		"verb", r.Verb.String(), "state_changing", role.StateChanging(r.Verb), "target", r.Target,
		"status", r.Status.String(), "reason", r.Reason, "duration_ms", r.Duration.Milliseconds())
}

// RateLimited counts a request refused by its rate limit; it gets no record
// of its own.
func (a *Auditor) RateLimited(v role.Verb) {
	a.mu.Lock()
	a.rateLimited[v.String()]++
	a.mu.Unlock()
}

// Summary writes the summary record of the period since the last one and
// starts a new period.
func (a *Auditor) Summary() {
	a.mu.Lock()
	now := a.now()
	served, refused, limited, suppressed, since := a.served, a.refused, a.rateLimited, a.suppressed, a.since
	a.reset()
	a.since = now
	a.mu.Unlock()
	a.log.Info(msgSummary, auditKey, true, "message_id", summaryMessageID, "role", a.role.String(),
		"period_s", int64(now.Sub(since).Seconds()), "served", served, "refused", refused,
		"rate_limited", limited, "suppressed", suppressed)
}

// Run writes a summary every period until ctx ends, and a last one then.
func (a *Auditor) Run(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			a.Summary()
			return
		case <-t.C:
			a.Summary()
		}
	}
}
