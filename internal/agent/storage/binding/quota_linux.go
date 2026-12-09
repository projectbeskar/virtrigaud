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

	"google.golang.org/protobuf/proto"

	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/journal/journalpb"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/fsx"
)

// errQuotaPermanent marks a quota refusal that no retry can clear (the
// request itself, or the binding, does not fit the rules); an online grow
// holds on it for an operator rather than retrying.
var errQuotaPermanent = errors.New("permanent quota refusal")

// permanentQuotaRefusal reports a definite quota refusal no retry clears:
// an invalid request (above the per-binding maximum, an overflow) or one
// marked errQuotaPermanent.
func permanentQuotaRefusal(se *Error) bool {
	return se.Reason == ReasonInvalidRequest || errors.Is(se.Err, errQuotaPermanent)
}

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
	if c.m.o.RequireQuota && !guard.Off(guard.StorageQuotaReadback) {
		// The id and its inheritance are read back on the agent's own
		// descriptor: under the regulated profile a binding is never
		// created with a quota that does not hold.
		id, inherit, err := c.m.readProjectOf(c.stg)
		if err != nil || id != c.projectID || !inherit {
			return notPerformed(ReasonQuotaUnavailable, errors.Join(fmt.Errorf("the staged directory reads project id %d (inherit %v), want %d", id, inherit, c.projectID), err))
		}
	}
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
// grow's target (raiseTo).
func (r *resizeRun) raiseQuota(ctx context.Context, br *pb.StorageBinding) error {
	return r.m.raiseTo(ctx, r.root, r.pool, r.vm, r.b, br, r.target)
}

