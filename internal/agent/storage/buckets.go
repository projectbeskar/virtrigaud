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
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
)

// The storage buckets. None starts with the journal's reserved prefix.
const (
	// BucketPools holds the registered pools, keyed by length-prefixed name.
	BucketPools = "stor_pools"
	// BucketOps holds the storage sub-journal of operation-store steps,
	// keyed by enrolment id, operation id and be16 sub-key.
	BucketOps = "stor_ops"
	// BucketInternal holds the agent's own storage operations, keyed by a
	// 16-byte agent-generated identifier.
	BucketInternal = "stor_internal"
	// BucketBindings holds the VM placements that have files on a pool,
	// keyed like the operation store's VM tombstones.
	BucketBindings = "stor_bindings"
	// BucketTombstones holds the storage tombstones, keyed like the
	// operation store's VM tombstones.
	BucketTombstones = "stor_tombstones"
	// BucketCache holds the image cache entries, keyed by pool, digest and
	// format.
	BucketCache = "stor_cache"
	// BucketProjects holds the filesystem project ids allocated to
	// bindings, keyed by be32(project id).
	BucketProjects = "stor_projects"
)

// Buckets returns the storage buckets, to be appended to the journal's client
// buckets.
func Buckets() []string {
	return []string{BucketPools, BucketOps, BucketInternal, BucketBindings, BucketTombstones, BucketCache, BucketProjects}
}

// JournalOptions returns o with the storage buckets, the storage migration
// and the schema numbers that go with it added. A store opened with it records
// min_reader_version at the storage schema (a fresh store at once, an older
// one by migration after continuity), so an agent without the storage records
// refuses it.
func JournalOptions(o journal.Options) journal.Options {
	o.Buckets = append(append([]string(nil), o.Buckets...), Buckets()...)
	o.Migrations = append(append([]journal.Migration(nil), o.Migrations...), journal.StorageMigration())
	if o.SchemaVersion < journal.SchemaStorage {
		o.SchemaVersion = journal.SchemaStorage
	}
	if o.ReaderMax < journal.SchemaStorage {
		o.ReaderMax = journal.SchemaStorage
	}
	return o
}

const (
	// idLen is the length of an enrolment, operation and binding identifier.
	idLen = 16
	// DigestLen is the length of an image digest in a cache key.
	DigestLen = 32
	// CompensationFlag marks a reserved sub-key: CompensationFlag|step is the
	// key of the storage operation that would compensate the step's own.
	CompensationFlag uint16 = 0x4000
	// maxNameLen bounds the pool names that go into keys.
	maxNameLen = 1024
)

// Errors of the key layouts.
var (
	// ErrKey reports a key part that does not fit its layout.
	ErrKey = errors.New("storage record key malformed")
)

// StepSubKey returns the sub-key of the storage operation of the operation
// store's step with the given index.
func StepSubKey(step int) (uint16, error) {
	if step < 0 || step >= int(CompensationFlag) {
		return 0, fmt.Errorf("%w: step %d outside 0..%d", ErrKey, step, int(CompensationFlag)-1)
	}
	return uint16(step), nil // #nosec G115 -- bounded above
}

// CompensationSubKey returns the reserved sub-key of the storage operation
// that would compensate the step with the given index. Nothing writes one
// yet; the key is fixed so that a later compensation never overwrites the
// record of the step it undoes.
func CompensationSubKey(step int) (uint16, error) {
	s, err := StepSubKey(step)
	if err != nil {
		return 0, err
	}
	return CompensationFlag | s, nil
}

// IsCompensationSubKey reports whether sub is a reserved compensation
// sub-key.
func IsCompensationSubKey(sub uint16) bool { return sub&CompensationFlag != 0 }

// OpKey is the key of a storage operation: enrolment_id || op_id ||
// be16(sub_key).
func OpKey(ref opstore.OpRef, sub uint16) ([]byte, error) {
	if len(ref.EnrolmentID) != idLen || len(ref.OpID) != idLen {
		return nil, fmt.Errorf("%w: enrolment and operation ids are %d bytes", ErrKey, idLen)
	}
	k := make([]byte, 0, 2*idLen+2)
	k = append(k, ref.EnrolmentID...)
	k = append(k, ref.OpID...)
	return binary.BigEndian.AppendUint16(k, sub), nil
}

// ParseOpKey is the inverse of OpKey.
func ParseOpKey(k []byte) (opstore.OpRef, uint16, error) {
	if len(k) != 2*idLen+2 {
		return opstore.OpRef{}, 0, fmt.Errorf("%w: operation key has %d bytes", ErrKey, len(k))
	}
	return opstore.OpRef{EnrolmentID: append([]byte(nil), k[:idLen]...), OpID: append([]byte(nil), k[idLen:2*idLen]...)},
		binary.BigEndian.Uint16(k[2*idLen:]), nil
}

// EnrolmentPrefix is the key prefix of every storage operation of an
// enrolment.
func EnrolmentPrefix(enrolmentID []byte) []byte { return append([]byte(nil), enrolmentID...) }

// InternalKey is the key of an agent-internal operation: its 16-byte id.
func InternalKey(opID []byte) ([]byte, error) {
	if len(opID) != idLen {
		return nil, fmt.Errorf("%w: internal operation id is %d bytes", ErrKey, idLen)
	}
	return append([]byte(nil), opID...), nil
}

// lp is a length-prefixed string: be16(len) || s.
func lp(s string) ([]byte, error) {
	if s == "" || len(s) > maxNameLen {
		return nil, fmt.Errorf("%w: name is empty or longer than %d bytes", ErrKey, maxNameLen)
	}
	b := make([]byte, 2, 2+len(s))
	binary.BigEndian.PutUint16(b, uint16(len(s))) // #nosec G115 -- bounded above
	return append(b, s...), nil
}

// PoolKey is the key of a pool: lp(pool name).
func PoolKey(name string) ([]byte, error) { return lp(name) }

// BindingKey is the key of a binding and of its storage tombstone: lp(vm_uid)
// || binding_id, the key of the operation store's VM tombstone.
func BindingKey(vmUID string, bindingID []byte) ([]byte, error) {
	if vmUID == "" || len(vmUID) > maxNameLen || len(bindingID) != idLen {
		return nil, fmt.Errorf("%w: binding key needs a vm uid and a %d-byte binding id", ErrKey, idLen)
	}
	return opstore.VMTombstoneKey(vmUID, bindingID), nil
}

// ParseBindingKey splits a binding (or storage tombstone) key into its VM
// uid and binding id.
func ParseBindingKey(k []byte) (vmUID string, bindingID []byte, err error) {
	if len(k) < 2 {
		return "", nil, fmt.Errorf("%w: binding key is %d bytes", ErrKey, len(k))
	}
	n := int(binary.BigEndian.Uint16(k))
	if n == 0 || n > maxNameLen || len(k) != 2+n+idLen {
		return "", nil, fmt.Errorf("%w: binding key layout", ErrKey)
	}
	return string(k[2 : 2+n]), append([]byte(nil), k[2+n:]...), nil
}

// CacheKey is the key of a cache entry: lp(pool name) || digest (32 bytes) ||
// format (1 byte).
func CacheKey(pool string, digest []byte, format byte) ([]byte, error) {
	if len(digest) != DigestLen {
		return nil, fmt.Errorf("%w: digest is %d bytes", ErrKey, DigestLen)
	}
	k, err := lp(pool)
	if err != nil {
		return nil, err
	}
	return append(append(k, digest...), format), nil
}
