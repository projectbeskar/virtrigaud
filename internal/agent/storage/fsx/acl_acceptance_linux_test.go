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

package fsx

import (
	"os"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// TestACLModelAcceptance is the agent side of the ACL-model acceptance run. It does
// nothing unless FSX_ACCEPT_POOL names a pool root on a real filesystem, and it
// is meant to run as an unprivileged agent user inside a disposable guest,
// driven by hack/fsx-acl-acceptance.sh, which supplies the other actors (the per-VM
// uid, another uid, a real Cloud Hypervisor) and checks their side.
//
// Environment:
//
//	FSX_ACCEPT_POOL    pool root (a mounted filesystem owned by the agent user)
//	FSX_ACCEPT_VMUID   numeric uid of the per-VM user
//	FSX_ACCEPT_PHASE   create | verify | pin
//	FSX_ACCEPT_EXPECT  for pin: ok (no VMM running) or busy (a VMM holds the files)
//	FSX_ACCEPT_LABEL   optional security.selinux label for the binding's files
//	FSX_ACCEPT_DIRLABEL optional security.selinux label for the binding directory
func TestACLModelAcceptance(t *testing.T) {
	pool := os.Getenv("FSX_ACCEPT_POOL")
	if pool == "" {
		t.Skip("FSX_ACCEPT_POOL is not set: this test runs only in the acceptance guest")
	}
	uid64, err := strconv.ParseUint(os.Getenv("FSX_ACCEPT_VMUID"), 10, 32)
	require.NoError(t, err, "FSX_ACCEPT_VMUID")
	vmuid := uint32(uid64)

	r, err := OpenRoot(pool, Options{})
	require.NoError(t, err)
	defer func() { _ = r.Close() }()

	switch phase := os.Getenv("FSX_ACCEPT_PHASE"); phase {
	case "create":
		accCreate(t, r, vmuid)
	case "verify":
		accVerify(t, r, vmuid)
	case "pin":
		accPin(t, r, os.Getenv("FSX_ACCEPT_EXPECT"))
	default:
		t.Fatalf("unknown FSX_ACCEPT_PHASE %q", phase)
	}
}

const (
	accVM      = "vm-acc"
	accBinding = "00112233445566778899aabbccddeeff"
	accDisk    = "vms/" + accVM + "/" + accBinding + "/disk.raw"
	accSeed    = "vms/" + accVM + "/" + accBinding + "/seed.iso"
	accDir     = "vms/" + accVM + "/" + accBinding
)

func accCreate(t *testing.T, r *Root, vmuid uint32) {
	root, err := r.Dir()
	require.NoError(t, err)
	defer func() { _ = root.Close() }()
	require.NoError(t, root.RefuseDefaultACL())

	vms, err := root.Mkdir("vms", 0o711)
	require.NoError(t, err)
	defer func() { _ = vms.Close() }()
	vm, err := vms.Mkdir(accVM, 0o711)
	require.NoError(t, err)
	defer func() { _ = vm.Close() }()

	// Model A order on every inode: create, fchmod, then the complete ACL.
	bind, err := vm.Mkdir(accBinding, 0o700)
	require.NoError(t, err)
	defer func() { _ = bind.Close() }()
	require.NoError(t, bind.ApplyACL(ModelADirACL(vmuid)))
	if l := os.Getenv("FSX_ACCEPT_DIRLABEL"); l != "" {
		require.NoError(t, bind.SetXattr(XattrSELinux, []byte(l)))
	}

	disk, err := bind.CreateFile("disk.raw", 0o600)
	require.NoError(t, err)
	defer func() { _ = disk.Close() }()
	require.NoError(t, disk.Truncate(64<<20))
	require.NoError(t, disk.ApplyACL(ModelAFileACL(vmuid, PermR|PermW)))
	require.NoError(t, disk.SetXattr("user.vrtg.stamp", []byte("acc")))

	seed, err := bind.CreateFile("seed.iso", 0o600)
	require.NoError(t, err)
	defer func() { _ = seed.Close() }()
	_, err = seed.WriteAt([]byte("CD001 seed placeholder"), 32768)
	require.NoError(t, err)
	require.NoError(t, seed.ApplyACL(ModelAFileACL(vmuid, PermR)))
	require.NoError(t, seed.SetXattr("user.vrtg.stamp", []byte("acc")))

	if l := os.Getenv("FSX_ACCEPT_LABEL"); l != "" {
		require.NoError(t, disk.SetXattr(XattrSELinux, []byte(l)))
		require.NoError(t, seed.SetXattr(XattrSELinux, []byte(l)))
	}
	for _, f := range []*File{disk, seed} {
		require.NoError(t, f.Sync())
	}
	require.NoError(t, bind.Sync())
	require.NoError(t, vm.Sync())
	require.NoError(t, vms.Sync())
	require.NoError(t, root.Sync())

	accVerify(t, r, vmuid)
}

func accVerify(t *testing.T, r *Root, vmuid uint32) {
	for rel, want := range map[string]ACL{
		accDir:  ModelADirACL(vmuid),
		accDisk: ModelAFileACL(vmuid, PermR|PermW),
		accSeed: ModelAFileACL(vmuid, PermR),
	} {
		flags := unix.O_RDONLY
		f, err := r.OpenFile(rel, flags)
		require.NoError(t, err, rel)
		require.NoError(t, f.VerifyACL(want), rel)
		acl, err := f.ReadACL()
		require.NoError(t, err)
		st, err := f.Statx()
		require.NoError(t, err, rel)
		t.Logf("ACC %s: acl=%s mode=%#o uid=%d nlink=%d btime=%s", rel, acl, st.Perm(), st.UID, st.Nlink, st.Btime.UTC())
		if l := os.Getenv("FSX_ACCEPT_LABEL"); l != "" && rel != accDir {
			got, err := f.Label()
			require.NoError(t, err, rel)
			require.Equal(t, l, got, rel)
		}
		require.NoError(t, f.Close())
	}
	for _, rel := range []string{"vms", "vms/" + accVM, accDir} {
		d, err := r.OpenDir(rel)
		require.NoError(t, err)
		require.NoError(t, d.RefuseDefaultACL(), rel)
		require.NoError(t, d.Close())
	}
}

func accPin(t *testing.T, r *Root, expect string) {
	for _, rel := range []string{accSeed, accDisk} {
		// The agent owns the files (0600), so it can open them read-write
		// without any capability: that is what the write pin needs.
		f, err := r.OpenFile(rel, unix.O_RDWR)
		require.NoError(t, err, rel)
		held, perr := f.Probe()
		require.NoError(t, perr)
		err = f.Pin()
		switch expect {
		case "ok":
			require.NoError(t, err, "%s: write pin with no VMM running", rel)
			require.False(t, held, rel)
			t.Logf("ACC pin %s: acquired (probe free)", rel)
		case "busy":
			require.ErrorIs(t, err, ErrLockBusy, "%s: write pin while a VMM runs", rel)
			require.True(t, held, rel)
			t.Logf("ACC pin %s: refused EAGAIN (probe held)", rel)
		default:
			t.Fatalf("unknown FSX_ACCEPT_EXPECT %q", expect)
		}
		require.NoError(t, f.Close())
	}
}
