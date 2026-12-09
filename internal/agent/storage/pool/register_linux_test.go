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
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/journal/journalpb"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/fsx"
)

// Registration creates the layout, records the identity and probes, writes
// the marker of epoch 1 and leaves the pool recovering until recovery is
// done; a restart passes every start-up check.
func TestRegisterAndStart(t *testing.T) {
	h := newHx(t)
	st := h.status()
	assert.Equal(t, ReasonNotRegistered, st.Reason)
	assert.Empty(t, st.Detail)

	require.NoError(t, h.m.Register(context.Background(), testPeer, testPool, h.dir))
	assert.Equal(t, ReasonRecovering, h.status().Reason, "ready only after recovery")
	h.m.RecoveryDone()
	st = h.status()
	require.Equal(t, ReasonReady, st.Reason, st.Detail)
	assert.True(t, st.Ready)
	assert.Equal(t, uint64(1), st.EpochHW)
	assert.Equal(t, h.fstype, st.FSType)

	rec := h.rec()
	assert.Equal(t, pb.StoragePoolState_STORAGE_POOL_STATE_READY, rec.GetState())
	assert.Equal(t, testFSUUID, rec.GetFsUuid())
	assert.Equal(t, "dm-uuid", rec.GetDevice().GetKind())
	assert.Equal(t, testDMUUID, rec.GetDevice().GetId())
	assert.Equal(t, uint64(1), rec.GetEpochHw())
	assert.NotZero(t, rec.GetRegisteredSeq())
	for _, p := range []string{probeBtime, probeXattr, probeACL, probeNoDefaultACL, probeODirect, probeNoReplace, probeSameMount, probeOFD, probeOpenat2} {
		assert.True(t, rec.GetProbes()[p], p)
	}
	if h.fstype == fsExt4 {
		assert.False(t, rec.GetProbes()[probeReflink], "ext4 is the degraded, copying mode")
	}

	mk := h.markerOnDisk()
	assert.Equal(t, uint64(1), mk.Epoch)
	assert.Equal(t, testHost, mk.HostID)
	assert.Equal(t, rec.GetPoolUuid(), mk.PoolUUID)
	assert.Equal(t, testPool, mk.PoolName)
	fi, err := os.Stat(filepath.Join(h.dir, MarkerName))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), fi.Mode().Perm(), "only the agent reads the marker")
	fi, err = os.Stat(filepath.Join(h.dir, MarkerPartName))
	require.NoError(t, err, "the next marker is pre-allocated")
	assert.Zero(t, fi.Size())
	for _, l := range layout {
		fi, err := os.Stat(filepath.Join(h.dir, l.name))
		require.NoError(t, err, l.name)
		assert.Equal(t, os.FileMode(l.mode), fi.Mode().Perm(), l.name)
	}
	fi, err = os.Stat(h.dir)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(rootMode), fi.Mode().Perm())
	names, err := os.ReadDir(filepath.Join(h.dir, probeDir))
	require.NoError(t, err)
	assert.Empty(t, names, "the probe directory is emptied")

	var reg *AuditEvent
	for _, ev := range h.auditEvents() {
		if ev.Event == CmdRegister {
			reg = &ev
		}
	}
	require.NotNil(t, reg)
	assert.Equal(t, resultOK, reg.Result)
	assert.Equal(t, "1000", reg.Peer.AdvisoryLoginUID, "the audit names the human behind the command")

	h.open()
	assert.Equal(t, ReasonRecovering, h.status().Reason)
	h.m.RecoveryDone()
	assert.Equal(t, ReasonReady, h.status().Reason, h.status().Detail)

	err = h.m.Register(context.Background(), testPeer, testPool, h.dir)
	assert.Equal(t, ReasonRefused, ReasonOf(err), "a registered pool is not registered again")
}

