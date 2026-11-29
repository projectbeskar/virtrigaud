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
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strconv"

	"golang.org/x/sys/unix"
	"google.golang.org/protobuf/proto"

	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/journal/journalpb"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/fsx"
)

// Skip reasons of a binding adoption leaves in place.
const (
	skipName     = "unexpected_name"
	skipObject   = "unexpected_object"
	skipPresent  = "vmm_present"
	skipUnknown  = "vmm_evidence_unknown"
	skipPinError = "pin_failed"
)

// Adopt re-attaches a pool whose marker names a pool the store has no record
// of (a host recovered with a fresh store, or an agent whose store was
// lost): purge is the operator's acknowledgement that everything on it goes
// to the trash. It refuses while the VM scope cannot be verified or any VM
// leaf is populated. Each binding moves only with no-VMM evidence for its VM
// and a write pin on every file, held across the move and both directory
// fsyncs; a binding without evidence is skipped and reported, and the pool
// stays unregistered until the adoption is run again. Staging and cache
// entries move unconditionally (no VMM opens them). The pool is then
// registered with its old pool UUID and the next epoch. A marker of another
// host needs the take-over rule.
func (m *Manager) Adopt(ctx context.Context, peer *Peer, name string, purge bool, to TakeOver) (AdoptReport, error) {
	var rep AdoptReport
	err := m.admin("adopt", name, peer, func() (detail string, err error) {
		if !purge {
			return "", refused(name, ReasonRefused, "--purge is required")
		}
		p, err := m.pool(name)
		if err != nil {
			return "", err
		}
		p.mu.Lock()
		defer p.mu.Unlock()
		defer func() { _ = m.refreshLocked(ctx, p) }()
		var uuid string
		defer func() { m.faultOnSyncError(ctx, p, uuid, err) }()
		host, err := m.requireHost(ctx, name)
		if err != nil {
			return "", err
		}
		rec, ok, err := m.readRecord(ctx, name)
		if err != nil {
			return "", err
		}
		p.closeLocked()
		s, err := m.checkSite(p)
		if err != nil {
			return "", err
		}
		defer s.close()
		if s.marker == nil {
			return "", refused(name, ReasonMarkerInvalid, "nothing to adopt: "+errText(s.markerErr))
		}
		uuid = s.marker.PoolUUID
		if ok && placeholder(rec) {
			if rec.GetFault() != nil {
				return "", refused(name, ReasonFsyncFault, "acknowledge the fault first (ack-fault)")
			}
			ok = false // a record made only to carry a fault
		}
		// Only an adoption resumes an adoption: its purge operation is
		// recorded, and the record names the marker's pool.
		pending, err := pendingAdopt(ctx, m.o.Journal, name)
		if err != nil {
			return "", err
		}
		resume := ok && pending != nil && rec.GetState() == pb.StoragePoolState_STORAGE_POOL_STATE_REGISTERING && rec.GetPoolUuid() == s.marker.PoolUUID
		if ok && !resume && !guard.Off(guard.PoolAdoptUnknownOnly) {
			return "", refused(name, ReasonRefused, "the store has a record of this pool (use reregister)")
		}
		if resume && rec.GetFault() != nil {
			return "", refused(name, ReasonFsyncFault, "acknowledge the fault first (ack-fault)")
		}
		if err := m.checkTakeover(ctx, name, host, s.marker, to.FromHost, to.ConfirmHostDown); err != nil {
			return "", err
		}
		id, err := m.identify(name, s)
		if err != nil {
			return "", err
		}
		if resume && !guard.Off(guard.PoolAdoptResumeIdentity) {
			// An interrupted adoption continues only on the filesystem it
			// started on. The record's identity came from the first run's
			// probe; the marker is still the lost store's (perhaps written
			// on another device) until the adoption replaces it, so only the
			// probe is compared with the record, and of the marker only its
			// pool UUID (checked by the resume condition above).
			if f := identityMismatch(rec, id, recordMarker(rec)); f != "" {
				return "", refused(name, ReasonIdentityMismatch, f)
			}
		}
		if err := m.checkDuplicates(name, s.marker.PoolUUID); err != nil {
			return "", err
		}
		if m.o.Evidence == nil {
			return "", refused(name, ReasonRefused, "no VMM evidence source")
		}
		quiet, qerr := m.o.Evidence.ScopeQuiet(ctx)
		if (qerr != nil || !quiet) && !guard.Off(guard.PoolAdoptPopulatedRefused) {
			return "", refused(name, ReasonRefused, "the VM scope cannot be verified or a VM leaf is populated")
		}
		if err := m.ensureLayout(s); err != nil {
			return "", err
		}
		probes, err := m.probe(name, s)
		if err != nil {
			return "", err
		}
		opID := pending
		if opID == nil {
			opID = make([]byte, 16)
			if _, err := rand.Read(opID); err != nil {
				return "", fmt.Errorf("purge operation id: %w", err)
			}
		}
		next := &pb.StoragePool{PoolUuid: s.marker.PoolUUID, State: pb.StoragePoolState_STORAGE_POOL_STATE_REGISTERING}
		if resume {
			next = clonePool(rec)
		}
		m.identityRecord(next, p, s, id, probes)
		if next.GetEpochHw() < s.marker.Epoch {
			// The marker on the pool is absorbed: no later epoch may repeat it.
			next.EpochHw, next.LastMarker = s.marker.Epoch, s.marker.record()
		}
		intent := func() error {
			_, err := m.update(ctx, "adopt-intent", func(tx *journal.Tx) error {
				op := &pb.StorageOp{Kind: pb.StorageOpKind_STORAGE_OP_KIND_TRASH_GC, Pool: name, SubStep: pb.StorageSubStep_STORAGE_SUB_STEP_INTENT}
				if err := storage.PutInternalOp(tx, opID, op); err != nil {
					return err
				}
				return storage.PutPool(tx, name, next)
			})
			return err
		}
		intentFirst := !guard.Off(guard.PoolPurgeIntentFirst)
		if intentFirst {
			if err := intent(); err != nil {
				return "", err
			}
		}
		pg, err := m.newPurge(p, s, hex.EncodeToString(opID))
		if err != nil {
			return "", err
		}
		defer pg.close()
		if err := pg.bindings(ctx, m.o.Evidence, &rep); err != nil {
			return "", err
		}
		for _, d := range []string{dirStaging, "cache/tmp", "cache/sha256", "cache/trash"} {
			if err := pg.entries(d, &rep); err != nil {
				return "", err
			}
		}
		if !intentFirst {
			if err := intent(); err != nil {
				return "", err
			}
		}
		if len(rep.Skipped) > 0 {
			return fmt.Sprintf("moved=%d entries=%d skipped=%d", rep.Moved, rep.Entries, len(rep.Skipped)), errIncomplete
		}
		e := next.GetEpochHw() + 1
		mk := markerFor(next, name, host, e, opstore.OpRef{}, 0, 0)
		next.EpochHw, next.LastMarker = e, unconfirmed(mk, next.GetLastMarker())
		if _, err := m.update(ctx, "adopt-marker", func(tx *journal.Tx) error { return storage.PutPool(tx, name, next) }); err != nil {
			return "", err
		}
		if _, err := m.writeMarker(p, s.dir, mk); err != nil {
			return "", err
		}
		next.State, next.LastMarker = pb.StoragePoolState_STORAGE_POOL_STATE_READY, mk.record()
		if _, err := m.update(ctx, "adopted", func(tx *journal.Tx) error {
			next.RegisteredSeq = tx.Seq()
			op := &pb.StorageOp{Kind: pb.StorageOpKind_STORAGE_OP_KIND_TRASH_GC, Pool: name, SubStep: pb.StorageSubStep_STORAGE_SUB_STEP_DONE}
			if err := storage.PutInternalOp(tx, opID, op); err != nil {
				return err
			}
			return storage.PutPool(tx, name, next)
		}); err != nil {
			return "", err
		}
		rep.Epoch = e
		return fmt.Sprintf("moved=%d entries=%d epoch=%d", rep.Moved, rep.Entries, e), nil
	})
	if errors.Is(err, errIncomplete) {
		return rep, refused(name, ReasonNotRegistered, fmt.Sprintf("adoption incomplete: %d bindings skipped", len(rep.Skipped)))
	}
	return rep, err
}

