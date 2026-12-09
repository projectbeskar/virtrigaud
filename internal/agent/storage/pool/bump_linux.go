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

package pool

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"golang.org/x/sys/unix"

	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/journal/journalpb"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/fsx"
)

// ErrInDoubt reports a marker bump whose outcome is in doubt: the pool is
// latched not ready and the operation must hold. It wraps the cause.
var ErrInDoubt = errors.New("pool: marker bump in doubt")

// ErrNoRepair is returned by CommitRepair when no forward repair is pending
// for that operation.
var ErrNoRepair = errors.New("pool: no forward repair pending for that operation")

// Hold reasons recorded by the pool on an operation whose bump failed.
const (
	// HoldFsyncError: an fsync or I/O error during the bump.
	HoldFsyncError = "fsync_error"
	// HoldMarkerChanged: the marker changed under the agent.
	HoldMarkerChanged = "marker_changed"
)

// BumpRequest is the terminal of a binding operation that completed: the
// marker epoch is bumped and the terminal records are committed with the new
// epoch in one transaction.
type BumpRequest struct {
	// Ref is the owning operation.
	Ref opstore.OpRef
	// Step is the storage sub-key of the operation's record.
	Step uint16
	// Terminal writes the operation's terminal records. It runs inside the
	// transaction that records the new epoch.
	Terminal func(tx *journal.Tx) error
	// Hold writes the operation's hold when the bump fails. It runs inside
	// the transaction that records the fault (and, once the marker rename was
	// issued, the new epoch). Nil writes nothing.
	Hold func(tx *journal.Tx, reason string) error
	// Recovery admits the bump on a pool whose start-up recovery is running
	// (RECOVERING), for the terminal of an operation that recovery rolls
	// forward. It is refused while a forward repair is pending on the pool:
	// that operation's first commit (CommitRepair) must absorb the marker
	// already on the pool before any other bump.
	Recovery bool
}

// writeMarker writes mk into the pre-allocated next marker, fsyncs it,
// renames it over the marker and fsyncs the pool root. renamed reports
// whether the rename was issued: from then on the new marker may be durable
// on the pool whatever the returned error says.
func (m *Manager) writeMarker(p *pool, dir *fsx.File, mk *Marker) (renamed bool, err error) {
	b, err := EncodeMarker(mk)
	if err != nil {
		return false, err
	}
	if p.part == nil {
		if err := dir.Unlink(MarkerPartName, false); err != nil && !errors.Is(err, unix.ENOENT) {
			return false, fmt.Errorf("remove a stale next marker: %w", err)
		}
		f, err := fsx.ReserveMarker(dir, MarkerPartName, MaxMarkerSize)
		if err != nil {
			return false, fmt.Errorf("pre-allocate the marker: %w", err)
		}
		p.part = f
	}
	part := p.part
	defer func() {
		if renamed {
			_ = part.Close()
			p.part = nil
		}
	}()
	if err := part.WriteReserved(b); err != nil {
		return false, err
	}
	if err := part.Chmod(markerMode); err != nil {
		return false, err
	}
	if err := m.syncPoint(part, guard.PoolSyncMarker); err != nil {
		return false, err
	}
	if m.crashAt("before-marker-rename") {
		return false, errCrashed
	}
	renamed = true
	if err := fsx.Rename(dir, MarkerPartName, dir, MarkerName, fsx.RenameReplace); err != nil {
		_ = dir.Latch().Record("renameat2", MarkerName, err)
		return true, fmt.Errorf("rename the marker: %w", err)
	}
	if m.crashAt("after-marker-rename") {
		return true, errCrashed
	}
	if err := m.syncPoint(dir, guard.PoolSyncMarkerRoot); err != nil {
		return true, err
	}
	return true, nil
}

// markerFor returns the marker of epoch e for the pool record, written by
// ref/step (zero for an administration command).
func markerFor(rec *pb.StoragePool, name, host string, e uint64, ref opstore.OpRef, step uint16, seq uint64) *Marker {
	return &Marker{PoolUUID: rec.GetPoolUuid(), PoolName: name, HostID: host, FSType: rec.GetFsType(), FSUUID: rec.GetFsUuid(),
		Device: Device{Kind: rec.GetDevice().GetKind(), ID: rec.GetDevice().GetId()}, Epoch: e,
		EnrolmentID: ref.EnrolmentID, OpID: ref.OpID, Step: step, JournalSeq: seq}
}

// unconfirmed is the store's view of a marker whose rename is not yet known
// to be durable, with the marker it replaces.
func unconfirmed(mk *Marker, prev *pb.StorageMarker) *pb.StorageMarker {
	r := mk.record()
	r.Previous = cloneMarker(prev)
	if r.Previous != nil {
		r.Previous.Previous = nil
		r.Previous.RenameUnconfirmed = false
	}
	r.RenameUnconfirmed = true
	return r
}

