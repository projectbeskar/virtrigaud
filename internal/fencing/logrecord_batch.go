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
	"cmp"
	"encoding/hex"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// Generation batches (development builds only). A ceremony that moves the
// installation's authority generation for a batch of approved requests (a
// clock-floor reset batch) brackets its records with two records appended to
// every fencing Provider's log:
//
//   - generation_batch_open{g, cause, requests, lead}: signed at the log's
//     current generation, below g. From here until the close, the append
//     choke point (logAppend) refuses every record at or above g except the
//     batch's own: its generation advance (the open's cause, naming the
//     batch identifier GenerationBatchUID(g) as its cause request, never a
//     request of the batch), its clock-floor reset records (one per
//     carried-out request, in the host's Provider's log) and its close. A second open is
//     refused while one is open. The authority holds a Provider whose log
//     has an open batch at or below the authority's generation, and refuses
//     a grant key at or above an open batch's generation
//     (CheckGrantGeneration).
//   - generation_batch_close{g, cause, requests carried out}: signed at g
//     after the batch's generation advance, or, for a batch abandoned before
//     its advance, at the log's generation below g with no request. Only
//     after the close does the authority move its records, the Lease and the
//     grant key to g.
//
// A checkpoint carries an open batch forward (LogCheckpoint.OpenBatch), so a
// batch stays open after the records before the checkpoint expire.

// Generation batch record kinds. A clock-floor reset record is a ceremony
// record on the wire (EAL_RECORD_KIND_CEREMONY with a clock_floor_reset
// payload); it has a kind of its own here so that code reading ceremony
// records as restore records never mistakes it for one.
const (
	// LogRecordGenerationBatchOpen opens a generation batch.
	LogRecordGenerationBatchOpen LogRecordKind = "generation_batch_open"
	// LogRecordGenerationBatchClose closes a generation batch.
	LogRecordGenerationBatchClose LogRecordKind = "generation_batch_close"
	// LogRecordClockFloorReset resets one host's clock floor, inside a
	// generation batch.
	LogRecordClockFloorReset LogRecordKind = "clock_floor_reset"
)

// Bounds of the batch records.
const (
	// MaxBatchRequests bounds the requests of one generation batch.
	MaxBatchRequests = 256
	// maxCustodySourceLen bounds a reset record's custody source.
	maxCustodySourceLen = 512
	// resetNonceLen is the length of a RESET challenge nonce.
	resetNonceLen = 16
)

// batchCauses are the causes a generation batch may name.
var batchCauses = map[string]bool{CauseClockFloorReset: true}

// generationBatchUIDPrefix starts a generation batch identifier.
const generationBatchUIDPrefix = "generation-batch-"

// GenerationBatchUID is the identifier the generation advance of the batch
// of generation g names as its cause request. A host journals the cause
// request of every generation advance it accepts as executed (so that a
// ceremony record is never applied twice); naming the batch rather than one
// of its requests keeps that journal entry apart from the clock-floor reset
// of each request, which the host also journals. It is never a Kubernetes
// uid, so no request is ever mistaken for it.
func GenerationBatchUID(g uint64) string {
	return generationBatchUIDPrefix + strconv.FormatUint(g, 10)
}

// GenerationBatchOpen is the content of a generation_batch_open record.
type GenerationBatchOpen struct {
	// Generation is the generation the batch moves to.
	Generation uint64
	// Cause is the batch's ceremony action (a Cause constant).
	Cause string
	// RequestUIDs are the batch's approved requests, ascending.
	RequestUIDs []string
	// LeadRequestUID is the request whose issuer certification the batch
	// uses; one of RequestUIDs.
	LeadRequestUID string
}

// Equal reports whether b and o are the same batch.
func (b GenerationBatchOpen) Equal(o GenerationBatchOpen) bool {
	return b.Generation == o.Generation && b.Cause == o.Cause && b.LeadRequestUID == o.LeadRequestUID &&
		slices.Equal(b.RequestUIDs, o.RequestUIDs)
}

