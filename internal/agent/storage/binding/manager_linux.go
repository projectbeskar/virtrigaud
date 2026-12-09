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
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"regexp"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/journal/journalpb"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/cache"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/fsx"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/pool"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/ready"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/vmmfence"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

var (
	_ Pools  = (*pool.Manager)(nil)
	_ Images = (*cache.Cache)(nil)
)

// Pool layout names the bindings use.
const (
	dirStaging = "staging"
	dirVMs     = "vms"
	dirTrash   = "trash"
	partSuffix = ".part"
	// dirMode is a binding or staging directory's base mode; the ACL
	// follows.
	dirMode = 0o700
	// vmDirMode is the mode of vms/<vm-uid>.
	vmDirMode = 0o711
	// fileMode is every binding file's base mode.
	fileMode = 0o600
	// maxTreeDepth bounds a removal's recursion (a binding directory has
	// no subdirectory; staging and trash entries are binding directories).
	maxTreeDepth = 8
	// maxSeedRead bounds the seed read for its hash.
	maxSeedRead = 16 << 20
	// poolNone names no pool in a delete record of a binding that has no
	// record and no configured pool.
	poolNone = "-"
)

// StampXattr is the attribute that stamps each binding file with the
// binding and the operation that created its inode.
const StampXattr = cache.StampXattr

var vmUIDRE = regexp.MustCompile(`^[0-9a-z-]{1,128}$`)

// errCrashed is returned by a test crash point: nothing after it runs.
var errCrashed = errors.New("binding: simulated crash")

// hooks are test hooks; zero in production.
type hooks struct {
	// trace receives "sync:<guard>", "commit:<what>" and "fs:<op>:<rel>"
	// events in order.
	trace func(string)
	// failSync makes the durability point named by the guard fail as an
	// fsync error would.
	failSync map[guard.Name]error
	// crash, when it returns true for a point, stops the operation there as
	// a crash would.
	crash func(point string) bool
	// afterIntent is called after a create's intent is committed.
	afterIntent func()
	// beforePublishing is called before a create records its publish.
	beforePublishing func()
	// afterRecoverSnapshot is called after recovery listed the pool's
	// operations, before it resolves them.
	afterRecoverSnapshot func()
	// fileOwner, when set, replaces the owner checkFile reads.
	fileOwner func(f *fsx.File, st fsx.Stat) uint32
	// beforePublishRename is called, under the pool mutex, before a publish
	// renames its staging into vms/<vm-uid>.
	beforePublishRename func()
	// beforeGrowIntent is called after a grow's checks, before its intent
	// is committed.
	beforeGrowIntent func()
	// readyWriteErr, when it returns an error, replaces the write of
	// READY.part (a pool without space, for one).
	readyWriteErr func() error
	// beforeReverifyCommit is called by the verification pass after a
	// binding was verified, before the commit that releases it.
	beforeReverifyCommit func()
	// beforeMarkerFix is called after the open-resize mark repair scanned
	// the bindings, before it takes the first binding lock.
	beforeMarkerFix func()
	// beforeRetryLock is called after a retry of held grows listed them,
	// before it takes a binding's lock to run one.
	beforeRetryLock func(ref StepRef)
	// retryLockWait, when positive, replaces growRetryLockWait.
	retryLockWait time.Duration
	// afterRetryChecks is called once a retry of a held grow passed its
	// checks under the binding lock, before it runs the grow.
	afterRetryChecks func(ref StepRef)
	// afterBootRetry is called after a boot ran a held grow again, before
	// it reads the binding back.
	afterBootRetry func()
	// readProject, when set, replaces the read of a directory's project id
	// and inheritance flag.
	readProject func(f *fsx.File) (uint32, bool, error)
}

