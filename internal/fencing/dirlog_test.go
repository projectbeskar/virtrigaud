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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

// DirLog is an authority log kept as one file per record under a directory:
// <dir>/<provider uid>/<incarnation>-<seq>.json. Append writes a temporary
// file and hard-links it to the record's name, so a create is atomic and
// create-if-absent across processes (link(2) fails on an existing name). A
// file named "unavailable" in the directory makes every call fail with
// ErrLogUnavailable.
type DirLog struct {
	// Dir is the root directory.
	Dir string

	mu sync.Mutex
	// appends counts successful appends (this process only).
	appends int
}

var _ AuthorityLog = (*DirLog)(nil)

// record is the stored form of a record.
type record struct {
	Kind        string `json:"kind"`
	InstallID   string `json:"installID"`
	ProviderUID string `json:"providerUID"`
	Incarnation uint64 `json:"incarnation"`
	Seq         uint64 `json:"seq"`
	Generation  uint64 `json:"generation"`
	Counter     uint64 `json:"counter"`
	TermNonce   string `json:"termNonce"`
}

// unavailable reports whether the log is switched off.
func (l *DirLog) unavailable() bool {
	_, err := os.Stat(filepath.Join(l.Dir, "unavailable"))
	return err == nil
}

// SetUnavailable switches the log off (true) or on.
func (l *DirLog) SetUnavailable(off bool) error {
	p := filepath.Join(l.Dir, "unavailable")
	if off {
		return os.WriteFile(p, nil, 0o600)
	}
	if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func recordName(pos LogPosition) string {
	return fmt.Sprintf("%020d-%020d.json", pos.Incarnation, pos.Seq)
}

// Records implements AuthorityLog.
func (l *DirLog) Records(_ context.Context, providerUID string) ([]LogRecord, error) {
	if l.unavailable() {
		return nil, fmt.Errorf("dir log: %w", ErrLogUnavailable)
	}
	dir := filepath.Join(l.Dir, providerUID)
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("dir log: %w: %v", ErrLogUnavailable, err)
	}
	var names []string
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".json") && !strings.HasPrefix(e.Name(), ".") {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	out := make([]LogRecord, 0, len(names))
	for _, n := range names {
		raw, err := os.ReadFile(filepath.Join(dir, n)) // #nosec G304 -- test stand-in under the test's directory
		if err != nil {
			return nil, fmt.Errorf("dir log: %w: %v", ErrLogUnavailable, err)
		}
		var r record
		if err := json.Unmarshal(raw, &r); err != nil {
			return nil, fmt.Errorf("dir log: %w: record %s: %v", ErrLogJammed, n, err)
		}
		if n != recordName(LogPosition{Incarnation: r.Incarnation, Seq: r.Seq}) {
			return nil, fmt.Errorf("dir log: %w: record %s at another position", ErrLogJammed, n)
		}
		out = append(out, toLogRecord(r, raw))
	}
	return out, nil
}

func toLogRecord(r record, raw []byte) LogRecord {
	sum := sha256.Sum256(raw)
	return LogRecord{
		Kind: LogRecordKind(r.Kind), InstallID: r.InstallID, ProviderUID: r.ProviderUID,
		Position:   LogPosition{Incarnation: r.Incarnation, Seq: r.Seq},
		Generation: r.Generation, Counter: r.Counter, TermNonce: r.TermNonce, Digest: hex.EncodeToString(sum[:]),
	}
}

// Append implements AuthorityLog.
func (l *DirLog) Append(_ context.Context, rec LogRecord) (LogRecord, error) {
	if l.unavailable() {
		return LogRecord{}, fmt.Errorf("dir log: %w", ErrLogUnavailable)
	}
	dir := filepath.Join(l.Dir, rec.ProviderUID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return LogRecord{}, fmt.Errorf("dir log: %w: %v", ErrLogUnavailable, err)
	}
	raw, err := json.Marshal(record{
		Kind: string(rec.Kind), InstallID: rec.InstallID, ProviderUID: rec.ProviderUID,
		Incarnation: rec.Position.Incarnation, Seq: rec.Position.Seq, Generation: rec.Generation,
		Counter: rec.Counter, TermNonce: rec.TermNonce,
	})
	if err != nil {
		return LogRecord{}, err
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return LogRecord{}, fmt.Errorf("dir log: %w: %v", ErrLogUnavailable, err)
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		return LogRecord{}, fmt.Errorf("dir log: %w: %v", ErrLogUnavailable, err)
	}
	if err := tmp.Close(); err != nil {
		return LogRecord{}, fmt.Errorf("dir log: %w: %v", ErrLogUnavailable, err)
	}
	if err := os.Link(tmp.Name(), filepath.Join(dir, recordName(rec.Position))); err != nil {
		if errors.Is(err, os.ErrExist) {
			return LogRecord{}, fmt.Errorf("dir log: %w", ErrLogPositionTaken)
		}
		return LogRecord{}, fmt.Errorf("dir log: %w: %v", ErrLogUnavailable, err)
	}
	l.mu.Lock()
	l.appends++
	l.mu.Unlock()
	var stored record
	_ = json.Unmarshal(raw, &stored)
	return toLogRecord(stored, raw), nil
}

// Appends counts this process's successful appends.
func (l *DirLog) Appends() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.appends
}

// Reserved returns every counter reserved for providerUID, in log order.
func (l *DirLog) Reserved(ctx context.Context, providerUID string) ([]uint64, error) {
	recs, err := l.Records(ctx, providerUID)
	if err != nil {
		return nil, err
	}
	var out []uint64
	for _, r := range recs {
		if r.Kind == LogRecordReserve {
			out = append(out, r.Counter)
		}
	}
	return out, nil
}