// Has reports whether the batch names request uid.
func (b GenerationBatchOpen) Has(uid string) bool {
	_, ok := slices.BinarySearch(b.RequestUIDs, uid)
	return ok
}

// clone returns a deep copy of b.
func (b GenerationBatchOpen) clone() *GenerationBatchOpen {
	c := b
	c.RequestUIDs = slices.Clone(b.RequestUIDs)
	return &c
}

// GenerationBatchClose is the content of a generation_batch_close record.
type GenerationBatchClose struct {
	// Generation and Cause are the open batch's.
	Generation uint64
	Cause      string
	// RequestUIDs are the requests the batch carried out, ascending.
	RequestUIDs []string
	// Abandoned reports a batch that ended before its generation advance.
	Abandoned bool
}

// ClockFloorReset is the content of a clock-floor reset record: one host's
// reset in a generation batch (the record's HostID and EnrolmentID name the
// host enrolment).
type ClockFloorReset struct {
	// ChallengeNonce is the host's RESET challenge nonce (hex, 16 bytes).
	ChallengeNonce string
	// PreconditionFloor is the host's clock floor as it reported it with
	// the challenge.
	PreconditionFloor time.Time
	// ResetFloor is the new clock floor, below PreconditionFloor.
	ResetFloor time.Time
	// GenerationFloor is the highest generation known when the batch
	// opened; the record's generation is GenerationFloor + 1.
	GenerationFloor uint64
	// CustodySource names the authenticated time sources of ResetFloor.
	CustodySource string
	// CustodySourceKeyDigests are the SHA-256 digests (hex) of those
	// sources' public keys, one each, in the order CustodySource names
	// them. A record this build appends carries them; one read from a log
	// written before may not.
	CustodySourceKeyDigests []string
	// IssuerCertDigest is the SHA-256 digest (hex) of the batch
	// generation's issuer certificate.
	IssuerCertDigest string
	// Request is the approved request (uid, spec digest, approver list).
	Request ConsumedRequest
}

// checkRequestUIDs refuses request uids that are not distinct, non-empty
// and ascending, or more than MaxBatchRequests.
func checkRequestUIDs(what string, uids []string) error {
	if len(uids) > MaxBatchRequests {
		return fmt.Errorf("%w: a %s names too many requests", errRecordInvalid, what)
	}
	for i, u := range uids {
		if u == "" || len(u) > maxRequestUIDLen || (i > 0 && uids[i-1] >= u) {
			return fmt.Errorf("%w: a %s's requests are not distinct request uids in order", errRecordInvalid, what)
		}
	}
	return nil
}

// checkBatchOpen refuses a batch open record at record generation recGen
// without a usable generation above recGen, a known cause, at least one
// request, or a lead among its requests.
func checkBatchOpen(b GenerationBatchOpen, recGen uint64) error {
	if !validGeneration(b.Generation) || (b.Generation <= recGen && !mutationOff(guardBatchOpenAbove)) {
		return fmt.Errorf("%w: a generation batch to generation %d opened at generation %d", errRecordInvalid, b.Generation, recGen)
	}
	if !batchCauses[b.Cause] {
		return fmt.Errorf("%w: a generation batch with an unknown cause", errRecordInvalid)
	}
	if len(b.RequestUIDs) == 0 {
		return fmt.Errorf("%w: a generation batch names no request", errRecordInvalid)
	}
	if err := checkRequestUIDs("generation batch", b.RequestUIDs); err != nil {
		return err
	}
	if !b.Has(b.LeadRequestUID) {
		return fmt.Errorf("%w: a generation batch's lead request is not one of its requests", errRecordInvalid)
	}
	return nil
}