// Bump is the terminal of a completed binding operation on a ready pool,
// under the pool mutex: the marker on the pool is read again and must be the
// one the store last wrote (else MARKER_CHANGED is latched and nothing is
// written to the pool); the marker of the next epoch is written into the
// pre-allocated space, fsynced, renamed and the pool root fsynced; then
// req.Terminal and the new epoch commit in one transaction.
//
// A failure before the rename leaves the epoch unchanged. A failure after it
// commits the new epoch with the fault (the marker may be durable), so that
// no later start mistakes it for a lost commit. Either way the pool latches
// FSYNC_FAULT, req.Hold is written and the error wraps ErrInDoubt. A pool
// that is not ready refuses with a *RefusedError and writes nothing.
func (m *Manager) Bump(ctx context.Context, name string, req BumpRequest) (uint64, error) {
	p, err := m.pool(name)
	if err != nil {
		return 0, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	m.mu.Lock()
	st := p.st
	m.mu.Unlock()
	usable := st.Ready || (req.Recovery && recoveryReason(st.Reason) && p.repair == nil)
	if (!usable || p.root == nil) && !guard.Off(guard.PoolBumpReady) {
		return 0, refused(name, st.Reason, st.Detail)
	}
	if p.root == nil {
		return 0, refused(name, st.Reason, st.Detail)
	}
	rec, ok, err := m.readRecord(ctx, name)
	if err != nil {
		return 0, err
	}
	if !ok {
		return 0, refused(name, ReasonNotRegistered, "")
	}
	var seq uint64
	err = m.o.Journal.View(ctx, func(tx *journal.Tx) error {
		op, ok, err := storage.GetOp(tx, req.Ref, req.Step)
		if err != nil {
			return err
		}
		if !ok || op.GetPool() != name {
			return refused(name, ReasonRefused, "no storage operation record on this pool")
		}
		seq = op.GetLastSeq()
		return nil
	})
	if err != nil {
		return 0, err
	}
	host, err := m.hostID(ctx)
	if err != nil {
		return 0, err
	}
	dir, err := p.root.Dir()
	if err != nil {
		return 0, fmt.Errorf("open pool root: %w", err)
	}
	defer func() { _ = dir.Close() }()

	if !guard.Off(guard.PoolMarkerReread) {
		mk, rerr := readMarker(dir, m.ownMarker)
		if rerr != nil || !mk.sameWriter(rec.GetLastMarker()) || mk.HostID != host || mk.PoolUUID != rec.GetPoolUuid() {
			m.setStatus(p, withReason(st, ReasonMarkerChanged))
			if cerr := m.commitFault(ctx, p, rec, pb.StorageFaultKind_STORAGE_FAULT_KIND_MARKER_CHANGED, req.Ref, nil, req.Hold, HoldMarkerChanged); cerr != nil {
				return 0, fmt.Errorf("%w: %w", ErrInDoubt, cerr)
			}
			return 0, fmt.Errorf("%w: %w", ErrInDoubt, refused(name, ReasonMarkerChanged, ""))
		}
	}
	if r, d := m.preparePart(p); r != "" {
		m.setStatus(p, withReason(st, r))
		if r == ReasonFsyncFault {
			_ = m.commitFault(ctx, p, rec, pb.StorageFaultKind_STORAGE_FAULT_KIND_FSYNC_ERROR, req.Ref, nil, nil, "")
		}
		return 0, refused(name, r, d)
	}
	e := rec.GetEpochHw() + 1
	mk := markerFor(rec, name, host, e, req.Ref, req.Step, seq)
	renamed, werr := m.writeMarker(p, dir, mk)
	if errors.Is(werr, errCrashed) {
		return 0, werr
	}
	if werr != nil {
		m.setStatus(p, withReason(st, ReasonFsyncFault))
		var absorb *pb.StorageMarker
		if renamed && !guard.Off(guard.PoolEpochAbsorb) {
			absorb = unconfirmed(mk, rec.GetLastMarker())
		}
		if cerr := m.commitFault(ctx, p, rec, pb.StorageFaultKind_STORAGE_FAULT_KIND_FSYNC_ERROR, req.Ref, absorb, req.Hold, HoldFsyncError); cerr != nil {
			return 0, fmt.Errorf("%w: %w: %w", ErrInDoubt, werr, cerr)
		}
		return 0, fmt.Errorf("%w: %w", ErrInDoubt, werr)
	}
	if m.crashAt("before-terminal-commit") {
		return 0, errCrashed
	}
	next := clonePool(rec)
	next.EpochHw, next.LastMarker = e, mk.record()
	_, err = m.update(ctx, "bump", func(tx *journal.Tx) error {
		if req.Terminal != nil {
			if err := req.Terminal(tx); err != nil {
				return err
			}
		}
		return storage.PutPool(tx, name, next)
	})
	if err != nil {
		// The marker is on the pool: the epoch is committed on its own, so
		// that the next start does not take the marker for a lost commit.
		if !guard.Off(guard.PoolEpochAbsorb) {
			if _, aerr := m.update(ctx, "absorb", func(tx *journal.Tx) error { return storage.PutPool(tx, name, next) }); aerr != nil {
				return 0, fmt.Errorf("%w: %w: %w", ErrInDoubt, err, aerr)
			}
		}
		return 0, err
	}
	if r, _ := m.preparePart(p); r != "" {
		m.setStatus(p, withReason(st, r))
		if r == ReasonFsyncFault {
			_ = m.commitFault(ctx, p, next, pb.StorageFaultKind_STORAGE_FAULT_KIND_FSYNC_ERROR, req.Ref, nil, nil, "")
		}
	} else {
		st.EpochHW = e
		m.setStatus(p, st)
	}
	return e, nil
}

func withReason(st Status, r Reason) Status {
	st.Reason, st.Detail = r, ""
	return st
}

// commitFault records a latched fault in the pool record (the first one is
// kept), with the new epoch when absorb is set, and the operation's hold.
func (m *Manager) commitFault(ctx context.Context, p *pool, rec *pb.StoragePool, kind pb.StorageFaultKind, ref opstore.OpRef,
	absorb *pb.StorageMarker, hold func(*journal.Tx, string) error, reason string) error {
	next := clonePool(rec)
	if absorb != nil {
		next.EpochHw, next.LastMarker = absorb.GetEpoch(), absorb
	}
	_, err := m.update(ctx, "fault", func(tx *journal.Tx) error {
		if next.GetFault() == nil && !guard.Off(guard.PoolFaultCommitted) {
			next.Fault = &pb.StorageFault{Kind: kind, OpRef: opRef(ref), AtSeq: tx.Seq()}
		}
		if hold != nil {
			if err := hold(tx, reason); err != nil {
				return err
			}
		}
		return storage.PutPool(tx, p.cfg.Name, next)
	})
	m.audit(AuditEvent{Event: "fault", Pool: p.cfg.Name, Result: resultOK, Detail: kind.String()})
	return err
}

func opRef(ref opstore.OpRef) *pb.StorageOpRef {
	if len(ref.EnrolmentID) == 0 && len(ref.OpID) == 0 {
		return nil
	}
	return &pb.StorageOpRef{EnrolmentId: bytes.Clone(ref.EnrolmentID), OpId: bytes.Clone(ref.OpID)}
}

// RecordFault latches an fsync or I/O error met by an operation on the pool
// and commits it to the pool record, where it stays until an operator
// acknowledges it. Later storage packages call it for every fsync error on
// the pool.
func (m *Manager) RecordFault(ctx context.Context, name string, ref opstore.OpRef, cause error) error {
	p, err := m.pool(name)
	if err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.root != nil {
		_ = p.root.Latch().Record("io", "operation", cause)
	}
	m.mu.Lock()
	st := p.st
	m.mu.Unlock()
	m.setStatus(p, withReason(st, ReasonFsyncFault))
	rec, ok, err := m.readRecord(ctx, name)
	if err != nil || !ok {
		return err
	}
	return m.commitFault(ctx, p, rec, pb.StorageFaultKind_STORAGE_FAULT_KIND_FSYNC_ERROR, ref, nil, nil, "")
}

// CommitRepair commits the first record of the operation the start-up table
// repairs forward (fn, whatever its outcome: done, a hold, not performed)
// together with the interrupted bump's epoch, which the store then absorbs.
func (m *Manager) CommitRepair(ctx context.Context, name string, ref opstore.OpRef, step uint16, fn func(tx *journal.Tx) error) error {
	p, err := m.pool(name)
	if err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.repair == nil || !bytes.Equal(p.repair.Ref.EnrolmentID, ref.EnrolmentID) || !bytes.Equal(p.repair.Ref.OpID, ref.OpID) || p.repair.Step != step {
		return ErrNoRepair
	}
	rec, ok, err := m.readRecord(ctx, name)
	if err != nil {
		return err
	}
	if !ok {
		return refused(name, ReasonNotRegistered, "")
	}
	next := clonePool(rec)
	if !guard.Off(guard.PoolEpochAbsorbRepair) {
		next.EpochHw, next.LastMarker = p.pending.Epoch, p.pending.record()
	}
	if _, err := m.update(ctx, "repair", func(tx *journal.Tx) error {
		if fn != nil {
			if err := fn(tx); err != nil {
				return err
			}
		}
		return storage.PutPool(tx, name, next)
	}); err != nil {
		return err
	}
	m.mu.Lock()
	failed := p.st.Reason == ReasonRecoveryFailed || (p.needRecovery && !guard.Off(guard.PoolRecoveryNeededSticky))
	m.mu.Unlock()
	p.repair, p.pending = nil, nil
	st := m.statusFromRecord(next)
	m.mu.Lock()
	st.Quota = st.Quota && p.st.Quota // the mount's enforcement, read at start
	m.mu.Unlock()
	if r, d := m.preparePart(p); r != "" {
		st.Reason, st.Detail = r, d
	} else {
		m.mu.Lock()
		recovered := m.recovered
		m.mu.Unlock()
		st.Reason = ReasonRecovering
		switch {
		case failed:
			st.Reason = ReasonRecoveryFailed
		case p.owesPass() && !guard.Off(guard.PoolRepairKeepsVerifyPass):
			// The verification pass the pool owes still has to run.
			st.Detail = detailVerifyPass
		case recovered:
			st.Reason = ReasonReady
		}
	}
	m.setStatus(p, st)
	return nil
}
