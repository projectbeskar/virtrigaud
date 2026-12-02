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
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/journal/journalpb"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/fsx"
)

// admin wraps an administration command: it audits the outcome with the
// peer, whatever it is.
func (m *Manager) admin(event, name string, peer *Peer, fn func() (string, error)) error {
	detail, err := fn()
	return m.auditCommand(event, name, peer, detail, err)
}

// auditCommand audits one administration command's outcome with its peer
// and returns err.
func (m *Manager) auditCommand(event, name string, peer *Peer, detail string, err error) error {
	ev := AuditEvent{Event: event, Pool: name, Peer: peer, Result: resultOK, Detail: detail}
	var re *RefusedError
	switch {
	case errors.As(err, &re):
		ev.Result, ev.Reason, ev.Detail = resultRefused, re.Reason, re.Detail
	case errors.Is(err, errIncomplete):
		ev.Result = resultIncomplete
	case err != nil:
		ev.Result, ev.Detail = resultError, err.Error()
	}
	m.audit(ev)
	return err
}

// errIncomplete reports an adoption that skipped bindings; it is run again.
var errIncomplete = errors.New("pool: adoption incomplete")

// checkSite opens the site for an administration command and refuses a path
// that cannot be a pool: not a mount root, not on the mounted device, an
// unsupported filesystem, a root the agent does not own.
func (m *Manager) checkSite(p *pool) (*site, error) {
	s, reason, detail, err := m.openSite(p, fsx.NewLatch(nil))
	if err != nil {
		return nil, err
	}
	if reason != "" {
		return nil, refused(p.cfg.Name, reason, detail)
	}
	if d := checkFSType(s.mount.FSType); d != "" {
		s.close()
		return nil, refused(p.cfg.Name, ReasonUnsupportedFS, d)
	}
	st, err := s.dir.Stat()
	if err != nil {
		s.close()
		return nil, fmt.Errorf("stat pool root: %w", err)
	}
	if int(st.UID) != m.agentUID && !guard.Off(guard.PoolRootOwner) {
		s.close()
		return nil, refused(p.cfg.Name, ReasonUnsupportedFS, "the pool root is not owned by the agent's user")
	}
	return s, nil
}

// requireHost returns the enrolled host identity, refusing an agent that is
// not enrolled: a pool is bound to the enrolled host identity.
func (m *Manager) requireHost(ctx context.Context, name string) (string, error) {
	host, err := m.hostID(ctx)
	if err != nil {
		return "", err
	}
	if host == "" && !guard.Off(guard.PoolRequiresEnrolment) {
		return "", refused(name, ReasonRefused, detailNotEnrolled)
	}
	return host, nil
}

// identify probes the identity and applies the profile's rules.
func (m *Manager) identify(name string, s *site) (Identity, error) {
	id, d, err := m.probeIdentity(s)
	if err != nil {
		return Identity{}, refused(name, ReasonUnsupportedFS, err.Error())
	}
	if d != "" {
		return Identity{}, refused(name, ReasonUnsupportedFS, d)
	}
	if !m.encryptedOK(id) {
		return Identity{}, refused(name, ReasonUnsupportedFS, detailNotEncrypted)
	}
	return id, nil
}

// probe runs the capability probes and applies the profile's quota rule.
func (m *Manager) probe(name string, s *site) (map[string]bool, error) {
	res, err := runProbes(s.root, s.mount.FSType, s.mount)
	if err != nil {
		var pf *probeFailure
		if errors.As(err, &pf) {
			return nil, refused(name, ReasonUnsupportedFS, "probe_"+pf.probe)
		}
		return nil, err
	}
	if m.o.Profile == ProfileRegulated && !res[probePrjquota] && !guard.Off(guard.PoolRegulatedPrjquota) {
		return nil, refused(name, ReasonUnsupportedFS, detailNoPrjquota)
	}
	return res, nil
}

// ensureLayout sets the root's mode and creates the missing pool
// subdirectories, fsyncing each new one and then the root.
func (m *Manager) ensureLayout(s *site) error {
	if err := s.dir.Chmod(rootMode); err != nil {
		return fmt.Errorf("set the pool root mode: %w", err)
	}
	created := false
	for _, l := range layout {
		made, err := m.ensureDir(s, l.name, l.mode)
		if err != nil {
			return err
		}
		created = created || made
	}
	if created {
		return m.syncPoint(s.dir, guard.PoolSyncRegisterRoot)
	}
	return nil
}

