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
	"context"
	"errors"
	"fmt"

	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/journal/journalpb"
)

// File names the binding records use to tell the role of a staged file.
const (
	// RootDiskName is the name of a binding's root disk file.
	RootDiskName = "disk.raw"
	// SeedName is the name of a binding's seed image file.
	SeedName = "seed.iso"
)

// ReasonUnfinishedAtDiscard is the hold reason recorded for a storage
// operation that was neither finished nor held when its retired enrolment's
// records were discarded. Start-up recovery resolves every such operation, so
// this is a defence, and it is kept as a hold: nothing is ever decided from
// the disappearance of its owner.
const ReasonUnfinishedAtDiscard = "unfinished_at_discard"

// DefaultFoldChunk is the most storage operations one discard transaction
// handles.
const DefaultFoldChunk = 256

// Skipped is a storage operation record a discard or compaction pass could
// not decide and left in place.
type Skipped struct {
	// Key is the record's key in stor_ops.
	Key []byte
	// Reason says why, in words fit for a log line (no secrets).
	Reason string
}

// FoldOptions configures the discard of a retired enrolment's storage
// operations.
type FoldOptions struct {
	// Referenced reports whether a staging, trash or cache-tmp entry on the
	// pool still carries the operation's identifier. A finished operation
	// that is still referenced is kept, as compaction keeps it: the entry is
	// explained only by it. Nil reports no entry; the storage executor sets
	// it.
	//
	// When it is wired it must run under the pool's lock (the one that
	// serialises staging and trash changes), as the compaction's own check
	// must: the answer is read outside the transaction that acts on it.
	Referenced func(ctx context.Context, pool string, opID []byte) (bool, error)
	// OnSkip, when set, is told of every record the pass left in place
	// because it is malformed (a key or a VM identifier that does not fit its
	// layout). Such a record neither stops the pass nor is deleted: nothing
	// can say what it explains.
	OnSkip func(Skipped)
}

// BeforeDiscard returns the hook for opstore.Options.BeforeDiscard. journalOf
// returns the store's journal, which does not exist yet when the options are
// built (the store opens the journal): it is called when the hook runs.
//
// The hook folds every held or unfinished storage operation of the frozen
// enrolment into its binding record (creating a held binding record when the
// binding has none) and removes the enrolment's finished storage operations
// that no pool entry still references, so that the discard that follows loses
// nothing a later fenced Delete needs to explain a remnant on a pool. It is
// idempotent and resumable: an error postpones the discard. A malformed record
// is skipped and reported, not fatal.
func BeforeDiscard(journalOf func() *journal.Store, o FoldOptions) func(ctx context.Context, enrolmentID []byte) error {
	return func(ctx context.Context, enrolmentID []byte) error {
		j := journalOf()
		if j == nil {
			return errors.New("storage discard hook: no journal")
		}
		if _, err := foldEnrolment(ctx, j, enrolmentID, DefaultFoldChunk, o); err != nil {
			return fmt.Errorf("storage discard hook: %w", err)
		}
		return nil
	}
}

// errChunkFull ends the scan of one chunk.
var errChunkFull = errors.New("chunk full")

type foldItem struct {
	key []byte
	op  *pb.StorageOp
}

// foldEnrolment folds and removes the storage operations of the enrolment,
// chunk operations per transaction, and returns how many it handled. A record
// it keeps (referenced, or malformed) is passed once: the scan moves on from
// it, so the pass always ends.
func foldEnrolment(ctx context.Context, j *journal.Store, enrolmentID []byte, chunk int, o FoldOptions) (int, error) {
	if len(enrolmentID) != idLen {
		return 0, fmt.Errorf("%w: enrolment id is %d bytes", ErrKey, idLen)
	}
	if chunk <= 0 {
		chunk = DefaultFoldChunk
	}
	total := 0
	var after []byte
	for {
		var items []foldItem
		more := false
		if err := j.View(ctx, func(tx *journal.Tx) error {
			items, more = items[:0], false
			err := tx.ForEachAfter(BucketOps, EnrolmentPrefix(enrolmentID), after, func(k, v []byte) error {
				if len(items) == chunk {
					more = true
					return errChunkFull
				}
				op := &pb.StorageOp{}
				if err := decode(BucketOps, v, op); err != nil {
					return err
				}
				items = append(items, foldItem{key: k, op: op})
				after = k
				return nil
			})
			if errors.Is(err, errChunkFull) {
				return nil
			}
			return err
		}); err != nil {
			return total, err
		}
		if len(items) == 0 {
			return total, nil
		}
		var act [][]byte
		for _, it := range items {
			if Terminal(it.op.GetSubStep()) && o.Referenced != nil && !guard.Off(guard.StorageFoldReferencedKept) {
				ref, err := o.Referenced(ctx, it.op.GetPool(), opIDOf(it.key))
				if err != nil {
					return total, fmt.Errorf("look for pool entries of an operation: %w", err)
				}
				if ref {
					continue
				}
			}
			act = append(act, it.key)
		}
		if len(act) > 0 {
			if _, err := j.Update(ctx, func(tx *journal.Tx) error {
				for _, k := range act {
					skipped, err := foldOne(tx, k)
					if err != nil {
						return err
					}
					if skipped != "" && o.OnSkip != nil {
						o.OnSkip(Skipped{Key: k, Reason: skipped})
					}
				}
				return nil
			}); err != nil {
				return total, err
			}
		}
		total += len(act)
		if !more {
			return total, nil
		}
	}
}

// opIDOf returns the operation id of a stor_ops key (empty for a malformed
// key).
func opIDOf(key []byte) []byte {
	if len(key) < 2*idLen {
		return nil
	}
	return key[idLen : 2*idLen]
}

