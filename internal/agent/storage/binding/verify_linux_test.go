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
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/projectbeskar/virtrigaud/internal/agent/executor"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/fsx"
)

// setACL replaces a file's access ACL (as the agent, the owner may).
func setACL(t *testing.T, path string, acl fsx.ACL) {
	t.Helper()
	require.NoError(t, unix.Setxattr(path, fsx.XattrACLAccess, fsx.EncodeACL(acl), 0))
}

// Verification requires the exact access ACL entry set: a wider mask, another
// uid or an extra entry is unverifiable, never a pass, even though st_mode
// group bits are never looked at (guard storage-verify-acl).
func TestVerifyExactACL(t *testing.T) {
	x := newBx(t)
	s := x.spec(4096)
	x.mustCreate(s)
	disk := x.bindingDir(s) + "/disk.raw"
	for name, acl := range map[string]fsx.ACL{
		"other uid":  fsx.ModelAFileACL(testUID+1, fsx.PermR|fsx.PermW),
		"wider mask": append(fsx.ModelAFileACL(testUID, fsx.PermR|fsx.PermW)[:3], fsx.ACLEntry{Tag: fsx.TagMask, Perm: 7}, fsx.ACLEntry{Tag: fsx.TagOther}),
	} {
		setACL(t, disk, acl)
		v, err := x.m.Verify(context.Background(), s.VMUID, s.BindingID)
		require.NoError(t, err)
		assert.False(t, v.Verified, name)
		assert.Equal(t, HoldUnverifiable, v.Hold, name)
		assert.Contains(t, v.Detail, "ACL", name)
	}
	setACL(t, disk, fsx.ModelAFileACL(testUID, fsx.PermR|fsx.PermW))
	v, err := x.m.Verify(context.Background(), s.VMUID, s.BindingID)
	require.NoError(t, err)
	assert.True(t, v.Verified, v.Detail)
}

// A second link to a binding file (same inode, birth time and stamp) is
// refused by the link count alone (guard storage-verify-nlink).
func TestVerifyLinkCount(t *testing.T) {
	x := newBx(t)
	s := x.spec(4096)
	x.mustCreate(s)
	require.NoError(t, os.Link(x.bindingDir(s)+"/seed.iso", x.path("seed-link")))
	v, err := x.m.Verify(context.Background(), s.VMUID, s.BindingID)
	require.NoError(t, err)
	assert.False(t, v.Verified)
	assert.Contains(t, v.Detail, "link count")
}

// A binding directory owned by another user is refused by the directory's
// own check (the test's agent uid is changed instead of chowning, which
// needs root) (guard storage-verify-dir-owner).
func TestVerifyDirOwner(t *testing.T) {
	x := newBx(t)
	s := x.spec(4096)
	x.mustCreate(s)
	x.o.AgentUID = os.Geteuid() + 1
	x.open()
	v, err := x.m.Verify(context.Background(), s.VMUID, s.BindingID)
	require.NoError(t, err)
	assert.False(t, v.Verified)
	assert.Equal(t, "binding directory is not an agent-owned directory", v.Detail)
}

// A binding file owned by another user (a test hook stands for the chown)
// is refused (guard storage-verify-owner).
func TestVerifyFileOwner(t *testing.T) {
	x := newBx(t)
	s := x.spec(4096)
	x.mustCreate(s)
	x.h.fileOwner = func(_ *fsx.File, st fsx.Stat) uint32 { return st.UID + 1 }
	x.open()
	v, err := x.m.Verify(context.Background(), s.VMUID, s.BindingID)
	require.NoError(t, err)
	assert.False(t, v.Verified)
	assert.Contains(t, v.Detail, "not owned by the agent")
}

// A binding file replaced by something that is not a regular file is
// refused as such (guard storage-verify-regular).
func TestVerifyRegularFile(t *testing.T) {
	x := newBx(t)
	s := x.spec(4096)
	x.mustCreate(s)
	p := x.bindingDir(s) + "/data-logs.raw"
	require.NoError(t, os.Remove(p))
	require.NoError(t, unix.Mkfifo(p, 0o600))
	v, err := x.m.Verify(context.Background(), s.VMUID, s.BindingID)
	require.NoError(t, err)
	assert.False(t, v.Verified)
	assert.Contains(t, v.Detail, "not a regular file")
}

