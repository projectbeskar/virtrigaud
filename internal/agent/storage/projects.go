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

package storage

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/journal/journalpb"
)

// Errors of the project id allocation.
var (
	// ErrNoProjectID is returned when every project id of the configured
	// range is allocated.
	ErrNoProjectID = errors.New("no free project id in the configured range")
	// ErrProjectHeld is returned when the binding already holds a project id
	// allocated by another operation's create, whose files may still exist.
	ErrProjectHeld = errors.New("the binding holds a project id of another create")
)

// ProjectRange is the range of filesystem project ids the agent allocates
// from: [Base, Base+Count). Id 0 (no project) is never allocated.
type ProjectRange struct {
	// Base is the first id.
	Base uint32
	// Count is the number of ids.
	Count uint32
}

// Valid reports whether the range is non-empty, excludes 0 and fits 32 bits.
func (r ProjectRange) Valid() bool {
	return r.Base != 0 && r.Count != 0 && uint64(r.Base)+uint64(r.Count) <= 1<<32
}

// Contains reports whether id is in the range.
func (r ProjectRange) Contains(id uint32) bool {
	return id >= r.Base && uint64(id) < uint64(r.Base)+uint64(r.Count)
}

// ProjectKey is the key of a project record: be32(id).
func ProjectKey(id uint32) []byte { return binary.BigEndian.AppendUint32(nil, id) }

// GetProject reads the record of project id.
func GetProject(tx *journal.Tx, id uint32) (*pb.StorageProject, bool, error) {
	p := &pb.StorageProject{}
	ok, err := get(tx, BucketProjects, ProjectKey(id), p)
	return p, ok, err
}

// PutProject writes the record of project id. It refuses id 0 and a record
// that does not name its binding.
func PutProject(tx *journal.Tx, id uint32, p *pb.StorageProject) error {
	if id == 0 || p.GetPool() == "" || p.GetVmUid() == "" || len(p.GetBindingId()) != idLen {
		return fmt.Errorf("%w: project %d needs an id, a pool and its binding", ErrInvalidRecord, id)
	}
	return put(tx, BucketProjects, ProjectKey(id), p)
}

// ReleaseProject deletes the record of project id, making the id free for
// another binding. The caller releases an id only in a transaction that
// follows the removal (and the directory fsync) of every directory that held
// files of the id.
func ReleaseProject(tx *journal.Tx, id uint32) error {
	return tx.Delete(BucketProjects, ProjectKey(id))
}

// ProjectOfBinding returns the project id allocated to the binding (vm, b)
// and its record, or ok false. A binding has at most one.
func ProjectOfBinding(tx *journal.Tx, vm string, b []byte) (id uint32, p *pb.StorageProject, ok bool, err error) {
	err = tx.ForEach(BucketProjects, nil, func(k, v []byte) error {
		if len(k) != 4 {
			return fmt.Errorf("%w: project key of %d bytes", ErrKey, len(k))
		}
		rec := &pb.StorageProject{}
		if err := decode(BucketProjects, v, rec); err != nil {
			return err
		}
		if rec.GetVmUid() == vm && bytes.Equal(rec.GetBindingId(), b) {
			id, p, ok = binary.BigEndian.Uint32(k), rec, true
			return errFound
		}
		return nil
	})
	if errors.Is(err, errFound) {
		err = nil
	}
	return id, p, ok, err
}

// AllocateProject allocates the lowest free id of r to p's binding and writes
// its record. A binding that already holds an id allocated by the same create
// operation keeps it (the same id is returned), so an allocation is
// idempotent; one allocated by another create is refused with
// ErrProjectHeld, since that create's files may still exist under the id.
func AllocateProject(tx *journal.Tx, r ProjectRange, p *pb.StorageProject) (uint32, error) {
	if !r.Valid() {
		return 0, fmt.Errorf("%w: project id range [%d, +%d)", ErrInvalidRecord, r.Base, r.Count)
	}
	if id, cur, ok, err := ProjectOfBinding(tx, p.GetVmUid(), p.GetBindingId()); err != nil {
		return 0, err
	} else if ok {
		if !sameOpRef(cur.GetCreateOp(), p.GetCreateOp()) {
			return 0, fmt.Errorf("%w: project %d", ErrProjectHeld, id)
		}
		return id, nil
	}
	next := uint64(r.Base)
	end := uint64(r.Base) + uint64(r.Count)
	err := tx.ForEach(BucketProjects, nil, func(k, _ []byte) error {
		if len(k) != 4 {
			return fmt.Errorf("%w: project key of %d bytes", ErrKey, len(k))
		}
		id := uint64(binary.BigEndian.Uint32(k))
		switch {
		case id < next:
			return nil
		case id == next:
			next++
			return nil
		}
		return errFound // a gap at next
	})
	if err != nil && !errors.Is(err, errFound) {
		return 0, err
	}
	if next >= end {
		return 0, ErrNoProjectID
	}
	id := uint32(next) // #nosec G115 -- next < end <= 1<<32
	return id, PutProject(tx, id, p)
}

// sameOpRef reports whether two operation references name the same
// operation.
func sameOpRef(a, b *pb.StorageOpRef) bool {
	return bytes.Equal(a.GetEnrolmentId(), b.GetEnrolmentId()) && bytes.Equal(a.GetOpId(), b.GetOpId())
}
