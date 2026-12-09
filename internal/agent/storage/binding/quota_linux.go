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

// Per-binding project quotas.
//
// A VM can write to its own disks, and with write access it can allocate
// blocks until the pool is full for every other VM on it. A per-binding
// project quota bounds that: each binding directory gets its own
// filesystem project id, with the inherit flag, so every file created in it
// is charged to the id, and a hard limit of the binding's virtual size plus
// slack. The agent holds no quota privilege; the host helper's filesystem
// role sets and clears the limit (QuotaHook).
//
// The id's life is journalled:
//
//   - it is allocated in the create's intent transaction (the lowest free
//     id of the configured range), before anything exists on the pool;
//   - the staged directory gets the id and its limit before any file is
//     created in it, so every file inherits it;
//   - a grow raises the limit before it extends the disk, and never lowers
//     it (the helper also refuses a limit below the id's usage);
//   - a create that is not performed clears the limit, removes its staging
//     and releases the id in the commit that records it not performed; a
//     delete clears the limit of the trashed directory, removes it, and
//     releases the id in its terminal commit. An id is never released while
//     a directory holding files of it may exist, so a new binding never
//     inherits another one's usage.
//
// The quota is not a boundary against the agent itself: the owner of an
// inode may change its project id, and the agent owns every binding file.
// That is also why a VM uid must never own a binding file (a VM reaches its
// disks through ACLs and descriptors only): a create refuses a VM uid equal
// to the agent's, and verification requires every file to be agent-owned.

import (
	"context"
	"errors"
	"fmt"

	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/journal/journalpb"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/fsx"
)

// quotaHard is the hard limit of a binding whose files' virtual sizes sum to
// virtual: virtual plus QuotaSlackPercent of it, at least QuotaSlackMinBytes
// of slack. ok is false on an overflow.
func quotaHard(virtual uint64) (uint64, bool) {
	slack := virtual / 100 * QuotaSlackPercent
	if slack < QuotaSlackMinBytes {
		slack = QuotaSlackMinBytes
	}
	return sumSizes(virtual, slack)
}

// projectOf returns the project id the binding holds and its record.
func (m *Manager) projectOf(ctx context.Context, vm string, b []byte) (uint32, *pb.StorageProject, bool, error) {
	var (
		id  uint32
		rec *pb.StorageProject
		ok  bool
	)
	err := m.o.Journal.View(ctx, func(tx *journal.Tx) error {
		var err error
		id, rec, ok, err = storage.ProjectOfBinding(tx, vm, b)
		return err
	})
	return id, rec, ok, err
}

// ownProject reports whether rec was allocated by the create ref.
func ownProject(rec *pb.StorageProject, ref StepRef) bool {
	return sameOpRef(rec.GetCreateOp(), ref)
}

// releaseProjectTx releases the binding's project id, if it holds one, in
// tx; when own is set only an id the create ref allocated is released.
func releaseProjectTx(tx *journal.Tx, vm string, b []byte, own bool, ref StepRef) error {
	id, rec, ok, err := storage.ProjectOfBinding(tx, vm, b)
	if err != nil || !ok {
		return err
	}
	if own && !ownProject(rec, ref) {
		return nil
	}
	return storage.ReleaseProject(tx, id)
}

// clearQuota makes the project id of the directory rel unlimited, when the
// directory exists and a hook is configured. It is hygiene, not a safety
// step: the id is released only once its files are gone, and the next set
// of the id replaces every limit. A failure is audited and does not stop
// the removal that follows.
func (m *Manager) clearQuota(ctx context.Context, root *fsx.Root, poolName, rel string, id uint32, ev AuditEvent) {
	if m.o.Quota == nil || id == 0 {
		return
	}
	d, err := root.OpenDir(rel)
	if notExist(err) {
		return
	}
	if err == nil {
		err = m.o.Quota.Clear(ctx, d, fsx.Location{Pool: poolName, Rel: rel}, id)
		_ = d.Close()
	}
	if err != nil {
		ev.Event, ev.Detail = "binding_quota_clear_failed", err.Error()
		m.audit(ev)
		return
	}
	m.trace("quota:clear:" + rel)
}