// pendingAdopt returns the purge operation of an interrupted adoption of
// the pool, or nil.
func pendingAdopt(ctx context.Context, j *journal.Store, name string) ([]byte, error) {
	var id []byte
	err := j.View(ctx, func(tx *journal.Tx) error {
		return tx.ForEach(storage.BucketInternal, nil, func(k, v []byte) error {
			op := &pb.StorageOp{}
			if err := proto.Unmarshal(v, op); err != nil {
				return fmt.Errorf("decode internal operation: %w", err)
			}
			if id == nil && op.GetPool() == name && op.GetKind() == pb.StorageOpKind_STORAGE_OP_KIND_TRASH_GC && !storage.Terminal(op.GetSubStep()) {
				id = append([]byte(nil), k...)
			}
			return nil
		})
	})
	if err != nil {
		return nil, fmt.Errorf("read the internal operations: %w", err)
	}
	return id, nil
}

// purge moves pool entries into trash/<op32>/.
type purge struct {
	m     *Manager
	p     *pool
	s     *site
	trash *fsx.File
	vms   *fsx.File
	n     int
}

func (m *Manager) newPurge(p *pool, s *site, op32 string) (*purge, error) {
	trash, err := s.root.OpenDir(dirTrash)
	if err != nil {
		return nil, fmt.Errorf("open trash: %w", err)
	}
	defer func() { _ = trash.Close() }()
	d, err := trash.OpenDir(op32)
	if err != nil {
		if d, err = trash.Mkdir(op32, 0o700); err != nil {
			return nil, fmt.Errorf("create trash/%s: %w", op32, err)
		}
		if err := m.syncPoint(trash, guard.PoolSyncPurgeTrashMkdir); err != nil {
			_ = d.Close()
			return nil, err
		}
	}
	vms, err := s.root.OpenDir(dirVMs)
	if err != nil {
		_ = d.Close()
		return nil, fmt.Errorf("open vms: %w", err)
	}
	return &purge{m: m, p: p, s: s, trash: d, vms: vms}, nil
}

