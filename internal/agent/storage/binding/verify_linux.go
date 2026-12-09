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
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"

	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/journal/journalpb"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/fsx"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/label"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/ready"
)

// openFile is one verified file of a binding, open.
type openFile struct {
	name, role string
	f          *fsx.File
	size       uint64
}

// inspected is a binding opened for verification: its directory, its READY
// record and its files, each open on the descriptor every check was made
// on.
type inspected struct {
	dir   *fsx.File
	rd    *ready.Ready
	files []*openFile
}

func (in *inspected) close() {
	if in == nil {
		return
	}
	for _, f := range in.files {
		_ = f.f.Close()
	}
	in.files = nil
	if in.dir != nil {
		_ = in.dir.Close()
		in.dir = nil
	}
}

func unverified(reason HoldReason, format string, args ...any) Verification {
	return Verification{Exists: true, Hold: reason, Detail: fmt.Sprintf(format, args...)}
}

// roleName is a binding file role's READY name.
func roleName(r pb.StorageFileRole) string {
	switch r {
	case pb.StorageFileRole_STORAGE_FILE_ROLE_ROOT:
		return ready.RoleRoot
	case pb.StorageFileRole_STORAGE_FILE_ROLE_DATA:
		return ready.RoleData
	case pb.StorageFileRole_STORAGE_FILE_ROLE_SEED:
		return ready.RoleSeed
	}
	return ""
}

// storeFiles are the binding record's file identities, as the READY check
// requires them (the store is the authority, READY its mirror).
func storeFiles(br *pb.StorageBinding) []ready.StoreFile {
	out := make([]ready.StoreFile, 0, len(br.GetFiles()))
	for _, f := range br.GetFiles() {
		out = append(out, ready.StoreFile{Name: f.GetName(), Ino: f.GetIno(), BtimeNS: int64(f.GetBtimeNs()), Stamp: f.GetStamp(), // #nosec G115 -- a birth time fits
			SHA256: hex.EncodeToString(f.GetSeedSha256())})
	}
	return out
}

// checkFile makes the checks Verify leaves to the caller, on the file's own
// descriptor: a regular file, link count 1, owned by the agent, the exact
// access ACL for the VM's uid and, on labelling hosts, the label.
func (m *Manager) checkFile(f *fsx.File, role string, vm string, uid uint32) (fsx.Stat, error) {
	st, err := f.Stat()
	if err != nil {
		return st, err
	}
	switch {
	case !st.IsRegular() && !guard.Off(guard.StorageVerifyRegular):
		return st, errors.New("not a regular file")
	case st.Nlink != 1 && !guard.Off(guard.StorageVerifyNlink):
		return st, errors.New("link count is not 1")
	case int(m.ownerOf(f, st)) != m.o.AgentUID && !guard.Off(guard.StorageVerifyOwner):
		return st, errors.New("not owned by the agent")
	}
	if role == "" {
		// The READY record: agent-only, no extended ACL.
		if st.Perm()&0o077 != 0 && !guard.Off(guard.StorageVerifyReadyPrivate) {
			return st, errors.New("READY is readable by others")
		}
		if _, err := f.ReadACL(); !errors.Is(err, fsx.ErrNoAttr) && !errors.Is(err, fsx.ErrUnsupported) && !guard.Off(guard.StorageVerifyReadyPrivate) {
			return st, errors.New("READY carries an extended ACL")
		}
		return st, nil
	}
	if !guard.Off(guard.StorageVerifyACL) {
		if err := f.VerifyACL(fileACL(role, uid)); err != nil {
			return st, err
		}
	}
	if m.o.LabelFor != nil {
		if k, ok := m.o.LabelFor(vm, uid); ok {
			k.Type = label.TypeVMImage
			if err := m.o.Labeler.Verify(f, k); err != nil {
				return st, err
			}
		}
	}
	return st, nil
}

// ownerOf is a file's owner (a test hook can stand for a file chowned to
// another user, which only root could make).
func (m *Manager) ownerOf(f *fsx.File, st fsx.Stat) uint32 {
	if m.h.fileOwner != nil {
		return m.h.fileOwner(f, st)
	}
	return st.UID
}

