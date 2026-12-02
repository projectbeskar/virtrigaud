//go:build virtrigaud_dev && linux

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

package binding

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/journal/journalpb"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/pool"
)

// DefaultGrowRetryBatch bounds the held grows one maintenance pass runs
// again on a pool.
const DefaultGrowRetryBatch = 8

// growRetryLockWait bounds a maintenance pass's wait for one binding's lock:
// a binding a boot or another operation holds is left for a later pass, so
// that one busy binding never stalls the maintenance loop.
const growRetryLockWait = 30 * time.Second

// Who ran a held grow again, in its audit event.
const (
	retryByMaintenance = "maintenance"
	retryByBoot        = "boot"
	retryByOperator    = "resume-grow"
)

// GrowRetryResult is the outcome of one pass of RetryHeldGrows.
type GrowRetryResult struct {
	// Tried counts the held grows run again.
	Tried int
	// Resolved counts those of them that are no longer held: done, or not
	// performed (the binding is free again either way).
	Resolved int
	// More reports that retryable held grows were left for a later pass by
	// the batch bound.
	More bool
}

// growRetryLockWait is the wait for a binding's lock in a maintenance pass
// (tests shorten it).
func (m *Manager) growRetryLockWait() time.Duration {
	if m.h.retryLockWait > 0 {
		return m.h.retryLockWait
	}
	return growRetryLockWait
}

// heldRetryable reports whether op is a grow held for a retryable reason.
func heldRetryable(op *pb.StorageOp) bool {
	return op.GetKind() == pb.StorageOpKind_STORAGE_OP_KIND_RESIZE &&
		op.GetSubStep() == pb.StorageSubStep_STORAGE_SUB_STEP_HOLD && retryableHold(op.GetHoldReason())
}

// retryKey names a held grow in the retry's in-memory state.
func retryKey(poolName string, ref StepRef) string {
	return poolName + "/" + hexID(ref.EnrolmentID) + hexID(ref.OpID) + "/" + strconv.Itoa(int(ref.Step))
}

// noteHold records that a grow hold was written on the pool, so that the
// next retry pass scans it.
func (m *Manager) noteHold(poolName string) {
	m.retryMu.Lock()
	defer m.retryMu.Unlock()
	if m.holdGen == nil {
		m.holdGen = map[string]uint64{}
	}
	m.holdGen[poolName]++
}

// quiet reports whether the pool had no retryable held grow at the last pass
// and no grow hold was written since; it returns the hold count to pass to
// setQuiet.
func (m *Manager) quiet(poolName string) (bool, uint64) {
	m.retryMu.Lock()
	defer m.retryMu.Unlock()
	g := m.holdGen[poolName]
	q, ok := m.quietAt[poolName]
	return ok && q == g, g
}

// setQuiet records the outcome of a pass's scan of the pool.
func (m *Manager) setQuiet(poolName string, gen uint64, quiet bool) {
	m.retryMu.Lock()
	defer m.retryMu.Unlock()
	if m.quietAt == nil {
		m.quietAt = map[string]uint64{}
	}
	if quiet {
		m.quietAt[poolName] = gen
	} else {
		delete(m.quietAt, poolName)
	}
}

// orderForRetry sorts the pool's held grows by their last attempt (never
// tried first), then by record position, and forgets the attempts of grows
// that are no longer held.
func (m *Manager) orderForRetry(poolName string, held []storedOp) {
	m.retryMu.Lock()
	defer m.retryMu.Unlock()
	if m.lastTry == nil {
		m.lastTry = map[string]uint64{}
	}
	live := map[string]bool{}
	for _, o := range held {
		live[retryKey(poolName, o.ref)] = true
	}
	for k := range m.lastTry {
		if strings.HasPrefix(k, poolName+"/") && !live[k] {
			delete(m.lastTry, k)
		}
	}
	sort.SliceStable(held, func(i, j int) bool {
		ti, tj := m.lastTry[retryKey(poolName, held[i].ref)], m.lastTry[retryKey(poolName, held[j].ref)]
		if ti != tj {
			return ti < tj
		}
		return held[i].op.GetLastSeq() < held[j].op.GetLastSeq()
	})
}