func (g *purge) close() {
	_ = g.trash.Close()
	_ = g.vms.Close()
}

// moveInto renames name from dir into the trash under a fresh short name
// (prefix + counter) and fsyncs both directories.
func (g *purge) moveInto(dir *fsx.File, name, prefix string) (string, error) {
	for {
		g.n++
		dst := prefix + strconv.Itoa(g.n)
		err := fsx.Rename(dir, name, g.trash, dst, fsx.RenameNoReplace)
		if errors.Is(err, unix.EEXIST) || errors.Is(err, unix.ENOTEMPTY) {
			continue
		}
		if err != nil {
			return "", fmt.Errorf("move %q to the trash: %w", name, err)
		}
		if err := g.m.syncPoint(dir, guard.PoolSyncPurgeSource); err != nil {
			return "", err
		}
		if err := g.m.syncPoint(g.trash, guard.PoolSyncPurgeTrash); err != nil {
			return "", err
		}
		return dst, nil
	}
}

// entries moves every entry of the pool directory rel to the trash.
func (g *purge) entries(rel string, rep *AdoptReport) error {
	dir, err := g.s.root.OpenDir(rel)
	if err != nil {
		return fmt.Errorf("open %s: %w", rel, err)
	}
	defer func() { _ = dir.Close() }()
	names, err := dir.ReadDirNames()
	if err != nil {
		return err
	}
	for _, n := range names {
		dst, err := g.moveInto(dir, n, "e")
		if err != nil {
			return err
		}
		rep.Entries++
		g.m.audit(AuditEvent{Event: "purge-entry", Pool: g.p.cfg.Name, Result: resultOK, Detail: strconv.Quote(rel+"/"+n) + " -> " + strconv.Quote("trash/"+dst)})
	}
	return nil
}

