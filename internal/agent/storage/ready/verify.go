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

package ready

import (
	"errors"
	"fmt"

	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
)

// Reason is the closed set of reasons a binding does not verify. Callers map
// every reason to a hold of the binding.
type Reason string

// The reasons.
const (
	// ReasonUnverifiable: the record does not decode, or a fact it needs
	// (a birth time, an observation) is missing. Never "absent", never a pass.
	ReasonUnverifiable Reason = "unverifiable"
	// ReasonForeign: the record names another pool, VM or binding.
	ReasonForeign Reason = "ready_mismatch"
	// ReasonJournalBehind: the record is newer than the store's.
	ReasonJournalBehind Reason = "journal_behind"
	// ReasonPoolBehind: the record is older than the store's.
	ReasonPoolBehind Reason = "pool_behind"
	// ReasonFileSet: a file of the record was not observed, or one that is
	// not in the record was.
	ReasonFileSet Reason = "file_set"
	// ReasonFileIdentity: a file's inode number, birth time or stamp differs.
	ReasonFileIdentity Reason = "file_identity"
	// ReasonFileSize: a disk is smaller than size_min, or the seed's size
	// differs.
	ReasonFileSize Reason = "file_size"
	// ReasonStoreMismatch: the record disagrees with the file identities the
	// store holds (the store is the authority; the record is its mirror).
	ReasonStoreMismatch Reason = "store_mismatch"
	// ReasonSeedHash: the seed's SHA-256 differs.
	ReasonSeedHash Reason = "seed_hash"
)

// Expect is what the caller knows about the binding before it reads anything.
type Expect struct {
	// PoolUUID, VM and Binding identify the binding the record must belong to.
	PoolUUID, VM, Binding string
	// RecordGen is the generation in the store's record of the binding.
	RecordGen uint64
	// Boot asks for the seed's SHA-256 to be compared too.
	Boot bool
	// Files are the file identities in the store's record of the binding.
	// They are required: the READY record must list exactly these files with
	// these identities, since the record is a mirror and the store is the
	// authority. An empty list never verifies.
	Files []StoreFile
}

// StoreFile is one file's identity in the store's record of a binding.
type StoreFile struct {
	// Name is the file name.
	Name string
	// Ino, BtimeNS and Stamp are the identity the store recorded.
	Ino     uint64
	BtimeNS int64
	Stamp   string
	// SHA256 is the seed's lower-case hex SHA-256 as the store recorded it.
	// It is compared for the seed, and an empty value does not match.
	SHA256 string
}

// Observed is what the caller read from one file of the binding directory
// through one open descriptor. Verify compares only the fields below. The
// rest of a binding's file checks (a regular file, link count 1, the expected
// owner, the exact ACL entry set, the SELinux label, no default ACL on the
// directory) are the caller's job, not Verify's, and must be made on the same
// descriptor.
type Observed struct {
	// Name is the file name.
	Name string
	// Ino is st_ino.
	Ino uint64
	// BtimeNS is the birth time in nanoseconds since the epoch.
	BtimeNS int64
	// HasBtime says statx returned STATX_BTIME in its mask. When false the
	// file is unverifiable.
	HasBtime bool
	// Stamp is the stamp attribute's value.
	Stamp string
	// Size is st_size.
	Size uint64
	// SHA256 is the lower-case hex SHA-256 of the seed; read it only when
	// Expect.Boot is set.
	SHA256 string
}

// Verdict is the result of Verify.
type Verdict struct {
	// Verified is true when every rule held; Reason is then empty.
	Verified bool
	// Reason is why the binding does not verify.
	Reason Reason
	// Detail names the rule that failed. It holds file names, never contents.
	Detail string
}

func hold(r Reason, format string, args ...any) Verdict {
	return Verdict{Reason: r, Detail: fmt.Sprintf(format, args...)}
}

// Verify decodes raw and checks it against exp and the observations of the
// binding's files. It reads and writes nothing. A record that does not decode
// is reported as ReasonUnverifiable.
func Verify(raw []byte, exp Expect, obs []Observed) Verdict {
	r, err := Decode(raw)
	if err != nil {
		reason := "does not decode"
		if errors.Is(err, ErrVersion) {
			reason = "unknown version"
		}
		return hold(ReasonUnverifiable, "record %s", reason)
	}
	return Check(r, exp, obs)
}