// readAll reads a regular file of at most limit bytes through its fd.
func readAll(f *fsx.File, size int64, limit int64) ([]byte, error) {
	if size < 0 || size > limit {
		return nil, fmt.Errorf("file of %d bytes exceeds %d", size, limit)
	}
	buf := make([]byte, size)
	n, err := f.ReadAt(buf, 0)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	return buf[:n], nil
}

// hashFile returns the hex SHA-256 of a file of at most limit bytes.
func hashFile(f *fsx.File, size int64, limit int64) (string, error) {
	b, err := readAll(f, size, limit)
	if err != nil {
		return "", err
	}
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:]), nil
}

// readReady opens, checks and decodes the READY record in dir.
func (m *Manager) readReady(dir *fsx.File) (*ready.Ready, error) {
	f, err := dir.OpenFile(ready.FileName, unix.O_RDONLY|unix.O_NONBLOCK)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	st, err := m.checkFile(f, "", "", 0)
	if err != nil {
		return nil, err
	}
	raw, err := readAll(f, st.Size, ready.MaxSize)
	if err != nil {
		return nil, err
	}
	return ready.Decode(raw)
}

// inspect opens the binding directory rel below root, its READY record and
// its files (with flags), makes every check of a verification on the
// descriptors it keeps, and returns them with the verdict. The caller
// closes the result, which is nil when the directory could not be opened.
// It never mutates anything.
func (m *Manager) inspect(root *fsx.Root, rel, poolUUID, vm string, b []byte, br *pb.StorageBinding, boot bool, flags int) (*inspected, Verification) {
	dir, err := root.OpenDir(rel)
	if notExist(err) {
		return nil, unverified(HoldBindingMissing, "binding directory missing")
	}
	if err != nil {
		return nil, unverified(HoldUnverifiable, "binding directory: %v", err)
	}
	in := &inspected{dir: dir}
	st, err := dir.Stat()
	if err != nil || !st.IsDir() || (int(st.UID) != m.o.AgentUID && !guard.Off(guard.StorageVerifyDirOwner)) {
		return in, unverified(HoldUnverifiable, "binding directory is not an agent-owned directory")
	}
	rd, err := m.readReady(dir)
	if err != nil {
		return in, unverified(HoldUnverifiable, "READY: %v", err)
	}
	in.rd = rd
	if !guard.Off(guard.StorageVerifyACL) {
		if err := dir.VerifyACL(fsx.ModelADirACL(rd.VMUnixUID)); err != nil {
			return in, unverified(HoldUnverifiable, "binding directory ACL")
		}
	}
	names, err := dir.ReadDirNames()
	if err != nil {
		return in, unverified(HoldUnverifiable, "list binding directory: %v", err)
	}
	known := map[string]bool{ready.FileName: true}
	var obs []ready.Observed
	for _, bf := range br.GetFiles() {
		known[bf.GetName()] = true
		role := roleName(bf.GetRole())
		if role == "" && !guard.Off(guard.StorageVerifyRole) {
			return in, unverified(HoldUnverifiable, "%s: no role in the store", bf.GetName())
		}
		f, err := dir.OpenFile(bf.GetName(), flags|unix.O_NONBLOCK)
		if notExist(err) {
			continue // the READY check reports the missing file
		}
		if err != nil {
			return in, unverified(HoldUnverifiable, "%s: %v", bf.GetName(), err)
		}
		of := &openFile{name: bf.GetName(), role: role, f: f}
		in.files = append(in.files, of)
		fst, err := m.checkFile(f, role, vm, rd.VMUnixUID)
		if err != nil {
			return in, unverified(HoldUnverifiable, "%s: %v", bf.GetName(), err)
		}
		of.size = uint64(fst.Size) // #nosec G115 -- a size is never negative
		o := ready.Observed{Name: bf.GetName(), Size: of.size}
		sx, err := f.Statx()
		switch {
		case errors.Is(err, fsx.ErrNoBtime):
		case err != nil:
			return in, unverified(HoldUnverifiable, "%s: %v", bf.GetName(), err)
		default:
			o.HasBtime, o.Ino, o.BtimeNS = true, sx.Ino, sx.Btime.UnixNano()
		}
		if v, err := f.GetXattr(StampXattr); err == nil {
			o.Stamp = string(v)
		}
		if boot && role == ready.RoleSeed && !guard.Off(guard.StorageBootSeedHash) {
			if o.SHA256, err = hashFile(f, fst.Size, maxSeedRead); err != nil {
				return in, unverified(HoldUnverifiable, "%s: %v", bf.GetName(), err)
			}
		}
		obs = append(obs, o)
	}
	for _, n := range names {
		if !known[n] {
			obs = append(obs, ready.Observed{Name: n})
		}
	}
	exp := ready.Expect{PoolUUID: poolUUID, VM: vm, Binding: hexID(b), RecordGen: br.GetReadyGen(),
		Boot: boot && !guard.Off(guard.StorageBootSeedHash), Files: storeFiles(br)}
	v := ready.Check(rd, exp, obs)
	if !v.Verified {
		reason := HoldUnverifiable
		switch v.Reason {
		case ready.ReasonJournalBehind:
			reason = HoldJournalBehind
		case ready.ReasonPoolBehind:
			reason = HoldPoolBehind
		}
		return in, unverified(reason, "%s: %s", v.Reason, v.Detail)
	}
	return in, Verification{Exists: true, Verified: true, Gen: br.GetReadyGen(), VMUnixUID: rd.VMUnixUID}
}

