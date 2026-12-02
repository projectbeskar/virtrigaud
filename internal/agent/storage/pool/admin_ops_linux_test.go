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
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/journal/journalpb"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage"
)

// Re-registration after an identity change keeps the pool UUID, records the
// new identity, holds every unfinished storage operation of the pool and
// every binding on it, records the verification pass the pool then owes,
// and writes the next epoch (guards pool-reregister-holds-ops,
// pool-reregister-reverify, pool-reregister-requests-pass).
func TestReregisterAfterIdentityChange(t *testing.T) {
	h := newHx(t)
	h.register()
	uuid := h.rec().GetPoolUuid()
	open, sub := h.putOp(testPool, pb.StorageSubStep_STORAGE_SUB_STEP_STAGED)
	finished, _ := h.putOp(testPool, pb.StorageSubStep_STORAGE_SUB_STEP_DONE)
	elsewhere, _ := h.putOp("pool-b", pb.StorageSubStep_STORAGE_SUB_STEP_STAGED)
	internal := rid()
	bind := rid()
	h.update(func(tx *journal.Tx) error {
		if err := storage.PutInternalOp(tx, internal, &pb.StorageOp{Kind: pb.StorageOpKind_STORAGE_OP_KIND_CACHE_PUBLISH, Pool: testPool,
			SubStep: pb.StorageSubStep_STORAGE_SUB_STEP_INTENT}); err != nil {
			return err
		}
		if err := storage.PutBinding(tx, "vm-b", rid(), &pb.StorageBinding{Pool: "pool-b", State: pb.StorageBindingState_STORAGE_BINDING_STATE_LIVE}); err != nil {
			return err
		}
		return storage.PutBinding(tx, "vm-a", bind, &pb.StorageBinding{Pool: testPool, State: pb.StorageBindingState_STORAGE_BINDING_STATE_LIVE})
	})
	h.sys.udev(fmt.Sprintf("%d:%d", h.maj, h.min), map[string]string{"ID_FS_UUID": "ffffffff-0000-4000-8000-000000000000"})
	h.open()
	assert.Equal(t, ReasonIdentityMismatch, h.status().Reason)

	err := h.m.Reregister(context.Background(), testPeer, testPool, ReregisterOptions{ConfirmOpsLost: false, TakeOver: TakeOver{}})
	assert.Equal(t, ReasonRefused, ReasonOf(err), "the confirmation flag is required")
	err = h.m.Reregister(context.Background(), testPeer, testPool, ReregisterOptions{ConfirmOpsLost: true})
	assert.Equal(t, ReasonIdentityMismatch, ReasonOf(err), "another filesystem UUID needs the replaced-device acknowledgement")
	require.NoError(t, h.m.Reregister(context.Background(), testPeer, testPool, ReregisterOptions{ConfirmOpsLost: true, ReplacedDevice: true}))
	h.m.RecoveryDone()
	requireOwesPass(t, h, "the re-registered pool owes its verification pass")
	assert.True(t, h.woken())
	rec := h.rec()
	require.NotNil(t, rec.GetVerifyPass())
	evs := h.auditEvents()
	assert.Contains(t, evs[len(evs)-1].Detail, "reverify_bindings=1 scrub_entries=0 verify_pass=true")
	assert.Equal(t, uuid, rec.GetPoolUuid(), "the pool UUID is kept")
	assert.Equal(t, "ffffffff-0000-4000-8000-000000000000", rec.GetFsUuid())
	assert.Equal(t, pb.StoragePoolState_STORAGE_POOL_STATE_REREGISTERED, rec.GetState())
	assert.Equal(t, uint64(2), rec.GetEpochHw())
	assert.Equal(t, uint64(2), h.markerOnDisk().Epoch)

	assert.Equal(t, pb.StorageSubStep_STORAGE_SUB_STEP_HOLD, h.op(open, sub).GetSubStep())
	assert.Equal(t, holdReregd, h.op(open, sub).GetHoldReason())
	assert.Equal(t, pb.StorageSubStep_STORAGE_SUB_STEP_DONE, h.op(finished, 1).GetSubStep())
	assert.Equal(t, pb.StorageSubStep_STORAGE_SUB_STEP_STAGED, h.op(elsewhere, 1).GetSubStep())
	require.NoError(t, h.j.View(context.Background(), func(tx *journal.Tx) error {
		op, _, err := storage.GetInternalOp(tx, internal)
		require.NoError(t, err)
		assert.Equal(t, pb.StorageSubStep_STORAGE_SUB_STEP_HOLD, op.GetSubStep())
		b, _, err := storage.GetBinding(tx, "vm-a", bind)
		require.NoError(t, err)
		assert.Equal(t, pb.StorageBindingState_STORAGE_BINDING_STATE_HELD, b.GetState())
		assert.Equal(t, holdReverif, b.GetHold().GetReason())
		return nil
	}))

	h.open()
	h.m.RecoveryDone()
	requireOwesPass(t, h, "the re-registered pool passes every other start-up check")
	require.NoError(t, h.m.FinishVerifyPass(context.Background(), testPool, rec.GetVerifyPass().GetRequestedSeq()))
	assert.Equal(t, ReasonReady, h.status().Reason, h.status().Detail)
}

