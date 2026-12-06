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

// Package check holds what a storage power-loss replay records and decides:
// the workload record (the operations, their marks and the content they
// must leave), the observation of one crash state (what the restarted agent
// reports and what its pool holds), the classification of that observation
// (PASS, FAIL or SILENT_WRONG) and the machine-readable result.
//
// It is pure Go and links nothing of the agent, so that its rules are unit
// tested on any CI runner.
package check

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
)

// RecordVersion is the version of the workload record this package writes
// and reads.
const RecordVersion = 1

// Operation kinds of a workload.
const (
	// OpRegister registers the pool (root, through the admin socket).
	OpRegister = "register"
	// OpCreate creates a VM: cache publish (or hit) and disk create.
	OpCreate = "create"
	// OpGrow grows a VM's root disk offline (a Reconfigure).
	OpGrow = "grow"
	// OpDelete deletes a VM and its binding (fenced Delete).
	OpDelete = "delete"
)

// Mark kinds: a mark's text is "<number>.<kind>:<argument>", the number
// counting marks from 0 so that every text is unique, with no white space
// (dm-log-writes takes a mark as one message word). The start and end marks
// are the plain texts MarkStart and MarkEnd.
const (
	// MarkStart is the first mark: everything before it is the durable base.
	MarkStart = "start"
	// MarkEnd is the last mark.
	MarkEnd = "end"
	// MarkSubmit: the operation is about to be sent.
	MarkSubmit = "submit"
	// MarkAccepted: the agent answered the operation with a task reference
	// (its record is durable).
	MarkAccepted = "accepted"
	// MarkAck: the agent reported the operation SUCCEEDED (acknowledged).
	MarkAck = "ack"
	// MarkJournal: a crash point of the agent's journal (the argument names
	// the point and the commit count).
	MarkJournal = "journal"
	// MarkLedger: the store position recorded for the operation (Op.Ledger)
	// was read; written after the agent answered, so that a crash state
	// only uses a position the agent had signed before the crash.
	MarkLedger = "ledger"
)

// Position is a store position as the harness reports it.
type Position struct {
	// StoreID is the store identifier in hexadecimal.
	StoreID string `json:"storeId"`
	// Seq is the number of chained commits.
	Seq uint64 `json:"seq"`
	// Head is the chain head in hexadecimal.
	Head string `json:"head"`
}

// Image is the workload's image: deterministic bytes of a seed.
type Image struct {
	// Seed seeds the image bytes (GoldenImage).
	Seed uint64 `json:"seed"`
	// Size is the image size in bytes.
	Size int64 `json:"size"`
	// Digest is the image's SHA-256 in hexadecimal.
	Digest string `json:"digest"`
	// URL is where the workload served it (a loopback address); the
	// checker serves it there again for a create it delivers again.
	URL string `json:"url,omitempty"`
}

// Op is one operation of the workload.
type Op struct {
	// Name names the operation in marks and results.
	Name string `json:"name"`
	// Kind is an Op* constant.
	Kind string `json:"kind"`
	// VM is the VM uid (not for a registration).
	VM string `json:"vm,omitempty"`
	// Binding is the binding id in hexadecimal.
	Binding string `json:"binding,omitempty"`
	// OpID is the operation id in hexadecimal.
	OpID string `json:"opId,omitempty"`
	// Task is the agent's task reference.
	Task string `json:"task,omitempty"`
	// RootSize is a create's root disk size in bytes.
	RootSize int64 `json:"rootSize,omitempty"`
	// Target is a grow's target size in bytes.
	Target int64 `json:"target,omitempty"`
	// SeedSHA256 is the SHA-256 of a create's seed image, read from the
	// pool once the create was acknowledged.
	SeedSHA256 string `json:"seedSha256,omitempty"`
	// Ledger is the store position the agent signed once the operation was
	// acknowledged: a later store may not be behind it.
	Ledger *Position `json:"ledger,omitempty"`
	// Request is the exact request message the operation's grant
	// authorised, Salt its intent digest salt and EpochHolder the epoch
	// holder it was minted under: what the checker needs to deliver the
	// same attempt again (a Create or Reconfigure keeps no request across a
	// restart). Test data only; it holds no secret.
	Request     []byte `json:"request,omitempty"`
	Salt        []byte `json:"salt,omitempty"`
	EpochHolder []byte `json:"epochHolder,omitempty"`
}

// Record is a workload's record: written by the workload driver at its end,
// read by the checker for every crash state.
type Record struct {
	// Version is RecordVersion.
	Version int `json:"version"`
	// Topology is "two-device" or "single-device".
	Topology string `json:"topology"`
	// Image is the image every create uses.
	Image Image `json:"image"`
	// Ops are the operations, in submission order.
	Ops []Op `json:"ops"`
	// Marks are the texts of every mark written to the device logs, in
	// order, MarkStart first.
	Marks []string `json:"marks"`
}