// readBinding reads a binding's record.
func (m *Manager) readBinding(ctx context.Context, vm string, b []byte) (*pb.StorageBinding, bool, error) {
	var br *pb.StorageBinding
	var ok bool
	err := m.o.Journal.View(ctx, func(tx *journal.Tx) error {
		var err error
		br, ok, err = storage.GetBinding(tx, vm, b)
		return err
	})
	return br, ok, err
}

// verifyLocked verifies a binding whose lock the caller holds.
func (m *Manager) verifyLocked(_ context.Context, vm string, b []byte, br *pb.StorageBinding, boot, recovery bool) Verification {
	st, ok := m.o.Pools.PoolStatus(br.GetPool())
	if !ok {
		return Verification{Exists: true, Pool: br.GetPool(), Hold: HoldPoolNotReady}
	}
	root, err := m.root(br.GetPool(), recovery)
	if err != nil {
		return Verification{Exists: true, Pool: br.GetPool(), Hold: HoldPoolNotReady}
	}
	in, v := m.inspect(root, bindingRel(vm, b), st.PoolUUID, vm, b, br, boot, unix.O_RDONLY)
	in.close()
	v.Pool, v.Gen = br.GetPool(), br.GetReadyGen()
	return v
}

// Verify verifies a binding read-only: its READY record (seal, pool, VM,
// binding, generation against the store), and every file's identity (inode,
// birth time, stamp, against READY and the store), size, type, link count,
// owner, exact access ACL and label. It never changes anything. A binding
// with no record is reported not existing; a held or deleting record is
// reported with its hold.
func (m *Manager) Verify(ctx context.Context, vm string, b []byte) (Verification, error) {
	if !vmUIDRE.MatchString(vm) || len(b) != 16 {
		return Verification{}, errors.New("verify: malformed vm uid or binding id")
	}
	br, ok, err := m.readBinding(ctx, vm, b)
	if err != nil || !ok {
		return Verification{}, err
	}
	if br.GetState() != pb.StorageBindingState_STORAGE_BINDING_STATE_LIVE {
		reason := HoldReason(br.GetHold().GetReason())
		if reason == "" {
			reason = HoldUnverifiable
		}
		detail := "binding " + br.GetState().String()
		if f := br.GetHold().GetVerifyFailure(); f != "" {
			detail += ": the last verification pass found " + f
		}
		return Verification{Exists: true, Pool: br.GetPool(), Hold: reason, Detail: detail, Gen: br.GetReadyGen()}, nil
	}
	held, err := m.lockBinding(ctx, vm, b)
	if err != nil {
		return Verification{}, err
	}
	defer held.Release()
	return m.verifyLocked(ctx, vm, b, br, false, false), nil
}

