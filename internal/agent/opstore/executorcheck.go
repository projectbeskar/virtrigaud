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
	"context"
	"errors"
	"fmt"

	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/journal/journalpb"
)

// ExecutorIdentity is the executor an agent runs with: the name it was
// started with and the version of the plans it returns. Executor.Plan must
// return the same plan for a kind for the life of an enrolment, so the store
// remembers the identity and refuses to be served by another one while that
// could answer wrongly for effects the first one made.
type ExecutorIdentity struct {
	// Name is the executor's name.
	Name string
	// PlanVersion is the version of the plans the executor returns.
	PlanVersion uint32
}

// ErrExecutorChanged is wrapped by CheckExecutor when the store was last
// started with another executor and cannot be served by this one.
var ErrExecutorChanged = errors.New("the store was started with another executor")

// errOpenOp stops the scan for a non-terminal operation at the first one.
var errOpenOp = errors.New("open operation found")

// hasOpenOps reports whether any operation record is not terminal.
func hasOpenOps(tx *journal.Tx) (bool, error) {
	err := tx.ForEach(bucketOps, nil, func(_, v []byte) error {
		rec := &pb.OpRecord{}
		if err := unmarshalRecord(v, rec); err != nil {
			return err
		}
		if !Terminal(rec.GetState()) {
			return errOpenOp
		}
		return nil
	})
	if errors.Is(err, errOpenOp) {
		return true, nil
	}
	return false, err
}

// CheckExecutor reads the executor identity the store remembers and refuses
// (wrapping ErrExecutorChanged) when id cannot serve it. It writes nothing,
// so it can run before continuity is established. A store that remembers no
// executor is refused only when it already holds storage records
// (hasStorageRecords), which no executor of the store's earlier life can
// have written without recording its name.
//
//   - A different name is refused while the store holds any storage record
//     or an enrolment has an operation that is not terminal: the other
//     executor would resolve a storage step by its own inspection (absent)
//     and report a definite failure while disks exist.
//   - The same name with a different plan version is refused only while an
//     enrolment has an operation that is not terminal.
//
// hasStorageRecords reads inside the given transaction; nil means the
// caller's executors have no storage records.
func (s *Store) CheckExecutor(ctx context.Context, id ExecutorIdentity, hasStorageRecords func(*journal.Tx) (bool, error)) error {
	return s.j.View(ctx, func(tx *journal.Tx) error {
		m, err := readAgentMeta(tx)
		if err != nil {
			return err
		}
		switch {
		case m.GetExecutorName() == "":
			// Nothing recorded: only storage records speak against the
			// executor.
			return refuseOnStorage(tx, id, hasStorageRecords)
		case m.GetExecutorName() == id.Name && m.GetExecutorPlanVersion() == id.PlanVersion:
			return nil
		case m.GetExecutorName() != id.Name:
			if err := refuseOnStorage(tx, id, hasStorageRecords); err != nil {
				return err
			}
			if guard.Off(guard.ExecutorChangedOpenOps) {
				return nil
			}
			return refuseOnOpenOps(tx, fmt.Sprintf("executor %q, recorded %q", id.Name, m.GetExecutorName()))
		default:
			if guard.Off(guard.ExecutorPlanVersionOpenOps) {
				return nil
			}
			return refuseOnOpenOps(tx, fmt.Sprintf("executor %q plan version %d, recorded %d",
				id.Name, id.PlanVersion, m.GetExecutorPlanVersion()))
		}
	})
}

// refuseOnOpenOps returns an ErrExecutorChanged error naming what changed
// when an enrolment has an operation that is not terminal.
func refuseOnOpenOps(tx *journal.Tx, what string) error {
	open, err := hasOpenOps(tx)
	if err != nil {
		return fmt.Errorf("look for open operations: %w", err)
	}
	if open {
		return fmt.Errorf("%w: %s, and an operation is not terminal", ErrExecutorChanged, what)
	}
	return nil
}

// refuseOnStorage returns an ErrExecutorChanged error when the store holds a
// storage record.
func refuseOnStorage(tx *journal.Tx, id ExecutorIdentity, hasStorageRecords func(*journal.Tx) (bool, error)) error {
	if hasStorageRecords == nil || guard.Off(guard.ExecutorChangedStorage) {
		return nil
	}
	found, err := hasStorageRecords(tx)
	if err != nil {
		return fmt.Errorf("look for storage records: %w", err)
	}
	if found {
		return fmt.Errorf("%w: executor %q, and the store holds storage records", ErrExecutorChanged, id.Name)
	}
	return nil
}

// runBeforeDiscard calls Options.BeforeDiscard for prev when the store would
// discard it: prev is frozen. The hook never runs for an enrolment that is
// not frozen (a refused confirmation of the active enrolment must change
// nothing), and an error from it postpones the discard.
func (s *Store) runBeforeDiscard(ctx context.Context, prev []byte) error {
	if s.opts.BeforeDiscard == nil {
		return nil
	}
	if !guard.Off(guard.BeforeDiscardFrozenOnly) {
		frozen := false
		if err := s.j.View(ctx, func(tx *journal.Tx) error {
			e := &pb.Enrolment{}
			ok, err := get(tx, bucketEnrolments, prev, e)
			frozen = ok && e.GetState() == pb.EnrolmentState_ENROLMENT_STATE_FROZEN
			return err
		}); err != nil {
			return fmt.Errorf("read enrolment: %w", err)
		}
		if !frozen {
			return nil
		}
	}
	if guard.Off(guard.BeforeDiscardHook) {
		return nil
	}
	return s.opts.BeforeDiscard(ctx, append([]byte(nil), prev...))
}

// RecordExecutor remembers id as the executor of the store. It commits, so it
// runs after continuity is established, and only after CheckExecutor
// accepted id. It writes nothing when id is already recorded.
func (s *Store) RecordExecutor(ctx context.Context, id ExecutorIdentity) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var same bool
	if err := s.j.View(ctx, func(tx *journal.Tx) error {
		m, err := readAgentMeta(tx)
		same = m.GetExecutorName() == id.Name && m.GetExecutorPlanVersion() == id.PlanVersion
		return err
	}); err != nil {
		return fmt.Errorf("record executor: %w", err)
	}
	if same {
		return nil
	}
	if _, err := s.j.Update(ctx, func(tx *journal.Tx) error {
		m, err := readAgentMeta(tx)
		if err != nil {
			return err
		}
		m.ExecutorName, m.ExecutorPlanVersion = id.Name, id.PlanVersion
		return put(tx, bucketMeta, keyAgentMeta, m)
	}); err != nil {
		return fmt.Errorf("record executor: %w", err)
	}
	return nil
}
