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

package scopewatch

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
)

// The VM scope generation record: one per scope the agent has verified,
// keyed by boot id and cgroup id, and the latest one under its own key. A
// new generation within a boot means the scope was re-created: every leaf
// of the old one is gone with it.

// Record encoding and bounds.
const (
	// BucketScope holds the scope generation records.
	BucketScope = "hs_scope"
	// recordVersion is the encoding version.
	recordVersion byte = 1
	// maxDropped bounds the dropped property names of a record.
	maxDropped = 16
	// maxName bounds one name in a record.
	maxName = 64
	// keepGenerations bounds the generation records kept per boot.
	keepGenerations = 8
)

// keyLatest is the latest record's key.
var keyLatest = []byte("latest")

// errRecord is wrapped by every refusal of an encoded record.
var errRecord = errors.New("malformed VM scope record")

// Record is one VM scope generation.
type Record struct {
	// BootID and CgroupID identify the scope.
	BootID   [16]byte
	CgroupID uint64
	// CreatedUnix is when the agent first verified this generation.
	CreatedUnix int64
	// Dropped are the optional scope properties systemd did not accept.
	Dropped []string
	// HelperVersion is the scope helper's version.
	HelperVersion string
}

// Identity is the scope's identity.
func (r Record) Identity() Identity { return Identity{BootID: r.BootID, CgroupID: r.CgroupID} }

// key is the record's generation key: boot id then cgroup id.
func (r Record) key() []byte {
	k := make([]byte, 0, 24)
	k = append(k, r.BootID[:]...)
	return binary.BigEndian.AppendUint64(k, r.CgroupID)
}

// putString appends a length-prefixed bounded string.
func putString(b []byte, s string) ([]byte, error) {
	if len(s) > maxName {
		return nil, fmt.Errorf("%w: a name of %d bytes", errRecord, len(s))
	}
	return append(append(b, byte(len(s))), s...), nil // #nosec G115 -- at most maxName, checked above
}

// Marshal encodes the record.
func (r Record) Marshal() ([]byte, error) {
	if len(r.Dropped) > maxDropped {
		return nil, fmt.Errorf("%w: %d dropped properties", errRecord, len(r.Dropped))
	}
	b := []byte{recordVersion}
	b = append(b, r.BootID[:]...)
	b = binary.BigEndian.AppendUint64(b, r.CgroupID)
	b = binary.BigEndian.AppendUint64(b, uint64(r.CreatedUnix)) // #nosec G115 -- a round trip of the same bits
	var err error
	if b, err = putString(b, r.HelperVersion); err != nil {
		return nil, err
	}
	b = append(b, byte(len(r.Dropped))) // #nosec G115 -- at most maxDropped, checked above
	for _, d := range r.Dropped {
		if b, err = putString(b, d); err != nil {
			return nil, err
		}
	}
	return b, nil
}

// UnmarshalRecord decodes a record strictly: the version, every bound, and
// no trailing byte.
func UnmarshalRecord(b []byte) (Record, error) {
	var r Record
	rd := bytes.NewReader(b)
	v, err := rd.ReadByte()
	if err != nil || v != recordVersion {
		return r, fmt.Errorf("%w: version", errRecord)
	}
	var fixed struct {
		Boot    [16]byte
		Cgroup  uint64
		Created uint64
	}
	if err := binary.Read(rd, binary.BigEndian, &fixed); err != nil {
		return r, fmt.Errorf("%w: %v", errRecord, err)
	}
	r.BootID, r.CgroupID, r.CreatedUnix = fixed.Boot, fixed.Cgroup, int64(fixed.Created) // #nosec G115 -- a round trip of the same bits
	str := func() (string, error) {
		n, err := rd.ReadByte()
		if err != nil || int(n) > maxName || rd.Len() < int(n) {
			return "", fmt.Errorf("%w: string", errRecord)
		}
		s := make([]byte, n)
		_, _ = rd.Read(s)
		return string(s), nil
	}
	if r.HelperVersion, err = str(); err != nil {
		return r, err
	}
	n, err := rd.ReadByte()
	if err != nil || int(n) > maxDropped {
		return r, fmt.Errorf("%w: dropped count", errRecord)
	}
	for i := 0; i < int(n); i++ {
		d, err := str()
		if err != nil {
			return r, err
		}
		r.Dropped = append(r.Dropped, d)
	}
	if rd.Len() != 0 {
		return r, fmt.Errorf("%w: trailing bytes", errRecord)
	}
	return r, nil
}

// JournalOptions returns o with the scope records' bucket, the VM scope
// migration and its schema added. The migration does not raise the store's
// minimum reader; the first record does.
func JournalOptions(o journal.Options) journal.Options {
	o.Buckets = append(append([]string(nil), o.Buckets...), BucketScope)
	o.Migrations = append(append([]journal.Migration(nil), o.Migrations...), journal.VMScopeMigration())
	if o.SchemaVersion < journal.SchemaVMScope {
		o.SchemaVersion = journal.SchemaVMScope
	}
	if o.ReaderMax < journal.SchemaVMScope {
		o.ReaderMax = journal.SchemaVMScope
	}
	return o
}

// Store keeps the scope generation records.
type Store interface {
	// Latest returns the latest record, or nil when there is none.
	Latest(ctx context.Context) (*Record, error)
	// Put records a generation as the latest.
	Put(ctx context.Context, r Record) error
}

// JournalStore keeps the records in the agent's journal.
type JournalStore struct {
	// J is the journal, opened with JournalOptions.
	J *journal.Store
}

// Latest implements Store.
func (s JournalStore) Latest(ctx context.Context) (*Record, error) {
	var out *Record
	err := s.J.View(ctx, func(tx *journal.Tx) error {
		b, err := tx.Get(BucketScope, keyLatest)
		if err != nil || b == nil {
			return err
		}
		r, err := UnmarshalRecord(b)
		if err != nil {
			return err
		}
		out = &r
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("read the VM scope record: %w", err)
	}
	return out, nil
}

// Put implements Store. The transaction that writes the store's first
// scope record raises its minimum reader to SchemaVMScope; generation
// records of earlier boots are dropped, and at most keepGenerations are
// kept for this boot.
func (s JournalStore) Put(ctx context.Context, r Record) error {
	b, err := r.Marshal()
	if err != nil {
		return err
	}
	_, err = s.J.Update(ctx, func(tx *journal.Tx) error {
		if !guard.Off(guard.ScopeJournalMinReader) {
			if _, err := tx.RaiseMinReader(journal.SchemaVMScope); err != nil {
				return err
			}
		}
		var stale, kept [][]byte
		if err := tx.ForEach(BucketScope, nil, func(k, _ []byte) error {
			if len(k) != 24 {
				return nil
			}
			if !bytes.Equal(k[:16], r.BootID[:]) {
				stale = append(stale, append([]byte(nil), k...))
			} else {
				kept = append(kept, append([]byte(nil), k...))
			}
			return nil
		}); err != nil {
			return err
		}
		// Keys sort by cgroup id; the oldest go first.
		for len(kept) >= keepGenerations {
			stale = append(stale, kept[0])
			kept = kept[1:]
		}
		for _, k := range stale {
			if err := tx.Delete(BucketScope, k); err != nil {
				return err
			}
		}
		if err := tx.Put(BucketScope, r.key(), b); err != nil {
			return err
		}
		return tx.Put(BucketScope, keyLatest, b)
	})
	if err != nil {
		return fmt.Errorf("record the VM scope generation: %w", err)
	}
	return nil
}
