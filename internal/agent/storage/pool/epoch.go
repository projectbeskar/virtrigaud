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

package pool

import (
	"fmt"

	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/journal/journalpb"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage"
)

// Row names a row of the start-up epoch table. The table is total: every
// relation of the on-pool marker's epoch to the store's high-water mark has
// exactly one row, and the first matching row wins.
type Row int

// The rows, in table order.
const (
	// RowConsistent: same epoch, same writer; or the marker the store was
	// reconciled to after a lost rename (its high-water mark stays above
	// that marker, so the next epoch skips one). The pool may be used.
	RowConsistent Row = iota + 1
	// RowSameEpochOther: same epoch, another writer (a clone written by
	// another store, or tampering): MARKER_INVALID.
	RowSameEpochOther
	// RowRenameLost: the marker is the one before the store's last, and the
	// store recorded that the rename that replaced it was not confirmed
	// durable: the pool stays latched FSYNC_FAULT, and acknowledging the
	// fault reconciles the store to the marker on the pool.
	RowRenameLost
	// RowRepairForward: the marker is one ahead and names a storage
	// operation the store holds unfinished at exactly that record: a crash
	// between the marker bump and the terminal commit. That operation's
	// recovery runs, and its first commit absorbs the marker.
	RowRepairForward
	// RowNextUnexplained: the marker is one ahead in any other case: a lost
	// store commit cannot be told apart, JOURNAL_LOST.
	RowNextUnexplained
	// RowRolledBack: the marker is behind: the pool was restored from an
	// older backup or snapshot, POOL_ROLLED_BACK.
	RowRolledBack
	// RowAhead: the marker is more than one ahead: the store is older than
	// the pool, JOURNAL_LOST.
	RowAhead
)

// Decision is the outcome of the start-up epoch table for one pool.
type Decision struct {
	// Row is the matching row.
	Row Row
	// Reason is the pool's not-ready reason, or ReasonReady.
	Reason Reason
	// Reconcile is set on RowRenameLost when the fault was already
	// acknowledged: the store's last marker is set back to the one on the
	// pool at start-up.
	Reconcile bool
	// Repair names the operation and sub-key to recover forward on
	// RowRepairForward.
	Repair *RepairRef
}

// RepairRef names the storage operation whose first commit must absorb the
// marker of an interrupted bump.
type RepairRef struct {
	// Ref is the owning operation.
	Ref opstore.OpRef
	// Step is the storage sub-key.
	Step uint16
}

// OpLookup reads the storage operation of ref at sub-key step.
type OpLookup func(ref opstore.OpRef, step uint16) (*pb.StorageOp, bool, error)

// Decide applies the start-up epoch table to the marker read from the pool
// and the store's pool record.
func Decide(pool string, mk *Marker, rec *pb.StoragePool, lookup OpLookup) (Decision, error) {
	hw := rec.GetEpochHw()
	last := rec.GetLastMarker()
	switch {
	case mk.sameWriter(last) && (mk.Epoch == hw || (mk.Epoch < hw && !last.GetRenameUnconfirmed())):
		return Decision{Row: RowConsistent, Reason: ReasonReady}, nil
	case mk.Epoch == hw && !guard.Off(guard.PoolEpochSameEpochOther):
		return Decision{Row: RowSameEpochOther, Reason: ReasonMarkerInvalid}, nil
	case hw > 0 && mk.Epoch == hw-1 && last.GetRenameUnconfirmed() && mk.sameWriter(last.GetPrevious()) &&
		!guard.Off(guard.PoolEpochRenameLost):
		return Decision{Row: RowRenameLost, Reason: ReasonFsyncFault, Reconcile: rec.GetFault() == nil}, nil
	case mk.Epoch == hw+1:
		ok, err := repairable(pool, mk, lookup)
		if err != nil {
			return Decision{}, err
		}
		if ok {
			return Decision{Row: RowRepairForward, Reason: ReasonRecovering,
				Repair: &RepairRef{Ref: opstore.OpRef{EnrolmentID: mk.EnrolmentID, OpID: mk.OpID}, Step: mk.Step}}, nil
		}
		if !guard.Off(guard.PoolEpochJournalLost) {
			return Decision{Row: RowNextUnexplained, Reason: ReasonJournalLost}, nil
		}
	case mk.Epoch < hw && !guard.Off(guard.PoolEpochRolledBack):
		return Decision{Row: RowRolledBack, Reason: ReasonPoolRolledBack}, nil
	case mk.Epoch > hw+1 && !guard.Off(guard.PoolEpochJournalLost):
		return Decision{Row: RowAhead, Reason: ReasonJournalLost}, nil
	}
	// Reached only in a mutation build with a row's guard off.
	return Decision{Row: RowConsistent, Reason: ReasonReady}, nil
}

// repairable reports whether the store holds the operation the marker names,
// unfinished, on this pool, with its last record at the marker's position.
func repairable(pool string, mk *Marker, lookup OpLookup) (bool, error) {
	if len(mk.EnrolmentID) != 16 || len(mk.OpID) != 16 {
		return false, nil
	}
	op, ok, err := lookup(opstore.OpRef{EnrolmentID: mk.EnrolmentID, OpID: mk.OpID}, mk.Step)
	if err != nil {
		return false, fmt.Errorf("read the storage operation the marker names: %w", err)
	}
	if guard.Off(guard.PoolEpochRepairCheck) {
		return ok, nil
	}
	return ok && !storage.Terminal(op.GetSubStep()) && op.GetPool() == pool && op.GetLastSeq() == mk.JournalSeq, nil
}
