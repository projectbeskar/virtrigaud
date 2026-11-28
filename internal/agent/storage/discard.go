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

// BeforeDiscard returns the hook for opstore.Options.BeforeDiscard. journalOf
// returns the store's journal, which does not exist yet when the options are
// built (the store opens the journal): it is called when the hook runs.
//
// The hook folds every held or unfinished storage operation of the frozen
// enrolment into its binding record (creating a held binding record when the
// binding has none) and removes the enrolment's finished storage operations,
// so that the discard that follows loses nothing a later fenced Delete needs
// to explain a remnant on a pool. It is idempotent and resumable: an error
// postpones the discard.
func BeforeDiscard(journalOf func() *journal.Store) func(ctx context.Context, enrolmentID []byte) error {
	return func(ctx context.Context, enrolmentID []byte) error {
		j := journalOf()
		if j == nil {
			return errors.New("storage discard hook: no journal")
		}
		if _, err := foldEnrolment(ctx, j, enrolmentID, DefaultFoldChunk); err != nil {
			return fmt.Errorf("storage discard hook: %w", err)
		}
		return nil
	}
}

// errChunkFull ends the scan of one chunk.
var errChunkFull = errors.New("chunk full")

// foldEnrolment folds and removes every storage operation of the enrolment,
// chunk operations per transaction, and returns how many it handled.
func foldEnrolment(ctx context.Context, j *journal.Store, enrolmentID []byte, chunk int) (int, error) {
	if len(enrolmentID) != idLen {
		return 0, fmt.Errorf("%w: enrolment id is %d bytes", ErrKey, idLen)
	}
	if chunk <= 0 {
		chunk = DefaultFoldChunk
	}
	total := 0
	for {
		var keys [][]byte
		if err := j.View(ctx, func(tx *journal.Tx) error {
			keys = keys[:0]
			err := tx.ForEach(BucketOps, EnrolmentPrefix(enrolmentID), func(k, _ []byte) error {
				if len(keys) == chunk {
					return errChunkFull
				}
				keys = append(keys, k)
				return nil
			})
			if errors.Is(err, errChunkFull) {
				return nil
			}
			return err
		}); err != nil {
			return total, err
		}
		if len(keys) == 0 {
			return total, nil
		}
		if _, err := j.Update(ctx, func(tx *journal.Tx) error {
			for _, k := range keys {
				if err := foldOne(tx, k); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return total, err
		}
		total += len(keys)
	}
}

// foldOne folds the storage operation at key into its binding when it is held
// or unfinished, and removes it.
func foldOne(tx *journal.Tx, key []byte) error {
	op := &pb.StorageOp{}
	ok, err := get(tx, BucketOps, key, op)
	if err != nil {
		return err
	}
	if !ok {
		return nil
	}
	if !Terminal(op.GetSubStep()) && bindingKind(op.GetKind()) && !guard.Off(guard.StorageHoldFolded) {
		ref, _, err := ParseOpKey(key)
		if err != nil {
			return err
		}
		reason := op.GetHoldReason()
		if reason == "" || op.GetSubStep() != pb.StorageSubStep_STORAGE_SUB_STEP_HOLD {
			reason = ReasonUnfinishedAtDiscard
		}
		hold := &pb.StorageHold{OpRef: &pb.StorageOpRef{EnrolmentId: ref.EnrolmentID, OpId: ref.OpID}, Reason: reason}
		b, found, err := GetBinding(tx, op.GetVmUid(), op.GetBindingId())
		if err != nil {
			return err
		}
		switch {
		case found:
			if b.GetHold() == nil {
				b.Hold = hold
				if b.GetState() == pb.StorageBindingState_STORAGE_BINDING_STATE_LIVE {
					b.State = pb.StorageBindingState_STORAGE_BINDING_STATE_HELD
				}
				if err := PutBinding(tx, op.GetVmUid(), op.GetBindingId(), b); err != nil {
					return err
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
				return err
			}
		}
	}
	return tx.Delete(BucketOps, key)
}

// filesOf converts the identities of staged files to binding file records.
// The role comes from the file's name.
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