// bindings moves every binding directory vms/<vm>/<binding> to the trash
// under the fenced-delete evidence rule, and removes each VM directory it
// empties.
func (g *purge) bindings(ctx context.Context, ev VMMEvidence, rep *AdoptReport) error {
	vms, err := g.vms.ReadDirNames()
	if err != nil {
		return err
	}
	for _, vm := range vms {
		if !vmUIDRE.MatchString(vm) {
			rep.Skipped = append(rep.Skipped, strconv.Quote(vm)+": "+skipName)
			continue
		}
		vmDir, err := g.vms.OpenDir(vm)
		if err != nil {
			rep.Skipped = append(rep.Skipped, strconv.Quote(vm)+": "+skipObject)
			continue
		}
		bs, err := vmDir.ReadDirNames()
		if err != nil {
			_ = vmDir.Close()
			return err
		}
		left := 0
		for _, b := range bs {
			reason, err := g.binding(ctx, ev, vmDir, vm, b)
			if err != nil {
				_ = vmDir.Close()
				return err
			}
			if reason != "" {
				left++
				rep.Skipped = append(rep.Skipped, strconv.Quote(vm+"/"+b)+": "+reason)
				g.m.audit(AuditEvent{Event: "purge-skip", Pool: g.p.cfg.Name, Result: resultIncomplete, Detail: strconv.Quote(vm+"/"+b) + ": " + reason})
				continue
			}
			rep.Moved++
			g.m.audit(AuditEvent{Event: "purge-entry", Pool: g.p.cfg.Name, Result: resultOK, Detail: strconv.Quote("vms/"+vm+"/"+b) + " -> trash"})
		}
		_ = vmDir.Close()
		if left == 0 {
			if err := g.vms.Unlink(vm, true); err != nil {
				return fmt.Errorf("remove %q: %w", "vms/"+vm, err)
			}
			if err := g.m.syncPoint(g.vms, guard.PoolSyncPurgeVMs); err != nil {
				return err
			}
		}
	}
	return nil
}

// binding moves one binding directory, or returns why it stays.
func (g *purge) binding(ctx context.Context, ev VMMEvidence, vmDir *fsx.File, vm, b string) (string, error) {
	if !hex32RE.MatchString(b) {
		return skipName, nil
	}
	leafOK := func() string {
		empty, err := ev.LeafEmpty(ctx, vm)
		switch {
		case err != nil:
			return skipUnknown
		case !empty:
			return skipPresent
		}
		return ""
	}
	if !guard.Off(guard.PoolAdoptLeafEvidence) {
		if r := leafOK(); r != "" {
			return r, nil
		}
	}
	bdir, err := vmDir.OpenDir(b)
	if err != nil {
		return skipObject, nil
	}
	defer func() { _ = bdir.Close() }()
	names, err := bdir.ReadDirNames()
	if err != nil {
		return "", err
	}
	type pinned struct {
		f   *fsx.File
		ino uint64
	}
	var files []pinned
	defer func() {
		for _, f := range files {
			_ = f.f.Close() // closing the fd drops the pin
		}
	}()
	for _, n := range names {
		f, err := bdir.OpenFile(n, unix.O_RDWR|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_NOCTTY)
		if err != nil {
			return skipObject, nil
		}
		st, err := f.Stat()
		if err != nil || !st.IsRegular() {
			_ = f.Close()
			return skipObject, nil
		}
		files = append(files, pinned{f: f, ino: st.Ino})
	}
	slices.SortFunc(files, func(a, b pinned) int {
		switch {
		case a.ino < b.ino:
			return -1
		case a.ino > b.ino:
			return 1
		}
		return 0
	})
	if !guard.Off(guard.PoolAdoptPin) {
		for _, f := range files {
			if err := f.f.Pin(); err != nil {
				if errors.Is(err, fsx.ErrLockBusy) {
					return skipPresent, nil
				}
				return skipPinError, nil
			}
		}
	}
	if !guard.Off(guard.PoolAdoptRecheck) {
		if r := leafOK(); r != "" {
			return r, nil
		}
	}
	if _, err := g.moveInto(vmDir, b, "b"); err != nil {
		return "", err
	}
	return "", nil
}