// tried records an attempt at a held grow.
func (m *Manager) tried(poolName string, ref StepRef) {
	m.retryMu.Lock()
	defer m.retryMu.Unlock()
	m.tick++
	m.lastTry[retryKey(poolName, ref)] = m.tick
}

// RetryHeldGrows runs again, while the agent runs, at most limit (all when
// limit is not positive) grows of a ready pool that are held for a
// retryable reason (an fsync fault, a pool that was not ready, a read that
// failed, a binding directory that was missing), the least recently tried
// first, so that every held grow gets a turn. Each runs under its binding
// lock after its record is read again there; a grow whose record changed
// since the list (finished, or held for a hard reason) is left alone, a hard
// hold is never reopened, and a grow of a frozen or retired enrolment is
// left to the re-enrolment discard and a fenced Delete. Like recovery, a
// retry never extends a disk: it finishes a grow whose disk reached the
// target, or records it not performed when the disk is below it. A pool that
// is not ready is skipped, and so is a binding whose lock stays busy (More is
// then set). A pool that had no retryable held grow at the last pass, and no
// grow hold written since, is not scanned.
func (m *Manager) RetryHeldGrows(ctx context.Context, poolName string, limit int) (GrowRetryResult, error) {
	var res GrowRetryResult
	done, err := m.begin()
	if err != nil {
		return res, err
	}
	defer done()
	if st, ok := m.o.Pools.PoolStatus(poolName); !ok || !st.Ready {
		return res, nil
	}
	q, gen := m.quiet(poolName)
	if q {
		return res, nil
	}
	ops, err := m.poolOps(ctx, poolName)
	if err != nil {
		return res, err
	}
	active, err := m.currentEnrolment(ctx)
	if err != nil {
		return res, err
	}
	var held []storedOp
	for _, o := range ops {
		// A grow of a frozen or retired enrolment is the discard's: it takes
		// no batch slot and does not keep the pool from going quiet (the
		// check under the binding lock still refuses it).
		if heldRetryable(o.op) && bytes.Equal(o.ref.EnrolmentID, active) {
			held = append(held, o)
		}
	}
	m.setQuiet(poolName, gen, len(held) == 0)
	m.orderForRetry(poolName, held)
	if limit > 0 && len(held) > limit {
		held, res.More = held[:limit], true
	}
	var errs []error
	for _, o := range held {
		if ctx.Err() != nil {
			res.More = true
			break
		}
		m.tried(poolName, o.ref)
		if m.h.beforeRetryLock != nil {
			m.h.beforeRetryLock(o.ref)
		}
		lctx, cancel := context.WithTimeout(ctx, m.growRetryLockWait())
		lk, err := m.lockBinding(lctx, o.op.GetVmUid(), o.op.GetBindingId())
		cancel()
		if err != nil {
			if ctx.Err() == nil && lctx.Err() != nil {
				res.More = true // the binding is busy: a later pass
				continue
			}
			errs = append(errs, err)
			continue
		}
		out, err := m.retryHeldLocked(ctx, o.ref, o.op, retryByMaintenance)
		after, runErr := out.rec, out.runErr
		lk.Release()
		var re *pool.RefusedError
		switch {
		case errors.As(err, &re):
			continue // no longer a retryable held grow of a current enrolment, or the pool stopped being ready
		case err != nil:
			errs = append(errs, fmt.Errorf("retry the grow %s: %w", hexID(o.ref.OpID), err))
			continue
		}
		res.Tried++
		if after.GetSubStep() != pb.StorageSubStep_STORAGE_SUB_STEP_HOLD {
			res.Resolved++
			continue
		}
		m.o.Log.Info("a held grow is held again", "pool", poolName, "vm", o.op.GetVmUid(), "binding", hexID(o.op.GetBindingId()),
			"op", hexID(o.ref.OpID), "reason", after.GetHoldReason(), "error", errText(runErr))
	}
	return res, errors.Join(errs...)
}