// checkBatchClose refuses a batch close record at record generation recGen
// without a usable generation, a known cause, requests in order, or, for an
// abandoned batch, with requests or at the batch's generation; a close that
// is not abandoned is signed at the batch's generation.
func checkBatchClose(c GenerationBatchClose, recGen uint64) error {
	if !validGeneration(c.Generation) || !batchCauses[c.Cause] {
		return fmt.Errorf("%w: a generation batch close without a usable generation or a known cause", errRecordInvalid)
	}
	if err := checkRequestUIDs("generation batch close", c.RequestUIDs); err != nil {
		return err
	}
	switch {
	case c.Abandoned && (len(c.RequestUIDs) != 0 || recGen >= c.Generation):
		return fmt.Errorf("%w: an abandoned generation batch names requests, or is closed at its generation", errRecordInvalid)
	case !c.Abandoned && recGen != c.Generation:
		return fmt.Errorf("%w: a generation batch closed at generation %d, not its generation %d", errRecordInvalid, recGen,
			c.Generation)
	}
	return nil
}

// checkReset refuses a reset record of rec that does not name a host
// enrolment, a 16-byte challenge nonce, both floors with the reset floor
// below the precondition floor, a generation floor one below the record's
// generation, a custody source, an issuer certificate digest, and a valid
// approved request.
func checkReset(rec LogRecord) error {
	r := rec.Reset
	if r == nil {
		return fmt.Errorf("%w: a clock-floor reset record has no content", errRecordInvalid)
	}
	if rec.HostID == "" || len(rec.HostID) > maxHostNameLen {
		return fmt.Errorf("%w: a clock-floor reset names no host", errRecordInvalid)
	}
	if b, err := decodeHexID("enrolment id", rec.EnrolmentID); err != nil || len(b) != recordIDLen {
		return fmt.Errorf("%w: a clock-floor reset names no enrolment", errRecordInvalid)
	}
	if b, err := hex.DecodeString(r.ChallengeNonce); err != nil || len(b) != resetNonceLen {
		return fmt.Errorf("%w: a clock-floor reset's challenge nonce is not 16 bytes of hex", errRecordInvalid)
	}
	if r.PreconditionFloor.IsZero() || r.ResetFloor.IsZero() ||
		(!r.ResetFloor.Before(r.PreconditionFloor) && !mutationOff(guardResetFloorBelow)) {
		return fmt.Errorf("%w: a clock-floor reset whose reset floor is not below its precondition floor", errRecordInvalid)
	}
	if r.GenerationFloor+1 != rec.Generation && !mutationOff(guardResetGenerationFloor) {
		return fmt.Errorf("%w: a clock-floor reset at generation %d with generation floor %d", errRecordInvalid, rec.Generation,
			r.GenerationFloor)
	}
	if r.CustodySource == "" || len(r.CustodySource) > maxCustodySourceLen || strings.ToLower(r.CustodySource) != r.CustodySource {
		return fmt.Errorf("%w: a clock-floor reset names no custody source", errRecordInvalid)
	}
	if _, err := decodeDigest("issuer certificate digest", r.IssuerCertDigest); err != nil {
		return err
	}
	if _, err := custodyKeyDigests(r); err != nil {
		return err
	}
	return checkConsumed(r.Request)
}

// custodyKeyDigests decodes r's custody source key digests: none, or one
// distinct SHA-256 digest per custody source name.
func custodyKeyDigests(r *ClockFloorReset) ([][]byte, error) {
	if len(r.CustodySourceKeyDigests) == 0 {
		return nil, nil
	}
	if len(r.CustodySourceKeyDigests) != strings.Count(r.CustodySource, ",")+1 {
		return nil, fmt.Errorf("%w: a clock-floor reset without one key digest per custody source", errRecordInvalid)
	}
	out := make([][]byte, 0, len(r.CustodySourceKeyDigests))
	for i, k := range r.CustodySourceKeyDigests {
		d, err := decodeDigest("custody source key digest", k)
		if err != nil {
			return nil, err
		}
		if slices.Contains(r.CustodySourceKeyDigests[:i], k) {
			return nil, fmt.Errorf("%w: a clock-floor reset names one custody source key twice", errRecordInvalid)
		}
		out = append(out, d)
	}
	return out, nil
}

