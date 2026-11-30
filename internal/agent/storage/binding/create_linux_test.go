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
	"encoding/hex"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/projectbeskar/virtrigaud/internal/agent/executor"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/journal/journalpb"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/fsx"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/ready"
)

// A create publishes the binding: agent-owned directory and files with the
// exact ACL for the VM uid, READY generation 1 matching the store's record,
// a live binding record, and an empty staging; every durability point in
// order, the intent before any pool entry (guards storage-intent-first and
// every storage-sync-* of a create).
func TestCreatePublishes(t *testing.T) {
	x := newBx(t)
	s := x.spec(64 << 10)
	x.resetEvents()
	ref := x.mustCreate(s)

	name := stagingName(s.VMUID, s.BindingID, ref.OpID)
	tr := x.trace()
	requireOrder(t, tr, []string{
		"commit:intent", "fs:mkdirat:" + name, "sync:storage-sync-staging-mkdir",
		"sync:storage-sync-disk", "sync:storage-sync-data-disk", "sync:storage-sync-data-disk", "sync:storage-sync-seed",
		"sync:storage-sync-staging-files", "sync:storage-sync-ready", "sync:storage-sync-staging-ready",
		"commit:staged", "commit:publishing", "sync:storage-sync-vms-mkdir", "sync:storage-sync-vm-publish",
		"sync:storage-sync-staging-publish", "bump", "commit:terminal",
	})
	assert.Less(t, index(tr, "commit:intent"), index(tr, "fs:mkdirat:"+name), "the intent precedes every pool entry")

	op, ok := x.op(ref)
	require.True(t, ok)
	assert.Equal(t, pb.StorageSubStep_STORAGE_SUB_STEP_DONE, op.GetSubStep())
	br, ok := x.binding(s.VMUID, s.BindingID)
	require.True(t, ok)
	assert.Equal(t, pb.StorageBindingState_STORAGE_BINDING_STATE_LIVE, br.GetState())
	assert.Equal(t, uint64(1), br.GetReadyGen())
	assert.Equal(t, ref.OpID, br.GetCreateOp().GetOpId())
	assert.Len(t, br.GetFiles(), 4)
	assert.Empty(t, x.names("staging"))

	dir := x.bindingDir(s)
	assert.ElementsMatch(t, []string{"READY", "disk.raw", "data-data.raw", "data-logs.raw", "seed.iso"}, x.names("vms/"+s.VMUID+"/"+hex.EncodeToString(s.BindingID)))
	fi, err := os.Stat(x.path("vms", s.VMUID))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o711), fi.Mode().Perm())

	root, err := fsx.OpenRoot(dir, fsx.Options{})
	require.NoError(t, err)
	defer func() { _ = root.Close() }()
	d, err := root.Dir()
	require.NoError(t, err)
	require.NoError(t, d.VerifyACL(fsx.ModelADirACL(testUID)))
	_ = d.Close()
	for name, perm := range map[string]uint16{"disk.raw": fsx.PermR | fsx.PermW, "data-logs.raw": fsx.PermR | fsx.PermW, "seed.iso": fsx.PermR} {
		f, err := root.OpenFile(name, unix.O_RDONLY)
		require.NoError(t, err)
		require.NoError(t, f.VerifyACL(fsx.ModelAFileACL(testUID, perm)), name)
		st, err := f.Stat()
		require.NoError(t, err)
		assert.Equal(t, uint32(os.Geteuid()), st.UID, name)
		stamp, err := f.GetXattr(StampXattr)
		require.NoError(t, err)
		assert.Equal(t, hex.EncodeToString(s.BindingID)+"/"+hex.EncodeToString(ref.OpID), string(stamp))
		_ = f.Close()
	}
	st, err := os.Stat(dir + "/disk.raw")
	require.NoError(t, err)
	assert.Equal(t, int64(s.RootSize), st.Size())
	raw, err := os.ReadFile(dir + "/READY")
	require.NoError(t, err)
	rd, err := ready.Decode(raw)
	require.NoError(t, err)
	assert.Equal(t, uint32(testUID), rd.VMUnixUID)
	assert.Equal(t, ready.CloneCopy, rd.Clone, "ext4 test pools copy")

	v, err := x.m.Verify(context.Background(), s.VMUID, s.BindingID)
	require.NoError(t, err)
	assert.True(t, v.Verified, v.Detail)
	assert.True(t, x.hasAudit("binding_published", ""))

	ev, err := x.m.ResolvePrepare(context.Background(), ref)
	require.NoError(t, err)
	assert.Equal(t, executor.EvidencePresent, ev)
	assert.NoError(t, x.m.PrepareBinding(context.Background(), ref, nil), "a re-run of a done step is done")
}