// raiseTo raises the binding's hard limit to cover its root disk at target,
// before the disk grows. It never lowers a limit: the limit set is at least
// the highest one ever recorded as about to be set, which is recorded before
// the helper is asked (a crash after the set leaves the limit on the
// filesystem above the confirmed one). A binding without a project id has
// no quota to raise, unless the regulated profile requires one. A grow the
// recorded limit already covers raises nothing, whatever the mount's state;
// one that needs a raise on a mount that does not enforce project quotas
// now is refused (QUOTA_UNAVAILABLE, retryable). Every refusal is definite:
// the disk is unchanged.
func (m *Manager) raiseTo(ctx context.Context, root *fsx.Root, poolName, vm string, b []byte, br *pb.StorageBinding, target uint64) error {
	id, rec, ok, err := m.projectOf(ctx, vm, b)
	if err != nil {
		return err
	}
	if !ok {
		if m.o.RequireQuota && !guard.Off(guard.StorageRegulatedGrowNeedsProject) {
			return notPerformed(ReasonQuotaUnavailable, fmt.Errorf("%w: the regulated profile requires a project quota and the binding has none", errQuotaPermanent))
		}
		return nil
	}
	if m.o.Quota == nil {
		return notPerformed(ReasonQuotaUnavailable, errors.New("the binding has a project quota and no quota hook is configured"))
	}
	var sizes []uint64
	for _, f := range br.GetFiles() {
		if f.GetRole() == pb.StorageFileRole_STORAGE_FILE_ROLE_ROOT {
			sizes = append(sizes, max(f.GetSizeMin(), target))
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
	if m.o.QuotaMaxBytes > 0 && want > m.o.QuotaMaxBytes {
		return notPerformed(ReasonInvalidRequest, fmt.Errorf("the binding's quota %d is above the per-binding maximum %d", want, m.o.QuotaMaxBytes))
	}
	if want <= rec.GetHardBytes() && !guard.Off(guard.StorageQuotaNeverLowered) {
		// Already covered by the recorded limit: nothing is raised, so the
		// mount's enforcement does not matter to this grow.
		return nil
	}
	if !guard.Off(guard.StorageQuotaCurrentMount) {
		if enforced, err := m.o.Pools.QuotaEnforced(poolName); err != nil || !enforced {
			// The binding has a project id, so its limit will bound it
			// again once the mount enforces quotas again: a disk grown now
			// without a raise would then fail its writes (EDQUOT). Refuse
			// the grow until enforcement is back (a transient refusal),
			// whatever the profile.
			if m.o.RequireQuota || !guard.Off(guard.StorageGrowUnenforcedRefused) {
				return notPerformed(ReasonQuotaUnavailable, errors.Join(errors.New("the pool's mount does not enforce project quotas now"), err))
			}
			return nil
		}
	}
	setTo := want
	if !guard.Off(guard.StorageGrowIntendedHard) {
		setTo = max(want, rec.GetHardBytes(), rec.GetIntendedHardBytes())
		if setTo > rec.GetIntendedHardBytes() {
			if err := m.update(ctx, "quota-intended", func(tx *journal.Tx) error {
				cur, ok, err := storage.GetProject(tx, id)
				if err != nil || !ok {
					return errors.Join(errors.New("the binding's project record vanished"), err)
				}
				cur.IntendedHardBytes = max(cur.GetIntendedHardBytes(), setTo)
				return storage.PutProject(tx, id, cur)
			}); err != nil {
				return err
			}
		}
	}
	rel := bindingRel(vm, b)
	dir, err := root.OpenDir(rel)
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	if err := m.o.Quota.Set(ctx, dir, fsx.Location{Pool: poolName, Rel: rel}, id, setTo); err != nil {
		return notPerformed(ReasonQuotaUnavailable, fmt.Errorf("raise the binding's project quota: %w", err))
	}
	m.trace("quota:set")
	return m.update(ctx, "quota-raised", func(tx *journal.Tx) error { return recordHardTx(tx, id, setTo) })
}

// PrepareOnlineGrow raises the binding's project quota to cover its root
// disk at target before the VMM grows the disk while the VM runs (the step
// before the VMM's resize; RecordOnlineGrow records the grow after it), so
// the guest never meets the old limit on the grown disk. It changes nothing
// but the limit: every failure is definite (wraps executor.ErrNotPerformed)
// and the VMM must not grow the disk then. A binding without a quota needs
// nothing (unless the regulated profile requires one).
func (m *Manager) PrepareOnlineGrow(ctx context.Context, vm string, b []byte, target uint64) error {
	done, err := m.begin()
	if err != nil {
		return notPerformed(ReasonStorageNotReady, err)
	}
	defer done()
	if !vmUIDRE.MatchString(vm) || len(b) != 16 || target == 0 || target > MaxSize {
		return notPerformed(ReasonInvalidRequest, errors.New("malformed vm uid, binding id or target"))
	}
	if guard.Off(guard.StorageOnlineGrowQuotaFirst) {
		return nil
	}
	held, err := m.lockBinding(ctx, vm, b)
	if err != nil {
		return notPerformed(ReasonStorageNotReady, err)
	}
	defer held.Release()
	br, ok, err := m.readBinding(ctx, vm, b)
	switch {
	case err != nil:
		return notPerformed(ReasonStorageNotReady, err)
	case !ok:
		return notPerformed(ReasonNoBinding, nil)
	case br.GetState() != pb.StorageBindingState_STORAGE_BINDING_STATE_LIVE:
		return notPerformed(ReasonBindingNotLive, errors.New("binding "+br.GetState().String()))
	case target < storeRootSizeMin(br):
		return notPerformed(ReasonShrinkRefused, nil)
	}
	st, ok := m.o.Pools.PoolStatus(br.GetPool())
	if !ok || !st.Ready {
		return notPerformed(ReasonStorageNotReady, nil)
	}
	root, err := m.o.Pools.Root(br.GetPool(), false)
	if err != nil {
		return notPerformed(ReasonStorageNotReady, err)
	}
	if err := m.raiseTo(ctx, root, br.GetPool(), vm, b, br, target); err != nil {
		var se *Error
		if errors.As(err, &se) {
			return se
		}
		return notPerformed(ReasonQuotaUnavailable, err)
	}
	return nil
}

// quotaRequiredMissing reports, under the regulated profile, a binding that
// has no project quota: it is refused a boot and a grow, and reported at
// start.
func (m *Manager) quotaRequiredMissing(ctx context.Context, vm string, b []byte) (bool, error) {
	if !m.o.RequireQuota || guard.Off(guard.StorageRegulatedGrowNeedsProject) {
		return false, nil
	}
	_, _, ok, err := m.projectOf(ctx, vm, b)
	return !ok, err
}

// reportUnquotaed audits, under the regulated profile, every binding of the
// pool that has no project quota (one created before the host required
// them). Such a binding is refused a boot and a grow until it is deleted.
func (m *Manager) reportUnquotaed(ctx context.Context, poolName string) error {
	if !m.o.RequireQuota {
		return nil
	}
	type key struct {
		vm string
		b  []byte
	}
	var keys []key
	if err := m.o.Journal.View(ctx, func(tx *journal.Tx) error {
		return tx.ForEach(storage.BucketBindings, nil, func(k, v []byte) error {
			vm, b, err := storage.ParseBindingKey(k)
			if err != nil {
				return err
			}
			br := &pb.StorageBinding{}
			if err := proto.Unmarshal(v, br); err != nil {
				return fmt.Errorf("%w: %w", storage.ErrCorruptRecord, err)
			}
			if br.GetPool() == poolName {
				keys = append(keys, key{vm: vm, b: b})
			}
			return nil
		})
	}); err != nil {
		return err
	}
	for _, k := range keys {
		missing, err := m.quotaRequiredMissing(ctx, k.vm, k.b)
		if err != nil {
			return err
		}
		if missing {
			m.audit(AuditEvent{Event: "binding_without_quota", Pool: poolName, VM: k.vm, Binding: hexID(k.b), Reason: ReasonQuotaUnavailable,
				Detail: "the regulated profile requires a project quota; the binding is refused boots and grows"})
		}
	}
	return nil
}

// readProjectOf reads a directory's project id and inheritance flag (a test
// hook can stand for a filesystem without project ids).
func (m *Manager) readProjectOf(f *fsx.File) (uint32, bool, error) {
	if m.h.readProject != nil {
		return m.h.readProject(f)
	}
	return f.ProjectAttr()
}