// batchOpenMessage converts a batch open record's payload.
func batchOpenMessage(b GenerationBatchOpen, recGen uint64) (*providerv1.GenerationBatchOpen, error) {
	if err := checkBatchOpen(b, recGen); err != nil {
		return nil, err
	}
	return &providerv1.GenerationBatchOpen{Generation: b.Generation, Cause: b.Cause, RequestUids: slices.Clone(b.RequestUIDs),
		LeadRequestUid: b.LeadRequestUID}, nil
}

// batchOpenOf converts a decoded batch open payload of a record at recGen.
func batchOpenOf(m *providerv1.GenerationBatchOpen, recGen uint64) (*GenerationBatchOpen, error) {
	b := &GenerationBatchOpen{Generation: m.GetGeneration(), Cause: m.GetCause(), RequestUIDs: slices.Clone(m.GetRequestUids()),
		LeadRequestUID: m.GetLeadRequestUid()}
	if err := checkBatchOpen(*b, recGen); err != nil {
		return nil, err
	}
	return b, nil
}

// batchCloseMessage converts a batch close record's payload.
func batchCloseMessage(c GenerationBatchClose, recGen uint64) (*providerv1.GenerationBatchClose, error) {
	if err := checkBatchClose(c, recGen); err != nil {
		return nil, err
	}
	return &providerv1.GenerationBatchClose{Generation: c.Generation, Cause: c.Cause, RequestUids: slices.Clone(c.RequestUIDs),
		Abandoned: c.Abandoned}, nil
}

// batchCloseOf converts a decoded batch close payload of a record at recGen.
func batchCloseOf(m *providerv1.GenerationBatchClose, recGen uint64) (*GenerationBatchClose, error) {
	c := &GenerationBatchClose{Generation: m.GetGeneration(), Cause: m.GetCause(), RequestUIDs: slices.Clone(m.GetRequestUids()),
		Abandoned: m.GetAbandoned()}
	if err := checkBatchClose(*c, recGen); err != nil {
		return nil, err
	}
	return c, nil
}

// setReset puts rec's reset into m (payload and request fields).
func setReset(m *providerv1.EALRecord, rec LogRecord) error {
	if err := checkReset(rec); err != nil {
		return err
	}
	r := rec.Reset
	nonce, err := hex.DecodeString(r.ChallengeNonce)
	if err != nil {
		return fmt.Errorf("%w: the challenge nonce is not hex", errRecordInvalid)
	}
	d, err := decodeDigest("issuer certificate digest", r.IssuerCertDigest)
	if err != nil {
		return err
	}
	if err := setConsumed(m, r.Request); err != nil {
		return err
	}
	keys, err := custodyKeyDigests(r)
	if err != nil {
		return err
	}
	m.Payload = &providerv1.EALRecord_ClockFloorReset{ClockFloorReset: &providerv1.ClockFloorReset{
		ChallengeNonce: nonce, PreconditionFloor: timestamppb.New(r.PreconditionFloor), ResetFloor: timestamppb.New(r.ResetFloor),
		GenerationFloor: r.GenerationFloor, CustodySource: r.CustodySource, IssuerCertDigest: d, CustodySourceKeyDigests: keys,
	}}
	return nil
}

// resetOf reads the reset a decoded record carries into rec.
func resetOf(m *providerv1.EALRecord, rec *LogRecord) error {
	p := m.GetClockFloorReset()
	if p.GetPreconditionFloor().CheckValid() != nil || p.GetResetFloor().CheckValid() != nil {
		return fmt.Errorf("%w: a clock-floor reset without valid floors", errRecordInvalid)
	}
	c, err := consumedOf(m)
	if err != nil {
		return err
	}
	rec.Reset = &ClockFloorReset{
		ChallengeNonce: hex.EncodeToString(p.GetChallengeNonce()), PreconditionFloor: p.GetPreconditionFloor().AsTime(),
		ResetFloor: p.GetResetFloor().AsTime(), GenerationFloor: p.GetGenerationFloor(), CustodySource: p.GetCustodySource(),
		IssuerCertDigest: hex.EncodeToString(p.GetIssuerCertDigest()), Request: *c,
	}
	for _, k := range p.GetCustodySourceKeyDigests() {
		rec.Reset.CustodySourceKeyDigests = append(rec.Reset.CustodySourceKeyDigests, hex.EncodeToString(k))
	}
	return checkReset(*rec)
}