// Every durability point of registration is fsynced in order: each new
// subdirectory, then the root, before the registering record; the marker
// before its rename; the root after it, before the ready record; the next
// marker's pre-allocation after.
func TestRegisterDurabilityPoints(t *testing.T) {
	h := newHx(t)
	h.resetEvents()
	require.NoError(t, h.m.Register(context.Background(), testPeer, testPool, h.dir))
	evs := h.trace()
	requireSyncPoints(t, evs, guard.PoolSyncRegisterSubdirs, len(layout)+3)
	requireSyncPoints(t, evs, guard.PoolSyncRegisterRoot, 1)
	requireSyncPoints(t, evs, guard.PoolSyncMarker, 1)
	requireSyncPoints(t, evs, guard.PoolSyncMarkerRoot, 1)
	requireSyncPoints(t, evs, guard.PoolSyncMarkerPrealloc, 1)

	lastMkdir := -1
	for i, e := range evs {
		if len(e) > 11 && e[:11] == "fs:mkdirat:" {
			lastMkdir = i
		}
	}
	root := indexAfter(evs, "sync:"+string(guard.PoolSyncRegisterRoot), 0)
	registering := indexAfter(evs, "commit:registering", 0)
	require.Greater(t, root, lastMkdir, "the root is fsynced after the last subdirectory")
	require.Greater(t, registering, root, "the registering record follows the root fsync")
	mkSync := indexAfter(evs, "sync:"+string(guard.PoolSyncMarker), 0)
	rename := indexAfter(evs, "fs:renameat2:"+MarkerPartName, 0)
	rootSync := indexAfter(evs, "sync:"+string(guard.PoolSyncMarkerRoot), 0)
	ready := indexAfter(evs, "commit:ready", 0)
	require.True(t, registering < mkSync && mkSync < rename && rename < rootSync && rootSync < ready,
		"registering %d < marker fsync %d < rename %d < root fsync %d < ready %d", registering, mkSync, rename, rootSync, ready)
	require.Greater(t, indexAfter(evs, "sync:"+string(guard.PoolSyncMarkerPrealloc), 0), ready)
}