// MarkText is the text of mark number n of kind with argument arg.
func MarkText(n int, kind, arg string) string {
	return fmt.Sprintf("%06d%s%s:%s", n, markSep, kind, arg)
}

// markSep separates a mark's number from its kind.
const markSep = "."

// ParseMark splits a mark text into its kind and argument; the start and
// end marks are their own kinds.
func ParseMark(text string) (kind, arg string) {
	if text == MarkStart || text == MarkEnd {
		return text, ""
	}
	_, rest, ok := strings.Cut(text, markSep)
	if !ok {
		return "", ""
	}
	kind, arg, _ = strings.Cut(rest, ":")
	return kind, arg
}

// Progress is what the workload had done when a crash happened.
type Progress struct {
	// Submitted, Accepted and Acked are operation names; Ledgered names
	// the operations whose ledger position was read.
	Submitted, Accepted, Acked, Ledgered map[string]bool
}

// Progress is the workload's progress at mark k: every mark up to k was
// logged before the crash. k = -1 is before the start mark.
func (r *Record) Progress(k int) Progress {
	p := Progress{Submitted: map[string]bool{}, Accepted: map[string]bool{}, Acked: map[string]bool{}, Ledgered: map[string]bool{}}
	for i := 0; i <= k && i < len(r.Marks); i++ {
		switch kind, arg := ParseMark(r.Marks[i]); kind {
		case MarkSubmit:
			p.Submitted[arg] = true
		case MarkAccepted:
			p.Accepted[arg] = true
		case MarkAck:
			p.Acked[arg] = true
		case MarkLedger:
			p.Ledgered[arg] = true
		}
	}
	return p
}

// Ledger is the latest store position whose ledger mark is in p: the
// position a manager's ledger would hold. Nil when none was recorded.
func (r *Record) Ledger(p Progress) *Position {
	var best *Position
	for i := range r.Ops {
		op := &r.Ops[i]
		if p.Ledgered[op.Name] && op.Ledger != nil && (best == nil || op.Ledger.Seq > best.Seq) {
			best = op.Ledger
		}
	}
	return best
}

// Check checks the record's consistency: every operation is named once,
// every operation mark names an operation, and the marks are numbered.
func (r *Record) Check() error {
	if r.Version != RecordVersion {
		return fmt.Errorf("check: record version %d, this checker reads %d", r.Version, RecordVersion)
	}
	names := map[string]bool{}
	for _, op := range r.Ops {
		if op.Name == "" || names[op.Name] {
			return fmt.Errorf("check: operation name %q is empty or repeated", op.Name)
		}
		names[op.Name] = true
	}
	if len(r.Marks) == 0 || r.Marks[0] != MarkStart {
		return fmt.Errorf("check: the first mark is not %q", MarkStart)
	}
	for i, m := range r.Marks[1:] {
		if m == MarkEnd {
			continue
		}
		n, err := strconv.Atoi(strings.SplitN(m, markSep, 2)[0])
		if err != nil || n != i+1 {
			return fmt.Errorf("check: mark %d is %q", i+1, m)
		}
		if strings.ContainsAny(m, " \t\n") {
			return fmt.Errorf("check: mark %q has white space", m)
		}
		if kind, arg := ParseMark(m); kind != MarkJournal && !names[arg] {
			return fmt.Errorf("check: mark %q names no operation", m)
		}
	}
	return nil
}

// ReadRecord reads and checks a record file.
func ReadRecord(path string) (*Record, error) {
	raw, err := os.ReadFile(path) // #nosec G304 -- a replay file named on the command line
	if err != nil {
		return nil, fmt.Errorf("check: read the record: %w", err)
	}
	var r Record
	if err := json.Unmarshal(raw, &r); err != nil {
		return nil, fmt.Errorf("check: decode the record %s: %w", path, err)
	}
	if err := r.Check(); err != nil {
		return nil, err
	}
	return &r, nil
}

// GoldenImage returns size deterministic bytes of seed: SHA-256 in counter
// mode, with every fourth 64 KiB chunk left zero so that the image has
// sparse regions as real images do.
func GoldenImage(seed uint64, size int64) []byte {
	out := make([]byte, size)
	var block [16]byte
	binary.LittleEndian.PutUint64(block[:8], seed)
	const chunk = 64 << 10
	for off := int64(0); off < size; off += sha256.Size {
		if (off/chunk)%4 == 3 {
			continue
		}
		binary.LittleEndian.PutUint64(block[8:], uint64(off)) // #nosec G115 -- a non-negative offset
		sum := sha256.Sum256(block[:])
		copy(out[off:], sum[:])
	}
	return out
}

// Digest is the SHA-256 of b in hexadecimal.
func Digest(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}