// ensureDir creates the pool subdirectory rel (one or two components) when
// it is missing, fsyncing the new directory and, for a nested one, its
// parent. It reports whether it created it.
func (m *Manager) ensureDir(s *site, rel string, mode uint32) (bool, error) {
	parent, base := filepath.Split(rel)
	pd := s.dir
	if parent != "" {
		d, err := s.root.OpenDir(strings.TrimSuffix(parent, "/"))
		if err != nil {
			return false, fmt.Errorf("open %s: %w", parent, err)
		}
		defer func() { _ = d.Close() }()
		pd = d
	}
	if d, err := pd.OpenDir(base); err == nil {
		st, serr := d.Stat()
		_ = d.Close()
		if serr != nil || !st.IsDir() {
			return false, fmt.Errorf("%s exists and is not a directory", rel)
		}
		return false, nil
	}
	d, err := pd.Mkdir(base, mode)
	if err != nil {
		return false, fmt.Errorf("create %s: %w", rel, err)
	}
	err = m.syncPoint(d, guard.PoolSyncRegisterSubdirs)
	_ = d.Close()
	if err != nil {
		return false, err
	}
	if parent != "" {
		if err := m.syncPoint(pd, guard.PoolSyncRegisterSubdirs); err != nil {
			return false, err
		}
	}
	return true, nil
}

// layoutNames are the root entries a pool may hold.
func layoutNames() map[string]bool {
	out := map[string]bool{MarkerName: true, MarkerPartName: true, lostFound: true}
	for _, l := range layout {
		if !strings.Contains(l.name, "/") {
			out[l.name] = true
		}
	}
	return out
}

// identityRecord fills the identity facts of a pool record.
func (m *Manager) identityRecord(rec *pb.StoragePool, p *pool, s *site, id Identity, probes map[string]bool) {
	rec.FsType, rec.FsUuid = id.FSType, id.FSUUID
	rec.Device = &pb.StorageDevice{Kind: id.Device.Kind, Id: id.Device.ID}
	rec.DeviceChain = nil
	for _, d := range id.Chain {
		rec.DeviceChain = append(rec.DeviceChain, &pb.StorageDevice{Kind: d.Kind, Id: d.ID})
	}
	rec.MountPath = p.cfg.Path
	rec.Probes = probes
	rec.JournalSameDevice = m.sameDevice(s)
	if size := fsSize(p.cfg.Path); size > 0 {
		rec.CacheQuotaBytes = size / cacheShare
	}
}

// fsSize returns the filesystem's size in bytes, 0 when unknown.
func fsSize(path string) uint64 {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil || st.Bsize <= 0 {
		return 0
	}
	return st.Blocks * uint64(st.Bsize)
}

// sameDevice reports whether the agent's state directory is on the pool's
// device (a fact for support and test selection, never a correctness input).
func (m *Manager) sameDevice(s *site) bool {
	if m.o.StateDir == "" {
		return false
	}
	var st syscall.Stat_t
	if err := syscall.Stat(m.o.StateDir, &st); err != nil {
		return false
	}
	return unix.Major(st.Dev) == s.mount.Major && unix.Minor(st.Dev) == s.mount.Minor
}