// A marker of another host is taken over only when the operator names that
// host and it is revoked or confirmed down (guard pool-takeover-rule).
func TestReregisterForeignHostRule(t *testing.T) {
	h := newHx(t)
	h.register()
	mk := h.markerOnDisk()
	mk.HostID = "host-9"
	h.writeMarkerFile(mk)
	h.open()
	assert.Equal(t, ReasonForeignHost, h.status().Reason)
	ctx := context.Background()

	err := h.m.Reregister(ctx, testPeer, testPool, ReregisterOptions{ConfirmOpsLost: true, TakeOver: TakeOver{}})
	assert.Equal(t, ReasonForeignHost, ReasonOf(err))
	err = h.m.Reregister(ctx, testPeer, testPool, ReregisterOptions{ConfirmOpsLost: true, TakeOver: TakeOver{FromHost: "host-8", ConfirmHostDown: true}})
	assert.Equal(t, ReasonForeignHost, ReasonOf(err), "the named host must be the marker's")
	err = h.m.Reregister(ctx, testPeer, testPool, ReregisterOptions{ConfirmOpsLost: true, TakeOver: TakeOver{FromHost: "host-9"}})
	assert.Equal(t, ReasonForeignHost, ReasonOf(err), "not known to be revoked and not confirmed down")
	assert.Equal(t, "host-9", h.markerOnDisk().HostID, "nothing is written")

	h.o.HostRevoked = func(_ context.Context, id string) (bool, error) { return id == "host-9", nil }
	h.open()
	require.NoError(t, h.m.Reregister(ctx, testPeer, testPool, ReregisterOptions{ConfirmOpsLost: true, TakeOver: TakeOver{FromHost: "host-9"}}))
	assert.Equal(t, testHost, h.markerOnDisk().HostID)

	h2 := newHx(t)
	h2.register()
	mk = h2.markerOnDisk()
	mk.HostID = "host-9"
	h2.writeMarkerFile(mk)
	h2.open()
	require.NoError(t, h2.m.Reregister(ctx, testPeer, testPool, ReregisterOptions{ConfirmOpsLost: true, TakeOver: TakeOver{FromHost: "host-9", ConfirmHostDown: true}}))
	evs := h2.auditEvents()
	assert.Contains(t, evs[len(evs)-1].Detail, "take_over=true")
}

