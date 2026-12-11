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

package ktest

import (
	"net"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"

	"github.com/projectbeskar/virtrigaud/internal/agent/launcher/profile"
	"github.com/projectbeskar/virtrigaud/internal/agent/launcher/report"
)

// The cloud-hypervisor tests never run a VMM: the profile's test-only copy
// runs the exec-failure file, so the launcher takes every step of the real
// profile (its descriptors, the firmware asset, the typed parameters with
// the memory suffix, the slot-derived limits, Landlock, the real filter
// with its stacked-filter rules) up to the exec, which the kernel refuses
// with ENOEXEC. They need neither root nor /dev/kvm (the copy has no
// /dev/kvm rule); they need Landlock, which the profile requires, and skip
// without it.

// chTestProfile is the test copy's name.
const chTestProfile = "cloud-hypervisor" + profile.CloudHypervisorTestSuffix

// writeTestFirmware installs the test copy's firmware asset.
func writeTestFirmware(t *testing.T, content string, mode os.FileMode) {
	t.Helper()
	p := filepath.Join(testDir(t), "w", filepath.Base(profile.CloudHypervisorTestFirmwarePath))
	_ = os.Remove(p)
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(p) })
}

// chListener returns a listening AF_UNIX stream socket's descriptor.
func chListener(t *testing.T) *os.File {
	t.Helper()
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: filepath.Join(t.TempDir(), "api.sock"), Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	f, err := l.File()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close(); _ = l.Close() })
	return f
}

// chFDs are the profile's descriptors: the API listener and the VM's
// binding directory (read-only).
func chFDs(t *testing.T) []*os.File {
	d, err := os.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return []*os.File{chListener(t), d}
}

// chArgs are valid launcher arguments of the test copy; sgid "" leaves
// --sgid out.
func chArgs(sgid string, extra ...string) []string {
	a := []string{"--profile=" + chTestProfile, "--version=1", "--uid=" + strconv.Itoa(os.Getuid()),
		"--gid=" + strconv.Itoa(os.Getgid()), "--p-vcpus=2", "--p-memory-mib=256"}
	if sgid != "" {
		a = append(a, "--sgid="+sgid)
	}
	return append(a, extra...)
}

// otherGID is a group id other than the test's own.
func otherGID() string { return strconv.Itoa(os.Getgid() + 1) }

// chReady installs the workload and the firmware and skips without Landlock.
func chReady(t *testing.T) {
	t.Helper()
	if landlockABI() == 0 {
		t.Skip("the cloud-hypervisor profile requires Landlock, which this host does not have")
	}
	writeExecFail(t, profile.ExecFailContent, 0o711)
	writeTestFirmware(t, profile.CloudHypervisorTestFirmware, 0o644)
}

// TestCloudHypervisorProfileReachesExec: with its descriptors, firmware,
// parameters and kvm group the profile passes every launcher step up to the
// exec: a ready record naming the profile, its two descriptors and one
// asset, the supplementary group, the six limits and the enforced Landlock
// ABI, then the exec's ENOEXEC.
func TestCloudHypervisorProfileReachesExec(t *testing.T) {
	chReady(t)
	sgid := otherGID()
	r := launch(t, spec{args: chArgs(sgid), fds: chFDs(t)})
	if r.exit != 127 || r.signaled || len(r.records) != 2 || r.records[1].Step != report.StepExec ||
		r.records[1].Errno != int32(syscall.ENOEXEC) {
		t.Fatalf("exit %d signaled %v records %+v\nstderr:\n%s", r.exit, r.signaled, r.records, r.stderr)
	}
	rec := r.records[0]
	wantRlimits := uint32(1<<profile.RlimitFSIZE | 1<<profile.RlimitCORE | 1<<profile.RlimitNPROC | 1<<profile.RlimitNOFILE |
		1<<profile.RlimitMEMLOCK | 1<<profile.RlimitAS)
	if rec.Kind != report.KindReady || rec.ProfileVersion != 1 || rec.NFDs != 2 || rec.NAssets != 1 || rec.NGroups != 1 ||
		strconv.FormatUint(uint64(rec.SGID), 10) != sgid || rec.RlimitsApplied != wantRlimits || rec.LandlockABI == 0 {
		t.Fatalf("ready record %+v", rec)
	}
}