// foldOne folds the storage operation at key into its binding when it is held
// or unfinished, and removes it. It returns a non-empty reason, and changes
// nothing, for a record it cannot place: a key or VM identifier that does not
// fit its layout.
func foldOne(tx *journal.Tx, key []byte) (string, error) {
	op := &pb.StorageOp{}
	ok, err := get(tx, BucketOps, key, op)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", nil
	}
	ref, _, perr := ParseOpKey(key)
	if bindingKind(op.GetKind()) {
		if perr != nil {
			if guard.Off(guard.StorageFoldSkipsBadRecords) {
				return "", perr
			}
			return "malformed key", nil
		}
		if _, err := BindingKey(op.GetVmUid(), op.GetBindingId()); err != nil {
			if guard.Off(guard.StorageFoldSkipsBadRecords) {
				return "", err
			}
			return "malformed vm or binding identifier", nil
		}
	}
	if !Terminal(op.GetSubStep()) && bindingKind(op.GetKind()) && !guard.Off(guard.StorageHoldFolded) {
		reason := op.GetHoldReason()
		if reason == "" || op.GetSubStep() != pb.StorageSubStep_STORAGE_SUB_STEP_HOLD {
			reason = ReasonUnfinishedAtDiscard
		}
		hold := &pb.StorageHold{OpRef: &pb.StorageOpRef{EnrolmentId: ref.EnrolmentID, OpId: ref.OpID}, Reason: reason}
		b, found, err := GetBinding(tx, op.GetVmUid(), op.GetBindingId())
		if err != nil {
			return "", err
		}
		switch {
		case found:
			if addHold(b, hold) {
				if b.GetState() == pb.StorageBindingState_STORAGE_BINDING_STATE_LIVE {
					b.State = pb.StorageBindingState_STORAGE_BINDING_STATE_HELD
				}
				if err := PutBinding(tx, op.GetVmUid(), op.GetBindingId(), b); err != nil {
					return "", err
				}
			}
		case !guard.Off(guard.StorageHeldBindingCreated):
			nb := &pb.StorageBinding{
				Pool:            op.GetPool(),
				CreateEnrolment: append([]byte(nil), ref.EnrolmentID...),
				State:           pb.StorageBindingState_STORAGE_BINDING_STATE_HELD,
				Hold:            hold,
				LastOp:          hold.GetOpRef(),
				Files:           filesOf(op.GetStagedIdentity()),
			}
			if op.GetKind() == pb.StorageOpKind_STORAGE_OP_KIND_CREATE {
				nb.CreateOp = hold.GetOpRef()
			}
			if err := PutBinding(tx, op.GetVmUid(), op.GetBindingId(), nb); err != nil {
				return "", err
			}
		}
	}
	return "", tx.Delete(BucketOps, key)
}

// AddHold records hold on b: as its hold when it has none, otherwise among
// its extra holds, unless that operation is already recorded. A second hold
// is never dropped. It reports whether b changed. Pool re-registration uses
// it to hold every binding of the pool until it is verified again.
func AddHold(b *pb.StorageBinding, hold *pb.StorageHold) bool { return addHold(b, hold) }

// addHold records hold on b: as its hold when it has none (after promoting the
// first extra hold, if a hold was cleared and others remain), otherwise among
// its extra holds, unless that operation is already recorded. A second hold is
// never dropped. It reports whether b changed.
func addHold(b *pb.StorageBinding, hold *pb.StorageHold) bool {
	same := func(h *pb.StorageHold) bool {
		return bytes.Equal(h.GetOpRef().GetEnrolmentId(), hold.GetOpRef().GetEnrolmentId()) &&
			bytes.Equal(h.GetOpRef().GetOpId(), hold.GetOpRef().GetOpId())
	}
	promoted := false
	if b.GetHold() == nil && len(b.GetExtraHolds()) > 0 {
		// A resolver cleared the hold and left the others: the first of them
		// becomes the hold, so that the same operation is never recorded
		// twice, once as the hold and once beside it.
		b.Hold, b.ExtraHolds = b.ExtraHolds[0], b.ExtraHolds[1:]
		promoted = true
	}
	if b.GetHold() == nil {
		b.Hold = hold
		return true
	}
	if same(b.GetHold()) {
		return promoted
	}
	for _, h := range b.GetExtraHolds() {
		if same(h) {
			return promoted
		}
	}
	if guard.Off(guard.StorageFoldAllHolds) {
		return promoted
	}
	b.ExtraHolds = append(b.ExtraHolds, hold)
	return true
}

// filesOf converts the identities of staged files to binding file records.
// The role comes from the file's name and is advisory only: nothing may
// decide from it what a file is. Verification of a binding reads the file's
// own sealed identity, not this field.
func filesOf(staged []*pb.StorageFileIdentity) []*pb.StorageBindingFile {
	out := make([]*pb.StorageBindingFile, 0, len(staged))
	for _, f := range staged {
		role := pb.StorageFileRole_STORAGE_FILE_ROLE_DATA
		switch f.GetName() {
		case RootDiskName:
			role = pb.StorageFileRole_STORAGE_FILE_ROLE_ROOT
		case SeedName:
			role = pb.StorageFileRole_STORAGE_FILE_ROLE_SEED
		}
		out = append(out, &pb.StorageBindingFile{Name: f.GetName(), Role: role, Ino: f.GetIno(), BtimeNs: f.GetBtimeNs(),
			Stamp: f.GetStamp(), SizeMin: f.GetSize()})
	}
	return out
}