// The registration refusals, each before anything is written.
func TestRegisterRefusals(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name   string
		edit   func(h *hx)
		reason Reason
		detail string
	}{
		{"not enrolled", func(h *hx) { h.host = "" }, ReasonRefused, detailNotEnrolled},
		{"not a mount point", func(h *hx) {
			h.sys.mountinfo("30 1 1:1 / / rw - ext4 /dev/root rw")
		}, ReasonNotMounted, "not a mount point"},
		{"not the filesystem root", func(h *hx) {
			h.sys.mountinfo(fmt.Sprintf("40 30 %d:%d /sub %s rw - %s /dev/x rw", h.maj, h.min, h.dir, h.fstype))
		}, ReasonNotMounted, "the mount is not the root of its filesystem"},
		{"another device", func(h *hx) {
			h.sys.mountinfo(fmt.Sprintf("40 30 %d:%d / %s rw - %s /dev/x rw", h.maj, h.min+100, h.dir, h.fstype))
		}, ReasonNotMounted, "the opened root is not on the mounted device"},
		{"not the root of a mount", func(h *hx) {
			h.h.mountRoot = func(*fsx.File) (bool, error) { return false, nil }
			h.open()
		}, ReasonNotMounted, "the opened root is not the root of a mount"},
		{"a symbolic link in the path", func(h *hx) {
			link := filepath.Join(filepath.Dir(filepath.Dir(h.dir)), "lnk-"+filepath.Base(filepath.Dir(h.dir)))
			require.NoError(t, os.Symlink(filepath.Dir(h.dir), link))
			h.dir = filepath.Join(link, "pool")
			h.o.Pools = []Config{{Name: testPool, Path: h.dir}}
			h.writeMounts()
			h.open()
		}, ReasonNotMounted, "a component of the pool path is a symbolic link"},
		{"btrfs", func(h *hx) { h.fstype = "btrfs"; h.writeMounts() }, ReasonUnsupportedFS, "btrfs"},
		{"tmpfs", func(h *hx) { h.fstype = "tmpfs"; h.writeMounts() }, ReasonUnsupportedFS, "tmpfs"},
		{"not empty", func(h *hx) {
			require.NoError(t, os.WriteFile(filepath.Join(h.dir, "stray"), nil, 0o600))
		}, ReasonRefused, "the mount root is not empty"},
		{"root not owned by the agent", func(h *hx) { h.uid = h.uid + 1; h.open() }, ReasonUnsupportedFS, "the pool root is not owned by the agent's user"},
		{"no filesystem uuid", func(h *hx) {
			require.NoError(t, os.Remove(filepath.Join(h.sys.paths.UdevData, fmt.Sprintf("b%d:%d", h.maj, h.min))))
		}, ReasonUnsupportedFS, detailNoFSUUID},
		{"unstable device", func(h *hx) {
			require.NoError(t, os.WriteFile(filepath.Join(h.sys.paths.Sys, "devices/virtual/block/dm-7/dm/uuid"), []byte("\n"), 0o644))
		}, ReasonUnsupportedFS, detailUnstableDevice},
		{"regulated, not encrypted", func(h *hx) { h.o.Profile = ProfileRegulated; h.open() }, ReasonUnsupportedFS, detailNotEncrypted},
		{"regulated, no project quota", func(h *hx) {
			require.NoError(t, os.WriteFile(filepath.Join(h.sys.paths.Sys, "devices/virtual/block/dm-7/dm/uuid"), []byte("CRYPT-LUKS2-0011-pool\n"), 0o644))
			h.o.Profile = ProfileRegulated
			h.open()
		}, ReasonUnsupportedFS, detailNoPrjquota},
		{"regulated, project quotas accounted but not enforced", func(h *hx) {
			require.NoError(t, os.WriteFile(filepath.Join(h.sys.paths.Sys, "devices/virtual/block/dm-7/dm/uuid"), []byte("CRYPT-LUKS2-0011-pool\n"), 0o644))
			h.mntOpts = "rw,pqnoenforce"
			h.writeMounts()
			h.o.Profile = ProfileRegulated
			h.open()
		}, ReasonUnsupportedFS, detailNoPrjquota},
		{"default ACL", func(h *hx) {
			acl := fsx.EncodeACL(fsx.ACL{{Tag: fsx.TagUserObj, Perm: 7}, {Tag: fsx.TagGroupObj, Perm: 5}, {Tag: fsx.TagOther, Perm: 5}})
			require.NoError(t, unix.Setxattr(h.dir, fsx.XattrACLDefault, acl, 0))
		}, ReasonUnsupportedFS, "probe_" + probeNoDefaultACL},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := newHx(t)
			c.edit(h)
			err := h.m.Register(ctx, testPeer, testPool, h.dir)
			require.Error(t, err)
			var re *RefusedError
			require.ErrorAs(t, err, &re, "%v", err)
			assert.Equal(t, c.reason, re.Reason, re.Detail)
			assert.Equal(t, c.detail, re.Detail)
			_, err = os.Stat(filepath.Join(h.dir, MarkerName))
			assert.True(t, os.IsNotExist(err), "no marker is written")
			_, ok, err := h.m.readRecord(ctx, testPool)
			require.NoError(t, err)
			assert.False(t, ok, "no record is written")
			evs := h.auditEvents()
			require.NotEmpty(t, evs)
			assert.Equal(t, resultRefused, evs[len(evs)-1].Result, "a refusal is audited")
		})
	}

	t.Run("the configured path only", func(t *testing.T) {
		h := newHx(t)
		err := h.m.Register(ctx, testPeer, testPool, h.dir+"/x")
		assert.Equal(t, ReasonRefused, ReasonOf(err))
		err = h.m.Register(ctx, testPeer, "pool-other", h.dir)
		assert.Equal(t, ReasonRefused, ReasonOf(err))
	})
	t.Run("quotas not enforced are reported as no quota", func(t *testing.T) {
		h := newHx(t)
		h.mntOpts = "rw,pqnoenforce"
		h.writeMounts()
		h.open()
		h.register()
		assert.False(t, h.status().Quota)
	})
	t.Run("lost+found is allowed", func(t *testing.T) {
		h := newHx(t)
		require.NoError(t, os.Mkdir(filepath.Join(h.dir, lostFound), 0o700))
		h.register()
	})
	t.Run("regulated with an encrypted device and project quotas", func(t *testing.T) {
		h := newHx(t)
		require.NoError(t, os.WriteFile(filepath.Join(h.sys.paths.Sys, "devices/virtual/block/dm-7/dm/uuid"), []byte("CRYPT-LUKS2-0011-pool\n"), 0o644))
		h.mntOpts = "rw,prjquota"
		h.writeMounts()
		h.o.Profile = ProfileRegulated
		h.o.QuotasApplied = true
		h.open()
		d, err := os.Open(h.dir)
		require.NoError(t, err)
		_, _, errno := unix.Syscall(unix.SYS_IOCTL, d.Fd(), 0x801c581f, uintptr(0))
		_ = d.Close()
		if errno == unix.ENOTTY || errno == unix.EOPNOTSUPP {
			t.Skip("FS_IOC_FSGETXATTR is not available on the runner filesystem")
		}
		h.register()
		assert.True(t, h.status().Quota)

		// Without the bindings applying quotas the pool reports none.
		h.o.QuotasApplied = false
		h.open()
		h.m.RecoveryDone()
		assert.False(t, h.status().Quota)
	})
}