// Re-registration over a missing or invalid marker needs the no-marker flag
// and the confirmation that any other host is down (guard
// pool-reregister-no-marker); another filesystem UUID needs the
// replaced-device acknowledgement (guard pool-reregister-replaced-device).
func TestReregisterWithoutMarker(t *testing.T) {
	ctx := context.Background()
	h := newHx(t)
	h.register()
	require.NoError(t, os.Remove(filepath.Join(h.dir, MarkerName)))
	h.open()
	assert.Equal(t, ReasonMarkerInvalid, h.status().Reason)
	err := h.m.Reregister(ctx, testPeer, testPool, ReregisterOptions{ConfirmOpsLost: true})
	assert.Equal(t, ReasonMarkerInvalid, ReasonOf(err))
	err = h.m.Reregister(ctx, testPeer, testPool, ReregisterOptions{ConfirmOpsLost: true, NoMarker: true})
	assert.Equal(t, ReasonMarkerInvalid, ReasonOf(err), "the confirmation that other hosts are down is required too")
	err = h.m.Reregister(ctx, testPeer, testPool, ReregisterOptions{ConfirmOpsLost: true, TakeOver: TakeOver{ConfirmHostDown: true}})
	assert.Equal(t, ReasonMarkerInvalid, ReasonOf(err))
	_, err = os.Stat(filepath.Join(h.dir, MarkerName))
	assert.True(t, os.IsNotExist(err), "nothing is written")
	require.NoError(t, h.m.Reregister(ctx, testPeer, testPool, ReregisterOptions{ConfirmOpsLost: true, NoMarker: true, TakeOver: TakeOver{ConfirmHostDown: true}}))
	h.m.RecoveryDone()
	assert.Equal(t, ReasonReady, h.status().Reason, h.status().Detail)
	assert.Equal(t, uint64(2), h.markerOnDisk().Epoch)
}

// Re-registration refusals.
func TestReregisterRefusals(t *testing.T) {
	ctx := context.Background()
	h := newHx(t)
	err := h.m.Reregister(ctx, testPeer, testPool, ReregisterOptions{ConfirmOpsLost: true, TakeOver: TakeOver{}})
	assert.Equal(t, ReasonNotRegistered, ReasonOf(err))
	h.register()
	require.NoError(t, h.m.RecordFault(ctx, testPool, opstore.OpRef{}, errors.New("EIO")))
	err = h.m.Reregister(ctx, testPeer, testPool, ReregisterOptions{ConfirmOpsLost: true, TakeOver: TakeOver{}})
	assert.Equal(t, ReasonFsyncFault, ReasonOf(err), "an fsync fault is acknowledged first")
}

// fakeEvidence is a scripted VMMEvidence.
type fakeEvidence struct {
	mu        sync.Mutex
	quiet     bool
	quietErr  error
	leaf      func(vm string, call int) (bool, error)
	leafCalls map[string]int
}

func (f *fakeEvidence) ScopeQuiet(context.Context) (bool, error) { return f.quiet, f.quietErr }
func (f *fakeEvidence) LeafEmpty(_ context.Context, vm string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.leafCalls == nil {
		f.leafCalls = map[string]int{}
	}
	f.leafCalls[vm]++
	if f.leaf == nil {
		return true, nil
	}
	return f.leaf(vm, f.leafCalls[vm])
}

