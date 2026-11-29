//go:build virtrigaud_dev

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
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func mnt(fstype string, maj, min uint32) Mount {
	return Mount{FSType: fstype, Major: maj, Minor: min, Root: "/", MountPoint: "/srv/pool"}
}

// Pool identity on device-chain fixtures. The identity is the top-level
// device's own identifier, so ordinary stacks give no false positive.
func TestIdentityFixtures(t *testing.T) {
	const fsu = "11111111-2222-3333-4444-555555555555"

	t.Run("lvm on a partition", func(t *testing.T) {
		f := newSysFixture(t)
		sda := f.dev("pci0/host0/block/sda", "8:0", map[string]string{"device/wwid": "naa.5000c500a1b2c3d4"})
		sda2 := f.dev("pci0/host0/block/sda/sda2", "8:2", map[string]string{"partition": "2"})
		dm := f.dev("virtual/block/dm-0", "252:0", map[string]string{"dm/uuid": "LVM-vguuidlvuuid"})
		f.slave(dm, sda2)
		_ = sda
		f.udev("252:0", map[string]string{"ID_FS_UUID": fsu})
		id, detail, err := identityProbe{paths: f.paths}.probe(mnt("xfs", 252, 0))
		require.NoError(t, err)
		require.Empty(t, detail)
		assert.Equal(t, fsu, id.FSUUID)
		assert.Equal(t, Device{Kind: "dm-uuid", ID: "LVM-vguuidlvuuid"}, id.Device)
		assert.Equal(t, []Device{{Kind: "dm", ID: "dm-0:LVM-vguuidlvuuid"}, {Kind: "part", ID: "sda2"}, {Kind: "disk", ID: "sda"}}, id.Chain)
		assert.False(t, id.Encrypted)
	})

	t.Run("dm-crypt over lvm", func(t *testing.T) {
		f := newSysFixture(t)
		sdb := f.dev("pci0/host1/block/sdb", "8:16", map[string]string{"device/wwid": "naa.1"})
		lv := f.dev("virtual/block/dm-0", "252:0", map[string]string{"dm/uuid": "LVM-x"})
		f.slave(lv, sdb)
		crypt := f.dev("virtual/block/dm-1", "252:1", map[string]string{"dm/uuid": "CRYPT-LUKS2-abcdef-pool"})
		f.slave(crypt, lv)
		f.udev("252:1", map[string]string{"ID_FS_UUID": fsu})
		id, _, err := identityProbe{paths: f.paths}.probe(mnt("ext4", 252, 1))
		require.NoError(t, err)
		assert.Equal(t, "CRYPT-LUKS2-abcdef-pool", id.Device.ID)
		assert.True(t, id.Encrypted)
		assert.Len(t, id.Chain, 3)
	})

	t.Run("md raid1 with metadata at the end", func(t *testing.T) {
		f := newSysFixture(t)
		a := f.dev("pci0/block/sdc", "8:32", map[string]string{"device/wwid": "naa.c"})
		a1 := f.dev("pci0/block/sdc/sdc1", "8:33", map[string]string{"partition": "1"})
		b := f.dev("pci0/block/sdd", "8:48", map[string]string{"device/wwid": "naa.d"})
		b1 := f.dev("pci0/block/sdd/sdd1", "8:49", map[string]string{"partition": "1"})
		_, _ = a, b
		md := f.dev("virtual/block/md0", "9:0", map[string]string{"md/uuid": "aaaa:bbbb:cccc:dddd"})
		f.slave(md, a1)
		f.slave(md, b1)
		// With metadata 1.0 the members carry the filesystem too; udev
		// still names the fs on the array, and the members do not change
		// the array's identity.
		f.udev("9:0", map[string]string{"ID_FS_UUID": fsu})
		f.udev("8:33", map[string]string{"ID_FS_UUID": fsu})
		f.udev("8:49", map[string]string{"ID_FS_UUID": fsu})
		id, _, err := identityProbe{paths: f.paths}.probe(mnt("xfs", 9, 0))
		require.NoError(t, err)
		assert.Equal(t, Device{Kind: "md-uuid", ID: "aaaa:bbbb:cccc:dddd"}, id.Device)
		assert.Equal(t, fsu, id.FSUUID)
	})

	t.Run("multipath", func(t *testing.T) {
		f := newSysFixture(t)
		p1 := f.dev("pci0/host2/block/sde", "8:64", map[string]string{"device/wwid": "naa.600508b1"})
		p2 := f.dev("pci0/host3/block/sdf", "8:80", map[string]string{"device/wwid": "naa.600508b1"})
		mp := f.dev("virtual/block/dm-3", "252:3", map[string]string{"dm/uuid": "mpath-3600508b1"})
		f.slave(mp, p1)
		f.slave(mp, p2)
		f.udev("252:3", map[string]string{"ID_FS_UUID": fsu})
		f.udev("8:64", map[string]string{"ID_FS_UUID": fsu})
		f.udev("8:80", map[string]string{"ID_FS_UUID": fsu})
		id, _, err := identityProbe{paths: f.paths}.probe(mnt("xfs", 252, 3))
		require.NoError(t, err)
		assert.Equal(t, Device{Kind: "dm-uuid", ID: "mpath-3600508b1"}, id.Device, "two paths, one identity")
	})

	t.Run("partition of a disk", func(t *testing.T) {
		f := newSysFixture(t)
		f.dev("pci0/block/sdg", "8:96", map[string]string{"device/wwid": "naa.g"})
		f.dev("pci0/block/sdg/sdg1", "8:97", map[string]string{"partition": "1"})
		f.udev("8:97", map[string]string{"ID_FS_UUID": fsu, "ID_PART_ENTRY_UUID": "0f0e0d0c-0001"})
		id, _, err := identityProbe{paths: f.paths}.probe(mnt("ext4", 8, 97))
		require.NoError(t, err)
		assert.Equal(t, Device{Kind: "wwn-part", ID: "naa.g/0f0e0d0c-0001"}, id.Device)
	})

	t.Run("nvme partition without a partition uuid", func(t *testing.T) {
		f := newSysFixture(t)
		f.dev("pci1/nvme/nvme0/block/nvme0n1", "259:0", map[string]string{"wwid": "eui.0025385b71b0a1b2"})
		f.dev("pci1/nvme/nvme0/block/nvme0n1/nvme0n1p2", "259:2", map[string]string{"partition": "2"})
		f.udev("259:2", map[string]string{"ID_FS_UUID": fsu})
		id, _, err := identityProbe{paths: f.paths}.probe(mnt("xfs", 259, 2))
		require.NoError(t, err)
		assert.Equal(t, Device{Kind: "nvme-eui-part", ID: "eui.0025385b71b0a1b2/p2"}, id.Device)
	})

	t.Run("virtio disk", func(t *testing.T) {
		f := newSysFixture(t)
		f.dev("pci0/virtio3/block/vdb", "253:16", map[string]string{"serial": "pool-disk-1"})
		f.udev("253:16", map[string]string{"ID_FS_UUID": fsu})
		id, _, err := identityProbe{paths: f.paths}.probe(mnt("xfs", 253, 16))
		require.NoError(t, err)
		assert.Equal(t, Device{Kind: "virtio-serial", ID: "pool-disk-1"}, id.Device)
	})
}