// Manager is the disk bindings of the agent's pools.
type Manager struct {
	o      Options
	h      hooks
	locker *fsx.Locker

	mu       sync.Mutex
	closed   bool
	inflight sync.WaitGroup

	// retryMu guards the in-memory state of the retry of held grows.
	retryMu sync.Mutex
	// tick orders the attempts; lastTry maps a held grow (pool and record
	// key) to the tick of its last attempt, so that every held grow gets a
	// turn even when attempts leave its record unchanged.
	tick    uint64
	lastTry map[string]uint64
	// holdGen counts, per pool, the grow holds written; quietAt is the
	// count at the last pass that found no retryable held grow on the pool.
	// While they agree, a pass skips the scan.
	holdGen map[string]uint64
	quietAt map[string]uint64
}

// Open returns a Manager. It starts nothing; Recover runs at start, the
// step methods when an executor calls them.
func Open(_ context.Context, o Options) (*Manager, error) { return openWith(o, hooks{}) }

func openWith(o Options, h hooks) (*Manager, error) {
	if o.Journal == nil || o.Pools == nil || o.Images == nil || o.Locks == nil {
		return nil, errors.New("storage bindings: the journal, the pools, the image cache and the lock directory are required")
	}
	if o.Fence == nil {
		o.Fence = vmmfence.Unknown{}
	}
	if o.Quota != nil && !o.ProjectIDs.Valid() {
		return nil, errors.New("storage bindings: a quota hook needs a valid project id range")
	}
	if o.LockFile == "" {
		o.LockFile = DefaultLockFile
	}
	if o.MaxConcurrent <= 0 {
		o.MaxConcurrent = DefaultMaxConcurrent
	}
	if o.AgentUID < 0 {
		o.AgentUID = os.Geteuid()
	}
	if o.Labeler == nil {
		o.Labeler = fsx.NopLabeler{}
	}
	if o.HeadroomBytes == 0 {
		o.HeadroomBytes = DefaultHeadroomBytes
	}
	if o.HeadroomPercent <= 0 {
		o.HeadroomPercent = DefaultHeadroomPercent
	}
	if o.CleanupTimeout <= 0 {
		o.CleanupTimeout = DefaultCleanupTimeout
	}
	if o.ConfirmPoll <= 0 {
		o.ConfirmPoll = DefaultConfirmPoll
	}
	// The lock file must exist: it is created once and never unlinked, so
	// every acquisition opens the same inode.
	switch bl, err := o.Locks.TryByteLock(o.LockFile, 0); {
	case err == nil:
		bl.Release()
	case errors.Is(err, fsx.ErrLockBusy):
	default:
		return nil, fmt.Errorf("storage bindings: the binding lock file: %w", err)
	}
	sem := fsx.NewSemaphore(o.MaxConcurrent)
	return &Manager{o: o, h: h, locker: fsx.NewLocker(o.Locks, o.LockFile, sem)}, nil
}

// Close refuses new storage operations and waits for the running ones to
// reach a durable sub-step. The caller bounds the wait with its own stop
// timeout by running Close in the background if needed.
func (m *Manager) Close() {
	m.mu.Lock()
	m.closed = true
	m.mu.Unlock()
	m.inflight.Wait()
}

// begin registers an operation; it fails once the manager is closed.
func (m *Manager) begin() (func(), error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil, errors.New("storage bindings: closed")
	}
	m.inflight.Add(1)
	return m.inflight.Done, nil
}

// trace records a test event.
func (m *Manager) trace(ev string) {
	if m.h.trace != nil {
		m.h.trace(ev)
	}
}

// crashAt reports whether the test crash hook stops the operation at p.
func (m *Manager) crashAt(p string) bool { return m.h.crash != nil && m.h.crash(p) }

// syncPoint fsyncs f at the durability point named by g. It is the only
// fsync call of the package (a static test checks it), so that each
// durability point has a guard of its own.
func (m *Manager) syncPoint(f *fsx.File, g guard.Name) error {
	if guard.Off(g) {
		return nil
	}
	m.trace("sync:" + string(g))
	if err, ok := m.h.failSync[g]; ok && err != nil {
		fault := f.Latch().Record("fsync", string(g), err)
		return fmt.Errorf("%w: %w", fsx.ErrFaulted, fault)
	}
	if err := f.Sync(); err != nil {
		return fmt.Errorf("fsync at %s: %w", g, err)
	}
	return nil
}