// TestCloudHypervisorProfileRefusals: the launcher refuses the profile
// without its kvm group, with the group equal to the primary group, with a
// memory size outside its range, with a descriptor that is not a listening
// socket where the API socket goes, and with a firmware that is tampered
// with, writable by its group or missing; and refuses a group for a profile
// without one.
func TestCloudHypervisorProfileRefusals(t *testing.T) {
	chReady(t)
	t.Run("no sgid", func(t *testing.T) {
		refused(t, launch(t, spec{args: chArgs(""), fds: chFDs(t)}), 2, syscall.EINVAL)
	})
	t.Run("sgid equal to the primary group", func(t *testing.T) {
		refused(t, launch(t, spec{args: chArgs(strconv.Itoa(os.Getgid())), fds: chFDs(t)}), 2, syscall.EINVAL)
	})
	t.Run("sgid for a profile without a group", func(t *testing.T) {
		args := append(selftestArgs("selftest", "report", testFsize), "--sgid="+otherGID())
		refused(t, launch(t, spec{args: args, fds: profileFDs(t, 2)}), 2, syscall.EINVAL)
	})
	t.Run("memory above its range", func(t *testing.T) {
		a := chArgs(otherGID())
		a[5] = "--p-memory-mib=" + strconv.Itoa(profile.MaxMemoryMiB+1)
		refused(t, launch(t, spec{args: a, fds: chFDs(t)}), 2, syscall.ERANGE)
	})
	t.Run("regular file as the API socket", func(t *testing.T) {
		fds := chFDs(t)
		fds[0] = tempFile(t, os.O_RDWR)
		refused(t, launch(t, spec{args: chArgs(otherGID()), fds: fds}), 0, syscall.EBADF)
	})
	t.Run("connected socket as the API socket", func(t *testing.T) {
		pair, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM|syscall.SOCK_CLOEXEC, 0)
		if err != nil {
			t.Fatal(err)
		}
		a, b := os.NewFile(uintptr(pair[0]), "a"), os.NewFile(uintptr(pair[1]), "b")
		t.Cleanup(func() { a.Close(); b.Close() })
		fds := chFDs(t)
		fds[0] = a
		refused(t, launch(t, spec{args: chArgs(otherGID()), fds: fds}), 0, syscall.EBADF)
	})
	t.Run("regular file as the binding directory", func(t *testing.T) {
		fds := chFDs(t)
		fds[1] = tempFile(t, os.O_RDONLY)
		refused(t, launch(t, spec{args: chArgs(otherGID()), fds: fds}), 0, syscall.EBADF)
	})
	t.Run("tampered firmware", func(t *testing.T) {
		writeTestFirmware(t, profile.CloudHypervisorTestFirmware+"tampered", 0o644)
		refused(t, launch(t, spec{args: chArgs(otherGID()), fds: chFDs(t)}), 3, syscall.EBADMSG)
	})
	t.Run("group-writable firmware", func(t *testing.T) {
		writeTestFirmware(t, profile.CloudHypervisorTestFirmware, 0o664)
		refused(t, launch(t, spec{args: chArgs(otherGID()), fds: chFDs(t)}), 3, syscall.EPERM)
	})
	t.Run("missing firmware", func(t *testing.T) {
		_ = os.Remove(filepath.Join(testDir(t), "w", filepath.Base(profile.CloudHypervisorTestFirmwarePath)))
		refused(t, launch(t, spec{args: chArgs(otherGID()), fds: chFDs(t)}), 3, syscall.ENOENT)
	})
}