// A device without a stable identity (a bare loop device, a dm device with
// no UUID) is refused, unless the development flag allows it (guard
// pool-stable-device).
func TestIdentityRefusesUnstableDevice(t *testing.T) {
	const fsu = "11111111-2222-3333-4444-555555555555"
	f := newSysFixture(t)
	f.dev("virtual/block/loop7", "7:7", map[string]string{"loop": "<dir>", "loop/backing_file": "/var/tmp/x.img"})
	f.udev("7:7", map[string]string{"ID_FS_UUID": fsu})
	f.dev("virtual/block/dm-9", "252:9", map[string]string{"dm/uuid": ""})
	f.udev("252:9", map[string]string{"ID_FS_UUID": fsu})
	for _, m := range []Mount{mnt("xfs", 7, 7), mnt("xfs", 252, 9)} {
		_, detail, err := identityProbe{paths: f.paths}.probe(m)
		require.NoError(t, err)
		assert.Equal(t, detailUnstableDevice, detail, m.DevKey())
		id, detail, err := identityProbe{paths: f.paths, allowUnstable: true}.probe(m)
		require.NoError(t, err)
		assert.Empty(t, detail)
		assert.Equal(t, "unstable", id.Device.Kind)
	}
}

// The filesystem UUID comes from FS_IOC_GETFSUUID, else udev's database,
// else exactly one by-uuid link resolved through sysfs; never f_fsid (guards
// pool-fs-uuid-required and pool-udev-single-match).
func TestFSUUIDRoutes(t *testing.T) {
	f := newSysFixture(t)
	f.dev("pci0/virtio3/block/vdc", "253:32", map[string]string{"serial": "s"})
	f.dev("pci0/virtio3/block/vdd", "253:48", map[string]string{"serial": "t"})
	p := identityProbe{paths: f.paths}

	_, detail, err := p.probe(mnt("xfs", 253, 32))
	require.NoError(t, err)
	assert.Equal(t, detailNoFSUUID, detail, "no route gives a UUID: refused, no fallback")

	f.byUUID("aaaaaaaa-0000-0000-0000-000000000001", "vdc")
	f.byUUID("bbbbbbbb-0000-0000-0000-000000000002", "vdd")
	id, _, err := p.probe(mnt("xfs", 253, 32))
	require.NoError(t, err)
	assert.Equal(t, "aaaaaaaa-0000-0000-0000-000000000001", id.FSUUID, "the by-uuid link whose target resolves to the device")

	f.byUUID("cccccccc-0000-0000-0000-000000000003", "vdc")
	_, _, err = p.probe(mnt("xfs", 253, 32))
	require.ErrorIs(t, err, errNoIdentity, "two links resolve to one device: refused")

	f.udev("253:32", map[string]string{"ID_FS_UUID": "dddddddd-0000-0000-0000-000000000004"})
	id, _, err = p.probe(mnt("xfs", 253, 32))
	require.NoError(t, err)
	assert.Equal(t, "dddddddd-0000-0000-0000-000000000004", id.FSUUID, "udev's database comes before the links")

	p.ioctl = func() (string, error) { return "eeeeeeee-0000-0000-0000-000000000005", nil }
	id, _, err = p.probe(mnt("xfs", 253, 32))
	require.NoError(t, err)
	assert.Equal(t, "eeeeeeee-0000-0000-0000-000000000005", id.FSUUID, "the ioctl comes first where the kernel has it")
}