// createKind is the operation kind whose placement a trace scan reports.
const createKind = providerv1.OperationKind_OPERATION_KIND_CREATE

// opCommit commits a storage operation's record: through the pending forward
// repair when the pool marker names this operation (its first commit absorbs
// the marker, whatever its outcome), else as an ordinary commit.
func (m *Manager) opCommit(ctx context.Context, poolName string, ref StepRef, what string, fn func(tx *journal.Tx) error) error {
	if rr, ok := m.o.Pools.RepairPending(poolName); ok && bytes.Equal(rr.Ref.OpID, ref.OpID) &&
		bytes.Equal(rr.Ref.EnrolmentID, ref.EnrolmentID) && rr.Step == ref.Step {
		if err := m.o.Pools.CommitRepair(ctx, poolName, ref.opRef(), ref.Step, fn); err != nil {
			return fmt.Errorf("commit %s: %w", what, err)
		}
		m.trace("commit:" + what)
		return nil
	}
	return m.update(ctx, what, fn)
}

// update commits fn and traces it as "commit:<what>".
func (m *Manager) update(ctx context.Context, what string, fn func(tx *journal.Tx) error) error {
	if _, err := m.o.Journal.Update(ctx, fn); err != nil {
		return fmt.Errorf("commit %s: %w", what, err)
	}
	m.trace("commit:" + what)
	return nil
}

func (m *Manager) audit(ev AuditEvent) {
	if m.o.Audit != nil {
		m.o.Audit(ev)
	}
	m.o.Log.Info("storage binding event", "event", ev.Event, "pool", ev.Pool, "vm", ev.VM, "binding", ev.Binding,
		"op", ev.Op, "reason", ev.Reason, "detail", ev.Detail)
}

// root returns the pool's root: for a live operation a ready pool only;
// with recovery set (only the bindings' recovery passes it) also a pool
// whose storage recovery runs or must run again.
func (m *Manager) root(pool string, recovery bool) (*fsx.Root, error) {
	if !recovery && guard.Off(guard.StorageLiveRootReadyOnly) {
		recovery = true
	}
	return m.o.Pools.Root(pool, recovery)
}

// opRef is the operation store's reference of a step.
func (r StepRef) opRef() opstore.OpRef {
	return opstore.OpRef{EnrolmentID: r.EnrolmentID, OpID: r.OpID}
}

func (r StepRef) valid() bool { return len(r.EnrolmentID) == 16 && len(r.OpID) == 16 }

// Names on the pool. The binding and op ids are used in full (32 hex
// digits) in every name.
func hexID(b []byte) string { return hex.EncodeToString(b) }

func stagingName(vm string, b, op []byte) string { return vm + "." + hexID(b) + "." + hexID(op) }

func stampOf(b, op []byte) string { return hexID(b) + "/" + hexID(op) }

func vmDirRel(vm string) string { return dirVMs + "/" + vm }

func bindingRel(vm string, b []byte) string { return vmDirRel(vm) + "/" + hexID(b) }

func trashName(op []byte) string { return hexID(op) }

func dataFileName(name string) string { return "data-" + name + ".raw" }

// notExist reports ENOENT.
func notExist(err error) bool { return errors.Is(err, unix.ENOENT) }

// isFault reports an fsync or I/O fault: the pool is latched.
func isFault(err error) bool {
	var nd *fsx.NotDurableError
	return errors.Is(err, fsx.ErrFaulted) || errors.As(err, &nd)
}

// isNoSpace reports ENOSPC or EDQUOT.
func isNoSpace(err error) bool { return errors.Is(err, unix.ENOSPC) || errors.Is(err, unix.EDQUOT) }