// adoptFx registers a pool, fills it with bindings and staging and cache
// entries, then gives the harness a fresh store: the pool is a pool of a
// lost store.
func adoptFx(t *testing.T, vms map[string][]string) (*hx, *fakeEvidence) {
	t.Helper()
	h := newHx(t)
	h.register()
	for vm, bs := range vms {
		for _, b := range bs {
			d := filepath.Join(h.dir, "vms", vm, b)
			require.NoError(t, os.MkdirAll(d, 0o700))
			for _, f := range []string{"disk.raw", "seed.iso"} {
				require.NoError(t, os.WriteFile(filepath.Join(d, f), []byte("x"), 0o600))
			}
		}
	}
	require.NoError(t, os.Mkdir(filepath.Join(h.dir, "staging", "vm-z.00.11"), 0o700))
	require.NoError(t, os.Mkdir(filepath.Join(h.dir, "cache", "sha256", "abc.raw"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(h.dir, "cache", "tmp", "partial"), nil, 0o600))
	h.openStore()
	ev := &fakeEvidence{quiet: true}
	h.o.Evidence = ev
	h.open()
	st := h.status()
	require.Equal(t, ReasonNotRegistered, st.Reason)
	require.Equal(t, detailForeignStore, st.Detail)
	return h, ev
}

const (
	bindA = "00112233445566778899aabbccddeeff"
	bindB = "ffeeddccbbaa99887766554433221100"
)

// Adoption moves every binding, staging and cache entry to the trash under
// its purge operation, and registers the pool with its old UUID and the
// next epoch; the moves are durable and the intent is committed first
// (guards pool-purge-intent-first and the purge durability points).
func TestAdoptPurgesAndRegisters(t *testing.T) {
	h, _ := adoptFx(t, map[string][]string{"vm-a": {bindA, bindB}, "vm-b": {bindA}})
	uuid := h.markerOnDisk().PoolUUID
	h.resetEvents()
	rep, err := h.m.Adopt(context.Background(), testPeer, testPool, true, TakeOver{})
	require.NoError(t, err)
	assert.Equal(t, 3, rep.Moved)
	assert.Equal(t, 3, rep.Entries)
	assert.Empty(t, rep.Skipped)
	assert.Equal(t, uint64(2), rep.Epoch)
	h.m.RecoveryDone()
	assert.Equal(t, ReasonReady, h.status().Reason, h.status().Detail)
	rec := h.rec()
	assert.Equal(t, uuid, rec.GetPoolUuid(), "the old pool UUID is kept, so the duplicate scan still finds clones")
	assert.Equal(t, uint64(2), rec.GetEpochHw())
	assert.Equal(t, uint64(2), h.markerOnDisk().Epoch)

	vms, err := os.ReadDir(filepath.Join(h.dir, "vms"))
	require.NoError(t, err)
	assert.Empty(t, vms)
	for _, d := range []string{"staging", "cache/sha256", "cache/tmp"} {
		ents, err := os.ReadDir(filepath.Join(h.dir, d))
		require.NoError(t, err)
		assert.Empty(t, ents, d)
	}
	trash, err := os.ReadDir(filepath.Join(h.dir, "trash"))
	require.NoError(t, err)
	require.Len(t, trash, 1)
	op32 := trash[0].Name()
	opID, err := hex.DecodeString(op32)
	require.NoError(t, err)
	moved, err := os.ReadDir(filepath.Join(h.dir, "trash", op32))
	require.NoError(t, err)
	assert.Len(t, moved, 6)
	require.NoError(t, h.j.View(context.Background(), func(tx *journal.Tx) error {
		op, ok, err := storage.GetInternalOp(tx, opID)
		require.True(t, ok, "the purge is an internal operation named by its trash directory")
		assert.Equal(t, pb.StorageSubStep_STORAGE_SUB_STEP_DONE, op.GetSubStep())
		return err
	}))

	evs := h.trace()
	intent := indexAfter(evs, "commit:adopt-intent", 0)
	firstMove := -1
	for i, e := range evs {
		switch e {
		case "fs:renameat2:" + bindA, "fs:renameat2:" + bindB, "fs:renameat2:vm-z.00.11", "fs:renameat2:abc.raw", "fs:renameat2:partial":
			if firstMove < 0 {
				firstMove = i
			}
		}
	}
	require.GreaterOrEqual(t, intent, 0)
	require.Greater(t, firstMove, intent, "the purge intent is committed before any entry moves")
	requireSyncPoints(t, evs, guard.PoolSyncPurgeTrashMkdir, 1)
	requireSyncPoints(t, evs, guard.PoolSyncPurgeSource, 6)
	requireSyncPoints(t, evs, guard.PoolSyncPurgeTrash, 6)
	requireSyncPoints(t, evs, guard.PoolSyncPurgeVMs, 2)
	for i, e := range evs {
		if e == "fs:renameat2:"+bindA || e == "fs:renameat2:"+bindB {
			require.Equal(t, "sync:"+string(guard.PoolSyncPurgeSource), evs[i+1])
		}
	}

	var entries int
	for _, ev := range h.auditEvents() {
		if ev.Event == "purge-entry" {
			entries++
		}
	}
	assert.Equal(t, 6, entries, "every moved entry is audited")

	h.open()
	h.m.RecoveryDone()
	assert.Equal(t, ReasonReady, h.status().Reason)
}

// Adoption refusals: the purge flag, an evidence source, a quiet and
// verified VM scope, a pool the store has no record of (guards
// pool-adopt-populated-refused, pool-adopt-unknown-only).
func TestAdoptRefusals(t *testing.T) {
	ctx := context.Background()
	h, ev := adoptFx(t, map[string][]string{"vm-a": {bindA}})
	_, err := h.m.Adopt(ctx, testPeer, testPool, false, TakeOver{})
	assert.Equal(t, ReasonRefused, ReasonOf(err))

	ev.quiet = false
	_, err = h.m.Adopt(ctx, testPeer, testPool, true, TakeOver{})
	assert.Equal(t, ReasonRefused, ReasonOf(err), "a populated VM leaf refuses the purge")
	ev.quiet, ev.quietErr = true, errors.New("not cgroup2")
	_, err = h.m.Adopt(ctx, testPeer, testPool, true, TakeOver{})
	assert.Equal(t, ReasonRefused, ReasonOf(err), "an unverifiable VM scope refuses the purge")
	_, err = os.Stat(filepath.Join(h.dir, "vms", "vm-a", bindA))
	require.NoError(t, err, "nothing moved")

	ev.quietErr = nil
	h.o.Evidence = nil
	h.open()
	_, err = h.m.Adopt(ctx, testPeer, testPool, true, TakeOver{})
	assert.Equal(t, ReasonRefused, ReasonOf(err), "no evidence source")

	h2 := newHx(t)
	h2.register()
	h2.o.Evidence = &fakeEvidence{quiet: true}
	h2.open()
	_, err = h2.m.Adopt(ctx, testPeer, testPool, true, TakeOver{})
	assert.Equal(t, ReasonRefused, ReasonOf(err), "the store knows this pool")
	assert.Equal(t, uint64(1), h2.markerOnDisk().Epoch)

	h3, _ := adoptFx(t, map[string][]string{"vm-a": {bindA}})
	mk := h3.markerOnDisk()
	mk.HostID = "host-9"
	h3.writeMarkerFile(mk)
	_, err = h3.m.Adopt(ctx, testPeer, testPool, true, TakeOver{})
	assert.Equal(t, ReasonForeignHost, ReasonOf(err), "the foreign-host rule applies to adoption")
	_, err = h3.m.Adopt(ctx, testPeer, testPool, true, TakeOver{FromHost: "host-9", ConfirmHostDown: true})
	require.NoError(t, err)
}

// A binding whose VM evidence is unknown is skipped and reported, before
// its files are even looked at; the adoption stays incomplete until it is
// run again with evidence, under the same purge operation (guard
// pool-adopt-leaf-evidence).
func TestAdoptSkipsBindingWithoutEvidence(t *testing.T) {
	h, ev := adoptFx(t, map[string][]string{"vm-a": {bindA}, "vm-b": {bindB}})
	require.NoError(t, os.Mkdir(filepath.Join(h.dir, "vms", "vm-b", bindB, "subdir"), 0o700))
	ev.leaf = func(vm string, _ int) (bool, error) {
		if vm == "vm-b" {
			return false, errors.New("probe failed")
		}
		return true, nil
	}
	rep, err := h.m.Adopt(context.Background(), testPeer, testPool, true, TakeOver{})
	assert.Equal(t, ReasonNotRegistered, ReasonOf(err))
	assert.Equal(t, []string{`"vm-b/` + bindB + `": ` + skipUnknown}, rep.Skipped)
	assert.Equal(t, 1, rep.Moved)
	_, err = os.Stat(filepath.Join(h.dir, "vms", "vm-b", bindB, "disk.raw"))
	require.NoError(t, err, "the skipped binding stays in place")
	st := h.status()
	assert.Equal(t, ReasonNotRegistered, st.Reason)
	assert.Equal(t, detailIncomplete, st.Detail)
	trash, err := os.ReadDir(filepath.Join(h.dir, "trash"))
	require.NoError(t, err)
	require.Len(t, trash, 1)

	require.NoError(t, os.Remove(filepath.Join(h.dir, "vms", "vm-b", bindB, "subdir")))
	ev.leaf = nil
	rep, err = h.m.Adopt(context.Background(), testPeer, testPool, true, TakeOver{})
	require.NoError(t, err)
	assert.Equal(t, 1, rep.Moved)
	trash2, err := os.ReadDir(filepath.Join(h.dir, "trash"))
	require.NoError(t, err)
	assert.Equal(t, trash, trash2, "the re-run continues the same purge operation")
	h.m.RecoveryDone()
	assert.Equal(t, ReasonReady, h.status().Reason)
}

// A binding whose file a VMM holds (an OFD lock) is skipped: the write pin
// is refused (guard pool-adopt-pin).
func TestAdoptPinRefusedByARunningVMM(t *testing.T) {
	h, _ := adoptFx(t, map[string][]string{"vm-a": {bindA}})
	fd, err := unix.Open(filepath.Join(h.dir, "vms", "vm-a", bindA, "disk.raw"), unix.O_RDWR|unix.O_CLOEXEC, 0)
	require.NoError(t, err)
	defer func() { _ = unix.Close(fd) }()
	lk := unix.Flock_t{Type: unix.F_RDLCK, Whence: 0}
	require.NoError(t, unix.FcntlFlock(uintptr(fd), unix.F_OFD_SETLK, &lk), "the stand-in VMM's shared lock")
	rep, err := h.m.Adopt(context.Background(), testPeer, testPool, true, TakeOver{})
	assert.Equal(t, ReasonNotRegistered, ReasonOf(err))
	assert.Equal(t, []string{`"vm-a/` + bindA + `": ` + skipPresent}, rep.Skipped)
	_, err = os.Stat(filepath.Join(h.dir, "vms", "vm-a", bindA, "disk.raw"))
	require.NoError(t, err)
}

// The VM leaf is checked again after the pins are taken: a VMM that started
// in between keeps its binding in place (guard pool-adopt-recheck).
func TestAdoptRechecksLeafAfterPins(t *testing.T) {
	h, ev := adoptFx(t, map[string][]string{"vm-a": {bindA}})
	ev.leaf = func(_ string, call int) (bool, error) { return call == 1, nil }
	rep, err := h.m.Adopt(context.Background(), testPeer, testPool, true, TakeOver{})
	assert.Equal(t, ReasonNotRegistered, ReasonOf(err))
	assert.Equal(t, []string{`"vm-a/` + bindA + `": ` + skipPresent}, rep.Skipped)
}

// Names that cannot be a VM uid or a binding are never moved.
func TestAdoptSkipsUnexpectedNames(t *testing.T) {
	h, _ := adoptFx(t, map[string][]string{"vm-a": {"not-a-binding"}})
	require.NoError(t, os.Mkdir(filepath.Join(h.dir, "vms", "Bad_VM"), 0o700))
	rep, err := h.m.Adopt(context.Background(), testPeer, testPool, true, TakeOver{})
	assert.Equal(t, ReasonNotRegistered, ReasonOf(err))
	assert.ElementsMatch(t, []string{`"Bad_VM": ` + skipName, `"vm-a/not-a-binding": ` + skipName}, rep.Skipped)
}

// An interrupted command is finished only by the same command: an
// incomplete adoption is not registered or re-registered away (which would
// leave its bindings unpurged), and an incomplete registration is not
// re-registered or adopted.
func TestInterruptedCommandsAreFinishedByThemselves(t *testing.T) {
	ctx := context.Background()
	h, ev := adoptFx(t, map[string][]string{"vm-a": {bindA}})
	ev.leaf = func(string, int) (bool, error) { return false, nil }
	_, err := h.m.Adopt(ctx, testPeer, testPool, true, TakeOver{})
	require.Equal(t, ReasonNotRegistered, ReasonOf(err))
	err = h.m.Register(ctx, testPeer, testPool, h.dir)
	assert.Equal(t, ReasonRefused, ReasonOf(err))
	assert.Contains(t, err.Error(), "incomplete")
	err = h.m.Reregister(ctx, testPeer, testPool, ReregisterOptions{ConfirmOpsLost: true, TakeOver: TakeOver{}})
	assert.Equal(t, ReasonRefused, ReasonOf(err))
	assert.Contains(t, err.Error(), "adoption is incomplete")
	_, err = os.Stat(filepath.Join(h.dir, "vms", "vm-a", bindA))
	require.NoError(t, err, "the binding is still there")

	h2 := newHx(t)
	h2.h.crash = func(p string) bool { return p == "after-marker" }
	h2.open()
	require.ErrorIs(t, h2.m.Register(ctx, testPeer, testPool, h2.dir), errCrashed)
	h2.h.crash = nil
	h2.o.Evidence = &fakeEvidence{quiet: true}
	h2.open()
	err = h2.m.Reregister(ctx, testPeer, testPool, ReregisterOptions{ConfirmOpsLost: true, TakeOver: TakeOver{}})
	assert.Equal(t, ReasonRefused, ReasonOf(err))
	assert.Contains(t, err.Error(), "registration is incomplete")
	_, err = h2.m.Adopt(ctx, testPeer, testPool, true, TakeOver{})
	assert.Equal(t, ReasonRefused, ReasonOf(err))
	h2.register()
}

// An interrupted adoption resumes only on the filesystem it started on
// (guard pool-adopt-resume-identity).
func TestAdoptResumeChecksIdentity(t *testing.T) {
	h, ev := adoptFx(t, map[string][]string{"vm-a": {bindA}})
	ev.leaf = func(string, int) (bool, error) { return false, nil }
	_, err := h.m.Adopt(context.Background(), testPeer, testPool, true, TakeOver{})
	require.Equal(t, ReasonNotRegistered, ReasonOf(err))
	ev.leaf = nil
	h.sys.udev(fmt.Sprintf("%d:%d", h.maj, h.min), map[string]string{"ID_FS_UUID": "ffffffff-0000-4000-8000-000000000000"})
	_, err = h.m.Adopt(context.Background(), testPeer, testPool, true, TakeOver{})
	assert.Equal(t, ReasonIdentityMismatch, ReasonOf(err))
	_, err = os.Stat(filepath.Join(h.dir, "vms", "vm-a", bindA))
	require.NoError(t, err, "nothing moved on another filesystem")
}

// Pool-derived names are quoted in reports and audit details, so a name
// with control characters cannot forge a log line.
func TestAdoptQuotesNames(t *testing.T) {
	h, _ := adoptFx(t, map[string][]string{})
	require.NoError(t, os.Mkdir(filepath.Join(h.dir, "vms", "bad\nresult=ok"), 0o700))
	require.NoError(t, os.Mkdir(filepath.Join(h.dir, "staging", "x\ny"), 0o700))
	rep, err := h.m.Adopt(context.Background(), testPeer, testPool, true, TakeOver{})
	require.Error(t, err)
	assert.Equal(t, []string{`"bad\nresult=ok": ` + skipName}, rep.Skipped)
	for _, ev := range h.auditEvents() {
		assert.NotContains(t, ev.Detail, "\n", "audit detail %q", ev.Detail)
	}
}

// An adoption resumes when the lost store's marker names another device and
// filesystem UUID than the probe: only the probe is compared with the record
// the first run wrote, and of the marker only its pool UUID.
func TestAdoptResumesWithAnOldMarkerOfAnotherDevice(t *testing.T) {
	h, ev := adoptFx(t, map[string][]string{"vm-a": {bindA}})
	mk := h.markerOnDisk()
	mk.Device = Device{Kind: "wwn-part", ID: "naa.old/p1"}
	mk.FSUUID = "eeeeeeee-0000-4000-8000-000000000000"
	h.writeMarkerFile(mk)
	ev.leaf = func(string, int) (bool, error) { return false, nil }
	_, err := h.m.Adopt(context.Background(), testPeer, testPool, true, TakeOver{})
	require.Equal(t, ReasonNotRegistered, ReasonOf(err), "the held binding leaves the adoption incomplete")
	ev.leaf = nil
	rep, err := h.m.Adopt(context.Background(), testPeer, testPool, true, TakeOver{})
	require.NoError(t, err, "the re-run is not locked out by the old marker's identity")
	assert.Equal(t, 1, rep.Moved)
	h.m.RecoveryDone()
	assert.Equal(t, ReasonReady, h.status().Reason, h.status().Detail)
	assert.Equal(t, testFSUUID, h.markerOnDisk().FSUUID, "the new marker carries the probed identity")
}