// A step with no record and no request bytes is not performed: nothing is
// created without an intent; inspection reports it absent.
func TestCreateWithoutRequest(t *testing.T) {
	x := newBx(t)
	ref, _ := x.runnable()
	err := x.m.PrepareBinding(context.Background(), ref, nil)
	require.ErrorIs(t, err, executor.ErrNotPerformed)
	assert.Equal(t, ReasonNoRequest, ReasonOf(err))
	ev, err := x.m.ResolvePrepare(context.Background(), ref)
	require.NoError(t, err)
	assert.Equal(t, executor.EvidenceAbsent, ev)
}

// Definite refusals before any record: an invalid spec, a pool that is not
// ready, a tombstoned binding, an operation that no longer runs.
func TestCreateRefusals(t *testing.T) {
	x := newBx(t)
	bad := x.spec(4096)
	bad.VMUnixUID = 0
	_, err := x.create(bad)
	assert.Equal(t, ReasonInvalidRequest, ReasonOf(err))

	s := x.spec(4096)
	x.tombstone(s.VMUID, s.BindingID)
	_, err = x.create(s)
	require.ErrorIs(t, err, executor.ErrNotPerformed)
	assert.Equal(t, ReasonBindingTombstoned, ReasonOf(err))

	ref, finish := x.runnable()
	finish()
	err = x.m.PrepareBinding(context.Background(), ref, x.spec(4096))
	assert.Equal(t, ReasonOpNotRunnable, ReasonOf(err))

	x.pools.SetState(false, false)
	_, err = x.create(x.spec(4096))
	assert.Equal(t, ReasonStorageNotReady, ReasonOf(err))
	assert.Empty(t, x.names("staging"))
}

// A root size below the image's is refused; nothing remains (guard
// storage-size-below-image).
func TestCreateRefusesShrink(t *testing.T) {
	x := newBx(t)
	s := x.spec(64 << 10)
	s.RootSize = 4096
	ref, err := x.create(s)
	require.ErrorIs(t, err, executor.ErrNotPerformed)
	assert.Equal(t, ReasonSizeBelowImage, ReasonOf(err))
	op, ok := x.op(ref)
	require.True(t, ok)
	assert.Equal(t, pb.StorageSubStep_STORAGE_SUB_STEP_NOT_PERFORMED, op.GetSubStep())
	assert.Empty(t, x.names("staging"))
	_, ok = x.binding(s.VMUID, s.BindingID)
	assert.False(t, ok)
}

// A pool without the space the binding needs is refused before anything is
// created (guard storage-space-precheck).
func TestCreateSpacePrecheck(t *testing.T) {
	x := newBx(t)
	x.pools.SetFree(32 << 10)
	x.resetEvents()
	_, err := x.create(x.spec(64 << 10))
	require.ErrorIs(t, err, executor.ErrNotPerformed)
	assert.Equal(t, ReasonInsufficientSpace, ReasonOf(err))
	assert.Equal(t, -1, index(x.trace(), "fs:mkdirat:"), "nothing was created")
}

// A binding directory that exists without a record is never overwritten: the
// create holds (guard storage-existence-guard).
func TestCreateExistenceGuard(t *testing.T) {
	x := newBx(t)
	s := x.spec(4096)
	dir := x.bindingDir(s)
	require.NoError(t, os.MkdirAll(dir, 0o700))
	require.NoError(t, os.WriteFile(dir+"/keep", []byte("x"), 0o600))
	ref, err := x.create(s)
	require.ErrorIs(t, err, ErrInDoubt)
	assert.Equal(t, string(HoldInconsistentStore), ReasonOf(err))
	op, ok := x.op(ref)
	require.True(t, ok)
	assert.Equal(t, pb.StorageSubStep_STORAGE_SUB_STEP_HOLD, op.GetSubStep())
	_, err = os.Stat(dir + "/keep")
	assert.NoError(t, err)
	assert.Empty(t, x.names("staging"), "nothing is prepared over an existing binding directory")
	ev, err := x.m.ResolvePrepare(context.Background(), ref)
	require.NoError(t, err)
	assert.Equal(t, executor.EvidenceUnknown, ev, "a held step is unknown, never absent (guard storage-hold-unknown)")
}

// A step whose own record is gone (compacted) while the binding it
// published stands is done again without preparing anything.
func TestCreateRerunAfterCompactedRecord(t *testing.T) {
	x := newBx(t)
	s := x.spec(4096)
	ref := x.mustCreate(s)
	_, err := x.j.Update(context.Background(), func(tx *journal.Tx) error { return storage.DeleteOp(tx, ref.opRef(), ref.Step) })
	require.NoError(t, err)
	x.resetEvents()
	require.NoError(t, x.m.PrepareBinding(context.Background(), ref, s))
	assert.Equal(t, -1, index(x.trace(), "commit:intent"), "nothing is recorded or prepared again")
	assert.Empty(t, x.names("staging"))
}