// openBatchOf is the generation batch recs (a log read from its newest
// checkpoint on) leave open: the newest open record (or the checkpoint's
// open batch) that no close of the same generation follows; nil when none.
func openBatchOf(recs []LogRecord) *GenerationBatchOpen {
	var open *GenerationBatchOpen
	for _, r := range recs {
		switch {
		case r.Kind == LogRecordCheckpoint && r.Checkpoint != nil:
			if r.Checkpoint.OpenBatch != nil && !mutationOff(guardBatchCarried) {
				open = r.Checkpoint.OpenBatch.clone()
			}
		case r.Kind == LogRecordGenerationBatchOpen && r.BatchOpen != nil:
			open = r.BatchOpen.clone()
		case r.Kind == LogRecordGenerationBatchClose && r.BatchClose != nil:
			if open != nil && open.Generation == r.BatchClose.Generation {
				open = nil
			}
		}
	}
	return open
}

// errBatchRefused reports an append the open generation batch refuses. It
// wraps ErrLogUnavailable: an ordinary writer treats it as a log that cannot
// take the record now; the record lands once the batch is closed and the
// authority runs at the batch's generation.
var errBatchRefused = fmt.Errorf("%w: a generation batch is open", ErrLogUnavailable)

// checkAppendBatch refuses rec unless the generation batch recs leave open
// (if any) allows it:
//
//   - an open record only while no batch is open;
//   - a close record only of the open batch: at its generation after its
//     generation advance, naming requests of the batch, each with a reset
//     record after the open record; or abandoned, below its generation,
//     when nothing was written at it;
//   - while a batch is open, at or above its generation only its own
//     generation advance (its cause, naming GenerationBatchUID of its
//     generation) and reset records of its requests at its generation;
//   - a reset record only inside an open batch of cause clock_floor_reset.
func checkAppendBatch(recs []LogRecord, rec LogRecord) error {
	open := openBatchOf(recs)
	switch rec.Kind {
	case LogRecordGenerationBatchOpen:
		if open != nil && !mutationOff(guardBatchOneOpen) {
			return fmt.Errorf("%w: generation batch %d is open; a second one is not opened", errBatchRefused, open.Generation)
		}
		return nil
	case LogRecordGenerationBatchClose:
		return checkCloseAppend(recs, open, rec)
	case LogRecordClockFloorReset:
		if open == nil || open.Cause != CauseClockFloorReset {
			return fmt.Errorf("%w: a clock-floor reset record outside a clock-floor reset batch", errBatchRefused)
		}
	}
	if open == nil || rec.Generation < open.Generation {
		return nil
	}
	if mutationOff(guardBatchBlocksMinting) {
		return nil
	}
	switch {
	case rec.Kind == LogRecordGenerationAdvance && rec.Advance != nil:
		if rec.Advance.Generation == open.Generation && rec.Advance.Cause == open.Cause &&
			(rec.Advance.CauseRequestUID == GenerationBatchUID(open.Generation) || mutationOff(guardBatchAdvanceIsBatch)) {
			return nil
		}
	case rec.Kind == LogRecordClockFloorReset && rec.Reset != nil:
		if rec.Generation == open.Generation && (open.Has(rec.Reset.Request.RequestUID) || mutationOff(guardBatchResetMember)) {
			return nil
		}
	}
	return fmt.Errorf("%w: a %s record at generation %d while generation batch %d is open", errBatchRefused, rec.Kind,
		rec.Generation, open.Generation)
}