// BootHandle holds a binding's lock from Boot until Release or Abort, with
// the verified files open, so that no storage operation runs on the binding
// until the VMM holds its own lock on the very inodes that were verified.
//
// The contract: Boot, then start the VMM on Disks; ConfirmLocked must
// succeed before Release drops the binding lock (Release refuses with
// ErrNotConfirmed otherwise and keeps the lock); on any failure the caller
// kills the VMM, confirms its absence and calls Abort. A caller that ignores
// Release's error and never calls Abort leaks the binding lock and the
// handle's descriptors for the life of the process (no storage operation
// can run on the binding again until the agent restarts). Release after
// Abort returns ErrNotConfirmed harmlessly (unless the lock was confirmed,
// when it is a no-op).
type BootHandle struct {
	// Disks are the files to attach: the root disk first, then the data
	// disks by name, then the seed.
	Disks []Attachment

	poll      time.Duration
	once      sync.Once
	held      *fsx.Held
	in        *inspected
	files     []*openFile
	confirmed atomic.Bool
}

// Boot verifies a binding for a boot (including the seed's SHA-256 and that
// its READY names vmUnixUID), checks that no VMM of the VM runs (it never
// kills), and returns a handle that keeps the binding lock and the verified
// files open. Every failure is definite (wraps executor.ErrNotPerformed):
// the boot step did nothing. One thing may be committed on the way: when the
// binding's open-resize mark names a grow held for a retryable reason, Boot
// runs that grow again under its lock first (after the cheap checks: the
// binding is live, its pool ready, its READY names vmUnixUID). That grow's
// roll-forward (done, not performed, or held again) is a step of another
// operation and is recorded as such, even when the boot is then refused.
func (m *Manager) Boot(ctx context.Context, vm string, b []byte, vmUnixUID uint32) (*BootHandle, error) {
	if (!vmUIDRE.MatchString(vm) || len(b) != 16) && !guard.Off(guard.StorageBootInputCheck) {
		return nil, notPerformed(ReasonInvalidRequest, nil)
	}
	held, err := m.lockBinding(ctx, vm, b)
	if err != nil {
		return nil, notPerformed(ReasonStorageNotReady, err)
	}
	fail := func(reason string, cause error) (*BootHandle, error) {
		held.Release()
		return nil, notPerformed(reason, cause)
	}
	br, ok, err := m.readBinding(ctx, vm, b)
	switch {
	case err != nil:
		return fail(ReasonStorageNotReady, err)
	case !ok:
		return fail(string(HoldBindingMissing), nil)
	case br.GetState() != pb.StorageBindingState_STORAGE_BINDING_STATE_LIVE && !guard.Off(guard.StorageBootLiveOnly):
		return fail(string(HoldInconsistentStore), errors.New("binding "+br.GetState().String()))
	}
	st, ok := m.o.Pools.PoolStatus(br.GetPool())
	if !ok || !st.Ready {
		return fail(string(HoldPoolNotReady), nil)
	}
	if missing, err := m.quotaRequiredMissing(ctx, vm, b); err != nil || missing {
		return fail(ReasonQuotaUnavailable, errors.Join(errors.New("the regulated profile requires a project quota and the binding has none"), err))
	}
	root, err := m.o.Pools.Root(br.GetPool(), false)
	if err != nil {
		return fail(string(HoldPoolNotReady), err)
	}
	if openResize(br, StepRef{}) && !guard.Off(guard.StorageBootGrowOpen) {
		// The cheap identity check first: a boot for another VM uid runs
		// nothing. READY's uid does not change with a grow.
		if uid, ok := m.readyUID(root, vm, b); ok && uid != vmUnixUID && !guard.Off(guard.StorageBootUIDMatch) {
			return fail(string(HoldUnverifiable), errors.New("the binding belongs to another VM uid"))
		}
		// A grow held for a retryable reason is run again first, under this
		// lock: a cause that has cleared does not refuse the boot. Any other
		// grow, or one held again, does.
		var ran bool
		if br, ran = m.retryForBoot(ctx, vm, b, br); openResize(br, StepRef{}) ||
			br.GetState() != pb.StorageBindingState_STORAGE_BINDING_STATE_LIVE {
			return fail(ReasonGrowInDoubt, nil)
		}
		if ran && !guard.Off(guard.StorageBootRetryPoolRecheck) {
			// The retry may have latched the pool (a fault after its
			// commit): the pool is checked, and its root taken, again.
			if st, ok = m.o.Pools.PoolStatus(br.GetPool()); !ok || !st.Ready {
				return fail(string(HoldPoolNotReady), nil)
			}
			if root, err = m.o.Pools.Root(br.GetPool(), false); err != nil {
				return fail(string(HoldPoolNotReady), err)
			}
		}
	}
	in, v := m.inspect(root, bindingRel(vm, b), st.PoolUUID, vm, b, br, true, unix.O_RDONLY)
	if !v.Verified {
		in.close()
		return fail(string(v.Hold), errors.New(v.Detail))
	}
	if v.VMUnixUID != vmUnixUID && !guard.Off(guard.StorageBootUIDMatch) {
		in.close()
		return fail(string(HoldUnverifiable), errors.New("the binding belongs to another VM uid"))
	}
	if !guard.Off(guard.StorageBootEvidence) {
		absent, err := m.o.Fence.Absent(ctx, vm)
		if err != nil {
			in.close()
			return fail(string(HoldVMMEvidenceUnknown), err)
		}
		if !absent {
			in.close()
			return fail(string(HoldVMMPresent), nil)
		}
	}
	h := &BootHandle{poll: m.o.ConfirmPoll, held: held, in: in, files: in.files}
	base := filepath.Join(st.Path, bindingRel(vm, b))
	for _, f := range in.files {
		id := f.role
		if f.role == ready.RoleData {
			id = f.name[:len(f.name)-len(".raw")]
		}
		h.Disks = append(h.Disks, Attachment{ID: id, Path: filepath.Join(base, f.name), ReadOnly: f.role == ready.RoleSeed, Size: f.size})
	}
	return h, nil
}