// Check is Verify for a record that was already decoded.
// A nil record, or one that breaks a field rule (including the canonical file
// order), is unverifiable.
func Check(r *Ready, exp Expect, obs []Observed) Verdict {
	if r == nil {
		return hold(ReasonUnverifiable, "no record")
	}
	if !guard.Off(guard.ReadyCheckValidates) {
		if err := r.validate(); err != nil {
			return hold(ReasonUnverifiable, "record breaks a field rule")
		}
	}
	if fail(guard.ReadyMatchPool, r.PoolUUID != exp.PoolUUID) {
		return hold(ReasonForeign, "pool_uuid")
	}
	if fail(guard.ReadyMatchVM, r.VM != exp.VM) {
		return hold(ReasonForeign, "vm")
	}
	if fail(guard.ReadyMatchBinding, r.Binding != exp.Binding) {
		return hold(ReasonForeign, "binding")
	}
	if fail(guard.ReadyGenAhead, r.Gen > exp.RecordGen) {
		return hold(ReasonJournalBehind, "gen %d, record %d", r.Gen, exp.RecordGen)
	}
	if fail(guard.ReadyGenBehind, r.Gen < exp.RecordGen) {
		return hold(ReasonPoolBehind, "gen %d, record %d", r.Gen, exp.RecordGen)
	}
	if v := checkStore(r, exp.Files); !v.Verified {
		return v
	}
	seen := make(map[string]*Observed, len(obs))
	for i := range obs {
		if _, dup := seen[obs[i].Name]; dup && !guard.Off(guard.ReadyFileSet) {
			return hold(ReasonFileSet, "%q observed twice", obs[i].Name)
		}
		seen[obs[i].Name] = &obs[i]
	}
	for i := range r.Files {
		f := &r.Files[i]
		o, ok := seen[f.Name]
		if fail(guard.ReadyFileSet, !ok) {
			return hold(ReasonFileSet, "%s not observed", f.Name)
		}
		if !ok {
			continue
		}
		if v := checkFile(f, o, exp.Boot); !v.Verified {
			return v
		}
	}
	if fail(guard.ReadyFileSet, len(seen) != len(r.Files)) {
		return hold(ReasonFileSet, "unexpected file")
	}
	return Verdict{Verified: true}
}

func checkFile(f *File, o *Observed, boot bool) Verdict {
	if fail(guard.ReadyBtimeMask, !o.HasBtime) {
		return hold(ReasonUnverifiable, "%s: no birth time", f.Name)
	}
	if fail(guard.ReadyFileIno, o.Ino != f.Ino) {
		return hold(ReasonFileIdentity, "%s: inode", f.Name)
	}
	if fail(guard.ReadyFileBtime, o.BtimeNS != f.BtimeNS) {
		return hold(ReasonFileIdentity, "%s: birth time", f.Name)
	}
	if fail(guard.ReadyFileStamp, o.Stamp != f.Stamp) {
		return hold(ReasonFileIdentity, "%s: stamp", f.Name)
	}
	switch f.Role {
	case RoleRoot, RoleData:
		if fail(guard.ReadySizeMin, o.Size < f.SizeMin) {
			return hold(ReasonFileSize, "%s: below size_min", f.Name)
		}
	case RoleSeed:
		if fail(guard.ReadySeedSize, o.Size != f.Size) {
			return hold(ReasonFileSize, "%s: size", f.Name)
		}
		if boot && fail(guard.ReadySeedHash, o.SHA256 != f.SHA256) {
			return hold(ReasonSeedHash, "%s: sha256", f.Name)
		}
	}
	return Verdict{Verified: true}
}

// checkStore requires the record's files to equal the store's.
func checkStore(r *Ready, files []StoreFile) Verdict {
	if fail(guard.ReadyStoreMatch, len(files) != len(r.Files)) {
		return hold(ReasonStoreMismatch, "file count")
	}
	byName := make(map[string]*StoreFile, len(files))
	for i := range files {
		byName[files[i].Name] = &files[i]
	}
	for i := range r.Files {
		f := &r.Files[i]
		sf, ok := byName[f.Name]
		if fail(guard.ReadyStoreMatch, !ok) {
			return hold(ReasonStoreMismatch, "%s: not in the store", f.Name)
		}
		if !ok {
			continue
		}
		if fail(guard.ReadyStoreMatch, sf.Ino != f.Ino || sf.BtimeNS != f.BtimeNS || sf.Stamp != f.Stamp) {
			return hold(ReasonStoreMismatch, "%s: identity", f.Name)
		}
		if fail(guard.ReadyStoreMatch, f.Role == RoleSeed && sf.SHA256 != f.SHA256) {
			return hold(ReasonStoreMismatch, "%s: sha256", f.Name)
		}
	}
	return Verdict{Verified: true}
}