// checkCloseAppend checks a close record against the batch open.
func checkCloseAppend(recs []LogRecord, open *GenerationBatchOpen, rec LogRecord) error {
	c := rec.BatchClose
	if c == nil {
		return fmt.Errorf("%w: a generation batch close without content", errRecordInvalid)
	}
	if open == nil || open.Generation != c.Generation || open.Cause != c.Cause {
		if mutationOff(guardBatchCloseMatches) {
			return nil
		}
		return fmt.Errorf("%w: a close of generation batch %d, which is not open", errBatchRefused, c.Generation)
	}
	reached := false
	reset, consumed := map[string]bool{}, map[string]bool{}
	seenOpen := false
	for _, r := range recs {
		switch {
		case r.Kind == LogRecordGenerationBatchOpen && r.BatchOpen != nil && r.BatchOpen.Equal(*open):
			seenOpen = true
		case r.Kind == LogRecordCheckpoint && r.Checkpoint != nil:
			seenOpen = seenOpen || (r.Checkpoint.OpenBatch != nil && r.Checkpoint.OpenBatch.Equal(*open))
			for _, u := range r.Checkpoint.ConsumedRequests {
				consumed[u] = true
			}
		case r.Kind == LogRecordRequestConsumed && r.Consumed != nil:
			consumed[r.Consumed.RequestUID] = true
		case seenOpen && r.Kind == LogRecordClockFloorReset && r.Reset != nil:
			reset[r.Reset.Request.RequestUID] = true
		}
		if r.Generation >= open.Generation {
			reached = true
		}
	}
	if mutationOff(guardBatchCloseMatches) {
		return nil
	}
	if c.Abandoned {
		if reached {
			return fmt.Errorf("%w: generation batch %d reached its generation; it is closed, not abandoned", errBatchRefused,
				open.Generation)
		}
		return nil
	}
	if !reached {
		return fmt.Errorf("%w: generation batch %d is closed before its generation advance", errBatchRefused, open.Generation)
	}
	// A request is consumed in the logs of the Providers it covers, and its
	// reset record lies in its host's Provider's log: a log that consumed
	// it closes the batch naming it only after that record.
	for _, u := range c.RequestUIDs {
		if !open.Has(u) || (open.Cause == CauseClockFloorReset && consumed[u] && !reset[u]) {
			return fmt.Errorf("%w: generation batch %d's close names request %s, which it did not carry out", errBatchRefused,
				open.Generation, u)
		}
	}
	return nil
}

// maxFinishedBatches bounds the finished batches one checkpoint carries
// (each is a human-approved ceremony).
const maxFinishedBatches = 1 << 12

// checkFinishedBatch refuses a finished batch whose open and close are not
// a valid open and a valid close of the same generation and cause, whose
// close names a request the open does not, or whose abandoned close names
// any.
func checkFinishedBatch(f FinishedBatch) error {
	if err := checkBatchOpen(f.Open, 0); err != nil {
		return err
	}
	c := f.Close
	if c.Generation != f.Open.Generation || c.Cause != f.Open.Cause {
		return fmt.Errorf("%w: a finished generation batch whose close is of another batch", errRecordInvalid)
	}
	recGen := c.Generation
	if c.Abandoned {
		recGen = c.Generation - 1
	}
	if err := checkBatchClose(c, recGen); err != nil {
		return err
	}
	for _, u := range c.RequestUIDs {
		if !f.Open.Has(u) {
			return fmt.Errorf("%w: a finished generation batch closes a request it did not open", errRecordInvalid)
		}
	}
	return nil
}

// finishedBatchMessages converts a checkpoint's finished batches, which
// must be valid and in strictly ascending generation order.
func finishedBatchMessages(fs []FinishedBatch) ([]*providerv1.EALFinishedBatch, error) {
	if len(fs) > maxFinishedBatches {
		return nil, fmt.Errorf("%w: a checkpoint carries too many finished generation batches", errRecordInvalid)
	}
	var out []*providerv1.EALFinishedBatch
	for i, f := range fs {
		if err := checkFinishedBatch(f); err != nil {
			return nil, err
		}
		if i > 0 && fs[i-1].Open.Generation >= f.Open.Generation {
			return nil, fmt.Errorf("%w: a checkpoint's finished generation batches are not in generation order", errRecordInvalid)
		}
		out = append(out, &providerv1.EALFinishedBatch{
			Open: &providerv1.GenerationBatchOpen{Generation: f.Open.Generation, Cause: f.Open.Cause,
				RequestUids: slices.Clone(f.Open.RequestUIDs), LeadRequestUid: f.Open.LeadRequestUID},
			Close: &providerv1.GenerationBatchClose{Generation: f.Close.Generation, Cause: f.Close.Cause,
				RequestUids: slices.Clone(f.Close.RequestUIDs), Abandoned: f.Close.Abandoned},
		})
	}
	return out, nil
}

