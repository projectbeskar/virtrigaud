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

package custody

import (
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"time"

	"github.com/projectbeskar/virtrigaud/internal/operation"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// The sidecar signs relative to generations the manager declares, never to
// the highest generation it holds: holding a generation's issuer (written
// into the custody by the ceremony principal, certified or not) changes
// nothing until the manager declares it. The manager declares
//
//   - the record generation: every authority log record is signed at it;
//   - optionally a next generation, above it and held: only a restore
//     ceremony's own records (restore records, the checkpoint that follows
//     one, generation advances to it) are signed at it;
//   - the grant generation: grant keys are certified only under it.
//
// Within one sidecar process the record and grant generations never go
// down. A sidecar that starts holds no declaration and signs nothing until
// the manager declares (the manager declares again when told so).

// DeclareRequest declares the generations the sidecar signs at.
type DeclareRequest struct {
	// Records is the record generation.
	Records uint64 `json:"records"`
	// Next is the prepared next generation (0: none).
	Next uint64 `json:"next"`
	// Grants is the grant generation.
	Grants uint64 `json:"grants"`
}

// declaration is what the manager declared (set false: nothing yet).
type declaration struct {
	set     bool
	records uint64
	next    uint64
	grants  uint64
}

// errNotDeclared is the refusal reason while nothing is declared; the
// manager's signer declares again when it reads it.
const errNotDeclared = "no generation is declared"

// declared returns the current declaration.
func (s *Server) declared() declaration {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.decl
}

// declare sets the generations the sidecar signs at: each held, the next
// one above the record generation, and neither the record nor the grant
// generation below what was declared before.
func (s *Server) declare(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		refuse(w, http.StatusMethodNotAllowed, "POST only")
		return
	}
	var req DeclareRequest
	dec := json.NewDecoder(io.LimitReader(r.Body, maxRequestBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil || dec.More() {
		refuse(w, http.StatusBadRequest, "the request is not a declaration")
		return
	}
	gens := s.currentBackend().Generations()
	held := func(g uint64) bool { return slices.Contains(gens, g) }
	if !held(req.Records) || !held(req.Grants) || (req.Next != 0 && (!held(req.Next) || req.Next <= req.Records)) {
		refuse(w, http.StatusConflict, "a declared generation is not held, or the next one is not above the record generation")
		return
	}
	s.mu.Lock()
	cur := s.decl
	if cur.set && (req.Records < cur.records || req.Grants < cur.grants) && !mutationOff(guardDeclareMonotone) {
		s.mu.Unlock()
		refuse(w, http.StatusConflict, "a declared generation may not go down")
		return
	}
	s.decl = declaration{set: true, records: req.Records, next: req.Next, grants: req.Grants}
	s.mu.Unlock()
	s.cfg.Logger.Info("Generations declared", "kind", "declare", "records", req.Records, "next", req.Next, "grants", req.Grants)
	reply(w, req)
}

// recordAllowed reports whether a record of generation g, framed by input,
// may be signed under declaration d: any record at the record generation;
// at the declared next generation only a restore record of it, the
// checkpoint at sequence 2 of its incarnation, a generation advance to it,
// and a generation batch's clock-floor reset records and close (not an
// abandoned close, which is signed below the batch's generation).
func recordAllowed(d declaration, g uint64, input []byte) bool {
	switch {
	case !d.set:
		return false
	case g == d.records:
		return true
	case d.next == 0 || g != d.next:
		return false
	}
	if mutationOff(guardRecordNextOnlyCeremony) {
		return true
	}
	rec, err := operation.AuthorityRecordOfInput(input)
	if err != nil {
		return false
	}
	switch rec.GetKind() {
	case providerv1.EALRecordKind_EAL_RECORD_KIND_CEREMONY:
		if rec.GetClockFloorReset() != nil {
			// A clock-floor reset of a generation batch: after the batch's
			// generation advance, inside the current incarnation.
			return rec.GetIncarnation() < g && rec.GetSeq() > 1
		}
		return rec.GetIncarnation() == g && rec.GetSeq() == 1
	case providerv1.EALRecordKind_EAL_RECORD_KIND_GENERATION_BATCH_CLOSE:
		c := rec.GetGenerationBatchClose()
		return c.GetGeneration() == g && !c.GetAbandoned()
	case providerv1.EALRecordKind_EAL_RECORD_KIND_CHECKPOINT:
		return rec.GetIncarnation() == g && rec.GetSeq() == 2
	case providerv1.EALRecordKind_EAL_RECORD_KIND_GENERATION_ADVANCE:
		return rec.GetGenerationAdvance().GetGeneration() == g
	}
	return false
}

// Rate limit of reloads (each reads the custody directory).
const (
	// reloadBurst is the number of reloads allowed at once.
	reloadBurst = 3
	// reloadRefill is the interval at which one more is allowed.
	reloadRefill = 10 * time.Second
)

// allowReload takes one reload token.
func (s *Server) allowReload() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if s.reloadLast.IsZero() {
		s.reloadTokens, s.reloadLast = reloadBurst, now
	}
	if elapsed := now.Sub(s.reloadLast); elapsed > 0 {
		s.reloadTokens = min(reloadBurst, s.reloadTokens+float64(elapsed)/float64(reloadRefill))
	}
	s.reloadLast = now
	if s.reloadTokens < 1 && !mutationOff(guardReloadRateLimit) {
		return false
	}
	s.reloadTokens--
	return true
}