// readyUID reads the VM unix uid the binding's READY names, without
// verifying anything else; ok is false when READY cannot be read.
func (m *Manager) readyUID(root *fsx.Root, vm string, b []byte) (uint32, bool) {
	dir, err := root.OpenDir(bindingRel(vm, b))
	if err != nil {
		return 0, false
	}
	defer func() { _ = dir.Close() }()
	rd, err := m.readReady(dir)
	if err != nil {
		return 0, false
	}
	return rd.VMUnixUID, true
}

// ConfirmLocked waits, probing with F_OFD_GETLK on the agent's verified
// descriptors, until another open file description (the VMM's) holds a
// lock on every verified file, or ctx ends (ErrNotLocked). This proves that
// the VMM locked the verified inodes, not other files at the same paths.
func (h *BootHandle) ConfirmLocked(ctx context.Context) error {
	t := time.NewTicker(h.poll)
	defer t.Stop()
	for {
		all := true
		for _, f := range h.files {
			held, err := f.f.Probe()
			if err != nil {
				return fmt.Errorf("probe the VMM's lock: %w", err)
			}
			if !held {
				all = false
				break
			}
		}
		if all {
			h.confirmed.Store(true)
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%w: %w", ErrNotLocked, ctx.Err())
		case <-t.C:
		}
	}
}

// Release drops the binding lock once the VMM holds its locks. It refuses
// (ErrNotConfirmed, the lock kept) unless ConfirmLocked succeeded on this
// handle: the caller must then kill the VMM, confirm its absence and call
// Abort. After a release it returns nil.
func (h *BootHandle) Release() error {
	if !h.confirmed.Load() && !guard.Off(guard.StorageBootReleaseConfirmed) {
		return ErrNotConfirmed
	}
	h.release()
	return nil
}

// Abort drops the binding lock after a failed boot. The caller must first
// kill the VMM and confirm its absence. It is idempotent.
func (h *BootHandle) Abort() { h.release() }

func (h *BootHandle) release() {
	h.once.Do(func() {
		h.in.close()
		h.held.Release()
	})
}