// finishedBatchesOf converts a decoded checkpoint's finished batches.
func finishedBatchesOf(ms []*providerv1.EALFinishedBatch) ([]FinishedBatch, error) {
	if len(ms) > maxFinishedBatches {
		return nil, fmt.Errorf("%w: a checkpoint carries too many finished generation batches", errRecordInvalid)
	}
	var out []FinishedBatch
	for i, m := range ms {
		o, c := m.GetOpen(), m.GetClose()
		if o == nil || c == nil {
			return nil, fmt.Errorf("%w: a finished generation batch without its open or its close", errRecordInvalid)
		}
		f := FinishedBatch{
			Open: GenerationBatchOpen{Generation: o.GetGeneration(), Cause: o.GetCause(), RequestUIDs: slices.Clone(o.GetRequestUids()),
				LeadRequestUID: o.GetLeadRequestUid()},
			Close: GenerationBatchClose{Generation: c.GetGeneration(), Cause: c.GetCause(), RequestUIDs: slices.Clone(c.GetRequestUids()),
				Abandoned: c.GetAbandoned()},
		}
		if err := checkFinishedBatch(f); err != nil {
			return nil, err
		}
		if i > 0 && out[i-1].Open.Generation >= f.Open.Generation {
			return nil, fmt.Errorf("%w: a checkpoint's finished generation batches are not in generation order", errRecordInvalid)
		}
		out = append(out, f)
	}
	return out, nil
}

// finishedBatchesIn are the generation batches recs (a log read from a
// checkpoint on) record as closed: those an older checkpoint carries, and
// each open record (or checkpoint's open batch) that a close record of the
// same generation follows; ascending by generation.
func finishedBatchesIn(recs []LogRecord) []FinishedBatch {
	byGen := map[uint64]FinishedBatch{}
	opens := map[uint64]GenerationBatchOpen{}
	for _, r := range recs {
		switch {
		case r.Kind == LogRecordCheckpoint && r.Checkpoint != nil:
			if !mutationOff(guardBatchFinishedCarried) {
				for _, f := range r.Checkpoint.FinishedBatches {
					byGen[f.Open.Generation] = FinishedBatch{Open: *f.Open.clone(), Close: cloneBatchClose(f.Close)}
				}
			}
			if ob := r.Checkpoint.OpenBatch; ob != nil {
				opens[ob.Generation] = *ob.clone()
			}
		case r.Kind == LogRecordGenerationBatchOpen && r.BatchOpen != nil:
			opens[r.BatchOpen.Generation] = *r.BatchOpen.clone()
		case r.Kind == LogRecordGenerationBatchClose && r.BatchClose != nil:
			if o, ok := opens[r.BatchClose.Generation]; ok {
				byGen[o.Generation] = FinishedBatch{Open: o, Close: cloneBatchClose(*r.BatchClose)}
			}
		}
	}
	out := make([]FinishedBatch, 0, len(byGen))
	for _, f := range byGen {
		out = append(out, f)
	}
	slices.SortFunc(out, func(a, b FinishedBatch) int { return cmp.Compare(a.Open.Generation, b.Open.Generation) })
	return out
}

// cloneBatchClose returns a deep copy of c.
func cloneBatchClose(c GenerationBatchClose) GenerationBatchClose {
	c.RequestUIDs = slices.Clone(c.RequestUIDs)
	return c
}