// Register registers the configured pool name at path: an explicit, local,
// root-only operator action, never automatic for a path that holds anything.
// It probes the identity and capabilities, creates the layout, commits the
// pool record (registering), writes the marker of epoch 1 and commits the
// record ready. Every step is idempotent: an interrupted registration is run
// again and resumes.
func (m *Manager) Register(ctx context.Context, peer *Peer, name, path string) error {
	return m.admin("register", name, peer, func() (detail string, err error) {
		p, err := m.pool(name)
		if err != nil {
			return "", err
		}
		if filepath.Clean(path) != p.cfg.Path {
			return "", refused(name, ReasonRefused, "the path differs from the configured pool path")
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
		// Only a registration resumes a registration: an interrupted
		// re-registration or adoption has recorded a marker and is finished
		// by its own command.
		resume := ok && rec.GetState() == pb.StoragePoolState_STORAGE_POOL_STATE_REGISTERING && rec.GetLastMarker() == nil
		if resume && rec.GetFault() != nil {
			return "", refused(name, ReasonFsyncFault, "acknowledge the fault first (ack-fault)")
		}
		if ok && !resume {
			if rec.GetState() == pb.StoragePoolState_STORAGE_POOL_STATE_REGISTERING {
				return "", refused(name, ReasonRefused, "a re-registration or adoption is incomplete (run it again)")
			}
			return "", refused(name, ReasonRefused, "already registered (use reregister or ack-fault)")
		}
		p.closeLocked()
		s, err := m.checkSite(p)
		if err != nil {
			return "", err
		}
		defer s.close()
		names, err := s.dir.ReadDirNames()
		if err != nil {
			return "", fmt.Errorf("list the pool root: %w", err)
		}
		allowed := map[string]bool{lostFound: true}
		if resume {
			allowed = layoutNames()
		}
		for _, n := range names {
			if !allowed[n] && !guard.Off(guard.PoolRegisterEmptyRoot) {
				return "", refused(name, ReasonRefused, "the mount root is not empty")
			}
		}
		if resume && s.marker != nil && (rec.GetFsUuid() == "" || s.marker.PoolUUID != rec.GetPoolUuid()) && !guard.Off(guard.PoolRegisterOwnMarker) {
			return "", refused(name, ReasonRefused, "the pool holds a marker this registration did not write (adopt it)")
		}
		id, err := m.identify(name, s)
		if err != nil {
			return "", err
		}
		if resume && rec.GetFsUuid() != "" {
			if f := identityMismatch(rec, id, recordMarker(rec)); f != "" {
				return "", refused(name, ReasonIdentityMismatch, f)
			}
		}
		uuid = rec.GetPoolUuid()
		if uuid == "" {
			if uuid, err = newPoolUUID(); err != nil {
				return "", err
			}
		} else if err := m.checkDuplicates(name, uuid); err != nil {
			return "", err
		}
		if err := m.ensureLayout(s); err != nil {
			return "", err
		}
		probes, err := m.probe(name, s)
		if err != nil {
			return "", err
		}
		next := &pb.StoragePool{PoolUuid: uuid, State: pb.StoragePoolState_STORAGE_POOL_STATE_REGISTERING}
		m.identityRecord(next, p, s, id, probes)
		if _, err := m.update(ctx, "registering", func(tx *journal.Tx) error { return storage.PutPool(tx, name, next) }); err != nil {
			return "", err
		}
		if m.crashAt("after-registering") {
			return "", errCrashed
		}
		mk := markerFor(next, name, host, 1, opstore.OpRef{}, 0, 0)
		if cur := s.marker; cur == nil || cur.PoolUUID != uuid || cur.Epoch != 1 || cur.HostID != host {
			if _, err := m.writeMarker(p, s.dir, mk); err != nil {
				return "", err
			}
		}
		if m.crashAt("after-marker") {
			return "", errCrashed
		}
		next.State, next.EpochHw, next.LastMarker = pb.StoragePoolState_STORAGE_POOL_STATE_READY, 1, mk.record()
		if _, err := m.update(ctx, "ready", func(tx *journal.Tx) error {
			next.RegisteredSeq = tx.Seq()
			return storage.PutPool(tx, name, next)
		}); err != nil {
			return "", err
		}
		return fmt.Sprintf("pool_uuid=%s fs=%s device=%s:%s reflink=%t", uuid, id.FSType, id.Device.Kind, id.Device.ID, probes[probeReflink]), nil
	})
}

// recordMarker is a marker carrying the record's own identity, for
// comparing a probe with the record alone (identityMismatch also compares
// the marker it is given).
func recordMarker(rec *pb.StoragePool) *Marker {
	return &Marker{PoolUUID: rec.GetPoolUuid(), FSType: rec.GetFsType(), FSUUID: rec.GetFsUuid(),
		Device: Device{Kind: rec.GetDevice().GetKind(), ID: rec.GetDevice().GetId()}}
}

// faultOnSyncError commits an fsync fault met by an administration command
// (err wraps fsx.ErrFaulted) to the pool record, creating a registering
// placeholder record with poolUUID when there is none yet, so that the pool
// must go through ack-fault before the command is run again.
func (m *Manager) faultOnSyncError(ctx context.Context, p *pool, poolUUID string, err error) {
	if err == nil || !errors.Is(err, fsx.ErrFaulted) || guard.Off(guard.PoolAdminFaultCommitted) {
		return
	}
	rec, ok, rerr := m.readRecord(ctx, p.cfg.Name)
	if rerr != nil {
		m.o.Log.Error(rerr, "pool fault not recorded", "pool", p.cfg.Name)
		return
	}
	if !ok {
		if poolUUID == "" {
			m.o.Log.Error(err, "pool fault not recorded: no pool identifier yet", "pool", p.cfg.Name)
			return
		}
		rec = &pb.StoragePool{PoolUuid: poolUUID, State: pb.StoragePoolState_STORAGE_POOL_STATE_REGISTERING, MountPath: p.cfg.Path}
	}
	if cerr := m.commitFault(ctx, p, rec, pb.StorageFaultKind_STORAGE_FAULT_KIND_FSYNC_ERROR, opstore.OpRef{}, nil, nil, ""); cerr != nil {
		m.o.Log.Error(cerr, "pool fault not recorded", "pool", p.cfg.Name)
	}
}

// placeholder reports whether rec is a registering record that holds no
// identity yet (made only to carry a fault): adoption treats it as no record.
func placeholder(rec *pb.StoragePool) bool {
	return rec.GetState() == pb.StoragePoolState_STORAGE_POOL_STATE_REGISTERING && rec.GetFsType() == "" && rec.GetLastMarker() == nil
}

// checkTakeover applies the foreign-host rule: a marker of another host is
// refused unless the operator names exactly that host and it is revoked or
// confirmed down. Without the rule, an operator on one host could take a
// shared LUN another host is using, and both would write one filesystem.
func (m *Manager) checkTakeover(ctx context.Context, name, host string, mk *Marker, from string, confirmedDown bool) error {
	if mk == nil || mk.HostID == host || guard.Off(guard.PoolTakeoverRule) {
		return nil
	}
	if from != mk.HostID {
		return refused(name, ReasonForeignHost, "the marker names another host; --take-over-from-host must name it")
	}
	if confirmedDown {
		return nil
	}
	if m.o.HostRevoked != nil {
		revoked, err := m.o.HostRevoked(ctx, mk.HostID)
		if err == nil && revoked {
			return nil
		}
	}
	return refused(name, ReasonForeignHost, "the other host is not known to be revoked; confirm it is down with --confirm-host-down")
}