// detached returns a context for clean-up after ctx ended, bounded.
func (m *Manager) detached(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), m.o.CleanupTimeout)
}

// lockBinding takes a storage-operation slot and the binding's lock (each
// acquisition opens the lock file afresh).
func (m *Manager) lockBinding(ctx context.Context, vm string, b []byte) (*fsx.Held, error) {
	off, err := fsx.BindingLockOffset(vm, b)
	if err != nil {
		return nil, err
	}
	if guard.Off(guard.StorageBindingLock) {
		return &fsx.Held{}, nil
	}
	h, err := m.locker.Lock(ctx, off)
	if err != nil {
		return nil, fmt.Errorf("lock binding: %w", err)
	}
	m.trace("lock:" + vm)
	return h, nil
}

// getOp reads the storage operation of ref.
func getOp(ctx context.Context, j *journal.Store, ref StepRef) (*pb.StorageOp, bool, error) {
	var op *pb.StorageOp
	var ok bool
	err := j.View(ctx, func(tx *journal.Tx) error {
		var err error
		op, ok, err = storage.GetOp(tx, ref.opRef(), ref.Step)
		return err
	})
	return op, ok, err
}

// putOpTx writes op at ref with its last record position.
func putOpTx(tx *journal.Tx, ref StepRef, op *pb.StorageOp) error {
	op.LastSeq = tx.Seq()
	return storage.PutOp(tx, ref.opRef(), ref.Step, op)
}

// rerun is the result of a step whose storage record already exists: done
// is nil, not performed is definite, anything else is in doubt.
func rerun(op *pb.StorageOp) error {
	switch op.GetSubStep() {
	case pb.StorageSubStep_STORAGE_SUB_STEP_DONE:
		return nil
	case pb.StorageSubStep_STORAGE_SUB_STEP_NOT_PERFORMED:
		return notPerformed(op.GetHoldReason(), nil)
	case pb.StorageSubStep_STORAGE_SUB_STEP_HOLD:
		return inDoubt(op.GetHoldReason(), nil)
	}
	return inDoubt("unfinished", fmt.Errorf("storage operation at sub-step %v", op.GetSubStep()))
}

// rmtree removes the entry name below dir and everything in it, fd-relative
// and never following a link: an entry that is not a directory is unlinked,
// a directory is emptied and removed. A missing entry is not an error. It
// opens nothing but directories.
func rmtree(dir *fsx.File, name string, depth int) error {
	err := dir.Unlink(name, false)
	switch {
	case err == nil, notExist(err):
		return nil
	case !errors.Is(err, unix.EISDIR) && !errors.Is(err, unix.EPERM):
		return err
	}
	if depth >= maxTreeDepth {
		return fmt.Errorf("remove %q: deeper than %d levels", name, maxTreeDepth)
	}
	sub, err := dir.OpenDir(name)
	if err != nil {
		if notExist(err) {
			return nil
		}
		return err
	}
	names, err := sub.ReadDirNames()
	if err != nil {
		_ = sub.Close()
		return err
	}
	for _, n := range names {
		if err := rmtree(sub, n, depth+1); err != nil {
			_ = sub.Close()
			return err
		}
	}
	if err := sub.Close(); err != nil {
		return err
	}
	if err := dir.Unlink(name, true); err != nil && !notExist(err) {
		return err
	}
	return nil
}

// exists reports whether rel exists below root (any type).
func exists(root *fsx.Root, rel string) (bool, error) {
	f, err := root.OpenFile(rel, unix.O_RDONLY|unix.O_NONBLOCK)
	if err == nil {
		_ = f.Close()
		return true, nil
	}
	if notExist(err) {
		return false, nil
	}
	return false, err
}

// fileACL is the complete model-A access ACL of a binding file.
func fileACL(role string, uid uint32) fsx.ACL {
	if role == ready.RoleSeed {
		return fsx.ModelAFileACL(uid, fsx.PermR)
	}
	return fsx.ModelAFileACL(uid, fsx.PermR|fsx.PermW)
}