func TestCheckFSType(t *testing.T) {
	assert.Empty(t, checkFSType("xfs"))
	assert.Empty(t, checkFSType("ext4"))
	for _, ty := range []string{"btrfs", "tmpfs", "overlay", "nfs4", "fuse.sshfs", "zfs", "cifs", "ceph"} {
		assert.NotEmpty(t, checkFSType(ty), ty)
	}
	assert.Equal(t, "fs_type_ext3", checkFSType("ext3"))
}

// No code path of the package reads f_fsid: a static check over its
// sources.
func TestNoFsidRead(t *testing.T) {
	files, err := filepath.Glob("*.go")
	require.NoError(t, err)
	fset := token.NewFileSet()
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		src, err := os.ReadFile(name)
		require.NoError(t, err)
		f, err := parser.ParseFile(fset, name, src, 0)
		require.NoError(t, err)
		ast.Inspect(f, func(n ast.Node) bool {
			if sel, ok := n.(*ast.SelectorExpr); ok && sel.Sel.Name == "Fsid" {
				t.Errorf("%s: reads %s", fset.Position(sel.Pos()), sel.Sel.Name)
			}
			return true
		})
	}
}

// The regulated encryption rule: every path from the top device down to
// each leaf disk passes through a LUKS mapping; plain dm-crypt does not count
// (guards pool-encrypted-every-path, pool-encrypted-luks-only).
func TestEncryptionCoversEveryPath(t *testing.T) {
	const fsu = "11111111-2222-3333-4444-555555555555"
	probe := func(f *sysFixture, maj, min uint32) Identity {
		f.udev(fmt.Sprintf("%d:%d", maj, min), map[string]string{"ID_FS_UUID": fsu})
		id, d, err := identityProbe{paths: f.paths}.probe(mnt("xfs", maj, min))
		require.NoError(t, err)
		require.Empty(t, d)
		return id
	}
	t.Run("a volume spanning a LUKS PV and a plain PV", func(t *testing.T) {
		f := newSysFixture(t)
		a := f.dev("pci0/block/sda", "8:0", map[string]string{"device/wwid": "naa.a"})
		b := f.dev("pci0/block/sdb", "8:16", map[string]string{"device/wwid": "naa.b"})
		crypt := f.dev("virtual/block/dm-0", "252:0", map[string]string{"dm/uuid": "CRYPT-LUKS2-aa-pv"})
		f.slave(crypt, a)
		lv := f.dev("virtual/block/dm-1", "252:1", map[string]string{"dm/uuid": "LVM-span"})
		f.slave(lv, crypt)
		f.slave(lv, b)
		assert.False(t, probe(f, 252, 1).Encrypted, "the plain PV is a path without encryption")
	})
	t.Run("a volume on LUKS PVs only", func(t *testing.T) {
		f := newSysFixture(t)
		a := f.dev("pci0/block/sda", "8:0", map[string]string{"device/wwid": "naa.a"})
		a1 := f.dev("pci0/block/sda/sda1", "8:1", map[string]string{"partition": "1"})
		b := f.dev("pci0/block/sdb", "8:16", map[string]string{"device/wwid": "naa.b"})
		_ = a
		c1 := f.dev("virtual/block/dm-0", "252:0", map[string]string{"dm/uuid": "CRYPT-LUKS1-aa-pv1"})
		f.slave(c1, a1)
		c2 := f.dev("virtual/block/dm-2", "252:2", map[string]string{"dm/uuid": "CRYPT-LUKS2-bb-pv2"})
		f.slave(c2, b)
		lv := f.dev("virtual/block/dm-1", "252:1", map[string]string{"dm/uuid": "LVM-span"})
		f.slave(lv, c1)
		f.slave(lv, c2)
		assert.True(t, probe(f, 252, 1).Encrypted)
	})
	t.Run("plain dm-crypt", func(t *testing.T) {
		f := newSysFixture(t)
		a := f.dev("pci0/block/sda", "8:0", map[string]string{"device/wwid": "naa.a"})
		c := f.dev("virtual/block/dm-0", "252:0", map[string]string{"dm/uuid": "CRYPT-PLAIN-pool"})
		f.slave(c, a)
		assert.False(t, probe(f, 252, 0).Encrypted, "plain dm-crypt is not LUKS")
	})
	t.Run("md over one LUKS member and one plain member", func(t *testing.T) {
		f := newSysFixture(t)
		a := f.dev("pci0/block/sda", "8:0", map[string]string{"device/wwid": "naa.a"})
		b := f.dev("pci0/block/sdb", "8:16", map[string]string{"device/wwid": "naa.b"})
		c := f.dev("virtual/block/dm-0", "252:0", map[string]string{"dm/uuid": "CRYPT-LUKS2-aa-m"})
		f.slave(c, a)
		md := f.dev("virtual/block/md0", "9:0", map[string]string{"md/uuid": "u"})
		f.slave(md, c)
		f.slave(md, b)
		assert.False(t, probe(f, 9, 0).Encrypted)
	})
	t.Run("LUKS on a partition", func(t *testing.T) {
		f := newSysFixture(t)
		f.dev("pci0/block/sda", "8:0", map[string]string{"device/wwid": "naa.a"})
		a1 := f.dev("pci0/block/sda/sda1", "8:1", map[string]string{"partition": "1"})
		c := f.dev("virtual/block/dm-0", "252:0", map[string]string{"dm/uuid": "CRYPT-LUKS2-aa-p"})
		f.slave(c, a1)
		assert.True(t, probe(f, 252, 0).Encrypted)
	})
	t.Run("a bare disk", func(t *testing.T) {
		f := newSysFixture(t)
		f.dev("pci0/virtio3/block/vdb", "253:16", map[string]string{"serial": "s"})
		assert.False(t, probe(f, 253, 16).Encrypted)
	})
}