// A regulated agent keeps a registered pool not ready at start when it was
// registered without project quotas (a standard agent registered it) or its
// mount no longer enforces them (guard pool-regulated-prjquota-start).
func TestStartupRegulatedNeedsProjectQuotas(t *testing.T) {
	encrypt := func(h *hx) {
		require.NoError(t, os.WriteFile(filepath.Join(h.sys.paths.Sys, "devices/virtual/block/dm-7/dm/uuid"), []byte("CRYPT-LUKS2-0011-pool\n"), 0o644))
	}
	t.Run("registered without project quotas", func(t *testing.T) {
		h := newHx(t)
		encrypt(h)
		h.register()
		h.o.Profile = ProfileRegulated
		h.open()
		h.m.RecoveryDone()
		st := h.status()
		assert.False(t, st.Ready)
		assert.Equal(t, ReasonUnsupportedFS, st.Reason)
		assert.Equal(t, detailNoPrjquota, st.Detail)
	})
	t.Run("remounted without enforcement", func(t *testing.T) {
		h := newHx(t)
		encrypt(h)
		h.mntOpts = "rw,prjquota"
		h.writeMounts()
		h.o.Profile = ProfileRegulated
		h.open()
		d, err := os.Open(h.dir)
		require.NoError(t, err)
		_, _, errno := unix.Syscall(unix.SYS_IOCTL, d.Fd(), 0x801c581f, uintptr(0))
		_ = d.Close()
		if errno == unix.ENOTTY || errno == unix.EOPNOTSUPP {
			t.Skip("FS_IOC_FSGETXATTR is not available on the runner filesystem")
		}
		h.register()
		h.mntOpts = "rw,prjquota,pqnoenforce"
		h.writeMounts()
		h.open()
		h.m.RecoveryDone()
		st := h.status()
		assert.False(t, st.Ready)
		assert.Equal(t, detailNoPrjquota, st.Detail)

		// The standard profile serves the same pool, and reports no quota
		// even with the bindings applying quotas: the mount no longer
		// enforces them (read now, not at registration).
		h.o.Profile = ProfileStandard
		h.o.QuotasApplied = true
		h.open()
		h.m.RecoveryDone()
		st = h.status()
		assert.True(t, st.Ready, st.Detail)
		assert.False(t, st.Quota)
		enforced, err := h.m.QuotaEnforced(testPool)
		require.NoError(t, err)
		assert.False(t, enforced)

		// Mounted with enforcement again: reported as enforced at the call.
		h.mntOpts = "rw,prjquota"
		h.writeMounts()
		enforced, err = h.m.QuotaEnforced(testPool)
		require.NoError(t, err)
		assert.True(t, enforced)
		_, err = h.m.QuotaEnforced("pool-other")
		assert.Error(t, err)
	})
}

// An interrupted registration resumes, whichever step it stopped after.
func TestRegisterResumes(t *testing.T) {
	for _, point := range []string{"after-registering", "after-marker"} {
		t.Run(point, func(t *testing.T) {
			h := newHx(t)
			h.h.crash = func(p string) bool { return p == point }
			h.open()
			err := h.m.Register(context.Background(), testPeer, testPool, h.dir)
			require.ErrorIs(t, err, errCrashed)
			h.h.crash = nil
			h.open()
			st := h.status()
			assert.Equal(t, ReasonNotRegistered, st.Reason)
			assert.Equal(t, detailIncomplete, st.Detail)
			h.register()
			assert.Equal(t, uint64(1), h.markerOnDisk().Epoch)
		})
	}
}