// A copy over a disk (new inode) or a removed stamp is unverifiable; a
// missing directory is binding_missing; a READY newer than the store is
// journal_behind. Verification never mutates.
func TestVerifyIdentityAndState(t *testing.T) {
	x := newBx(t)
	s := x.spec(4096)
	x.mustCreate(s)
	dir := x.bindingDir(s)
	require.NoError(t, unix.Removexattr(dir+"/data-data.raw", StampXattr))
	v, err := x.m.Verify(context.Background(), s.VMUID, s.BindingID)
	require.NoError(t, err)
	assert.Equal(t, HoldUnverifiable, v.Hold)
	assert.Contains(t, v.Detail, "file_identity")

	s2 := x.spec(4096)
	x.mustCreate(s2)
	require.NoError(t, os.Rename(x.bindingDir(s2), x.path("moved")))
	v, err = x.m.Verify(context.Background(), s2.VMUID, s2.BindingID)
	require.NoError(t, err)
	assert.Equal(t, HoldBindingMissing, v.Hold)
	_, err = os.Stat(x.path("moved"))
	assert.NoError(t, err)

	v, err = x.m.Verify(context.Background(), "vm-unknown", rid())
	require.NoError(t, err)
	assert.False(t, v.Exists)
}

// Boot verifies the binding with the seed's hash and the VM uid, requires
// no VMM, keeps the binding lock and the verified files open, and returns
// the attachments: root, data disks by name, then the read-only seed.
// ConfirmLocked sees the VMM's locks on the verified inodes.
func TestBootHandOff(t *testing.T) {
	x := newBx(t)
	s := x.spec(4096)
	x.mustCreate(s)
	h, err := x.m.Boot(context.Background(), s.VMUID, s.BindingID, testUID)
	require.NoError(t, err)
	var ids []string
	for _, d := range h.Disks {
		ids = append(ids, d.ID)
		assert.True(t, filepath.IsAbs(d.Path))
		assert.Equal(t, d.ID == "seed", d.ReadOnly)
	}
	assert.Equal(t, []string{"root", "data-data", "data-logs", "seed"}, ids)

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	err = h.ConfirmLocked(ctx)
	cancel()
	assert.ErrorIs(t, err, ErrNotLocked, "no VMM lock yet")

	// The binding lock is held: a delete waits.
	dref, _ := x.runnable()
	deleted := make(chan error, 1)
	go func() { deleted <- x.m.DeleteBinding(context.Background(), dref, s.VMUID, s.BindingID) }()
	select {
	case <-deleted:
		t.Fatal("a delete ran during the boot hand-off")
	case <-time.After(100 * time.Millisecond):
	}

	// The VMM opens each file and takes its OFD lock (a read lock on the seed).
	var vmm []*os.File
	for _, d := range h.Disks {
		flag, typ := os.O_RDWR, int16(unix.F_WRLCK)
		if d.ReadOnly {
			flag, typ = os.O_RDONLY, unix.F_RDLCK
		}
		f, err := os.OpenFile(d.Path, flag, 0)
		require.NoError(t, err)
		vmm = append(vmm, f)
		require.NoError(t, unix.FcntlFlock(f.Fd(), unix.F_OFD_SETLK, &unix.Flock_t{Type: typ}))
	}
	require.NoError(t, h.ConfirmLocked(context.Background()))
	require.NoError(t, h.Release())
	require.NoError(t, h.Release(), "a second release is a no-op")
	err = <-deleted
	require.ErrorIs(t, err, ErrInDoubt, "the delete now meets the VMM's locks")
	assert.Equal(t, string(HoldVMMPresent), ReasonOf(err))
	for _, f := range vmm {
		_ = f.Close()
	}
}

// Boot refuses (definitely: nothing changed) a seed whose content changed
// with its size kept, another VM uid, and a VMM that runs (guards
// storage-boot-seed-hash, storage-boot-uid-match, storage-boot-evidence).
func TestBootRefusals(t *testing.T) {
	x := newBx(t)
	s := x.spec(4096)
	x.mustCreate(s)

	boot := func(uid uint32) error {
		h, err := x.m.Boot(context.Background(), s.VMUID, s.BindingID, uid)
		if h != nil {
			h.Abort() // a mutant that boots must not keep the lock
		}
		return err
	}
	err := boot(testUID + 1)
	require.ErrorIs(t, err, executor.ErrNotPerformed)
	assert.Equal(t, string(HoldUnverifiable), ReasonOf(err))

	x.fence.set(false, nil)
	err = boot(testUID)
	assert.Equal(t, string(HoldVMMPresent), ReasonOf(err))
	x.fence.set(true, nil)

	seedPath := x.bindingDir(s) + "/seed.iso"
	f, err := os.OpenFile(seedPath, os.O_RDWR, 0)
	require.NoError(t, err)
	_, err = f.WriteAt([]byte{0xff}, 40000)
	require.NoError(t, err)
	require.NoError(t, f.Close())
	err = boot(testUID)
	require.ErrorIs(t, err, executor.ErrNotPerformed)
	assert.Equal(t, string(HoldUnverifiable), ReasonOf(err))
	v, err := x.m.Verify(context.Background(), s.VMUID, s.BindingID)
	require.NoError(t, err)
	assert.True(t, v.Verified, "verification without the seed hash still passes")
}
