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

package opstore

import (
	"fmt"

	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/journal/journalpb"
)

// This file holds the read-only helpers the storage records use inside their
// own transactions. They exist so that the storage package never decodes
// records whose encoding this package owns, and never calls a Store method
// (which would take the store lock, held by recovery while it asks the
// executor).

// OpRunnableTx reports whether the operation (enrolmentID, opID) may still
// commit an effect: its record exists, is Executing, and its enrolment is the
// active one (so neither frozen nor retired). It reads inside tx and takes no
// lock. A storage step uses it, in the transaction that commits its publish,
// in place of the concurrent-change check the step transitions make, which a
// storage commit does not go through.
//
// It returns an error only when a record cannot be read; every "no" answer is
// false with a nil error.
func OpRunnableTx(tx *journal.Tx, enrolmentID, opID []byte) (bool, error) {
	if len(enrolmentID) != idLen || len(opID) != idLen {
		return false, nil
	}
	if !guard.Off(guard.OpRunnableEnrolment) {
		act, err := activeEnrolment(tx)
		if err != nil {
			return false, fmt.Errorf("read active enrolment: %w", err)
		}
		if act == nil || !sameBytes(act.GetEnrolmentId(), enrolmentID) {
			return false, nil
		}
		retired, err := isRetired(tx, enrolmentID)
		if err != nil {
			return false, fmt.Errorf("read retired enrolments: %w", err)
		}
		if retired {
			return false, nil
		}
	}
	rec := &pb.OpRecord{}
	ok, err := get(tx, bucketOps, opKey(enrolmentID, opID), rec)
	if err != nil {
		return false, fmt.Errorf("read operation record: %w", err)
	}
	if !ok {
		return false, nil
	}
	if rec.GetState() != pb.OpState_OP_STATE_EXECUTING && !guard.Off(guard.OpRunnableExecuting) {
		return false, nil
	}
	return true, nil
}

// OpStateTx returns the state of the operation's record, and whether the
// record exists. A compacted operation has no record: ok is false.
func OpStateTx(tx *journal.Tx, enrolmentID, opID []byte) (state OpState, ok bool, err error) {
	rec := &pb.OpRecord{}
	ok, err = get(tx, bucketOps, opKey(enrolmentID, opID), rec)
	if err != nil {
		return 0, false, fmt.Errorf("read operation record: %w", err)
	}
	return rec.GetState(), ok, nil
}

// OpTombstonedTx reports whether the operation has an op_id tombstone (it is
// terminal).
func OpTombstonedTx(tx *journal.Tx, enrolmentID, opID []byte) (bool, error) {
	return has(tx, bucketTombstones, opKey(enrolmentID, opID))
}

// VMTombstoneKey is the key of a VM tombstone, lp(vm_uid) || binding_id. The
// storage tombstone of a binding uses the same key.
func VMTombstoneKey(vmUID string, bindingID []byte) []byte { return vmTombstoneKey(vmUID, bindingID) }

// VMTombstonedTx reports whether a Delete of the VM placement completed.
func VMTombstonedTx(tx *journal.Tx, vmUID string, bindingID []byte) (bool, error) {
	return has(tx, bucketVMTombstones, vmTombstoneKey(vmUID, bindingID))
}

// RetiredEnrolmentsTx returns the enrolments whose records were discarded
// after a confirmed freeze (AgentMeta.retired_enrolment_ids).
func RetiredEnrolmentsTx(tx *journal.Tx) ([][]byte, error) {
	m, err := readAgentMeta(tx)
	if err != nil {
		return nil, fmt.Errorf("read agent meta: %w", err)
	}
	out := make([][]byte, 0, len(m.GetRetiredEnrolmentIds()))
	for _, r := range m.GetRetiredEnrolmentIds() {
		out = append(out, append([]byte(nil), r...))
	}
	return out, nil
}

// EnrolmentRetiredTx reports whether id names a retired enrolment.
func EnrolmentRetiredTx(tx *journal.Tx, id []byte) (bool, error) { return isRetired(tx, id) }

// ActiveEnrolmentTx returns the active enrolment's identifier and host
// identity, read inside tx. ok is false when the agent has no active
// enrolment (never enrolled, or its enrolment is frozen). The storage pools
// bind a pool to the enrolled host identity with it, never to a host name.
func ActiveEnrolmentTx(tx *journal.Tx) (id []byte, hostID string, ok bool, err error) {
	e, err := activeEnrolment(tx)
	if err != nil {
		return nil, "", false, fmt.Errorf("read active enrolment: %w", err)
	}
	if e == nil {
		return nil, "", false, nil
	}
	return append([]byte(nil), e.GetEnrolmentId()...), e.GetHostId(), true, nil
}