// currentEnrolment returns the active enrolment's id when it is not retired,
// nil otherwise.
func (m *Manager) currentEnrolment(ctx context.Context) ([]byte, error) {
	var out []byte
	err := m.o.Journal.View(ctx, func(tx *journal.Tx) error {
		act, _, ok, err := opstore.ActiveEnrolmentTx(tx)
		if err != nil || !ok {
			return err
		}
		retired, err := opstore.EnrolmentRetiredTx(tx, act)
		if err != nil || retired {
			return err
		}
		out = append([]byte(nil), act...)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("read the active enrolment: %w", err)
	}
	return out, nil
}

// errText is err's text, or "" for nil.
func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// ResumeGrow runs the held grow of one binding again, for the operator's
// resume-grow command. It is refused (a *pool.RefusedError) when the binding
// has no held grow, when the grow is held for a reason that is not retryable
// (only a fenced Delete of the binding resolves such a hold: there is no
// force), when the grow's enrolment is frozen or retired, when the binding's
// pool is not ready, and when the binding's lock is not free within the
// bound (try again). A binding without a record whose grow is still held is
// resolved through that grow (not performed: there is nothing to grow). It
// returns the binding's pool and the outcome; a grow that is held again is
// an error that carries what held it.
func (m *Manager) ResumeGrow(ctx context.Context, vm string, b []byte) (string, string, error) {
	done, err := m.begin()
	if err != nil {
		return "", "", &pool.RefusedError{Reason: pool.ReasonRefused, Detail: "the disk bindings are closed"}
	}
	defer done()
	if !vmUIDRE.MatchString(vm) || len(b) != 16 {
		return "", "", &pool.RefusedError{Reason: pool.ReasonRefused, Detail: "malformed vm uid or binding id"}
	}
	br, ok, err := m.readBinding(ctx, vm, b)
	if err != nil {
		return "", "", err
	}
	poolName := br.GetPool()
	if !ok {
		o, found, err := m.heldGrowOf(ctx, vm, b, nil)
		if err != nil {
			return "", "", err
		}
		if !found {
			return "", "", &pool.RefusedError{Reason: pool.ReasonGrowNotHeld, Detail: "the binding has no record and no held grow"}
		}
		poolName = o.op.GetPool()
	}
	lctx, cancel := context.WithTimeout(ctx, m.growRetryLockWait())
	lk, err := m.lockBinding(lctx, vm, b)
	cancel()
	if err != nil {
		if ctx.Err() == nil && lctx.Err() != nil {
			return poolName, "", &pool.RefusedError{Pool: poolName, Reason: pool.ReasonGrowBindingBusy,
				Detail: "the binding is busy (a boot or another storage operation holds it); try again"}
		}
		return poolName, "", err
	}
	defer lk.Release()
	o, found, err := m.heldGrowOf(ctx, vm, b, br.GetOpenResize())
	if err != nil {
		return poolName, "", err
	}
	if !found {
		return poolName, "", &pool.RefusedError{Pool: poolName, Reason: pool.ReasonGrowNotHeld, Detail: "the binding has no held grow"}
	}
	out, err := m.retryHeldLocked(ctx, o.ref, o.op, retryByOperator)
	after, runErr := out.rec, out.runErr
	if err != nil {
		return poolName, "", err
	}
	switch after.GetSubStep() {
	case pb.StorageSubStep_STORAGE_SUB_STEP_DONE:
		return poolName, "the grow is done", nil
	case pb.StorageSubStep_STORAGE_SUB_STEP_NOT_PERFORMED:
		return poolName, "the grow was not performed (" + after.GetHoldReason() + "); the binding is free", nil
	}
	if runErr != nil {
		return poolName, "", fmt.Errorf("the grow is held again (%s): %w", after.GetHoldReason(), runErr)
	}
	return poolName, "", fmt.Errorf("the grow is held again (%s)", after.GetHoldReason())
}

// retryForBoot runs again, under the binding lock Boot holds, the held grow
// the binding's mark names when its hold is retryable, so that a grow held
// for a cause that has cleared does not refuse the boot. It returns the
// binding's record afterwards, and whether a retry ran (the pool may have
// changed since the boot checked it: a fault the retry met latches it). Any
// failure leaves the boot refused.
func (m *Manager) retryForBoot(ctx context.Context, vm string, b []byte, br *pb.StorageBinding) (*pb.StorageBinding, bool) {
	done, err := m.begin()
	if err != nil {
		return br, false
	}
	defer done()
	o, found, err := m.heldGrowOf(ctx, vm, b, br.GetOpenResize())
	if err != nil || !found || !sameOpRef(br.GetOpenResize(), o.ref) || !retryableHold(o.op.GetHoldReason()) {
		return br, false
	}
	out, err := m.retryHeldLocked(ctx, o.ref, o.op, retryByBoot)
	var re *pool.RefusedError
	ran := !errors.As(err, &re)
	if err != nil || out.runErr != nil {
		m.o.Log.Info("a held grow could not be finished for a boot", "vm", vm, "binding", hexID(b), "error", errText(errors.Join(err, out.runErr)))
	}
	if m.h.afterBootRetry != nil {
		m.h.afterBootRetry()
	}
	nb, ok, err := m.readBinding(ctx, vm, b)
	if err != nil || !ok {
		return br, ran
	}
	return nb, ran
}

// heldGrowOf returns the held grow record of a binding: the one mark names,
// else one held for a retryable reason, else any held grow of the binding.
func (m *Manager) heldGrowOf(ctx context.Context, vm string, b []byte, mark *pb.StorageOpRef) (storedOp, bool, error) {
	var out storedOp
	rank := 0 // 0 none, 1 any, 2 retryable, 3 named by the mark
	err := m.o.Journal.View(ctx, func(tx *journal.Tx) error {
		return tx.ForEach(storage.BucketOps, nil, func(k, v []byte) error {
			op := &pb.StorageOp{}
			if err := proto.Unmarshal(v, op); err != nil {
				return fmt.Errorf("%w: %w", storage.ErrCorruptRecord, err)
			}
			if op.GetKind() != pb.StorageOpKind_STORAGE_OP_KIND_RESIZE || op.GetSubStep() != pb.StorageSubStep_STORAGE_SUB_STEP_HOLD ||
				op.GetVmUid() != vm || !bytes.Equal(op.GetBindingId(), b) {
				return nil
			}
			ref, sub, err := storage.ParseOpKey(k)
			if err != nil {
				return nil //nolint:nilerr // a malformed key is skipped; compaction reports it
			}
			o := storedOp{ref: StepRef{EnrolmentID: ref.EnrolmentID, OpID: ref.OpID, Step: sub}, op: op}
			r := 1
			switch {
			case sameOpRef(mark, o.ref):
				r = 3
			case retryableHold(op.GetHoldReason()):
				r = 2
			}
			if r > rank {
				out, rank = o, r
			}
			return nil
		})
	})
	if err != nil {
		return out, false, fmt.Errorf("read the grows of the binding: %w", err)
	}
	return out, rank > 0, nil
}

// retried is the outcome of a retry of a held grow: the record afterwards
// (done, not performed, or held again) and the error the attempt ended with.
type retried struct {
	rec    *pb.StorageOp
	runErr error
}

// retryHeldLocked runs a held grow again; the caller holds its binding
// lock. The record is read again first (the list was read before the lock):
// a grow that is no longer held, held for a reason that is not retryable, of
// an enrolment that is frozen or retired, or on a pool that is not ready is
// refused (a *pool.RefusedError). Like recovery it runs in the record's
// mode and never extends the disk; each of its commits checks, in its
// transaction, that the record is still held and its enrolment current. It
// returns the record after the attempt and the error the attempt ended with.
func (m *Manager) retryHeldLocked(ctx context.Context, ref StepRef, scanned *pb.StorageOp, by string) (retried, error) {
	op := scanned
	if !guard.Off(guard.StorageGrowRetryRecheck) {
		cur, ok, err := getOp(ctx, m.o.Journal, ref)
		if err != nil {
			return retried{}, fmt.Errorf("read the grow record: %w", err)
		}
		if !ok {
			return retried{}, &pool.RefusedError{Pool: scanned.GetPool(), Reason: pool.ReasonGrowNotHeld, Detail: "the grow has no record"}
		}
		op = cur
	}
	if op.GetKind() != pb.StorageOpKind_STORAGE_OP_KIND_RESIZE || op.GetSubStep() != pb.StorageSubStep_STORAGE_SUB_STEP_HOLD {
		return retried{rec: op}, &pool.RefusedError{Pool: op.GetPool(), Reason: pool.ReasonGrowNotHeld, Detail: "the grow is not held"}
	}
	if !retryableHold(op.GetHoldReason()) && !guard.Off(guard.StorageGrowRetryHardRefused) {
		return retried{rec: op}, &pool.RefusedError{Pool: op.GetPool(), Reason: pool.ReasonGrowHardHold,
			Detail: "the grow is held for " + op.GetHoldReason() + ", which is not retryable: only a fenced Delete of the binding resolves it"}
	}
	current, err := m.enrolmentCurrent(ctx, ref.EnrolmentID)
	if err != nil {
		return retried{rec: op}, fmt.Errorf("read the grow's enrolment: %w", err)
	}
	if !current && !guard.Off(guard.StorageGrowRetryCurrentEnrolment) {
		return retried{rec: op}, &pool.RefusedError{Pool: op.GetPool(), Reason: pool.ReasonGrowEnrolmentFrozen,
			Detail: "the grow's enrolment is frozen or retired: the re-enrolment discard folds it into the binding, and only a fenced Delete of the binding resolves it"}
	}
	st, ok := m.o.Pools.PoolStatus(op.GetPool())
	if !ok {
		return retried{rec: op}, &pool.RefusedError{Pool: op.GetPool(), Reason: pool.ReasonNotRegistered, Detail: "the binding's pool is not configured"}
	}
	if !st.Ready {
		return retried{rec: op}, &pool.RefusedError{Pool: op.GetPool(), Reason: st.Reason, Detail: "the pool is not ready"}
	}
	root, err := m.root(op.GetPool(), false)
	if err != nil {
		return retried{rec: op}, &pool.RefusedError{Pool: op.GetPool(), Reason: st.Reason, Detail: "the pool is not ready: " + err.Error()}
	}
	if m.h.afterRetryChecks != nil {
		m.h.afterRetryChecks(ref)
	}
	r := &resizeRun{m: m, ref: ref, vm: op.GetVmUid(), b: op.GetBindingId(), pool: op.GetPool(), root: root, rec: op,
		target: op.GetTarget().GetSizeBytes(), frozen: !current && !guard.Off(guard.StorageFrozenNoRollForward), retry: true}
	runErr := r.resumeMode(ctx)
	// The read-back and the audit run on a detached context: a pass that
	// reached its deadline after the roll-forward committed still records
	// who ran it.
	dctx, cancel := m.detached(ctx)
	defer cancel()
	after, ok, err := getOp(dctx, m.o.Journal, ref)
	if err != nil {
		return retried{rec: op, runErr: runErr}, fmt.Errorf("read the grow record after the retry: %w", err)
	}
	if !ok {
		// The re-enrolment discard folded the grow into its binding while it
		// ran: nothing of the retry was written.
		return retried{rec: op, runErr: runErr}, &pool.RefusedError{Pool: op.GetPool(), Reason: pool.ReasonGrowEnrolmentFrozen,
			Detail: "the grow's record was folded into the binding while it ran; only a fenced Delete of the binding resolves it"}
	}
	ev := r.event("binding_grow_retried", by)
	ev.Detail = after.GetSubStep().String()
	if after.GetHoldReason() != "" {
		ev.Detail += " " + after.GetHoldReason()
	}
	if runErr != nil && after.GetSubStep() == pb.StorageSubStep_STORAGE_SUB_STEP_HOLD {
		ev.Detail += ": " + runErr.Error()
	}
	m.audit(ev)
	return retried{rec: after, runErr: runErr}, nil
}