// The start-up checks, in order, each with its reason.
func TestStartupChecks(t *testing.T) {
	cases := []struct {
		name   string
		edit   func(h *hx)
		reason Reason
		detail string
	}{
		{"not mounted", func(h *hx) { h.sys.mountinfo("30 1 1:1 / / rw - ext4 /dev/root rw") }, ReasonNotMounted, "not a mount point"},
		{"marker missing", func(h *hx) { require.NoError(t, os.Remove(filepath.Join(h.dir, MarkerName))) }, ReasonMarkerInvalid, "no marker"},
		{"marker corrupt", func(h *hx) {
			p := filepath.Join(h.dir, MarkerName)
			b, err := os.ReadFile(p)
			require.NoError(t, err)
			b[len(b)-3] ^= 1
			require.NoError(t, os.WriteFile(p, b, 0o644))
		}, ReasonMarkerInvalid, "the marker does not verify"},
		{"foreign host", func(h *hx) { h.host = "host-2" }, ReasonForeignHost, "the marker names another host"},
		{"not enrolled", func(h *hx) { h.host = "" }, ReasonForeignHost, detailNotEnrolled},
		{"filesystem uuid changed", func(h *hx) {
			h.sys.udev(fmt.Sprintf("%d:%d", h.maj, h.min), map[string]string{"ID_FS_UUID": "ffffffff-0000-4000-8000-000000000000"})
		}, ReasonIdentityMismatch, "fs_uuid"},
		{"device changed", func(h *hx) {
			require.NoError(t, os.WriteFile(filepath.Join(h.sys.paths.Sys, "devices/virtual/block/dm-7/dm/uuid"), []byte("LVM-other\n"), 0o644))
		}, ReasonIdentityMismatch, "device"},
		{"marker of another pool", func(h *hx) {
			mk := h.markerOnDisk()
			mk.PoolUUID = "00112233445566778899aabbccddeeff"
			h.writeMarkerFile(mk)
		}, ReasonIdentityMismatch, "pool_uuid"},
		{"regulated, not encrypted", func(h *hx) { h.o.Profile = ProfileRegulated }, ReasonUnsupportedFS, detailNotEncrypted},
		{"duplicate pool", func(h *hx) {
			clone := filepath.Join(filepath.Dir(h.dir), "clone")
			require.NoError(t, os.Mkdir(clone, 0o700))
			b, err := os.ReadFile(filepath.Join(h.dir, MarkerName))
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(filepath.Join(clone, MarkerName), b, 0o644))
			h.extra = []string{fmt.Sprintf("41 30 250:%d / %s rw - %s /dev/sdz %s", h.min+1, clone, h.fstype, "rw"),
				fmt.Sprintf("42 30 250:%d / %s/again rw - %s /dev/sdz rw", h.min+1, clone, h.fstype)}
			h.writeMounts()
		}, ReasonDuplicatePool, "2 mounted filesystems carry this pool"},
		{"same epoch, another writer", func(h *hx) {
			mk := h.markerOnDisk()
			mk.EnrolmentID, mk.OpID, mk.Step = rid(), rid(), 4
			h.writeMarkerFile(mk)
		}, ReasonMarkerInvalid, ""},
		{"store older than the pool", func(h *hx) {
			mk := h.markerOnDisk()
			mk.Epoch = 5
			h.writeMarkerFile(mk)
		}, ReasonJournalLost, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := newHx(t)
			h.register()
			c.edit(h)
			h.open()
			h.m.RecoveryDone()
			st := h.status()
			assert.Equal(t, c.reason, st.Reason, st.Detail)
			assert.Equal(t, c.detail, st.Detail)
			assert.False(t, st.Ready)
		})
	}

	t.Run("a second mount of the pool itself counts once", func(t *testing.T) {
		h := newHx(t)
		h.register()
		h.extra = []string{fmt.Sprintf("41 30 %d:%d / %s/../pool-bind rw - %s /dev/mapper/test rw", h.maj, h.min, h.dir, h.fstype)}
		h.writeMounts()
		h.open()
		h.m.RecoveryDone()
		assert.Equal(t, ReasonReady, h.status().Reason, h.status().Detail)
	})

	t.Run("a pool of another store", func(t *testing.T) {
		h := newHx(t)
		h.register()
		h.openStore()
		h.open()
		st := h.status()
		assert.Equal(t, ReasonNotRegistered, st.Reason)
		assert.Equal(t, detailForeignStore, st.Detail)
	})
}