// setQuota gives the staged directory its project id and hard limit; it runs
// before any file is created in it.
func (c *createRun) setQuota(ctx context.Context) error {
	if !c.quota {
		return nil
	}
	if err := c.m.o.Quota.Set(ctx, c.stg, c.at(""), c.projectID, c.hard); err != nil {
		return notPerformed(ReasonQuotaUnavailable, fmt.Errorf("set the binding's project quota: %w", err))
	}
	c.m.trace("quota:set")
	return nil
}

// allocateProjectTx allocates the create's project id in its intent
// transaction. An exhausted range, or an id the binding still holds for
// another create, is returned as errNoProjectID.
func (c *createRun) allocateProjectTx(tx *journal.Tx) error {
	s := c.spec
	id, err := storage.AllocateProject(tx, c.m.o.ProjectIDs, &pb.StorageProject{Pool: s.Pool, VmUid: s.VMUID, BindingId: s.BindingID,
		CreateOp: &pb.StorageOpRef{EnrolmentId: c.ref.EnrolmentID, OpId: c.ref.OpID}})
	if errors.Is(err, storage.ErrNoProjectID) || errors.Is(err, storage.ErrProjectHeld) {
		return &noProjectID{err: err}
	}
	if err != nil {
		return err
	}
	c.projectID = id
	return nil
}

// noProjectID aborts an intent transaction that could not allocate an id.
type noProjectID struct{ err error }

func (e *noProjectID) Error() string { return e.err.Error() }

func (e *noProjectID) Unwrap() error { return e.err }

// recordHardTx records the hard limit set on the binding's project id.
func recordHardTx(tx *journal.Tx, id uint32, hard uint64) error {
	rec, ok, err := storage.GetProject(tx, id)
	if err != nil || !ok {
		return err
	}
	if hard <= rec.GetHardBytes() && !guard.Off(guard.StorageQuotaNeverLowered) {
		return nil
	}
	rec.HardBytes = hard
	return storage.PutProject(tx, id, rec)
}

// raiseQuota raises the binding's hard limit to cover the root disk at the
// grow's target, before the disk is extended. A binding without a project
// id has no quota to raise. It never lowers a limit. Every refusal is
// definite: nothing has changed yet.
func (r *resizeRun) raiseQuota(ctx context.Context, br *pb.StorageBinding) error {
	m := r.m
	id, rec, ok, err := m.projectOf(ctx, r.vm, r.b)
	if err != nil {
		return err
	}
	if !ok {
		return nil
	}
	if m.o.Quota == nil {
		return notPerformed(ReasonQuotaUnavailable, errors.New("the binding has a project quota and no quota hook is configured"))
	}
	var sizes []uint64
	for _, f := range br.GetFiles() {
		if f.GetRole() == pb.StorageFileRole_STORAGE_FILE_ROLE_ROOT {
			sizes = append(sizes, max(f.GetSizeMin(), r.target))
			continue
		}
		sizes = append(sizes, f.GetSizeMin())
	}
	virtual, ok := sumSizes(sizes...)
	if !ok {
		return notPerformed(ReasonInvalidRequest, errors.New("the binding's sizes overflow"))
	}
	want, ok := quotaHard(virtual)
	if !ok {
		return notPerformed(ReasonInvalidRequest, errors.New("the binding's quota overflows"))
	}
	if want <= rec.GetHardBytes() && !guard.Off(guard.StorageQuotaNeverLowered) {
		return nil
	}
	rel := bindingRel(r.vm, r.b)
	dir, err := r.root.OpenDir(rel)
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	if err := m.o.Quota.Set(ctx, dir, fsx.Location{Pool: r.pool, Rel: rel}, id, want); err != nil {
		return notPerformed(ReasonQuotaUnavailable, fmt.Errorf("raise the binding's project quota: %w", err))
	}
	m.trace("quota:set")
	r.projectID, r.hard = id, want
	return nil
}
